// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"syscall"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/filelock"
)

// drainTick is one StartDrain tick: it drains until idle or deferred and reports the outcome. A deferred tick logs
// the error's class, its SQLSTATE and, for an I/O failure, the errno's own words, never the error's text: a store
// error can quote an archived event's action and outcome.
func (a *AuditSpool) drainTick(ctx context.Context, rec audit.Recorder, batch int) {
	total, err := a.drainUntilIdle(ctx, rec, batch)
	if err != nil {
		attrs := []any{slog.Int("drained", total), slog.String("store_error_class", storeErrorClass(err)),
			slog.String("sqlstate", storeErrorSQLState(err))}
		var errno syscall.Errno
		if errors.As(err, &errno) {
			attrs = append(attrs, slog.String("errno", errno.Error()))
		}
		msg := "wardynd: audit spool drain deferred (store still failing)"
		if errors.Is(err, filelock.ErrLocked) {
			msg = "wardynd: audit spool drain deferred (another process holds the spool's file lock)"
		} else if errors.Is(err, errSpoolStartUnread) {
			msg = "wardynd: audit spool drain deferred (the start of the spool file cannot be read, so nothing is removed from it)"
		} else if errors.Is(err, errSpoolCursorStuck) {
			msg = "wardynd: audit spool drain deferred (the spool's .consumed file can be neither written nor deleted, so the spool is not trimmed)"
		}
		slog.WarnContext(ctx, msg, attrs...)
	}
	if total > 0 {
		slog.InfoContext(ctx, "wardynd: drained audit spool into durable store", slog.Int("events", total))
	}
}
