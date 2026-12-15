// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A child's dispatched policy is held to its parent's dispatched policy, field by field, once llm_inspection's resolved secret
// values (a count in both) are set aside. Anything wider, or that the comparison cannot rule out, is wider.
func TestChildRunDispatchWidening(t *testing.T) {
	inspected := func(n int, names ...string) types.RunPolicySpec {
		return types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, WorkspaceSecretNames: names,
			WorkspaceSecretValues: []string{fmt.Sprintf("<%d value(s) redacted>", n)}}}
	}
	wider := func(a, b types.RunPolicySpec) (string, bool) {
		return policyWiderAt(withoutResolvedSecretValues(a), withoutResolvedSecretValues(b))
	}
	grant := types.GrantSpec{Kind: types.GrantAPIKey, Scope: mustJSON(map[string]string{"host": "api.anthropic.com", "secret_name": "my-key"})}
	rules := types.HostRuleSet{Rules: []types.HostRule{{Host: "x.example", Effect: types.HostRuleDeny}}}
	confined := types.RunPolicySpec{AllowedDomains: []string{"a.example", "api.github.com:443"}, DeniedDomains: []string{"github.com"}}
	dup := confined
	dup.AllowedDomains = []string{"a.example", "api.github.com:443", "api.github.com:443"}

	// Only the redacted count differs: not wider. Without the normalization the same pair is wider, so the normalization is needed.
	if field, w := wider(inspected(2, "corp"), inspected(3, "corp")); w {
		t.Errorf("two runs of one setup, only the redacted count differing, are wider at %s", field)
	}
	if field, w := policyWiderAt(inspected(2, "corp"), inspected(3, "corp")); !w || field != "llm_inspection" {
		t.Errorf("without the normalization the count pair = %q %v, want wider at llm_inspection", field, w)
	}
	for name, tc := range map[string]struct {
		child, parent types.RunPolicySpec
		field         string // "" for not wider
	}{
		"different secret names":            {inspected(2, "a"), inspected(2, "b"), "llm_inspection"},
		"both sides confined":               {dup, confined, ""},
		"a host the parent never had":       {types.RunPolicySpec{AllowedDomains: []string{"a.example", "b.example"}}, types.RunPolicySpec{AllowedDomains: []string{"a.example"}}, "allowed_domains"},
		"an api_key grant the parent lacks": {types.RunPolicySpec{EligibleGrants: []types.GrantSpec{grant}}, types.RunPolicySpec{}, "eligible_grants"},
		"a host_rules set the child lacks":  {types.RunPolicySpec{}, types.RunPolicySpec{HostRules: []types.HostRuleSet{rules}}, "host_rules"},
		"the same host_rules set":           {types.RunPolicySpec{HostRules: []types.HostRuleSet{rules}}, types.RunPolicySpec{HostRules: []types.HostRuleSet{rules}}, ""},
	} {
		field, w := wider(tc.child, tc.parent)
		if tc.field == "" && w {
			t.Errorf("%s: wider at %s, want not wider", name, field)
		}
		if tc.field != "" && (!w || field != tc.field) {
			t.Errorf("%s: = %q %v, want wider at %s", name, field, w, tc.field)
		}
	}
	// Only a child run's dispatch is held: any other has no child run in its ctx.
	srv := &Server{}
	if srv.refuseChildRunWidening(context.Background(), types.AgentRun{ID: uuid.New()}, types.RunPolicySpec{AllowAllEgress: true}) {
		t.Error("a dispatch with no child run in its ctx was refused")
	}
}

// childHandlerStore is the store a child run's whole start runs on, in-process: the governance fake the create reads, with
// the pool the parent and child are placed in, the limits its remote-hosted runner declares, the sign-in record the owner
// is read from, the parent's launch setup, its stored proxy config and the raised data_out rule. The embedded runner
// stores are nil: only the reads placement makes of them are served.
type childHandlerStore struct {
	*pvStore
	store.RunnerPoolStore
	store.RunnerInventoryStore
	store.RemoteRunnerStore
	row     store.RunnerPoolCatalogueRow
	remote  types.RemoteRunner
	proxyMu sync.Mutex
	proxy   map[uuid.UUID][]byte
	hintMu  sync.Mutex
	hints   map[uuid.UUID]string
}

func (s *childHandlerStore) SetRunFailureHint(_ context.Context, id uuid.UUID, hint string) error {
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	if s.hints == nil {
		s.hints = map[uuid.UUID]string{}
	}
	s.hints[id] = hint
	return nil
}

// hint is the status hint a failed run id was given.
func (s *childHandlerStore) hint(id uuid.UUID) string {
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	return s.hints[id]
}

func (s *childHandlerStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	return []store.RunnerPoolCatalogueRow{s.row}, nil
}

func (s *childHandlerStore) GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error) {
	return s.row.Pool, nil
}

func (s *childHandlerStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return nil, nil
}

