// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/adofake"
)

// The Azure DevOps capability HOLD, from the sandbox's side: a write beyond the
// grant is parked on the SAME connection while a person decides, and forwarded
// or refused by the answer.

const adoWorkItemPatch = `[{"op":"add","path":"/fields/System.Title","value":"x"}]`

// capControlPlane is a control plane that answers the capability ask the way
// answerADOCapability does, scripted: a FIRST ask (no approval named) raises a
// request; a re-resolve naming an approval answers with the capability set.
type capControlPlane struct {
	srv *httptest.Server
	mu  sync.Mutex
	// asks is every resolve's query, in order.
	asks []url.Values
	// refuse, when set, answers every first ask 403 with this sentence.
	refuse string
	// refuseReason is the machine class sent beside refuse, as the control
	// plane's errorBody does.
	refuseReason string
	// sameID answers every first ask with ONE approval id (the server's dedup).
	sameID uuid.UUID
	// raised is every approval id a first ask answered with.
	raised []uuid.UUID
	// forRun makes a re-resolve answer as if approved for the run.
	forRun bool
	// consent is answered to the FIRST re-resolve, as a reauth_pending 423.
	consent    uuid.UUID
	reResolves int
	// failFirstReResolve answers the first re-resolve 503 (a transient failure).
	failFirstReResolve bool
	// firstAskOK answers a first ask 200 WITHOUT the capability — an older
	// control plane that ignores the ask.
	firstAskOK bool
	// value is the Authorization value a resolve answers with; empty is the REST harness's own token.
	value string
	// onAsk, when set, runs on every resolve as it arrives, outside mu: a test's live egress edit.
	onAsk func(url.Values)
	// grantFirst answers a first ask 200 with the capability it asked for (a standing grant).
	grantFirst bool
}

// credential is the Authorization value a resolve answers with. Caller holds cp.mu.
func (cp *capControlPlane) credential() string {
	if cp.value != "" {
		return cp.value
	}
	return "Bearer " + adoToken
}

func newCapControlPlane(t *testing.T) *capControlPlane {
	t.Helper()
	cp := &capControlPlane{}
	cp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cp.mu.Lock()
		onAsk := cp.onAsk
		cp.mu.Unlock()
		if onAsk != nil {
			onAsk(q)
		}
		cp.mu.Lock()
		defer cp.mu.Unlock()
		cp.asks = append(cp.asks, q)
		w.Header().Set("Content-Type", "application/json")
		if q.Get("approval") == "" {
			if cp.grantFirst {
				_ = json.NewEncoder(w).Encode(types.ResolvedInjection{
					Header: "Authorization", Value: cp.credential(), Capabilities: []string{"code_read", q.Get("capability")},
				})
				return
			}
			if cp.firstAskOK {
				_ = json.NewEncoder(w).Encode(types.ResolvedInjection{
					Header: "Authorization", Value: cp.credential(), Capabilities: []string{"code_read"},
				})
				return
			}
			if cp.refuse != "" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(struct {
					Error  string `json:"error"`
					Reason string `json:"reason,omitempty"`
				}{cp.refuse, cp.refuseReason})
				return
			}
			id := cp.sameID
			if id == uuid.Nil {
				id = uuid.New()
			}
			cp.raised = append(cp.raised, id)
			w.WriteHeader(http.StatusLocked)
			_ = json.NewEncoder(w).Encode(map[string]string{"state": capabilityPendingState, "approval_id": id.String()})
			return
		}
		cp.reResolves++
		if cp.failFirstReResolve && cp.reResolves == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if cp.consent != uuid.Nil && cp.reResolves == 1 {
			w.WriteHeader(http.StatusLocked)
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "reauth_pending", "approval_id": cp.consent.String()})
			return
		}
		caps := []string{"code_read"}
		if cp.forRun {
			caps = append(caps, q.Get("capability"))
		}
		_ = json.NewEncoder(w).Encode(types.ResolvedInjection{
			Header: "Authorization", Value: cp.credential(), Capabilities: caps,
		})
	}))
	t.Cleanup(cp.srv.Close)
	return cp
}

func (cp *capControlPlane) snapshot() ([]url.Values, []uuid.UUID) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	return append([]url.Values(nil), cp.asks...), append([]uuid.UUID(nil), cp.raised...)
}

// newADOHoldHarness is newADOHarness (a read-only grant) with the injector's
// hold lane pointed at cp and reader.
func newADOHoldHarness(t *testing.T, cp *capControlPlane, reader approvalReader) *adoHarness {
	t.Helper()
	fastPolls(t, 5*time.Millisecond)
	h := newADOHarness(t, adoscope.CapCodeRead)
	tok := &tokenSource{}
	tok.Set("run-token")
	inj := h.p.inject
	inj.base, inj.token, inj.client = cp.srv.URL, tok, cp.srv.Client()
	inj.reauth, inj.approvals = newReauthCoordinator(), reader
	t.Cleanup(inj.reauth.stop)
	return h
}

func (h *adoHarness) patchWorkItem(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return h.do(t, http.MethodPatch, "/acme/proj/_apis/wit/workitems/1?api-version=7.1", adoWorkItemPatch, nil)
}

func steps(s ...types.ApprovalState) []approvalStep {
	out := make([]approvalStep, 0, len(s))
	for _, st := range s {
		out = append(out, approvalStep{state: st, status: http.StatusOK})
	}
	return out
}

