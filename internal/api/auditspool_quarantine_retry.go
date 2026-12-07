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
	"net"
	"os"
	"strings"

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

// quarantineRetryRecordMax is the longest sidecar record the retry reads and tries, one record at a time. The main
// spool has no per-record cap (its pass reads a long line whole), so this is far above any real event; a longer
// record is copied through unread and unsent, and the warning counts it. A record at the cap costs a few times that
// at peak (the buffer's growth, the parse's copy, the store's own encoding). A variable so a test can shrink it.
var quarantineRetryRecordMax = 64 << 20

// RetryQuarantine tries each line of the quarantine sidecar against rec once, in order. A line the store takes
// (rec.Record returned nil, so it is stored or already was) leaves the sidecar and lowers the quarantine count; a
// line still refused, one that does not parse and one over quarantineRetryRecordMax stay byte for byte. Drain never
// replays the sidecar, so this is how a row refused by an older release, for a cause a newer one fixed, reaches the
// queryable trail.
//
// A timeout, a lock-wait abort or a deferred re-seal says nothing about the line: no further store call is made,
// and that line and every line after it are kept unattempted, to wait for the next start. One warning with the
// counts, the reason and the class of the store's last refusal is logged when a pass stops early, lands nothing or
// copies a record through; it never carries a line.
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
	// A crash after the rewrite began leaves its temporary file behind, with the sidecar still whole; nothing
	// durable depends on it, so it goes before anything else, whether or not there is a sidecar.
	cleanupErr := removeAbandonedQuarantineTmp(path + ".tmp")
	src, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if cleanupErr != nil {
			slog.WarnContext(ctx, "wardynd: could not remove an abandoned audit spool quarantine staging file",
				slog.Any("cleanup_error", cleanupErr))
		}
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("open audit spool quarantine: %w", err)
	}
	defer src.Close()
	tmp := path + ".tmp"
	if n, blocked := quarantineTempBlocked(ctx, src, tmp, cleanupErr); blocked {
		return 0, n, nil
	}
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
	var lastErr error     // the store's last refusal; only its class is ever logged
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
			if err := terminateQuarantineRecord(out, terminated); err != nil {
				return 0, 0, err
			}
		} else if body := bytes.TrimRight(buf, "\n"); !quarantineBlank(body) {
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
				if err := keepQuarantineLine(out, body); err != nil {
					return 0, 0, err
				}
			}
		}
		if rerr != nil {
			break
		}
		if stopReason != "" && out == nil {
			// Nothing has landed and nothing more will be tried: the sidecar stays as it is, uncopied. The rest
			// is only counted.
			n, cerr := countQuarantineRecords(in)
			if cerr != nil {
				return 0, 0, fmt.Errorf("read audit spool quarantine: %w", cerr)
			}
			left += int(n)
			break
		}
	}
	logQuarantineRetry(ctx, landed, left, oversize, stopReason, lastErr)
	if landed == 0 {
		a.quarantined.Store(int64(left)) // the whole file was read: the gauge is the depth observed, not what boot counted
		return 0, left, nil
	}
	return a.commitQuarantineRewrite(path, tmp, landed, left, out, dst, &replaced)
}

// removeAbandonedQuarantineTmp removes the temporary file a crashed rewrite left at tmp, when it is a regular file,
// and returns the error of the removal.
func removeAbandonedQuarantineTmp(tmp string) error {
	if fi, lerr := os.Lstat(tmp); lerr == nil && fi.Mode().IsRegular() {
		return os.Remove(tmp)
	}
	return nil
}

// quarantineTempBlocked reports whether something is still at the staging name tmp after the cleanup, and how many
// records the sidecar src holds then (a lower bound when reading it failed, which the warning says); it logs the
// one warning for that pass.
func quarantineTempBlocked(ctx context.Context, src *os.File, tmp string, cleanupErr error) (left int, blocked bool) {
	if _, lerr := os.Lstat(tmp); lerr != nil {
		return 0, false
	}
	// Something is still at the staging name after the cleanup above (not a regular file, or it would not go):
	// it is never opened for writing, a symlink could point anywhere and a FIFO would block. No line is tried,
	// since none could be retired; the sidecar and the gauge stay as they are.
	n, countErr := countQuarantineRecords(src)
	slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not all re-fed; the rest wait for the next start",
		slog.Int("landed", 0), slog.Int("left", int(n)), slog.String("stopped", "temp_blocked"),
		slog.Bool("left_is_lower_bound", countErr != nil), // a failed read leaves the count short
		slog.Any("count_error", countErr),
		slog.Any("cleanup_error", cleanupErr)) // set when the removal of an abandoned regular file failed
	return int(n), true
}

// terminateQuarantineRecord ends a record that was copied through unread, when its own newline was not read; with
// no rewrite open there is nothing to end.
func terminateQuarantineRecord(out *bufio.Writer, terminated bool) error {
	if out != nil && !terminated {
		if err := out.WriteByte('\n'); err != nil {
			return fmt.Errorf("write audit spool quarantine rewrite: %w", err)
		}
	}
	return nil
}

