// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The two sentences the console and the proxies read, pinned by their bytes (the design's UI text).
const (
	policyStampChangedText = "Wardyn closed this request because it could not verify a current policy match. A later attempt needs a new approval."
	policyStampDryRunText  = "This rule would skip the request because Wardyn could not verify a current policy match."
	policyStampUnknownText = "Wardyn could not verify this proxy's policy for the request. No approval was raised. Retry in a moment."
)

// policyStampApprovals is the fake approval service with the optional policy methods the handlers type-assert.
// A nil func leaves that method's answer to the fake (rejoin) or to the zero value.
type policyStampApprovals struct {
	*fakeApprovals
	stamp     func(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error)
	rejoin    func(id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error)
	reconcile func(ap types.ApprovalRequest) (types.ApprovalRequest, error)

	stampCalls, reconcileCalls atomic.Int32
}

func (p *policyStampApprovals) ApprovalPolicyStamp(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	p.stampCalls.Add(1)
	return p.stamp(ctx, runID, kind)
}

func (p *policyStampApprovals) ReconcilePolicyStale(_ context.Context, ap types.ApprovalRequest) (types.ApprovalRequest, error) {
	p.reconcileCalls.Add(1)
	return p.reconcile(ap)
}

// Get answers a missing row as store.ErrNotFound, as the store does: a raise that rejoins reads the row first.
func (p *policyStampApprovals) Get(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	ap, err := p.fakeApprovals.Get(ctx, id)
	if errors.Is(err, errStoreNotFound) {
		return ap, store.ErrNotFound
	}
	return ap, err
}

func (p *policyStampApprovals) Rejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	if p.rejoin == nil {
		return p.fakeApprovals.Rejoin(ctx, id, runID, kind)
	}
	return p.rejoin(id, runID, kind)
}

// policyStampHarness is a harness whose approval service is a policyStampApprovals.
func policyStampHarness(t *testing.T) (*harness, *policyStampApprovals) {
	t.Helper()
	h := newHarness(t)
	svc := &policyStampApprovals{fakeApprovals: h.approvals}
	h.srv.cfg.Approvals = svc
	return h, svc
}

const policyStampEgressScope = `{"host":"pkg.example.com","mode":"wait_for_review"}`

func policyStampReason(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode the error body: %v; body=%s", err, w.Body.String())
	}
	return b.Reason
}

// TestPolicyStampRaiseAnswers: an unproven raiser's raise answers 503 approval_policy_unknown with no row; a stamp-looking
// key in the body reaches the service as nothing.
func TestPolicyStampRaiseAnswers(t *testing.T) {
	h, _ := policyStampHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	raise := `{"kind":"egress_domain","requested_scope":` + policyStampEgressScope + `}`

	h.approvals.requestErr = fmt.Errorf("approval: request: %w", types.ErrApprovalPolicyUnknown)
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, raise)
	var body errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body.Reason != "approval_policy_unknown" || body.Error != policyStampUnknownText {
		t.Fatalf("unproven raiser: %d %s; want 503 approval_policy_unknown with the proxy's sentence", w.Code, w.Body.String())
	}
	if n := len(h.approvals.byID); n != 0 {
		t.Fatalf("rows after the 503 = %d, want none", n)
	}

	h.approvals.requestErr = errors.New("database down")
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, raise); w.Code != http.StatusInternalServerError {
		t.Fatalf("an ordinary raise error: %d, want 500 as before", w.Code)
	}

	// The stamp comes from the request's token and the store, never from the body.
	h.approvals.requestErr = nil
	forged := `{"kind":"egress_domain","policy_generation":9,"policy_digest":"forged","policy_mcp_server":"files",` +
		`"requested_scope":{"host":"pkg.example.com","mode":"wait_for_review","policy_generation":9,"policy_digest":"forged"}}`
	do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, forged)
	for _, req := range h.approvals.requested {
		if req.PolicyGeneration != 0 || req.PolicyDigest != "" || req.PolicyMCPServer != "" {
			t.Errorf("the service was handed a stamp from the body: %+v", req)
		}
	}
}

// TestPolicyStampRejoinAnswers: the rejoin's answers, each before the generic arm.
func TestPolicyStampRejoinAnswers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		found      bool
		wantCode   int
		wantReason string
	}{
		{"found", nil, true, http.StatusOK, ""},
		{"not found", nil, false, http.StatusNotFound, "approval_not_found"},
		{"the raiser fails the gate", fmt.Errorf("store: %w", types.ErrApprovalPolicyUnknown), false, http.StatusServiceUnavailable, "approval_policy_unknown"},
		{"closed as stale", &types.ApprovalPolicyChangedError{RaisedGeneration: 1, CurrentGeneration: 2}, false, http.StatusNotFound, "approval_not_found"},
		{"any other error", errors.New("database down"), false, http.StatusInternalServerError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, svc := policyStampHarness(t)
			tok := h.mintRunToken(t, uuid.New())
			svc.rejoin = func(id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
				return types.ApprovalRequest{ID: id, RunID: runID, Kind: kind, State: types.ApprovalPending}, tc.found, tc.err
			}
			body := `{"kind":"egress_domain","requested_scope":` + policyStampEgressScope + `,"rejoin_id":"` + uuid.New().String() + `"}`
			w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok, body)
			if w.Code != tc.wantCode || (tc.wantReason != "" && policyStampReason(t, w) != tc.wantReason) {
				t.Fatalf("rejoin: %d %s; want %d %q", w.Code, w.Body.String(), tc.wantCode, tc.wantReason)
			}
		})
	}
}

// TestPolicyStampMintAnswer: a mint by a raiser the broker cannot prove answers 503 approval_policy_unknown, the
// reason a proxy reads as "not yet".
func TestPolicyStampMintAnswer(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	h.broker.mintErr = fmt.Errorf("broker: ensure approval: %w", types.ErrApprovalPolicyUnknown)
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, `{"grant_id":"`+uuid.New().String()+`"}`)
	var body errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body.Reason != "approval_policy_unknown" || body.Error != policyStampUnknownText {
		t.Fatalf("mint: %d %s; want 503 approval_policy_unknown with the proxy's sentence", w.Code, w.Body.String())
	}
}

// TestPolicyStampDecideAnswers: writeDecideError over every error a decide returns, and the same through the real
// route: a stale decide is 409 approval_policy_changed.
func TestPolicyStampDecideAnswers(t *testing.T) {
	stale := &types.ApprovalPolicyChangedError{RaisedGeneration: 1, CurrentGeneration: 2, RaisedDigest: "d1", CurrentDigest: "d2"}
	for _, tc := range []struct {
		name       string
		err        error
		wantCode   int
		wantReason string
	}{
		{"stale", stale, http.StatusConflict, "approval_policy_changed"},
		{"stale, wrapped", fmt.Errorf("approval: decide: %w", stale), http.StatusConflict, "approval_policy_changed"},
		{"already decided", approval.ErrAlreadyDecided, http.StatusConflict, "approval_already_decided"},
		{"not found", store.ErrNotFound, http.StatusNotFound, "approval_not_found"},
		{"any other error", errors.New("database down"), http.StatusInternalServerError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeDecideError(w, httptest.NewRequest(http.MethodPost, "/api/v1/approvals/x/approve", nil), tc.err)
			if w.Code != tc.wantCode || (tc.wantReason != "" && policyStampReason(t, w) != tc.wantReason) {
				t.Fatalf("writeDecideError(%v) = %d %s; want %d %q", tc.err, w.Code, w.Body.String(), tc.wantCode, tc.wantReason)
			}
			if tc.wantReason == "approval_policy_changed" && !strings.Contains(w.Body.String(), policyStampChangedText) {
				t.Errorf("409 body = %s; want the design's sentence", w.Body.String())
			}
		})
	}

	h := newHarness(t)
	runID := uuid.New()
	st := &dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: types.RunRunning}
	fa := newFakeApprovals()
	apID := seedPendingApproval(t, fa, runID)
	cfg := baseTestConfig(h, st)
	cfg.Approvals = fa
	cfg.Audit = &syncAudit{}
	srv := New(cfg)
	fa.decideErr = stale
	for _, verb := range []string{"approve", "deny"} {
		w := do(t, srv, http.MethodPost, "/api/v1/approvals/"+apID.String()+"/"+verb, adminToken, "")
		if w.Code != http.StatusConflict || policyStampReason(t, w) != "approval_policy_changed" {
			t.Errorf("%s through the route: %d %s; want 409 approval_policy_changed", verb, w.Code, w.Body.String())
		}
	}
}

