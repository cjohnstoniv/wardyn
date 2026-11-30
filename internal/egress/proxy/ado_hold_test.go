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
	if _, _, ok := coord.admitCapability(context.Background(), uuid.New(), url.Values{}, 0, uuid.Nil); !ok {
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
	wf, fresh, ok := coord.admitCapability(context.Background(), id, url.Values{}, 0, uuid.Nil)
	if !fresh || !ok {
		t.Fatal("first admit")
	}
	expire(wf)
	again, fresh, ok := coord.admitCapability(context.Background(), id, url.Values{}, 0, uuid.Nil)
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
	wf, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, 0, uuid.Nil)
	if !ok || !fresh || wf.epoch != 0 {
		t.Fatalf("first admit: fresh=%v ok=%v epoch=%d", fresh, ok, wf.epoch)
	}
	wf.resolved = types.ResolvedInjection{Header: "Authorization", Value: "x"}
	close(wf.done) // finished with a credential: sticky within its epoch
	if same, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, 0, uuid.Nil); !ok || fresh || same != wf {
		t.Fatalf("same epoch: fresh=%v ok=%v same=%v, want the finished workflow", fresh, ok, same == wf)
	}
	c.endStanding()
	if _, _, ok := c.admitCapability(context.Background(), uuid.New(), url.Values{}, 0, uuid.Nil); ok || c.capCounted != 1 {
		t.Fatalf("a stale ask was admitted or counted (ok=%v capCounted=%d)", ok, c.capCounted)
	}
	again, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, c.epochNow(), uuid.Nil)
	if !ok || !fresh || again == wf || again.epoch != 1 || c.capCounted != 2 {
		t.Fatalf("older workflow named at the new epoch: fresh=%v ok=%v epoch=%d capCounted=%d", fresh, ok, again.epoch, c.capCounted)
	}
}

// stagedRefresh is an injector whose one entry has run out and whose control plane answers each resolve from a
// script: the Nth resolve signals started[N], waits for release[N], then answers script[N]. A nil step answers
// from byGrant, by the grant that asked; asked records that grant for every resolve, in order.
type stagedRefresh struct {
	inj     *injector
	entry   *injEntry
	started chan int
	release []chan struct{}
	script  []func(w http.ResponseWriter)
	byGrant map[uuid.UUID]func(w http.ResponseWriter)
	mu      sync.Mutex
	asked   []uuid.UUID
}

