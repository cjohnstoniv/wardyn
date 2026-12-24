// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/filelock"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// spoolLockWait bounds one wait for the spool's file lock, as db.AuditChainLockTimeout bounds the wait for the
// chain lock. The holder keeps it for one append, one window read or one rewrite, and a process that dies lets go
// of it, but one that is stopped does not. It bounds nothing else: an append first waits for a.mu, which a drain
// pass keeps for up to spoolDrainDeadline, and giving up on that wait would lose a row the spool can still take.
// A variable so a test can shrink it.
var spoolLockWait = 5 * time.Second

// lock takes a.mu and the file lock, and lets go of a.mu between tries, so writers wait beside each other and not
// in line. On success the caller holds a.mu too, and unlock frees the file lock alone. On an error it holds
// neither, and nothing was written or read.
func (a *AuditSpool) lock(ctx context.Context) (unlock func(), err error) {
	err = filelock.Wait(ctx, spoolLockWait, func() error {
		a.mu.Lock()
		var terr error
		if unlock, _, terr = a.tryLockFile(); terr != nil {
			a.mu.Unlock()
		}
		return terr
	})
	return unlock, err
}

// relock takes the file lock again for a pass that replayed the window of chunkLen bytes, and answers the spool's
// size under it: what other processes appended meanwhile is part of it, and a rewrite keeps it. current is false
// when another process rewrote or emptied the spool meanwhile, so the window's offsets name nothing in it: its
// lines stay for the next pass, which replays what is still there, at least once. A size that cannot be read is an
// error, never 0: a rewrite would take 0 for a spool with nothing behind the window.
//
// Caller must hold a.mu, and keeps it over the wait.
func (a *AuditSpool) relock(ctx context.Context, chunkLen int64) (unlock func(), size int64, current bool, err error) {
	replaced := false
	err = filelock.Wait(ctx, spoolLockWait, func() error {
		var terr error
		unlock, replaced, terr = a.tryLockFile()
		return terr
	})
	if err != nil {
		return nil, 0, false, err
	}
	fi, err := statSpool(a.path)
	if err != nil {
		unlock()
		return nil, 0, false, err
	}
	return unlock, fi.Size(), !replaced && fi.Size() >= a.windowBase+chunkLen, nil
}

// statSpool is os.Stat for the spool's path. A variable, so a test can fail it.
var statSpool = os.Stat

// tryLockFile takes the lock every process with this spool open shares, or answers filelock.ErrLocked: a
// maintenance command appends to the serving daemon's spool, and a line written while the daemon rewrites the file
// would be in neither copy. It then makes a.f the file now at the path, since a rewrite replaces the file, and
// catches up with what other processes did to it; replaced is catchUp's answer. When it cannot tell that a.f is
// that file, it is an error: a line written to a replaced file is in no spool. A file someone deleted is made again, so
// the next event has a spool to land in. A filesystem with no locks leaves the
// spool as safe as one process is.
//
// Caller must hold a.mu, and calls unlock when err is nil.
func (a *AuditSpool) tryLockFile() (unlock func(), replaced bool, err error) {
	for {
		lerr := filelock.TryLock(a.f)
		if errors.Is(lerr, filelock.ErrLocked) {
			return nil, false, lerr
		}
		f := a.f
		unlock = func() {
			if lerr == nil {
				_ = filelock.Unlock(f)
			}
		}
		open, operr := f.Stat()
		cur, curerr := statSpool(a.path)
		deleted := errors.Is(curerr, fs.ErrNotExist)
		if deleted {
			curerr = nil
		}
		if err := errors.Join(operr, curerr); err != nil {
			unlock()
			return nil, false, err
		}
		if !deleted && os.SameFile(open, cur) {
			return unlock, a.catchUp(cur.Size()), nil
		}
		flags := os.O_RDWR | os.O_APPEND
		if deleted {
			flags |= os.O_CREATE
		}
		nf, oerr := os.OpenFile(a.path, flags, 0o600)
		if oerr == nil && deleted {
			if oerr = a.syncDir(); oerr != nil {
				_ = nf.Close()
			}
		}
		if oerr != nil {
			unlock()
			return nil, false, oerr
		}
		if deleted {
			slog.Error("wardynd: the audit spool file was deleted while wardynd had it open; a new one was made, and the events that waited in the old one are lost",
				slog.String("path", a.path), slog.Int64("waiting_lines", a.lines.Load()))
		}
		_ = f.Close() // and with it the replaced file's lock
		a.f, a.moved = nf, true
	}
}

// catchUp brings the cursor and the count of waiting lines in step with the spool's size on disk. Lines another
// process appended are counted here, from their own bytes alone, so the gauge needs no read of the file unless the
// count is wrong (miscounted). replaced is true when the file is not the one they described (another one, or one
// emptied in place): both are then read again.
//
// Caller must hold a.mu and the file lock.
func (a *AuditSpool) catchUp(size int64) (replaced bool) {
	if a.moved || size < a.counted {
		a.seed(size)
		a.moved = false
		return true
	}
	if size > a.counted && !a.miscounted {
		if n, err := spoolLinesAdded(a.f, a.counted, size); err == nil {
			a.lines.Add(n)
			a.counted = size
			return false
		}
		a.miscounted = true
	}
	if a.miscounted {
		a.recount(size)
	}
	return false
}

