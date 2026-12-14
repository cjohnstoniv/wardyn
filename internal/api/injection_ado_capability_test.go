// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The control-plane half of the Azure DevOps capability hold. The Postgres
// halves — the once-spend UPDATE and the pending-uniqueness index — are pinned
// in internal/store (store_approval_once_pg_test.go); here the store is a
// double that models them.

// adoCapStore is the resolve fixture's store plus the two transactional seams
// the arm type-asserts for, modelled over the approvals double.
type adoCapStore struct {
	*adoTestStore
	approvals *fakeApprovals

	// gate is the raise gate the store reads its policy from (RunApprovalsUnderPolicy); nil when the fixture has none.
	gate *adoGateApprovals
	// policy is the run's stored policy state (the run's own audit rows are stamped from it); it is guarded by
	// approvals.mu with the rows below. A fixture that gates the approvals sets generation 1.
	policy types.RunPolicyState
	// ended records each EndPolicyStaleEscalation call. endNoop answers ended=false, endErr an error, spendErr the
	// spend's.
	ended    []adoEndCall
	endNoop  bool
	endErr   error
	spendErr error
}

// adoEndCall is one EndPolicyStaleEscalation call the store received.
type adoEndCall struct {
	id, runID uuid.UUID
	ev        types.AuditEvent
}

// adoCapTokenJTI is the id of the run token the fixture's proxy presents.
const adoCapTokenJTI = "run-token-1"

func (s *adoCapStore) RunPolicyState(context.Context, uuid.UUID) (types.RunPolicyState, bool, error) {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	return s.policy, true, nil
}

// RunApprovalsUnderPolicy models the store's one read: the run's tool_call and credential_reauth rows and the gate's
// policy as of the same instant (both under approvals.mu), or the gate's refusal.
func (s *adoCapStore) RunApprovalsUnderPolicy(_ context.Context, runID uuid.UUID) ([]types.ApprovalRequest, types.ApprovalPolicyStamp, error) {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	stamp, err := s.gate.current()
	if err != nil {
		return nil, types.ApprovalPolicyStamp{}, err
	}
	var rows []types.ApprovalRequest
	for _, ap := range s.approvals.byID {
		if ap.RunID == runID && (ap.Kind == types.ApprovalToolCall || ap.Kind == types.ApprovalCredentialReauth) {
			rows = append(rows, ap)
		}
	}
	return rows, stamp, nil
}

func (s *adoCapStore) SpendApprovalOnce(_ context.Context, id, runID uuid.UUID, jti string) (bool, error) {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	if s.spendErr != nil {
		return false, s.spendErr
	}
	ap, ok := s.approvals.byID[id]
	if !ok || ap.RunID != runID || ap.MintedJTI != "" || ap.State != types.ApprovalApproved || ap.DecisionScope != types.ScopeOnce ||
		ap.Kind != types.ApprovalToolCall || ap.GrantID == nil {
		return false, nil
	}
	ap.MintedJTI = jti
	s.approvals.byID[id] = ap
	return true, nil
}

// EndPolicyStaleEscalation models the store's end: an APPROVED `run`, or unspent `once`, row of runID goes to
// CANCELLED by the system as policy_changed. Whether the row is stale is the caller's test (adoCurrent); the gate
// and the SQL currency test are pinned in internal/store.
func (s *adoCapStore) EndPolicyStaleEscalation(_ context.Context, id, runID uuid.UUID, ev types.AuditEvent) (bool, error) {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	s.ended = append(s.ended, adoEndCall{id: id, runID: runID, ev: ev})
	if s.endErr != nil {
		return false, s.endErr
	}
	ap, ok := s.approvals.byID[id]
	if s.endNoop || !ok || ap.RunID != runID || ap.State != types.ApprovalApproved ||
		(ap.DecisionScope != types.ScopeRun && !(ap.DecisionScope == types.ScopeOnce && ap.MintedJTI == "")) {
		return false, nil
	}
	ap.State, ap.DecidedBy, ap.Reason = types.ApprovalCancelled, "system", "policy_changed"
	s.approvals.byID[id] = ap
	return true, nil
}

func (s *adoCapStore) endCalls() []adoEndCall {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	return slices.Clone(s.ended)
}

// adoGateApprovals is the fake approval service with the raise gate the Azure DevOps arm reads
// (approvalPolicyGate): it names the policy the caller enforces, and stamps each raised row with it before the
// fake stores it, as the real raise does under raiseStampTx. A test moves the gate to stale the rows raised before.
// Generation 0 is unstamped, so the gate is never zero.
type adoGateApprovals struct {
	*fakeApprovals
	gmu     sync.Mutex
	stamp   types.ApprovalPolicyStamp
	gateErr error
}

func (g *adoGateApprovals) ApprovalPolicyStamp(context.Context, uuid.UUID, types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return g.current()
}

// current is the gate's answer: its policy, or the refusal a raiser the store cannot tie to the policy gets.
func (g *adoGateApprovals) current() (types.ApprovalPolicyStamp, error) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return g.stamp, g.gateErr
}

// Request refuses as the real raise does when the gate cannot name the caller (ErrApprovalPolicyUnknown, nothing
// joined or inserted), and otherwise stamps the row. A PENDING row of the same scope raised under another stamp is
// closed first: the stamp is part of the dedup, so the raise would not join it.
func (g *adoGateApprovals) Request(ctx context.Context, req types.ApprovalRequest) (types.ApprovalRequest, error) {
	st, err := g.current()
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("approval: request: %w", err)
	}
	req.PolicyGeneration, req.PolicyDigest, req.PolicyMCPServer = st.Generation, st.Digest, st.MCPServer
	g.fakeApprovals.mu.Lock()
	for id, ap := range g.fakeApprovals.byID {
		if ap.State == types.ApprovalPending && ap.RunID == req.RunID && ap.Kind == req.Kind &&
			string(ap.RequestedScope) == string(req.RequestedScope) && (ap.PolicyGeneration != st.Generation || ap.PolicyMCPServer != st.MCPServer) {
			ap.State, ap.DecidedBy, ap.Reason = types.ApprovalCancelled, "system", "policy_changed"
			g.fakeApprovals.byID[id] = ap
		}
	}
	g.fakeApprovals.mu.Unlock()
	return g.fakeApprovals.Request(ctx, req)
}

