// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The written policy sets every inspection field, the validator accepts it, and it carries nothing a person wrote.
func TestAssistantRunPolicy(t *testing.T) {
	spec := assistantRunPolicy(types.CC2)
	li := spec.LLMInspection
	if li == nil {
		t.Fatal("no inspection block")
	}
	want := types.LLMInspectionSpec{Mode: "block", DetectSecrets: true, DetectSecretPatterns: true, OnScannerError: "block",
		RequireInspectableLLM: true, InterceptTLS: true, BlockMinSeverity: "low", MaxScanBytes: 1048576}
	gotJSON, _ := json.Marshal(li)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("LLMInspection = %s, want %s", gotJSON, wantJSON)
	}
	if err := validateLLMInspection(spec); err != nil {
		t.Errorf("validateLLMInspection = %v, want nil", err)
	}
	if spec.MinConfinementClass != types.CC2 || spec.AutoStopAfterSec != 7200 || len(spec.AllowedDomains) != 0 || spec.AllowedDomains == nil {
		t.Errorf("policy = %+v, want CC2, 7200 s and an empty allow-list", spec)
	}
	if len(spec.WorkspaceMounts) != 0 || len(spec.EligibleGrants) != 0 || len(spec.WorkspaceRepos) != 0 {
		t.Errorf("policy carries mounts, repositories or grants: %+v", spec)
	}
}

