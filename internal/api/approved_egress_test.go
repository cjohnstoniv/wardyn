// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// approvedEgressStore is a minimal store.Store for the approved-egress
// handler: SetWorkspaceApprovedEgress applies the scoped write to the fixture
// (mirroring the real single-column UPDATE — scan-owned fields untouched by
// construction). Every other method would panic (embedded nil interface).
type approvedEgressStore struct {
	unsupportedRunStore
	ws      types.Workspace
	updated *types.Workspace
}

func (s *approvedEgressStore) SetWorkspaceApprovedEgress(_ context.Context, _ uuid.UUID, domains []string) (types.Workspace, error) {
	ws := s.ws
	ws.ApprovedEgress = domains
	s.updated = &ws
	return ws, nil
}

func (s *approvedEgressStore) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	return s.ws, nil
}

func TestSetApprovedEgressValidation(t *testing.T) {
	h := newHarness(t)
	id := uuid.New().String()
	cases := []struct {
		name, path, body string
	}{
		{"bad id", "/api/v1/workspaces/not-a-uuid/approved-egress", `{"domains":[]}`},
		{"invalid json", "/api/v1/workspaces/" + id + "/approved-egress", `{not json`},
		{"unknown field", "/api/v1/workspaces/" + id + "/approved-egress", `{"domain":["x.io"]}`},
		{"scheme", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["https://ghcr.io"]}`},
		{"port", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["ghcr.io:443"]}`},
		{"wildcard", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["*.ghcr.io"]}`},
		{"bare word (no dot)", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["postgres"]}`},
		{"path", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["ghcr.io/acme"]}`},
		// A git-broker-managed forge host, an SSH-over-443
		// forge host, and the control plane's own host are all routed
		// SPECIALLY at dispatch — never as a plain ApprovedEgress entry — so
		// approving one here would succeed with a toast and be dead by
		// construction on every future run. Reject it explicitly instead.
		{"git-broker-managed host", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["github.com"]}`},
		{"git-broker-managed host (api)", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["api.github.com"]}`},
		// Under the broker's own *.githubusercontent.com wildcard: dispatch strips and denies it on every brokered run.
		{"host under a git-broker wildcard", "/api/v1/workspaces/" + id + "/approved-egress", `{"domains":["objects.githubusercontent.com"]}`},
	}
	for _, c := range cases {
		if w := do(t, h.srv, http.MethodPut, c.path, adminToken, c.body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: code = %d, want 400; body=%s", c.name, w.Code, w.Body.String())
		}
	}

	// Over the cap: 65 valid domains.
	doms := make([]string, 65)
	for i := range doms {
		doms[i] = "h" + strconv.Itoa(i) + ".example.com"
	}
	body, _ := json.Marshal(map[string]any{"domains": doms})
	if w := do(t, h.srv, http.MethodPut, "/api/v1/workspaces/"+id+"/approved-egress", adminToken, string(body)); w.Code != http.StatusBadRequest {
		t.Errorf("over cap: code = %d, want 400", w.Code)
	}
}

// TestSetApprovedEgressRoundTrip: the handler normalizes (lowercase, dedupe,
// sort), persists OUTSIDE the profile blob, preserves the scan-owned fields,
// and returns the FULL updated workspace (the UI adopts the response verbatim).
func TestSetApprovedEgressRoundTrip(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	profile := mustJSON(workspacescan.WorkspaceProfile{SuggestedEgress: []string{"ghcr.io"}, Confidence: "high", Source: "deterministic"})
	fake := &approvedEgressStore{ws: types.Workspace{
		ID: wsID, Name: "w",
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/repo", Target: "/home/agent/work"}},
		Profile: profile, Status: types.WorkspaceScanned,
	}}
	srv := New(baseTestConfig(h, fake))

	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+wsID.String()+"/approved-egress",
		adminToken, `{"domains":["GHCR.io","docker.io","ghcr.io"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got types.Workspace
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"docker.io", "ghcr.io"}
	if strings.Join(got.ApprovedEgress, ",") != strings.Join(want, ",") {
		t.Errorf("response ApprovedEgress = %v, want %v", got.ApprovedEgress, want)
	}
	if fake.updated == nil || strings.Join(fake.updated.ApprovedEgress, ",") != strings.Join(want, ",") {
		t.Errorf("persisted ApprovedEgress = %+v, want %v", fake.updated, want)
	}
	// Approval must NOT touch the scan-owned fields.
	if fake.updated.Status != types.WorkspaceScanned || string(fake.updated.Profile) != string(profile) {
		t.Errorf("approval mutated scan-owned fields: %+v", fake.updated)
	}

	// Full-replacement semantics: an empty list un-approves everything.
	fake.ws.ApprovedEgress = want
	if w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+wsID.String()+"/approved-egress",
		adminToken, `{"domains":[]}`); w.Code != http.StatusOK {
		t.Fatalf("empty replacement: code = %d; body=%s", w.Code, w.Body.String())
	}
	if len(fake.updated.ApprovedEgress) != 0 {
		t.Errorf("empty replacement persisted %v, want none", fake.updated.ApprovedEgress)
	}
}