// move makes the gate name another policy.
func (g *adoGateApprovals) move(st types.ApprovalPolicyStamp) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	g.stamp = st
}

var (
	adoGate1 = types.ApprovalPolicyStamp{Generation: 1, Digest: "sha256:d1"}
	adoGate2 = types.ApprovalPolicyStamp{Generation: 2, Digest: "sha256:d2"}
)

// gateADOApprovals gates the fixture's approval service at generation 1 and gives the store the run's stored policy
// at generation 1, as the proxy's token sees it. The run-end audit preparation records each row it is given
// (as received: after the stamp) and returns it with "prepared": true.
func gateADOApprovals(srv *Server, st *adoCapStore, fa *fakeApprovals, prepared *adoPrepared) *adoGateApprovals {
	g := &adoGateApprovals{fakeApprovals: fa, stamp: adoGate1}
	srv.cfg.Approvals = g
	st.gate = g
	st.policy = types.RunPolicyState{Digest: adoGate1.Digest, Generations: []types.PolicyGeneration{
		{Generation: 1, Digest: adoGate1.Digest, TokenIDs: []string{adoCapTokenJTI}}}}
	srv.cfg.RunnerAuditPrepare = prepared.prepare
	return g
}

// adoPrepared is the audit preparation double of the gated fixtures.
type adoPrepared struct {
	mu   sync.Mutex
	seen []types.AuditEvent
}

func (p *adoPrepared) prepare(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	p.mu.Lock()
	p.seen = append(p.seen, ev)
	p.mu.Unlock()
	m := map[string]any{}
	_ = json.Unmarshal(ev.Data, &m)
	m["prepared"] = true
	ev.Data, _ = json.Marshal(m)
	return ev, nil
}

func (s *adoCapStore) ResolveReauthApproval(_ context.Context, id uuid.UUID, d types.ApprovalDecision, _ types.AuditEvent) (types.ApprovalRequest, error) {
	s.approvals.mu.Lock()
	defer s.approvals.mu.Unlock()
	ap := s.approvals.byID[id]
	if ap.State != types.ApprovalPending || ap.Kind != types.ApprovalCredentialReauth {
		return types.ApprovalRequest{}, errStoreNotFound
	}
	ap.State, ap.DecidedBy = d.State, d.DecidedBy
	s.approvals.byID[id] = ap
	return ap, nil
}

type adoCapFixture struct {
	*adoResolveFixture
	approvals *fakeApprovals
	jti       atomic.Int64
	gate      *adoGateApprovals
	store     *adoCapStore
	prepared  *adoPrepared
}

// newADOCapFixture is a dispatched run on the read+code_write profile, under a
// ceiling of read+code_write+pr — so `pr` is the escalation a person may grant
// and `repo_admin` the one nobody may.
func newADOCapFixture(t *testing.T) *adoCapFixture {
	t.Helper()
	rf := newADOResolveFixture(t)
	fa := newFakeApprovals()
	st := &adoCapStore{adoTestStore: rf.st, approvals: fa}
	prepared := &adoPrepared{}
	rf.srv.cfg.Store = st
	return &adoCapFixture{adoResolveFixture: rf, approvals: fa, store: st, prepared: prepared,
		gate: gateADOApprovals(rf.srv, st, fa, prepared)}
}

// ask is one capability resolve as the proxy makes it.
func (f *adoCapFixture) ask(t *testing.T, c adoscope.Capability, mode types.FirstUseMode, approval uuid.UUID, path string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"capability": {string(c)}, "first_use": {string(mode)}, "method": {"POST"}, "path": {path}, "repo": {testRepoOf(path)}}
	if approval != uuid.Nil {
		q.Set("approval", approval.String())
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/injection/"+f.grantID.String()+"?"+q.Encode(), nil)
	r = r.WithContext(audit.WithPolicyToken(r.Context(), f.runID, adoCapTokenJTI)) // the proxy's run token, as the door sets it
	f.srv.resolveADOInjection(w, r,
		&identity.Claims{RunID: f.runID, Sub: f.subject, SPIFFEID: "spiffe://wardyn.local/run"},
		broker.Minted{JTI: "jti-" + strconv.FormatInt(f.jti.Add(1), 10),
			Injection: &egress.InjectionRule{Host: "dev.azure.com", SecretName: types.ADOEntraAccessTokenSecret}},
		f.grantID)
	return w
}

// pendingID decodes a 423 and returns its approval id.
func pendingID(t *testing.T, w *httptest.ResponseRecorder, state string) uuid.UUID {
	t.Helper()
	if w.Code != http.StatusLocked {
		t.Fatalf("status %d body %s, want 423", w.Code, w.Body.String())
	}
	var body reauthPendingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.State != state {
		t.Fatalf("423 body %s, want state %s", w.Body.String(), state)
	}
	return body.ApprovalID
}

func (f *adoCapFixture) decide(t *testing.T, id uuid.UUID, state types.ApprovalState, scope types.ApprovalScope) {
	t.Helper()
	if _, err := f.approvals.Decide(context.Background(), id, types.ActorHuman, types.ApprovalDecision{State: state, Scope: scope}); err != nil {
		t.Fatal(err)
	}
}

func (f *adoCapFixture) row(id uuid.UUID) types.ApprovalRequest {
	ap, _ := f.approvals.Get(context.Background(), id)
	return ap
}

func granted(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s, want 200", w.Code, w.Body.String())
	}
	var resp types.ResolvedInjection
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return resp.Capabilities
}

const prPath = "/contoso/proj/_apis/git/repositories/app/pullrequests"