// A write beyond the grant under wait_for_review is HELD, approved once, goes
// through ONCE — and the next attempt raises a NEW approval.
func TestADOHold_ApprovedOnceGoesThroughOnceAndTheNextAsksAgain(t *testing.T) {
	cp := newCapControlPlane(t)
	reader := &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalPending, types.ApprovalApproved)}
	h := newADOHoldHarness(t, cp, reader)

	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("held write: status %d body %s, want it forwarded once approved", rec.Code, rec.Body.String())
	}
	if n := len(h.fake.Requests()); n != 1 {
		t.Fatalf("upstream saw %d requests, want exactly the one approved write", n)
	}
	if reader.count() < 3 {
		t.Errorf("the request went through after %d approval reads; it was never held", reader.count())
	}
	asks, raised := cp.snapshot()
	if len(asks) != 2 || asks[0].Get("capability") != string(adoscope.CapWorkWrite) || asks[0].Get("approval") != "" ||
		asks[1].Get("approval") != raised[0].String() {
		t.Fatalf("control plane saw %v, want one ask for work_write then one re-resolve naming %s", asks, raised[0])
	}
	if asks[0].Get("path") != "/acme/proj/_apis/wit/workitems/1" || asks[0].Get("method") != http.MethodPatch {
		t.Errorf("the ask did not carry the request for the card: %v", asks[0])
	}

	// The second attempt is a new question: the once approval does not widen
	// the run.
	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("second write: status %d body %s", rec.Code, rec.Body.String())
	}
	asks, raised = cp.snapshot()
	if len(raised) != 2 || raised[0] == raised[1] || asks[2].Get("approval") != "" {
		t.Fatalf("second attempt did not raise a new approval: asks=%v raised=%v", asks, raised)
	}
}

// Approve-for-this-run widens the run: the next request needs no second ask.
func TestADOHold_ApprovedForTheRunWidensTheRun(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.forRun = true
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})

	for i := 0; i < 3; i++ {
		if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
			t.Fatalf("write %d: status %d body %s", i, rec.Code, rec.Body.String())
		}
	}
	if asks, _ := cp.snapshot(); len(asks) != 2 {
		t.Errorf("control plane saw %d calls, want 2 (one ask, one re-resolve) — the run was not widened", len(asks))
	}
	if n := len(h.fake.Requests()); n != 3 {
		t.Errorf("upstream saw %d, want 3", n)
	}
}

// Deny ends the hold in Azure DevOps' own shape, 403, and nothing is forwarded.
func TestADOHold_DenyIsAnAzureDevOpsShaped403(t *testing.T) {
	cp := newCapControlPlane(t)
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalDenied)})
	h.mustRefuse(t, h.patchWorkItem(t), "it was not approved")
	if asks, _ := cp.snapshot(); len(asks) != 1 {
		t.Errorf("a denied hold re-resolved: %v", asks)
	}
}

// Above the ceiling and always_deny are the CONTROL PLANE's refusals: relayed
// in Azure DevOps' shape, with no hold and no poll.
func TestADOHold_ControlPlaneRefusalIsRelayedWithoutAHold(t *testing.T) {
	const sentence = "Wardyn refused this Azure DevOps request: it needs \"Write work items\", which is outside what an administrator allows for this organisation."
	cp := newCapControlPlane(t)
	cp.refuse = sentence
	reader := &fakeApprovalReader{steps: steps(types.ApprovalApproved)}
	h := newADOHoldHarness(t, cp, reader)
	h.mustRefuse(t, h.patchWorkItem(t), "outside what an administrator allows")
	if reader.count() != 0 || h.p.inject.reauth.capCounted != 0 {
		t.Errorf("a refusal was held: reads=%d workflows=%d", reader.count(), h.p.inject.reauth.capCounted)
	}
}

// The longest real refusal (a raised build_admin review, with its approval id)
// plus its reason still reaches the sandbox whole — not cut mid-JSON into the
// generic fallback.
func TestADOHold_LongestControlPlaneRefusalSurvivesItsReason(t *testing.T) {
	id := uuid.New()
	sentence := fmt.Sprintf("Wardyn refused this Azure DevOps request and asked a person to approve %q (approval %s). Retry once it is approved.",
		adoscope.Label(adoscope.CapBuildAdmin), id)
	cp := newCapControlPlane(t)
	cp.refuse, cp.refuseReason = sentence, "capability_review"
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
	h.mustRefuse(t, h.patchWorkItem(t), id.String()+"). Retry once it is approved.")
}

// The proxy's own budget: once spent, no further hold is opened — and it is a
// SEPARATE budget from the sign-in one, in both directions.
func TestADOHold_BudgetIsItsOwn(t *testing.T) {
	cp := newCapControlPlane(t)
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
	coord := h.p.inject.reauth
	coord.counted = maxReauthHolds // the sign-in budget spent does not block an escalation
	if _, _, ok := coord.admitCapability(context.Background(), uuid.New(), url.Values{}, 0); !ok {
		t.Fatal("a spent sign-in budget refused a capability hold")
	}
	coord.capCounted = maxCapabilityHolds
	h.mustRefuse(t, h.patchWorkItem(t), "too many")
	coord.counted = 0
	if _, _, ok := coord.admit(uuid.New(), time.Second); !ok {
		t.Fatal("a spent capability budget refused a sign-in hold")
	}
}

// ONE `once` approval, many parked requests: exactly one is forwarded.
func TestADOHold_OnceIsOneRequestUnderConcurrency(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.sameID = uuid.New() // the control plane dedups them onto one request
	reader := &fakeApprovalReader{steps: append(pending(10), approvalStep{state: types.ApprovalApproved, status: http.StatusOK})}
	h := newADOHoldHarness(t, cp, reader)

	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = h.patchWorkItem(t).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusOK {
			ok++
		}
	}
	if ok != 1 || len(h.fake.Requests()) != 1 {
		t.Fatalf("codes=%v upstream=%d, want exactly one request through on one once approval", codes, len(h.fake.Requests()))
	}
}

