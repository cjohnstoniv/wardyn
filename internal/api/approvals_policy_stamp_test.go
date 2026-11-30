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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The two sentences the console and the proxies read, pinned by their bytes (the design's UI text).
const (
	policyStampChangedText = "The run's policy changed after this request was raised, so it can no longer be decided. Wardyn closed it; the next attempt asks again."
	policyStampUnknownText = "This proxy has not confirmed it enforces the run's current policy, so no approval was raised. Send the request again in a moment."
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
		{name: "a run row, polled by an MCP proxy", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, gen: 1, digest: "d1",
			callerStamp: types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}, wantCode: 404, wantStampCalls: 1},
		{name: "an MCP row, polled by the run's proxy", kind: types.ApprovalEgressDomain, state: types.ApprovalApproved, digest: "m1", mcp: "files",
			callerStamp: run1, wantCode: 404, wantStampCalls: 1},
		{name: "an MCP row, polled by another server's proxy", kind: types.ApprovalEgressDomain, state: types.ApprovalPending, digest: "m1", mcp: "files",
			callerStamp: types.ApprovalPolicyStamp{Digest: "m2", MCPServer: "other"}, wantCode: 404, wantStampCalls: 1},
		{name: "an unstamped row keeps only the label check", kind: types.ApprovalEgressDomain, state: types.ApprovalPending,
			callerStamp: types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}, wantCode: 200, wantState: types.ApprovalPending, wantStampCalls: 1},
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
			h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: runID, Kind: tc.kind, State: tc.state,
				RequestedScope: json.RawMessage(policyStampEgressScope), RequestedAt: time.Now().UTC(),
				PolicyGeneration: tc.gen, PolicyDigest: tc.digest, PolicyMCPServer: tc.mcp, PolicyChanged: tc.changed}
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

// TestPolicyStampPollWithoutTheMethods: a service without the optional methods answers a poll as it did before.
func TestPolicyStampPollWithoutTheMethods(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)
	id := uuid.New()
	h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(policyStampEgressScope), PolicyGeneration: 1, PolicyDigest: "d1", PolicyChanged: true}
	w := do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, "")
	var got sandboxApproval
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.State != types.ApprovalPending {
		t.Fatalf("poll: %d %s; want 200 PENDING", w.Code, w.Body.String())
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

// auditCount counts the audit rows of action and outcome the run's service recorded so far.
func (e *policyStampEnv) auditCount(action, outcome string) int {
	n := 0
	for _, ev := range e.audits(action) {
		if outcome == "" || ev.Outcome == outcome {
			n++
		}
	}
	return n
}

// TestPG_PolicyStampStaleDecideClosesTheRow is P1 end to end and P8's handler half for a person and the admin token: a
// row raised under generation 1, a revive to 2, then a decision: 409 approval_policy_changed and the row CANCELLED as
// policy_changed. The decide handler returns at the refusal, so nothing past it (an `always` write-back, the
// approval's counters) runs.
func TestPG_PolicyStampStaleDecideClosesTheRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		fire func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder
	}{
		{"a person approves", func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder {
			return e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+id.String()+"/approve", "")
		}},
		{"a person denies", func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder {
			return e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+id.String()+"/deny", "")
		}},
		{"the admin token approves", func(e *policyStampEnv, id uuid.UUID) *httptest.ResponseRecorder {
			return do(e.t, e.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/approve", adminToken, "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPolicyStampEnv(t)
			run := e.newPolicyRun()
			raised := e.raise(run.ruleRowsRun, ruleRowsHost)
			if got := e.row(raised.ID); got.PolicyGeneration != 1 {
				t.Fatalf("raised under generation %d, want 1 (stamp assigned-unconfirmed is %v)", got.PolicyGeneration, types.StampAssignedUnconfirmed)
			}
			e.revive(run)
			e.wantReason(tc.fire(e, raised.ID), http.StatusConflict, "approval_policy_changed")
			got := e.row(raised.ID)
			if got.State != types.ApprovalCancelled || got.Reason != "policy_changed" || got.DecidedBy != "system" {
				t.Fatalf("row after the refusal: state %s, reason %q, by %q; want CANCELLED, policy_changed, system", got.State, got.Reason, got.DecidedBy)
			}
		})
	}
}