func (s *childHandlerStore) GetRunnerPoolOrgDefaults(context.Context) (types.RunnerPoolDefaults, error) {
	return types.RunnerPoolDefaults{}, nil
}

// The runner limit reads placement makes: no self-hosted runners, the pool's remote-hosted runner with roomy limits,
// and nothing in use.
func (s *childHandlerStore) ListRunners(context.Context) ([]types.Runner, error) { return nil, nil }

func (s *childHandlerStore) ListRunnersByOwner(context.Context, string) ([]types.Runner, error) {
	return nil, nil
}

func (s *childHandlerStore) ListRemoteRunners(context.Context) ([]store.RemoteRunnerRow, error) {
	return []store.RemoteRunnerRow{{Runner: s.remote}}, nil
}

func (s *childHandlerStore) GetRemoteRunner(_ context.Context, id string) (store.RemoteRunnerRow, error) {
	if id != s.remote.ID {
		return store.RemoteRunnerRow{}, store.ErrNotFound
	}
	return store.RemoteRunnerRow{Runner: s.remote}, nil
}

func (s *childHandlerStore) RunnerUsage(context.Context, []uuid.UUID, []string, uuid.UUID) (map[string]types.RunnerTally, error) {
	return map[string]types.RunnerTally{}, nil
}

func (s *childHandlerStore) ListRoleMappings(context.Context) ([]types.RoleMapping, error) {
	return []types.RoleMapping{{Value: "eng", Role: "user"}}, nil
}

func (s *childHandlerStore) GetSignInRecord(_ context.Context, principal string) (store.SignInRecord, error) {
	return store.SignInRecord{Principal: principal, Email: principal + "@corp.example", Groups: []string{"eng"}, EmailVerified: true, SignedInAt: time.Now()}, nil
}

func (s *childHandlerStore) IdentityBlocked(context.Context, string, int64) (bool, error) {
	return false, nil
}

// RunAncestors walks the stored rows' parent_run_id, nearest first; a run not stored has none on record.
func (s *childHandlerStore) RunAncestors(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	run, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, nil
	}
	var out []types.AgentRun
	for run.ParentRunID != nil {
		if run, err = s.GetRun(ctx, *run.ParentRunID); err != nil {
			return out, err
		}
		out = append(out, run)
	}
	return out, nil
}

func (s *childHandlerStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}

func (s *childHandlerStore) OrphanChildRuns(context.Context, int) ([]types.AgentRun, error) {
	return nil, nil
}

func (s *childHandlerStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return 0, false, nil
}
func (s *childHandlerStore) SetRunTreeRootMax(context.Context, uuid.UUID, int64) error { return nil }
func (s *childHandlerStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error)  { return 0, nil }

func (s *childHandlerStore) ListLaunchIntents(context.Context, string, int) ([]store.LaunchIntentRecord, error) {
	return nil, nil
}

// GetLaunchIntent serves the document the run's create stamped on its row.
func (s *childHandlerStore) GetLaunchIntent(_ context.Context, id uuid.UUID, _ string) (store.LaunchIntentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[id]
	if !ok || run.LaunchIntent == nil {
		return store.LaunchIntentRecord{}, store.ErrNotFound
	}
	return store.LaunchIntentRecord{RunID: id, Document: run.LaunchIntent}, nil
}

func (s *childHandlerStore) DeleteLaunchIntentsCreatedBy(context.Context, string) (int, error) {
	return 0, nil
}

func (s *childHandlerStore) PutRunProxyConfig(_ context.Context, id uuid.UUID, sealed []byte) error {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	s.proxy[id] = slices.Clone(sealed)
	return nil
}

