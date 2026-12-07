// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// testToken is used by every test server and client pair.
const testToken = "test-admin-token"

// newTestClient creates a Client wired to the given httptest server.
func newTestClient(srv *httptest.Server) *client.Client {
	return &client.Client{
		BaseURL:    srv.URL,
		Token:      testToken,
		HTTPClient: srv.Client(),
	}
}

// writeJSON is a minimal test helper that sets headers and encodes v.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --------------------------------------------------------------------------
// CreateRun
// --------------------------------------------------------------------------

func TestCreateRun_Success(t *testing.T) {
	want := types.AgentRun{
		ID:               uuid.New(),
		CreatedAt:        time.Now().UTC().Truncate(time.Second),
		UpdatedAt:        time.Now().UTC().Truncate(time.Second),
		CreatedBy:        "admin",
		Agent:            "claude-code",
		Repo:             "org/repo",
		Task:             "fix bug",
		ConfinementClass: types.CC2,
		State:            types.RunPending,
		SPIFFEID:         "spiffe://example/agent-run/x",
		RunnerTarget:     "docker",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/runs" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["agent"] != "claude-code" || body["repo"] != "org/repo" {
			t.Errorf("unexpected body: %v", body)
		}
		// The server puts the run's fields at the TOP LEVEL alongside warnings
		// (internal/api.createRunResponse), which is why CreateRunResult embeds
		// AgentRun rather than nesting it.
		writeJSON(w, http.StatusCreated, struct {
			types.AgentRun
			Warnings []string `json:"warnings,omitempty"`
		}{want, []string{"workspace dir already in use by run x"}})
	}))
	defer srv.Close()

	got, err := newTestClient(srv).CreateRun(context.Background(), client.CreateRunRequest{
		Agent: "claude-code",
		Repo:  "org/repo",
		Task:  "fix bug",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID != want.ID {
		t.Errorf("got ID %v, want %v", got.ID, want.ID)
	}
	if got.Agent != want.Agent {
		t.Errorf("got Agent %q, want %q", got.Agent, want.Agent)
	}
	// Advisory warnings must survive the decode: dropping them silently ships a
	// degraded run (the gap this result type closed).
	if len(got.Warnings) != 1 || got.Warnings[0] != "workspace dir already in use by run x" {
		t.Errorf("got Warnings %v, want the server's advisory warning", got.Warnings)
	}
}

// --------------------------------------------------------------------------
// GetRun
// --------------------------------------------------------------------------

func TestGetRun_Success(t *testing.T) {
	id := uuid.New()
	want := types.AgentRun{ID: id, Agent: "codex-cli", State: types.RunRunning}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/runs/"+id.String() {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).GetRun(context.Background(), id)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID != id {
		t.Errorf("got ID %v, want %v", got.ID, id)
	}
}

// --------------------------------------------------------------------------
// ListRuns
// --------------------------------------------------------------------------

func TestListRuns_Success(t *testing.T) {
	runs := []types.AgentRun{
		{ID: uuid.New(), Agent: "claude-code"},
		{ID: uuid.New(), Agent: "codex-cli"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/runs" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, runs)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).ListRuns(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("got %d runs, want 2", len(got))
	}
}

func TestListRuns_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []types.AgentRun{})
	}))
	defer srv.Close()

	got, err := newTestClient(srv).ListRuns(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d runs, want 0", len(got))
	}
}

// --------------------------------------------------------------------------
// KillRun
// --------------------------------------------------------------------------

func TestKillRun_Success(t *testing.T) {
	id := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/runs/"+id.String()+"/kill" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "state": types.RunKilled})
	}))
	defer srv.Close()

	resp, err := newTestClient(srv).KillRun(context.Background(), id)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.State != types.RunKilled {
		t.Errorf("got state %q, want KILLED", resp.State)
	}
}

// --------------------------------------------------------------------------
// ListApprovals
// --------------------------------------------------------------------------