// policyStampPollRow is one row of the poll table: what is stored, who polls, and what each policy method answers.
type policyStampPollRow struct {
	name                       string
	kind                       types.ApprovalKind
	state                      types.ApprovalState
	gen                        int
	digest, mcp                string
	changed                    bool
	callerStamp                types.ApprovalPolicyStamp
	gateErr                    error
	reconcileTo                types.ApprovalState
	reconcileErr               error
	wantCode                   int
	wantState                  types.ApprovalState
	wantStampCalls, wantCloses int32
	// grant gives the row a grant; heldBy is the MCP server whose sandbox holds it ("" for a grant no sandbox holds).
	grant  bool
	heldBy string
}

// policyStampSandboxStore is a store whose answers are the run's MCP sandbox rows, a live run and a token lineage no
// stopped pause cut: the /internal liveness gate reads the run, and the epoch gate the lineage, before any door.
type policyStampSandboxStore struct {
	PG   store.PG
	rows []store.RunMCPSandbox
}

func (s policyStampSandboxStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{ID: id, State: types.RunRunning}, nil
}

func (s policyStampSandboxStore) RunTokenLineage(context.Context, uuid.UUID) (bound bool, jti, prev string, err error) {
	return false, "", "", nil
}

func (s policyStampSandboxStore) ListRunMCPSandboxes(context.Context, uuid.UUID) ([]store.RunMCPSandbox, error) {
	return s.rows, nil
}

// TestPolicyStampPoll is P3's handler half, row for row.
func TestPolicyStampPoll(t *testing.T) {
	run1 := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	unknown := fmt.Errorf("store: %w", types.ErrApprovalPolicyUnknown)
	for _, tc := range []policyStampPollRow{
		{name: "an exempt kind skips the gate", kind: types.ApprovalFileDownload, state: types.ApprovalPending, gateErr: unknown,
			wantCode: 200, wantState: types.ApprovalPending},
		{name: "fails the gate, PENDING", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1", gateErr: unknown,
			wantCode: 503, wantStampCalls: 1},
		{name: "fails the gate, APPROVED", kind: types.ApprovalEgressDomain, state: types.ApprovalApproved, gen: 1, digest: "d1", gateErr: unknown,
			wantCode: 503, wantStampCalls: 1},
		{name: "the gate's other errors are 500", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gateErr: errors.New("database down"),
			wantCode: 500, wantStampCalls: 1},
		{name: "a run row, mismatched gate result: the gate names an MCP server for a run token", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1",
			callerStamp: types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}, wantCode: 404, wantStampCalls: 1},
		{name: "an MCP row, polled by the run's proxy: refused before the gate", kind: types.ApprovalEgressDomain, state: types.ApprovalApproved, digest: "m1", mcp: "files",
			callerStamp: run1, wantCode: 404},
		{name: "an unstamped run row, mismatched gate result: the gate names an MCP server for a run token", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, changed: true,
			callerStamp: types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}, wantCode: 404, wantStampCalls: 1},
		{name: "an unstamped run row, polled by the run's proxy, is closed", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, changed: true,
			callerStamp: run1, reconcileTo: types.ApprovalCancelled, wantCode: 200, wantState: types.ApprovalCancelled, wantStampCalls: 1, wantCloses: 1},
		{name: "a legacy credential row of an MCP-held grant, polled by the run's proxy: not found, nothing closed", kind: types.ApprovalCredential,
			state: types.ApprovalPending, changed: true, grant: true, heldBy: "files", callerStamp: run1, wantCode: 404},
		{name: "a legacy credential row of a grant no sandbox holds, polled by the run's proxy, is closed", kind: types.ApprovalCredential,
			state: types.ApprovalPending, changed: true, grant: true, callerStamp: run1, reconcileTo: types.ApprovalCancelled, wantCode: 200,
			wantState: types.ApprovalCancelled, wantStampCalls: 1, wantCloses: 1},
		{name: "its own PENDING row, current", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 2, digest: "d2",
			callerStamp: run1, wantCode: 200, wantState: types.ApprovalPending, wantStampCalls: 1},
		{name: "its own PENDING row, stale: closed", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1", changed: true,
			callerStamp: run1, reconcileTo: types.ApprovalCancelled, wantCode: 200, wantState: types.ApprovalCancelled, wantStampCalls: 1, wantCloses: 1},
		{name: "its own PENDING row, stale, an abandon made it current first", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1",
			changed: true, callerStamp: run1, reconcileTo: types.ApprovalPending, wantCode: 200, wantState: types.ApprovalPending, wantStampCalls: 1, wantCloses: 1},
		{name: "the locked gate fails after the plain one passed", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1", changed: true,
			callerStamp: run1, reconcileErr: unknown, wantCode: 503, wantStampCalls: 1, wantCloses: 1},
		{name: "the close fails otherwise", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1", changed: true,
			callerStamp: run1, reconcileErr: errors.New("database down"), wantCode: 500, wantStampCalls: 1, wantCloses: 1},
		{name: "a decided row of its own, stamped by the older generation (the pre-B0 proxy residual)", kind: types.ApprovalEgressDomain, state: types.ApprovalApproved,
			gen: 1, digest: "d1", callerStamp: run1, wantCode: 200, wantState: types.ApprovalApproved, wantStampCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, svc := policyStampHarness(t)
			runID := uuid.New()
			tok := h.mintRunToken(t, runID)
			id := uuid.New()
			row := types.ApprovalRequest{ID: id, RunID: runID, Kind: tc.kind, State: tc.state,
				RequestedScope: json.RawMessage(policyStampEgressScope), RequestedAt: time.Now().UTC(),
				PolicyGeneration: tc.gen, PolicyDigest: tc.digest, PolicyMCPServer: tc.mcp, PolicyChanged: tc.changed}
			if tc.grant {
				grantID := uuid.New()
				row.GrantID = &grantID
				held := []store.RunMCPSandbox{{RunID: runID, ServerKey: "other", GrantIDs: []uuid.UUID{uuid.New()}}}
				if tc.heldBy != "" {
					held = append(held, store.RunMCPSandbox{RunID: runID, ServerKey: tc.heldBy, GrantIDs: []uuid.UUID{grantID}})
				}
				h.srv.cfg.Store = overPG(policyStampSandboxStore{rows: held})
			}
			h.approvals.byID[id] = row
			svc.stamp = func(context.Context, uuid.UUID, types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
				return tc.callerStamp, tc.gateErr
			}
			svc.reconcile = func(ap types.ApprovalRequest) (types.ApprovalRequest, error) {
				if tc.reconcileErr != nil {
					return types.ApprovalRequest{}, tc.reconcileErr
				}
				ap.State = tc.reconcileTo
				return ap, nil
			}
			w := do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, "")
			if w.Code != tc.wantCode {
				t.Fatalf("poll: %d %s; want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			if tc.wantCode == http.StatusOK {
				var got sandboxApproval
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.State != tc.wantState {
					t.Fatalf("poll state = %q (%v); want %q", got.State, err, tc.wantState)
				}
			}
			if tc.wantCode == http.StatusServiceUnavailable && policyStampReason(t, w) != "approval_policy_unknown" {
				t.Errorf("503 reason = %q, want approval_policy_unknown", policyStampReason(t, w))
			}
			if got := svc.stampCalls.Load(); got != tc.wantStampCalls {
				t.Errorf("gate calls = %d, want %d", got, tc.wantStampCalls)
			}
			if got := svc.reconcileCalls.Load(); got != tc.wantCloses {
				t.Errorf("close calls = %d, want %d", got, tc.wantCloses)
			}
		})
	}
}

// policyStampMCPCaller is one MCP server of a run for the real-caller poll tests: its key, its proxy's token and whether
// its sandbox holds the row's grant.
type policyStampMCPCaller struct {
	key  string
	tok  string
	held bool
}