func TestAssistantRunPayloadOK(t *testing.T) {
	ev := func(kind, payload string) assistantRunEvent {
		return assistantRunEvent{Kind: kind, Payload: json.RawMessage(payload)}
	}
	cases := []struct {
		name string
		ev   assistantRunEvent
		want bool
	}{
		{"no payload", ev(types.AssistantEventText, ""), true},
		{"object", ev(types.AssistantEventText, `{"text":"hi"}`), true},
		{"not an object", ev(types.AssistantEventText, `"hi"`), false},
		{"a state naming a turn", ev(types.AssistantEventState, `{"turn":"reset"}`), false},
		{"a state of its own", ev(types.AssistantEventState, `{"state":"ready"}`), true},
		{"records the server alone writes", ev(types.AssistantEventState, `{"state":"records","records":[]}`), false},
		{"records on a text event", ev(types.AssistantEventText, `{"text":"hi","records":[]}`), false},
	}
	for _, c := range cases {
		if got := assistantRunPayloadOK(c.ev); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// Counts are runs, not rows, per host and decision: a host one run reached and another was refused prints twice.
func TestAssistantHostCountsOf(t *testing.T) {
	r1, r2, r3 := uuid.New(), uuid.New(), uuid.New()
	rows := []store.RunHostDecision{
		{RunID: r1, Host: "a.example", Decision: "allow"}, {RunID: r1, Host: "a.example", Decision: "allow"},
		{RunID: r2, Host: "a.example", Decision: "allow"}, {RunID: r3, Host: "a.example", Decision: "deny"},
		{RunID: r2, Host: "b.example", Decision: "deny"},
	}
	got := assistantHostCountsOf(rows)
	want := []assistant.HostCount{{Host: "a.example", Decision: "allow", Count: 2}, {Host: "a.example", Decision: "deny", Count: 1},
		{Host: "b.example", Decision: "deny", Count: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

func TestAssistantTargetPairing(t *testing.T) {
	if assistantStaticKind(types.AssistantTarget{Kind: types.AssistantTargetUnit}) != govKindUnit ||
		assistantStaticKind(types.AssistantTarget{Kind: types.AssistantTargetChange}) != "" {
		t.Error("assistantStaticKind reads the wrong kinds")
	}
	if got := assistantToolNames(types.AssistantReview); len(got) != 8 || slices.Contains(got, "draft") || slices.Contains(got, "build_files") {
		t.Errorf("review tools = %v, want eight with neither draft nor build_files anywhere", got)
	}
	if got := assistantToolNames(types.AssistantCompose); len(got) != 10 || !slices.Contains(got, "draft") || !slices.Contains(got, "build_files") {
		t.Errorf("compose tools = %v, want ten with draft and build_files", got)
	}
	set := &types.AssistantSettings{NeverSentKinds: []string{govKindUnit}}
	if assistantNeverSent(set, govKindUnit) == nil || assistantNeverSent(set, "other") != nil || assistantNeverSent(nil, govKindUnit) != nil ||
		assistantNeverSent(set, "") != nil {
		t.Error("assistantNeverSent refuses the wrong kinds")
	}
}

// Dispatch pins the run's proxy to the binding's model, whatever the ceiling allowed.
func TestAssistantDispatchPinsTheBindingModel(t *testing.T) {
	srv := &Server{}
	l := assistantLaunch{token: "tok", cc: types.CC2, model: "claude-sonnet-x", policy: assistantRunPolicy(types.CC2),
		dc: dispatchCeiling{modelLimit: allowedModelsLimit{models: []string{"claude-sonnet-x", "claude-opus-x"}}}}
	dc, params := srv.assistantDispatchArgs(l)
	if !slices.Equal(dc.modelLimit.models, []string{"claude-sonnet-x"}) {
		t.Errorf("model limit = %v, want only the binding's model", dc.modelLimit.models)
	}
	if !slices.Equal(l.dc.modelLimit.models, []string{"claude-sonnet-x", "claude-opus-x"}) {
		t.Errorf("the launch's own ceiling was changed: %v", l.dc.modelLimit.models)
	}
	if params.RunToken != "tok" || params.Policy.MinConfinementClass != types.CC2 {
		t.Errorf("params = %+v", params)
	}
}

// The seal refuses a provider that defers inspection on an assistant run, and on a run it could not check: a
// failed session read refuses, never passes. A run with no session row keeps its route.
func TestAssistantSealFailsClosed(t *testing.T) {
	p := testGatewayProvider()
	p.GatewayIdentity.Inspection = types.GatewayInspectionGateway
	cases := []struct {
		name    string
		session bool
		readErr error
		want    bool
	}{
		{"not an assistant run", false, nil, true},
		{"an assistant run", true, nil, false},
		{"the session read fails", false, errors.New("store down"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAssistantFake(types.SiteConfig{})
			srv, h := assistantSessionServer(t, f)
			run, err := f.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: "sub-seal", State: types.RunStarting})
			if err != nil {
				t.Fatal(err)
			}
			if c.session {
				f.seed(assistantLiveSession("sub-seal", &run.ID, types.AssistantBinding{}))
			}
			f.runIDsErr = c.readErr
			var d providerDispatch
			if got := srv.takeProviderGatewayRoute(context.Background(), run, &d, p, llmTransport{}); got != c.want {
				t.Fatalf("route kept = %v, want %v", got, c.want)
			}
			if refused := len(govCovAudits(h, "run.create")) > 0; refused == c.want {
				t.Errorf("run.create refusal audited = %v, want %v", refused, !c.want)
			}
		})
	}
}

// A member cannot ask for the assistant's own task: it is set by the server alone.
func TestAssistantRunTaskIsReserved(t *testing.T) {
	h := newHarness(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", strings.NewReader(`{"agent":"claude-code","task":"`+assistantRunTask+`"}`))
	w := httptest.NewRecorder()
	if _, _, _, _, ok := h.srv.decodeAndValidateCreateRun(w, r); ok {
		t.Fatalf("a member create with the assistant's task was accepted: %d %s", w.Code, w.Body)
	}
	if w.Code != http.StatusBadRequest || errorReason(w) != reasonRunTaskReserved {
		t.Errorf("refusal = %d %s, want 400 %s", w.Code, w.Body, reasonRunTaskReserved)
	}
}

// The assistant's run clones nothing. Its row carries what newStepRun writes for every Wardyn-launched step plus
// only the binding's provider and the session lifetime, so no repository, workspace or source; its dispatch carries
// only the run token, the configured image and the policy Wardyn wrote; and the sandbox env holds no clone or Git
// grant variable. The createRun and launcher censuses list assistant_run.go as cloning nothing on this ground.
func TestAssistantRunClonesNothing(t *testing.T) {
	// The closure assistantNewRun hands newStepRun sets exactly these fields of the row.
	f, err := parser.ParseFile(token.NewFileSet(), "assistant_run.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var set []string
	found := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "assistantNewRun" {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || assistantCallee(call) != "newStepRun" {
				return true
			}
			found = true
			lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
			if !ok {
				t.Errorf("newStepRun's last argument is %T, want the closure that sets the row", call.Args[len(call.Args)-1])
				return false
			}
			for _, st := range lit.Body.List {
				as, ok := st.(*ast.AssignStmt)
				if !ok {
					t.Errorf("the row closure holds a %T, want assignments only", st)
					continue
				}
				for _, lhs := range as.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok {
						set = append(set, sel.Sel.Name)
					}
				}
			}
			return false
		})
	}
	slices.Sort(set)
	if !found || !slices.Equal(set, []string{"AutoStopAfterSec", "ModelProviderID"}) {
		t.Errorf("assistantNewRun's newStepRun call found = %v, setting %v, want only AutoStopAfterSec and ModelProviderID", found, set)
	}

	// The run it creates for a signed-in member, as the scan lane's tests drive theirs.
	srv, _, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Runner = &fakeRunner{}
	bind := types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"}
	l, err := srv.assistantNewRun(govMemberCtx([]string{"eng"}, false), "bob@corp.example", bind)
	if err != nil {
		t.Fatalf("assistantNewRun: %v", err)
	}
	run := l.run
	if run.Repo != "" || run.WorkspaceID != nil || len(run.WorkspaceIDs) != 0 || run.SourceID != nil || run.WorkspacePath != "" {
		t.Errorf("the run row names a repository, workspace or source: repo %q, workspace %v %v, source %v, path %q",
			run.Repo, run.WorkspaceID, run.WorkspaceIDs, run.SourceID, run.WorkspacePath)
	}
	if run.ModelProviderID != bind.ProviderID || run.AutoStopAfterSec != assistantRunLifetimeSec || run.Task != assistantRunTask {
		t.Errorf("the run row = provider %q, auto stop %d, task %q; want %q, %d, %q",
			run.ModelProviderID, run.AutoStopAfterSec, run.Task, bind.ProviderID, assistantRunLifetimeSec, assistantRunTask)
	}

	_, params := srv.assistantDispatchArgs(l)
	want := dispatchParams{RunToken: l.token, Image: agentImage("claude-code", srv.cfg.AgentImages), Policy: assistantRunPolicy(l.cc)}
	if !reflect.DeepEqual(params, want) {
		t.Errorf("dispatch params = %+v, want only the run token, the configured image and the policy Wardyn wrote", params)
	}
	env := map[string]string{}
	applyRepoCloneEnv(env, run, params.Policy)
	applyDispatchModeEnv(env, run, params)
	if env["WARDYN_ASSISTANT"] != "1" {
		t.Errorf("sandbox env = %v, want WARDYN_ASSISTANT=1", env)
	}
	for k := range env {
		if strings.Contains(k, "REPO") || strings.Contains(k, "GIT") || strings.Contains(k, "GRANT") || k == "WARDYN_SCAN_ONLY" {
			t.Errorf("sandbox env carries %s=%s, a clone, Git or grant variable", k, env[k])
		}
	}
}

// assistantCallee is the method or function name call invokes, "" for any other callee.
func assistantCallee(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name
	case *ast.Ident:
		return fn.Name
	}
	return ""
}

// A create naming a workspace or a repository answers 400 before anything is read or made: the assistant run has no
// repository to clone.
func TestAssistantCreateRefusesRepositoryFields(t *testing.T) {
	site, _ := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-repo-" + uuid.NewString()
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	const target = `"purpose":"compose","target":{"kind":"template"},"preview_digest":"x"`
	for _, field := range []string{`"workspace_id":"` + uuid.NewString() + `"`, `"repo":"acme/widgets"`} {
		wantReason(t, doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie, `{`+target+`,`+field+`}`),
			http.StatusBadRequest, reasonInvalidRequestBody)
	}
	if f.reads() != 0 || len(f.sessions) != 0 {
		t.Errorf("a refused create read %d sign-in records and made %d sessions", f.reads(), len(f.sessions))
	}
}

