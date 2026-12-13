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
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// seedApproval writes a row straight into the fake store's map, bypassing
// Request — these tests are about handleInternalExpireApproval's own
// ownership/kind gating, not the raise path.
func seedApproval(h *harness, runID uuid.UUID, kind types.ApprovalKind) uuid.UUID {
	id := uuid.New()
	h.approvals.byID[id] = types.ApprovalRequest{
		ID: id, RunID: runID, Kind: kind, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(`{}`),
	}
	return id
}

// TestHandleInternalExpireApproval_OwnToolCallExpires is #811's fix: the gate
// closing its OWN tool_call approval succeeds and actually moves the row.
func TestHandleInternalExpireApproval_OwnToolCallExpires(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalToolCall)
	tok := h.mintRunToken(t, runID)

	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := decodeState(t, w.Body.Bytes()); got != types.ApprovalExpired {
		t.Fatalf("answered state = %s, want EXPIRED", got)
	}
	calls := h.approvals.expiredCalls()
	if len(calls) != 1 || calls[0] != id {
		t.Fatalf("expiredCalls = %v, want exactly [%s]", calls, id)
	}
}

// TestHandleInternalExpireApproval_ForeignRunIs404 proves a run cannot expire
// another run's approval — the same existence-hiding 404 handleInternalGetApproval
// gives a cross-run read, never a 403 that would confirm the row exists.
func TestHandleInternalExpireApproval_ForeignRunIs404(t *testing.T) {
	h := newHarness(t)
	owner := uuid.New()
	id := seedApproval(h, owner, types.ApprovalToolCall)
	tok := h.mintRunToken(t, uuid.New()) // a DIFFERENT run's token

	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if calls := h.approvals.expiredCalls(); len(calls) != 0 {
		t.Fatalf("expiredCalls = %v, want none — a foreign run's approval must never move", calls)
	}
}

// TestHandleInternalExpireApproval_NonToolCallIs404 restricts this route to
// the one kind wardyn-toolgate ever raises (handleBrokerCreateApproval):
// an egress_domain approval of the SAME run is still refused.
func TestHandleInternalExpireApproval_NonToolCallIs404(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalEgressDomain)
	tok := h.mintRunToken(t, runID)

	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if calls := h.approvals.expiredCalls(); len(calls) != 0 {
		t.Fatalf("expiredCalls = %v, want none — a non-tool_call approval must never move via this route", calls)
	}
}

// TestHandleInternalExpireApproval_AlreadyDecidedIsIdempotent proves the CAS
// race with a human decision (or the periodic sweep) that beat the gate to it
// answers success, not an error — the row must not move, and no second
// approval.expire row (see approval.ExpireOne) should surprise the human who
// already decided it.
func TestHandleInternalExpireApproval_AlreadyDecidedIsIdempotent(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalToolCall)
	ap := h.approvals.byID[id]
	ap.State = types.ApprovalApproved
	h.approvals.byID[id] = ap
	tok := h.mintRunToken(t, runID)

	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (idempotent no-op); body=%s", w.Code, w.Body.String())
	}
	if got := h.approvals.byID[id].State; got != types.ApprovalApproved {
		t.Fatalf("state = %s, want APPROVED left untouched", got)
	}
	// The answer carries the row's FINAL state, so a gate whose expire lost the
	// race to a human approval honours that approval instead of denying a call
	// the console now shows as APPROVED.
	if got := decodeState(t, w.Body.Bytes()); got != types.ApprovalApproved {
		t.Fatalf("answered state = %s, want APPROVED", got)
	}
}