// policyStampMCPPoll serves a run whose MCP servers are keys, in that order (the order of their rows, as the store
// lists them by ordinal), through the real MCP door. The approval service answers each caller's stamp from the request
// the door built: an MCP key for an MCP proxy's token, the run's own for the agent's. grantHeldBy names the servers
// whose sandbox holds the row's grant. It returns the server, the agent's token, the callers and the service.
func policyStampMCPPoll(t *testing.T, keys, grantHeldBy []string) (*mcpAuthFixture, map[string]policyStampMCPCaller, *policyStampApprovals) {
	t.Helper()
	var svc *policyStampApprovals
	var grant uuid.UUID
	f := newMCPAuthFixtureWith(t, func(cfg *Config, f *mcpAuthFixture) {
		svc = &policyStampApprovals{fakeApprovals: f.h.approvals}
		svc.stamp = func(ctx context.Context, _ uuid.UUID, _ types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
			if key := audit.MCPSandboxOf(ctx); key != "" {
				return types.ApprovalPolicyStamp{Digest: "m1", MCPServer: key}, nil
			}
			return types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}, nil
		}
		svc.reconcile = func(ap types.ApprovalRequest) (types.ApprovalRequest, error) {
			ap.State = types.ApprovalCancelled
			return ap, nil
		}
		cfg.Approvals = svc
		grant = f.grant
	})
	callers := map[string]policyStampMCPCaller{}
	f.rows.rows = nil
	for i, key := range keys {
		id := mcpProxyToken(t, f.h, f.runID)
		row := store.RunMCPSandbox{RunID: f.runID, Ordinal: i, ServerKey: key, State: store.MCPSandboxReady, CPTokenJTI: id.JTI}
		held := slices.Contains(grantHeldBy, key)
		if held {
			row.GrantIDs = []uuid.UUID{grant}
		}
		f.rows.rows = append(f.rows.rows, row)
		callers[key] = policyStampMCPCaller{key: key, tok: id.Token, held: held}
	}
	return f, callers, svc
}

// TestPolicyStampMCPCredentialPoll: the poll of a credential row through the real MCP door. A normally stored row
// carries no mcp_sandbox label, so the grant assignment names its subject: each server whose own sandbox holds the
// grant sees it, whichever the ordinal order of the run's servers, and the run's proxy and every other server get
// not found with no close. A stamped row is its stamp's server's, and an exempt kind is the run's proxy's.
func TestPolicyStampMCPCredentialPoll(t *testing.T) {
	grantHolders := [][]string{{"files"}, {"files", "other"}}
	for _, order := range [][]string{{"files", "other", "third"}, {"third", "other", "files"}} {
		for _, holders := range grantHolders {
			t.Run(fmt.Sprintf("servers %v, grant held by %v", order, holders), func(t *testing.T) {
				f, callers, svc := policyStampMCPPoll(t, order, holders)
				id := uuid.New()
				row := types.ApprovalRequest{ID: id, RunID: f.runID, GrantID: &f.grant, Kind: types.ApprovalCredential, State: types.ApprovalPending,
					RequestedScope: json.RawMessage(`{"lane":"env_secret"}`), RequestedAt: time.Now().UTC(), PolicyChanged: true}
				f.h.approvals.byID[id] = row
				path := "/api/v1/internal/approvals/" + id.String()
				for _, key := range order {
					c := callers[key]
					before := svc.reconcileCalls.Load()
					w := do(t, f.srv, http.MethodGet, path, c.tok, "")
					wantCode, wantCloses := http.StatusNotFound, int32(0)
					if c.held {
						wantCode, wantCloses = http.StatusOK, 1
					}
					if w.Code != wantCode || svc.reconcileCalls.Load()-before != wantCloses {
						t.Errorf("%s (holds the grant: %v): %d %s, closes %d; want %d and %d closes",
							key, c.held, w.Code, w.Body.String(), svc.reconcileCalls.Load()-before, wantCode, wantCloses)
					}
					if c.held {
						var got sandboxApproval
						if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.State != types.ApprovalCancelled {
							t.Errorf("%s: state = %q (%v), want the closed row", key, got.State, err)
						}
					}
				}
				before := svc.reconcileCalls.Load()
				if w := do(t, f.srv, http.MethodGet, path, f.agent, ""); w.Code != http.StatusNotFound || svc.reconcileCalls.Load() != before {
					t.Errorf("the run's proxy: %d %s, closes %d; want 404 with no close while a sandbox holds the grant",
						w.Code, w.Body.String(), svc.reconcileCalls.Load()-before)
				}
			})
		}
	}

	t.Run("a grant no sandbox holds is the run's proxy's", func(t *testing.T) {
		f, callers, svc := policyStampMCPPoll(t, []string{"files", "other"}, nil)
		id := uuid.New()
		f.h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: f.runID, GrantID: &f.grant, Kind: types.ApprovalCredential,
			State: types.ApprovalPending, RequestedScope: json.RawMessage(`{"lane":"env_secret"}`), RequestedAt: time.Now().UTC(), PolicyChanged: true}
		path := "/api/v1/internal/approvals/" + id.String()
		for key, c := range callers {
			if w := do(t, f.srv, http.MethodGet, path, c.tok, ""); w.Code != http.StatusNotFound {
				t.Errorf("%s: %d, want 404", key, w.Code)
			}
		}
		if n := svc.reconcileCalls.Load(); n != 0 {
			t.Fatalf("closes by a server = %d, want 0", n)
		}
		if w := do(t, f.srv, http.MethodGet, path, f.agent, ""); w.Code != http.StatusOK || svc.reconcileCalls.Load() != 1 {
			t.Errorf("the run's proxy: %d %s, closes %d; want 200 and one close", w.Code, w.Body.String(), svc.reconcileCalls.Load())
		}
	})

	t.Run("a stamped row is its stamp's server's, whatever the grant assignment", func(t *testing.T) {
		f, callers, svc := policyStampMCPPoll(t, []string{"files", "other"}, []string{"other"})
		id := uuid.New()
		f.h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: f.runID, GrantID: &f.grant, Kind: types.ApprovalCredential,
			State: types.ApprovalPending, RequestedScope: json.RawMessage(`{"lane":"env_secret"}`), RequestedAt: time.Now().UTC(),
			PolicyDigest: "old", PolicyMCPServer: "files", PolicyChanged: true}
		path := "/api/v1/internal/approvals/" + id.String()
		if w := do(t, f.srv, http.MethodGet, path, callers["other"].tok, ""); w.Code != http.StatusNotFound {
			t.Errorf("the server the grant is assigned to: %d, want 404", w.Code)
		}
		if w := do(t, f.srv, http.MethodGet, path, f.agent, ""); w.Code != http.StatusNotFound {
			t.Errorf("the run's proxy: %d, want 404", w.Code)
		}
		if n := svc.reconcileCalls.Load(); n != 0 {
			t.Fatalf("closes by another subject = %d, want 0", n)
		}
		if w := do(t, f.srv, http.MethodGet, path, callers["files"].tok, ""); w.Code != http.StatusOK || svc.reconcileCalls.Load() != 1 {
			t.Errorf("the stamped server: %d %s, closes %d; want 200 and one close", w.Code, w.Body.String(), svc.reconcileCalls.Load())
		}
	})

	t.Run("an MCP server's egress hold is that server's, whichever caller polls it", func(t *testing.T) {
		f, callers, svc := policyStampMCPPoll(t, []string{"files", "other"}, nil)
		id := uuid.New()
		f.h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: f.runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
			RequestedScope: json.RawMessage(`{"host":"pkg.example.com","mode":"wait_for_review","mcp_sandbox":"files"}`), RequestedAt: time.Now().UTC(),
			PolicyDigest: "m1", PolicyMCPServer: "files"}
		path := "/api/v1/internal/approvals/" + id.String()
		for name, tok := range map[string]string{"another server": callers["other"].tok, "the run's proxy": f.agent} {
			if w := do(t, f.srv, http.MethodGet, path, tok, ""); w.Code != http.StatusNotFound {
				t.Errorf("%s: %d, want 404", name, w.Code)
			}
		}
		if n := svc.stampCalls.Load(); n != 0 {
			t.Errorf("gate calls after the refusals = %d, want 0: the outer check refuses first", n)
		}
		if w := do(t, f.srv, http.MethodGet, path, callers["files"].tok, ""); w.Code != http.StatusOK {
			t.Errorf("its own server: %d %s, want 200", w.Code, w.Body.String())
		}
	})

	// A credential's scope is the grant's own, so a member shaped like an MCP label decides nothing: the stamp, or
	// for a row with none the grant assignment, does.
	t.Run("an mcp_sandbox-shaped member of a credential's scope names no subject", func(t *testing.T) {
		const scope = `{"repo":"acme/app","mcp_sandbox":"%s"}`
		for _, tc := range []struct {
			name         string
			label        string
			stamp        bool
			holders      []string
			owner        string // "" is the run's proxy
			wantRefusing []string
		}{
			{"stamped for files, scope names another server", "other", true, nil, "files", []string{"other", ""}},
			{"stamped for files, scope names the run's own", "", true, nil, "files", []string{"other", ""}},
			{"stamped for files, scope names files", "files", true, nil, "files", []string{"other", ""}},
			{"legacy, held by files, scope names another server", "other", false, []string{"files"}, "files", []string{"other", ""}},
			{"legacy, held by files, scope names the run's own", "", false, []string{"files"}, "files", []string{"other", ""}},
			{"legacy, held by nobody, scope names files", "files", false, nil, "", []string{"files", "other"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, callers, svc := policyStampMCPPoll(t, []string{"files", "other"}, tc.holders)
				id := uuid.New()
				row := types.ApprovalRequest{ID: id, RunID: f.runID, GrantID: &f.grant, Kind: types.ApprovalCredential, State: types.ApprovalPending,
					RequestedScope: json.RawMessage(fmt.Sprintf(scope, tc.label)), RequestedAt: time.Now().UTC(), PolicyChanged: true}
				if tc.stamp {
					row.PolicyDigest, row.PolicyMCPServer = "old", tc.owner
				}
				f.h.approvals.byID[id] = row
				path := "/api/v1/internal/approvals/" + id.String()
				tokOf := func(key string) string {
					if key == "" {
						return f.agent
					}
					return callers[key].tok
				}
				for _, key := range tc.wantRefusing {
					if w := do(t, f.srv, http.MethodGet, path, tokOf(key), ""); w.Code != http.StatusNotFound {
						t.Errorf("caller %q: %d %s, want 404", key, w.Code, w.Body.String())
					}
				}
				if n := svc.reconcileCalls.Load(); n != 0 {
					t.Fatalf("closes by a caller that is not the subject = %d, want 0", n)
				}
				if w := do(t, f.srv, http.MethodGet, path, tokOf(tc.owner), ""); w.Code != http.StatusOK || svc.reconcileCalls.Load() != 1 {
					t.Errorf("the owner %q: %d %s, closes %d; want 200 and one close", tc.owner, w.Code, w.Body.String(), svc.reconcileCalls.Load())
				}
			})
		}
	})

	t.Run("an exempt kind is the run's proxy's, and no server reaches it", func(t *testing.T) {
		f, callers, svc := policyStampMCPPoll(t, []string{"files"}, []string{"files"})
		id := uuid.New()
		f.h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: f.runID, Kind: types.ApprovalFileDownload, State: types.ApprovalPending,
			RequestedScope: json.RawMessage(`{"url":"https://example.com/x"}`), RequestedAt: time.Now().UTC()}
		path := "/api/v1/internal/approvals/" + id.String()
		if w := do(t, f.srv, http.MethodGet, path, callers["files"].tok, ""); w.Code != http.StatusNotFound {
			t.Errorf("an MCP server: %d %s, want 404", w.Code, w.Body.String())
		}
		if w := do(t, f.srv, http.MethodGet, path, f.agent, ""); w.Code != http.StatusOK {
			t.Errorf("the run's proxy: %d %s, want 200", w.Code, w.Body.String())
		}
		if n := svc.stampCalls.Load(); n != 0 {
			t.Errorf("gate calls = %d, want none for an exempt kind", n)
		}
	})

	t.Run("another run's credential row is not found for any caller", func(t *testing.T) {
		f, callers, _ := policyStampMCPPoll(t, []string{"files"}, []string{"files"})
		id := uuid.New()
		f.h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: uuid.New(), GrantID: &f.grant, Kind: types.ApprovalCredential,
			State: types.ApprovalPending, RequestedScope: json.RawMessage(`{"lane":"env_secret"}`), RequestedAt: time.Now().UTC()}
		path := "/api/v1/internal/approvals/" + id.String()
		for name, tok := range map[string]string{"files": callers["files"].tok, "the run's proxy": f.agent} {
			if w := do(t, f.srv, http.MethodGet, path, tok, ""); w.Code != http.StatusNotFound {
				t.Errorf("%s: %d, want 404", name, w.Code)
			}
		}
	})
}

