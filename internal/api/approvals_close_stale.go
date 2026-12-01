// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// approvalPolicyCurrentBody answers a close_stale deny whose approval is current again (approval_policy_current).
const approvalPolicyCurrentBody = "Wardyn did not close this request because it matches the current policy again. Approve or deny it instead."

// approvalStaleCloser is the optional ApprovalService method behind a deny's close_stale: it closes an approval
// still raised under an earlier policy, never deciding it (approval.CloseStale).
type approvalStaleCloser interface {
	CloseStale(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error)
}

// decodeDecisionFor is decodeDecisionRequest for one verb: close_stale is a deny's only, and an approve that
// sends it is refused before any row is read.
func decodeDecisionFor(w http.ResponseWriter, r *http.Request, approve bool) (decisionRequest, bool) {
	body, ok := decodeDecisionRequest(w, r)
	if ok && approve && body.CloseStale {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "close_stale: only on a deny")
		return body, false
	}
	return body, ok
}

// decideOrClose is decide's one-way step. A decision goes to Approvals.Decide and is counted (approvalResolved).
// A deny's close_stale closes the approval instead, only while it is still raised under an earlier policy
// (approval.CloseStale: CANCELLED by the system, reason policy_changed, one approval.cancel row), and never
// decides it: one current again stays PENDING and answers types.ErrApprovalPolicyCurrent (409
// approval_policy_current). A close counts no decision; a paused run's resume check runs for both.
func (s *Server) decideOrClose(ctx context.Context, id uuid.UUID, closeStale bool, decidedByType types.ActorType,
	decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	if !closeStale {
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