func TestListApprovals_AllStates(t *testing.T) {
	approvals := []types.ApprovalRequest{
		{ID: uuid.New(), State: types.ApprovalPending},
		{ID: uuid.New(), State: types.ApprovalApproved},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != "" {
			t.Errorf("expected no state filter, got %q", r.URL.Query().Get("state"))
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, approvals)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).ListApprovals(context.Background(), "", uuid.Nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("got %d approvals, want 2", len(got))
	}
}

func TestListApprovals_StateFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("state"); got != string(types.ApprovalPending) {
			t.Errorf("got state %q, want PENDING", got)
		}
		writeJSON(w, http.StatusOK, []types.ApprovalRequest{})
	}))
	defer srv.Close()

	_, err := newTestClient(srv).ListApprovals(context.Background(), types.ApprovalPending, uuid.Nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ListApprovals's runID param makes the server's ?run_id= filter reachable
// from the SDK: a non-nil runID must reach the wire, and uuid.Nil must not
// add the param at all (an empty ?run_id= would 400 on the server, which
// parses it with uuid.Parse).
func TestListApprovals_RunIDFilter(t *testing.T) {
	runID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("run_id"); got != runID.String() {
			t.Errorf("got run_id %q, want %s", got, runID)
		}
		writeJSON(w, http.StatusOK, []types.ApprovalRequest{})
	}))
	defer srv.Close()

	if _, err := newTestClient(srv).ListApprovals(context.Background(), "", runID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("run_id") {
			t.Errorf("expected no run_id param for uuid.Nil, got %q", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, []types.ApprovalRequest{})
	}))
	defer srv2.Close()
	if _, err := newTestClient(srv2).ListApprovals(context.Background(), "", uuid.Nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// Approve
// --------------------------------------------------------------------------

func TestApprove_Success(t *testing.T) {
	id := uuid.New()
	want := types.ApprovalRequest{ID: id, State: types.ApprovalApproved, Reason: "looks fine"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/approvals/"+id.String()+"/approve" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["reason"] != "looks fine" {
			t.Errorf("expected reason 'looks fine', got %q", body["reason"])
		}
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).Approve(context.Background(), id, "looks fine")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.State != types.ApprovalApproved {
		t.Errorf("got state %q, want APPROVED", got.State)
	}
}

