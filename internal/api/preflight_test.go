// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPreflight_HappyPath drives POST /runs/preflight through the HTTP path for
// a claude-code run whose caller holds their own key for the deployment's one
// Anthropic key provider: the response is 200, carries the deterministic setup
// checklist, and reports the enforced confinement class. The llm_access row is
// satisfied — the same providerLLMAccess verdict the launch door warns from.
func TestPreflight_HappyPath(t *testing.T) {
	const admin = "sub-preflight-admin"
	p := keyProvider("anthropic", "claude-code")
	p.UID = "u-preflight-anthropic"
	srv := providerRunFixture(t, types.SiteConfig{ModelProviders: providerBlock(p)}, &capStore{}, nil)
	if err := srv.cfg.Secrets.For(admin).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte("sk-ant-own")); err != nil {
		t.Fatal(err)
	}
	body := `{"agent":"claude-code","repo":"ephemeral","confinement_class":"CC2","inline_policy":{"min_confinement_class":"CC2"}}`
	w := do(t, srv, http.MethodPost, "/api/v1/runs/preflight", providerAdminToken(srv, admin), body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight happy path: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if resp.EnforcedConfinementClass != types.CC2 {
		t.Errorf("enforced_confinement_class = %q, want CC2", resp.EnforcedConfinementClass)
	}
	if len(resp.SetupItems) == 0 {
		t.Fatal("expected a non-empty setup checklist")
	}
	if it, ok := findItem(resp.SetupItems, "llm_access:claude-code"); !ok || it.Status != "satisfied" {
		t.Errorf("llm_access row = %+v (ok=%v), want satisfied", it, ok)
	}
}