// The row is kind tool_call, raised by the control plane with the grant in
// grant_id, and its scope is CANONICAL: two asks differing only in the raw
// path are one pending request.
func TestADOCapability_RaisesOneCanonicalToolCallRow(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath+"?x=1&y=/other"), adoCapabilityPendingState)
	if a != b || len(f.approvals.requested) != 1 {
		t.Fatalf("ids %s/%s, %d rows: two asks differing only in path must dedupe to one", a, b, len(f.approvals.requested))
	}
	ap := f.row(a)
	if ap.Kind != types.ApprovalToolCall || ap.GrantID == nil || *ap.GrantID != f.grantID {
		t.Fatalf("row = %+v, want kind tool_call carrying the grant", ap)
	}
	var sc map[string]any
	_ = json.Unmarshal(ap.RequestedScope, &sc)
	for _, k := range []string{"lane", "provider_id", "org", "grant_id", "capability", "repo", "ref_class", "tool", "cmd"} {
		if _, ok := sc[k]; !ok {
			t.Errorf("scope %s lacks %q", ap.RequestedScope, k)
		}
	}
	if len(sc) != 9 || strings.Contains(string(ap.RequestedScope), "pullrequests") || sc["repo"] != "app" || sc["lane"] != "azure_devops" {
		t.Errorf("scope %s is not canonical (raw path leaked, or extra keys)", ap.RequestedScope)
	}
	if rows := f.audit.find("credential.capability.request"); len(rows) != 1 {
		t.Errorf("credential.capability.request rows = %d, want 1 (the dedup is silent)", len(rows))
	}
}

// Approved ONCE: one re-resolve goes through and spends it; the next names the
// same approval and raises a NEW request instead.
func TestADOCapability_OnceIsSpentByOneResolve(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	if got := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), adoCapabilityPendingState); got != a {
		t.Fatalf("a re-resolve on a pending request answered %s, want the same %s", got, a)
	}
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)

	caps := granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath))
	if strings.Contains(strings.Join(caps, ","), "pr") {
		t.Errorf("a once approval came back in the standing set %v; it would widen the run", caps)
	}
	if f.row(a).MintedJTI == "" {
		t.Fatal("the once approval was not spent")
	}
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), adoCapabilityPendingState)
	if b == a {
		t.Fatal("a spent once approval let a second request through its own id")
	}
}

// A retry after the hold ran out finds the approval it was waiting for (now
// approved once), rather than raising a second one the person must answer.
func TestADOCapability_RetryAfterTheHoldFindsItsApproval(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	if got := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState); got != a {
		t.Fatalf("the retry was pointed at %s, want the approved %s", got, a)
	}
	granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath))
	if len(f.approvals.requested) != 1 {
		t.Errorf("rows = %d, want the one", len(f.approvals.requested))
	}
}

// Exactly-once under concurrency: many re-resolves naming one approved once
// row, one 200.
func TestADOCapability_OnceUnderConcurrency(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	// Warm the token cache so every resolve races on the spend, not the redeem.
	granted(t, f.ask(t, adoscope.CapCodeWrite, types.FirstUseWaitForReview, uuid.Nil, prPath))

	const n = 16
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i] = f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath).Code
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusOK {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("codes = %v: %d resolves spent one once approval, want exactly 1", codes, ok)
	}
}

// Approved FOR THIS RUN: the capability joins the standing set, and a later
// first ask is granted without any approval named.
func TestADOCapability_ForThisRunWidensTheRun(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeRun)
	if caps := granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)); !strings.Contains(strings.Join(caps, ","), "pr") {
		t.Fatalf("standing set %v lacks the run-approved capability", caps)
	}
	granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, "/contoso/other"))
	if len(f.approvals.requested) != 1 {
		t.Errorf("rows = %d, want the one approval only", len(f.approvals.requested))
	}
	// An administrator narrowing the ceiling takes it back.
	f.st.site.WorkspaceProviders.Git[0].Entra.CapabilityCeiling = []adoscope.Capability{adoscope.CapCodeRead, adoscope.CapCodeWrite}
	if w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath); w.Code != http.StatusForbidden {
		t.Errorf("after narrowing: status %d, want 403", w.Code)
	}
}

// Denied: the re-resolve is a 403 the proxy relays.
func TestADOCapability_DeniedIsRefused(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalDenied, "")
	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)
	if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != "capability_denied" {
		t.Fatalf("status %d body %s, want 403 capability_denied", w.Code, w.Body.String())
	}
}

// Above the ceiling, always_deny: refused outright, nothing raised. And
// deny_with_review raises and refuses THIS attempt, naming the request.
func TestADOCapability_RefusalsRaiseNothingExceptUnderReview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		c      adoscope.Capability
		mode   types.FirstUseMode
		reason string
		raised int
	}{
		{"above the ceiling", adoscope.CapRepoAdmin, types.FirstUseWaitForReview, "capability_above_ceiling", 0},
		{"always_deny", adoscope.CapPR, types.FirstUseAlwaysDeny, "capability_always_deny", 0},
		{"no mode is always_deny", adoscope.CapPR, "", "capability_always_deny", 0},
		{"not grantable", adoscope.CapDeniedTokens, types.FirstUseWaitForReview, "capability_not_grantable", 0},
		{"deny_with_review", adoscope.CapPR, types.FirstUseDenyWithReview, "capability_review", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newADOCapFixture(t)
			w := f.ask(t, tc.c, tc.mode, uuid.Nil, prPath)
			if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != tc.reason {
				t.Fatalf("status %d body %s, want 403 %s", w.Code, w.Body.String(), tc.reason)
			}
			if len(f.approvals.requested) != tc.raised {
				t.Errorf("rows raised = %d, want %d", len(f.approvals.requested), tc.raised)
			}
			if tc.raised == 1 && !strings.Contains(w.Body.String(), f.approvals.requested[0].ID.String()) {
				t.Errorf("deny_with_review body %s does not name the request", w.Body.String())
			}
		})
	}
}

// The server-side per-run cap: counted over this lane's rows in any state,
// independent of the proxy's own.
func TestADOCapability_ServerCapRefusesTheNext(t *testing.T) {
	f := newADOCapFixture(t)
	for i := 0; i < maxADOCapabilityHoldsPerRun; i++ {
		id := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, "/contoso/_apis/git/repositories/r"+strconv.Itoa(i)+"/pullrequests"), adoCapabilityPendingState)
		f.decide(t, id, types.ApprovalDenied, "")
	}
	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath)
	if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != "capability_holds_exhausted" {
		t.Fatalf("status %d body %s, want 403 capability_holds_exhausted", w.Code, w.Body.String())
	}
	if len(f.approvals.requested) != maxADOCapabilityHoldsPerRun {
		t.Errorf("rows = %d, want the cap", len(f.approvals.requested))
	}
}