func newStagedRefresh(t *testing.T, script ...func(w http.ResponseWriter)) *stagedRefresh {
	t.Helper()
	fastPolls(t, 5*time.Millisecond)
	s := &stagedRefresh{started: make(chan int, len(script)), script: script}
	for range script {
		s.release = append(s.release, make(chan struct{}))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant := uuid.MustParse(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		s.mu.Lock()
		i := len(s.asked)
		s.asked = append(s.asked, grant)
		answer := s.byGrant[grant]
		s.mu.Unlock()
		s.started <- i
		<-s.release[i]
		if s.script[i] != nil {
			answer = s.script[i]
		}
		answer(w)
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

// addEntry adds a second run-out entry for host, with its own grant, answered by its own credential when a
// script step is nil.
func (s *stagedRefresh) addEntry(host string, own types.ResolvedInjection) *injEntry {
	e := &injEntry{grantID: uuid.New(), header: injectedHeader{name: "Authorization", value: "Bearer expired"},
		expiresAt: time.Now().Add(-time.Hour).UnixMilli()}
	s.inj.mu.Lock()
	s.inj.byHost[hostKey(host)] = e
	s.inj.mu.Unlock()
	s.answerFor(e.grantID, own)
	return e
}

// answerFor answers grant's resolves with own where a script step is nil.
func (s *stagedRefresh) answerFor(grant uuid.UUID, own types.ResolvedInjection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byGrant == nil {
		s.byGrant = map[uuid.UUID]func(w http.ResponseWriter){}
	}
	s.byGrant[grant] = answerWith(own)
}

// askedBy counts the resolves grant made.
func (s *stagedRefresh) askedBy(grant uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, g := range s.asked {
		if g == grant {
			n++
		}
	}
	return n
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
	return s.resolveHostAsync(ctx, "dev.azure.test")
}

// resolveHostAsync is resolveAsync for host's entry.
func (s *stagedRefresh) resolveHostAsync(ctx context.Context, host string) <-chan resolved {
	out := make(chan resolved, 1)
	go func() {
		h, _, err := s.inj.resolveCtx(ctx, host)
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

// gatedSignIn is a sign-in approval that stays pending until open is closed, then answers state. polled closes
// at the first read: the hold's workflow is running.
type gatedSignIn struct {
	open, polled chan struct{}
	once         sync.Once
	state        types.ApprovalState
}

func newGatedSignIn(state types.ApprovalState) *gatedSignIn {
	return &gatedSignIn{open: make(chan struct{}), polled: make(chan struct{}), state: state}
}

func (g *gatedSignIn) readApproval(context.Context, uuid.UUID) (types.ApprovalState, int, error) {
	g.once.Do(func() { close(g.polled) })
	select {
	case <-g.open:
		return g.state, http.StatusOK, nil
	default:
		return types.ApprovalPending, http.StatusOK, nil
	}
}

func (g *gatedSignIn) waitPolled(t *testing.T) {
	t.Helper()
	select {
	case <-g.polled:
	case <-time.After(10 * time.Second):
		t.Fatal("the sign-in hold never polled its approval")
	}
}

// untilTrue yields until cond holds, failing after 10 s.
func untilTrue(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// holdOf is the sign-in hold e has joined, and e's counter when it joined.
func holdOf(e *injEntry) (*reauthWorkflow, uint64) {
	e.reMu.Lock()
	defer e.reMu.Unlock()
	return e.reauth, e.reauthSeq
}

// publishThenRefuse publishes a newer credential onto host's entry, which Azure DevOps then refuses: the entry's
// counter has moved and it needs a refresh.
func (s *stagedRefresh) publishThenRefuse(t *testing.T, host string) {
	t.Helper()
	newer := resolvedBearer()
	newer.JTI = uuid.NewString()
	if !s.inj.publishResolved(host, s.inj.reauth.epochNow(), newer, granted) {
		t.Fatal("the publication was refused")
	}
	s.inj.dropStale(host, newer.JTI)
}

// A caller arriving at a pending sign-in hold after a publication and an invalidation asks afresh instead of
// waiting on a person, and the hold's owner, once approved, is served the entry's credential with no further ask.
func TestADOHold_AJoinAfterAPublicationAndInvalidationAsksAfresh(t *testing.T) {
	fresh := resolvedBearer()
	s := newStagedRefresh(t, answerReauthPending(uuid.New()), answerWith(fresh))
	gate := newGatedSignIn(types.ApprovalApproved)
	s.inj.approvals = gate
	close(s.release[0])
	owner := s.resolveAsync(context.Background())
	s.waitStarted(t)
	gate.waitPolled(t) // the hold is open and pending
	s.publishThenRefuse(t, "dev.azure.test")
	joiner := s.resolveAsync(context.Background())
	s.waitStarted(t) // the joiner asked for itself while the hold is still pending
	close(s.release[1])
	if h := awaitHeader(t, joiner); h.value != fresh.Value {
		t.Fatalf("joiner served %q, want the fresh %q", h.value, fresh.Value)
	}
	close(gate.open)
	if h := awaitHeader(t, owner); h.value != fresh.Value {
		t.Fatalf("the hold's owner served %q, want the entry's fresh %q", h.value, fresh.Value)
	}
	if n := s.askedBy(s.entry.grantID); n != 2 {
		t.Fatalf("the entry was resolved %d times, want 2 (the 423 and the joiner's own ask)", n)
	}
}

// One sign-in approval stands behind two host entries of one owner and provider (the control plane joins them).
// A opens the hold; B, after a newer publication of its own that has since needed a refresh, joins it, and so
// does a second caller on B. Approved, each entry resolves its own grant: B never holds A's credential, whether
// or not the two entries' counters are numerically equal.
func TestADOHold_ASignInSharedByTwoHostsResolvesEachEntrysOwnCredential(t *testing.T) {
	const hostB = "vssps.dev.azure.test"
	for _, tc := range []struct {
		name       string
		publishOnA bool
	}{{"distinct counters", false}, {"equal counters", true}} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			s := newStagedRefresh(t, answerReauthPending(id), answerReauthPending(id), nil, nil)
			for _, ch := range s.release {
				close(ch)
			}
			gate := newGatedSignIn(types.ApprovalApproved)
			s.inj.approvals = gate
			credA, credB := resolvedBearer(), resolvedBearer()
			s.answerFor(s.entry.grantID, credA)
			b := s.addEntry(hostB, credB)
			if tc.publishOnA {
				s.publishThenRefuse(t, "dev.azure.test")
			}
			a := s.resolveAsync(context.Background())
			s.waitStarted(t)
			gate.waitPolled(t) // A's 423 opened the hold
			s.publishThenRefuse(t, hostB)
			b1 := s.resolveHostAsync(context.Background(), hostB)
			s.waitStarted(t) // B's 423 names the same approval
			untilTrue(t, "B joins A's hold", func() bool {
				wa, _ := holdOf(s.entry)
				wb, seqB := holdOf(b)
				return wb != nil && wb == wa && seqB == 1
			})
			if _, seqA := holdOf(s.entry); tc.publishOnA != (seqA == 1) {
				t.Fatalf("A joined at counter %d, want the case's", seqA)
			}
			b2 := s.resolveHostAsync(context.Background(), hostB)
			close(gate.open)
			if h := awaitHeader(t, a); h.value != credA.Value {
				t.Fatalf("A served %q, want its own %q", h.value, credA.Value)
			}
			for n, ch := range []<-chan resolved{b1, b2} {
				if h := awaitHeader(t, ch); h.value != credB.Value {
					t.Fatalf("B caller %d served %q, want B's own %q (A's is %q)", n+1, h.value, credB.Value, credA.Value)
				}
			}
			if va, vb := entryBearer(s.entry), entryBearer(b); va != credA.Value || vb != credB.Value {
				t.Fatalf("entries hold A=%q B=%q, want each its own", va, vb)
			}
			if na, nb := s.askedBy(s.entry.grantID), s.askedBy(b.grantID); na != 2 || nb != 2 {
				t.Fatalf("resolves A=%d B=%d, want 2 each (the 423 and one own resolve after the sign-in)", na, nb)
			}
			s.inj.reauth.mu.Lock()
			counted := s.inj.reauth.counted
			s.inj.reauth.mu.Unlock()
			if counted != 1 {
				t.Fatalf("counted holds = %d, want the one shared approval", counted)
			}
		})
	}
}

// An approval already counted stays the one hold at the cap after its entry's counter moved: the next ask naming
// it joins, with no new slot and the original deadline, and its two observers report its expiry exactly once.
// The test holds the sign-in wait (no goroutine runs it) until both asks have joined, then ends it itself.
func TestADOHold_ARepeatedSignInAtTheCapKeepsItsSlotDeadlineAndOneReport(t *testing.T) {
	id := uuid.New()
	s := newStagedRefresh(t, answerReauthPending(id), answerReauthPending(id))
	for _, ch := range s.release {
		close(ch)
	}
	c := s.inj.reauth
	wf, _, _ := c.admit(id, time.Hour) // counted, and held open by the test
	deadline := wf.deadline
	first := s.resolveAsync(context.Background())
	s.waitStarted(t)
	untilTrue(t, "the first ask joins the hold", func() bool { w, seq := holdOf(s.entry); return w == wf && seq == 0 })
	for n := 1; n < maxReauthHolds; n++ { // the held sign-in has the first slot
		if _, fresh, ok := c.admit(uuid.New(), time.Second); !ok || !fresh {
			t.Fatalf("prefill admission %d: fresh=%v ok=%v; want a fresh counted hold", n, fresh, ok)
		}
	}
	s.publishThenRefuse(t, "dev.azure.test")
	second := s.resolveAsync(context.Background())
	s.waitStarted(t) // its 423 names the counted approval
	untilTrue(t, "the second ask joins the hold", func() bool { w, seq := holdOf(s.entry); return w == wf && seq == 1 })
	c.mu.Lock()
	counted, same := c.counted, c.workflows[id] == wf
	c.mu.Unlock()
	if counted != maxReauthHolds || !same || !wf.deadline.Equal(deadline) {
		t.Fatalf("counted=%d same workflow=%v deadline moved=%v, want no new slot, the same hold and its deadline",
			counted, same, !wf.deadline.Equal(deadline))
	}
	wf.err = errReauthTimedOut // the hold's own expiry, as its goroutine would publish it
	close(wf.done)
	reports := 0
	for n, ch := range []<-chan resolved{first, second} {
		r := awaitResolved(t, ch)
		if !errors.Is(r.err, errReauthTimedOut) {
			t.Fatalf("observer %d: %v, want the hold's expiry", n+1, r.err)
		}
		if !errors.Is(r.err, errReauthTimedOutAgain) {
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("the expiry was reported %d times, want once", reports)
	}
}

// A sign-in approved but answered by a further 423 for the entry ends the caller with the resolve refusal
// rather than holding again on the same, already approved, sign-in.
func TestADOHold_AnApprovedSignInAskedAgainEndsRatherThanHoldsAgain(t *testing.T) {
	id := uuid.New()
	s := newStagedRefresh(t, answerReauthPending(id), answerReauthPending(id))
	for _, ch := range s.release {
		close(ch)
	}
	got := s.resolveAsync(context.Background())
	s.waitStarted(t)
	s.waitStarted(t)
	if r := awaitResolved(t, got); !errors.Is(r.err, reauthEndedResolve) || r.h.value != "" {
		t.Fatalf("answer = %q, %v, want the resolve refusal", r.h.value, r.err)
	}
	if n := s.askedBy(s.entry.grantID); n != 2 {
		t.Fatalf("the entry was resolved %d times, want 2", n)
	}
}

// mixedCP is a control plane answering each resolve by answer(grant, query), recording every ask once its answer
// is chosen.
type mixedCP struct {
	mu     sync.Mutex
	asks   []mixedAsk
	answer func(grant uuid.UUID, q url.Values) func(w http.ResponseWriter)
}

type mixedAsk struct {
	grant uuid.UUID
	q     url.Values
}

// capAsks counts the asks grant made for capability c, and those naming an approval.
func (cp *mixedCP) capAsks(grant uuid.UUID, c adoscope.Capability) (asks, naming int) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	for _, a := range cp.asks {
		if a.grant == grant && a.q.Get("capability") == string(c) {
			asks++
			if a.q.Get("approval") != "" {
				naming++
			}
		}
	}
	return asks, naming
}

// perIDApproval answers each approval id pending until let(id), then approved, counting each id's polls.
type perIDApproval struct {
	mu    sync.Mutex
	open  map[uuid.UUID]bool
	polls map[uuid.UUID]int
}

func (a *perIDApproval) let(id uuid.UUID) { a.mu.Lock(); a.open[id] = true; a.mu.Unlock() }

// polled is how many times id has been read.
func (a *perIDApproval) polled(id uuid.UUID) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.polls[id]
}

func (a *perIDApproval) readApproval(_ context.Context, id uuid.UUID) (types.ApprovalState, int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.polls[id]++
	if a.open[id] {
		return types.ApprovalApproved, http.StatusOK, nil
	}
	return types.ApprovalPending, http.StatusOK, nil
}

// mixedHarness is the REST harness's proxy with its injector pointed at a mixedCP and a perIDApproval, and a
// second host with its own grant. Both entries have run out.
func mixedHarness(t *testing.T, answer func(grant uuid.UUID, q url.Values) func(w http.ResponseWriter)) (
	*adoHarness, *mixedCP, *perIDApproval, *injEntry, *injEntry,
) {
	t.Helper()
	fastPolls(t, 5*time.Millisecond)
	h := newADOHarness(t, adoscope.CapCodeRead)
	cp := &mixedCP{answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant := uuid.MustParse(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		answer := cp.answer(grant, r.URL.Query()) // decided before the ask is counted: a test that saw it can rely on it
		cp.mu.Lock()
		cp.asks = append(cp.asks, mixedAsk{grant, r.URL.Query()})
		cp.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		answer(w)
	}))
	t.Cleanup(srv.Close)
	reader := &perIDApproval{open: map[uuid.UUID]bool{}, polls: map[uuid.UUID]int{}}
	inj := h.p.inject
	tok := &tokenSource{}
	tok.Set("run-token")
	inj.base, inj.token, inj.client = srv.URL, tok, srv.Client()
	inj.reauth, inj.approvals, inj.maskKey = newReauthCoordinator(), reader, uuid.New()
	t.Cleanup(func() { procRegistry.Evict(inj.maskKey); inj.reauth.stop() })
	a := inj.byHost[adoHost]
	a.header, a.expiresAt = injectedHeader{}, time.Now().Add(-time.Hour).UnixMilli()
	b := &injEntry{grantID: uuid.New(), expiresAt: time.Now().Add(-time.Hour).UnixMilli()}
	inj.mu.Lock()
	inj.byHost[hostKey(mixedHostB)] = b
	inj.mu.Unlock()
	return h, cp, reader, a, b
}

const mixedHostB = "vssps.dev.azure.com"

// capAnswer answers a resolve with value and the capabilities caps.
func capAnswer(value string, caps ...string) func(w http.ResponseWriter) {
	return answerWith(types.ResolvedInjection{Header: "Authorization", Value: value, Capabilities: caps})
}

func escalationPending(id uuid.UUID) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusLocked)
		_ = json.NewEncoder(w).Encode(map[string]string{"state": capabilityPendingState, "approval_id": id.String()})
	}
}

