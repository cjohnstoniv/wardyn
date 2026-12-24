// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/filelock"
)

// spoolLockPoll is how often a held spool lock is tried again. The holder keeps it for one append, one
// window read or one rewrite, and a process that dies lets go of it.
const spoolLockPoll = 5 * time.Millisecond

// lockFile takes the lock every process with this spool open shares: a maintenance command appends to the
// serving daemon's spool, and a line written while the daemon rewrites the file would be in neither copy.
// It then makes a.f the file now at the path, since a rewrite replaces the file; replaced reports that, and
// that the cursor was read again. A filesystem with no locks leaves the spool as safe as one process is.
//
// Caller must hold a.mu, and calls unlock when err is nil.
func (a *AuditSpool) lockFile() (unlock func(), replaced bool, err error) {
	for {
		lerr := filelock.TryLock(a.f)
		if errors.Is(lerr, filelock.ErrLocked) {
			time.Sleep(spoolLockPoll)
			continue
		}
		f := a.f
		unlock = func() {
			if lerr == nil {
				_ = filelock.Unlock(f)
			}
		}
		open, operr := f.Stat()
		cur, curerr := os.Stat(a.path)
		if operr != nil || curerr != nil || os.SameFile(open, cur) {
			return unlock, replaced, nil
		}
		nf, oerr := os.OpenFile(a.path, os.O_RDWR|os.O_APPEND, 0o600)
		if oerr != nil {
			unlock()
			return nil, false, oerr
		}
		_ = f.Close() // and with it the replaced file's lock
		a.f, replaced = nf, true
		a.consumed = seedSpoolCursor(a.consumedPath(), a.path, spoolFileSize(a.path))
		a.lines.Store(countSpoolLinesFrom(a.path, a.consumed))
	}
}

// nextWindow reads the next un-replayed lines (readWindow), or empties a spool with none left. The file lock
// is held for this alone, not over the replay, so another process's append waits for no store write.
//
// Caller must hold a.mu.
func (a *AuditSpool) nextWindow() ([][]byte, []int64, int64, error) {
	unlock, _, err := a.lockFile()
	if err != nil {
		return nil, nil, 0, err
	}
	defer unlock()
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
