// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// An unattended run's held push (#3926) on real Postgres: the control plane admits the raise only when the
// run's effective policy says push_rules.hold_unattended "hold", who decides is unchanged, and every
// ceiling bounds the knob.

const unattendedPushOwner = "sub-user"

// unattendedPushEnv is a PG-backed server whose approvals are the Postgres rows.
type unattendedPushEnv struct {
	*govEnv
}

func newUnattendedPushEnv(t *testing.T) unattendedPushEnv {
	t.Helper()
	pool := throwawayPGPool(t)
	return unattendedPushEnv{newGovEnvOn(t, pool, func(c *Config) {
		c.Approvals = pgApprovalService{PG: store.NewPG(pool), rec: c.Audit}
	})}
}

// run stores a RUNNING unattended run of the owner with one GitHub App grant, and records policy as its
// run.policy.resolve envelope when policy is not nil. It returns the run, its token and the grant's acts_as.
func (e unattendedPushEnv) run(policy *types.RunPolicySpec) (uuid.UUID, string, string) {
	e.t.Helper()
	ctx := context.Background()
	now, id := time.Now().UTC(), uuid.New()
	if _, err := e.pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: unattendedPushOwner,
		Agent: "claude-code", Repo: "octocat/hello-world", Task: "build it", ConfinementClass: types.CC2, State: types.RunRunning,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
		e.t.Fatalf("create run: %v", err)
	}
	g, err := e.pg.CreateGrant(ctx, types.CredentialGrant{ID: uuid.New(), RunID: id, CreatedAt: now,
		Spec: types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{"repos":["octocat/hello-world"]}`)}})
	if err != nil {
		e.t.Fatalf("create grant: %v", err)
	}
	if policy != nil {
		data, err := json.Marshal(policy)
		if err != nil {
			e.t.Fatal(err)
		}
		if err := (store.Recorder{Pool: e.pool}).Record(ctx, types.AuditEvent{ID: uuid.New(), Time: now, RunID: &id,
			ActorType: types.ActorSystem, Actor: "wardynd", Action: "run.policy.resolve", Target: id.String(), Outcome: "success", Data: data}); err != nil {
			e.t.Fatalf("seed the run's effective policy: %v", err)
		}
	}
	return id, mintRunTokenAs(e.t, e.h, id, unattendedPushOwner), "github_token:" + g.ID.String()
}

func (e unattendedPushEnv) raise(tok, actsAs string) *httptest.ResponseRecorder {
	e.t.Helper()
	return do(e.t, e.srv, http.MethodPost, "/api/v1/internal/approvals", tok,
		`{"kind":"push_content","requested_scope":`+withActsAs(e.t, actsAs)+`}`)
}

func pushHoldPolicy(v string) *types.RunPolicySpec {
	return &types.RunPolicySpec{MinConfinementClass: types.CC2, PushRules: &types.PushRulesSpec{
		RequireReviewPaths: []string{".github/workflows/**"}, HoldUnattended: v}}
}

func TestAdmitPushContentRaise_UnattendedNeedsKnob_PG(t *testing.T) {
	e := newUnattendedPushEnv(t)
	for _, c := range []struct {
		name   string
		policy *types.RunPolicySpec
		admit  bool
	}{
		{"the effective policy holds", pushHoldPolicy(types.HoldUnattendedHold), true},
		{"the effective policy omits the knob", pushHoldPolicy(""), false},
		{"the effective policy refuses", pushHoldPolicy(types.HoldUnattendedRefuse), false},
		{"no effective policy can be read", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, tok, actsAs := e.run(c.policy)
			w := e.raise(tok, actsAs)
			if c.admit {
				if w.Code != http.StatusCreated {
					t.Fatalf("raise = %d %s, want 201", w.Code, w.Body)
				}
				return
			}
			if w.Code != http.StatusForbidden || wireReason(t, w) != string(reasonPushContentUnattended) {
				t.Fatalf("raise = %d %s, want 403 %s", w.Code, w.Body, reasonPushContentUnattended)
			}
		})
	}
}

func TestUnattendedPushContent_MemberCannotDecide_PG(t *testing.T) {
	e := newUnattendedPushEnv(t)
	ctx := context.Background()
	_, tok, actsAs := e.run(pushHoldPolicy(types.HoldUnattendedHold))
	w := e.raise(tok, actsAs)
	if w.Code != http.StatusCreated {
		t.Fatalf("raise = %d %s, want 201", w.Code, w.Body)
	}
	var row types.ApprovalRequest
	if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil || row.ID == uuid.Nil {
		t.Fatalf("decode the raised row: %v (%s)", err, w.Body)
	}
	state := func() types.ApprovalState {
		t.Helper()
		got, err := pgApprovalService{PG: e.pg}.Get(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.State
	}
	// The run's own owner is a member: the member gate answers its byte-identical 404, on approve and deny.
	member := ssoSession(t, unattendedPushOwner, "user@corp.example", oidc.RoleUser)
	for _, verb := range []string{"approve", "deny"} {
		if w := e.call(member, http.MethodPost, "/api/v1/approvals/"+row.ID.String()+"/"+verb, ""); w.Code != http.StatusNotFound {
			t.Errorf("member %s = %d %s, want 404", verb, w.Code, w.Body)
		}
	}
	if s := state(); s != types.ApprovalPending {
		t.Fatalf("state after the member's refused decisions = %q, want pending", s)
	}
	if w := e.call(e.super, http.MethodPost, "/api/v1/approvals/"+row.ID.String()+"/approve", ""); w.Code != http.StatusOK {
		t.Fatalf("admin approve = %d %s, want 200", w.Code, w.Body)
	}
	if s := state(); s != types.ApprovalApproved {
		t.Errorf("state after the admin's approval = %q, want approved", s)
	}
}

// unitCeilingRun launches an unattended run as a member of a unit whose ceiling carries ceilingKnob, with an
// inline policy asking "hold", and returns the run's dispatched envelope and a token, the envelope also
// recorded where the control plane reads it.
func unitCeilingRun(t *testing.T, ceilingKnob string) (effectivePolicyDatum, *Server, string) {
	t.Helper()
	pool := throwawayPGPool(t)
	testutil.SetBoundaryNoLimits(t, pool)
	pg := store.NewPG(pool)
	ctx := context.Background()
	unit, err := pg.UpsertGovernanceUnit(ctx, types.GovernanceUnit{
		Name: "push-held",
		Ceiling: types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2,
			PushRules: &types.PushRulesSpec{DenyPaths: []string{"secrets/**"}, HoldUnattended: ceilingKnob}},
		CreatedBy: "seed",
	})
	if err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	if _, err := pg.UpsertGovernanceMembership(ctx, types.GovernanceMembership{
		SubjectType: types.CapabilitySubjectUserType, Subject: types.UserTypeStandard, UnitID: unit.ID,
	}); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	h := newHarness(t)
	audit := &recRecorder{}
	cfg := baseTestConfig(h, pg)
	cfg.Audit = audit
	cfg.Broker = h.broker
	cfg.Runner = &fakeRunner{}
	cfg.OIDC = &oidc.Authenticator{}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	body, _ := json.Marshal(client.CreateRunRequest{Agent: "claude-code", Repo: "acme/widgets", Task: "build it",
		InlinePolicy: pushHoldPolicy(types.HoldUnattendedHold)})
	member := ssoSession(t, "sub-push-held-member", "member@corp.example", oidc.RoleUser)
	run := mustCreated(t, doSSO(t, srv, http.MethodPost, "/api/v1/runs", member, string(body)))
	ev := waitForRecAudit(t, audit, run.ID, "run.policy.resolve", "success")
	waitForRunState(t, srv, run.ID, types.RunRunning)
	var env effectivePolicyDatum
	if err := json.Unmarshal(ev.Data, &env); err != nil {
		t.Fatalf("decode the dispatched envelope: %v", err)
	}
	// The control plane reads the envelope from the store; this server's recorder kept it in memory.
	cp := *ev
	cp.ID = uuid.New()
	if err := (store.Recorder{Pool: pool}).Record(ctx, cp); err != nil {
		t.Fatalf("record the envelope: %v", err)
	}
	return env, srv, h.mintRunToken(t, run.ID)
}

func TestHoldUnattended_UnitCeilingRefuses_PG(t *testing.T) {
	raise := func(srv *Server, tok string) *httptest.ResponseRecorder {
		return do(t, srv, http.MethodPost, "/api/v1/internal/approvals", tok,
			`{"kind":"push_content","requested_scope":`+withActsAs(t, "github_token:"+uuid.NewString())+`}`)
	}
	env, srv, tok := unitCeilingRun(t, types.HoldUnattendedRefuse)
	if env.PushRules == nil || env.PushRules.HoldUnattended != types.HoldUnattendedRefuse {
		t.Fatalf("effective push_rules = %+v, want hold_unattended refuse under the unit's ceiling", env.PushRules)
	}
	if w := raise(srv, tok); w.Code != http.StatusForbidden || wireReason(t, w) != string(reasonPushContentUnattended) {
		t.Fatalf("raise under a refusing ceiling = %d %s, want 403 %s", w.Code, w.Body, reasonPushContentUnattended)
	}
	// The same run under a ceiling that says nothing of the knob keeps its "hold", and the gate lets the
	// raise through to the acts_as check (the run holds no such grant, so 400, never the unattended 403).
	env, srv, tok = unitCeilingRun(t, "")
	if env.PushRules == nil || env.PushRules.HoldUnattended != types.HoldUnattendedHold {
		t.Fatalf("effective push_rules = %+v, want hold_unattended hold under a silent ceiling", env.PushRules)
	}
	if w := raise(srv, tok); w.Code != http.StatusBadRequest {
		t.Fatalf("raise under a silent ceiling = %d %s, want the acts_as 400 past the unattended gate", w.Code, w.Body)
	}
}

func TestHoldUnattended_RemovingCeilingRefuseGoesToReview_PG(t *testing.T) {
	e := newUnitAdminEnv(t, true)
	withPush := func(push map[string]any) map[string]any {
		o := uaDomains("pypi.org")
		if push != nil {
			o["push_rules"] = push
		}
		return o
	}
	knobOf := func(u types.GovernanceUnit) string {
		t.Helper()
		row := e.profile(u.ID)
		if row.Overlay == nil || row.Overlay.PushRules == nil || row.Overlay.PushRules.HoldUnattended == nil {
			return ""
		}
		return *row.Overlay.PushRules.HoldUnattended
	}
	for _, c := range []struct {
		name   string
		as     *http.Cookie
		unit   types.GovernanceUnit
		parent uuid.UUID
		to     map[string]any
	}{
		{"refuse to unset", e.adminA1, e.a1, e.a.ID, nil},
		{"refuse to hold", e.adminA, e.a2, e.a.ID, map[string]any{"hold_unattended": types.HoldUnattendedHold}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := "/api/v1/governance/units/" + c.unit.ID.String()
			refuse := uaUnitBody(c.unit.Name, c.parent, withPush(map[string]any{"hold_unattended": types.HoldUnattendedRefuse}), nil)
			if w := e.call(c.as, http.MethodPut, path, refuse); w.Code != http.StatusOK {
				t.Fatalf("adding the refusal (a narrowing) = %d %s, want 200", w.Code, w.Body)
			}
			if got := knobOf(c.unit); got != types.HoldUnattendedRefuse {
				t.Fatalf("hold_unattended = %q after the narrowing, want refuse", got)
			}
			before := e.pendingCount()
			ch := e.pending(e.call(c.as, http.MethodPut, path, uaUnitBody(c.unit.Name, c.parent, withPush(c.to), nil)))
			if got := knobOf(c.unit); got != types.HoldUnattendedRefuse {
				t.Errorf("hold_unattended = %q while the widening is held, want still refuse", got)
			}
			if e.pendingCount() != before+1 || e.changeState(ch.ID) != types.GovernanceChangePending {
				t.Errorf("the widening was not held for review: %d pending (was %d), change %s", e.pendingCount(), before, e.changeState(ch.ID))
			}
		})
	}
}