func (s *childHandlerStore) GetRunProxyConfig(_ context.Context, id uuid.UUID) ([]byte, error) {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	sealed, ok := s.proxy[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return slices.Clone(sealed), nil
}

func (s *childHandlerStore) DeleteRunProxyConfig(_ context.Context, id uuid.UUID) error {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	delete(s.proxy, id)
	return nil
}

func (s *childHandlerStore) PurgeTerminalRunProxyConfigs(context.Context) (int64, error) {
	return 0, nil
}

func (s *childHandlerStore) hasProxyConfig(id uuid.UUID) bool {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	_, ok := s.proxy[id]
	return ok
}

// RaiseRunDataOut keeps the stricter of the stored rule and rule on the run's row.
func (s *childHandlerStore) RaiseRunDataOut(_ context.Context, id uuid.UUID, rule types.TransferRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[id]
	if !ok {
		return store.ErrNotFound
	}
	if run.DataOut != nil {
		rule = types.StricterTransfer(*run.DataOut, rule)
	}
	run.DataOut = &rule
	s.runs[id] = run
	return nil
}

var (
	_ store.RunnerPoolStore      = (*childHandlerStore)(nil)
	_ store.RunnerInventoryStore = (*childHandlerStore)(nil)
	_ store.RemoteRunnerStore    = (*childHandlerStore)(nil)
	_ store.RunTrees             = (*childHandlerStore)(nil)
	_ store.LaunchIntentStore    = (*childHandlerStore)(nil)
	_ store.RunProxyConfigs      = (*childHandlerStore)(nil)
	_ store.RunDataOuts          = (*childHandlerStore)(nil)
	_ signInRecordReader         = (*childHandlerStore)(nil)
	_ identityBlocker            = (*childHandlerStore)(nil)
)

// childHandlerRig is a server whose member has started a parent run on a pool runner, in-process: the parent holds a
// workspace and its dispatch has finished, so its run.policy.resolve row and stored proxy config are the real ones.
type childHandlerRig struct {
	srv    *Server
	st     *childHandlerStore
	audit  *recRecorder
	runner *fakeRunner
	ws     types.Workspace
	parent uuid.UUID
	// secretNames are the secrets the member's ceiling has llm_inspection check.
	secretNames []string
}

// childHandlerSecretValue is the value stored under each name of a rig's llm_inspection secrets.
const childHandlerSecretValue = "operator-secret-value-"

func newChildHandlerRig(t *testing.T, secretNames ...string) *childHandlerRig {
	t.Helper()
	return newChildHandlerRigWith(t, nil, "", secretNames...)
}

// newChildHandlerRigWith is newChildHandlerRig with setup, when not nil, run on the server and its store before the
// parent's create, and extra (a leading comma and more members) added to the parent's create body.
func newChildHandlerRigWith(t *testing.T, setup func(*Server, *childHandlerStore), extra string, secretNames ...string) *childHandlerRig {
	t.Helper()
	srv, pv := ovMemberFixture(t)
	pv.capStore.govProfile.Limits.AllowChildRuns = true
	if len(secretNames) > 0 {
		inspection := func() *types.LLMInspectionSpec {
			return &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, WorkspaceSecretNames: slices.Clone(secretNames)}
		}
		pv.capStore.govProfile.Ceiling.LLMInspection = inspection()
		srv.cfg.DefaultPolicy.LLMInspection = inspection()
		secrets := srv.cfg.Secrets.(*memSecrets)
		memSecretsMu.Lock()
		for _, name := range secretNames {
			secrets.m[name] = []byte(childHandlerSecretValue + name)
		}
		memSecretsMu.Unlock()
	}
	runner := srv.cfg.Runner.(*fakeRunner)
	pool := types.RunnerPool{ID: uuid.New(), Name: "Shared", Scope: types.RunnerPoolOrganization, State: types.RunnerPoolActive}
	limits := roomyRemoteLimits()
	st := &childHandlerStore{pvStore: pv, proxy: map[uuid.UUID][]byte{},
		row:    store.RunnerPoolCatalogueRow{Pool: pool, ExecutorIDs: []string{runner.Name()}},
		remote: types.RemoteRunner{ID: runner.Name(), Name: runner.Name(), PeoplePools: types.PeoplePoolsEveryone, Limits: &limits}}
	srv.cfg.Store = st
	srv.cfg.RunConfigKey = make([]byte, kek.DEKSize)
	ws := types.Workspace{ID: uuid.New(), Name: "hello", Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeRepo, Source: govWorkspaceRepo}}}
	pv.workspaces = []types.Workspace{ws}
	if setup != nil {
		setup(srv, st)
	}

	rig := &childHandlerRig{srv: srv, st: st, audit: pv.audit, runner: runner, ws: ws, secretNames: secretNames}
	body := `{"agent":"claude-code","task":"t","workspace_id":"` + ws.ID.String() + `","tool_approvals":"hold","runner_pool_id":"` + pool.ID.String() + `"` + extra + `}`
	w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", ovCookie(t), body)
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("create the parent = %d %v: %s", w.Code, err, w.Body.String())
	}
	rig.parent = created.ID
	waitForRecAudit(t, rig.audit, rig.parent, "run.policy.resolve", "success")
	rig.waitState(t, rig.parent, types.RunRunning)
	return rig
}

// waitState waits for the run to be in state, as its detached dispatch moves it.
func (r *childHandlerRig) waitState(t *testing.T, id uuid.UUID, want types.RunState) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.st.mu.Lock()
		got := r.st.states[id]
		r.st.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s is %s after 5s, want %s; events=%s", id, got, want, auditDump(r.audit.snapshot(), id))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// startChild is the owner's POST /api/v1/runs/{parent}/children.
func (r *childHandlerRig) startChild(t *testing.T) (code int, body []byte) {
	t.Helper()
	w := doSSO(t, r.srv, http.MethodPost, "/api/v1/runs/"+r.parent.String()+"/children", ovCookie(t), `{"task":"child task"}`)
	return w.Code, w.Body.Bytes()
}