type decided struct {
	ok      bool
	refusal string
}

// askCapability runs the capability arm for host and capability c and delivers its decision.
func askCapability(h *adoHarness, host string, c adoscope.Capability) <-chan decided {
	return askCapabilityAt(context.Background(), h, host, c, "/acme/proj/_apis/wit/workitems/1")
}

// askCapabilityAt is askCapability on ctx, for the request path.
func askCapabilityAt(ctx context.Context, h *adoHarness, host string, c adoscope.Capability, path string) <-chan decided {
	out := make(chan decided, 1)
	go func() {
		ok, refusal := h.p.awaitADOCapability(ctx, host, adoscope.Verdict{Capability: c},
			adoAsk{method: http.MethodPatch, path: path}, "fallback")
		out <- decided{ok, refusal}
	}()
	return out
}

func awaitDecided(t *testing.T, ch <-chan decided) decided {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("the capability ask did not finish")
		return decided{}
	}
}

// workflowFor is the coordinator's workflow under id, if any.
func workflowFor(inj *injector, id uuid.UUID) *reauthWorkflow {
	inj.reauth.mu.Lock()
	defer inj.reauth.mu.Unlock()
	return inj.reauth.workflows[id]
}

// An ordinary sign-in opens the shared approval; a capability request that is answered the same sign-in joins
// only its wait. Approved, the request asks again for its own capability, and only that answer decides it:
// one naming the capability goes through as standing, one that does not is refused, never a `once` pass.
func TestADOHold_ACapabilityRequestJoiningAnOrdinarySignInAsksForItsOwnCapability(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grant bool
	}{{"answered with the capability", true}, {"answered without it", false}} {
		t.Run(tc.name, func(t *testing.T) {
			signIn := uuid.New()
			signedIn := make(chan struct{})
			var once sync.Once
			cred := "Bearer " + uuid.NewString()
			h, cp, reader, a, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
				select {
				case <-signedIn:
				default:
					return answerReauthPending(signIn)
				}
				if q.Get("capability") != "" && tc.grant {
					return capAnswer(cred, "code_read", q.Get("capability"))
				}
				return capAnswer(cred, "code_read")
			})
			ordinary := make(chan resolved, 1)
			go func() {
				hdr, _, err := h.p.inject.resolveCtx(context.Background(), adoHost)
				ordinary <- resolved{hdr, err}
			}()
			untilTrue(t, "the ordinary sign-in opens its hold", func() bool { w, _ := holdOf(a); return w != nil })
			wf := workflowFor(h.p.inject, signIn)
			got := askCapability(h, adoHost, adoscope.CapWorkWrite)
			untilTrue(t, "the capability request asks", func() bool { n, _ := cp.capAsks(a.grantID, adoscope.CapWorkWrite); return n == 1 })
			select {
			case d := <-got:
				t.Fatalf("the capability request decided %+v before the sign-in was approved", d)
			default:
			}
			once.Do(func() { close(signedIn) })
			reader.let(signIn)
			d := awaitDecided(t, got)
			if d.ok != tc.grant || (!tc.grant && d.refusal != "fallback") {
				t.Fatalf("decision = %+v, want ok=%v from its own capability answer", d, tc.grant)
			}
			if r := awaitResolved(t, ordinary); r.err != nil || r.h.value != cred {
				t.Fatalf("ordinary caller: %q, %v", r.h.value, r.err)
			}
			if n, _ := cp.capAsks(a.grantID, adoscope.CapWorkWrite); n != 2 {
				t.Fatalf("capability asks = %d, want 2 (the 423 and its own ask after the sign-in)", n)
			}
			if workflowFor(h.p.inject, signIn) != wf || wf.onceTaken.Load() {
				t.Fatal("the shared sign-in wait was replaced, or its empty result was taken as a once")
			}
		})
	}
}

