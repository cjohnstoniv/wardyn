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
	CloseStale(ctx context.Context, id uuid.UUID, byType types.ActorType, by, reason string) (types.ApprovalRequest, error)
}

type closeStaleKey struct{}

// handleCloseStaleApproval is the console's Close on an approval raised under a policy no longer in force. It runs
// every rule a deny runs (decide), the four-eyes rule included, since a row stale under a pending start can come back
// if the change is abandoned, then closes the approval only while it is still stale: CANCELLED by the system,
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

// closeStaleDecision is a close's one-way step, after every rule a deny runs: CloseStale closes the approval only
// while it is still stale (approval.CloseStale: CANCELLED by the system, reason policy_changed, one approval.cancel
// row naming who closed it and the reason they typed) and never decides it. One current again answers types.ErrApprovalPolicyCurrent (409
// approval_policy_current), and so does a service without the method. A close counts no decision and has none of a
// decision's echoes; a paused run's resume check runs, and the admin token's four-eyes break-glass leaves its row
// as a deny's does, on success or failure.
func (s *Server) closeStaleDecision(w http.ResponseWriter, r *http.Request, id uuid.UUID, ap types.ApprovalRequest, haveAP bool, reason, bypassSwitch string) {
	byType, by := actorFromRequest(r)
	err := types.ErrApprovalPolicyCurrent
	var result types.ApprovalRequest
	if closer, ok := s.cfg.Approvals.(approvalStaleCloser); ok {
		result, err = closer.CloseStale(r.Context(), id, byType, by, reason)
	}
	if err != nil {
		s.recordBypassFailure(r, id, ap, haveAP, bypassSwitch, decideErrorClass(err))
		writeDecideError(w, r, err)
		return
	}
	s.approvalClosed(r.Context(), result.RunID)
	if bypassSwitch != "" {
		s.recordAudit(r.Context(), s.auditEvent(&result.RunID, byType, by,
			"approval.second_human.bypass", id.String(), "success", mustJSON(map[string]any{
				"reason": "admin_token_break_glass", "switch": bypassSwitch,
			})))
	}
	writeJSON(w, http.StatusOK, result)
}