// envelope is the policy run id's run.policy.resolve row recorded.
func (r *childHandlerRig) envelope(t *testing.T, id uuid.UUID) types.RunPolicySpec {
	t.Helper()
	ev := waitForRecAudit(t, r.audit, id, "run.policy.resolve", "success")
	var spec types.RunPolicySpec
	if err := json.Unmarshal(ev.Data, &spec); err != nil {
		t.Fatalf("read run %s's policy envelope: %v", id, err)
	}
	return spec
}

// rows is the audit rows of run id for action and outcome.
func (r *childHandlerRig) rows(id uuid.UUID, action, outcome string) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range r.audit.snapshot() {
		if ev.RunID != nil && *ev.RunID == id && ev.Action == action && ev.Outcome == outcome {
			out = append(out, ev)
		}
	}
	return out
}

func (r *childHandlerRig) creates() int {
	r.runner.mu.Lock()
	defer r.runner.mu.Unlock()
	return r.runner.createCalls
}

var redactedCount = regexp.MustCompile(`^<(\d+) value\(s\) redacted>$`)

// redactedValues is the count llm_inspection's resolved secret values were recorded as, -1 for none.
func redactedValues(t *testing.T, spec types.RunPolicySpec) int {
	t.Helper()
	if spec.LLMInspection == nil || len(spec.LLMInspection.WorkspaceSecretValues) != 1 {
		return -1
	}
	m := redactedCount.FindStringSubmatch(spec.LLMInspection.WorkspaceSecretValues[0])
	if m == nil {
		t.Fatalf("llm_inspection's recorded values = %v, want one redacted count", spec.LLMInspection.WorkspaceSecretValues)
	}
	n, _ := strconv.Atoi(m[1]) //nolint:errcheck // the pattern matched digits
	return n
}

// A parent's dispatch records its own allow_child_runs on its run.policy.resolve row, as its owner's profile set it when
// the parent started: the grant a child's start reads back (childRunParentSide).
func TestChildRunGrantRecordedAtTheParentsDispatch(t *testing.T) {
	for name, on := range map[string]bool{"a profile with allow_child_runs": true, "a profile without it": false} {
		rig := newChildHandlerRigWith(t, func(_ *Server, st *childHandlerStore) { st.capStore.govProfile.Limits.AllowChildRuns = on }, "")
		var env effectivePolicyDatum
		if err := json.Unmarshal(waitForRecAudit(t, rig.audit, rig.parent, "run.policy.resolve", "success").Data, &env); err != nil {
			t.Fatalf("%s: read the parent's envelope: %v", name, err)
		}
		if env.AllowChildRuns != on {
			t.Errorf("%s: the parent's envelope has allow_child_runs %v, want %v", name, env.AllowChildRuns, on)
		}
	}
}

// A child's dispatch records the met grant on its own run.policy.resolve row, so under a granted parent and owner the
// child may start a child of its own: the grandchild's start reads the child's recorded grant (childRunParentSide).
func TestChildRunGrandchildStartsUnderTheMetGrant(t *testing.T) {
	rig := newChildHandlerRig(t)
	code, raw := rig.startChild(t)
	var child childRunCreated
	if err := json.Unmarshal(raw, &child); err != nil || code != http.StatusCreated {
		t.Fatalf("start the child = %d %v: %s", code, err, raw)
	}
	rig.waitState(t, child.ID, types.RunRunning)
	var env effectivePolicyDatum
	if err := json.Unmarshal(waitForRecAudit(t, rig.audit, child.ID, "run.policy.resolve", "success").Data, &env); err != nil {
		t.Fatalf("read the child's envelope: %v", err)
	}
	if !env.AllowChildRuns {
		t.Errorf("the child's envelope does not record allow_child_runs: %s", auditDump(rig.audit.snapshot(), child.ID))
	}
	w := doSSO(t, rig.srv, http.MethodPost, "/api/v1/runs/"+child.ID.String()+"/children", ovCookie(t), `{"task":"grandchild task"}`)
	var got childRunCreated
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("start the grandchild = %d %v: %s", w.Code, err, w.Body.String())
	}
	if got.ParentRunID == nil || *got.ParentRunID != child.ID || got.RootRunID == nil || *got.RootRunID != rig.parent || got.ChildDepth != 2 {
		t.Errorf("the 201 body = %s, want the child as parent, the first run as root, and depth 2", w.Body.String())
	}
}

