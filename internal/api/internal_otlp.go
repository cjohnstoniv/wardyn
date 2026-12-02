// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// OTLPTraceRelay checks a traced run's own OTLP trace export and posts Wardyn's re-encoding of it to the site's
// collector (cmd/wardynd). Nil unless the otlp sink has sandbox_traces.
type OTLPTraceRelay interface {
	// RelayTraces returns the success body for the run's SDK (sinks.TraceExportAnswer) and whether it reports a
	// partial, unread or warning answer ("partial", "unread", "warning" or "").
	RelayTraces(ctx context.Context, runID uuid.UUID, traceID string, body []byte) (answer []byte, note string, err error)
}

// The answers an OTLPTraceRelay gives. An ErrOTLPInvalid error's text after its prefix is one fixed rule label.
var (
	ErrOTLPInvalid              = errors.New("otlp export invalid")
	ErrOTLPOtherTrace           = errors.New("otlp export in another trace")
	ErrOTLPHoldsSecret          = errors.New("otlp export holds a secret")
	ErrOTLPUnchecked            = errors.New("otlp export unchecked")
	ErrOTLPCollectorUnavailable = errors.New("otlp collector unavailable")
	ErrOTLPCollectorRefused     = errors.New("otlp collector refused")
)

const (
	// maxOTLPExportBody caps one export: the proxy's cap, checked again here.
	maxOTLPExportBody = 4 << 20
	otlpContentType   = "application/x-protobuf"
	otlpAnswerHeader  = "X-Wardyn-OTLP-Answer"
	// otlpRetryAfter is the seconds a run's SDK is told to wait before it sends again.
	otlpRetryAfter = "5"
)

const (
	otlpRelayOffMsg        = "This site does not relay a run's own spans."
	otlpRunUntracedMsg     = "This run has no trace, so it has no spans to relay."
	otlpExportTypeMsg      = "Send OTLP as application/x-protobuf (OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=http/protobuf)."
	otlpExportEncodedMsg   = "Send OTLP uncompressed (OTEL_EXPORTER_OTLP_TRACES_COMPRESSION=none)."
	otlpExportTooLargeMsg  = "An OTLP trace export may be at most 4 MiB; send smaller batches."
	otlpExportOtherMsg     = "Every span must be in this run's trace: start them under TRACEPARENT."
	otlpExportSecretMsg    = "The export holds a value registered as one of this run's secrets, so it was not sent."
	otlpExportUncheckedMsg = "The run's secrets could not all be checked now. Send again later."
	otlpCollectorDownMsg   = "The collector did not take the export. Send again later."
	otlpCollectorNoMsg     = "The collector refused the export."
	otlpDataOutMsg         = "This run's data_out rule keeps its content in, so its own spans are not relayed."
	otlpUnreadableMsg      = "The export could not be read."
)

// otlpLabel is the one rule label an ErrOTLPInvalid error carries after its prefix: lowercase words, short.
var otlpLabel = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// handleInternalOTLPTraces relays a traced run's own spans (POST /internal/otlp/v1/traces). The run is the run
// token's, never the body's: the path and the export name none.
// TRUST BOUNDARY: the body is the sandbox's, through its proxy, and the proxy's checks are repeated here.
func (s *Server) handleInternalOTLPTraces(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	ctx := r.Context()
	if s.cfg.OTLPTraceRelay == nil {
		writeErrorReason(w, http.StatusNotFound, reasonOTLPRelayOff, otlpRelayOffMsg)
		return
	}
	run, err := s.cfg.Store.GetRun(ctx, claims.RunID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonRunNotFound, "run not found")
		return
	case err != nil:
		slog.ErrorContext(ctx, "api: read run for an OTLP export", slog.String("run_id", claims.RunID.String()), slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "read run failed; retry")
		return
	case run.TraceID == "":
		writeErrorReason(w, http.StatusConflict, reasonOTLPRunUntraced, otlpRunUntracedMsg)
		return
	}
	rule, _, err := s.runDataOutRule(ctx, run.ID)
	if err != nil {
		refuseDataOutUnreadable(ctx, w, run.ID, err)
		return
	}
	if rule != types.TransferAllowed {
		s.auditDataOutDenied(ctx, run.ID, types.ActorAgent, claims.SPIFFEID, "otlp_traces", rule)
		writeErrorReason(w, http.StatusForbidden, reasonDataOutBlocked, otlpDataOutMsg)
		return
	}
	if encodedOTLP(r.Header.Values("Content-Encoding")) {
		writeErrorReason(w, http.StatusUnsupportedMediaType, reasonOTLPExportEncoded, otlpExportEncodedMsg)
		return
	}
	if mt, _, perr := mime.ParseMediaType(r.Header.Get("Content-Type")); perr != nil || mt != otlpContentType {
		writeErrorReason(w, http.StatusUnsupportedMediaType, reasonOTLPExportType, otlpExportTypeMsg)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOTLPExportBody))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonOTLPExportTooLarge, otlpExportTooLargeMsg)
			return
		}
		writeErrorReason(w, http.StatusBadRequest, reasonRequestBodyUnreadable, otlpUnreadableMsg)
		return
	}
	answer, note, err := s.cfg.OTLPTraceRelay.RelayTraces(ctx, run.ID, run.TraceID, body)
	switch {
	case err == nil:
		h := w.Header()
		h.Set("Content-Type", otlpContentType)
		if note != "" {
			h.Set(otlpAnswerHeader, note)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(answer)
	case errors.Is(err, ErrOTLPInvalid):
		msg := "The export is not an OTLP trace export the relay accepts."
		if label := strings.TrimPrefix(err.Error(), ErrOTLPInvalid.Error()+": "); otlpLabel.MatchString(label) {
			msg = "The export is not an OTLP trace export the relay accepts: " + label + "."
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonOTLPExportInvalid, msg)
	case errors.Is(err, ErrOTLPOtherTrace):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonOTLPExportOtherTrace, otlpExportOtherMsg)
	case errors.Is(err, ErrOTLPHoldsSecret):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonOTLPExportHoldsSecret, otlpExportSecretMsg)
	case errors.Is(err, ErrOTLPUnchecked):
		w.Header().Set("Retry-After", otlpRetryAfter)
		writeErrorReason(w, http.StatusServiceUnavailable, reasonOTLPExportUnchecked, otlpExportUncheckedMsg)
	case errors.Is(err, ErrOTLPCollectorRefused):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonOTLPCollectorRefused, otlpCollectorNoMsg)
	default:
		if !errors.Is(err, ErrOTLPCollectorUnavailable) {
			slog.WarnContext(ctx, "api: relay of a run's own spans failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
		w.Header().Set("Retry-After", otlpRetryAfter)
		writeErrorReason(w, http.StatusServiceUnavailable, reasonOTLPCollectorUnavailable, otlpCollectorDownMsg)
	}
}

// encodedOTLP reports whether any Content-Encoding value is something other than identity.
func encodedOTLP(values []string) bool {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, "identity") {
			return true
		}
	}
	return false
}