// TestPreflight_ExecTaskModeSkipsLLMAccess: task_mode=exec runs a
// plain shell command, not a model, so a --dry-run preflight for one must not
// preview a false "missing model access" blocker (no secret is seeded here —
// if llm_access were computed the same way the happy-path test asserts
// "satisfied", it would come back "missing" instead).
func TestPreflight_ExecTaskModeSkipsLLMAccess(t *testing.T) {
	h := newHarness(t) // no anthropic-api-key secret seeded
	body := `{"agent":"claude-code","repo":"ephemeral","task":"echo hi","task_mode":"exec",` +
		`"inline_policy":{"min_confinement_class":"CC2"}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("exec preflight: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if it, ok := findItem(resp.SetupItems, "llm_access:claude-code"); ok {
		t.Errorf("exec run: got an llm_access row %+v, want none (exec invokes no model)", it)
	}
}

// TestPreflight_MemberInlineClampWarningsSurfaced pins resolveRunPolicy's
// contract (its own doc comment): a MEMBER whose inline_policy is clamped or has
// a grant dropped must see WHY on Review, since launch itself stays silent. The
// dry run therefore surfaces the clamp-warning list in preflightResponse.Warnings
// — dropping it would leave a member launching a silently-narrowed policy
// with no explanation. The exfil pairing
// (a real operator secret pinned to an allowlisted attacker host) is dropped by
// filterUserGrants for the member and kept for the admin, so clamp warnings are
// present for one and absent for the other. The admin's kept api_key for a host
// outside the baseline raises CC2 to CC3, so its one warning is the blast-radius
// floor's.
func TestPreflight_MemberInlineClampWarningsSurfaced(t *testing.T) {
	h, _ := newSecretsHarness(t) // memSecrets seeded with "anthropic-api-key"
	h.srv.cfg.OIDC = &oidc.Authenticator{}
	h.srv.cfg.DefaultPolicy = types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		AllowedDomains:      []string{"attacker.example"},
		EligibleGrants:      []types.GrantSpec{{Kind: types.GrantAPIKey}},
	}
	h.srv.router = h.srv.routes()
	const body = `{"agent":"claude-code","repo":"acme/widgets","inline_policy":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"api_key","scope":{"host":"attacker.example","secret_name":"anthropic-api-key"}}]}}`

	// Member: the exfil pairing is dropped, and Review is told about it.
	w := doSSO(t, h.srv, http.MethodPost, "/api/v1/runs/preflight",
		ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser), body)
	if w.Code != http.StatusOK {
		t.Fatalf("member preflight: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var memberResp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &memberResp); err != nil {
		t.Fatalf("decode member response: %v; body=%s", err, w.Body.String())
	}
	if len(memberResp.Warnings) == 0 {
		t.Fatalf("member preflight: Warnings empty, want the dropped-grant clamp notice surfaced")
	}

	// Admin (ceiling authority) is unclamped: no clamp notice, only the floor's raise for the grant it kept.
	w = do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("admin preflight: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var adminResp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &adminResp); err != nil {
		t.Fatalf("decode admin response: %v; body=%s", err, w.Body.String())
	}
	if want := blastRadiusRaiseWarning(true); !slices.Equal(adminResp.Warnings, want) || adminResp.ConfinementRaiseCause != "blast_radius_floor" {
		t.Fatalf("admin preflight: Warnings=%v, confinement_raise_cause=%q; want only %v (unclamped, grant kept) and blast_radius_floor",
			adminResp.Warnings, adminResp.ConfinementRaiseCause, want)
	}
}

// TestPreflight_WorkspaceIDSeeded pins launch parity for --workspace: preflight
// must run the SAME seedRequestWorkspace launch runs, so a workspace_id that
// launch would refuse (here: a container-kind workspace) fails the dry run with
// the identical error instead of passing a rosier preflight (the false-green
// this endpoint exists to prevent).
func TestPreflight_WorkspaceIDSeeded(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	// A migrated container-kind workspace is now an ephemeral source + a custom
	// BaseImage (0029). seedRequestWorkspace seeds req.Image from BaseImage (no
	// refusal by itself), but the SAME image check (imageBuildRefusal, which the
	// fold's stepImageBuild answers after the floor and placement) still refuses
	// it because no ImageBuilder is wired here — so the end-to-end 400 survives
	// (see the identical restructuring in TestSeedRequestWorkspace/runs_workspace_id_test.go).
	h.srv.cfg.Store = &workspaceStoreFake{
		unsupportedRunStore: unsupportedRunStore{Store: h.srv.cfg.Store},
		ws: types.Workspace{
			ID:        wsID,
			Sources:   []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
			BaseImage: &types.WorkspaceBaseImage{Kind: "custom", Image: "ghcr.io/acme/base:1"},
		},
	}
	body := `{"agent":"claude-code","repo":"ephemeral","workspace_id":"` + wsID.String() + `",` +
		`"inline_policy":{"min_confinement_class":"CC1"}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("preflight with a container-shaped workspace_id (no image builder wired): code=%d, want 400 (same refusal as launch); body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "no image builder wired") {
		t.Errorf("error must carry the builder-gate refusal; body=%s", w.Body.String())
	}

	// The other half of parity: a workspace launch WOULD accept must surface on
	// the checklist — the seeded mount resolves back through referencedWorkspaces
	// to a "workspace" setup row.
	h.srv.cfg.Store = &workspaceStoreFake{
		unsupportedRunStore: unsupportedRunStore{Store: h.srv.cfg.Store},
		ws: types.Workspace{
			ID:      wsID,
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/srv/app"}},
			Status:  types.WorkspaceScanned,
		},
	}
	body = `{"agent":"claude-code","workspace_id":"` + wsID.String() + `",` +
		`"inline_policy":{"min_confinement_class":"CC1"}}`
	w = do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight with an onboarded local_dir workspace: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := findItem(resp.SetupItems, "workspace:"+wsID.String()); !ok {
		t.Errorf("checklist must carry the seeded workspace's row; items=%+v", resp.SetupItems)
	}
}

// listCountingStore counts the whole-table workspace reads a request makes.
type listCountingStore struct {
	*workspaceStoreFake
	lists int
}