// TestApprove_WithScope pins the DecisionOpts wire shape: Scope/Until travel
// as decision_scope/decision_expires_at (approvalDecisionRequest mirrors the
// server's decisionRequest names exactly), and Until survives the JSON round
// trip.
func TestApprove_WithScope(t *testing.T) {
	id := uuid.New()
	until := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	want := types.ApprovalRequest{ID: id, State: types.ApprovalApproved}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["decision_scope"] != "until" {
			t.Errorf("decision_scope = %v, want %q", body["decision_scope"], "until")
		}
		got, _ := body["decision_expires_at"].(string)
		parsed, err := time.Parse(time.RFC3339, got)
		if err != nil || !parsed.Equal(until) {
			t.Errorf("decision_expires_at = %q, want %s", got, until.Format(time.RFC3339))
		}
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	if _, err := newTestClient(srv).Approve(context.Background(), id, "temp",
		client.DecisionOpts{Scope: client.ScopeUntil, Until: &until}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// Deny
// --------------------------------------------------------------------------

func TestDeny_Success(t *testing.T) {
	id := uuid.New()
	want := types.ApprovalRequest{ID: id, State: types.ApprovalDenied, Reason: "not safe"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/approvals/"+id.String()+"/deny" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).Deny(context.Background(), id, "not safe")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.State != types.ApprovalDenied {
		t.Errorf("got state %q, want DENIED", got.State)
	}
}

// TestDeny_WithScope pins that Deny wires DecisionOpts the same way Approve
// does. Approve and Deny build the wire body from independent code (each has
// its own two-line opts-to-body assignment), so a bug in only one is possible
// — this and TestApprove_WithScope together are what would catch it.
func TestDeny_WithScope(t *testing.T) {
	id := uuid.New()
	want := types.ApprovalRequest{ID: id, State: types.ApprovalDenied}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["decision_scope"] != "once" {
			t.Errorf("decision_scope = %v, want %q", body["decision_scope"], "once")
		}
		if _, present := body["decision_expires_at"]; present {
			t.Errorf("decision_expires_at present with ScopeOnce: %v", body["decision_expires_at"])
		}
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	if _, err := newTestClient(srv).Deny(context.Background(), id, "risky",
		client.DecisionOpts{Scope: client.ScopeOnce}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// AuditEvents
// --------------------------------------------------------------------------

func TestAuditEvents_Success(t *testing.T) {
	runID := uuid.New()
	events := []types.AuditEvent{
		{ID: uuid.New(), Action: "run.create", Outcome: "success"},
		{ID: uuid.New(), Action: "run.kill", Outcome: "success"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/audit" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.URL.Query().Get("run_id"); got != runID.String() {
			t.Errorf("got run_id %q, want %q", got, runID.String())
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, events)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).AuditEvents(context.Background(), runID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("got %d events, want 2", len(got))
	}
	if got[0].Action != "run.create" {
		t.Errorf("got action %q, want run.create", got[0].Action)
	}
}

// --------------------------------------------------------------------------
// AuditEventsPage: the per-run trail caps at 1000 events server-side, so the
// CLI and SDK must be able to tell "this is everything" from "this is page 1
// of more", or a long run's newest events, including run.complete, silently
// vanish from a caller's view.
// --------------------------------------------------------------------------

func TestAuditEventsPage_SurfacesTruncationHeader(t *testing.T) {
	runID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Wardyn-Truncated", "true")
		writeJSON(w, http.StatusOK, []types.AuditEvent{{ID: uuid.New(), Action: "run.create", Outcome: "success"}})
	}))
	defer srv.Close()

	events, truncated, err := newTestClient(srv).AuditEventsPage(context.Background(), runID, client.AuditFilter{}, client.ListOpts{Limit: 1})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !truncated {
		t.Error("AuditEventsPage: truncated = false, want true (server set X-Wardyn-Truncated: true)")
	}
	if len(events) != 1 {
		t.Errorf("got %d events, want 1", len(events))
	}
}

func TestAuditEventsPage_NotTruncatedWhenHeaderAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []types.AuditEvent{})
	}))
	defer srv.Close()

	_, truncated, err := newTestClient(srv).AuditEventsPage(context.Background(), uuid.New(), client.AuditFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if truncated {
		t.Error("AuditEventsPage: truncated = true, want false (no X-Wardyn-Truncated header)")
	}
}

func TestAuditEventsPage_FilterAndPagingComposeInQuery(t *testing.T) {
	runID := uuid.New()
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		writeJSON(w, http.StatusOK, []types.AuditEvent{})
	}))
	defer srv.Close()

	filter := client.AuditFilter{ActionPrefix: "egress.", Outcome: "denied", ActorType: "agent"}
	if _, _, err := newTestClient(srv).AuditEventsPage(context.Background(), runID, filter, client.ListOpts{Limit: 50, Offset: 10}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for k, want := range map[string]string{
		"run_id": runID.String(), "action_prefix": "egress.", "outcome": "denied",
		"actor_type": "agent", "limit": "50", "offset": "10",
	} {
		if got := gotQuery.Get(k); got != want {
			t.Errorf("query %s = %q, want %q (full query: %s)", k, got, want, gotQuery.Encode())
		}
	}
}

// TestAuditEvents_StillWorksUnfiltered pins that AuditEvents — the pre-existing
// method test/e2e/live/harness.go, test/e2e/live/subscription_test.go, and
// test/apie2e/audit_recording_test.go all call as (ctx, runID) with no other
// args — keeps its exact signature and wire shape now that it delegates to
// AuditEventsPage under the hood.
func TestAuditEvents_StillWorksUnfiltered(t *testing.T) {
	runID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.RawQuery; got != "run_id="+runID.String() {
			t.Errorf("query = %q, want exactly run_id=%s (no stray filter/paging params)", got, runID)
		}
		writeJSON(w, http.StatusOK, []types.AuditEvent{{Action: "run.create"}})
	}))
	defer srv.Close()

	events, err := newTestClient(srv).AuditEvents(context.Background(), runID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(events) != 1 {
		t.Errorf("got %d events, want 1", len(events))
	}
}