// TestPolicyStampPollWithoutTheMethods: a service without the optional methods cannot name the poller's subject, so
// a stamped row is answered the retryable 503 approval_policy_unknown with no row state and the row is left as it
// was; a row with no stamp has no subject to check and is served as it always was.
func TestPolicyStampPollWithoutTheMethods(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stamped bool
		want    int
	}{
		{"a stamped row", true, http.StatusServiceUnavailable},
		{"a row with no stamp", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			runID := uuid.New()
			tok := h.mintRunToken(t, runID)
			id := uuid.New()
			row := types.ApprovalRequest{ID: id, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
				RequestedScope: json.RawMessage(policyStampEgressScope)}
			if tc.stamped {
				row.PolicyGeneration, row.PolicyDigest, row.PolicyChanged = 1, "d1", true
			}
			h.approvals.byID[id] = row
			w := do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, "")
			if w.Code != tc.want {
				t.Fatalf("poll: %d %s; want %d", w.Code, w.Body.String(), tc.want)
			}
			if tc.want == http.StatusServiceUnavailable {
				if policyStampReason(t, w) != reasonApprovalPolicyUnknown || strings.Contains(w.Body.String(), `"state"`) {
					t.Errorf("refusal = %s, want %s with no row state", w.Body.String(), reasonApprovalPolicyUnknown)
				}
			} else if got := decodeState(t, w.Body.Bytes()); got != types.ApprovalPending {
				t.Errorf("answered state = %s, want PENDING", got)
			}
			if got := h.approvals.byID[id]; got.State != types.ApprovalPending || got.PolicyChanged != tc.stamped {
				t.Errorf("row after the poll = %+v, want it unchanged", got)
			}
		})
	}
}