// TestHandleInternalExpireApproval_ControlPlaneEscalationIs404 pins that a
// tool_call row the CONTROL PLANE raised (an Azure DevOps capability
// escalation: grant_id set, which the sandbox route cannot do) is not the
// sandbox's to withdraw — only rows the toolgate itself raised are.
func TestHandleInternalExpireApproval_ControlPlaneEscalationIs404(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalToolCall)
	grantID := uuid.New()
	ap := h.approvals.byID[id]
	ap.GrantID = &grantID
	ap.RequestedScope = json.RawMessage(`{"lane":"` + adoApprovalLane + `","grant_id":"` + grantID.String() + `"}`)
	h.approvals.byID[id] = ap
	tok := h.mintRunToken(t, runID)

	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if calls := h.approvals.expiredCalls(); len(calls) != 0 {
		t.Fatalf("expiredCalls = %v, want none — a control-plane escalation must never move via this route", calls)
	}
}

func decodeState(t *testing.T, body []byte) types.ApprovalState {
	t.Helper()
	var ap types.ApprovalRequest
	if err := json.Unmarshal(body, &ap); err != nil {
		t.Fatalf("decode answer: %v; body=%s", err, body)
	}
	return ap.State
}

// TestInternalApprovalAnswersOmitTheDecider pins #2434: the sandbox's poll and expire answers carry
// only what the sidecar and wardyn-toolgate read, never the approver's principal or the note they typed.
func TestInternalApprovalAnswersOmitTheDecider(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalToolCall)
	ap := h.approvals.byID[id]
	ap.State, ap.DecidedBy, ap.Reason, ap.MintedJTI = types.ApprovalApproved, "approver@example.com", "typed by the approver", "jti-1"
	h.approvals.byID[id] = ap
	tok := h.mintRunToken(t, runID)

	allowed := map[string]bool{"id": true, "kind": true, "state": true, "decision_scope": true,
		"decision_expires_at": true, "expires_at": true, "held": true, "held_until": true, "handed_back_at": true}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"get":    do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, ""),
		"expire": do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, ""),
	} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s: code = %d; body=%s", name, w.Code, w.Body.String())
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &keys); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		for k := range keys {
			if !allowed[k] {
				t.Errorf("%s: the sandbox's answer carries %q: %s", name, k, w.Body.String())
			}
		}
		if got := decodeState(t, w.Body.Bytes()); got != types.ApprovalApproved {
			t.Errorf("%s: state = %s, want APPROVED", name, got)
		}
	}
}

// TestInternalApprovalTellsTheSandboxAboutAHandBack: `wardyn needs-you` (cmd/wardyn-toolgate/needs_you.go,
// takeoverRow) returns only on APPROVED with handed_back_at set, so the internal read the proxy relays
// verbatim carries it once a takeover is handed back, and never the holder or the decider.
func TestInternalApprovalTellsTheSandboxAboutAHandBack(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	id := seedApproval(h, runID, types.ApprovalHumanTakeover)
	tok := h.mintRunToken(t, runID)
	read := func(step string) (row struct {
		State        string     `json:"state"`
		HandedBackAt *time.Time `json:"handed_back_at"`
	}) {
		t.Helper()
		w := do(t, h.srv, http.MethodGet, "/api/v1/internal/approvals/"+id.String(), tok, "")
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &row) != nil {
			t.Fatalf("%s: GET = %d %s", step, w.Code, w.Body.String())
		}
		for _, secret := range []string{"holder@example.com", "takeover_holder", "decided_by"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Errorf("%s: the sandbox's answer carries %q: %s", step, secret, w.Body.String())
			}
		}
		return row
	}
	if row := read("pending"); row.State != "PENDING" || row.HandedBackAt != nil {
		t.Errorf("pending = %+v, want PENDING with no handed_back_at", row)
	}
	decided := time.Now().UTC().Add(-time.Minute)
	ap := h.approvals.byID[id]
	ap.State, ap.DecidedBy, ap.DecidedAt, ap.TakeoverHolder = types.ApprovalApproved, "holder@example.com", &decided, "holder@example.com"
	h.approvals.byID[id] = ap
	if row := read("held"); row.State != "APPROVED" || row.HandedBackAt != nil {
		t.Errorf("held = %+v, want APPROVED with no handed_back_at (the command keeps waiting)", row)
	}
	back := time.Now().UTC().Truncate(time.Second)
	ap.HandedBackAt = &back
	h.approvals.byID[id] = ap
	if row := read("handed back"); row.State != "APPROVED" || row.HandedBackAt == nil || !row.HandedBackAt.Equal(back) {
		t.Errorf("handed back = %+v, want APPROVED with handed_back_at %s (the command returns)", row, back)
	}
}