// --------------------------------------------------------------------------
// Auth and Principal header
// --------------------------------------------------------------------------

func TestMissingToken_Returns401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing bearer token"})
	}))
	defer srv.Close()

	c := &client.Client{BaseURL: srv.URL, Token: "", HTTPClient: srv.Client()}
	_, err := c.ListRuns(context.Background())
	assertAPIError(t, err, http.StatusUnauthorized)
}

// TestAPIError_ReasonSurfacesFromEnvelope pins #204's SDK half: a route that
// sends the {"error","reason"} envelope must reach the caller's Reason field,
// not just Error()'s prose — a caller branching on why a call failed reads
// this, never the human sentence.
func TestAPIError_ReasonSurfacesFromEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "this run's Azure DevOps credential is no longer the one it was dispatched with",
			"reason": "scope_changed",
		})
	}))
	defer srv.Close()

	_, err := newTestClient(srv).ListRuns(context.Background())
	apiErr := assertAPIError(t, err, http.StatusForbidden)
	if apiErr.Reason != "scope_changed" {
		t.Errorf("got Reason %q, want scope_changed", apiErr.Reason)
	}
}

// TestAPIError_ReasonEmptyWhenAbsent is the same route family with no
// `reason` in the envelope — a route #204 has not reached yet — pinning that
// Reason stays "" rather than the parser inventing one.
func TestAPIError_ReasonEmptyWhenAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}))
	defer srv.Close()

	_, err := newTestClient(srv).ListRuns(context.Background())
	apiErr := assertAPIError(t, err, http.StatusNotFound)
	if apiErr.Reason != "" {
		t.Errorf("got Reason %q, want empty", apiErr.Reason)
	}
}

func TestPrincipalHeader_IsSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Wardyn-Principal"); got != "alice" {
			t.Errorf("got X-Wardyn-Principal %q, want alice", got)
		}
		writeJSON(w, http.StatusOK, []types.AgentRun{})
	}))
	defer srv.Close()

	c := &client.Client{
		BaseURL:    srv.URL,
		Token:      testToken,
		HTTPClient: srv.Client(),
		Principal:  "alice",
	}
	_, err := c.ListRuns(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// Error type helpers
// --------------------------------------------------------------------------

func TestAPIError_ErrorString(t *testing.T) {
	err := &client.APIError{Status: 404, Body: `{"error":"not found"}`}
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("error string does not contain status: %s", err.Error())
	}
	// The SDK is a public library and must NOT hardcode the consuming CLI's
	// name: only cmd/wardyn owns the "wardyn:" prefix, and leaking it here
	// doubles it ("wardyn: wardyn:").
	if strings.Contains(err.Error(), "wardyn:") {
		t.Errorf("SDK error must not carry a 'wardyn:' prefix: %s", err.Error())
	}
}

func TestAPIError_ErrorsAs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "policy error"})
	}))
	defer srv.Close()

	_, err := newTestClient(srv).ListRuns(context.Background())
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("errors.As did not find *APIError: %T %v", err, err)
	}
	if apiErr.Status != http.StatusUnprocessableEntity {
		t.Errorf("got Status %d, want %d", apiErr.Status, http.StatusUnprocessableEntity)
	}
}

// --------------------------------------------------------------------------
// BaseURL trailing-slash tolerance
// --------------------------------------------------------------------------

func TestBaseURL_TrailingSlash(t *testing.T) {
	runs := []types.AgentRun{{ID: uuid.New(), Agent: "claude-code"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, runs)
	}))
	defer srv.Close()

	c := &client.Client{
		BaseURL:    srv.URL + "/",
		Token:      testToken,
		HTTPClient: srv.Client(),
	}
	got, err := c.ListRuns(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("got %d runs, want 1", len(got))
	}
}

// --------------------------------------------------------------------------
// Secrets: ListSecrets / SetSecret / DeleteSecret
// --------------------------------------------------------------------------

func TestListSecrets_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/secrets" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, map[string]any{"names": []string{"anthropic-api-key", "openai-key"}})
	}))
	defer srv.Close()

	got, err := newTestClient(srv).ListSecrets(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0] != "anthropic-api-key" || got[1] != "openai-key" {
		t.Errorf("got names %v, want [anthropic-api-key openai-key]", got)
	}
}

