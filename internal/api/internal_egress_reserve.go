// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// egressReserveAction is the audit action of a reservation: the row a run's proxy asks wardynd to keep before it sends
// a request of the must-record kind.
const egressReserveAction = "egress.reserve"

// maxEgressReserveBody caps a reservation's body: a host, a path and a few ids.
const maxEgressReserveBody = 8 << 10

// The causes a reservation may name, in the order the proxy decides them: the first that holds is the one sent.
const (
	reserveCauseApproval   = "approval"
	reserveCauseCredential = "credential"
	reserveCauseMutating   = "mutating"
	reserveCauseTunnel     = "tunnel"
)

// egressReserveRequest is the body of POST /internal/egress/reserve. ID is minted by the proxy and becomes the id of
// the egress.reserve row, so a post sent again writes no second row; the decision row of the send names it.
type egressReserveRequest struct {
	ID         uuid.UUID  `json:"id"`
	Host       string     `json:"host"`
	Port       int        `json:"port"`
	Method     string     `json:"method"`
	Path       string     `json:"path"`
	Cause      string     `json:"cause"`
	ApprovalID *uuid.UUID `json:"approval_id,omitempty"`
	// SpanID is optional: the current proxy does not send it, and one that does is still accepted and stored.
	SpanID        string `json:"span_id,omitempty"`
	GatewayCallID string `json:"gateway_call_id,omitempty"`
}

// valid is false for a reservation the proxy never sends: no id or host, a port outside 0..65535, a cause that is not
// one of the four, a path with a query, or a span id that is not one.
func (q egressReserveRequest) valid() bool {
	switch q.Cause {
	case reserveCauseApproval, reserveCauseCredential, reserveCauseMutating, reserveCauseTunnel:
	default:
		return false
	}
	return q.ID != uuid.Nil && q.Host != "" && q.Port >= 0 && q.Port <= 65535 && !strings.Contains(q.Path, "?") &&
		(q.SpanID == "" || tracectx.ValidSpanID(q.SpanID))
}

// handleEgressReserve keeps the audit row of a send the run's proxy must record before it forwards the send. The run
// is the token's, as at the decision door. The answer is a 202 once the egress.reserve row was appended, held (a post
// sent again) or kept in the audit spool, and otherwise the decision door's retryable 503: the proxy then sends
// nothing upstream. It is not a door a run that is over may open (terminalGraceRoutes does not list it): a send
// reserved after the run ended is refused, and so is not made.
func (s *Server) handleEgressReserve(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	var q egressReserveRequest
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxEgressReserveBody), &q, true); err != nil || !q.valid() {
		writeErrorReason(w, http.StatusBadRequest, reasonInternalDecisionLogInvalid, "invalid reservation")
		return
	}
	runID := claims.RunID // the body names no run: the token's is the run's
	fields := map[string]any{
		"id": q.ID, "host": q.Host, "port": q.Port, "method": q.Method, "path": q.Path, "cause": q.Cause,
	}
	if q.ApprovalID != nil {
		fields["approval_id"] = q.ApprovalID
	}
	if q.SpanID != "" {
		fields["span_id"] = q.SpanID
	}
	if q.GatewayCallID != "" {
		fields["gateway_call_id"] = q.GatewayCallID
	}
	data, _ := json.Marshal(fields)
	ev := s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, egressReserveAction, q.Host, "success", data)
	ev.ID, ev.SourceIP = q.ID, r.RemoteAddr
	ev = s.stampAuditEvent(r.Context(), ev)

	// As recordDecisionRows writes a decision: a row an earlier attempt stored, found by its run and id, is held, so
	// the same reservation sent twice is one row and two 202s.
	// A server with no recorder keeps no row, so it answers the retryable 503 and the proxy sends nothing.
	if s.cfg.Audit == nil {
		answerDecisionPost(w, false)
		return
	}
	ctx, out := audit.WithBatchOutcome(store.WithDecisionReplay(r.Context(), decisionReplayPast))
	if err := audit.RecordBatch(ctx, s.cfg.Audit, []types.AuditEvent{ev}); err != nil {
		slog.WarnContext(r.Context(), "api: an egress reservation was not stored", slog.Any("err", err))
	}
	switch out.Status(ev.ID) {
	case audit.BatchAppended, audit.BatchHeld, audit.BatchSpooled:
		answerDecisionPost(w, true)
	default:
		answerDecisionPost(w, false)
	}
}