// One sign-in or consent approval answered first to a capability request on host A, then to one on host B
// with another grant and capability: both share its one wait, and each then asks for its own capability with
// its own grant. Neither publishes the other's credential or claims the other's decision.
func TestADOHold_TwoGrantsSharingASignInEachPublishTheirOwnCapability(t *testing.T) {
	signIn := uuid.New()
	var mu sync.Mutex
	approved := false
	credA, credB := "Bearer A-"+uuid.NewString(), "Bearer B-"+uuid.NewString()
	var grantA uuid.UUID
	h, cp, reader, a, b := mixedHarness(t, func(grant uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		if !approved {
			return answerReauthPending(signIn)
		}
		if grant == grantA {
			return capAnswer(credA, "code_read", q.Get("capability"))
		}
		return capAnswer(credB, "code_read", q.Get("capability"))
	})
	grantA = a.grantID
	gotA := askCapability(h, adoHost, adoscope.CapWorkWrite)
	untilTrue(t, "A opens the shared wait", func() bool { return workflowFor(h.p.inject, signIn) != nil })
	wf := workflowFor(h.p.inject, signIn)
	gotB := askCapability(h, mixedHostB, adoscope.CapCodeWrite)
	untilTrue(t, "B asks", func() bool { n, _ := cp.capAsks(b.grantID, adoscope.CapCodeWrite); return n == 1 })
	mu.Lock()
	approved = true
	mu.Unlock()
	reader.let(signIn)
	if d := awaitDecided(t, gotA); !d.ok {
		t.Fatalf("A refused: %s", d.refusal)
	}
	if d := awaitDecided(t, gotB); !d.ok {
		t.Fatalf("B refused: %s", d.refusal)
	}
	if va, vb := entryBearer(a), entryBearer(b); va != credA || vb != credB {
		t.Fatalf("entries hold A=%q B=%q, want each its own grant's credential", va, vb)
	}
	if !h.p.inject.reauth.holds(adoscope.CapWorkWrite) || !h.p.inject.reauth.holds(adoscope.CapCodeWrite) {
		t.Fatal("each request's own capability is not standing")
	}
	if workflowFor(h.p.inject, signIn) != wf || wf.query != nil {
		t.Fatal("the sign-in wait was not one shared wait")
	}
	h.p.inject.reauth.mu.Lock()
	counted, waits, capCounted := h.p.inject.reauth.counted, h.p.inject.reauth.waitCounted, h.p.inject.reauth.capCounted
	h.p.inject.reauth.mu.Unlock()
	if counted != 0 || waits != 1 || capCounted != 0 {
		t.Fatalf("counted=%d waitCounted=%d capCounted=%d, want one shared capability wait and no escalation hold",
			counted, waits, capCounted)
	}
	for _, c := range []struct {
		grant uuid.UUID
		cap   adoscope.Capability
	}{{a.grantID, adoscope.CapWorkWrite}, {b.grantID, adoscope.CapCodeWrite}} {
		if n, _ := cp.capAsks(c.grant, c.cap); n != 2 {
			t.Fatalf("grant %s asked %d times for %s, want 2", c.grant, n, c.cap)
		}
	}
}