// TestListSecretsScoped_DecodesMine pins #1107: the SDK must decode `mine`
// alongside `names`, not just `names` (which ListSecretsPage/ListSecrets
// still do, unchanged, for existing callers).
func TestListSecretsScoped_DecodesMine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/secrets" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		writeJSON(w, http.StatusOK, map[string]any{
			"names": []string{"anthropic-api-key"},
			"mine":  []string{"bobs-personal-key"},
		})
	}))
	defer srv.Close()

	names, mine, err := newTestClient(srv).ListSecretsScoped(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(names) != 1 || names[0] != "anthropic-api-key" {
		t.Errorf("got names %v, want [anthropic-api-key]", names)
	}
	if len(mine) != 1 || mine[0] != "bobs-personal-key" {
		t.Errorf("got mine %v, want [bobs-personal-key] — the caller's own secret must decode", mine)
	}
}

// #1510: the explicit namespaces list on their own routes, with the server's truncation signal.
func TestListMyAndSharedSecrets_HitTheirRoute(t *testing.T) {
	for _, c := range []struct {
		path string
		list func(*client.Client) ([]string, bool, error)
	}{
		{"/api/v1/me/secrets", func(c *client.Client) ([]string, bool, error) {
			return c.ListMySecretsPage(context.Background(), client.ListOpts{Limit: 2})
		}},
		{"/api/v1/shared-secrets", func(c *client.Client) ([]string, bool, error) {
			return c.ListSharedSecretsPage(context.Background(), client.ListOpts{Limit: 2})
		}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != c.path || r.URL.Query().Get("limit") != "2" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			checkAuth(t, r)
			w.Header().Set("X-Wardyn-Truncated", "true")
			writeJSON(w, http.StatusOK, map[string]any{"names": []string{"a-key", "b-key"}})
		}))
		names, truncated, err := c.list(newTestClient(srv))
		srv.Close()
		if err != nil || len(names) != 2 || names[0] != "a-key" || !truncated {
			t.Errorf("%s: names %v truncated %v err %v, want [a-key b-key] true", c.path, names, truncated, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "no person", "reason": "secret_personal_needs_person"})
	}))
	defer srv.Close()
	var ae *client.APIError
	if _, err := newTestClient(srv).ListMySecrets(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Errorf("ListMySecrets on a 403 = %v, want an *APIError 403", err)
	}
	if _, err := newTestClient(srv).ListSharedSecrets(context.Background()); !errors.As(err, &ae) {
		t.Errorf("ListSharedSecrets on a 403 = %v, want an *APIError", err)
	}
}

func TestSetSharedSecretUntil_SendsTheDateAndListItemsReadIt(t *testing.T) {
	at := time.Date(2027, 3, 1, 9, 30, 0, 0, time.FixedZone("x", 3600))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		if r.URL.Path != "/api/v1/shared-secrets/svc-token" && r.URL.Path != "/api/v1/shared-secrets" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Method == http.MethodPut {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["value"] != "tok-123" || body["valid_until"] != "2027-03-01T08:30:00Z" {
				t.Errorf("body = %v, want the value and valid_until in UTC", body)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"names": []string{"a-key", "svc-token"},
			"items": []map[string]any{{"name": "a-key"}, {"name": "svc-token", "valid_until": "2027-03-01T08:30:00Z"}}})
	}))
	defer srv.Close()
	c := newTestClient(srv)
	if err := c.SetSharedSecretUntil(context.Background(), "svc-token", "tok-123", at); err != nil {
		t.Fatal(err)
	}
	items, err := c.ListSharedSecretItems(context.Background())
	if err != nil || len(items) != 2 || items[0].ValidUntil != nil || items[1].ValidUntil == nil || !items[1].ValidUntil.Equal(at) {
		t.Fatalf("items = %+v, %v", items, err)
	}
}

