// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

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

func (c *closeStaleApprovals) CloseStale(_ context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	c.calls++
	if c.err != nil {
		return types.ApprovalRequest{}, c.err
	}
	return c.closed, nil
}

// TestDenyCloseStale: a deny's close_stale closes through CloseStale and never decides; a row current again answers
// 409 approval_policy_current; a service without CloseStale answers the same and decides nothing; an approve that sends
// close_stale is refused before any close.
func TestDenyCloseStale(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	st := &dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: types.RunRunning}
	fa := newFakeApprovals()
	fa.decideErr = errors.New("a close_stale must not decide") // a Decide here answers 500
	apID := seedPendingApproval(t, fa, runID)
	closed := types.ApprovalRequest{ID: apID, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled,
		DecidedBy: "system", Reason: "policy_changed"}
	const body = `{"reason":"closed","close_stale":true}`
	path := "/api/v1/approvals/" + apID.String() + "/"
	server := func(svc ApprovalService) *Server {
		cfg := baseTestConfig(h, st)
		cfg.Approvals = svc
		cfg.Audit = &syncAudit{}
		return New(cfg)
	}

	closer := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(closer), http.MethodPost, path+"deny", adminToken, body); w.Code != http.StatusOK || closer.calls != 1 {
		t.Fatalf("still stale: %d %s (%d closes); want 200 and one close", w.Code, w.Body.String(), closer.calls)
	}

	current := &closeStaleApprovals{fakeApprovals: fa, err: types.ErrApprovalPolicyCurrent}
	if w := do(t, server(current), http.MethodPost, path+"deny", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("current again: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	if w := do(t, server(fa), http.MethodPost, path+"deny", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("no CloseStale: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	refused := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(refused), http.MethodPost, path+"approve", adminToken, body); w.Code != http.StatusBadRequest || refused.calls != 0 {
		t.Errorf("approve with close_stale: %d %s (%d closes); want 400 and no close", w.Code, w.Body.String(), refused.calls)
	}
}