// keepQuarantineLine writes a line that stays in the sidecar to the rewrite, when one is open.
func keepQuarantineLine(out *bufio.Writer, body []byte) error {
	if out == nil {
		return nil
	}
	if _, err := out.Write(body); err != nil {
		return fmt.Errorf("write audit spool quarantine rewrite: %w", err)
	}
	if err := out.WriteByte('\n'); err != nil {
		return fmt.Errorf("write audit spool quarantine rewrite: %w", err)
	}
	return nil
}

// logQuarantineRetry warns, once, when a pass stopped early, copied a record through or landed nothing.
func logQuarantineRetry(ctx context.Context, landed, left, oversize int, stopReason string, lastErr error) {
	if stopReason != "" || oversize > 0 || (landed == 0 && left > 0) {
		// Counts and the reason only: never a line. The next start tries what is left; nothing retries sooner.
		slog.WarnContext(ctx, "wardynd: quarantined audit spool lines not all re-fed; the rest wait for the next start",
			slog.Int("landed", landed), slog.Int("left", left), slog.Int("oversize", oversize),
			slog.String("stopped", stopReason), slog.String("store_error_class", storeErrorClass(lastErr)),
			slog.String("sqlstate", storeErrorSQLState(lastErr)))
	}
}

// commitQuarantineRewrite replaces the sidecar with the rewrite once a line has landed: it flushes the rewrite and
// removes the sidecar when no line is left, or syncs, closes and renames the rewrite over it. *replaced is set once
// the rename went through, so the caller's cleanup leaves the new file alone.
func (a *AuditSpool) commitQuarantineRewrite(path, tmp string, landed, left int, out *bufio.Writer, dst *os.File, replaced *bool) (int, int, error) {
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
	*replaced = renamed == nil
	return a.finishQuarantine(path, landed, left, renamed, "replace audit spool quarantine")
}

// startQuarantineRewrite creates the temporary file and copies the first prefix bytes of the sidecar into it.
func startQuarantineRewrite(tmp string, src *os.File, prefix int64) (*os.File, *bufio.Writer, error) {
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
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

// storeErrorClass is the closed class of a store refusal for the spool's warnings and errors: never the error's text,
// which can repeat an archived event's action, outcome or data. One of none, deferred, timeout, lock_wait, outcome_rejected,
// store_unavailable or other.
func storeErrorClass(err error) string {
	state := storeErrorSQLState(err)
	var netErr net.Error
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, audit.ErrReplayDeferred):
		return "deferred"
	case errors.Is(err, store.ErrAuditOutcome):
		return "outcome_rejected"
	case errors.Is(err, store.ErrAuditAppendBusy), state == sqlStateLockNotAvailable:
		return "lock_wait"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), state == sqlStateQueryCanceled:
		return "timeout"
	case strings.HasPrefix(state, "08"), strings.HasPrefix(state, "57P"), strings.HasPrefix(state, "53"),
		errors.As(err, &netErr), errors.Is(err, io.ErrUnexpectedEOF):
		return "store_unavailable"
	}
	return "other"
}

// storeErrorSQLState is the five-character SQLSTATE a driver error carries, or "" when it has none or the value is
// not five upper-case letters and digits.
func storeErrorSQLState(err error) string {
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) {
		return ""
	}
	state := coded.SQLState()
	if len(state) != 5 {
		return ""
	}
	for i := 0; i < len(state); i++ {
		if c := state[i]; (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return ""
		}
	}
	return state
}

// countQuarantineRecords counts the lines of r that hold something other than whitespace, through one fixed buffer:
// the records the retry pass sees. A torn tail with no newline is a record.
func countQuarantineRecords(r io.Reader) (int64, error) {
	buf := make([]byte, spoolCopyChunk)
	var n int64
	content := false
	for {
		k, err := r.Read(buf)
		for _, c := range buf[:k] {
			switch c {
			case '\n':
				if content {
					n++
				}
				content = false
			case ' ', '\t', '\r', '\v', '\f': // quarantineBlank's set
			default:
				content = true
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return n, err
		}
	}
	if content {
		n++
	}
	return n, nil
}

// bootQuarantineDepth is the quarantine gauge's value at start: the records in the sidecar, counted as the retry
// pass counts them. No sidecar is 0. A sidecar that cannot be read in full is logged and counts at least 1, because
// the trail is missing something and a healthy-looking 0 would hide it.
func bootQuarantineDepth(path string) int64 {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		slog.Warn("wardynd: audit spool quarantine file unreadable at start; its depth is unknown", slog.Any("err", err))
		return 1
	}
	defer f.Close()
	n, err := countQuarantineRecords(f)
	if err != nil {
		slog.Warn("wardynd: audit spool quarantine file not read in full at start; its depth is a lower bound", slog.Any("err", err))
		return max(n, 1)
	}
	return n
}

// quarantineBlank reports whether a line holds only ASCII whitespace. The pass and countQuarantineRecords share this
// one rule, so a line counts the same at start and after a pass; anything else, a lone non-breaking space included,
// is a record (and, unparseable, is kept as one).
func quarantineBlank(line []byte) bool {
	for _, c := range line {
		switch c {
		case ' ', '\t', '\r', '\v', '\f':
		default:
			return false
		}
	}
	return true
}