func TestListSharedSecretItems_OlderServerAnswersNamesOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"names": []string{"a-key", "b-key"}})
	}))
	defer srv.Close()
	items, err := newTestClient(srv).ListSharedSecretItems(context.Background())
	if err != nil || len(items) != 2 || items[1].Name != "b-key" || items[1].ValidUntil != nil {
		t.Fatalf("items = %+v, %v; want each name with no date", items, err)
	}
}

func TestSetSecret_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/secrets/anthropic-api-key" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["value"] != "sk-ant-123" {
			t.Errorf("got value %q, want sk-ant-123", body["value"])
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := newTestClient(srv).SetSecret(context.Background(), "anthropic-api-key", "sk-ant-123"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestSetSecret_NameEscaped verifies the secret name is path-escaped (a name
// with a slash must not break the path layout — it is percent-encoded).
func TestSetSecret_NameEscaped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// url.PathEscape encodes "/" as %2F; the raw request path carries it
		// encoded so it cannot be read as a path separator.
		if got := r.URL.EscapedPath(); got != "/api/v1/secrets/a%2Fb" {
			t.Errorf("got escaped path %q, want /api/v1/secrets/a%%2Fb", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := newTestClient(srv).SetSecret(context.Background(), "a/b", "v"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestDeleteSSHKey_FingerprintEscaped verifies the fingerprint is
// path-escaped: ssh.FingerprintSHA256's raw form routinely contains a "/",
// which url.PathEscape must percent-encode so it cannot be read as a path
// separator (matching handleDeleteSSHKey's own decode).
func TestDeleteSSHKey_FingerprintEscaped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s, want DELETE", r.Method)
		}
		if got := r.URL.EscapedPath(); got != "/api/v1/me/ssh-keys/SHA256:ab%2Fcd+ef" {
			t.Errorf("got escaped path %q, want /api/v1/me/ssh-keys/SHA256:ab%%2Fcd+ef", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := newTestClient(srv).DeleteSSHKey(context.Background(), "SHA256:ab/cd+ef"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDeleteSecret_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v1/secrets/old-key" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		checkAuth(t, r)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if err := newTestClient(srv).DeleteSecret(context.Background(), "old-key"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// CreateRun with inline_policy (serialization contract)
// --------------------------------------------------------------------------

// TestCreateRun_InlinePolicySerialized asserts the SDK serializes the
// inline_policy field (a *RunPolicySpec) on the wire under the exact JSON key,
// carrying its nested nouns (workspace_mounts, eligible_grants).
func TestCreateRun_InlinePolicySerialized(t *testing.T) {
	want := types.AgentRun{ID: uuid.New(), Agent: "claude-code", State: types.RunPending}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, ok := body["policy_id"]; ok {
			t.Errorf("policy_id must be omitted when only inline_policy is set: %v", body)
		}
		ip, ok := body["inline_policy"].(map[string]any)
		if !ok {
			t.Fatalf("inline_policy missing or wrong type: %v", body["inline_policy"])
		}
		if ip["min_confinement_class"] != "CC2" {
			t.Errorf("inline_policy.min_confinement_class = %v, want CC2", ip["min_confinement_class"])
		}
		mounts, ok := ip["workspace_mounts"].([]any)
		if !ok || len(mounts) != 1 {
			t.Fatalf("inline_policy.workspace_mounts = %v, want 1 entry", ip["workspace_mounts"])
		}
		m0 := mounts[0].(map[string]any)
		if m0["target"] != "/work" || m0["source"] != "/home/me/project" {
			t.Errorf("mount = %v, want source=/home/me/project target=/work", m0)
		}
		writeJSON(w, http.StatusCreated, want)
	}))
	defer srv.Close()

	rw := false
	req := client.CreateRunRequest{
		Agent: "claude-code",
		InlinePolicy: &client.RunPolicySpec{
			MinConfinementClass: client.CC2,
			WorkspaceMounts: []client.WorkspaceMount{
				{Source: "/home/me/project", Target: "/work", ReadOnly: &rw},
			},
		},
	}
	got, err := newTestClient(srv).CreateRun(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID != want.ID {
		t.Errorf("got ID %v, want %v", got.ID, want.ID)
	}
}

// TestCreateRun_NoInlinePolicyOmitted asserts inline_policy is omitted from the
// wire when unset (omitempty on a nil pointer), so existing callers are
// unaffected and the default-policy path is preserved.
func TestCreateRun_NoInlinePolicyOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["inline_policy"]; ok {
			t.Errorf("inline_policy must be omitted when nil: %v", body)
		}
		writeJSON(w, http.StatusCreated, types.AgentRun{ID: uuid.New()})
	}))
	defer srv.Close()

	_, err := newTestClient(srv).CreateRun(context.Background(), client.CreateRunRequest{
		Agent: "claude-code", Repo: "org/repo",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// --------------------------------------------------------------------------
// Large success body (HIGH: 2 KiB cap must NOT truncate success responses)
// --------------------------------------------------------------------------

// TestSuccessBody_LargerThan2KiB_DecodesFully: the 2 KiB LimitReader must
// apply only to error (non-2xx) bodies. Capping all bodies and
// json.Unmarshal'ing that capped buffer on the 2xx path would fail every
// success response larger than 2 KiB; success bodies must decode in full.
func TestSuccessBody_LargerThan2KiB_DecodesFully(t *testing.T) {
	// Build a run whose JSON serialization comfortably exceeds 2048 bytes by
	// stuffing the Task field with a long string. uuid + fixed fields plus a
	// >3 KiB task guarantees a body well past the old cap.
	bigTask := strings.Repeat("x", 3000)
	want := types.AgentRun{
		ID:    uuid.New(),
		Agent: "claude-code",
		Repo:  "org/repo",
		Task:  bigTask,
		State: types.RunPending,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		// Sanity-check the encoded body is actually larger than the old cap,
		// so this test genuinely exercises the truncation path.
		raw, _ := json.Marshal(want)
		if len(raw) <= 2048 {
			t.Fatalf("test body is %d bytes; must exceed 2048 to exercise the cap", len(raw))
		}
		writeJSON(w, http.StatusOK, want)
	}))
	defer srv.Close()

	got, err := newTestClient(srv).GetRun(context.Background(), want.ID)
	if err != nil {
		t.Fatalf("unexpected error decoding large success body: %v", err)
	}
	if got.ID != want.ID {
		t.Errorf("got ID %v, want %v", got.ID, want.ID)
	}
	if got.Task != bigTask {
		t.Errorf("Task truncated: got %d bytes, want %d", len(got.Task), len(bigTask))
	}
}

// --------------------------------------------------------------------------
// Error paths (table-driven): each entry serves one error status from a
// shared server and asserts the call surfaces it as a *client.APIError.
// --------------------------------------------------------------------------

func TestAPIErrorPaths(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name   string
		status int
		call   func(*client.Client) error
	}{
		{"CreateRun_APIError", http.StatusBadRequest, func(c *client.Client) error {
			_, err := c.CreateRun(context.Background(), client.CreateRunRequest{})
			return err
		}},
		{"GetRun_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.GetRun(context.Background(), id)
			return err
		}},
		{"KillRun_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.KillRun(context.Background(), id)
			return err
		}},
		{"Approve_AlreadyDecided", http.StatusConflict, func(c *client.Client) error {
			_, err := c.Approve(context.Background(), id, "")
			return err
		}},
		{"Deny_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.Deny(context.Background(), id, "")
			return err
		}},
		{"AuditEvents_BadRequest", http.StatusBadRequest, func(c *client.Client) error {
			_, err := c.AuditEvents(context.Background(), uuid.Nil)
			return err
		}},
		{"ListSecrets_APIError", http.StatusInternalServerError, func(c *client.Client) error {
			_, err := c.ListSecrets(context.Background())
			return err
		}},
		{"SetSecret_Reserved403", http.StatusForbidden, func(c *client.Client) error {
			return c.SetSecret(context.Background(), "wardyn-signing-key", "x")
		}},
		{"DeleteSecret_NotFound", http.StatusInternalServerError, func(c *client.Client) error {
			return c.DeleteSecret(context.Background(), "missing")
		}},
		{"ListGrants_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.ListGrants(context.Background(), id)
			return err
		}},
		{"GetPolicy_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.GetPolicy(context.Background(), id)
			return err
		}},
		{"CreatePolicy_BadRequest", http.StatusBadRequest, func(c *client.Client) error {
			_, err := c.CreatePolicy(context.Background(), client.PolicyRequest{})
			return err
		}},
		{"UpdatePolicy_NotFound", http.StatusNotFound, func(c *client.Client) error {
			_, err := c.UpdatePolicy(context.Background(), id, client.PolicyRequest{Name: "x"})
			return err
		}},
		{"DeletePolicy_NotFound", http.StatusNotFound, func(c *client.Client) error {
			return c.DeletePolicy(context.Background(), id)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tt.status, map[string]string{"error": "test error"})
			}))
			defer srv.Close()

			assertAPIError(t, tt.call(newTestClient(srv)), tt.status)
		})
	}
}