// An escalation whose re-resolve, once approved, answers a consent 423: the escalation hold joins that
// consent's one shared wait (an ordinary sign-in on the other host waits on the same workflow), and then asks
// again for its own capability, naming the escalation; its once is claimed on that answer.
func TestADOHold_AnEscalationAnsweredAConsentWaitsOnTheSharedWaitThenAsksItsOwn(t *testing.T) {
	esc, consent := uuid.New(), uuid.New()
	var mu sync.Mutex
	consented := false
	cred := "Bearer " + uuid.NewString()
	h, cp, reader, a, b := mixedHarness(t, func(grant uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q.Get("capability") == "": // the other host's ordinary resolve
			if !consented {
				return answerReauthPending(consent)
			}
			return capAnswer("Bearer other")
		case q.Get("approval") == "":
			return escalationPending(esc)
		case !consented:
			return answerReauthPending(consent)
		}
		return capAnswer(cred, "code_read")
	})
	_ = a
	reader.let(esc)
	got := askCapability(h, adoHost, adoscope.CapWorkWrite)
	untilTrue(t, "the escalation hold joins the consent's shared wait", func() bool {
		w := workflowFor(h.p.inject, consent)
		return w != nil && w.query == nil
	})
	shared := workflowFor(h.p.inject, consent)
	ordinary := make(chan resolved, 1)
	go func() {
		hdr, _, err := h.p.inject.resolveCtx(context.Background(), mixedHostB)
		ordinary <- resolved{hdr, err}
	}()
	untilTrue(t, "the other host joins the same wait", func() bool { w, _ := holdOf(b); return w == shared })
	mu.Lock()
	consented = true
	mu.Unlock()
	reader.let(consent)
	if d := awaitDecided(t, got); !d.ok {
		t.Fatalf("refused: %s", d.refusal)
	}
	if r := awaitResolved(t, ordinary); r.err != nil || r.h.value != "Bearer other" {
		t.Fatalf("other host: %q, %v", r.h.value, r.err)
	}
	if asks, naming := cp.capAsks(a.grantID, adoscope.CapWorkWrite); asks != 3 || naming != 2 {
		t.Fatalf("capability asks = %d (%d naming the escalation), want the 423 and two re-resolves naming it", asks, naming)
	}
	ew := workflowFor(h.p.inject, esc)
	if ew == nil || !ew.onceTaken.Load() || entryBearer(a) != cred {
		t.Fatal("the escalation's once was not claimed on its own answer")
	}
	h.p.inject.reauth.mu.Lock()
	counted, waits, capCounted := h.p.inject.reauth.counted, h.p.inject.reauth.waitCounted, h.p.inject.reauth.capCounted
	h.p.inject.reauth.mu.Unlock()
	if counted != 0 || waits != 1 || capCounted != 1 {
		t.Fatalf("counted=%d waitCounted=%d capCounted=%d, want one shared consent wait and one escalation",
			counted, waits, capCounted)
	}
}

// A sign-in approved for a capability request that the control plane still answers with the same sign-in ends
// the request rather than waiting on it round and round.
func TestADOHold_AnApprovedSignInStillAskedForEndsTheCapabilityRequest(t *testing.T) {
	signIn := uuid.New()
	h, cp, reader, a, _ := mixedHarness(t, func(uuid.UUID, url.Values) func(w http.ResponseWriter) {
		return answerReauthPending(signIn)
	})
	reader.let(signIn)
	if d := awaitDecided(t, askCapability(h, adoHost, adoscope.CapWorkWrite)); d.ok || d.refusal != adoHoldEndedRefusal {
		t.Fatalf("decision = %+v, want the ended refusal", d)
	}
	if n, _ := cp.capAsks(a.grantID, adoscope.CapWorkWrite); n != 2 {
		t.Fatalf("capability asks = %d, want 2", n)
	}
}

// An escalation id that names a workflow of the other kind (a sign-in wait already open under it) is only
// waited on: the request then asks for its own capability, naming the approval, and an answer without the
// capability is refused rather than taken as the escalation's once.
func TestADOHold_AnEscalationNamingASignInWaitOnlyWaitsOnIt(t *testing.T) {
	id := uuid.New()
	var mu sync.Mutex
	approved := false
	h, cp, reader, a, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case !approved && q.Get("capability") == "":
			return answerReauthPending(id)
		case !approved:
			return escalationPending(id)
		}
		return capAnswer("Bearer "+uuid.NewString(), "code_read")
	})
	ordinary := make(chan resolved, 1)
	go func() {
		hdr, _, err := h.p.inject.resolveCtx(context.Background(), adoHost)
		ordinary <- resolved{hdr, err}
	}()
	untilTrue(t, "the sign-in opens its hold", func() bool { w, _ := holdOf(a); return w != nil })
	wf := workflowFor(h.p.inject, id)
	got := askCapability(h, adoHost, adoscope.CapWorkWrite)
	untilTrue(t, "the capability request asks", func() bool { n, _ := cp.capAsks(a.grantID, adoscope.CapWorkWrite); return n == 1 })
	mu.Lock()
	approved = true
	mu.Unlock()
	reader.let(id)
	if d := awaitDecided(t, got); d.ok {
		t.Fatal("an answer without the capability went through")
	}
	awaitResolved(t, ordinary)
	if asks, naming := cp.capAsks(a.grantID, adoscope.CapWorkWrite); asks != 2 || naming != 1 {
		t.Fatalf("capability asks = %d (%d naming the approval), want its own ask after the wait", asks, naming)
	}
	if workflowFor(h.p.inject, id) != wf || wf.query != nil || wf.onceTaken.Load() {
		t.Fatal("the sign-in wait was replaced or taken as an escalation")
	}
}

// Nothing is published or claimed on an answer that carries no credential, whatever the epoch.
func TestADOHold_AnEmptyAnswerIsNeverPublishedOrClaimed(t *testing.T) {
	i, e := publishInjector(t)
	claimed := false
	if i.publishResolved("dev.azure.test", 0, types.ResolvedInjection{Capabilities: []string{"work_write"}},
		func() bool { claimed = true; return true }) || claimed || e.pubSeq != 0 {
		t.Fatalf("an empty answer published or claimed (claimed=%v pubSeq=%d)", claimed, e.pubSeq)
	}
	h, _, _, _, _ := mixedHarness(t, nil)
	esc := &reauthWorkflow{}
	if ok, refusal := h.p.publishADOCapability(adoHost, 0, adoscope.Verdict{Capability: adoscope.CapWorkWrite},
		types.ResolvedInjection{}, esc, "fallback"); ok || refusal != adoHoldEndedRefusal || esc.onceTaken.Load() {
		t.Fatalf("an empty hold result decided ok=%v %q once=%v", ok, refusal, esc.onceTaken.Load())
	}
}