// At the server-side cap, the same unnamed ask again finds its PENDING request (423, the same id) and a distinct ask
// is refused: the cap counts a request only when one is raised.
func TestADOCapability_ServerCapLetsARepeatFindItsRequest(t *testing.T) {
	f := newADOCapFixture(t)
	path := func(i int) string { return "/contoso/_apis/git/repositories/r" + strconv.Itoa(i) + "/pullrequests" }
	var first uuid.UUID
	for i := 0; i < maxADOCapabilityHoldsPerRun; i++ {
		id := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, path(i)), adoCapabilityPendingState)
		if i == 0 {
			first = id
		}
	}
	if id := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, path(0)), adoCapabilityPendingState); id != first {
		t.Fatalf("the repeat at the cap held on %s, want its request %s", id, first)
	}
	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath)
	if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != "capability_holds_exhausted" {
		t.Fatalf("a distinct ask at the cap: status %d body %s, want 403 capability_holds_exhausted", w.Code, w.Body.String())
	}
	if len(f.approvals.requested) != maxADOCapabilityHoldsPerRun {
		t.Errorf("rows = %d, want the cap", len(f.approvals.requested))
	}
}

// CONSENT: an approved capability the person has not consented to (Entra
// refuses the whole redemption, AADSTS65001) is a consent request the hold
// chains onto; a fresh sign-in resolves it and the SAME approval then spends.
func TestADOCapability_ConsentChainsAndTheSignInResolvesIt(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)

	f.fake.SetConsentRequired(true)
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), reauthPendingState)
	consent := f.row(b)
	if consent.Kind != types.ApprovalCredentialReauth || !strings.Contains(string(consent.RequestedScope), "vso.code_write") {
		t.Fatalf("consent row = %+v, want a credential_reauth naming the needed scope", consent)
	}
	if f.row(a).MintedJTI != "" {
		t.Fatal("the once approval was spent on a resolve that granted nothing")
	}
	// Not yet signed in again: reading it changes nothing.
	if got := f.srv.reconcileADOReauthOnRead(context.Background(), consent); got.State != types.ApprovalPending {
		t.Fatalf("resolved before any sign-in: %s", got.State)
	}

	f.fake.SetConsentRequired(false)
	later := time.Now().Add(time.Minute)
	f.srv.cfg.Now = func() time.Time { return later }
	if w := f.capture(t, f.subject); w.Code != http.StatusFound {
		t.Fatalf("re-sign-in: %d %s", w.Code, w.Body.String())
	}
	if got := f.srv.reconcileADOReauthOnRead(context.Background(), f.row(b)); got.State != types.ApprovalApproved {
		t.Fatalf("after the sign-in the consent request is %s, want APPROVED", got.State)
	}
	granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath))
	if f.row(a).MintedJTI == "" {
		t.Error("the once approval was not spent by the resolve that went through")
	}
}

// wardyn_credential_reauth_total{outcome="resolved"} and its wait-seconds
// summary are the AWS SSO re-auth population alone (#971's HELP), so
// reconcileADOReauthOnRead resolving an Azure DevOps consent request —
// credential_reauth too, but not that population — must not move either,
// even though the audit trail still gets its credential.reauth.resolve row.
func TestADOCapability_ConsentResolveDoesNotMoveTheAWSSSOReauthMetric(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	f.fake.SetConsentRequired(true)
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), reauthPendingState)
	consent := f.row(b)
	if got := f.srv.reconcileADOReauthOnRead(context.Background(), consent); got.State != types.ApprovalPending {
		t.Fatalf("resolved before any sign-in: %s", got.State)
	}

	f.fake.SetConsentRequired(false)
	later := time.Now().Add(time.Minute)
	f.srv.cfg.Now = func() time.Time { return later }

	// The resolve happens INSIDE the capture (resolvePendingADOReauth's eager
	// path calls reconcileADOReauthOnRead itself), not on a later manual call —
	// so the before/after straddles the capture, the transition's real site.
	beforeResolved := reauthCount(t, f.srv, "resolved")
	beforeWait := metricValue(t, f.srv, "wardyn_credential_reauth_wait_seconds_count")
	if w := f.capture(t, f.subject); w.Code != http.StatusFound {
		t.Fatalf("re-sign-in: %d %s", w.Code, w.Body.String())
	}
	if got := f.row(b).State; got != types.ApprovalApproved {
		t.Fatalf("after the sign-in the consent request is %s, want APPROVED", got)
	}

	if after := reauthCount(t, f.srv, "resolved"); after != beforeResolved {
		t.Errorf("an Azure DevOps consent resolve moved the resolved label (%s -> %s) — "+
			"the series is the AWS SSO re-auth population alone", beforeResolved, after)
	}
	if after := metricValue(t, f.srv, "wardyn_credential_reauth_wait_seconds_count"); after != beforeWait {
		t.Errorf("an Azure DevOps consent resolve moved the wait-seconds summary (%s -> %s)", beforeWait, after)
	}
}

// A capability or consent hold the approval store cannot even raise used to
// answer a bare 503 with no audit trace. #204 routes both through fail(), so
// each leaves the lane's secret.read failure row and carries reason on the wire.
func TestADOCapability_RaiseFailureIsAudited(t *testing.T) {
	f := newADOCapFixture(t)
	f.approvals.requestErr = errors.New("approvals store unavailable")
	f.assertRaiseFailed(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath))
	if _, ok := f.failureReasonOf(t)["capability"]; !ok {
		t.Error("the capability raise's failure row does not name the capability")
	}
}

func TestADOCapability_ConsentRaiseFailureIsAudited(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	f.fake.SetConsentRequired(true)
	f.approvals.requestErr = errors.New("approvals store unavailable")
	f.assertRaiseFailed(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath))
	// The consent arm's row carries no capability key; the capability arm's does.
	if c, ok := f.failureReasonOf(t)["capability"]; ok {
		t.Errorf("the consent raise failed through the capability arm (capability=%v)", c)
	}
}

// assertRaiseFailed: a 503, exactly one secret.read failure row, and reason
// raise_failed on both that row and the wire.
func (f *adoCapFixture) assertRaiseFailed(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d body %s, want 503", w.Code, w.Body.String())
	}
	failures := 0
	for _, row := range f.audit.find("secret.read") {
		if row.Outcome == "failure" {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("secret.read failure rows = %d, want exactly one", failures)
	}
	if got := f.failureReasonOf(t)["reason"]; got != "raise_failed" {
		t.Errorf("audit reason = %v, want raise_failed", got)
	}
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Reason != "raise_failed" {
		t.Errorf("wire reason = %q, want raise_failed", body.Reason)
	}
}

