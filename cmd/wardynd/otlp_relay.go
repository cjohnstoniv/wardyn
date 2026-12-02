// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
)

// otlpTraceRelay checks a run's own export (sinks.CheckSandboxSpans) and relays Wardyn's re-encoding.
type otlpTraceRelay struct {
	sink *sinks.OTLPSink
	mask sinks.RunValueMasker
}

// newOTLPTraceRelay is the relay for the fan-out's otlp sink that has sandbox_traces, and nil, never a typed nil, when
// no sink has it.
func newOTLPTraceRelay(fan *sinks.Fanout, mask sinks.RunValueMasker) api.OTLPTraceRelay {
	if tr := fan.TraceRelay(); tr != nil {
		return otlpTraceRelay{sink: tr, mask: mask}
	}
	return nil
}

// RelayTraces is api.OTLPTraceRelay. body is the sandbox's: only the checked re-encoding is posted, and only the
// collector's status, a validated rejected count and whether it warned are read back (sinks.OTLPSink.RelayTraces).
func (t otlpTraceRelay) RelayTraces(ctx context.Context, runID uuid.UUID, traceID string, body []byte) ([]byte, string, error) {
	out, err := sinks.CheckSandboxSpans(body, sinks.SandboxSpanRun{RunID: runID, TraceID: traceID, ReservedServiceName: t.sink.ServiceName()}, t.mask)
	switch {
	case errors.Is(err, sinks.ErrSandboxSpansOtherTrace):
		return nil, "", api.ErrOTLPOtherTrace
	case errors.Is(err, sinks.ErrSandboxSpansHoldSecret):
		return nil, "", api.ErrOTLPHoldsSecret
	case errors.Is(err, sinks.ErrSandboxSpansUnchecked):
		return nil, "", api.ErrOTLPUnchecked
	case errors.Is(err, sinks.ErrSandboxSpansInvalid):
		return nil, "", fmt.Errorf("%w: %s", api.ErrOTLPInvalid, strings.TrimPrefix(err.Error(), sinks.ErrSandboxSpansInvalid.Error()+": "))
	case err != nil:
		return nil, "", fmt.Errorf("check a run's own spans: %w", err)
	}
	res, err := t.sink.RelayTraces(ctx, out)
	switch res.Outcome {
	case sinks.RelayAccepted:
		note := ""
		switch {
		case res.Unread:
			note = "unread"
		case res.Rejected > 0:
			note = "partial"
		case res.Warned:
			note = "warning"
		}
		return sinks.TraceExportAnswer(res, out.Spans), note, nil
	case sinks.RelayRetry:
		slog.WarnContext(ctx, "wardynd: the collector did not take a run's own spans", slog.String("run_id", runID.String()), slog.Any("err", err))
		return nil, "", api.ErrOTLPCollectorUnavailable
	default:
		return nil, "", api.ErrOTLPCollectorRefused
	}
}
