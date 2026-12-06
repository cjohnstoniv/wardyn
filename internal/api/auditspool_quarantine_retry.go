// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// RetryQuarantine tries every line of the quarantine sidecar against rec once. A line the store takes (rec.Record
// returned nil, so it is stored or already was) leaves the sidecar and lowers the quarantine counter; a line still
// refused, and any line that does not parse, stays byte for byte. Quarantine is never replayed by Drain, so this is
// how a row refused by an older release, for a cause a newer one fixed, reaches the queryable trail.
//
// A timeout, a lock-wait abort or a deferred re-seal says nothing about the line: the pass stops there and keeps
// that line and every line after it. landed and left count the lines that went and the lines that remain.
func (a *AuditSpool) RetryQuarantine(ctx context.Context, rec audit.Recorder) (landed, left int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	path := a.quarantinePath()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("read audit spool quarantine: %w", err)
	}
	passCtx, cancelPass := context.WithTimeout(ctx, spoolDrainDeadline)
	defer cancelPass()

	var kept [][]byte
	stopped := false
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if stopped {
			kept = append(kept, line)
			continue
		}
		var sl spoolLine
		if json.Unmarshal(line, &sl) != nil {
			kept = append(kept, line)
			continue
		}
		recCtx := store.WithAuditReplay(passCtx)
		if sl.DecisionReplay {
			recCtx = store.WithDecisionReplay(passCtx, decisionReplayPast)
		}
		rerr := rec.Record(recCtx, sl.AuditEvent)
		if rerr == nil {
			landed++
			continue
		}
		kept = append(kept, line)
		if passCtx.Err() != nil || auditWriteTimedOut(rerr) || errors.Is(rerr, audit.ErrReplayDeferred) {
			stopped = true
		}
	}
	left = len(kept)
	if landed == 0 {
		return 0, left, nil
	}
	if err := a.rewriteQuarantine(path, kept); err != nil {
		return landed, left, err
	}
	a.quarantined.Store(int64(left))
	slog.InfoContext(ctx, "wardynd: re-fed quarantined audit spool lines into durable store",
		slog.Int("landed", landed), slog.Int("left", left))
	return landed, left, nil
}

// retryQuarantineOnStart is StartDrain's one pass over the quarantine sidecar: Drain never replays it. A failure is
// logged and never stops the drain.
func (a *AuditSpool) retryQuarantineOnStart(ctx context.Context, rec audit.Recorder) {
	if _, _, err := a.RetryQuarantine(ctx, rec); err != nil {
		slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not re-fed", slog.Any("err", err))
	}
}

// rewriteQuarantine replaces the sidecar with kept, each line verbatim: through a synced temporary file renamed over
// it, or by removing the file when nothing is kept. Caller must hold a.mu.
func (a *AuditSpool) rewriteQuarantine(path string, kept [][]byte) error {
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove audit spool quarantine: %w", err)
		}
		return a.syncQuarantineDir()
	}
	tmp := path + ".tmp"
	tf, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open audit spool quarantine rewrite: %w", err)
	}
	var buf bytes.Buffer
	for _, l := range kept {
		buf.Write(l)
		buf.WriteByte('\n')
	}
	if _, err := tf.Write(buf.Bytes()); err != nil {
		tf.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write audit spool quarantine rewrite: %w", err)
	}
	if err := tf.Sync(); err != nil {
		tf.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync audit spool quarantine rewrite: %w", err)
	}
	if err := tf.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close audit spool quarantine rewrite: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace audit spool quarantine: %w", err)
	}
	return a.syncQuarantineDir()
}

func (a *AuditSpool) syncQuarantineDir() error {
	if err := a.syncDir(); err != nil {
		return fmt.Errorf("sync audit spool directory: %w", err)
	}
	return nil
}