// An ordinary child, started through the handler, is created and dispatched: its dispatched policy is held to its parent's
// and passes, though dispatch confines, seals and withholds on each side and the child's own count of resolved secret values
// can differ from the parent's.
func TestChildRunStartsThroughTheHandler(t *testing.T) {
	check := func(t *testing.T, rig *childHandlerRig) (child uuid.UUID, parentEnv, childEnv types.RunPolicySpec) {
		t.Helper()
		parentEnv = rig.envelope(t, rig.parent)
		code, raw := rig.startChild(t)
		var got childRunCreated
		if err := json.Unmarshal(raw, &got); err != nil || code != http.StatusCreated {
			t.Fatalf("start the child = %d %v: %s", code, err, raw)
		}
		if got.ID == uuid.Nil || got.State == "" || got.ParentRunID == nil || *got.ParentRunID != rig.parent ||
			got.RootRunID == nil || *got.RootRunID != rig.parent || got.ChildDepth != 1 {
			t.Fatalf("the 201 body = %s, want an id, a state, the parent as parent and root, and depth 1", raw)
		}
		row, err := rig.st.GetRun(context.Background(), got.ID)
		if err != nil {
			t.Fatalf("read the child's row: %v", err)
		}
		if row.ParentRunID == nil || *row.ParentRunID != rig.parent || row.RootRunID == nil || *row.RootRunID != rig.parent || row.ChildDepth != 1 {
			t.Errorf("the child's row lineage = %v %v %d, want the parent, the parent and 1", row.ParentRunID, row.RootRunID, row.ChildDepth)
		}
		created := waitForRecAudit(t, rig.audit, got.ID, "run.create", "success")
		var data map[string]any
		if err := json.Unmarshal(created.Data, &data); err != nil {
			t.Fatalf("read the child's run.create row: %v", err)
		}
		if data["parent_run_id"] != rig.parent.String() || data["root_run_id"] != rig.parent.String() || data["child_depth"] != float64(1) {
			t.Errorf("run.create data = %v, want the parent, the root and depth 1", data)
		}
		if created.Actor != govMemberSub || created.ActorType == types.ActorAgent {
			t.Errorf("run.create actor = %s %q, want the owner %q", created.ActorType, created.Actor, govMemberSub)
		}
		childEnv = rig.envelope(t, got.ID)
		for _, ev := range rig.rows(got.ID, "run.create", "failure") {
			t.Errorf("the child has a run.create failure row: %s", ev.Data)
		}
		// The met ceiling reached the create through the resolveEffectiveCeiling arm: the child denies what the parent does.
		for _, host := range parentEnv.DeniedDomains {
			if !slices.Contains(childEnv.DeniedDomains, host) {
				t.Errorf("the child's envelope does not deny %s, which its parent's does: %v", host, childEnv.DeniedDomains)
			}
		}
		return got.ID, parentEnv, childEnv
	}

	t.Run("an ordinary parent", func(t *testing.T) {
		check(t, newChildHandlerRig(t))
	})

	t.Run("detect_secrets with resolved secret values", func(t *testing.T) {
		rig := newChildHandlerRig(t, "corp-scan-a", "corp-scan-b")
		if n := redactedValues(t, rig.envelope(t, rig.parent)); n < 2 {
			t.Fatalf("the parent's envelope records %d resolved secret values, want at least 2", n)
		}
		// One name is gone by the child's dispatch, so its count is smaller than its parent's.
		memSecretsMu.Lock()
		delete(rig.srv.cfg.Secrets.(*memSecrets).m, "corp-scan-b")
		memSecretsMu.Unlock()
		_, parentEnv, childEnv := check(t, rig)
		if p, c := redactedValues(t, parentEnv), redactedValues(t, childEnv); c >= p {
			t.Errorf("the child records %d resolved secret values and its parent %d, want fewer", c, p)
		}
	})
}

// A host a workspace's approved egress gained after the parent's dispatch is added by the child's own create, after the check
// that runs before the mint, so the create answers 201 and the child's dispatch refuses it: it fails with no proxy config
// stored and no sandbox created.
func TestChildRunDispatchRefusesAHostAddedSinceTheParent(t *testing.T) {
	rig := newChildHandlerRig(t)
	if slices.Contains(rig.envelope(t, rig.parent).AllowedDomains, "new.example") {
		t.Fatal("the parent already allows new.example")
	}
	created := rig.creates()
	rig.st.mu.Lock()
	rig.st.workspaces[0].ApprovedEgress = []string{"new.example"}
	rig.st.mu.Unlock()
	code, raw := rig.startChild(t)
	var got childRunCreated
	if err := json.Unmarshal(raw, &got); err != nil || code != http.StatusCreated {
		t.Fatalf("start the child = %d %v: %s", code, err, raw)
	}
	failure := waitForRecAudit(t, rig.audit, got.ID, "run.create", "failure")
	var data struct {
		Reason string `json:"reason"`
		Field  string `json:"field"`
		Error  string `json:"error"`
		Parent string `json:"parent_run_id"`
	}
	if err := json.Unmarshal(failure.Data, &data); err != nil {
		t.Fatalf("read the failure row: %v", err)
	}
	if data.Reason != reasonChildRunWidens || data.Field != "allowed_domains" || data.Parent != rig.parent.String() {
		t.Errorf("the run.create failure = %s, want reason %s at allowed_domains under the parent", failure.Data, reasonChildRunWidens)
	}
	rig.waitState(t, got.ID, types.RunFailed)
	// The hint is written before the failure row, which was awaited above.
	if hint := rig.st.hint(got.ID); !strings.Contains(hint, "allowed_domains") {
		t.Errorf("the refused child's status hint = %q, want it to name allowed_domains", hint)
	}
	if len(rig.rows(got.ID, "run.policy.resolve", "success")) != 0 || len(rig.rows(got.ID, "run.policy.resolve", "failure")) != 0 {
		t.Errorf("the refused child has a run.policy.resolve row: %s", auditDump(rig.audit.snapshot(), got.ID))
	}
	if rig.st.hasProxyConfig(got.ID) {
		t.Error("the refused child has a stored proxy config")
	}
	if n := rig.creates(); n != created {
		t.Errorf("the runner saw %d sandbox creates, want %d: the refused child must not create one", n, created)
	}
}