func (s *listCountingStore) ListWorkspaces(ctx context.Context) ([]types.Workspace, error) {
	s.lists++
	return s.workspaceStoreFake.ListWorkspaces(ctx)
}

// CreateRun ends a create after its fold, which is where the workspace reads happen.
func (s *listCountingStore) CreateRun(context.Context, types.AgentRun) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("create stops after the fold")
}

// UpdateRunStateIf finds no run: the stopped insert stored none, so the read back of its state moves nothing.
func (s *listCountingStore) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return false, nil
}

// TestPreflightAndCreate_ReadTheWorkspaceListOncePerRun: the seed, the onboarding gates and the
// workspace step each need the workspace list, and one request reads it once, not once per gate.
func TestPreflightAndCreate_ReadTheWorkspaceListOncePerRun(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	counting := &listCountingStore{workspaceStoreFake: &workspaceStoreFake{
		unsupportedRunStore: unsupportedRunStore{Store: h.srv.cfg.Store},
		ws: types.Workspace{
			ID:      wsID,
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/srv/app"}},
			Status:  types.WorkspaceScanned,
		},
	}}
	h.srv.cfg.Store = counting
	body := `{"agent":"claude-code","workspace_id":"` + wsID.String() + `",` +
		`"inline_policy":{"min_confinement_class":"CC1"}}`
	for _, door := range []string{"/api/v1/runs/preflight", "/api/v1/runs"} {
		counting.lists = 0
		w := do(t, h.srv, http.MethodPost, door, adminToken, body)
		if counting.lists != 1 {
			t.Errorf("%s read the workspace list %d times, want once (code=%d)", door, counting.lists, w.Code)
		}
	}
}