// failureReasonOf is the reason on the LAST secret.read failure row.
func (f *adoCapFixture) failureReasonOf(t *testing.T) map[string]any {
	t.Helper()
	rows := f.audit.find("secret.read")
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Outcome == "failure" {
			var d map[string]any
			_ = json.Unmarshal(rows[i].Data, &d)
			return d
		}
	}
	return map[string]any{}
}

// the decide matrix

// seedADO puts an escalation row on the fixture's run. sandboxShaped drops the
// grant id, which is what the sandbox's own route produces whatever its scope
// says.
func seedADO(t *testing.T, f *scopeFixture, c adoscope.Capability, sandboxShaped bool) uuid.UUID {
	t.Helper()
	grant := uuid.New()
	scope, _ := json.Marshal(adoCapabilityScope{Lane: adoApprovalLane, ProviderID: "ado-row-1", Org: "contoso",
		GrantID: grant, Capability: string(c), Tool: "Azure DevOps", Cmd: "x"})
	id := uuid.New()
	ap := types.ApprovalRequest{ID: id, RunID: f.runID, Kind: types.ApprovalToolCall, RequestedScope: scope,
		State: types.ApprovalPending, RequestedAt: time.Now().UTC()}
	if !sandboxShaped {
		ap.GrantID = &grant
	}
	f.approval.mu.Lock()
	f.approval.byID[id] = ap
	f.approval.mu.Unlock()
	return id
}

func newADODecideFixture(t *testing.T) *scopeFixture {
	t.Helper()
	f := newScopeFixture(t)
	row := adoEntraTestRow()
	f.store.mu.Lock()
	f.store.siteCfg = adoSite(row)
	f.store.mu.Unlock()
	return f
}

// Owner and administrator decide; an unrelated member gets the same 404 as a
// row that does not exist — and a sandbox-raised tool_call that SMUGGLES the
// lane is still not the owner's to decide.
func TestADOCapability_DecideMatrix(t *testing.T) {
	owner := func(t *testing.T, f *scopeFixture) *http.Cookie {
		return ssoSession(t, f.memberID, "owner@corp.example", oidc.RoleUser)
	}
	stranger := func(t *testing.T, _ *scopeFixture) *http.Cookie {
		return ssoSession(t, "sub-stranger", "stranger@corp.example", oidc.RoleUser)
	}
	admin := func(t *testing.T, _ *scopeFixture) *http.Cookie {
		return ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	}
	for _, tc := range []struct {
		name      string
		who       func(*testing.T, *scopeFixture) *http.Cookie
		c         adoscope.Capability
		sandbox   bool
		scope     types.ApprovalScope
		want      int
		wantScope types.ApprovalScope
	}{
		{"owner once", owner, adoscope.CapPR, false, types.ScopeOnce, http.StatusOK, types.ScopeOnce},
		{"owner bodyless is once", owner, adoscope.CapPR, false, "", http.StatusOK, types.ScopeOnce},
		{"admin for the run", admin, adoscope.CapPR, false, types.ScopeRun, http.StatusOK, types.ScopeRun},
		{"unrelated member", stranger, adoscope.CapPR, false, types.ScopeOnce, http.StatusNotFound, ""},
		{"owner, sandbox row smuggling the lane", owner, adoscope.CapPR, true, types.ScopeOnce, http.StatusNotFound, ""},
		{"until refused", owner, adoscope.CapPR, false, types.ScopeUntil, http.StatusBadRequest, ""},
		{"always refused", admin, adoscope.CapPR, false, types.ScopeAlways, http.StatusBadRequest, ""},
		{"above the ceiling", admin, adoscope.CapRepoAdmin, false, types.ScopeOnce, http.StatusForbidden, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newADODecideFixture(t)
			id := seedADO(t, f, tc.c, tc.sandbox)
			body := ""
			if tc.scope != "" {
				var exp *time.Time
				if tc.scope == types.ScopeUntil {
					e := time.Now().Add(time.Hour)
					exp = &e
				}
				body = decideBody(t, tc.scope, exp)
			}
			w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/approve", tc.who(t, f), body)
			if w.Code != tc.want {
				t.Fatalf("status %d body %s, want %d", w.Code, w.Body.String(), tc.want)
			}
			f.approval.mu.Lock()
			got := f.approval.byID[id]
			f.approval.mu.Unlock()
			if tc.want == http.StatusOK && (got.State != types.ApprovalApproved || got.DecisionScope != tc.wantScope) {
				t.Errorf("row = %s/%s, want APPROVED/%s", got.State, got.DecisionScope, tc.wantScope)
			}
			if tc.want != http.StatusOK && got.State != types.ApprovalPending {
				t.Errorf("a refused decision moved the row to %s", got.State)
			}
		})
	}
}

// The sandbox route refuses a `lane` key in any letter case and raises nothing.
func TestInternalApprovalRequest_RefusesALaneKey(t *testing.T) {
	for _, key := range []string{"lane", "LANE", "Lane"} {
		h := newHarness(t)
		tok := h.mintRunToken(t, uuid.New())
		w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals", tok,
			`{"kind":"tool_call","requested_scope":{"`+key+`":"azure_devops","tool":"az","cmd":"x"}}`)
		if w.Code != http.StatusBadRequest || len(h.approvals.requested) != 0 {
			t.Errorf("%s: status %d, %d rows; want 400 and nothing raised", key, w.Code, len(h.approvals.requested))
		}
		if ev := lastAuditEvent(t, h.audit.events, "auth.fail"); !strings.Contains(string(ev.Data), "reserved_scope_key") {
			t.Errorf("%s: auth.fail row %s does not name the reason", key, ev.Data)
		}
	}
}