// A re-resolve that answers a CONSENT request is chained: the hold polls it,
// and re-resolves the same escalation once the person has signed in.
func TestADOHold_ChainsOntoAConsentRequest(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.consent = uuid.New()
	reader := &fakeApprovalReader{steps: steps(types.ApprovalApproved)}
	h := newADOHoldHarness(t, cp, reader)
	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s, want forwarded after consent", rec.Code, rec.Body.String())
	}
	asks, raised := cp.snapshot()
	if len(asks) != 3 || asks[1].Get("approval") != raised[0].String() || asks[2].Get("approval") != raised[0].String() {
		t.Fatalf("asks = %v, want both re-resolves to name the escalation %s", asks, raised[0])
	}
	reader.mu.Lock()
	last := reader.lastID
	reader.mu.Unlock()
	if last != cp.consent {
		t.Errorf("the hold last polled %s, want the consent request %s", last, cp.consent)
	}
}

// The hold is clamped under the MITM server's 5-minute read timeout.
func TestCapabilityHoldBudget_ClampedBelowTheReadTimeout(t *testing.T) {
	t.Setenv(envCredentialReauthTimeout, "")
	if got := capabilityHoldBudget(); got != maxCapabilityHoldTimeout || got > 240*time.Second {
		t.Errorf("default = %v, want %v", got, maxCapabilityHoldTimeout)
	}
	t.Setenv(envCredentialReauthTimeout, "30m")
	if got := capabilityHoldBudget(); got != 240*time.Second {
		t.Errorf("30m = %v, want the 240s clamp", got)
	}
	t.Setenv(envCredentialReauthTimeout, "30s")
	if got := capabilityHoldBudget(); got != 30*time.Second {
		t.Errorf("30s = %v, want 30s", got)
	}
}

// With no hold lane the gate refuses exactly as before.
func TestADOHold_NoHoldLaneRefusesAsBefore(t *testing.T) {
	h := newADOHarness(t, adoscope.CapCodeRead)
	h.mustRefuse(t, h.patchWorkItem(t), "this run was not granted it")
}

// The sandbox's approval route refuses a `lane` key, top-level or in the
// payload, in any letter case — and never reaches the control plane.
func TestLocalApprovalRoute_RefusesALaneKey(t *testing.T) {
	var hits int
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++ }))
	t.Cleanup(cp.Close)
	p, _ := newLocalRouteProxy(t, cp.URL, "RUNTOK", "127.0.0.1:1", nil, nil)
	for _, body := range []string{
		`{"kind":"tool_call","lane":"azure_devops","payload":{"tool":"az","cmd":"x"}}`,
		`{"kind":"tool_call","payload":{"tool":"az","cmd":"x","Lane":"azure_devops"}}`,
		`{"kind":"tool_call","LANE":"azure_devops","payload":{"tool":"az","cmd":"x"}}`,
	} {
		rec := httptest.NewRecorder()
		p.handleBrokerCreateApproval(rec, mustLocalReq(t, http.MethodPost, routeApprovalsCreate, strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "lane") {
			t.Errorf("%s: status %d body %q, want a 400 naming the lane", body, rec.Code, rec.Body.String())
		}
	}
	if hits != 0 {
		t.Errorf("control plane was reached %d times", hits)
	}
}

// A capability hold that ran out with its request still open does not stick:
// the retry waits again (and is counted). The sign-in hold keeps its sticky
// terminal result.
func TestADOHold_ATimedOutHoldIsNotStickyForTheRetry(t *testing.T) {
	coord := newReauthCoordinator()
	id := uuid.New()
	expire := func(wf *reauthWorkflow) {
		wf.err = errReauthTimedOut
		close(wf.done)
	}
	wf, fresh, ok := coord.admitCapability(context.Background(), id, url.Values{}, 0)
	if !fresh || !ok {
		t.Fatal("first admit")
	}
	expire(wf)
	again, fresh, ok := coord.admitCapability(context.Background(), id, url.Values{}, 0)
	if !ok || !fresh || again == wf || coord.capCounted != 2 {
		t.Fatalf("retry after a timeout joined the dead hold (fresh=%v counted=%d)", fresh, coord.capCounted)
	}

	sign := uuid.New()
	swf, _, _ := coord.admit(sign, time.Second)
	expire(swf)
	if same, fresh, _ := coord.admit(sign, time.Second); fresh || same != swf {
		t.Fatal("the sign-in hold lost its sticky terminal result")
	}
}

// F1: a transient failure of the one re-resolve must not wedge an approved,
// unspent `once`. The control plane keeps naming that approval to every retry;
// the retry waits again and goes through once.
func TestADOHold_AFailedReResolveDoesNotWedgeTheApproval(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.sameID = uuid.New()
	cp.failFirstReResolve = true
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})

	h.mustRefuse(t, h.patchWorkItem(t), "ended without one")
	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("retry: status %d body %s, want it to wait again and go through", rec.Code, rec.Body.String())
	}
	if n := len(h.fake.Requests()); n != 1 {
		t.Errorf("upstream saw %d, want exactly one", n)
	}
	if cp.reResolves != 2 {
		t.Errorf("re-resolves = %d, want 2 (the failed one and the retry's)", cp.reResolves)
	}
}

// F3: a 200 to a first ask that does not name the capability is an older
// control plane ignoring the ask — refused, never forwarded.
func TestADOHold_AFirstAskAnsweredWithoutTheCapabilityIsRefused(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.firstAskOK = true
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
	h.mustRefuse(t, h.patchWorkItem(t), "this run was not granted it")
	if h.p.inject.reauth.holds(adoscope.CapWorkWrite) {
		t.Error("the run was widened to a capability nobody granted")
	}
}

// A push outside the run's own branch is never an ask: with the switch off it
// is refused before the control plane hears of it, whatever the first-use
// mode would have done.
func TestADOHold_OutsideRunBranchIsNeverAsked(t *testing.T) {
	cp := newCapControlPlane(t)
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
	push := `{"refUpdates":[{"name":"refs/heads/main","oldObjectId":"` + zeroOID + `"}],"commits":[]}`
	h.mustRefuse(t, h.do(t, http.MethodPost, "/acme/proj/_apis/git/repositories/app/pushes?api-version=7.1", push, nil),
		"this run may push only to its own branch")
	if asks, _ := cp.snapshot(); len(asks) != 0 {
		t.Errorf("a push outside the run's own branch asked the control plane: %v", asks)
	}
}