// TestApprovalPolicyServable_NoGate: a service without the policy gate cannot name the caller's subject, so a
// stamped row of a non-exempt kind is answered the retryable 503 on the poll and the expire, with no row state and
// the row left as it was; an exempt kind and a row raised before stamps existed are served as before.
func TestApprovalPolicyServable_NoGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    types.ApprovalKind
		stamped bool
		want    int
	}{
		{"stamped tool call", types.ApprovalToolCall, true, http.StatusServiceUnavailable},
		{"unstamped tool call", types.ApprovalToolCall, false, http.StatusOK},
		{"stamped take over is exempt", types.ApprovalHumanTakeover, true, http.StatusOK},
	} {
		for _, op := range []struct{ name, method, suffix string }{{"poll", http.MethodGet, ""}, {"expire", http.MethodPost, "/expire"}} {
			t.Run(tc.name+" "+op.name, func(t *testing.T) {
				h := newHarness(t) // its approval service has no policy gate
				runID := uuid.New()
				tok := h.mintRunToken(t, runID)
				id := uuid.New()
				ap := types.ApprovalRequest{ID: id, RunID: runID, Kind: tc.kind, State: types.ApprovalPending,
					RequestedScope: json.RawMessage(`{}`), RequestedAt: time.Now().UTC()}
				if tc.stamped {
					ap.PolicyGeneration, ap.PolicyDigest = 1, "d1"
				}
				h.approvals.byID[id] = ap
				w := do(t, h.srv, op.method, "/api/v1/internal/approvals/"+id.String()+op.suffix, tok, "")
				if w.Code != tc.want {
					t.Fatalf("%s: %d %s; want %d", op.name, w.Code, w.Body.String(), tc.want)
				}
				if tc.want == http.StatusServiceUnavailable {
					if policyStampReason(t, w) != reasonApprovalPolicyUnknown || strings.Contains(w.Body.String(), `"state"`) {
						t.Errorf("refusal = %s, want %s with no row state", w.Body.String(), reasonApprovalPolicyUnknown)
					}
					if got := h.approvals.byID[id].State; got != types.ApprovalPending || len(h.approvals.expiredCalls()) != 0 {
						t.Errorf("row state %s, expire calls %d; want the row untouched", got, len(h.approvals.expiredCalls()))
					}
				}
			})
		}
	}
}

