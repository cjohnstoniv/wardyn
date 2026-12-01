// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// closeStaleApprovals is the fake service with CloseStale: it answers closed, or err, and counts its calls.
type closeStaleApprovals struct {
	*fakeApprovals
	closed types.ApprovalRequest
	err    error
	calls  int
}

func (c *closeStaleApprovals) CloseStale(_ context.Context, id uuid.UUID, _ types.ActorType, _ string) (types.ApprovalRequest, error) {
	c.calls++
	if c.err != nil {
		return types.ApprovalRequest{}, c.err
	}
	return c.closed, nil
}

// TestCloseStaleRoute: POST .../close-stale closes through CloseStale and never decides; a row current again answers
// 409 approval_policy_current; a service without CloseStale answers the same and decides nothing; a decision_scope on
// it is refused before any close; and a deny stays a deny, never a close.
func TestCloseStaleRoute(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	st := &dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: types.RunRunning}
	fa := newFakeApprovals()
	fa.decideErr = errors.New("a close must not decide") // a Decide here answers 500
	apID := seedPendingApproval(t, fa, runID)
	closed := types.ApprovalRequest{ID: apID, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled,
		DecidedBy: "system", Reason: "policy_changed"}
	const body = `{"reason":"closed"}`
	path := "/api/v1/approvals/" + apID.String() + "/"
	server := func(svc ApprovalService) *Server {
		cfg := baseTestConfig(h, st)
		cfg.Approvals = svc
		cfg.Audit = &syncAudit{}
		return New(cfg)
	}

	closer := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(closer), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusOK || closer.calls != 1 {
		t.Fatalf("still stale: %d %s (%d closes); want 200 and one close", w.Code, w.Body.String(), closer.calls)
	}

	current := &closeStaleApprovals{fakeApprovals: fa, err: types.ErrApprovalPolicyCurrent}
	if w := do(t, server(current), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("current again: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	if w := do(t, server(fa), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("no CloseStale: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	for name, b := range map[string]string{
		"a scope":    `{"reason":"r","decision_scope":"once"}`,
		"a deadline": `{"reason":"r","decision_expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`,
	} {
		scoped := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
		if w := do(t, server(scoped), http.MethodPost, path+"close-stale", adminToken, b); w.Code != http.StatusBadRequest || scoped.calls != 0 {
			t.Errorf("close with %s: %d %s (%d closes); want 400 and no close", name, w.Code, w.Body.String(), scoped.calls)
		}
	}

	// Under the four-eyes rule the admin token's close is the break-glass a deny's is, and leaves its row.
	t.Setenv(envEgressSecondHuman, "1")
	audit := &syncAudit{}
	cfg := baseTestConfig(h, st)
	glass := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	cfg.Approvals, cfg.Audit = glass, audit
	if w := do(t, New(cfg), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusOK || glass.calls != 1 {
		t.Fatalf("admin-token close under four-eyes: %d %s (%d closes); want 200 and one close", w.Code, w.Body.String(), glass.calls)
	}
	bypass := 0
	audit.mu.Lock()
	for _, ev := range audit.events {
		if ev.Action == "approval.second_human.bypass" && ev.Outcome == "success" {
			bypass++
		}
	}
	audit.mu.Unlock()
	if bypass != 1 {
		t.Errorf("bypass rows = %d, want 1", bypass)
	}
	t.Setenv(envEgressSecondHuman, "")

	deny := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(deny), http.MethodPost, path+"deny", adminToken, `{"reason":"r","close_stale":true}`); w.Code != http.StatusInternalServerError || deny.calls != 0 {
		t.Errorf("a deny naming close_stale: %d %s (%d closes); want the deny (its Decide here answers 500) and no close", w.Code, w.Body.String(), deny.calls)
	}
}