// TestUnionWorkspaceEgress_ApprovedYesSuggestedNever is the trust boundary in
// one test: profile EgressDomains (filename-keyed) and operator ApprovedEgress
// union into the run allowlist; content-derived SuggestedEgress NEVER does.
func TestUnionWorkspaceEgress_ApprovedYesSuggestedNever(t *testing.T) {
	ws := types.Workspace{
		ID: uuid.New(), Name: "w",
		Sources:        []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:         types.WorkspaceScanned,
		ApprovedEgress: []string{"ghcr.io"},
		Profile: mustJSON(workspacescan.WorkspaceProfile{
			EgressDomains:   []string{"registry.npmjs.org"},
			SuggestedEgress: []string{"evil.example.com"},
			Confidence:      "high", Source: "deterministic",
		}),
	}
	spec := types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}
	added := unionWorkspaceEgress(&spec, []types.Workspace{ws})
	got := strings.Join(spec.AllowedDomains, ",")
	if got != "api.anthropic.com,registry.npmjs.org,ghcr.io" {
		t.Errorf("AllowedDomains = %v", spec.AllowedDomains)
	}
	if strings.Join(added, ",") != "registry.npmjs.org,ghcr.io" {
		t.Errorf("added = %v", added)
	}
	for _, d := range spec.AllowedDomains {
		if d == "evil.example.com" {
			t.Fatal("content-derived SuggestedEgress leaked into AllowedDomains")
		}
	}
}

// observedEgressStore serves a fixed workspace, run list, and per-run audit
// events for the observed-egress telemetry handler.
type observedEgressStore struct {
	unsupportedRunStore
	ws     types.Workspace
	runs   []types.AgentRun
	events map[uuid.UUID][]types.AuditEvent
}

func (s *observedEgressStore) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	return s.ws, nil
}
func (s *observedEgressStore) ListRuns(context.Context) ([]types.AgentRun, error) { return s.runs, nil }
func (s *observedEgressStore) QueryAuditEvents(_ context.Context, runID uuid.UUID, _ int) ([]types.AuditEvent, error) {
	return s.events[runID], nil
}