// A workflow of one kind is never replaced by, or reused as, the other kind under the same approval id: a
// finished sign-in wait stays the id's wait for a capability caller, which only waits on it.
func TestCapabilityHold_AWorkflowOfTheOtherKindIsNeverReplaced(t *testing.T) {
	c := newReauthCoordinator()
	id := uuid.New()
	wait, _, _ := c.admit(id, time.Second)
	wait.err = reauthEndedAnswered
	close(wait.done)
	if got, fresh, ok := c.admitCapability(context.Background(), id, url.Values{}, 0, uuid.New()); !ok || fresh || got != wait ||
		c.capCounted != 0 {
		t.Fatalf("a capability ask under a finished sign-in id: fresh=%v ok=%v same=%v capCounted=%d", fresh, ok, got == wait, c.capCounted)
	}
	esc := uuid.New()
	hold, _, _ := c.admitCapability(context.Background(), esc, url.Values{}, 0, uuid.New())
	hold.err = reauthEndedResolve
	close(hold.done)
	if got, fresh, ok := c.admitWait(esc, time.Second, 0); !ok || fresh || got != hold || c.counted != 1 {
		t.Fatalf("a wait under a finished escalation id: fresh=%v ok=%v same=%v counted=%d", fresh, ok, got == hold, c.counted)
	}
}

// A caller that writes no timeout report leaves a wait at its own bound without claiming the wait's one report.
func TestCredHold_AWaitOnlyCallerLeavesAtItsBoundAndKeepsNoReport(t *testing.T) {
	wf := &reauthWorkflow{done: make(chan struct{})}
	got := make(chan error, 2)
	for range 2 {
		go func() { _, err := wf.waitOnly(context.Background(), 10*time.Millisecond); got <- err }()
	}
	for range 2 {
		select {
		case err := <-got:
			if !errors.Is(err, errReauthTimedOutAgain) {
				t.Fatalf("err = %v, want an expiry that is not reported", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the caller did not leave at its own bound")
		}
	}
	if wf.reported.Load() || wf.finished() {
		t.Fatalf("reported=%v finished=%v; want the report unclaimed and the wait left running", wf.reported.Load(), wf.finished())
	}
}

// An escalation whose re-resolve still answers the same, already approved, consent ends rather than waiting on
// it round and round.
func TestADOHold_AnEscalationStillAskedForAnApprovedConsentEnds(t *testing.T) {
	esc, consent := uuid.New(), uuid.New()
	h, cp, reader, a, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		if q.Get("approval") == "" {
			return escalationPending(esc)
		}
		return answerReauthPending(consent)
	})
	reader.let(esc)
	reader.let(consent)
	if d := awaitDecided(t, askCapability(h, adoHost, adoscope.CapWorkWrite)); d.ok || d.refusal != adoHoldEndedRefusal {
		t.Fatalf("decision = %+v, want the ended refusal", d)
	}
	if asks, naming := cp.capAsks(a.grantID, adoscope.CapWorkWrite); asks != 3 || naming != 2 {
		t.Fatalf("capability asks = %d (%d naming the escalation), want the 423 and two re-resolves", asks, naming)
	}
}

// fillHolds admits workflows of one kind until its budget is spent.
func fillHolds(t *testing.T, c *reauthCoordinator, capWait bool) {
	t.Helper()
	for n := 0; n < maxReauthHolds+maxCapabilityWaits; n++ {
		if capWait {
			c.admitWait(uuid.New(), time.Second, c.epochNow())
		} else {
			c.admit(uuid.New(), time.Second)
		}
	}
}

// The capability arm's sign-in and consent waits and the ordinary sign-ins have separate budgets, as the
// control plane counts them: one admitted after the other is used up still waits, and is not refused.
func TestADOHold_CapabilityWaitsAndSignInsSpendSeparateBudgets(t *testing.T) {
	t.Run("a consent after the sign-ins are used up", func(t *testing.T) {
		consent := uuid.New()
		var mu sync.Mutex
		approved := false
		h, _, reader, _, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
			mu.Lock()
			defer mu.Unlock()
			if !approved {
				return answerReauthPending(consent)
			}
			return capAnswer("Bearer "+uuid.NewString(), "code_read", q.Get("capability"))
		})
		c := h.p.inject.reauth
		fillHolds(t, c, false)
		got := askCapability(h, adoHost, adoscope.CapWorkWrite)
		untilTrue(t, "the consent wait opens", func() bool { return workflowFor(h.p.inject, consent) != nil })
		mu.Lock()
		approved = true
		mu.Unlock()
		reader.let(consent)
		if d := awaitDecided(t, got); !d.ok {
			t.Fatalf("refused: %s", d.refusal)
		}
		c.mu.Lock()
		counted, waits := c.counted, c.waitCounted
		c.mu.Unlock()
		if counted != maxReauthHolds || waits != 1 {
			t.Fatalf("counted=%d waitCounted=%d, want the sign-ins untouched and one capability wait", counted, waits)
		}
	})
	t.Run("a sign-in after the capability waits are used up", func(t *testing.T) {
		signIn := uuid.New()
		var mu sync.Mutex
		approved := false
		cred := "Bearer " + uuid.NewString()
		h, _, reader, a, _ := mixedHarness(t, func(uuid.UUID, url.Values) func(w http.ResponseWriter) {
			mu.Lock()
			defer mu.Unlock()
			if !approved {
				return answerReauthPending(signIn)
			}
			return capAnswer(cred)
		})
		c := h.p.inject.reauth
		fillHolds(t, c, true)
		got := make(chan resolved, 1)
		go func() { hdr, _, err := h.p.inject.resolveCtx(context.Background(), adoHost); got <- resolved{hdr, err} }()
		untilTrue(t, "the sign-in opens its hold", func() bool { w, _ := holdOf(a); return w != nil })
		mu.Lock()
		approved = true
		mu.Unlock()
		reader.let(signIn)
		if r := awaitResolved(t, got); r.err != nil || r.h.value != cred {
			t.Fatalf("sign-in: %q, %v", r.h.value, r.err)
		}
	})
}