// seed reads the cursor back and counts the un-replayed lines of the spool's first size bytes.
func (a *AuditSpool) seed(size int64) {
	a.consumed = seedSpoolCursor(a.consumedPath(), a.path, size)
	a.recount(size)
}

// recount counts the lines between the cursor and size. When they cannot be read, the count stays, but never at 0
// while bytes wait, and the next lock counts again.
func (a *AuditSpool) recount(size int64) {
	a.counted = size
	n, err := countSpoolLinesIn(io.NewSectionReader(a.f, a.consumed, size-a.consumed))
	if a.miscounted = err != nil; err != nil {
		slog.Warn("wardynd: audit spool lines could not be counted; the waiting count may be wrong until they are",
			slog.String("path", a.path), slog.Any("err", err))
		n = a.lines.Load()
		if size > a.consumed {
			n = max(n, 1)
		}
	}
	a.lines.Store(n)
}

// uncount takes n retired lines off the waiting count. Bytes past the cursor are at least one line, so a count that
// would say none is wrong, and the next lock counts again.
//
// Caller must hold a.mu, and has moved the cursor.
func (a *AuditSpool) uncount(n int) {
	left := a.lines.Load() - int64(n)
	if left < 1 && a.consumed < a.counted {
		left, a.miscounted = 1, true
	}
	a.lines.Store(left)
}

// spoolLinesAdded is how many lines the bytes from..to of a spool add to the lines of its first from bytes. An
// unterminated tail is a line, as Drain reads it, so bytes that only end or extend one add none.
func spoolLinesAdded(f io.ReaderAt, from, to int64) (int64, error) {
	// The byte before from is read too. It is either a newline, counted already, or the end of a tail whose
	// newline is still to come: one newline too many both ways.
	var n int64
	start := from
	if from > 0 {
		start, n = from-1, -1
	}
	r := io.NewSectionReader(f, start, to-start)
	buf := make([]byte, spoolCopyChunk)
	last := byte('\n')
	for {
		k, err := r.Read(buf)
		if k > 0 {
			n += int64(bytes.Count(buf[:k], []byte{'\n'}))
			last = buf[k-1]
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if last != '\n' {
		n++
	}
	return n, nil
}

// settle ends a pass that replayed its window: it moves the line at index move, a proven suspect, aside (-1 for
// none) and retires the lines drop marks. Both happen under one hold of the file lock, so a pass that cannot have
// it moves nothing the next pass would move again. replayErr is what the replay ended on, and is returned with what
// went wrong here.
//
// Caller must hold a.mu.
func (a *AuditSpool) settle(ctx context.Context, lines [][]byte, drop []bool, ends []int64, chunkLen int64, move int, suspect types.AuditEvent, replayErr error) error {
	if move < 0 && !slices.Contains(drop, true) {
		return replayErr
	}
	unlock, size, current, err := a.relock(ctx, chunkLen)
	if err != nil {
		// Every line stays. What landed adds no row when the next pass replays it.
		if move >= 0 {
			a.poisonProven, a.retireFailed = true, true
		}
		return errors.Join(replayErr, err)
	}
	defer unlock()
	if !current {
		return replayErr
	}
	if a.windowTorn && size > a.windowBase+chunkLen {
		// Another process ended the torn line before its own. That newline is a line now, which no count has.
		a.miscounted = true
	}
	if move >= 0 {
		if qerr := a.quarantineLine(ctx, lines[move], suspect, replayErr); qerr != nil {
			// Moving it aside failed (read-only or full disk). Leaving it in
			// place is the only honest option left: the alternative is dropping
			// an audit event to unblock the queue.
			replayErr = qerr
			a.poisonProven = true
		} else {
			drop[move] = true
			replayErr = errSpoolLineQuarantined
			a.poisonProven, a.retireBlocked = false, 0
		}
	}
	if err := a.retire(lines, drop, ends, chunkLen, size); err != nil {
		return errors.Join(replayErr, err)
	}
	return replayErr
}

// nextWindow reads the next un-replayed lines (readWindow), or empties a spool with none left. The file lock
// is held for this alone, not over the replay, so another process's append waits for no store write.
//
// Caller must hold a.mu and the file lock.
func (a *AuditSpool) nextWindow() ([][]byte, []int64, int64, error) {
	fi, err := os.Stat(a.path)
	if err != nil {
		return nil, nil, 0, err
	}
	if size := fi.Size(); a.consumed < size {
		return a.readWindow(size)
	}
	// Everything on disk is already in the store; reclaim it and stop.
	return nil, nil, 0, a.reclaimAll(fi.Size())
}