// --------------------------------------------------------------------------
// Shared helpers
// --------------------------------------------------------------------------

// checkAuth asserts the correct Authorization header is present.
func checkAuth(t *testing.T, r *http.Request) {
	t.Helper()
	auth := r.Header.Get("Authorization")
	expected := "Bearer " + testToken
	if auth != expected {
		t.Errorf("got Authorization %q, want %q", auth, expected)
	}
}

// assertAPIError asserts err is a *APIError with the given HTTP status code
// and returns it for further assertions on Body/Error().
func assertAPIError(t *testing.T, err error, wantStatus int) *client.APIError {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *client.APIError, got %T: %v", err, err)
	}
	if apiErr.Status != wantStatus {
		t.Errorf("got Status %d, want %d", apiErr.Status, wantStatus)
	}
	return apiErr
}

// --- #1490: writes never follow redirects ---

func redirectFixture(t *testing.T, status int) (origin *httptest.Server, targetHits *atomic.Int32) {
	t.Helper()
	targetHits = &atomic.Int32{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/login", status)
	}))
	t.Cleanup(origin.Close)
	return origin, targetHits
}

// The SDK's default client (no HTTPClient set) returns the 3xx as an
// *APIError and never visits Location, on a bodyless write and on a read.
// http.DefaultClient (process-global) is left unmodified.
func TestClientDefaultNeverFollowsRedirects(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		origin, hits := redirectFixture(t, status)
		c := &client.Client{BaseURL: origin.URL, Token: testToken}
		err := c.SetSecret(context.Background(), "demo", "v")
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != status {
			t.Fatalf("status %d: SetSecret err = %v, want an *APIError with that status", status, err)
		}
		if _, err := c.ListSecrets(context.Background()); !errors.As(err, &ae) {
			t.Fatalf("status %d: ListSecrets err = %v, want an *APIError", status, err)
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("status %d: redirect target visited %d times", status, got)
		}
	}
	if http.DefaultClient.CheckRedirect != nil {
		t.Fatal("http.DefaultClient.CheckRedirect was set by the SDK")
	}
}

