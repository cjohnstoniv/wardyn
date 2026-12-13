// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// quarantineLine appends line verbatim to the sidecar quarantine file and fsyncs it BEFORE Drain consumes it from the
// spool, so the event exists in two places at once rather than in none at any instant. Verbatim, so the file is a valid
// JSONL spool an operator can move back once the cause is fixed; the reason lives in the log line and the /metrics
// counter, not the payload. The move is not recorded as an audit event through rec: the store just refused a write from
// this spool, and a report written through the failing path into the log it is about is the worst of both. The signals
// are the log line below, wardyn_audit_spool_quarantined_total, and the file itself. The one row Drain does write first
// is the run's note (noteRunEventSetAside), and Drain keeps the line when the store refuses that too.
//
// Caller must hold a.mu (Drain does); it takes a.qmu for the sidecar.
func (a *AuditSpool) quarantineLine(ctx context.Context, line []byte, ev types.AuditEvent, cause error) error {
	a.qmu.Lock()
	defer a.qmu.Unlock()
	qf, err := os.OpenFile(a.quarantinePath(), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open audit spool quarantine: %w", err)
	}
	// Start the line on its own when the sidecar ends unterminated; when the tail cannot be
	// read, fail so Drain keeps the original in the spool.
	torn, err := fileEndsUnterminated(qf)
	if err != nil {
		qf.Close()
		return fmt.Errorf("probe audit spool quarantine tail: %w", err)
	}
	payload := append(append([]byte{}, line...), '\n')
	if torn {
		payload = append([]byte{'\n'}, payload...)
	}
	if _, err := qf.Write(payload); err != nil {
		qf.Close()
		return fmt.Errorf("write audit spool quarantine: %w", err)
	}
	if err := qf.Sync(); err != nil {
		qf.Close()
		return fmt.Errorf("sync audit spool quarantine: %w", err)
	}
	if err := qf.Close(); err != nil {
		return fmt.Errorf("close audit spool quarantine: %w", err)
	}
	// The first move creates the file, and Drain gives the line up as soon as
	// this returns, so the file's name must be durable before then too.
	if err := a.syncDir(); err != nil {
		return fmt.Errorf("sync audit spool directory: %w", err)
	}
	a.quarantined.Add(1)
	// The event's identifying fields, never its data payload: this line is
	// already being written to a file, and a log is not the place to widen who
	// can read an audit event's contents.
	slog.ErrorContext(ctx, "wardynd: audit spool line quarantined after repeated store rejection; the queryable trail is missing this event until it is re-fed",
		slog.String("quarantine_file", a.quarantinePath()),
		slog.String("event_id", ev.ID.String()),
		slog.String("action", ev.Action),
		slog.Int("attempts", a.poisonHits),
		slog.String("store_error_class", storeErrorClass(cause)),
		slog.String("sqlstate", storeErrorSQLState(cause)))
	return nil
}

// quarantinePath is the sidecar the spool moves rejected lines to. Beside the
// spool on purpose: same directory, same 0600, same operator.
func (a *AuditSpool) quarantinePath() string { return a.path + ".quarantine" }
