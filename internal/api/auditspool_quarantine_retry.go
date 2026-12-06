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

// quarantineRetryRecordMax is the most of one sidecar record the retry holds in memory, one record at a time. The
// main spool has no per-record cap (its pass reads a long line whole), so this is far above any real event; a record
// longer than it is copied through unread and unsent, and the warning counts it. A variable so a test can shrink it.
var quarantineRetryRecordMax = 64 << 20

// RetryQuarantine tries each line of the quarantine sidecar against rec once, in order. A line the store takes
// (rec.Record returned nil, so it is stored or already was) leaves the sidecar and lowers the quarantine count; a
// line still refused, one that does not parse and one over quarantineRetryRecordMax stay byte for byte. Drain never
// replays the sidecar, so this is how a row refused by an older release, for a cause a newer one fixed, reaches the
// queryable trail.
//
// A timeout, a lock-wait abort or a deferred re-seal says nothing about the line: no further store call is made,
// and that line and every line after it are kept unattempted, to wait for the next start. One warning with the
// counts, the reason and the store's last error is logged when a pass stops early, lands nothing or copies a record
// through; it never carries a line.
//
// The sidecar is streamed: one record at a time in, through a 64 KiB reader, and kept lines out through a buffered
// writer to a temporary file, so memory is bounded by the largest single record. The temporary file is created only
// when the first line lands: a pass that lands nothing writes nothing, and the sidecar is left as it was. Then the
// lines before it are copied once, the rest follow, and the file replaces the sidecar by rename, so a failure before
// that leaves the original. a.qmu covers the sidecar for the whole pass, against quarantineLine's append; a.mu is not
// taken, so live audit Append is never held up (Drain and this pass run on one goroutine in StartDrain, so they do
// not wait on each other). The process-local qmu cannot serialise an operator's own edit of the file. landed and
// left count the lines that went and the lines that remain; after a rename or removal that went through, the
// quarantine count is set to left, and a directory-sync failure after it is returned beside the true counts.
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
	var dst *os.File
	var out *bufio.Writer
	replaced := false
	defer func() {
		if dst != nil && !replaced {
			dst.Close()
			_ = os.Remove(tmp)
		}
	}()
	passCtx, cancelPass := context.WithTimeout(ctx, spoolDrainDeadline)
	defer cancelPass()

	in := bufio.NewReaderSize(src, spoolCopyChunk)
	var buf []byte
	var stopReason string // why no further store call was made; empty while the pass runs on
	var lastErr error     // the store's last refusal
	oversize := 0
	var off int64 // where the record being read starts
	for {
		start := off
		var w io.Writer
		if out != nil {
			w = out
		}
		var n int64
		var over, terminated bool
		var rerr error
		buf, n, over, terminated, rerr = readQuarantineRecord(in, buf, quarantineRetryRecordMax, w)
		off += n
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, 0, rerr
		}
		if over {
			oversize++
			left++
			if out != nil && !terminated {
				if err := out.WriteByte('\n'); err != nil {
					return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
				}
			}
		} else if body := bytes.TrimRight(buf, "\n"); len(bytes.TrimSpace(body)) > 0 {
			if stopReason == "" && passCtx.Err() != nil {
				stopReason = "the pass deadline passed"
			}
			if stopReason == "" && a.retryLine(passCtx, rec, body, &stopReason, &lastErr) {
				landed++
				if out == nil { // the first line to land: the lines before it were all kept, and are copied now
					if dst, out, err = startQuarantineRewrite(tmp, src, start); err != nil {
						return 0, 0, err
					}
				}
			} else {
				left++
				if out != nil {
					if _, err := out.Write(body); err != nil {
						return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
					}
					if err := out.WriteByte('\n'); err != nil {
						return 0, 0, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
					}
				}
			}
		}
		if rerr != nil {
			break
		}
		if stopReason != "" && out == nil {
			// Nothing has landed and nothing more will be tried: the sidecar stays as it is, uncopied. The rest
			// is only counted.
			left += int(countSpoolLinesIn(in))
			break
		}
	}
	if stopReason != "" || oversize > 0 || (landed == 0 && left > 0) {
		// Counts and the reason only: never a line. The next start tries what is left; nothing retries sooner.
		slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not all re-fed; the rest wait for the next start",
			slog.Int("landed", landed), slog.Int("left", left), slog.Int("oversize", oversize),
			slog.String("stopped", stopReason), slog.Any("last_store_error", lastErr))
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