// ref_class names a ref move outside the run's own branch — reachable only as
// a code_write ask under git_push_any_branch — and nothing else: a push inside
// the namespace carries none, and a pull request completed with bypassPolicy
// (the only policy_bypass ask) moves no ref and carries none.
func TestADOHold_RefClassIsOutsideRunNamespaceOnlyForARefMoveOutsideIt(t *testing.T) {
	ask := func(t *testing.T, anyBranch bool, method, path string, body func(runID uuid.UUID) string) url.Values {
		t.Helper()
		cp := newCapControlPlane(t)
		cp.refuse, cp.refuseReason = "refused", "capability_always_deny"
		h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
		h.p.policy = CompilePolicy(types.RunPolicySpec{GitPushAnyBranch: anyBranch})
		h.mustRefuse(t, h.do(t, method, path, body(h.p.runID), nil), "refused")
		asks, _ := cp.snapshot()
		if len(asks) != 1 {
			t.Fatalf("asks = %v, want one", asks)
		}
		return asks[0]
	}
	const pushes = "/acme/proj/_apis/git/repositories/app/pushes"
	onto := func(ref func(uuid.UUID) string) func(uuid.UUID) string {
		return func(runID uuid.UUID) string {
			return `{"refUpdates":[{"name":"` + ref(runID) + `","oldObjectId":"` + zeroOID + `"}],"commits":[]}`
		}
	}
	main := func(uuid.UUID) string { return "refs/heads/main" }
	own := func(runID uuid.UUID) string { return BranchNSPrefix(runID) + "work" }
	if q := ask(t, true, http.MethodPost, pushes, onto(main)); q.Get("capability") != string(adoscope.CapCodeWrite) || q.Get("ref_class") != "outside_run_namespace" {
		t.Errorf("any-branch push to main asked %v, want code_write outside_run_namespace", q)
	}
	for _, anyBranch := range []bool{false, true} {
		if q := ask(t, anyBranch, http.MethodPost, pushes, onto(own)); q.Get("capability") != string(adoscope.CapCodeWrite) || q.Has("ref_class") {
			t.Errorf("any-branch=%v push to the run's own branch asked %v, want code_write with no ref_class", anyBranch, q)
		}
	}
	prBypass := func(uuid.UUID) string { return `{"status":"completed","completionOptions":{"bypassPolicy":true}}` }
	if q := ask(t, true, http.MethodPatch, "/acme/proj/_apis/git/repositories/app/pullrequests/1", prBypass); q.Get("capability") != string(adoscope.CapPolicyBypass) || q.Has("ref_class") {
		t.Errorf("PR bypass asked %v, want policy_bypass with no ref_class", q)
	}
}

// A READ of another area is askable like any write: a run holding only
// code_read that GETs a work item is held, and the ask names work_read.
func TestADOHold_ReadOfAnotherAreaAsksForThatRead(t *testing.T) {
	cp := newCapControlPlane(t)
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalApproved)})

	rec := h.do(t, http.MethodGet, "/acme/proj/_apis/wit/workitems/1?api-version=7.1", "", nil)
	asks, raised := cp.snapshot()
	if len(raised) != 1 || asks[0].Get("capability") != string(adoscope.CapWorkRead) || asks[0].Get("method") != http.MethodGet {
		t.Fatalf("control plane saw %v, want one ask for work_read on the GET", asks)
	}
	if log := h.log(); strings.Contains(log, ruleSourceADODenied) || !strings.Contains(log, `"`+ruleSourceADO+`"`) {
		t.Errorf("the approved read was not forwarded (status %d): %s", rec.Code, log)
	}
}

// THE APPROVAL'S PAT REACHES THE APPROVED REQUEST: the control plane mints a union PAT at the
// approved re-resolve, and the held request goes out under it, not under the narrower PAT
// cached before the approval (which Azure DevOps refuses).
func TestADOHold_ApprovedWideningPATReachesTheApprovedRequest(t *testing.T) {
	cp := newCapControlPlane(t)
	patB := "pat-b-" + uuid.NewString()
	cp.value = "Bearer " + patB
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalApproved)})
	// PAT A, the one the entry holds, cannot write work items; PAT B can.
	h.fake.RegisterToken(adoToken, adofake.ScopeCodeRead, adofake.ScopeWorkRead, adofake.ScopeProjectRead)
	h.fake.RegisterToken(patB, adofake.ScopeWorkRead, adofake.ScopeWorkWrite, adofake.ScopeProjectRead)

	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("held write: status %d body %s, want it forwarded under the approval's PAT", rec.Code, rec.Body.String())
	}
	reqs := h.fake.Requests()
	if len(reqs) != 1 || reqs[0].Token != patB || !reqs[0].Authorized {
		t.Fatalf("upstream saw %+v, want one write under the approval's PAT", reqs)
	}
	if _, raised := cp.snapshot(); len(raised) != 1 {
		t.Errorf("raised %d approvals, want 1", len(raised))
	}
}

// setOnAsk installs the hook that runs on every resolve as it arrives.
func (cp *capControlPlane) setOnAsk(f func(url.Values)) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.onAsk = f
}

// editOnce is an onAsk hook that takes one live egress edit on the first resolve for which when is true.
func editOnce(p *Proxy, when func(url.Values) bool) func(url.Values) {
	var once sync.Once
	return func(q url.Values) {
		if when(q) {
			once.Do(p.endADOStanding)
		}
	}
}

func isFirstAsk(q url.Values) bool       { return q.Get("approval") == "" }
func isReResolve(q url.Values) bool      { return q.Get("approval") != "" }
func entryBearer(e *injEntry) string     { e.reMu.Lock(); defer e.reMu.Unlock(); return e.header.value }
func capsHeld(c *reauthCoordinator) bool { return c.holds(adoscope.CapWorkWrite) }

