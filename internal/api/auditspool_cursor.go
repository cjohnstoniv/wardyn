// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// consumedPath is the CURSOR sidecar: the byte offset of the first un-replayed
// line. Beside the spool and the quarantine sidecar, named the same way, so an
// operator looking at the spool directory sees the three files as one set.
func (a *AuditSpool) consumedPath() string { return a.path + ".consumed" }

// saveSpoolCursor fsyncs the cursor beside the spool. Best effort BY DESIGN: a
// failure here costs a duplicate replay after a restart, which is the
// at-least-once residual this file already documents and accepts, while failing
// the drain over it would stop replaying events that HAVE landed. Logged rather
// than returned so the cost is visible without being fatal.
func (a *AuditSpool) saveSpoolCursor() { _ = a.writeSpoolCursor(a.consumed) }

// errSpoolCursorStuck ends a pass that could not empty or rewrite the spool: its saved cursor could be neither
// written nor deleted.
var errSpoolCursorStuck = errors.New("audit spool: the cursor cannot be reset")

// resetSpoolCursor takes the saved offset back before a caller empties or replaces the file it describes: left there,
// it could hide the first lines of the next content. A full volume takes no new cursor, so the old one is then deleted.
func (a *AuditSpool) resetSpoolCursor() error {
	if a.writeSpoolCursor(0) == nil {
		return nil
	}
	if err := os.Remove(a.consumedPath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%w: %w", errSpoolCursorStuck, err)
	}
	return nil
}

// writeSpoolCursor persists one offset AND the identity of the file it
// describes. Split out from saveSpoolCursor so compact can retire the cursor
// (0) BEFORE the rename that invalidates it, without first mutating a.consumed
// on a compaction that may still fail.
func (a *AuditSpool) writeSpoolCursor(offset int64) error {
	tmp := a.consumedPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err == nil {
		_, err = f.WriteString(strconv.FormatInt(offset, 10) + " " + spoolCursorFingerprint(a.path, offset))
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, a.consumedPath())
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
		slog.Warn("wardynd: audit spool cursor not persisted; a restart may replay already-recorded events",
			slog.String("path", a.consumedPath()), slog.Any("err", err))
	}
	return err
}

// spoolCursorAnchor bounds how many bytes before the offset the sidecar
// fingerprints. The anchor sits at the DECISION POINT — it is the content the
// cursor claims to have already replayed, ending exactly where Drain would
// resume — because that is the byte the answer turns on. 4 KiB is a dozen-odd
// audit lines: enough that two different spools agreeing on it at the same
// offset means they agree about the events, and small enough that the check
// costs one pread on a path Drain takes once per pass.
const spoolCursorAnchor = 4096

// spoolCursorNoAnchor is the fingerprint of offset 0. Zero needs no identity:
// "replay everything" is correct over any file, which is the direction this
// whole mechanism errs in.
const spoolCursorNoAnchor = "-"

// spoolCursorFingerprint digests the bytes the offset claims are already
// replayed — at most spoolCursorAnchor of them, ending AT the offset. "" when
// the spool cannot be read there, which no sidecar field can equal (the reader
// splits on whitespace, so an empty field cannot survive), so an unreadable
// anchor refuses the cursor rather than accepting it unverified.
func spoolCursorFingerprint(spoolPath string, offset int64) string {
	if offset <= 0 {
		return spoolCursorNoAnchor
	}
	n := offset
	if n > spoolCursorAnchor {
		n = spoolCursorAnchor
	}
	f, err := os.Open(spoolPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, offset-n); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(buf))
}

// seedSpoolCursor reads the cursor back, and honours it only while it still
// DESCRIBES the file it was written against. Honouring a stale cursor (spool
// compacted, truncated or replaced) would SKIP un-replayed events, the one
// direction this file never errs in, so an unusable cursor reads as 0: replay
// from the start, at-least-once.
//
// A size bound is not enough: a REPLACED spool (a compaction, or an operator
// moving a `.quarantine` file back) is often at least as large as the old
// cursor. So the sidecar carries the offset AND a fingerprint of the content
// ending there; a mismatch, or a one-field sidecar with no fingerprint, reads as
// 0. That costs one extra replay of an in-flight batch (at-least-once), never a
// loss.
func seedSpoolCursor(cursorPath, spoolPath string, size int64) int64 {
	buf, err := os.ReadFile(cursorPath)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(buf))
	if len(fields) != 2 {
		return 0
	}
	n, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || n <= 0 || n > size {
		return 0
	}
	if fields[1] != spoolCursorFingerprint(spoolPath, n) {
		return 0
	}
	return n
}

// countSpoolLinesIn counts the lines r yields, through one fixed buffer. Same
// line semantics as Drain: a trailing newline is a terminator, and a torn tail
// with no newline is still a line. Nothing but whitespace counts 0. Streamed, not read whole: boot runs this before the drain starts,
// over a spool that grows without bound while the store is down.
func countSpoolLinesIn(r io.Reader) (int64, error) {
	buf := make([]byte, spoolCopyChunk)
	var newlines, trailing int64
	content := false
	for {
		n, err := r.Read(buf)
		chunk := buf[:n]
		newlines += int64(bytes.Count(chunk, []byte{'\n'}))
		// The run of newlines at the very end is terminators, not lines, and it
		// can span reads.
		if tail := len(chunk) - len(bytes.TrimRight(chunk, "\n")); tail == len(chunk) {
			trailing += int64(tail)
		} else {
			trailing = int64(tail)
		}
		content = content || len(bytes.TrimSpace(chunk)) > 0
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if !content {
		return 0, nil
	}
	return newlines - trailing + 1, nil
}
