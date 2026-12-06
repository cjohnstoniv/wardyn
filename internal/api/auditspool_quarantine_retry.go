// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// Quarantined reports how many lines sit in the quarantine sidecar: lines moved aside as permanently rejected, less
// the ones a later start re-fed into the store. A nil spool reports 0. Served as the
// wardyn_audit_spool_quarantined_total gauge on /metrics, the signal that "the spool drained" no longer implies "the
// trail is complete"; it falls when lines leave the sidecar, so an alert on a non-zero value still works.
func (a *AuditSpool) Quarantined() int64 {
	if a == nil {
		return 0
	}
	return a.quarantined.Load()
}

// quarantineRetryBuf is the most of one sidecar line the retry holds in memory. A line longer than it is copied
// through to the rewritten sidecar unread: it is neither parsed nor sent to the store. A variable so a test can
// shrink it.
var quarantineRetryBuf = 1 << 20

// RetryQuarantine tries each line of the quarantine sidecar against rec once, in order. A line the store takes
// (rec.Record returned nil, so it is stored or already was) leaves the sidecar and lowers the quarantine count; a
// line still refused, one that does not parse and one longer than quarantineRetryBuf stay byte for byte. Drain never
// replays the sidecar, so this is how a row refused by an older release, for a cause a newer one fixed, reaches the
// queryable trail.
//
// A timeout, a lock-wait abort or a deferred re-seal says nothing about the line: no further store call is made,
// and that line and every line after it are copied through unattempted, to wait for the next start.
//
// The sidecar is streamed: one line at a time in, kept lines straight out through a buffered writer to a temporary
// file, so memory is bounded by quarantineRetryBuf whatever the sidecar's size. The temporary file replaces the
// sidecar by rename only when a line landed, so a failure before that leaves the original as it was. a.qmu covers
// the sidecar for the whole pass, against quarantineLine's append; a.mu is not taken, so live audit Append is never
// held up by it (Drain and this pass run on one goroutine in StartDrain, so they do not wait on each other).
// landed and left count the lines that went and the lines that remain; if the rename or removal went through and
// only the directory sync failed, they are still returned and the count already follows the new file.
func (a *AuditSpool) RetryQuarantine(ctx context.Context, rec audit.Recorder) (landed, left int, err error) {
	a.qmu.Lock()
	defer a.qmu.Unlock()

	path := a.quarantinePath()
	src, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("open audit spool quarantine: %w", err)
	}
	defer src.Close()
	tmp := path + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, 0, fmt.Errorf("open audit spool quarantine rewrite: %w", err)
	}
	replaced := false
	defer func() {
		if !replaced {
			dst.Close()
			_ = os.Remove(tmp)
		}
	}()
	passCtx, cancelPass := context.WithTimeout(ctx, spoolDrainDeadline)
	defer cancelPass()

	out := bufio.NewWriterSize(dst, spoolCopyChunk)
	in := bufio.NewReaderSize(src, quarantineRetryBuf)
	stopped := false
	for {
		line, rerr := in.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			// Longer than the buffer: kept, written as it arrives and never parsed.
			if _, err := out.Write(line); err != nil {
				return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
			}
			if err := copyLineRest(in, out); err != nil {
				return 0, 0, err
			}
			left++
			continue
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, 0, fmt.Errorf("read audit spool quarantine: %w", rerr)
		}
		if body := bytes.TrimRight(line, "\n"); len(bytes.TrimSpace(body)) > 0 {
			if !stopped && passCtx.Err() != nil {
				stopped = true
			}
			if !stopped && a.retryLine(passCtx, rec, body, &stopped) {
				landed++
			} else {
				if _, err := out.Write(body); err != nil {
					return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
				}
				if err := out.WriteByte('\n'); err != nil {
					return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
				}
				left++
			}
		}
		if rerr != nil {
			break
		}
	}
	if landed == 0 {
		return 0, left, nil
	}
	if err := out.Flush(); err != nil {
		return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
	}
	if left == 0 {
		return a.finishQuarantine(path, landed, left, os.Remove(path), "remove audit spool quarantine")
	}
	if err := dst.Sync(); err != nil {
		return 0, 0, fmt.Errorf("sync audit spool quarantine rewrite: %w", err)
	}
	if err := dst.Close(); err != nil {
		return 0, 0, fmt.Errorf("close audit spool quarantine rewrite: %w", err)
	}
	renamed := os.Rename(tmp, path)
	replaced = renamed == nil
	return a.finishQuarantine(path, landed, left, renamed, "replace audit spool quarantine")
}

// retryLine reports whether the store took the line. A line that does not parse is not sent. A refusal that
// says nothing about the line sets *stopped, so no later line is sent either.
func (a *AuditSpool) retryLine(ctx context.Context, rec audit.Recorder, line []byte, stopped *bool) bool {
	var sl spoolLine
	if json.Unmarshal(line, &sl) != nil {
		return false
	}
	recCtx := store.WithAuditReplay(ctx)
	if sl.DecisionReplay {
		recCtx = store.WithDecisionReplay(ctx, decisionReplayPast)
	}
	err := rec.Record(recCtx, sl.AuditEvent)
	if err == nil {
		return true
	}
	if ctx.Err() != nil || auditWriteTimedOut(err) || errors.Is(err, audit.ErrReplayDeferred) {
		*stopped = true
	}
	return false
}

// finishQuarantine ends a pass whose lines landed, after the sidecar was replaced or removed (opErr is that
// call's result). Once the name has changed the count follows it, whether or not the directory sync after it works,
// and a sync failure is returned beside the true counts. A failed replacement changes nothing.
func (a *AuditSpool) finishQuarantine(path string, landed, left int, opErr error, what string) (int, int, error) {
	if opErr != nil && !(left == 0 && errors.Is(opErr, os.ErrNotExist)) {
		return 0, 0, fmt.Errorf("%s: %w", what, opErr)
	}
	a.quarantined.Add(int64(-landed))
	slog.Info("wardynd: re-fed quarantined audit spool lines into durable store",
		slog.Int("landed", landed), slog.Int("left", left))
	if err := a.syncDir(); err != nil {
		return landed, left, fmt.Errorf("sync audit spool directory: %w", err)
	}
	return landed, left, nil
}

// copyLineRest copies the rest of a line whose start was written, up to and including its newline, then ends the
// line with one if the file did not.
func copyLineRest(in *bufio.Reader, out *bufio.Writer) error {
	for {
		chunk, err := in.ReadSlice('\n')
		if len(chunk) > 0 {
			if _, werr := out.Write(chunk); werr != nil {
				return fmt.Errorf("write audit spool quarantine rewrite: %w", werr)
			}
		}
		switch {
		case err == nil:
			return nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if err := out.WriteByte('\n'); err != nil {
				return fmt.Errorf("write audit spool quarantine rewrite: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("read audit spool quarantine: %w", err)
		}
	}
}

// retryQuarantineOnStart is StartDrain's one pass over the quarantine sidecar: Drain never replays it. A failure is
// logged and never stops the drain.
func (a *AuditSpool) retryQuarantineOnStart(ctx context.Context, rec audit.Recorder) {
	if _, _, err := a.RetryQuarantine(ctx, rec); err != nil {
		slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not re-fed", slog.Any("err", err))
	}
}