// TestHandleInternalExpireApproval_PolicyGate: the expire door runs the poll's gate and subject steps before the
// row moves and again before its state is answered. A caller the poll would not serve, such as a proxy outgoing
// after a revive, gets the poll's answer and no row state, so a row approved under the older generation is never
// answered APPROVED to it; a current caller is answered as before.
func TestHandleInternalExpireApproval_PolicyGate(t *testing.T) {
	current := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	unknown := fmt.Errorf("store: %w", types.ErrApprovalPolicyUnknown)
	for _, tc := range []struct {
		name       string
		kind       types.ApprovalKind
		state      types.ApprovalState
		caller     types.ApprovalPolicyStamp
		gateErr    error
		failSecond bool // the gate passes before the expire and fails after it (a revive in between)
		wantCode   int
		wantState  types.ApprovalState // the answered state on 200, else the row's state after the call
		wantStamps int32
		wantMoved  int
	}{
		{name: "approved under the older generation, caller fails the gate", kind: types.ApprovalToolCall, state: types.ApprovalApproved,
			gateErr: unknown, wantCode: 503, wantState: types.ApprovalApproved, wantStamps: 1},
		{name: "pending, caller fails the gate: left to the sweep", kind: types.ApprovalToolCall, state: types.ApprovalPending,
			gateErr: unknown, wantCode: 503, wantState: types.ApprovalPending, wantStamps: 1},
		{name: "the gate's other errors are 500", kind: types.ApprovalToolCall, state: types.ApprovalApproved,
			gateErr: errors.New("database down"), wantCode: 500, wantState: types.ApprovalApproved, wantStamps: 1},
		{name: "another subject's row is not found", kind: types.ApprovalToolCall, state: types.ApprovalApproved,
			caller: types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "files"}, wantCode: 404, wantState: types.ApprovalApproved, wantStamps: 1},
		{name: "the gate fails between the expire and the answer", kind: types.ApprovalToolCall, state: types.ApprovalPending,
			caller: current, failSecond: true, wantCode: 503, wantState: types.ApprovalExpired, wantStamps: 2, wantMoved: 1},
		{name: "a current caller's approved row is honoured", kind: types.ApprovalToolCall, state: types.ApprovalApproved,
			caller: current, wantCode: 200, wantState: types.ApprovalApproved, wantStamps: 2},
		{name: "a current caller's pending row expires", kind: types.ApprovalToolCall, state: types.ApprovalPending,
			caller: current, wantCode: 200, wantState: types.ApprovalExpired, wantStamps: 2, wantMoved: 1},
		{name: "a take over is exempt from the gate", kind: types.ApprovalHumanTakeover, state: types.ApprovalPending,
			gateErr: unknown, wantCode: 200, wantState: types.ApprovalExpired, wantMoved: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, svc := policyStampHarness(t)
			runID := uuid.New()
			tok := h.mintRunToken(t, runID)
			id := uuid.New()
			h.approvals.byID[id] = types.ApprovalRequest{ID: id, RunID: runID, Kind: tc.kind, State: tc.state,
				RequestedScope: json.RawMessage(`{}`), RequestedAt: time.Now().UTC(), PolicyGeneration: 1, PolicyDigest: "d1"}
			svc.stamp = func(context.Context, uuid.UUID, types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
				if tc.failSecond && svc.stampCalls.Load() > 1 {
					return types.ApprovalPolicyStamp{}, unknown
				}
				return tc.caller, tc.gateErr
			}
			w := do(t, h.srv, http.MethodPost, "/api/v1/internal/approvals/"+id.String()+"/expire", tok, "")
			if w.Code != tc.wantCode {
				t.Fatalf("expire: %d %s; want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			switch tc.wantCode {
			case http.StatusOK:
				if got := decodeState(t, w.Body.Bytes()); got != tc.wantState {
					t.Fatalf("answered state = %s, want %s", got, tc.wantState)
				}
			default:
				if strings.Contains(w.Body.String(), `"state"`) || strings.Contains(w.Body.String(), string(types.ApprovalApproved)) {
					t.Fatalf("a refused expire carries row state: %s", w.Body.String())
				}
				if got := h.approvals.byID[id].State; got != tc.wantState {
					t.Fatalf("row state after the refusal = %s, want %s", got, tc.wantState)
				}
			}
			if tc.wantCode == http.StatusServiceUnavailable && policyStampReason(t, w) != reasonApprovalPolicyUnknown {
				t.Errorf("503 reason = %q, want %s", policyStampReason(t, w), reasonApprovalPolicyUnknown)
			}
			if n := svc.stampCalls.Load(); n != tc.wantStamps {
				t.Errorf("gate reads = %d, want %d", n, tc.wantStamps)
			}
			if n := len(h.approvals.expiredCalls()); n != tc.wantMoved {
				t.Errorf("rows moved = %d, want %d", n, tc.wantMoved)
			}
		})
	}
}