// A capability request that leaves a shared sign-in at its own shorter bound claims none of the wait's one
// timeout report: when the sign-in then expires, its ordinary caller writes that report. The test holds the
// sign-in wait (no goroutine runs it) and ends it itself, after the capability request has left.
func TestADOHold_ACapabilityRequestLeavingEarlyKeepsTheSignInsTimeoutReport(t *testing.T) {
	signIn := uuid.New()
	h, _, _, a, _ := mixedHarness(t, func(uuid.UUID, url.Values) func(w http.ResponseWriter) {
		return answerReauthPending(signIn)
	})
	wf, _, _ := h.p.inject.reauth.admit(signIn, time.Hour)
	ordinary := make(chan resolved, 1)
	go func() {
		hdr, _, err := h.p.inject.resolveCtx(context.Background(), adoHost)
		ordinary <- resolved{hdr, err}
	}()
	untilTrue(t, "the ordinary caller joins the sign-in", func() bool { w, _ := holdOf(a); return w == wf })
	short := context.WithValue(context.Background(), holdBudgetKey{}, &holdBudget{ceiling: 30 * time.Millisecond})
	if d := awaitDecided(t, askCapabilityAt(short, h, adoHost, adoscope.CapWorkWrite, "/x")); d.ok || d.refusal != adoHoldTimedOutRefusal {
		t.Fatalf("capability request: %+v, want its own expiry", d)
	}
	if wf.reported.Load() {
		t.Fatal("the capability request claimed the sign-in's timeout report")
	}
	wf.err = errReauthTimedOut // the sign-in's own expiry, as its goroutine would publish it
	close(wf.done)
	r := awaitResolved(t, ordinary)
	if !errors.Is(r.err, errReauthTimedOut) || errors.Is(r.err, errReauthTimedOutAgain) {
		t.Fatalf("ordinary caller: %v, want the one reportable expiry", r.err)
	}
}

// nearlySpent is an ask that has already waited on a sign-in and has a moment of its budget left.
func nearlySpent(signIn uuid.UUID) *adoWait {
	return &adoWait{waited: map[uuid.UUID]bool{signIn: true}, end: time.Now().Add(30 * time.Millisecond)}
}

// One capability ask's budget covers every hold in it: an escalation that follows a sign-in which used most of
// it is left when the ask's budget ends, not after a fresh one, while the escalation hold keeps its own
// lifetime for anyone else. The escalation is never approved, and its lifetime outlasts the test.
func TestADOHold_AnEscalationAfterASignInKeepsTheAsksOneBudget(t *testing.T) {
	shortBudget(t, "10m")
	esc := uuid.New()
	h, _, _, a, _ := mixedHarness(t, func(uuid.UUID, url.Values) func(w http.ResponseWriter) {
		return escalationPending(esc)
	})
	w := nearlySpent(uuid.New())
	got := make(chan decided, 1)
	go func() {
		ok, refusal := h.p.holdADOEscalation(context.Background(), adoHost, a.grantID, h.p.inject.reauth.epochNow(),
			adoscope.Verdict{Capability: adoscope.CapWorkWrite}, url.Values{"capability": {"work_write"}}, esc, w, "fallback")
		got <- decided{ok, refusal}
	}()
	d := awaitDecided(t, got)
	ew := workflowFor(h.p.inject, esc)
	if d.ok || d.refusal != adoHoldTimedOutRefusal || ew == nil || ew.finished() || !ew.deadline.After(w.end.Add(time.Minute)) {
		t.Fatalf("decision %+v; want the ask's own expiry, with the escalation hold live on its own lifetime", d)
	}
}

// A wait the capability arm opens late in its ask gets a sign-in's own lifetime from its admission, not the
// ask's remainder: an ordinary caller that joins it outlasts the capability request and is answered when it
// is approved.
func TestADOHold_AWaitOpenedLateInAnAskKeepsItsOwnLifetime(t *testing.T) {
	shortBudget(t, "10m")
	consent := uuid.New()
	var mu sync.Mutex
	approved := false
	cred := "Bearer " + uuid.NewString()
	h, _, reader, _, b := mixedHarness(t, func(uuid.UUID, url.Values) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		if !approved {
			return answerReauthPending(consent)
		}
		return capAnswer(cred)
	})
	w := nearlySpent(uuid.New())
	before := time.Now()
	got := make(chan string, 1)
	go func() {
		got <- h.p.waitADOApproval(context.Background(), h.p.inject.reauth.epochNow(), consent, nil, w)
	}()
	untilTrue(t, "the consent wait opens", func() bool { return workflowFor(h.p.inject, consent) != nil })
	after := time.Now()
	wait := workflowFor(h.p.inject, consent)
	life := credentialReauthBudget()
	if wait.deadline.Before(before.Add(life)) || wait.deadline.After(after.Add(life)) {
		t.Fatalf("the consent wait ends %v after it opened, want its own %v", wait.deadline.Sub(before), life)
	}
	ordinary := make(chan resolved, 1)
	go func() {
		hdr, _, err := h.p.inject.resolveCtx(context.Background(), mixedHostB)
		ordinary <- resolved{hdr, err}
	}()
	untilTrue(t, "the other host joins the consent wait", func() bool { wb, _ := holdOf(b); return wb == wait })
	select {
	case refusal := <-got:
		if refusal != adoHoldTimedOutRefusal || wait.finished() {
			t.Fatalf("capability request: %q, wait finished=%v; want its own expiry, the wait live", refusal, wait.finished())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the capability request did not leave at its budget")
	}
	mu.Lock()
	approved = true
	mu.Unlock()
	reader.let(consent)
	if r := awaitResolved(t, ordinary); r.err != nil || r.h.value != cred {
		t.Fatalf("ordinary caller: %q, %v, want the credential after the approval", r.h.value, r.err)
	}
}

