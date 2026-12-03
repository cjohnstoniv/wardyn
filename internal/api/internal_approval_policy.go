// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// approvalPolicyServable is the poll's gate and subject steps, which the expire door shares: the raiser's gate
// with plain reads, whatever the row's state, then 404 for a stamped row of another subject. On false it has
// answered, with no row state. A service without the gate, or an exempt kind, passes.
func (s *Server) approvalPolicyServable(w http.ResponseWriter, r *http.Request, runID uuid.UUID, ap types.ApprovalRequest) bool {
	gate, can := s.cfg.Approvals.(approvalPolicyGate)
	if !can || types.PolicyExemptKind(ap.Kind) {
		return true
	}
	stamp, err := gate.ApprovalPolicyStamp(r.Context(), runID, ap.Kind)
	if errors.Is(err, types.ErrApprovalPolicyUnknown) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalPolicyUnknown, approvalPolicyUnknownBody)
		return false
	}
	if err != nil {
		writeServerError(w, r, "read the approval's policy", err)
		return false
	}
	own, err := s.approvalSubjectIs(r.Context(), ap, stamp.MCPServer)
	if err != nil {
		writeServerError(w, r, "read the approval's policy subject", err)
		return false
	}
	// Before anything is closed or serialised: only the row's own subject sees it.
	if !own {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return false
	}
	return true
}