// F4: an approval is spent only by the request it was raised for. A `once`
// approved for pr, named on an ask for work_write, is refused and stays
// unspent.
func TestADOCapability_ANamedApprovalMustMatchTheCapability(t *testing.T) {
	f := newADOCapFixture(t)
	row := &f.st.site.WorkspaceProviders.Git[0]
	row.Entra.CapabilityCeiling = append(row.Entra.CapabilityCeiling, adoscope.CapWorkWrite)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)

	w := f.ask(t, adoscope.CapWorkWrite, types.FirstUseWaitForReview, a, "/contoso/proj/_apis/wit/workitems/1")
	if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != "approval_mismatch" {
		t.Fatalf("status %d body %s, want 403 approval_mismatch", w.Code, w.Body.String())
	}
	if f.row(a).MintedJTI != "" {
		t.Fatal("the pr approval was spent by a work_write request")
	}
}

// F5: a deny sticks for the run — the same canonical request is refused naming
// the decision, and nothing new is raised.
func TestADOCapability_ADenySticksForTheRun(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalDenied, "")
	for i := 0; i < 3; i++ {
		w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath+"?try="+strconv.Itoa(i))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), a.String()) ||
			f.failureReasonOf(t)["reason"] != "capability_denied" {
			t.Fatalf("attempt %d: status %d body %s, want 403 naming %s", i, w.Code, w.Body.String(), a)
		}
	}
	if len(f.approvals.requested) != 1 {
		t.Errorf("rows = %d, want the denied one only", len(f.approvals.requested))
	}
	// Another repository is another question.
	pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, "/contoso/_apis/git/repositories/other/pullrequests"), adoCapabilityPendingState)
}

// F8: a consent Entra refuses is not re-asked on every request: inside the
// negative-cache window, two refused requests cost one redemption.
func TestADOCapability_ConsentRefusalIsCachedBriefly(t *testing.T) {
	f := newADOCapFixture(t)
	var redeems atomic.Int32
	target, _ := url.Parse(f.fake.URL())
	rp := httputil.NewSingleHostReverseProxy(target)
	counter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/token") {
			redeems.Add(1)
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(counter.Close)
	f.cfg.AuthorityOverride = counter.URL

	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	f.fake.SetConsentRequired(true)
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), reauthPendingState)
	if got := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), reauthPendingState); got != b {
		t.Fatalf("second refusal named %s, want the same consent request %s", got, b)
	}
	if n := redeems.Load(); n != 1 {
		t.Fatalf("redemptions = %d, want 1 inside the window", n)
	}
	// Past the window the authority is asked again.
	later := adoTestNow.Add(adoConsentRefusalTTL + time.Second)
	f.srv.cfg.Now = func() time.Time { return later }
	pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath), reauthPendingState)
	if n := redeems.Load(); n != 2 {
		t.Errorf("redemptions after the window = %d, want 2", n)
	}
}

// testRepoOf is the repository the proxy reports for path (proxy.adoRepoOf).
func testRepoOf(path string) string {
	_, rest, ok := strings.Cut(path, "/_apis/git/repositories/")
	if !ok {
		return ""
	}
	repo, _, _ := strings.Cut(rest, "/")
	return repo
}

// ?approval= is a query-param id (authz_query_id_test.go): it is looked up
// among the CALLING run's approvals only. An approved-once row that belongs to
// another run — same grant, same capability, so only the run differs — is a
// mismatch, and it is not spent.
func TestADOCapability_AnotherRunsApprovalIsRefused(t *testing.T) {
	f := newADOCapFixture(t)
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, types.ScopeOnce)
	f.approvals.mu.Lock()
	ap := f.approvals.byID[a]
	ap.RunID = uuid.New()
	f.approvals.byID[a] = ap
	f.approvals.mu.Unlock()

	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)
	if w.Code != http.StatusForbidden || f.failureReasonOf(t)["reason"] != "approval_mismatch" {
		t.Fatalf("status %d body %s, want 403 approval_mismatch", w.Code, w.Body.String())
	}
	if f.row(a).MintedJTI != "" {
		t.Fatal("another run's approval was spent")
	}
}

// ref_class carries ONE value, outside_run_namespace, and the card's command
// says so in the run's terms; the legacy "protected" spelling is no longer
// written, and a row stored with it still reads back.
func TestADOCapability_RefClassIsOutsideRunNamespace(t *testing.T) {
	sn := adoEntraScopeSnapshot{ProviderRowID: "row", Organisation: "acme"}
	grantID := uuid.New()
	sc := adoScopeFor(sn, grantID, adoscope.CapCodeWrite, url.Values{"repo": {"app"}, "ref_class": {"outside_run_namespace"}})
	if sc.RefClass != "outside_run_namespace" || !strings.HasSuffix(sc.Cmd, ", outside this run's own branch") {
		t.Errorf("scope = %+v, want ref_class outside_run_namespace and the command saying so", sc)
	}
	for _, legacy := range []string{"protected", "bogus"} {
		if sc := adoScopeFor(sn, grantID, adoscope.CapCodeWrite, url.Values{"ref_class": {legacy}}); sc.RefClass != "" {
			t.Errorf("ref_class %q was written as %q", legacy, sc.RefClass)
		}
	}
	if sc := adoScopeFor(sn, grantID, adoscope.CapPolicyBypass, url.Values{}); strings.Contains(strings.ToLower(sc.Cmd), "protected") || sc.RefClass != "" {
		t.Errorf("PR bypass scope = %+v, want no ref class and no protected-branch wording", sc)
	}

	stored := []byte(`{"lane":"azure_devops","provider_id":"row","org":"acme","grant_id":"` + grantID.String() +
		`","capability":"policy_bypass","repo":"app","ref_class":"protected","tool":"Azure DevOps","cmd":"x"}`)
	got, ok := adoEscalationScope(types.ApprovalRequest{Kind: types.ApprovalToolCall, GrantID: &grantID, RequestedScope: stored})
	if !ok || got.RefClass != "protected" {
		t.Errorf("a stored legacy row reads back as %+v, %v", got, ok)
	}
}

// movePolicy is an in-place edit of the run's policy: the gate names generation 2, and the run's stored state holds
// both generations, with the proxy's token assigned to the second.
func (f *adoCapFixture) movePolicy() {
	f.gate.move(adoGate2)
	f.approvals.mu.Lock()
	defer f.approvals.mu.Unlock()
	f.store.policy = types.RunPolicyState{Digest: adoGate2.Digest, Generations: []types.PolicyGeneration{
		{Generation: 1, Digest: adoGate1.Digest, TokenIDs: []string{"run-token-0"}},
		{Generation: 2, Digest: adoGate2.Digest, TokenIDs: []string{adoCapTokenJTI}},
	}}
}

