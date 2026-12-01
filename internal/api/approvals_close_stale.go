// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// approvalPolicyCurrentBody answers a close whose approval is current again (approval_policy_current).
const approvalPolicyCurrentBody = "Wardyn did not close this request because it matches the current policy again. Approve or deny it instead."

// approvalStaleCloser is the optional ApprovalService method behind POST /approvals/{id}/close-stale: it closes an
// approval still raised under an earlier policy, never deciding it (approval.CloseStale).
type approvalStaleCloser interface {
	CloseStale(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error)
}

type closeStaleKey struct{}

// handleCloseStaleApproval is the console's Close on an approval raised under a policy no longer in force. It runs
// every rule a deny runs (decide) except the four-eyes rule, which governs decisions and so spends no break-glass
// here (requireSecondHumanUnder), then closes the approval only while it is still stale: CANCELLED by the system,
// reason policy_changed, one approval.cancel row. One current again stays PENDING and answers 409
// approval_policy_current. It is its own route, never a field on the deny, so a server that does not have it answers
// 404 and decides nothing.
func (s *Server) handleCloseStaleApproval(w http.ResponseWriter, r *http.Request) {
	s.decide(w, r.WithContext(context.WithValue(r.Context(), closeStaleKey{}, true)), false)
}

// isCloseStale reports whether r is a close (handleCloseStaleApproval), not a deny.
func isCloseStale(r *http.Request) bool {
	closing, _ := r.Context().Value(closeStaleKey{}).(bool)
	return closing
}

// decisionState is the state a decision persists: APPROVED for an approve, DENIED otherwise.
func decisionState(approve bool) types.ApprovalState {
	if approve {
		return types.ApprovalApproved
	}
	return types.ApprovalDenied
}

// decodeDecisionFor is decodeDecisionRequest for one route: a close takes a reason and nothing else, since it
// grants nothing for a scope or a deadline to bound, so either is refused before any row is read.
func decodeDecisionFor(w http.ResponseWriter, r *http.Request, closing bool) (decisionRequest, bool) {
	body, ok := decodeDecisionRequest(w, r)
	if ok && closing && (body.Scope != "" || body.ExpiresAt != nil) {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "close-stale takes no decision_scope or decision_expires_at")
		return body, false
	}
	return body, ok
}

// decideOrClose is decide's one-way step. A decision goes to Approvals.Decide and is counted (approvalResolved).
// A close goes to CloseStale instead (approval.CloseStale) and never decides: one current again answers
// types.ErrApprovalPolicyCurrent (409 approval_policy_current), and so does a service without the method. A close
// counts no decision; a paused run's resume check runs for both.
func (s *Server) decideOrClose(ctx context.Context, id uuid.UUID, closing bool, decidedByType types.ActorType,
	decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	if !closing {
		result, err := s.cfg.Approvals.Decide(ctx, id, decidedByType, decision)
		if err == nil {
			s.approvalResolved(ctx, decision.State == types.ApprovalApproved, result.RunID)
		}
		return result, err
	}
	closer, ok := s.cfg.Approvals.(approvalStaleCloser)
	if !ok {
		return types.ApprovalRequest{}, types.ErrApprovalPolicyCurrent
	}
	result, err := closer.CloseStale(ctx, id)
	if err == nil {
		s.approvalClosed(ctx, result.RunID)
	}
	return result, err
}