// TestPolicyStampDecidable is P6: decidable is today's verdict and NOT policy_changed, at projectDecidable and at
// mayDecide, with the row's own flag read as it is.
func TestPolicyStampDecidable(t *testing.T) {
	ast := newAuthzStore()
	aap := newAuthzApprovals(ast)
	h := newHarness(t)
	cfg := baseTestConfig(h, ast)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Approvals = aap
	srv := New(cfg)
	const sub = "sub-policy-stamp-admin"
	admin := ssoSession(t, sub, "admin@corp.example", oidc.RoleAdmin)
	runID := uuid.New()
	ast.mu.Lock()
	ast.runs[runID] = types.AgentRun{ID: runID, CreatedBy: "sub-someone", State: types.RunRunning}
	run := ast.runs[runID]
	ast.mu.Unlock()

	type want struct {
		decidable *bool
		changed   bool
	}
	yes, no := true, false
	rows := map[string]struct {
		state   types.ApprovalState
		changed bool
		kind    types.ApprovalKind
		want    want
	}{
		"PENDING, current":                {types.ApprovalPending, false, types.ApprovalEgressDomain, want{&yes, false}},
		"PENDING, policy changed":         {types.ApprovalPending, true, types.ApprovalEgressDomain, want{&no, true}},
		"PENDING, kind not decidable":     {types.ApprovalPending, false, types.ApprovalCredentialReauth, want{&no, false}},
		"PENDING, changed, not decidable": {types.ApprovalPending, true, types.ApprovalCredentialReauth, want{&no, true}},
		"decided":                         {types.ApprovalApproved, false, types.ApprovalEgressDomain, want{nil, false}},
	}
	ids := map[string]uuid.UUID{}
	aap.mu.Lock()
	for name, r := range rows {
		id := uuid.New()
		ids[name] = id
		aap.byID[id] = types.ApprovalRequest{ID: id, RunID: runID, Kind: r.kind, State: r.state, PolicyChanged: r.changed,
			RequestedScope: json.RawMessage(`{"host":"` + id.String() + `.example","mode":"wait_for_review"}`), RequestedAt: time.Now().UTC()}
	}
	aap.mu.Unlock()

	w := doSSO(t, srv, http.MethodGet, "/api/v1/approvals?state=&run_id="+runID.String(), admin, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /approvals: %d %s", w.Code, w.Body.String())
	}
	var got []types.ApprovalRequest
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byID := map[uuid.UUID]types.ApprovalRequest{}
	for _, ap := range got {
		byID[ap.ID] = ap
	}
	adminCtx := withOIDCRole(withOIDCEmail(withOIDCHuman(context.Background(), sub), "admin@corp.example"), oidc.RoleAdmin)
	for name, r := range rows {
		ap, ok := byID[ids[name]]
		if !ok {
			t.Errorf("%s: the row is not listed", name)
			continue
		}
		if (ap.Decidable == nil) != (r.want.decidable == nil) || (ap.Decidable != nil && *ap.Decidable != *r.want.decidable) || ap.PolicyChanged != r.want.changed {
			t.Errorf("%s: projected decidable=%v policy_changed=%v; want %v, %v", name, ap.Decidable, ap.PolicyChanged, r.want.decidable, r.want.changed)
		}
		if r.state != types.ApprovalPending || r.kind == types.ApprovalCredentialReauth {
			continue
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+ap.ID.String()+"/approve", nil).WithContext(adminCtx)
		if may := srv.mayDecide(req, ap, run); may != *r.want.decidable {
			t.Errorf("%s: mayDecide = %v, want %v", name, may, *r.want.decidable)
		}
	}
}

// TestPolicyStampDryRunOnAStaleRow: a dry run over a row already known to be policy-stale answers the refusal's own 409
// and records no would_approve, because enforcing the same rule would meet the fence. A current row is a would-approve as
// before. The draft's dry run (report) writes no row either way, and no dry run closes the row.
func TestPolicyStampDryRunOnAStaleRow(t *testing.T) {
	t.Setenv(envApprovalRules, approvalRulesDryRun)
	for _, tc := range []struct {
		name          string
		stale, report bool
		wantCode      int
		wantReason    string
		wantRows      int // approval.policy.would_approve rows after the call, the raise's own dry run included
	}{
		{"live dry run, current row", false, false, http.StatusOK, "status_200", 2},
		{"live dry run, stale row", true, false, http.StatusConflict, "approval_policy_changed", 1},
		{"draft dry run, stale row", true, true, http.StatusConflict, "approval_policy_changed", 1},
		{"draft dry run, current row", false, true, http.StatusOK, "status_200", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRuleFix(t)
			_, created := f.raise(types.ApprovalEgressDomain, ruleEgressScope)
			if n := len(f.rows("approval.policy.would_approve")); n != 1 {
				t.Fatalf("the raise's own dry run wrote %d would_approve rows, want 1", n)
			}
			f.aps.mu.Lock()
			ap := f.aps.byID[created.ID]
			ap.PolicyChanged = tc.stale
			f.aps.byID[created.ID] = ap
			f.aps.mu.Unlock()
			rule := f.st.rules[0]
			m, ok, err := f.srv.matchApprovalRule(context.Background(), rule, ap, f.run)
			if err != nil || !ok {
				t.Fatalf("the rule does not match the row: %v %v", ok, err)
			}
			code, reason := f.srv.policyDecide(context.Background(), created.ID, &policyDecider{rule: rule, m: m, dryRun: true, report: tc.report})
			if code != tc.wantCode || reason != tc.wantReason {
				t.Fatalf("dry run answered %d %q; want %d %q", code, reason, tc.wantCode, tc.wantReason)
			}
			if n := len(f.rows("approval.policy.would_approve")); n != tc.wantRows {
				t.Errorf("would_approve rows = %d, want %d", n, tc.wantRows)
			}
			if tc.stale {
				// The dry run's text says what the rule would do, not that Wardyn closed the request.
				d := &policyDecider{rule: rule, m: m, dryRun: true, report: tc.report}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+created.ID.String()+"/approve", nil).
					WithContext(withPolicyDecider(context.Background(), d))
				w := httptest.NewRecorder()
				if !f.srv.policyDryRunStop(w, req, ap, "") || w.Code != http.StatusConflict {
					t.Fatalf("dry run stop: %d %s; want 409", w.Code, w.Body.String())
				}
				var body errorBody
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Reason != "approval_policy_changed" || body.Error != policyStampDryRunText {
					t.Errorf("dry run body = %s; want approval_policy_changed with %q", w.Body.String(), policyStampDryRunText)
				}
			}
			if s := f.state(created.ID); s != types.ApprovalPending || f.aps.decides != 0 || len(f.rows("approval.cancel")) != 0 || len(f.rows("approval.decide")) != 0 {
				t.Errorf("a dry run changed the row: state %s, %d decides, %d cancel rows, %d decide rows; want none", s, f.aps.decides, len(f.rows("approval.cancel")), len(f.rows("approval.decide")))
			}
		})
	}
}

// policyStampEnv is the rule-rows deployment over Postgres with the optional policy methods on its approval service:
// the real store gate, the real decide, and the handlers under test.
type policyStampEnv struct{ *ruleRowsEnv }

// policyStampPGService is pgApprovalService with the rejoin and the poll's close, as the daemon's adapter has them.
// The close writes no audit row here: the FSM owns that row, and the tests that read it say so.
type policyStampPGService struct{ pgApprovalService }

func (a policyStampPGService) Rejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	return approval.Rejoin(ctx, a, id, runID, kind)
}

func (a policyStampPGService) ReconcilePolicyStale(ctx context.Context, ap types.ApprovalRequest) (types.ApprovalRequest, error) {
	closed, _, err := a.PG.ReconcilePolicyStale(ctx, ap.ID, ap.RunID, ap.Kind)
	return closed, err
}

func (a policyStampPGService) TakeOver(ctx context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error) {
	return a.PG.TakeOverApproval(ctx, id, holder)
}

func (a policyStampPGService) HandBack(ctx context.Context, id uuid.UUID, holder string, at time.Time) (types.ApprovalRequest, error) {
	return a.PG.HandBackApproval(ctx, id, holder, at)
}

func newPolicyStampEnv(t *testing.T) *policyStampEnv {
	t.Helper()
	e := &policyStampEnv{newRuleRowsEnv(t)}
	e.srv.cfg.Approvals = policyStampPGService{pgApprovalService{PG: e.pg, rec: e.cfg.Audit}}
	return e
}

// policyStampRun is a run with its first proxy's token and the token's id.
type policyStampRun struct {
	ruleRowsRun
	jti string
}

func (e *policyStampEnv) mint(runID uuid.UUID) (tok, jti string) {
	e.t.Helper()
	id, err := e.h.idp.MintRunIdentity(context.Background(), runID, "alice@example.com", "", internalAudience, false)
	if err != nil {
		e.t.Fatalf("mint a run token: %v", err)
	}
	return id.Token, id.JTI
}

func (e *policyStampEnv) newPolicyRun() policyStampRun {
	e.t.Helper()
	r := policyStampRun{ruleRowsRun: e.newRun()}
	r.tok, r.jti = e.mint(r.id)
	if !types.StampAssignedUnconfirmed {
		// Choice (i) refuses a raise on a start Wardyn did not confirm, so the first generation's start is confirmed too.
		ctx := context.Background()
		if _, err := e.pg.BeginProxyStart(ctx, r.id, 1, r.jti, store.ProxyStartExpected, false); err != nil {
			e.t.Fatalf("begin the first start: %v", err)
		}
		if _, err := e.pg.AnswerProxyStart(ctx, r.id, 1, "sha-gen-1", proxyReportGrace); err != nil {
			e.t.Fatalf("answer the first start: %v", err)
		}
		if _, err := e.pg.ReportProxyStart(ctx, r.id, r.jti, "sha-gen-1"); err != nil {
			e.t.Fatalf("report the first start: %v", err)
		}
	}
	return r
}