// A repository a workspace gained after the parent started is refused before the mint: 403 child_run_widens naming
// workspace_repos, with no child row and no run.create row.
func TestChildRunCreateRefusesARepoAddedSinceTheParent(t *testing.T) {
	rig := newChildHandlerRig(t)
	rig.st.mu.Lock()
	rig.st.workspaces[0].Sources = append(rig.st.workspaces[0].Sources,
		types.WorkspaceSource{Type: types.WorkspaceSourceTypeRepo, Source: "https://github.com/octocat/Spoon-Knife.git"})
	runs := len(rig.st.runs)
	rig.st.mu.Unlock()
	code, raw := rig.startChild(t)
	var body struct {
		Reason string `json:"reason"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || code != http.StatusForbidden || body.Reason != reasonChildRunWidens ||
		!regexp.MustCompile(`workspace_repos`).MatchString(body.Error) {
		t.Fatalf("a workspace that gained a repo = %d %v: %s, want 403 %s naming workspace_repos", code, err, raw, reasonChildRunWidens)
	}
	rig.st.mu.Lock()
	defer rig.st.mu.Unlock()
	if len(rig.st.runs) != runs {
		t.Errorf("the refused child left a row: %d runs, want %d", len(rig.st.runs), runs)
	}
	for _, ev := range rig.audit.snapshot() {
		if ev.Action == "run.create" && (ev.RunID == nil || *ev.RunID != rig.parent) {
			t.Errorf("the refused child wrote a run.create row: %+v", ev)
		}
	}
}

// childGenStore is the rig's store with the parent revived once: its generation 2 is current.
type childGenStore struct {
	*childHandlerStore
	parent uuid.UUID
}

func (s *childGenStore) RunPolicyState(_ context.Context, id uuid.UUID) (types.RunPolicyState, bool, error) {
	if id != s.parent {
		return types.RunPolicyState{}, false, nil
	}
	return types.RunPolicyState{Generations: []types.PolicyGeneration{{Generation: 1}, {Generation: 2}}}, true, nil
}

func (s *childGenStore) AdvanceRunPolicyGeneration(context.Context, uuid.UUID, store.PolicySlot, string, []string, string, []byte) (int, error) {
	return 0, errors.New("no revive in this test")
}

func (s *childGenStore) AbandonRunPolicyGeneration(context.Context, uuid.UUID, int, []byte) error {
	return errors.New("no revive in this test")
}

var _ store.RunPolicyGenerations = (*childGenStore)(nil)

// A revived parent's current generation is recorded in its proxy's form, which leaves off what the proxy does not enforce.
// The parent's side reads those from its dispatch envelope and the generation's egress over it, so a child that drops one
// (in-kernel enforcement here) is refused at dispatch, and a child that keeps the parent's local folder walls is not, though
// the generation's proxy form, which has no tool rules beside two harnesses' sets, would refuse it.
func TestChildRunRevivedParentReadInFull(t *testing.T) {
	rig := newChildHandlerRig(t)
	ctx := context.Background()
	id := rig.parent
	// The parent's dispatch envelope, as a profile that requires in-kernel enforcement and local folder walls resolves it.
	var env effectivePolicyDatum
	if err := json.Unmarshal(waitForRecAudit(t, rig.audit, id, "run.policy.resolve", "success").Data, &env); err != nil {
		t.Fatalf("read the parent's envelope: %v", err)
	}
	env.Kernel = &types.KernelControls{Enforce: types.KernelEnforceOn}
	env.LocalFolders = &types.LocalFolderRules{DenyRemote: true, Deny: []string{"secrets/"}}
	// Two harnesses, so the proxy runs on per-harness tool rules: generation 1's block, Read allowed, in each.
	env.ToolRules = []types.ToolRule{{Tool: "*", Effect: types.ToolHold}, {Tool: "Read", Effect: types.ToolAllow}}
	sets := []types.HarnessToolRules{
		{Harness: "claude-code", Default: types.ToolHold, Rules: []types.ToolRule{{Tool: "Read", Effect: types.ToolAllow}}},
		{Harness: "codex-cli", Default: types.ToolHold, Rules: []types.ToolRule{{Tool: "Read", Effect: types.ToolAllow}}},
	}
	putParentProxyKeys(t, rig.srv, id, map[string]any{"harness_tool_rules": sets})
	// Generation 2, as a revive records it: the same policy in the proxy's form, with one more host denied.
	gen := sidecarPolicy(env.RunPolicySpec, dispatchParams{HarnessToolRules: sets})
	gen.DeniedDomains = append(slices.Clone(gen.DeniedDomains), "revived.example")
	for _, ev := range []types.AuditEvent{
		{ID: uuid.New(), Time: time.Now(), RunID: &id, Action: "run.policy.resolve", Outcome: "success", Data: mustJSON(env)},
		{ID: uuid.New(), Time: time.Now(), RunID: &id, Action: "run.policy.generation", Outcome: "success",
			Data: mustJSON(map[string]any{"generation": 2, "policy": auditablePolicy(gen)})},
	} {
		if err := rig.audit.Record(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	side := &Server{cfg: Config{Store: &childGenStore{childHandlerStore: rig.st, parent: id}, RunConfigKey: rig.srv.cfg.RunConfigKey}}
	enforced, _, ok, _, err := side.runEffectivePolicyGen(ctx, id)
	if err != nil || !ok || enforced.Kernel != nil || enforced.LocalFolders != nil || !slices.Contains(enforced.DeniedDomains, "revived.example") {
		t.Fatalf("the effective policy = %v %v %+v, want generation 2 in the proxy's form", ok, err, enforced.RunPolicySpec)
	}
	parent, err := rig.st.GetRun(ctx, id)
	if err != nil {
		t.Fatalf("read the parent's row: %v", err)
	}
	spec, _, _, refusal := side.childRunParentSide(ctx, parent, governanceCeiling{})
	if refusal != nil {
		t.Fatalf("the parent's side was refused: %d %s", refusal.status, refusal.body.Error)
	}
	if !spec.Kernel.EnforceOn() || !reflect.DeepEqual(spec.LocalFolders, env.LocalFolders) {
		t.Errorf("the parent's side has kernel %+v and local folders %+v, want generation 1's", spec.Kernel, spec.LocalFolders)
	}
	if !slices.Contains(spec.DeniedDomains, "revived.example") {
		t.Errorf("the parent's side denies %v, want generation 2's deny too", spec.DeniedDomains)
	}

	cctx := withChildRunCreate(ctx, &childRunCreate{parent: parent, parentSpec: spec})
	dropped := rig.st.seedRun(govMemberSub, types.RunStarting)
	child := spec
	child.Kernel = nil
	if !rig.srv.refuseChildRunWidening(cctx, dropped, child) {
		t.Fatal("a child without its parent's in-kernel enforcement was not refused")
	}
	rig.waitState(t, dropped.ID, types.RunFailed)
	if hint := rig.st.hint(dropped.ID); !strings.Contains(hint, "kernel") {
		t.Errorf("the refused child's status hint = %q, want it to name kernel", hint)
	}
	// The kept child carries the parent's local folder walls and generation 1's tool rules, as its own dispatch spells them.
	keeps := spec
	keeps.ToolRules = env.ToolRules
	if _, wider := policyWiderAt(keeps, enforced.RunPolicySpec); !wider {
		t.Fatal("the generation's proxy form does not refuse the kept child; the leg would pass on a parent read in that form")
	}
	kept := rig.st.seedRun(govMemberSub, types.RunStarting)
	if rig.srv.refuseChildRunWidening(cctx, kept, keeps) {
		t.Errorf("a child that keeps its parent's local folder walls was refused: %q", rig.st.hint(kept.ID))
	}
}

// putParentProxyKeys sets keys in the run's stored proxy config, as a revive stores the config it sealed.
func putParentProxyKeys(t *testing.T, srv *Server, id uuid.UUID, keys map[string]any) {
	t.Helper()
	ctx := context.Background()
	raw, err := srv.loadRunProxyConfig(ctx, id)
	if err != nil {
		t.Fatalf("read the run's proxy config: %v", err)
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode the run's proxy config: %v", err)
	}
	for k, v := range keys {
		cfg[k] = mustJSON(v)
	}
	if err := srv.storeRunProxyConfig(ctx, id, mustJSON(cfg)); err != nil {
		t.Fatalf("store the run's proxy config: %v", err)
	}
}

// A revive under a restriction added since the parent's dispatch seals the restriction's tool and push rules into the
// per-harness sets and the push base its stored proxy config carries, and records the generation with no run-wide tool or
// push rules. The parent's side reads the sealed rules there, so a child that keeps every one is not refused, and a child
// that drops the restriction's tool rule or its push path is refused at dispatch, its status hint naming the field.
func TestChildRunRevivedParentSealedEntryRules(t *testing.T) {
	rig := newChildHandlerRig(t)
	ctx := context.Background()
	id := rig.parent
	var env effectivePolicyDatum
	if err := json.Unmarshal(waitForRecAudit(t, rig.audit, id, "run.policy.resolve", "success").Data, &env); err != nil {
		t.Fatalf("read the parent's envelope: %v", err)
	}
	// Generation 1: the run-wide rules dispatch resolved, and the per-entry form of them its proxy runs on.
	env.ToolRules = []types.ToolRule{{Tool: "*", Effect: types.ToolHold}}
	env.PushRules = &types.PushRulesSpec{DenyPaths: []string{"ci/**"}, MaxFileSizeMiB: 50}
	entries := perEntryConfig(t)
	infra := []string{"infra/"}
	layers := []sealLayer{restrictionSealLayer(types.Restriction{Name: "locked", Spec: types.RestrictionSpec{
		PushRules: &types.PushRulesOverlay{DenyPaths: &infra},
		ToolRules: &[]types.ToolRule{{Tool: "Bash", Effect: types.ToolDeny}},
	}})}
	sealPerEntryRules(entries, layers)
	putParentProxyKeys(t, rig.srv, id, map[string]any{"harness_tool_rules": entries.HarnessToolRules,
		"push_rule_sets": entries.PushRuleSets, "push_rule_base": entries.PushRuleBase})
	gen := sidecarPolicy(env.RunPolicySpec, dispatchParams{HarnessToolRules: entries.HarnessToolRules, PushRuleSets: entries.PushRuleSets})
	for _, ev := range []types.AuditEvent{
		{ID: uuid.New(), Time: time.Now(), RunID: &id, Action: "run.policy.resolve", Outcome: "success", Data: mustJSON(env)},
		{ID: uuid.New(), Time: time.Now(), RunID: &id, Action: "run.policy.generation", Outcome: "success",
			Data: mustJSON(map[string]any{"generation": 2, "policy": auditablePolicy(gen)})},
	} {
		if err := rig.audit.Record(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	side := &Server{cfg: Config{Store: &childGenStore{childHandlerStore: rig.st, parent: id}, RunConfigKey: rig.srv.cfg.RunConfigKey}}
	parent, err := rig.st.GetRun(ctx, id)
	if err != nil {
		t.Fatalf("read the parent's row: %v", err)
	}
	spec, _, _, refusal := side.childRunParentSide(ctx, parent, governanceCeiling{})
	if refusal != nil {
		t.Fatalf("the parent's side was refused: %d %s", refusal.status, refusal.body.Error)
	}
	if effectiveToolEffect(spec.ToolRules, "Bash") != types.ToolDeny || spec.PushRules == nil || !slices.Contains(spec.PushRules.DenyPaths, "infra/") {
		t.Fatalf("the parent's side has tool rules %+v and push rules %+v, want the sealed Bash deny and infra/ path", spec.ToolRules, spec.PushRules)
	}

	// The child as its own dispatch seals it under the same restriction.
	push := *env.PushRules
	push.DenyPaths = slices.Clone(push.DenyPaths)
	own := types.RunPolicySpec{ToolRules: slices.Clone(env.ToolRules), PushRules: &push}
	sealPolicy(&own, layers)
	keeps := spec
	keeps.ToolRules, keeps.PushRules = own.ToolRules, own.PushRules
	cctx := withChildRunCreate(ctx, &childRunCreate{parent: parent, parentSpec: spec})
	kept := rig.st.seedRun(govMemberSub, types.RunStarting)
	if rig.srv.refuseChildRunWidening(cctx, kept, keeps) {
		t.Errorf("a child that keeps every sealed rule was refused: %q", rig.st.hint(kept.ID))
	}
	dropTool, dropPush := keeps, keeps
	dropTool.ToolRules, dropPush.PushRules = env.ToolRules, env.PushRules
	// Generation 1's rules alone, the parent's side before the sealed read, let both through.
	unsealed := childRunParentPolicy(env.RunPolicySpec, &gen, childRunParentConfig{})
	for field, child := range map[string]types.RunPolicySpec{"tool_rules": dropTool, "push_rules": dropPush} {
		if _, wider := policyWiderAt(child, unsealed); wider {
			t.Fatalf("generation 1's rules already refuse the child without the sealed %s; the test does not pin the sealed read", field)
		}
		run := rig.st.seedRun(govMemberSub, types.RunStarting)
		if !rig.srv.refuseChildRunWidening(cctx, run, child) {
			t.Errorf("a child without the sealed %s was not refused", field)
			continue
		}
		rig.waitState(t, run.ID, types.RunFailed)
		if hint := rig.st.hint(run.ID); !strings.Contains(hint, field) {
			t.Errorf("the refused child's status hint = %q, want it to name %s", hint, field)
		}
	}
}