const policyChangedWords = "policy changed while it was being approved"

// An edit between the first request and its 423: the ask carried the old epoch, so the 423 admits no
// workflow, counts nothing, and a retry is a fresh ask under the new policy.
func TestADOHold_EditBetweenTheFirstAskAnd423RefusesAndTheRetryAsksAgain(t *testing.T) {
	cp := newCapControlPlane(t)
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalApproved)})
	cp.setOnAsk(editOnce(h.p, isFirstAsk))
	rec := h.patchWorkItem(t)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), policyChangedWords) {
		t.Fatalf("status %d body %s, want the policy-changed refusal", rec.Code, rec.Body.String())
	}
	c := h.p.inject.reauth
	c.mu.Lock()
	workflows, counted := len(c.workflows), c.capCounted
	c.mu.Unlock()
	if workflows != 0 || counted != 0 || len(h.fake.Requests()) != 0 {
		t.Fatalf("workflows=%d capCounted=%d upstream=%d, want 0 0 0", workflows, counted, len(h.fake.Requests()))
	}
	if rec := h.patchWorkItem(t); rec.Code != http.StatusOK {
		t.Fatalf("retry: status %d body %s, want a fresh ask that is held and forwarded", rec.Code, rec.Body.String())
	}
	if asks, raised := cp.snapshot(); len(raised) != 2 || asks[len(asks)-1].Get("approval") != raised[1].String() {
		t.Fatalf("asks=%v raised=%v, want the retry to raise its own approval", asks, raised)
	}
}

// An edit during the immediate 200: refused, no standing capability, and the entry keeps its credential.
func TestADOHold_EditDuringTheImmediate200RefusesAndPublishesNothing(t *testing.T) {
	cp := newCapControlPlane(t)
	cp.grantFirst, cp.value = true, "Bearer pat-b-"+uuid.NewString()
	h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalApproved)})
	cp.setOnAsk(editOnce(h.p, isFirstAsk))
	rec := h.patchWorkItem(t)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), policyChangedWords) {
		t.Fatalf("status %d body %s, want the policy-changed refusal", rec.Code, rec.Body.String())
	}
	inj := h.p.inject
	if capsHeld(inj.reauth) || entryBearer(inj.byHost[adoHost]) != "Bearer "+adoToken || len(h.fake.Requests()) != 0 {
		t.Fatalf("standing=%v entry=%q upstream=%d, want none, the old credential, 0", capsHeld(inj.reauth),
			entryBearer(inj.byHost[adoHost]), len(h.fake.Requests()))
	}
}

// An edit during the held re-resolve, for a run approval and for a once approval: nothing is installed and
// the once is not spent.
func TestADOHold_EditDuringTheHeldReResolveRefusesAndClaimsNothing(t *testing.T) {
	for _, forRun := range []bool{true, false} {
		name := map[bool]string{true: "run", false: "once"}[forRun]
		t.Run(name, func(t *testing.T) {
			cp := newCapControlPlane(t)
			cp.forRun, cp.value = forRun, "Bearer pat-b-"+uuid.NewString()
			h := newADOHoldHarness(t, cp, &fakeApprovalReader{steps: steps(types.ApprovalPending, types.ApprovalApproved)})
			cp.setOnAsk(editOnce(h.p, isReResolve))
			rec := h.patchWorkItem(t)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), policyChangedWords) {
				t.Fatalf("status %d body %s, want the policy-changed refusal", rec.Code, rec.Body.String())
			}
			inj := h.p.inject
			inj.reauth.mu.Lock()
			var spent bool
			for _, wf := range inj.reauth.workflows {
				spent = spent || wf.onceTaken.Load()
			}
			n := len(inj.reauth.workflows)
			inj.reauth.mu.Unlock()
			if n != 1 || spent || capsHeld(inj.reauth) || entryBearer(inj.byHost[adoHost]) != "Bearer "+adoToken || len(h.fake.Requests()) != 0 {
				t.Fatalf("workflows=%d onceTaken=%v standing=%v entry=%q upstream=%d, want 1 false false old 0",
					n, spent, capsHeld(inj.reauth), entryBearer(inj.byHost[adoHost]), len(h.fake.Requests()))
			}
		})
	}
}

// publishInjector is an injector holding one empty entry, for the publication-order tests.
func publishInjector(t *testing.T) (*injector, *injEntry) {
	t.Helper()
	i := &injector{byHost: map[string]*injEntry{}, maskKey: uuid.New(), reauth: newReauthCoordinator()}
	t.Cleanup(func() { procRegistry.Evict(i.maskKey) })
	e := &injEntry{}
	i.byHost[hostKey("dev.azure.test")] = e
	return i, e
}

func resolvedBearer() types.ResolvedInjection {
	return types.ResolvedInjection{Header: "Authorization", Value: "Bearer " + uuid.NewString()}
}

func granted() bool { return true }

// Completion order (i): a newer-epoch answer publishes, then the older one completes. The older is refused,
// its claim never runs, and the entry keeps the newer value.
func TestADOHold_AnOlderCompletionNeverOverwritesANewerPublication(t *testing.T) {
	i, e := publishInjector(t)
	older, newer := resolvedBearer(), resolvedBearer()
	askedAt := i.reauth.epochNow()
	i.reauth.endStanding() // the edit
	if !i.publishResolved("dev.azure.test", i.reauth.epochNow(), newer, granted) {
		t.Fatal("the answer to the newer ask was refused")
	}
	claimed := false
	if i.publishResolved("dev.azure.test", askedAt, older, func() bool { claimed = true; return true }) || claimed {
		t.Fatalf("the older completion was honoured (claimed=%v)", claimed)
	}
	if got := entryBearer(e); got != newer.Value {
		t.Fatalf("the entry holds %q, want the newer %q", got, newer.Value)
	}
}