// approvedFor raises pr and has a person approve it with scope.
func (f *adoCapFixture) approvedFor(t *testing.T, scope types.ApprovalScope) uuid.UUID {
	t.Helper()
	a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	f.decide(t, a, types.ApprovalApproved, scope)
	return a
}

func eventData(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("decode the event's data %s: %v", ev.Data, err)
	}
	return m
}

// F4-P4: a row an earlier policy approved stops standing, and the end the resolve makes is a masked, sealed audit row
// under the run token's own generation, committed with the end.
func TestADOCapability_StaleRunApprovalIsEndedAndAsksAgain(t *testing.T) {
	f := newADOCapFixture(t)
	a := f.approvedFor(t, types.ScopeRun)
	if caps := granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)); !strings.Contains(strings.Join(caps, ","), "pr") {
		t.Fatalf("standing set %v lacks the run-approved capability under the policy it was raised under", caps)
	}
	if n := len(f.store.endCalls()); n != 0 {
		t.Fatalf("a current row was ended: %d calls", n)
	}
	before := f.row(a)

	f.movePolicy()
	b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
	if b == a {
		t.Fatal("the stale approval was pointed at again")
	}
	calls := f.store.endCalls()
	if len(calls) != 1 || calls[0].id != a || calls[0].runID != f.runID {
		t.Fatalf("end calls = %+v, want one for approval %s of the run", calls, a)
	}
	ev := calls[0].ev
	data := eventData(t, ev)
	if ev.Action != "approval.cancel" || ev.Target != a.String() || data["policy_generation"] != float64(2) ||
		data["policy_digest"] != adoGate2.Digest || data["prepared"] != true {
		t.Fatalf("end event = %s target %s data %v, want approval.cancel for %s stamped generation 2 and prepared", ev.Action, ev.Target, data, a)
	}
	if by, _ := data["by_kind"].(map[string]any); by[approval.TallyKey(before)] != float64(1) {
		t.Errorf("by_kind = %v, want {%s: 1}", data["by_kind"], approval.TallyKey(before))
	}
	if seen := f.prepared.seen; len(seen) != 1 || eventData(t, seen[0])["policy_generation"] != float64(2) || eventData(t, seen[0])["prepared"] != nil {
		t.Errorf("the preparation saw %v, want one event already stamped generation 2", seen)
	}
	if got := f.row(a); got.State != types.ApprovalCancelled || got.DecidedBy != "system" || got.Reason != "policy_changed" {
		t.Errorf("the stale approval is %s/%s/%s, want CANCELLED/system/policy_changed", got.State, got.DecidedBy, got.Reason)
	}
	if f.row(b).PolicyGeneration != 2 {
		t.Errorf("the new request is stamped generation %d, want 2", f.row(b).PolicyGeneration)
	}
	// A row raised under the new policy stands.
	f.decide(t, b, types.ApprovalApproved, types.ScopeRun)
	granted(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, b, prPath))
	if n := len(f.store.endCalls()); n != 1 {
		t.Errorf("a current row was ended: %d calls", n)
	}
}

// A `once` approval raised under an earlier policy is ended, named or not, and is never spent.
func TestADOCapability_StaleOnceIsEndedAndNeverSpent(t *testing.T) {
	for _, named := range []bool{true, false} {
		f := newADOCapFixture(t)
		a := f.approvedFor(t, types.ScopeOnce)
		f.movePolicy()
		named2 := uuid.Nil
		if named {
			named2 = a
		}
		b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, named2, prPath), adoCapabilityPendingState)
		if b == a || f.row(a).MintedJTI != "" || f.row(a).State != types.ApprovalCancelled {
			t.Fatalf("named=%v: new %s old %s state %s minted %q, want a new request and the old one ended unspent",
				named, b, a, f.row(a).State, f.row(a).MintedJTI)
		}
		if n := len(f.store.endCalls()); n != 1 {
			t.Fatalf("named=%v: %d end calls, want 1", named, n)
		}
	}
}

// A stale approval the resolve cannot end honours nothing and raises nothing: 503 approval_policy_unknown.
func TestADOCapability_StaleEndFailureAnswers503(t *testing.T) {
	for name, c := range map[string]struct {
		set       func(*adoCapFixture)
		wantCalls int
	}{
		"the row was no longer open": {func(f *adoCapFixture) { f.store.endNoop = true }, 1},
		"the store failed":           {func(f *adoCapFixture) { f.store.endErr = errors.New("db down") }, 1},
		"no audit preparation":       {func(f *adoCapFixture) { f.srv.cfg.RunnerAuditPrepare = nil }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newADOCapFixture(t)
			a := f.approvedFor(t, types.ScopeRun)
			f.movePolicy()
			c.set(f)
			w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath)
			if w.Code != http.StatusServiceUnavailable || policyStampReason(t, w) != reasonApprovalPolicyUnknown {
				t.Fatalf("status %d body %s, want 503 %s", w.Code, w.Body.String(), reasonApprovalPolicyUnknown)
			}
			if n := len(f.store.endCalls()); n != c.wantCalls {
				t.Errorf("end calls = %d, want %d", n, c.wantCalls)
			}
			if len(f.approvals.requested) != 1 || f.row(a).State != types.ApprovalApproved {
				t.Errorf("rows = %d, the approval %s: nothing may be raised or changed", len(f.approvals.requested), f.row(a).State)
			}
		})
	}
}

// With no raise gate at all, no approval counts and nothing is ended: the dispatch capabilities still stand, and
// what needs an approval asks one.
func TestADOCapability_NoGateHonoursOnlyTheDispatchCapabilities(t *testing.T) {
	f := newADOCapFixture(t)
	a := f.approvedFor(t, types.ScopeRun)
	f.srv.cfg.Approvals = f.approvals // a service without approvalPolicyGate
	granted(t, f.ask(t, adoscope.CapCodeWrite, types.FirstUseWaitForReview, uuid.Nil, prPath))
	if b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState); b == a {
		t.Fatal("an approval with no gate to check it stood")
	}
	if n := len(f.store.endCalls()); n != 0 {
		t.Errorf("end calls = %d, want 0 with no gate", n)
	}
}