// advance writes the next policy generation of the run, as a revive (fresh a new proxy's token, retired the old
// proxy's) or an in-place edit (fresh "edit-..."). It begins that generation's start and, when confirm, settles it
// enforced as the new proxy's own report does.
func (e *policyStampEnv) advance(run policyStampRun, fresh string, retired []string, inPlace, confirm bool) int {
	e.t.Helper()
	ctx := context.Background()
	st, found, err := e.pg.RunPolicyState(ctx, run.id)
	if err != nil || !found {
		e.t.Fatalf("read the run's policy state: %v (found %v)", err, found)
	}
	gen, err := e.pg.AdvanceRunPolicyGeneration(ctx, run.id, store.NewestPolicySlot(st), fmt.Sprintf("sha256:d%d", len(st.Generations)+1), retired, fresh, nil)
	if err != nil {
		e.t.Fatalf("advance the run's policy generation: %v", err)
	}
	proxyJTI := fresh
	if inPlace {
		proxyJTI = retired[0]
	}
	if _, err := e.pg.BeginProxyStart(ctx, run.id, gen, proxyJTI, store.ProxyStartExpected, inPlace); err != nil {
		e.t.Fatalf("begin the start: %v", err)
	}
	if !confirm {
		return gen
	}
	sha := fmt.Sprintf("sha-gen-%d", gen)
	if _, err := e.pg.AnswerProxyStart(ctx, run.id, gen, sha, proxyReportGrace); err != nil {
		e.t.Fatalf("answer the start: %v", err)
	}
	if _, err := e.pg.ReportProxyStart(ctx, run.id, proxyJTI, sha); err != nil {
		e.t.Fatalf("report the start: %v", err)
	}
	return gen
}

// revive is a confirmed revive: the old proxy's token retired, a new proxy enforcing generation 2 (or the next).
func (e *policyStampEnv) revive(run policyStampRun) policyStampRun {
	e.t.Helper()
	next := policyStampRun{ruleRowsRun: run.ruleRowsRun}
	next.tok, next.jti = e.mint(run.id)
	e.advance(run, next.jti, []string{run.jti}, false, true)
	return next
}

func (e *policyStampEnv) row(id uuid.UUID) types.ApprovalRequest {
	e.t.Helper()
	ap, err := e.pg.GetApproval(context.Background(), id)
	if err != nil {
		e.t.Fatalf("read approval %s: %v", id, err)
	}
	return ap
}

func (e *policyStampEnv) rowCount(runID uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM approvals WHERE run_id = $1`, runID).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *policyStampEnv) post(tok, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	return do(e.t, e.srv, http.MethodPost, "/api/v1/internal/approvals", tok, body)
}

func (e *policyStampEnv) poll(tok string, id uuid.UUID) *httptest.ResponseRecorder {
	e.t.Helper()
	return do(e.t, e.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, "")
}

func (e *policyStampEnv) wantReason(w *httptest.ResponseRecorder, code int, reason string) {
	e.t.Helper()
	if w.Code != code || (reason != "" && policyStampReason(e.t, w) != reason) {
		e.t.Fatalf("answered %d %s; want %d %q", w.Code, w.Body.String(), code, reason)
	}
}

// policyStampDecider is one way a decision reaches a row: a person, the admin token, or an enforce-mode approval
// rule through the real policy decision entry, which carries no run claims.
type policyStampDecider struct {
	name string
	rule bool
	// actor and actorType are who the audit rows name for a non-rule decider.
	actor     string
	actorType types.ActorType
	call      func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder
}

func policyStampDeciders() []policyStampDecider {
	verb := func(who, v string) policyStampDecider {
		actor, actorType := govSubAlice, types.ActorHuman
		if who == "the admin token" {
			actor, actorType = adminTokenPrincipal, types.ActorSystem
		}
		return policyStampDecider{name: who + " " + v, actor: actor, actorType: actorType, call: func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder {
			path := "/api/v1/approvals/" + id.String() + "/" + v
			if who == "the admin token" {
				return do(e.t, e.srv, http.MethodPost, path, adminToken, "")
			}
			return e.call(e.alice, http.MethodPost, path, "")
		}}
	}
	return []policyStampDecider{verb("a person", "approve"), verb("a person", "deny"), verb("the admin token", "approve"),
		{name: "an approval rule", rule: true}}
}

// staleRow is a PENDING egress hold that has gone stale: the run proxy's, raised under generation 1 before a confirmed
// revive, or an MCP server's, raised under its sandbox's digest before the digest moved.
func (e *policyStampEnv) staleRow(mcp bool) (uuid.UUID, policyStampRun) {
	e.t.Helper()
	run := e.newPolicyRun()
	if !mcp {
		id := e.raise(run.ruleRowsRun, ruleRowsHost).ID
		e.revive(run)
		return id, run
	}
	ctx, id := context.Background(), uuid.New()
	if _, err := e.pg.CreateApproval(mcpRaiseCtx(ctx, e.t, e.pool, run.id, "files"), types.ApprovalRequest{ID: id, RunID: run.id, Kind: types.ApprovalEgressDomain,
		RequestedScope: json.RawMessage(`{"host":"` + ruleRowsHost + `","mcp_sandbox":"files"}`), State: types.ApprovalPending, RequestedAt: time.Now().UTC()}); err != nil {
		e.t.Fatalf("raise the MCP hold: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET policy_digest = 'sha256:moved' WHERE run_id = $1 AND server_key = 'files'`, run.id); err != nil {
		e.t.Fatal(err)
	}
	return id, run
}

// fire sends d's decision on row id of run and answers the status and wire reason. A rule is written for the run's
// repository after the row was raised, and its match is the one the matcher gives; an MCP server's hold never matches
// a rule, so the decision entry is asked with a match shaped as the run's row, and its own re-check answers.
func (e *policyStampEnv) fire(d policyStampDecider, id uuid.UUID, run policyStampRun) (code int, reason string, rule types.ApprovalRule) {
	e.t.Helper()
	if !d.rule {
		w := d.call(e, id)
		return w.Code, policyStampReason(e.t, w), rule
	}
	ctx := context.Background()
	rule = e.putRule(run.ruleRowsRun)
	got, err := e.pg.GetRun(ctx, run.id)
	if err != nil {
		e.t.Fatal(err)
	}
	m, ok, err := e.srv.matchApprovalRule(ctx, rule, e.row(id), got)
	if err != nil {
		e.t.Fatal(err)
	}
	if !ok {
		m = types.ApprovalPolicyMatch{RuleID: rule.ID, RuleName: rule.Name, RuleVersion: rule.Version, Matched: map[string]string{"host": ruleRowsHost, "repo": run.repo}}
	}
	code, reason = e.srv.policyDecide(context.Background(), id, &policyDecider{rule: rule, m: m})
	return code, reason, rule
}

// auditFor is the rows of action and outcome that name approval id.
func (e *policyStampEnv) auditFor(action, outcome string, id uuid.UUID) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range e.audits(action) {
		if (outcome == "" || ev.Outcome == outcome) && (ev.Target == id.String() || strings.Contains(string(ev.Data), id.String())) {
			out = append(out, ev)
		}
	}
	return out
}

// TestPG_PolicyStampEveryDeciderIsRefusedOnAStaleRow is P1 end to end and P8's handler half: a stale run-proxy hold and
// a stale MCP hold, each decided by a person, the admin token and an enforce-mode rule with no run claims. A decision
// that reaches the fence answers 409 approval_policy_changed and the row ends CANCELLED as policy_changed. A rule never
// matches an MCP server's hold, so for that row it is refused before the fence (403) and the row stays PENDING.
func TestPG_PolicyStampEveryDeciderIsRefusedOnAStaleRow(t *testing.T) {
	e := newPolicyStampEnv(t)
	for _, mcp := range []bool{false, true} {
		for _, d := range policyStampDeciders() {
			name := d.name + ", run row"
			if mcp {
				name = d.name + ", MCP row"
			}
			t.Run(name, func(t *testing.T) {
				e.t = t
				id, run := e.staleRow(mcp)
				code, reason, _ := e.fire(d, id, run)
				got := e.row(id)
				if d.rule && mcp {
					if code != http.StatusForbidden || reason != reasonApprovalRuleNotApplicable || got.State != types.ApprovalPending {
						t.Fatalf("rule on an MCP hold: %d %q, row %s; want 403 %s and PENDING", code, reason, got.State, reasonApprovalRuleNotApplicable)
					}
					return
				}
				if code != http.StatusConflict || reason != "approval_policy_changed" {
					t.Fatalf("answered %d %q; want 409 approval_policy_changed", code, reason)
				}
				if got.State != types.ApprovalCancelled || got.Reason != "policy_changed" || got.DecidedBy != "system" {
					t.Fatalf("row after the refusal: %s %q by %q; want CANCELLED, policy_changed, system", got.State, got.Reason, got.DecidedBy)
				}
			})
		}
	}
}