// assistantRulesStore is the scan lane's store with the organisation's agent rules.
type assistantRulesStore struct {
	*govEscapeStore
	rules []types.AgentRules
}

func (s *assistantRulesStore) ListAgentRules(context.Context) ([]types.AgentRules, error) {
	return slices.Clone(s.rules), nil
}

func (s *assistantRulesStore) PutAgentRules(context.Context, types.AgentRules, int) (types.AgentRules, error) {
	return types.AgentRules{}, errors.New("read-only")
}

func (s *assistantRulesStore) DeleteAgentRules(context.Context, string, int) (types.AgentRules, error) {
	return types.AgentRules{}, errors.New("read-only")
}

// An assistant run meets the organisation's rules for Claude Code as any run does: a rule that narrows the policy
// narrows the one dispatched, which keeps the assistant's own prompt inspection, and a rule the run cannot meet
// refuses the start with the status and reason a run gets, before any run is created.
func TestAssistantRunMeetsTheAgentRules(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Runner = &fakeRunner{}
	rs := &assistantRulesStore{govEscapeStore: st}
	srv.cfg.Store = rs
	bind := types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"}
	ctx := govMemberCtx([]string{"eng"}, false)

	rs.rules = []types.AgentRules{claudeRules(types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")})}
	l, err := srv.assistantNewRun(ctx, "bob@corp.example", bind)
	if err != nil {
		t.Fatalf("assistantNewRun with a narrowing rule: %v", err)
	}
	_, params := srv.assistantDispatchArgs(l)
	if !slices.Contains(params.Policy.DeniedDomains, "evil.example.com") || len(params.Policy.AllowedDomains) != 0 || params.Policy.AllowAllEgress {
		t.Errorf("dispatched policy denies %v, allows %v (all %v), want the rule's deny on an empty allowlist",
			params.Policy.DeniedDomains, params.Policy.AllowedDomains, params.Policy.AllowAllEgress)
	}
	if !reflect.DeepEqual(params.Policy.LLMInspection, assistantRunPolicy(l.cc).LLMInspection) {
		t.Errorf("dispatched inspection = %+v, want the assistant's own", params.Policy.LLMInspection)
	}

	rs.rules = []types.AgentRules{innerRule(innerWalls("", types.InnerApprovalsWardyn))}
	st.mu.Lock()
	runs := len(st.runs)
	st.mu.Unlock()
	_, err = srv.assistantNewRun(ctx, "bob@corp.example", bind)
	if err == nil {
		t.Fatal("a rule the run cannot meet started the assistant")
	}
	if ref := srv.assistantLaunchRefusal(err); ref.status != http.StatusUnprocessableEntity || ref.reason != reasonAgentRulesConflict {
		t.Errorf("refusal = %d %s %q, want 422 %s", ref.status, ref.reason, ref.msg, reasonAgentRulesConflict)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.runs) != runs {
		t.Errorf("the refused start created %d runs", len(st.runs)-runs)
	}
}

// The insert's refusal at the person's limit, counted under the lock on them, answers as the count before the
// insert does: the step run's max_concurrent_runs error, which an assistant start answers as its run limit. Any
// other insert error is left as it is.
func TestStepRunInsertRefusalAtThePersonsLimit(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Store = &quotaStore{govEscapeStore: st}
	ceiling := governanceCeiling{Unit: &ResolvedUnit{Name: "eng"}, Limits: types.GovernanceLimits{MaxConcurrentRuns: 1}}
	err := srv.stepRunInsertRefusal(context.Background(), ceiling, &store.ConcurrentRunLimitError{Limit: 1, Active: 1})
	if !errors.Is(err, errRecordCeilingLimit) || !strings.Contains(err.Error(), "too many runs at once (max 1)") {
		t.Errorf("the insert's refusal = %v, want the max_concurrent_runs sentence", err)
	}
	if ref := srv.assistantLaunchRefusal(errors.Join(errors.New("create assistant run"), err)); ref.status != http.StatusConflict || ref.reason != reasonAssistantAtRunLimit {
		t.Errorf("the assistant's answer = %d %s, want 409 %s", ref.status, ref.reason, reasonAssistantAtRunLimit)
	}
	other := errors.New("store down")
	if got := srv.stepRunInsertRefusal(context.Background(), ceiling, other); got != other {
		t.Errorf("another insert error = %v, want it unchanged", got)
	}
	run, _, err := srv.newStepRun(govMemberCtx([]string{"eng"}, false), uuid.New(), "bob@corp.example", assistantRunTask, types.CC2,
		stepRunGoverned(ceiling, false, true), nil)
	if err != nil || run.ConcurrentRunLimit != 1 {
		t.Errorf("a counted step run carries limit %d (%v), want 1 for the insert to hold", run.ConcurrentRunLimit, err)
	}
}

// limitInsertStore refuses every insert at the person's limit, as the counted insert does for the losing start.
type limitInsertStore struct{ *govEscapeStore }

func (limitInsertStore) CreateRun(context.Context, types.AgentRun) (types.AgentRun, error) {
	return types.AgentRun{}, &store.ConcurrentRunLimitError{Limit: 1, Active: 1}
}

// assistantRevokeSpy records each release of a run identity and whether its context was still usable. It fails
// the first fail releases, and records whether owed (when set) held the run's owed revoke at each release.
type assistantRevokeSpy struct {
	identity.Provider
	revoked []uuid.UUID
	ctxErrs []error
	bounded []bool
	fail    int
	owed    func(uuid.UUID) bool
	owedAt  []bool
}

func (r *assistantRevokeSpy) RevokeRun(ctx context.Context, id uuid.UUID) error {
	_, deadline := ctx.Deadline()
	r.revoked, r.ctxErrs, r.bounded = append(r.revoked, id), append(r.ctxErrs, ctx.Err()), append(r.bounded, deadline)
	if r.owed != nil {
		r.owedAt = append(r.owedAt, r.owed(id))
	}
	if r.fail > 0 {
		r.fail--
		return errors.New("identity provider unreachable")
	}
	return nil
}

// owedRevokeStore keeps the owed identity revokes in memory, every row due at each claim.
type owedRevokeStore struct {
	limitInsertStore
	rows map[uuid.UUID]store.PendingIdentityRevoke
}

var _ store.PendingIdentityRevokes = (*owedRevokeStore)(nil)

func (o *owedRevokeStore) AddPendingIdentityRevoke(_ context.Context, id uuid.UUID, spiffeID string) error {
	if _, ok := o.rows[id]; !ok {
		o.rows[id] = store.PendingIdentityRevoke{RunID: id, SPIFFEID: spiffeID}
	}
	return nil
}

func (o *owedRevokeStore) ClaimPendingIdentityRevokes(_ context.Context, limit int) ([]store.PendingIdentityRevoke, error) {
	var out []store.PendingIdentityRevoke
	for id, p := range o.rows {
		if len(out) == limit {
			break
		}
		p.Attempts++
		o.rows[id] = p
		out = append(out, p)
	}
	return out, nil
}

func (o *owedRevokeStore) DeletePendingIdentityRevoke(_ context.Context, id uuid.UUID) error {
	delete(o.rows, id)
	return nil
}

func (o *owedRevokeStore) holds(id uuid.UUID) bool { _, ok := o.rows[id]; return ok }

// A refused assistant start records its identity as owed before it revokes it. A revoke that succeeds deletes the
// row; one that fails leaves it, and the run watcher's retry revokes the same run again, bounded, and deletes it.
func TestAssistantRefusedStartsRevokeIsRetriedUntilItSucceeds(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Runner = &fakeRunner{}
	owed := &owedRevokeStore{limitInsertStore: limitInsertStore{govEscapeStore: st}, rows: map[uuid.UUID]store.PendingIdentityRevoke{}}
	srv.cfg.Store = owed
	spy := &assistantRevokeSpy{Provider: srv.cfg.Identity, owed: owed.holds}
	srv.cfg.Identity = spy
	start := func() {
		t.Helper()
		_, err := srv.assistantNewRun(govMemberCtx([]string{"eng"}, false), "bob@corp.example",
			types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"})
		if ref := srv.assistantLaunchRefusal(err); ref.status != http.StatusConflict || ref.reason != reasonAssistantAtRunLimit {
			t.Fatalf("the losing start = %v (%d %s), want 409 %s", err, ref.status, ref.reason, reasonAssistantAtRunLimit)
		}
	}

	start()
	if len(spy.revoked) != 1 || !spy.owedAt[0] || len(owed.rows) != 0 {
		t.Fatalf("a release that succeeds: releases %v, owed at each %v, rows left %v; want one release of an owed revoke and nothing left",
			spy.revoked, spy.owedAt, owed.rows)
	}

	spy.fail = 1
	start()
	if len(spy.revoked) != 2 || !spy.owedAt[1] {
		t.Fatalf("releases %v, owed at each %v, want a second release of an owed revoke", spy.revoked, spy.owedAt)
	}
	failed := spy.revoked[1]
	if p, ok := owed.rows[failed]; len(owed.rows) != 1 || !ok || p.SPIFFEID == "" {
		t.Fatalf("after a failed release the rows are %v, want run %s owed with its SPIFFE id", owed.rows, failed)
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if len(spy.revoked) != 3 || spy.revoked[2] != failed || !spy.bounded[2] || spy.ctxErrs[2] != nil || len(owed.rows) != 0 {
		t.Fatalf("the retry released %v (bounded %v, context errors %v), rows left %v; want run %s again, bounded, and nothing left",
			spy.revoked, spy.bounded, spy.ctxErrs, owed.rows, failed)
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil || len(spy.revoked) != 3 {
		t.Fatalf("a retry with nothing owed: %v, releases %v, want none", err, spy.revoked)
	}
}

// The assistant start that loses at the person's limit releases the identity minted for it, once, on a context
// the request's cancellation does not reach and with a bound of its own, and answers at_run_limit.
func TestAssistantLaunchRefusedAtTheLimitReleasesItsIdentity(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Runner = &fakeRunner{}
	srv.cfg.Store = limitInsertStore{govEscapeStore: st}
	spy := &assistantRevokeSpy{Provider: srv.cfg.Identity}
	srv.cfg.Identity = spy
	ctx, cancel := context.WithCancel(govMemberCtx([]string{"eng"}, false))
	_, err := srv.assistantNewRun(ctx, "bob@corp.example", types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"})
	cancel()
	if ref := srv.assistantLaunchRefusal(err); ref.status != http.StatusConflict || ref.reason != reasonAssistantAtRunLimit {
		t.Fatalf("the losing start = %v (%d %s), want 409 %s", err, ref.status, ref.reason, reasonAssistantAtRunLimit)
	}
	if len(spy.revoked) != 1 || spy.revoked[0] == uuid.Nil || spy.ctxErrs[0] != nil || !spy.bounded[0] {
		t.Errorf("releases %v (context errors %v, bounded %v), want one release of the run's identity on a live, bounded context",
			spy.revoked, spy.ctxErrs, spy.bounded)
	}
}