// A caller-supplied HTTPClient keeps its own redirect policy: it is theirs.
func TestClientCallerHTTPClientKeepsItsRedirectPolicy(t *testing.T) {
	origin, hits := redirectFixture(t, http.StatusFound)
	c := &client.Client{BaseURL: origin.URL, Token: testToken, HTTPClient: &http.Client{}}
	_ = c.SetSecret(context.Background(), "demo", "v")
	if got := hits.Load(); got != 1 {
		t.Fatalf("a caller-owned client was rewritten: target visited %d times, want 1", got)
	}
}

// The streamed methods shed the whole-request Timeout but keep the redirect
// policy: a recording download of a 3xx is an error, not a followed GET.
func TestStreamMethodsNeverFollowRedirects(t *testing.T) {
	origin, hits := redirectFixture(t, http.StatusFound)
	for name, hc := range map[string]*http.Client{
		"default":    nil,
		"cli-shaped": {Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	} {
		c := &client.Client{BaseURL: origin.URL, Token: testToken, HTTPClient: hc}
		body, err := c.GetRecording(context.Background(), uuid.New())
		if body != nil {
			body.Close()
		}
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusFound {
			t.Fatalf("%s: err = %v, want an *APIError 302", name, err)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("a stream request followed a redirect (%d)", got)
	}
}