// Observed egress = denied hosts from runs that used the workspace, minus what
// the workspace already allows/approved, promotable by the operator.
func TestObservedEgress(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	runA := uuid.New()
	runOther := uuid.New()
	fake := &observedEgressStore{
		ws: types.Workspace{
			ID: wsID, Name: "w",
			Sources:        []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/repo", Target: "/home/agent/work"}},
			Status:         types.WorkspaceScanned,
			ApprovedEgress: []string{"already.example.com"},
			Profile: mustJSON(workspacescan.WorkspaceProfile{
				EgressDomains: []string{"registry.npmjs.org"}, Confidence: "high", Source: "deterministic",
			}),
		},
		runs: []types.AgentRun{
			{ID: runA, WorkspacePath: "/home/u/repo"},      // uses the workspace
			{ID: runOther, WorkspacePath: "/home/u/other"}, // does not
		},
		events: map[uuid.UUID][]types.AuditEvent{
			runA: {
				{Action: "egress.deny", Target: "feeds.datagolf.com"},
				{Action: "egress.deny", Target: "registry.npmjs.org"},                                                               // already allowed → excluded
				{Action: "egress.deny", Target: "already.example.com"},                                                              // already approved → excluded
				{Action: "egress.allow", Target: "api.anthropic.com"},                                                               // not a deny → excluded
				{Action: "egress.deny", Target: "https://bad-scheme/x"},                                                             // invalid host → excluded
				{Action: "egress.deny", Target: "dial-lost.example.com", Data: []byte(`{"rule_source":"builtin:dial-failed"}`)},     // allowed, then the dial failed → excluded
				{Action: "egress.deny", Target: "tunnel-lost.example.com", Data: []byte(`{"rule_source":"builtin:tunnel-failed"}`)}, // allowed, then the tunnel died → excluded
				{Action: "egress.deny", Target: "mcp-only.example.com", Data: []byte(`{"mcp_sandbox":"files"}`)},                    // an MCP server's deny → excluded
			},
			runOther: {{Action: "egress.deny", Target: "should-not-appear.example.com"}},
		},
	}
	srv := New(baseTestConfig(h, fake))
	w := do(t, srv, http.MethodGet, "/api/v1/workspaces/"+wsID.String()+"/observed-egress", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got struct {
		Denied       []string `json:"denied"`
		RunsExamined int      `json:"runs_examined"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Denied, ",") != "feeds.datagolf.com" {
		t.Errorf("denied = %v, want [feeds.datagolf.com] (allowed/approved/allow/invalid/dial-failed/tunnel-failed/MCP server all excluded)", got.Denied)
	}
	if got.RunsExamined != 1 {
		t.Errorf("runs_examined = %d, want 1 (only the run using this workspace)", got.RunsExamined)
	}
}

// The observed-egress route is member-reachable, and every host it
// returns is another run's audit-trail telemetry. A member must see only the
// runs they created — the same owner-or-admin line /runs/{id} draws — while an
// admin still sees the whole workspace's telemetry for the promote flow.
func TestObservedEgress_MemberSeesOnlyOwnRuns(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	mine, theirs := uuid.New(), uuid.New()
	fake := &observedEgressStore{
		ws: types.Workspace{
			ID: wsID, Name: "shared",
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/srv/shared", Target: "/home/agent/work"}},
			Status:  types.WorkspaceScanned,
		},
		runs: []types.AgentRun{
			{ID: mine, WorkspacePath: "/srv/shared", CreatedBy: "sub-bob"},
			{ID: theirs, WorkspacePath: "/srv/shared", CreatedBy: "sub-alice"},
		},
		events: map[uuid.UUID][]types.AuditEvent{
			mine:   {{Action: "egress.deny", Target: "bobs-host.example.com"}},
			theirs: {{Action: "egress.deny", Target: "alices-host.example.com"}},
		},
	}
	srv := New(baseTestConfig(h, fake))

	call := func(ctxMod func(context.Context) context.Context) (denied []string, examined int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID.String()+"/observed-egress", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", wsID.String())
		ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
		if ctxMod != nil {
			ctx = ctxMod(ctx)
		}
		w := httptest.NewRecorder()
		srv.handleObservedEgress(w, r.WithContext(ctx))
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var got struct {
			Denied       []string `json:"denied"`
			RunsExamined int      `json:"runs_examined"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.Denied, got.RunsExamined
	}

	denied, examined := call(func(ctx context.Context) context.Context {
		return withOIDCRole(withOIDCHuman(ctx, "sub-bob"), oidc.RoleUser)
	})
	if strings.Join(denied, ",") != "bobs-host.example.com" {
		t.Errorf("member denied = %v, want only their own run's host", denied)
	}
	if examined != 1 {
		t.Errorf("member runs_examined = %d, want 1", examined)
	}

	denied, examined = call(nil) // no OIDC session on ctx == operator
	if strings.Join(denied, ",") != "alices-host.example.com,bobs-host.example.com" {
		t.Errorf("admin denied = %v, want both runs' hosts", denied)
	}
	if examined != 2 {
		t.Errorf("admin runs_examined = %d, want 2", examined)
	}
}

// A wildcard deny covers the hosts under it exactly as the proxy reads it, so approving one of them is
// refused too; a port-qualified deny blocks one port only and does not refuse the approval of the host.
func TestSetApprovedEgress_WildcardDenyRefused(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	put := func(denied []string, domains string) (*approvedEgressStore, int, string) {
		fake := &approvedEgressStore{ws: types.Workspace{ID: wsID, Name: "w", Status: types.WorkspaceScanned, DeniedEgress: denied}}
		srv := New(baseTestConfig(h, fake))
		w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+wsID.String()+"/approved-egress", adminToken, `{"domains":`+domains+`}`)
		reason := ""
		if w.Code != http.StatusOK {
			reason = decodeErrorBody(t, w).Reason
		}
		return fake, w.Code, reason
	}
	fake, code, reason := put([]string{"*.blocked.example"}, `["ok.example","a.blocked.example"]`)
	if code != http.StatusBadRequest || reason != reasonWorkspaceApprovedEgressDenied {
		t.Fatalf("approving a host under a wildcard deny = %d %s, want 400 %s", code, reason, reasonWorkspaceApprovedEgressDenied)
	}
	if fake.updated != nil {
		t.Errorf("a refused approval was written: %+v", fake.updated.ApprovedEgress)
	}
	// The apex is not under "*.blocked.example", and a port-qualified deny blocks one port.
	if _, code, reason = put([]string{"*.blocked.example", "other.example:443"}, `["blocked.example","other.example"]`); code != http.StatusOK {
		t.Fatalf("approving the apex and a port-qualified-deny host = %d %s, want 200", code, reason)
	}
}