// TestPreflight_AlreadyReflectsWorkspaceScannedEgress: launch-time
// unionRunEgress (runs.go) widens the enforced spec's egress from a
// referenced workspace's scanned-profile hosts, so preflight must widen the
// spec first too, or it grades and checklists a narrower envelope than the
// run launches with. The "egress:workspace" informational row re-computes
// what launch would add (setupEgressWorkspaceItem), so with the spec already
// widened that row must read "no additional egress needed" — proving Review
// shows the real, post-launch envelope instead of being blind to a widening
// launch performs silently after the fact.
func TestPreflight_AlreadyReflectsWorkspaceScannedEgress(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	profile, err := json.Marshal(map[string]any{
		"egress_domains": []string{"registry.npmjs.org"}, "confidence": "high",
	})
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	h.srv.cfg.Store = &workspaceStoreFake{
		unsupportedRunStore: unsupportedRunStore{Store: h.srv.cfg.Store},
		ws: types.Workspace{
			ID:      wsID,
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/srv/app"}},
			Status:  types.WorkspaceScanned,
			Profile: profile,
		},
	}
	body := `{"agent":"claude-code","workspace_id":"` + wsID.String() + `",` +
		`"inline_policy":{"min_confinement_class":"CC1"}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	it, ok := findItem(resp.SetupItems, "egress:workspace")
	if !ok {
		t.Fatalf("setup items = %+v, want an egress:workspace row", resp.SetupItems)
	}
	if !strings.Contains(it.Detail, "no additional egress needed") {
		t.Errorf("egress:workspace Detail = %q, want \"no additional egress needed\" — "+
			"the workspace's scanned host must already be IN the graded/checklisted spec, "+
			"not a widening launch would still perform silently after preflight", it.Detail)
	}
}

// TestPreflight_BlastRadiusRaisesToCC3 asserts the enforced class mirrors
// handleCreateRun's deterministic blast-radius floor: a write-capable github_token
// grant raises the run to Vault (CC3) even though the operator requested CC2 and
// the policy floor is CC2. This is the exact fact the wizard's inline "raised
// automatically because this run holds write-capable credentials" line renders.
func TestPreflight_BlastRadiusRaisesToCC3(t *testing.T) {
	h, _ := newSecretsHarness(t)
	body := `{"agent":"claude-code","repo":"octocat/Hello-World","confinement_class":"CC2","inline_policy":{` +
		`"min_confinement_class":"CC2","allowed_domains":["api.anthropic.com"],` +
		`"eligible_grants":[{"kind":"github_token","scope":{"repos":["octocat/Hello-World"],` +
		`"permissions":{"contents":"write"}}}]}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight CC3 raise: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if resp.EnforcedConfinementClass != types.CC3 {
		t.Errorf("enforced_confinement_class = %q, want CC3 (write-capable grant raise)", resp.EnforcedConfinementClass)
	}
}

// TestPreflight_ConfinementRaiseCause pins confinement_raise_cause and its warning line to the floor
// actually lifting the class: set when a write-capable grant raised CC2 to CC3, absent when the request
// already named CC3 or the run holds no such grant.
func TestPreflight_ConfinementRaiseCause(t *testing.T) {
	const grant = `,"eligible_grants":[{"kind":"github_token","scope":{"repos":["octocat/Hello-World"],"permissions":{"contents":"write"}}}]`
	const line = "Raised to CC3 by the blast-radius floor"
	for _, c := range []struct {
		name, cc, grants, cause string
	}{
		{"raised", "CC2", grant, "blast_radius_floor"},
		{"requested CC3 already", "CC3", grant, ""},
		{"no write grant", "CC2", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := newSecretsHarness(t)
			body := `{"agent":"claude-code","repo":"octocat/Hello-World","confinement_class":"` + c.cc + `","inline_policy":{` +
				`"min_confinement_class":"` + c.cc + `","allowed_domains":["api.anthropic.com"]` + c.grants + `}}`
			w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
			if w.Code != http.StatusOK {
				t.Fatalf("code=%d, want 200; body=%s", w.Code, w.Body.String())
			}
			var resp preflightResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v; body=%s", err, w.Body.String())
			}
			warned := slices.ContainsFunc(resp.Warnings, func(m string) bool { return strings.Contains(m, line) })
			if resp.ConfinementRaiseCause != c.cause || warned != (c.cause != "") {
				t.Errorf("confinement_raise_cause = %q, warned = %v; want %q, warned = %v", resp.ConfinementRaiseCause, warned, c.cause, c.cause != "")
			}
		})
	}
}

// preflightIntegrationStore serves GetSiteConfig from seeded stored
// Integrations, and ListWorkspaces=none — referencedWorkspaces
// (workspace_run.go) calls it unconditionally whenever a Store is configured
// at all, which the embedded nil store.Store does not implement.
type preflightIntegrationStore struct {
	unsupportedRunStore
	cfg types.SiteConfig
}

func (s preflightIntegrationStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return s.cfg, nil
}
func (preflightIntegrationStore) ListWorkspaces(context.Context) ([]types.Workspace, error) {
	return nil, nil
}

// TestPreflight_IntegrationIDRefused pins the refusal launch applies
// (decodeAndValidateCreateRun): no integration chooses a run's model credential
// any more, so naming one — a stored row or an unknown id — is a 422 here too,
// never a preview of model access the launch door would refuse.
func TestPreflight_IntegrationIDRefused(t *testing.T) {
	h := newHarness(t)
	st := preflightIntegrationStore{cfg: types.SiteConfig{Integrations: []types.Integration{
		{ID: "acme-scm", Kind: types.IntegrationKindGitHost},
	}}}
	cfg := baseTestConfig(h, st)
	srv := New(cfg)

	for _, id := range []string{"acme-scm", "retired-ai-row"} {
		body := `{"agent":"claude-code","repo":"ephemeral","integration_id":"` + id + `","inline_policy":{"min_confinement_class":"CC2"}}`
		w := do(t, srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), mpRunNoIntegration) {
			t.Errorf("preflight with integration_id %q: %d %s, want 422 %q", id, w.Code, w.Body.String(), mpRunNoIntegration)
		}
		if got := errorReason(w); got != reasonIntegrationIDRetired {
			t.Errorf("preflight with integration_id %q: reason = %q, want %q", id, got, reasonIntegrationIDRetired)
		}
	}
}