// TestPG_PolicyStampCurrentRuleDecides is the control: the same rule on a current row decides it, as policy:<rule id>.
func TestPG_PolicyStampCurrentRuleDecides(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	id := e.raise(run.ruleRowsRun, ruleRowsHost).ID
	code, reason, rule := e.fire(policyStampDecider{rule: true}, id, run)
	got := e.row(id)
	if code != http.StatusOK || got.State != types.ApprovalApproved || got.DecidedBy != "policy:"+rule.ID.String() {
		t.Fatalf("rule on a current row: %d %q, row %s by %q; want 200 and APPROVED by the rule", code, reason, got.State, got.DecidedBy)
	}
}

// TestPG_PolicyStampRefusalAuditEvidence: every refusal above leaves exactly one approval.cancel row and one
// approval.decide failure row naming that approval, the failure row carrying the decider and the policy the decision met,
// and no success row. The rows are the approval FSM's, so this test is red until its stale-decide change is in the tree.
func TestPG_PolicyStampRefusalAuditEvidence(t *testing.T) {
	e := newPolicyStampEnv(t)
	for _, mcp := range []bool{false, true} {
		for _, d := range policyStampDeciders() {
			if d.rule && mcp {
				continue // refused before the fence: no close and no failure row
			}
			name := d.name + ", run row"
			if mcp {
				name = d.name + ", MCP row"
			}
			t.Run(name, func(t *testing.T) {
				e.t = t
				id, run := e.staleRow(mcp)
				_, _, rule := e.fire(d, id, run)
				cancels, failures := e.auditFor("approval.cancel", "", id), e.auditFor("approval.decide", "failure", id)
				if len(cancels) != 1 || len(failures) != 1 || len(e.auditFor("approval.decide", "success", id)) != 0 {
					t.Fatalf("rows for the refused approval: %d cancel, %d decide failure; want exactly one each and no success", len(cancels), len(failures))
				}
				fail := failures[0]
				if d.rule && (fail.Actor != "policy:"+rule.ID.String() || fail.ActorType != types.ActorSystem) {
					t.Errorf("failure row by %s %q; want system policy:%s", fail.ActorType, fail.Actor, rule.ID)
				}
				if !d.rule && (fail.Actor != d.actor || fail.ActorType != d.actorType) {
					t.Errorf("failure row by %s %q; want %s %q", fail.ActorType, fail.Actor, d.actorType, d.actor)
				}
				subject := `"current_policy_generation":2`
				if mcp {
					subject = `"current_policy_mcp_server":"files"`
				}
				if data := string(fail.Data); !strings.Contains(data, `"error":"approval_policy_changed"`) || !strings.Contains(data, subject) {
					t.Errorf("failure row data %s; want the refusal and %s", data, subject)
				}
			})
		}
	}
}

// policyStampWorkspaceRun is a run of the service identity that references one workspace, as an `always` decision needs.
func (e *policyStampEnv) newWorkspaceRun() (policyStampRun, uuid.UUID) {
	e.t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	ws, err := e.pg.CreateWorkspace(ctx, types.Workspace{ID: uuid.New(), Name: "ws-stamp-" + uuid.NewString()[:8], OwnedBy: ruleRowsSponsor, Status: types.WorkspaceScanned,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		e.t.Fatalf("seed the workspace: %v", err)
	}
	run := e.newPolicyRun()
	if _, err := e.pool.Exec(ctx, `UPDATE agent_runs SET workspace_ids = $2::uuid[] WHERE id = $1`, run.id, []string{ws.ID.String()}); err != nil {
		e.t.Fatalf("link the run to its workspace: %v", err)
	}
	return run, ws.ID
}

// TestPG_PolicyStampAlwaysWritesNothingOnAStaleRow: decision_scope always on a stale row answers 409 and leaves the
// workspace's approved_egress as it was. The control, an always approval of a current row of the same run, reaches the
// same gate and does write the host, so the unchanged list is the refusal's doing.
func TestPG_PolicyStampAlwaysWritesNothingOnAStaleRow(t *testing.T) {
	e := newPolicyStampEnv(t)
	run, wsID := e.newWorkspaceRun()
	stale := e.raise(run.ruleRowsRun, ruleRowsHost).ID
	newRun := e.revive(run)
	current := e.raise(newRun.ruleRowsRun, ruleRowsOther).ID
	approved := func() []string {
		ws, err := e.pg.GetWorkspace(context.Background(), wsID)
		if err != nil {
			t.Fatal(err)
		}
		return ws.ApprovedEgress
	}
	const always = `{"decision_scope":"always"}`
	e.wantReason(e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+stale.String()+"/approve", always), http.StatusConflict, "approval_policy_changed")
	if got := approved(); len(got) != 0 {
		t.Fatalf("approved_egress after the refused always = %v, want unchanged (empty)", got)
	}
	e.wantReason(e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+current.String()+"/approve", always), http.StatusOK, "")
	if got := approved(); len(got) != 1 || got[0] != ruleRowsOther {
		t.Fatalf("approved_egress after the control = %v, want [%s]", got, ruleRowsOther)
	}
}

// TestPG_PolicyStampOldProxyAfterRevive is P3's handler half over Postgres, and the outgoing proxy joining the new proxy's row. After a confirmed revive the
// outgoing proxy is refused on every route (503, nothing touched), and the new proxy's poll of a row raised under the
// old generation closes it.
func TestPG_PolicyStampOldProxyAfterRevive(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	pending := e.raise(run.ruleRowsRun, ruleRowsHost)
	decided := e.raise(run.ruleRowsRun, ruleRowsOther)
	e.decide(decided.ID, "approve", "")
	newRun := e.revive(run)

	e.wantReason(e.poll(run.tok, pending.ID), http.StatusServiceUnavailable, "approval_policy_unknown")
	e.wantReason(e.poll(run.tok, decided.ID), http.StatusServiceUnavailable, "approval_policy_unknown") // an APPROVED row too
	rejoin := strings.TrimSuffix(ruleRowsRaise(ruleRowsHost), "}") + `,"rejoin_id":"` + pending.ID.String() + `"}`
	e.wantReason(e.post(run.tok, rejoin), http.StatusServiceUnavailable, "approval_policy_unknown")
	if got := e.row(pending.ID); got.State != types.ApprovalPending || got.LastRejoinedAt != nil {
		t.Fatalf("the outgoing proxy's refused calls touched the row: %s, rejoined %v", got.State, got.LastRejoinedAt)
	}

	// Another run's token is a 404, whatever the gate says for it.
	other := e.newPolicyRun()
	e.wantReason(e.poll(other.tok, pending.ID), http.StatusNotFound, "approval_not_found")

	// The new proxy's poll closes the row raised under generation 1 and answers the closed row.
	w := e.poll(newRun.tok, pending.ID)
	var got sandboxApproval
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.State != types.ApprovalCancelled {
		t.Fatalf("the new proxy's poll of the stale row: %d %s; want 200 CANCELLED", w.Code, w.Body.String())
	}
	if row := e.row(pending.ID); row.State != types.ApprovalCancelled || row.Reason != "policy_changed" {
		t.Fatalf("stale row after the poll: %s %q", row.State, row.Reason)
	}
}