// Completion order (ii): the older completion is waiting on the entry's reMu when the edit lands; it is
// refused when it gets the lock and the entry is unchanged.
func TestADOHold_AnOlderCompletionWaitingOnTheEntryIsRefusedByTheEdit(t *testing.T) {
	i, e := publishInjector(t)
	older := resolvedBearer()
	claimed := false
	e.reMu.Lock()
	got := make(chan bool, 1)
	go func() {
		got <- i.publishResolved("dev.azure.test", 0, older, func() bool { claimed = true; return true })
	}()
	deadline := time.Now().Add(5 * time.Second)
	// The value is masked just before the lock is taken, so a masked value means the completion is at it.
	for strings.Contains(string(procRegistry.Masker(i.maskKey).Mask([]byte("x "+older.Value+" y"))), older.Value) {
		if time.Now().After(deadline) {
			e.reMu.Unlock()
			t.Fatal("the completion never reached the entry's lock")
		}
		runtime.Gosched()
	}
	i.reauth.endStanding() // the edit lands while the completion waits
	e.reMu.Unlock()
	select {
	case ok := <-got:
		if ok || claimed {
			t.Fatalf("the older completion was honoured (ok=%v claimed=%v)", ok, claimed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the completion never finished")
	}
	if got := entryBearer(e); got != "" {
		t.Fatalf("the entry holds %q, want it unchanged", got)
	}
}

// The other order: the decision is under the edit's lock, so an edit that arrives during it waits, follows
// the whole decision, and then ends the standing capability the decision granted.
func TestADOHold_AnEditWaitsForTheDecisionAlreadyUnderWay(t *testing.T) {
	i, e := publishInjector(t)
	first := resolvedBearer()
	entered, release, result := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	go func() {
		result <- i.publishResolved("dev.azure.test", 0, first, func() bool {
			i.reauth.addStandingLocked(adoscope.CapWorkWrite)
			close(entered)
			<-release
			return true
		})
	}()
	<-entered
	if i.reauth.mu.TryLock() {
		i.reauth.mu.Unlock()
		t.Fatal("the edit's lock was free during the decision")
	}
	edited := make(chan struct{})
	go func() { i.reauth.endStanding(); close(edited) }()
	close(release)
	if !<-result {
		t.Fatal("a decision taken before the edit was refused")
	}
	<-edited
	if got := entryBearer(e); got != first.Value {
		t.Fatalf("the entry holds %q, want the decided publication %q", got, first.Value)
	}
	if capsHeld(i.reauth) || i.reauth.epochNow() != 1 {
		t.Fatalf("standing=%v epoch=%d, want the edit to have ended the standing capability", capsHeld(i.reauth), i.reauth.epochNow())
	}
	if i.publishResolved("dev.azure.test", 0, resolvedBearer(), granted) {
		t.Fatal("a publication under the old epoch was honoured after the edit")
	}
}

// Admission: an ask that carries an old epoch admits nothing and counts nothing; a finished workflow of an
// older epoch, named again at the current epoch, is a fresh counted workflow; the same epoch still joins.
func TestCapabilityHold_AdmissionIsBoundToTheAskingEpoch(t *testing.T) {
	c := newReauthCoordinator()
	id := uuid.New()
	wf, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, 0)
	if !ok || !fresh || wf.epoch != 0 {
		t.Fatalf("first admit: fresh=%v ok=%v epoch=%d", fresh, ok, wf.epoch)
	}
	wf.resolved = types.ResolvedInjection{Header: "Authorization", Value: "x"}
	close(wf.done) // finished with a credential: sticky within its epoch
	if same, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, 0); !ok || fresh || same != wf {
		t.Fatalf("same epoch: fresh=%v ok=%v same=%v, want the finished workflow", fresh, ok, same == wf)
	}
	c.endStanding()
	if _, _, ok := c.admitCapability(context.Background(), uuid.New(), url.Values{}, 0); ok || c.capCounted != 1 {
		t.Fatalf("a stale ask was admitted or counted (ok=%v capCounted=%d)", ok, c.capCounted)
	}
	again, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, c.epochNow())
	if !ok || !fresh || again == wf || again.epoch != 1 || c.capCounted != 2 {
		t.Fatalf("older workflow named at the new epoch: fresh=%v ok=%v epoch=%d capCounted=%d", fresh, ok, again.epoch, c.capCounted)
	}
}

// stagedRefresh is an injector whose one entry has run out and whose control plane answers each resolve from a
// script: the Nth resolve signals started[N], waits for release[N], then answers script[N].
type stagedRefresh struct {
	inj     *injector
	entry   *injEntry
	started chan int
	release []chan struct{}
	script  []func(w http.ResponseWriter)
}

func newStagedRefresh(t *testing.T, script ...func(w http.ResponseWriter)) *stagedRefresh {
	t.Helper()
	fastPolls(t, 5*time.Millisecond)
	s := &stagedRefresh{started: make(chan int, len(script)), script: script}
	for range script {
		s.release = append(s.release, make(chan struct{}))
	}
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		i := n
		n++
		mu.Unlock()
		s.started <- i
		<-s.release[i]
		s.script[i](w)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { // runs before srv.Close: a failed test must not leave a staged resolve blocked
		for _, ch := range s.release {
			func() { defer func() { _ = recover() }(); close(ch) }()
		}
	})
	tok := &tokenSource{}
	tok.Set("run-token")
	s.entry = &injEntry{
		grantID: uuid.New(),
		header:  injectedHeader{name: "Authorization", value: "Bearer expired"},
		// The lease ran out an hour ago and the credential's own stated expiry with it: it re-resolves.
		expiresAt: time.Now().Add(-time.Hour).UnixMilli(),
	}
	s.inj = &injector{
		byHost: map[string]*injEntry{hostKey("dev.azure.test"): s.entry}, maskKey: uuid.New(),
		reauth: newReauthCoordinator(), approvals: &fakeApprovalReader{steps: steps(types.ApprovalApproved)},
		base: srv.URL, token: tok, client: srv.Client(),
	}
	t.Cleanup(func() { procRegistry.Evict(s.inj.maskKey); s.inj.reauth.stop() })
	return s
}