// An approval of a host the workspace denies would answer 200 and change nothing, since a deny beats an
// allow at the proxy: it is refused, and the deny list is left as it is.
func TestSetApprovedEgress_DeniedHostRefused(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	fake := &approvedEgressStore{ws: types.Workspace{ID: wsID, Name: "w", Status: types.WorkspaceScanned, DeniedEgress: []string{"x.example"}}}
	srv := New(baseTestConfig(h, fake))
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+wsID.String()+"/approved-egress", adminToken, `{"domains":["ok.example","X.example"]}`)
	if w.Code != http.StatusBadRequest || decodeErrorBody(t, w).Reason != reasonWorkspaceApprovedEgressDenied {
		t.Fatalf("approving a denied host = %d %s, want 400 %s", w.Code, w.Body, reasonWorkspaceApprovedEgressDenied)
	}
	if fake.updated != nil {
		t.Errorf("a refused approval was written: %+v", fake.updated.ApprovedEgress)
	}
}

// staleEgressStore answers every list replace as the PG store does when the caller's version no
// longer matches, and counts the writes it was asked for.
type staleEgressStore struct {
	approvedEgressStore
	writes int
}

func (s *staleEgressStore) SetWorkspaceApprovedEgress(context.Context, uuid.UUID, []string) (types.Workspace, error) {
	s.writes++
	return types.Workspace{}, store.ErrWorkspaceStale
}

func (s *staleEgressStore) SetWorkspaceDeniedEgress(context.Context, uuid.UUID, []string) (types.Workspace, error) {
	s.writes++
	return types.Workspace{}, store.ErrWorkspaceStale
}

// A list save from a stale read answers 412 on both routes, and an If-Match that is not a version
// never reaches the store. (The version check itself is the store's UPDATE: see
// TestPG_EgressListSaveRefusesAStaleVersion.)
func TestSetEgressList_StaleVersionIs412(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	fake := &staleEgressStore{approvedEgressStore: approvedEgressStore{ws: types.Workspace{ID: wsID, Name: "w", Status: types.WorkspaceScanned}}}
	srv := New(baseTestConfig(h, fake))
	for _, route := range []string{"approved-egress", "denied-egress"} {
		path := "/api/v1/workspaces/" + wsID.String() + "/" + route
		put := func(ifMatch string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"domains":["example.com"]}`))
			r.Header.Set("Authorization", "Bearer "+adminToken)
			r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
			if ifMatch != "" {
				r.Header.Set("If-Match", ifMatch)
			}
			w := httptest.NewRecorder()
			panicFails(t, srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
			return w
		}
		fake.writes = 0
		if w := put(`"` + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano) + `"`); w.Code != http.StatusPreconditionFailed || !strings.Contains(w.Body.String(), reasonWorkspaceUpdateConflict) || fake.writes != 1 {
			t.Errorf("%s stale version: %d %s (%d writes), want 412 %s after one write attempt", route, w.Code, w.Body.String(), fake.writes, reasonWorkspaceUpdateConflict)
		}
		fake.writes = 0
		if w := put("not-a-version"); w.Code != http.StatusPreconditionFailed || fake.writes != 0 {
			t.Errorf("%s unusable If-Match: %d (%d writes), want 412 and no write", route, w.Code, fake.writes)
		}
	}
}