// TestPG_PolicyStampN1OutgoingProxyDoesNotJoinTheNewRow (needs the FSM's stamp-matched join): after a confirmed revive the new proxy has a PENDING row for a
// scope; the outgoing proxy raises that scope and is refused: 503, no row joined, the new row untouched.
func TestPG_PolicyStampN1OutgoingProxyDoesNotJoinTheNewRow(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	newRun := e.revive(run)
	mine := e.raise(newRun.ruleRowsRun, ruleRowsHost)
	before := e.row(mine.ID)
	e.wantReason(e.post(run.tok, ruleRowsRaise(ruleRowsHost)), http.StatusServiceUnavailable, "approval_policy_unknown")
	after := e.row(mine.ID)
	if after.State != types.ApprovalPending || after.LastRejoinedAt != nil || before.PolicyGeneration != 2 || after.PolicyGeneration != before.PolicyGeneration {
		t.Fatalf("the new row after the outgoing proxy's raise: %+v (was %+v); want untouched, generation 2", after, before)
	}
	if n := e.rowCount(run.id); n != 1 {
		t.Fatalf("rows = %d, want 1: the refused raise wrote and joined nothing", n)
	}
}

// TestPG_PolicyStampRejoinAfterRevive: the new proxy's rejoin of a row raised under generation 1 closes it and answers 404
// approval_not_found, so the proxy raises again.
func TestPG_PolicyStampRejoinAfterRevive(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	old := e.raise(run.ruleRowsRun, ruleRowsHost)
	newRun := e.revive(run)
	rejoin := strings.TrimSuffix(ruleRowsRaise(ruleRowsHost), "}") + `,"rejoin_id":"` + old.ID.String() + `"}`
	e.wantReason(e.post(newRun.tok, rejoin), http.StatusNotFound, "approval_not_found")
	if got := e.row(old.ID); got.State != types.ApprovalCancelled || got.Reason != "policy_changed" {
		t.Fatalf("row after the rejoin: %s %q; want CANCELLED policy_changed", got.State, got.Reason)
	}
}

// TestPG_PolicyStampStartWindowRaisesNothing: while the new generation's start is pending, the new proxy's raise is 503 and
// writes no row.
func TestPG_PolicyStampStartWindowRaisesNothing(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	next := policyStampRun{ruleRowsRun: run.ruleRowsRun}
	next.tok, next.jti = e.mint(run.id)
	e.advance(run, next.jti, []string{run.jti}, false, false)
	e.wantReason(e.post(next.tok, ruleRowsRaise(ruleRowsHost)), http.StatusServiceUnavailable, "approval_policy_unknown")
	if n := e.rowCount(run.id); n != 0 {
		t.Fatalf("rows = %d, want none while the start is pending", n)
	}
}

// TestPG_PolicyStampAbandonLeavesTheRowDecidable: a revive that is abandoned makes generation 1 current again, so the row
// raised under it is still decidable.
func TestPG_PolicyStampAbandonLeavesTheRowDecidable(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	raised := e.raise(run.ruleRowsRun, ruleRowsHost)
	next := policyStampRun{ruleRowsRun: run.ruleRowsRun}
	next.tok, next.jti = e.mint(run.id)
	gen := e.advance(run, next.jti, []string{run.jti}, false, false)
	if err := e.pg.AbandonRunPolicyGeneration(context.Background(), run.id, gen, nil); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	e.decide(raised.ID, "approve", "")
	if got := e.row(raised.ID); got.State != types.ApprovalApproved {
		t.Fatalf("row after the abandon and a decision: %s, want APPROVED", got.State)
	}
}

// TestPG_PolicyStampInPlaceEditAfterReviveStaysDecidable: after a revive and an in-place edit, the surviving proxy (the
// revive's) still passes the gate, raises under the edit's generation, and the row is decidable.
func TestPG_PolicyStampInPlaceEditAfterReviveStaysDecidable(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	newRun := e.revive(run)
	e.advance(newRun, types.InPlaceEditMarkerPrefix+"1", []string{newRun.jti}, true, true)
	raised := e.raise(newRun.ruleRowsRun, ruleRowsHost)
	if got := e.row(raised.ID); got.PolicyGeneration != 3 {
		t.Fatalf("raised under generation %d, want 3 (the edit's)", got.PolicyGeneration)
	}
	e.decide(raised.ID, "approve", "")
	if got := e.row(raised.ID); got.State != types.ApprovalApproved {
		t.Fatalf("row after the decision: %s, want APPROVED", got.State)
	}
}

// TestPG_PolicyStampFileDownloadLandsAfterRevive: a file_download raised before a revive and decided after it lands. It
// carries no stamp.
func TestPG_PolicyStampFileDownloadLandsAfterRevive(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	ctx := context.Background()
	svc := policyStampPGService{pgApprovalService{PG: e.pg, rec: e.cfg.Audit}}
	ap, err := svc.Request(ctx, types.ApprovalRequest{ID: uuid.New(), RunID: run.id, Kind: types.ApprovalFileDownload, RequestedScope: json.RawMessage(`{"path":"/workspace/out.txt"}`)})
	if err != nil {
		t.Fatalf("raise the file_download: %v", err)
	}
	e.revive(run)
	if _, err := svc.Decide(ctx, ap.ID, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: ruleRowsSponsor}); err != nil {
		t.Fatalf("decide the file_download after the revive: %v", err)
	}
	if got := e.row(ap.ID).State; got != types.ApprovalApproved {
		t.Fatalf("file_download state = %s, want APPROVED", got)
	}
}

// TestPG_PolicyStampTakeoverRoutesAcrossAPolicyChange: two takeover requests on a run's own owner's run, raised before a
// revive. The take-over route accepts the first and the decline route declines the second, each answering and storing
// its own state: neither carries a stamp, so the changed policy refuses neither.
func TestPG_PolicyStampTakeoverRoutesAcrossAPolicyChange(t *testing.T) {
	e := newPolicyStampEnv(t)
	ctx, now := context.Background(), time.Now().UTC()
	id := uuid.New()
	if _, err := e.pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: takeoverOwnerSub, Agent: "claude-code", ConfinementClass: types.CC2,
		State: types.RunRunning, SandboxRef: "sbx-1", SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
		t.Fatalf("create the run: %v", err)
	}
	run := policyStampRun{ruleRowsRun: ruleRowsRun{id: id}}
	run.tok, run.jti = e.mint(id)
	svc := policyStampPGService{pgApprovalService{PG: e.pg, rec: e.cfg.Audit}}
	raise := func(reason string) uuid.UUID {
		ap, err := svc.Request(ctx, types.ApprovalRequest{ID: uuid.New(), RunID: id, Kind: types.ApprovalHumanTakeover, RequestedScope: json.RawMessage(`{"reason":"` + reason + `"}`)})
		if err != nil {
			t.Fatalf("raise the takeover request: %v", err)
		}
		return ap.ID
	}
	// Two requests of one run with one scope would be one row; their reasons differ so each is its own request.
	accept, decline := raise("the sign-in sends a code to a phone"), raise("the page asks for a hardware key")
	if accept == decline {
		t.Fatalf("both raises returned %s; want two requests", accept)
	}
	for _, apID := range []uuid.UUID{accept, decline} {
		if row := e.row(apID); row.State != types.ApprovalPending {
			t.Fatalf("takeover %s starts %s, want PENDING", apID, row.State)
		}
	}
	e.revive(run)

	owner := ssoSession(t, takeoverOwnerSub, "owner@corp.example", oidc.RoleUser)
	call := func(verb string, id uuid.UUID) *httptest.ResponseRecorder {
		return doSSO(t, e.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/"+verb, owner, "")
	}
	var got types.ApprovalRequest
	if w := call("take-over", accept); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.State != types.ApprovalApproved || got.TakeoverHolder == "" {
		t.Fatalf("take-over: %d %s; want 200 APPROVED with a holder", w.Code, w.Body.String())
	}
	if row := e.row(accept); row.State != types.ApprovalApproved || row.TakeoverHolder != got.TakeoverHolder {
		t.Fatalf("stored takeover: %s held by %q; want APPROVED held by %q", row.State, row.TakeoverHolder, got.TakeoverHolder)
	}
	if w := call("decline", decline); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.State != types.ApprovalDenied {
		t.Fatalf("decline: %d %s; want 200 DENIED", w.Code, w.Body.String())
	}
	if row := e.row(decline); row.State != types.ApprovalDenied {
		t.Fatalf("stored decline: %s, want DENIED", row.State)
	}
}