func answerWith(r types.ResolvedInjection) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(r) }
}

func answerReauthPending(id uuid.UUID) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusLocked)
		_ = json.NewEncoder(w).Encode(map[string]string{"state": "reauth_pending", "approval_id": id.String()})
	}
}

// resolved is what one resolve answered.
type resolved struct {
	h   injectedHeader
	err error
}

// resolveAsync runs the injector's resolve for the entry on ctx and delivers its answer.
func (s *stagedRefresh) resolveAsync(ctx context.Context) <-chan resolved {
	out := make(chan resolved, 1)
	go func() {
		h, _, err := s.inj.resolveCtx(ctx, "dev.azure.test")
		out <- resolved{h, err}
	}()
	return out
}

func awaitResolved(t *testing.T, ch <-chan resolved) resolved {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the resolve did not finish")
		return resolved{}
	}
}

// awaitHeader is awaitResolved for an answer that must be a header.
func awaitHeader(t *testing.T, ch <-chan resolved) injectedHeader {
	t.Helper()
	r := awaitResolved(t, ch)
	if r.err != nil {
		t.Fatalf("resolve: %v", r.err)
	}
	return r.h
}

// waitStarted waits for the control plane to receive the next staged resolve.
func (s *stagedRefresh) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-s.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the control plane never received the expected resolve")
	}
}

// A refresh opened before the edit and answered after a post-edit capability publication: the newer
// credential stays on the entry, the flight ends, and the request is served the newer credential.
func TestADOHold_ADelayedRefreshNeverReplacesALaterCapabilityPublication(t *testing.T) {
	older, newer := resolvedBearer(), resolvedBearer()
	s := newStagedRefresh(t, answerWith(older))
	got := s.resolveAsync(context.Background())
	s.waitStarted(t) // the refresh is out, with the entry's lock free
	s.inj.reauth.endStanding()
	if !s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted) {
		t.Fatal("the post-edit publication was refused")
	}
	close(s.release[0])
	if h := awaitHeader(t, got); h.value != newer.Value {
		t.Fatalf("the request was served %q, want the newer %q", h.value, newer.Value)
	}
	s.entry.reMu.Lock()
	value, flight := s.entry.header.value, s.entry.refreshing
	s.entry.reMu.Unlock()
	if value != newer.Value || flight != nil {
		t.Fatalf("entry holds %q flight open=%v, want the newer value and the flight ended", value, flight != nil)
	}
}

// The same for a sign-in hold: the owner's sign-in completes after a later capability publication.
func TestADOHold_ADelayedSignInNeverReplacesALaterCapabilityPublication(t *testing.T) {
	older, newer := resolvedBearer(), resolvedBearer()
	s := newStagedRefresh(t, answerReauthPending(uuid.New()), answerWith(older))
	got := s.resolveAsync(context.Background())
	s.waitStarted(t) // the 423 is answered once released
	close(s.release[0])
	s.waitStarted(t) // the hold's own re-resolve is out
	s.inj.reauth.endStanding()
	if !s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted) {
		t.Fatal("the post-edit publication was refused")
	}
	close(s.release[1])
	if h := awaitHeader(t, got); h.value != newer.Value {
		t.Fatalf("the request was served %q, want the newer %q", h.value, newer.Value)
	}
	s.entry.reMu.Lock()
	value, hold := s.entry.header.value, s.entry.reauth
	s.entry.reMu.Unlock()
	if value != newer.Value || hold != nil {
		t.Fatalf("entry holds %q, hold open=%v, want the newer value and the hold cleared", value, hold != nil)
	}
}

// With no publication in between, a refresh and a sign-in hold install as ever.
func TestADOHold_AnOrdinaryRefreshAndSignInStillInstall(t *testing.T) {
	refreshed, signedIn := resolvedBearer(), resolvedBearer()
	s := newStagedRefresh(t, answerWith(refreshed), answerReauthPending(uuid.New()), answerWith(signedIn))
	got := s.resolveAsync(context.Background())
	s.waitStarted(t)
	close(s.release[0])
	if h := awaitHeader(t, got); h.value != refreshed.Value {
		t.Fatalf("refresh served %q, want %q", h.value, refreshed.Value)
	}
	s.entry.reMu.Lock()
	s.entry.expiresAt = time.Now().Add(-time.Hour).UnixMilli() // it runs out again
	s.entry.reMu.Unlock()
	got = s.resolveAsync(context.Background())
	s.waitStarted(t)
	close(s.release[1])
	s.waitStarted(t)
	close(s.release[2])
	if h := awaitHeader(t, got); h.value != signedIn.Value {
		t.Fatalf("sign-in served %q, want %q", h.value, signedIn.Value)
	}
	if v := entryBearer(s.entry); v != signedIn.Value {
		t.Fatalf("entry holds %q, want %q", v, signedIn.Value)
	}
}

// A refresh refused (403) after a later capability publication: the entry keeps the newer header, and THIS
// caller still gets the refusal rather than the cached header.
func TestADOHold_ADelayedRefusalKeepsTheCacheButRefusesItsCaller(t *testing.T) {
	newer := resolvedBearer()
	s := newStagedRefresh(t, func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) })
	got := s.resolveAsync(context.Background())
	s.waitStarted(t)
	s.inj.reauth.endStanding()
	s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted)
	close(s.release[0])
	r := awaitResolved(t, got)
	var se injectionStatusError
	if !errors.As(r.err, &se) || se.status != http.StatusForbidden || r.h.value != "" {
		t.Fatalf("answer = %q, %v, want the 403 refusal and no header", r.h.value, r.err)
	}
	if v := entryBearer(s.entry); v != newer.Value {
		t.Fatalf("entry holds %q, want the newer %q kept", v, newer.Value)
	}
}