// A present gate that refuses the caller: the dispatch capabilities still stand, and whatever needs an approval, new,
// named pending, unnamed pending or approved, answers 503 approval_policy_unknown and joins, raises and ends nothing.
func TestADOCapability_GateRefusalAnswers503ForWhatNeedsAnApproval(t *testing.T) {
	for name, c := range map[string]struct {
		seed  func(*adoCapFixture) uuid.UUID // the row the refused asks meet, uuid.Nil for none
		named bool
	}{
		"a new escalation": {func(*adoCapFixture) uuid.UUID { return uuid.Nil }, false},
		"an approved one":  {func(f *adoCapFixture) uuid.UUID { return f.approvedFor(t, types.ScopeRun) }, true},
		"a pending one": {func(f *adoCapFixture) uuid.UUID {
			return pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
		}, false},
		"a named pending one": {func(f *adoCapFixture) uuid.UUID {
			return pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newADOCapFixture(t)
			id := c.seed(f)
			if !c.named {
				id = uuid.Nil
			}
			rows := len(f.approvals.requested)
			f.gate.gateErr = types.ErrApprovalPolicyUnknown

			granted(t, f.ask(t, adoscope.CapCodeWrite, types.FirstUseWaitForReview, uuid.Nil, prPath))
			w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, id, prPath)
			if w.Code != http.StatusServiceUnavailable || policyStampReason(t, w) != reasonApprovalPolicyUnknown {
				t.Fatalf("status %d body %s, want 503 %s", w.Code, w.Body.String(), reasonApprovalPolicyUnknown)
			}
			if n := len(f.store.endCalls()); n != 0 || len(f.approvals.requested) != rows {
				t.Errorf("end calls = %d, rows %d -> %d: a refused gate ends and raises nothing", n, rows, len(f.approvals.requested))
			}
		})
	}
}

// A request raised under an earlier policy is not waited on, named or not: the caller asks again under the policy in
// force, and the old request is closed.
func TestADOCapability_StalePendingRequestIsNotWaitedOn(t *testing.T) {
	for _, named := range []bool{true, false} {
		f := newADOCapFixture(t)
		a := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState)
		f.movePolicy()
		id := uuid.Nil
		if named {
			id = a
		}
		b := pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, id, prPath), adoCapabilityPendingState)
		if b == a || f.row(b).PolicyGeneration != 2 || f.row(a).State != types.ApprovalCancelled {
			t.Fatalf("named=%v: new %s old %s (%s), want a request stamped generation 2 and the old one closed", named, b, a, f.row(a).State)
		}
	}
}

// End before abandon: a resolve that ended the stale approval, then the abandon of generation 2 that makes generation 1
// current again, must not bring the approval back. Its row is CANCELLED, and neither standing nor a spend honours it.
func TestADOCapability_EndBeforeAbandonRestoresNoStanding(t *testing.T) {
	for _, scope := range []types.ApprovalScope{types.ScopeRun, types.ScopeOnce} {
		f := newADOCapFixture(t)
		a := f.approvedFor(t, scope)
		f.movePolicy()
		pendingID(t, f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, uuid.Nil, prPath), adoCapabilityPendingState) // ends a
		if f.row(a).State != types.ApprovalCancelled {
			t.Fatalf("scope %s: the stale approval is %s, want CANCELLED", scope, f.row(a).State)
		}
		f.gate.move(adoGate1) // the abandon: generation 1 is current again
		f.approvals.mu.Lock()
		f.store.policy = types.RunPolicyState{Digest: adoGate1.Digest, Generations: []types.PolicyGeneration{
			{Generation: 1, Digest: adoGate1.Digest, TokenIDs: []string{adoCapTokenJTI}}}}
		f.approvals.mu.Unlock()
		for _, named := range []uuid.UUID{uuid.Nil, a} {
			if w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, named, prPath); w.Code == http.StatusOK {
				t.Fatalf("scope %s named %s: status 200 %s, want the ended approval not to stand again", scope, named, w.Body.String())
			}
		}
		if f.row(a).State != types.ApprovalCancelled || f.row(a).MintedJTI != "" {
			t.Errorf("scope %s: the ended approval is %s minted %q after the abandon", scope, f.row(a).State, f.row(a).MintedJTI)
		}
	}
}

// A spend the store refuses for the policy answers 503 approval_policy_unknown, not the unspendable body.
func TestADOCapability_SpendRefusedForPolicyAnswers503(t *testing.T) {
	f := newADOCapFixture(t)
	a := f.approvedFor(t, types.ScopeOnce)
	f.store.spendErr = fmt.Errorf("store: %w", types.ErrApprovalPolicyUnknown)
	w := f.ask(t, adoscope.CapPR, types.FirstUseWaitForReview, a, prPath)
	if w.Code != http.StatusServiceUnavailable || policyStampReason(t, w) != reasonApprovalPolicyUnknown {
		t.Fatalf("status %d body %s, want 503 %s", w.Code, w.Body.String(), reasonApprovalPolicyUnknown)
	}
}

// F4-P4 stampCurrent: columns are the gate's stamp, then the row's generation, digest and key.
func TestStampCurrentValueTable(t *testing.T) {
	run2 := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	run1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	mcp := types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}
	for _, c := range []struct {
		name  string
		gate  types.ApprovalPolicyStamp
		gen   int
		dig   string
		key   string
		equal bool
	}{
		{"run: same generation", run2, 2, "d2", "", true},
		{"run: same generation, another digest (evidence, not compared)", run2, 2, "dX", "", true},
		{"run: earlier generation", run2, 1, "d1", "", false},
		{"run: unstamped row", run2, 0, "", "", false},
		{"run: an MCP server's row", run1, 0, "m1", "files", false},
		{"mcp: same key and digest", mcp, 0, "m1", "files", true},
		{"mcp: another digest", mcp, 0, "m0", "files", false},
		{"mcp: the run's row", mcp, 1, "d1", "", false},
		{"mcp: another key", mcp, 0, "m1", "other", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ap := types.ApprovalRequest{PolicyGeneration: c.gen, PolicyDigest: c.dig, PolicyMCPServer: c.key}
			if got := stampCurrent(ap, c.gate); got != c.equal {
				t.Fatalf("stampCurrent(%+v, %+v) = %v, want %v", ap, c.gate, got, c.equal)
			}
		})
	}
}