// startQuarantineRewrite creates the temporary file and copies the first prefix bytes of the sidecar into it.
func startQuarantineRewrite(tmp string, src *os.File, prefix int64) (*os.File, *bufio.Writer, error) {
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open audit spool quarantine rewrite: %w", err)
	}
	out := bufio.NewWriterSize(dst, spoolCopyChunk)
	if _, err := io.Copy(out, io.NewSectionReader(src, 0, prefix)); err != nil {
		return dst, nil, fmt.Errorf("write audit spool quarantine rewrite: %w", err)
	}
	return dst, out, nil
}

// readQuarantineRecord reads the next line of in, newline included, into rec (reused). A line longer than limit is
// not held: what has been read, and the rest as it arrives, go to w (nil: nowhere) and over is true. n is the bytes
// consumed and terminated whether the line ended in a newline. err is io.EOF at the end of the file.
func readQuarantineRecord(in *bufio.Reader, rec []byte, limit int, w io.Writer) (_ []byte, n int64, over, terminated bool, err error) {
	if cap(rec) > spoolReadWindow {
		rec = nil // do not hold on to the room one big record needed
	}
	rec = rec[:0]
	for {
		frag, rerr := in.ReadSlice('\n')
		n += int64(len(frag))
		switch {
		case over:
			if w != nil {
				if _, werr := w.Write(frag); werr != nil {
					return rec, n, over, false, fmt.Errorf("write audit spool quarantine rewrite: %w", werr)
				}
			}
		case len(rec)+len(frag) > limit:
			over = true
			if w != nil {
				_, werr := w.Write(rec)
				if werr == nil {
					_, werr = w.Write(frag)
				}
				if werr != nil {
					return rec, n, over, false, fmt.Errorf("write audit spool quarantine rewrite: %w", werr)
				}
			}
			rec = rec[:0]
		default:
			rec = append(rec, frag...)
		}
		switch {
		case rerr == nil:
			return rec, n, over, true, nil
		case errors.Is(rerr, bufio.ErrBufferFull):
		case errors.Is(rerr, io.EOF):
			return rec, n, over, false, io.EOF
		default:
			return rec, n, over, false, fmt.Errorf("read audit spool quarantine: %w", rerr)
		}
	}
}

// retryLine reports whether the store took the line. A line that does not parse is not sent. A refusal that
// says nothing about the line sets *stopReason, so no later line is sent either; *lastErr is the store's refusal.
func (a *AuditSpool) retryLine(ctx context.Context, rec audit.Recorder, line []byte, stopReason *string, lastErr *error) bool {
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
	*lastErr = err
	switch {
	case ctx.Err() != nil:
		*stopReason = "the pass deadline passed"
	case auditWriteTimedOut(err):
		*stopReason = "the store timed out or a lock wait ran out"
	case errors.Is(err, audit.ErrReplayDeferred):
		*stopReason = "a row waits to be re-sealed"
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
	a.quarantined.Store(int64(left)) // the sidecar was just counted: the gauge is what is in it
	slog.Info("wardynd: re-fed quarantined audit spool lines into durable store",
		slog.Int("landed", landed), slog.Int("left", left))
	if err := a.syncDir(); err != nil {
		return landed, left, fmt.Errorf("sync audit spool directory: %w", err)
	}
	return landed, left, nil
}

// retryQuarantineOnStart is StartDrain's one pass over the quarantine sidecar: Drain never replays it. A failure is
// logged and never stops the drain.
func (a *AuditSpool) retryQuarantineOnStart(ctx context.Context, rec audit.Recorder) {
	if _, _, err := a.RetryQuarantine(ctx, rec); err != nil {
		slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not re-fed", slog.Any("err", err))
	}
}