// A caller that hangs up while an older ask is out gets its cancellation, and the newer publication stays.
func TestADOHold_ADelayedCancelledAskKeepsTheCacheAndEndsItsCaller(t *testing.T) {
	newer := resolvedBearer()
	s := newStagedRefresh(t, answerWith(resolvedBearer()))
	ctx, cancel := context.WithCancel(context.Background())
	got := s.resolveAsync(ctx)
	s.waitStarted(t)
	s.inj.reauth.endStanding()
	s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted)
	cancel()
	r := awaitResolved(t, got)
	close(s.release[0])
	if !errors.Is(r.err, context.Canceled) || r.h.value != "" {
		t.Fatalf("answer = %q, %v, want the caller's cancellation and no header", r.h.value, r.err)
	}
	if v := entryBearer(s.entry); v != newer.Value {
		t.Fatalf("entry holds %q, want the newer %q kept", v, newer.Value)
	}
}

// A superseded success whose newer credential was refused (dropStale) meanwhile does not answer with the
// emptied entry or the older credential: it asks again and serves the fresh answer.
func TestADOHold_ASupersededSuccessNeverAnswersAnInvalidatedEntry(t *testing.T) {
	older, fresh := resolvedBearer(), resolvedBearer()
	newer := resolvedBearer()
	newer.JTI = "newer-jti"
	s := newStagedRefresh(t, answerWith(older), answerWith(fresh))
	got := s.resolveAsync(context.Background())
	s.waitStarted(t)
	s.inj.reauth.endStanding()
	s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted)
	s.inj.dropStale("dev.azure.test", newer.JTI) // Azure DevOps refused the published credential
	close(s.release[0])
	s.waitStarted(t) // the answer was not served: the entry is asked again
	close(s.release[1])
	if h := awaitHeader(t, got); h.value != fresh.Value {
		t.Fatalf("served %q, want the fresh %q (never the older %q or an empty header)", h.value, fresh.Value, older.Value)
	}
	if v := entryBearer(s.entry); v != fresh.Value {
		t.Fatalf("entry holds %q, want %q", v, fresh.Value)
	}
}

// A caller joins an outstanding sign-in hold after a publication and an invalidation: the hold's older
// credential is never installed, and the joiner asks afresh instead of waiting on it.
func TestADOHold_AJoinAfterAPublicationAndInvalidationNeverInstallsTheObsoleteHold(t *testing.T) {
	obsolete, fresh := resolvedBearer(), resolvedBearer()
	newer := resolvedBearer()
	newer.JTI = "newer-jti"
	s := newStagedRefresh(t, answerReauthPending(uuid.New()), answerWith(obsolete), answerWith(fresh))
	owner := s.resolveAsync(context.Background())
	s.waitStarted(t)
	close(s.release[0])
	s.waitStarted(t) // the hold's own re-resolve is outstanding
	s.inj.reauth.endStanding()
	s.inj.publishResolved("dev.azure.test", s.inj.reauth.epochNow(), newer, granted)
	s.inj.dropStale("dev.azure.test", newer.JTI)
	joiner := s.resolveAsync(context.Background())
	s.waitStarted(t) // the joiner asked for itself, not on the old hold
	close(s.release[2])
	if h := awaitHeader(t, joiner); h.value != fresh.Value {
		t.Fatalf("joiner served %q, want the fresh %q", h.value, fresh.Value)
	}
	close(s.release[1]) // the old hold ends last, and its credential is discarded
	if h := awaitHeader(t, owner); h.value != fresh.Value {
		t.Fatalf("the hold's owner served %q, want the entry's fresh %q", h.value, fresh.Value)
	}
	if v := entryBearer(s.entry); v != fresh.Value {
		t.Fatalf("entry holds %q, want %q; the obsolete %q must never be installed", v, fresh.Value, obsolete.Value)
	}
}

// The coordinator does not hand a superseded workflow of the same entry to a later hold.
func TestCapabilityHold_AReauthWorkflowIsNotReusedAcrossAPublication(t *testing.T) {
	c := newReauthCoordinator()
	e := &injEntry{}
	id := uuid.New()
	wf, fresh, _ := c.admitFor(id, time.Second, e, 0)
	if again, fresh, _ := c.admitFor(id, time.Second, e, 0); fresh || again != wf {
		t.Fatal("the same generation did not join its workflow")
	}
	if next, fresh, ok := c.admitFor(id, time.Second, e, 1); !ok || !fresh || next == wf || next.seq != 1 {
		t.Fatalf("a later generation reused the superseded workflow (fresh=%v ok=%v)", fresh, ok)
	}
	_ = fresh
}

// A hold's result is bound to the generation its workflow opened at, whatever generation the caller noted:
// it is discarded once a publication has landed, and when the entry's credential is then unusable the caller is
// told to resolve again instead of being handed an empty header.
func TestADOHold_AHoldResultIsBoundToItsWorkflowsGeneration(t *testing.T) {
	obsolete, newer := resolvedBearer(), resolvedBearer()
	newer.JTI = "newer-jti"
	i, e := publishInjector(t)
	wf := &reauthWorkflow{owner: e, seq: 0}
	i.publishResolved("dev.azure.test", 0, newer, granted) // pubSeq 1
	if h, ok := i.installHeader(e, wf, obsolete, 1); !ok || h.value != newer.Value || entryBearer(e) != newer.Value {
		t.Fatalf("installHeader = %q, %v; entry %q, want the newer credential kept and served", h.value, ok, entryBearer(e))
	}
	i.dropStale("dev.azure.test", newer.JTI)
	if h, ok := i.installHeader(e, wf, obsolete, 1); ok || h.value != "" || entryBearer(e) != "" {
		t.Fatalf("installHeader = %q, %v; entry %q, want nothing installed and not ok", h.value, ok, entryBearer(e))
	}
}
