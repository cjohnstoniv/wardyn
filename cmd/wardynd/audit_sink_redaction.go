// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordSinkRedaction writes one audit.sink_redaction.set row when WARDYN_AUDIT_SINKS configures an audit sink:
// the export redaction each sink on THIS replica applies from its start (never the key's secret). It is not a
// fleet cutover, since other replicas may still send under other rules; sinkRedactionDigests is the fleet view.
func recordSinkRedaction(ctx context.Context, sinksJSON string, rec audit.Recorder) error {
	if strings.TrimSpace(sinksJSON) == "" {
		return nil // WARDYN_AUDIT_SINKS unset: no sinks, so no redaction to record
	}
	red, keyID, err := sinks.Redactions([]byte(sinksJSON))
	if err != nil {
		return fmt.Errorf("audit sink redaction: %w", err)
	}
	if len(red) == 0 {
		return nil
	}
	data := map[string]any{"sinks": red}
	if keyID != "" {
		data["key_id"] = keyID
	}
	b, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("audit sink redaction: %w", err)
	}
	return rec.Record(ctx, types.AuditEvent{
		ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "wardynd",
		Action: "audit.sink_redaction.set", Target: "audit_sinks", Outcome: "success", Data: b,
	})
}

// sinkRedactionDigests maps each configured audit sink to its redaction digest ("none" with no rules), for
// api.Config.AuditSinkRedaction; nil with no sinks or a config ParseSinks has already refused.
func sinkRedactionDigests(sinksJSON string) map[string]string {
	red, _, err := sinks.Redactions([]byte(sinksJSON))
	if err != nil || len(red) == 0 {
		return nil
	}
	out := make(map[string]string, len(red))
	for sink, r := range red {
		out[sink] = r.Digest
	}
	return out
}

// bootSinkRedaction records the row and returns the gauge's digests; a failed record is logged, not fatal.
func bootSinkRedaction(ctx context.Context, sinksJSON string, rec audit.Recorder) map[string]string {
	if err := recordSinkRedaction(ctx, sinksJSON, rec); err != nil {
		slog.Error("wardynd: audit.sink_redaction.set not recorded", slog.Any("err", err))
	}
	return sinkRedactionDigests(sinksJSON)
}