// A consent an escalation's re-resolve answers is opened with a sign-in's lifetime under the asking request's
// engine ceiling, from its own admission: not the longer configured sign-in budget, and not the escalation's
// remaining time.
func TestADOHold_AChainedConsentGetsTheEngineCappedSignInLifetime(t *testing.T) {
	shortBudget(t, "30m")
	esc, consent := uuid.New(), uuid.New()
	var mu sync.Mutex
	consented := false
	h, _, reader, _, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q.Get("approval") == "":
			return escalationPending(esc)
		case !consented:
			return answerReauthPending(consent)
		}
		return capAnswer("Bearer "+uuid.NewString(), "code_read")
	})
	ceiling := time.Minute
	ctx := context.WithValue(context.Background(), holdBudgetKey{}, &holdBudget{ceiling: ceiling})
	got := askCapabilityAt(ctx, h, adoHost, adoscope.CapWorkWrite, "/x")
	untilTrue(t, "the escalation hold opens", func() bool { return workflowFor(h.p.inject, esc) != nil })
	before := time.Now()
	reader.let(esc)
	untilTrue(t, "the consent wait opens", func() bool { return workflowFor(h.p.inject, consent) != nil })
	after := time.Now()
	child, parent := workflowFor(h.p.inject, consent), workflowFor(h.p.inject, esc)
	life := min(ceiling, credentialReauthBudget())
	if child.deadline.Before(before.Add(life)) || child.deadline.After(after.Add(life)) || !child.deadline.After(parent.deadline) {
		t.Fatalf("the consent wait ends %v after the escalation's approval (escalation %v), want its own %v",
			child.deadline.Sub(before), parent.deadline.Sub(before), life)
	}
	mu.Lock()
	consented = true
	mu.Unlock()
	reader.let(consent)
	if d := awaitDecided(t, got); !d.ok {
		t.Fatalf("refused: %s", d.refusal)
	}
}

// An ask whose original 423 named escalation A arrives after A was redeemed and replaced by B, with no hold
// slots left: it follows A's finished redirect to B's existing hold, A is resolved once, and B's once goes to
// exactly one of the two requests.
func TestADOHold_ADelayedAskNamingAReplacedEscalationFollowsItToTheReplacement(t *testing.T) {
	escA, escB := uuid.New(), uuid.New()
	release := make(chan struct{})
	h, cp, reader, _, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		switch {
		case q.Get("approval") == escB.String():
			return capAnswer("Bearer "+uuid.NewString(), "code_read")
		case q.Get("approval") == escA.String():
			return escalationPending(escB)
		case q.Get("path") == "/2":
			<-release // the second ask's original reply, naming A, is delayed
		}
		return escalationPending(escA)
	})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock) // registered after mixedHarness, so a failed watchdog frees the handler before the server closes
	c := h.p.inject.reauth
	for n := 0; n < maxCapabilityHolds-2; n++ { // A and B take the last two slots
		if _, fresh, ok := c.admitCapability(context.Background(), uuid.New(), url.Values{}, c.epochNow(), uuid.Nil); !ok || !fresh {
			t.Fatalf("prefill admission %d: fresh=%v ok=%v; want a fresh counted hold", n, fresh, ok)
		}
	}
	reader.let(escA)
	first := askCapabilityAt(context.Background(), h, adoHost, adoscope.CapWorkWrite, "/1")
	second := askCapabilityAt(context.Background(), h, adoHost, adoscope.CapWorkWrite, "/2")
	untilTrue(t, "B's hold opens", func() bool { return workflowFor(h.p.inject, escB) != nil })
	unblock()
	untilTrue(t, "the delayed ask is answered", func() bool {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		for _, ask := range cp.asks {
			if ask.q.Get("path") == "/2" {
				return true
			}
		}
		return false
	})
	reader.let(escB)
	oks, spent := 0, 0
	for _, ch := range []<-chan decided{first, second} {
		switch d := awaitDecided(t, ch); {
		case d.ok:
			oks++
		case d.refusal == adoHoldOnceSpentRefusal:
			spent++
		default:
			t.Fatalf("refused: %s", d.refusal)
		}
	}
	cp.mu.Lock()
	namingA := 0
	for _, ask := range cp.asks {
		if ask.q.Get("approval") == escA.String() {
			namingA++
		}
	}
	cp.mu.Unlock()
	c.mu.Lock()
	counted := c.capCounted
	c.mu.Unlock()
	if oks != 1 || spent != 1 || namingA != 1 || counted != maxCapabilityHolds {
		t.Fatalf("ok=%d once-spent=%d asks naming A=%d capCounted=%d, want B's once used once, A resolved once, no slot past the cap",
			oks, spent, namingA, counted)
	}
}

// An escalation A whose approved re-resolve names a new escalation B is redeemed as B, on B's one hold, which a
// second request already waiting on B shares: B's once goes to exactly one of them, and A is asked for once.
func TestADOHold_AReplacementEscalationIsRedeemedAsItself(t *testing.T) {
	escA, escB := uuid.New(), uuid.New()
	h, cp, reader, a, _ := mixedHarness(t, func(_ uuid.UUID, q url.Values) func(w http.ResponseWriter) {
		switch {
		case q.Get("approval") == escB.String():
			return capAnswer("Bearer "+uuid.NewString(), "code_read")
		case q.Get("approval") == escA.String(), q.Get("path") == "/2":
			return escalationPending(escB)
		}
		return escalationPending(escA)
	})
	reader.let(escA)
	first := askCapabilityAt(context.Background(), h, adoHost, adoscope.CapWorkWrite, "/1")
	untilTrue(t, "A is replaced by B", func() bool { w := workflowFor(h.p.inject, escA); return w != nil && w.finished() })
	second := askCapabilityAt(context.Background(), h, adoHost, adoscope.CapWorkWrite, "/2")
	untilTrue(t, "B's hold opens", func() bool { return workflowFor(h.p.inject, escB) != nil })
	reader.let(escB)
	oks, spent := 0, 0
	for _, ch := range []<-chan decided{first, second} {
		switch d := awaitDecided(t, ch); {
		case d.ok:
			oks++
		case d.refusal == adoHoldOnceSpentRefusal:
			spent++
		default:
			t.Fatalf("refused: %s", d.refusal)
		}
	}
	if oks != 1 || spent != 1 {
		t.Fatalf("ok=%d once-spent=%d, want B's once used exactly once", oks, spent)
	}
	cp.mu.Lock()
	namingA, namingB := 0, 0
	for _, ask := range cp.asks {
		switch ask.q.Get("approval") {
		case escA.String():
			namingA++
		case escB.String():
			namingB++
		}
	}
	cp.mu.Unlock()
	if namingA != 1 || namingB != 1 {
		t.Fatalf("asks naming A=%d B=%d, want A asked once and B redeemed once as itself", namingA, namingB)
	}
	if entryBearer(a) == "" {
		t.Fatal("B's credential was not published")
	}
}