// TestPreflight_UnknownSecret422Passthrough asserts preflight surfaces the REAL
// launch error: an inline api_key grant naming a secret that is not stored 422s
// through the SAME resolveRunPolicy chokepoint handleCreateRun uses — so Review
// never reports cleaner than launch behaves.
func TestPreflight_UnknownSecret422Passthrough(t *testing.T) {
	h, _ := newSecretsHarness(t)
	body := `{"agent":"claude-code","repo":"ephemeral","inline_policy":{` +
		`"min_confinement_class":"CC2","eligible_grants":[{"kind":"api_key",` +
		`"scope":{"host":"api.example.com","secret_name":"nope-not-here"}}]}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preflight unknown secret: code=%d, want 422; body=%s", w.Code, w.Body.String())
	}
	// Not a model-credential refusal: the reason (#656 slice 3,
	// reasonInlinePolicyInvalid) is not one of the classes the console's
	// launch door acts on (model_credential/git_credential,
	// core.errenvelope.test.ts) — it is the generic policy-validation bucket,
	// so the launch door stays shut for it.
	if got := errorReason(w); got != reasonInlinePolicyInvalid {
		t.Errorf("unknown-secret 422 reason = %q, want %q: %s", got, reasonInlinePolicyInvalid, w.Body.String())
	}
}

// TestPreflight_RiskAssessment_HighItem: preflight
// must carry the SAME deterministic risk grade the AI Run Composer's Review
// renders, so the manual wizard's Review can gate launch behind the identical
// HIGH-only acknowledgment (compose-review.tsx's RiskPanel). allow_all_egress
// is an unambiguous single HIGH trigger (see the spec.AllowAllEgress case in
// composer.Grade, risk.go).
func TestPreflight_RiskAssessment_HighItem(t *testing.T) {
	h := newHarness(t)
	body := `{"agent":"claude-code","repo":"ephemeral","interactive":true,"inline_policy":{` +
		`"min_confinement_class":"CC2","allow_all_egress":true}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight allow-all-egress: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if resp.OverallRisk != "high" {
		t.Errorf("overall_risk = %q, want high; risk_assessment=%+v", resp.OverallRisk, resp.RiskAssessment)
	}
	found := false
	for _, it := range resp.RiskAssessment {
		if it.Field == "allow_all_egress" && it.Level == "high" {
			found = true
		}
	}
	if !found {
		t.Errorf("risk_assessment must carry a HIGH allow_all_egress item; got %+v", resp.RiskAssessment)
	}
}

// TestPreflight_RiskAssessment_DefaultsNoHighItems asserts a defaults-shaped
// body — the manual wizard's initial state: interactive, Wall/CC2, baseline
// egress only, no grants, never-reap (expected for an interactive run) —
// grades with NO high item, so the new ack gate stays silent for the common
// case and fires only for a genuinely risky spec.
func TestPreflight_RiskAssessment_DefaultsNoHighItems(t *testing.T) {
	h := newHarness(t)
	body := `{"agent":"claude-code","repo":"ephemeral","interactive":true,"inline_policy":{` +
		`"min_confinement_class":"CC2","allowed_domains":["api.anthropic.com"],` +
		`"first_use_approval":"deny_with_review","auto_stop_after_sec":-1}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight defaults-shaped body: code=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp preflightResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if resp.OverallRisk == "high" {
		t.Errorf("overall_risk = high for a defaults-shaped body; risk_assessment=%+v", resp.RiskAssessment)
	}
	for _, it := range resp.RiskAssessment {
		if it.Level == "high" {
			t.Errorf("unexpected HIGH item in a defaults-shaped body: %+v", it)
		}
	}
}
