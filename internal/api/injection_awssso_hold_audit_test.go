// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// secretReadFailures counts the secret.read failure rows naming reason.
func (r *reauthRecorder) secretReadFailures(reason string) int {
	n := 0
	for _, ev := range r.events() {
		var d map[string]any
		if ev.Action == "secret.read" && ev.Outcome == "failure" && json.Unmarshal(ev.Data, &d) == nil && d["reason"] == reason {
			n++
		}
	}
	return n
}

// Every refusal the AWS sign-in hold answers leaves exactly one secret.read
// failure row naming its reason, like the Azure DevOps hold's refusals do.
func TestResolveAWSSSOInjection_HoldRefusalsLeaveOneFailureRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		drive  func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder
		code   int
		reason string
	}{
		{"approvals unreadable", func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder {
			f.st.approvals.listErr = errors.New("approvals store unavailable")
			return f.resolve(t)
		}, http.StatusServiceUnavailable, reasonApprovalsUnreadable},
		{"raise failed", func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder {
			f.st.approvals.requestErr = errors.New("approvals store unavailable")
			return f.resolve(t)
		}, http.StatusServiceUnavailable, reasonRaiseFailed},
		{"sign-in closed", func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder {
			if w := f.resolve(t); w.Code != http.StatusLocked {
				t.Fatalf("first resolve = %d, want 423", w.Code)
			}
			if _, err := f.srv.cfg.Approvals.CancelForRun(context.Background(), f.runID, "run_killed"); err != nil {
				t.Fatal(err)
			}
			return f.resolve(t)
		}, http.StatusForbidden, reasonSigninClosed},
		{"holds exhausted", func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder {
			for i := 0; i < maxReauthHolds; i++ {
				if w := f.resolve(t); w.Code != http.StatusLocked {
					t.Fatalf("workflow %d = %d, want 423", i, w.Code)
				}
				ap := onlyPendingReauthRow(t, f.srv)
				if _, err := f.srv.cfg.Approvals.Decide(context.Background(), ap.ID, types.ActorHuman,
					types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "alice@example.com"}); err != nil {
					t.Fatal(err)
				}
			}
			return f.resolve(t)
		}, http.StatusForbidden, reasonSigninHoldsExhausted},
		{"scope changed after the raise", func(t *testing.T, f *reauthFixture) *httptest.ResponseRecorder {
			f.srv.cfg.Approvals = raiseHook{endRecorder{f.st.approvals, map[uuid.UUID][2]string{}}, func() {
				p := reauthProvider()
				p.Bedrock.Region = "us-west-2"
				f.st.site = reauthProviderSite(p)
			}}
			return f.resolve(t)
		}, http.StatusForbidden, reasonScopeChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReauthFixture(t, nil)
			f.putBlob(t, "alice@example.com", deadSSOBlob())
			w := tc.drive(t, f)
			if w.Code != tc.code {
				t.Fatalf("resolve = %d %s, want %d", w.Code, w.Body.String(), tc.code)
			}
			if n := f.audit.secretReadFailures(tc.reason); n != 1 {
				t.Errorf("secret.read failure rows naming %s = %d, want 1", tc.reason, n)
			}
		})
	}
}