// TestPG_PolicyStampStaleMCPDecideClosesTheRow is P8's MCP half: a hold raised by a server's proxy under its sandbox's
// digest, the digest moved, then a person's deny: 409 and CANCELLED.
func TestPG_PolicyStampStaleMCPDecideClosesTheRow(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	ctx := context.Background()
	id := uuid.New()
	if _, err := e.pg.CreateApproval(mcpRaiseCtx(ctx, t, e.pool, run.id, "files"), types.ApprovalRequest{ID: id, RunID: run.id, Kind: types.ApprovalEgressDomain,
		RequestedScope: json.RawMessage(`{"host":"a.test","mcp_sandbox":"files"}`), State: types.ApprovalPending, RequestedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("raise the MCP hold: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET policy_digest = 'sha256:moved' WHERE run_id = $1 AND server_key = 'files'`, run.id); err != nil {
		t.Fatal(err)
	}
	e.wantReason(e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+id.String()+"/deny", ""), http.StatusConflict, "approval_policy_changed")
	if got := e.row(id); got.State != types.ApprovalCancelled || got.Reason != "policy_changed" {
		t.Fatalf("MCP row after the refusal: %s %q; want CANCELLED policy_changed", got.State, got.Reason)
	}
}

// TestPG_PolicyStampRefusedDecideAuditRows: a refused decision leaves exactly one approval.cancel row and one
// approval.decide failure row, and a decision that lands leaves a success row only. The rows are the approval FSM's,
// so this test is red until the FSM's stale-decide change is in the tree.
func TestPG_PolicyStampRefusedDecideAuditRows(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	stale := e.raise(run.ruleRowsRun, ruleRowsHost)
	current := e.raise(run.ruleRowsRun, ruleRowsOther)
	cancels, failures, successes := e.auditCount("approval.cancel", ""), e.auditCount("approval.decide", "failure"), e.auditCount("approval.decide", "success")
	e.decide(current.ID, "approve", "") // lands: nothing has moved yet
	if got := e.auditCount("approval.decide", "success"); got != successes+1 || e.auditCount("approval.cancel", "") != cancels {
		t.Fatalf("a decision that lands: %d success rows (was %d), %d cancel rows (was %d); want one more success and no cancel", got, successes, e.auditCount("approval.cancel", ""), cancels)
	}
	e.revive(run)
	e.wantReason(e.call(e.alice, http.MethodPost, "/api/v1/approvals/"+stale.ID.String()+"/approve", ""), http.StatusConflict, "approval_policy_changed")
	if got := e.auditCount("approval.cancel", ""); got != cancels+1 {
		t.Errorf("cancel rows = %d, want %d: one for the refused row", got, cancels+1)
	}
	if got := e.auditCount("approval.decide", "failure"); got != failures+1 {
		t.Errorf("decide failure rows = %d, want %d: one for the refused row", got, failures+1)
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

// TestPG_PolicyStampExemptKindLandsAfterRevive: a file_download raised before a revive and decided after it lands, as
// does a takeover request's decline. Neither kind carries a stamp.
func TestPG_PolicyStampExemptKindLandsAfterRevive(t *testing.T) {
	e := newPolicyStampEnv(t)
	run := e.newPolicyRun()
	ctx := context.Background()
	svc := policyStampPGService{pgApprovalService{PG: e.pg, rec: e.cfg.Audit}}
	raise := func(kind types.ApprovalKind, scope string) uuid.UUID {
		ap, err := svc.Request(ctx, types.ApprovalRequest{ID: uuid.New(), RunID: run.id, Kind: kind, RequestedScope: json.RawMessage(scope)})
		if err != nil {
			t.Fatalf("raise %s: %v", kind, err)
		}
		return ap.ID
	}
	download := raise(types.ApprovalFileDownload, `{"path":"/workspace/out.txt"}`)
	takeover := raise(types.ApprovalHumanTakeover, `{"reason":"look at this"}`)
	e.revive(run)
	if _, err := svc.Decide(ctx, download, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: ruleRowsSponsor}); err != nil {
		t.Fatalf("decide the file_download after the revive: %v", err)
	}
	if _, err := svc.Decide(ctx, takeover, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalDenied, DecidedBy: ruleRowsSponsor, Reason: "declined"}); err != nil {
		t.Fatalf("decline the takeover after the revive: %v", err)
	}
	if e.row(download).State != types.ApprovalApproved || e.row(takeover).State != types.ApprovalDenied {
		t.Fatalf("states = %s, %s; want APPROVED, DENIED", e.row(download).State, e.row(takeover).State)
	}
}
