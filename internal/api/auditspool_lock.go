// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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
// that file, it is an error: a line written to a replaced file is in no spool. A file someone deleted is made again
// first (restoreDeleted). A filesystem with no locks leaves the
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
		if operr == nil && errors.Is(curerr, fs.ErrNotExist) {
			if err := a.restoreDeleted(open.Size()); err != nil && !errors.Is(err, errSpoolReplaced) {
				unlock()
				return nil, false, err
			}
			cur, curerr = statSpool(a.path)
		}
		if err := errors.Join(operr, curerr); err != nil {
			unlock()
			return nil, false, err
		}
		if os.SameFile(open, cur) {
			a.syncOwedDir()
			free := unlock // unlock is the result: the closure must not call itself
			return func() {
				a.markStart()
				free()
			}, a.catchUp(cur.Size()), nil
		}
		a.logReplaced(open.Size())
		nf, oerr := os.OpenFile(a.path, os.O_RDWR|os.O_APPEND, 0o600)
		if oerr != nil {
			unlock()
			return nil, false, oerr
		}
		_ = f.Close() // and with it the replaced file's lock
		a.f, a.moved = nf, true
	}
}

// logReplaced says what a file another one took the place of held and had not replayed: a.f, size bytes of it,
// about to be let go. restoreDeleted has said so already for a file it made again or could not, and a file another
// process compacted lost nothing.
func (a *AuditSpool) logReplaced(size int64) {
	waiting := size - a.trustedCursor(size)
	if !a.replacementLogged && waiting > 0 && !a.compactedAway(size) {
		slog.Error("wardynd: another file took the audit spool's place while wardynd had it open; events that waited in the old one and are not in the new one are lost",
			slog.String("path", a.path), slog.Int64("waiting_bytes", waiting))
	}
	a.replacementLogged = false
}

// restoreDeleted makes the spool again after someone deleted its file: a.f still holds the file, size bytes of it, so
// what waits in it is copied to a new one, and no event is lost. The caller then finds a.f replaced, as after another
// process's rewrite. A spool another process made meanwhile is left alone, and is errSpoolReplaced. After any other
// error the file is still missing and a.f still holds the events, so the next lock tries again.
//
// Caller must hold a.mu and the lock of a.f.
func (a *AuditSpool) restoreDeleted(size int64) error {
	from := a.trustedCursor(size)
	// A new name each time: a process that dies after the link leaves a second name for the live spool, and opening
	// that one to write would empty it.
	tf, err := os.CreateTemp(filepath.Dir(a.path), filepath.Base(a.path)+".restore-*")
	if err != nil {
		return err
	}
	tmp := tf.Name()
	defer os.Remove(tmp)
	defer tf.Close()
	if err := a.stageRewrite(tf, nil, from, size); err != nil {
		return err
	}
	// It describes the deleted file. One that cannot be reset is logged and does not keep the waiting events unnamed:
	// they would go with this process, while a cursor is trusted only over the bytes it was saved for.
	_ = a.resetSpoolCursor()
	log := slog.With(slog.String("path", a.path), slog.Int64("waiting_bytes", size-from))
	err = os.Link(tmp, a.path) // not a rename, which would replace a spool made meanwhile
	if err != nil && !errors.Is(err, fs.ErrExist) {
		// A filesystem with no hard links. The copy took a while, so the path is looked at again.
		if _, serr := os.Lstat(a.path); errors.Is(serr, fs.ErrNotExist) {
			err = os.Rename(tmp, a.path)
		} else if serr == nil {
			err = fs.ErrExist
		}
	}
	if errors.Is(err, fs.ErrExist) {
		a.replacementLogged = true
		log.Error("wardynd: the audit spool file was deleted while wardynd had it open, and another one took its place; the events that waited in the deleted one are lost")
		return errSpoolReplaced
	}
	if err != nil {
		return err
	}
	a.replacementLogged = true
	log.Error("wardynd: the audit spool file was deleted while wardynd had it open; it was made again with the events that still waited in it")
	a.dirUnsynced = true
	a.syncOwedDir()
	return nil
}

// syncOwedDir makes the directory sync restoreDeleted owes, and keeps owing it when it fails. A failure is said, not
// returned, as after a compaction: a spool only a host crash can lose is better than none.
func (a *AuditSpool) syncOwedDir() {
	if !a.dirUnsynced {
		return
	}
	if err := a.syncDir(); err != nil {
		slog.Warn("wardynd: audit spool directory not synced after the spool was made again; a host crash may lose the events in it",
			slog.String("path", a.path), slog.Any("err", err))
		return
	}
	a.dirUnsynced = false
}

// stillAtPath is an error when a file other than the one a.f holds is at the spool's path: someone replaced it, and
// a rewrite would take that file's events.
func (a *AuditSpool) stillAtPath() error {
	open, err := a.f.Stat()
	if err != nil {
		return err
	}
	cur, err := statSpool(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && !os.SameFile(open, cur) {
		return errSpoolReplaced
	}
	return err
}

// errSpoolReplaced: another file is at the spool's path, and no process that takes the lock put it there.
var errSpoolReplaced = errors.New("the spool file was replaced while it was in use")

// keepNamed answers whether what was just written to a.f is in the spool: the file can be deleted after tryLockFile
// looked. A deleted one is made again, the new line with it. One replaced by another file cannot be, so that is an
// error, and so is not knowing. No process that takes the lock replaces it here.
//
// Caller must hold a.mu and the file lock.
func (a *AuditSpool) keepNamed() error {
	open, err := a.f.Stat()
	if err != nil {
		return err
	}
	cur, err := statSpool(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		return a.restoreDeleted(open.Size())
	}
	if err == nil && !os.SameFile(open, cur) {
		return errSpoolReplaced
	}
	return err
}

// catchUp brings the cursor and the count of waiting lines in step with the spool's size on disk. Lines another
// process appended are counted here, from their own bytes alone, so the gauge needs no read of the file unless the
// count is wrong (miscounted). replaced is true when the file is not the one they described (another one, or one
// emptied in place, however far it has grown since): both are then read again.
//
// Caller must hold a.mu and the file lock.
func (a *AuditSpool) catchUp(size int64) (replaced bool) {
	if !a.sameContent(size) {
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

// spoolLine is one line of the spool: the event, flat, and, for an event of a decision post, DecisionReplay.
// The mark is additive: a line without it, or the line of an older binary, is a plain event. An older binary
// that drains a marked line ignores the field and replays it through the generic read-back, as it did before
// the mark existed. SpoolID is new for every append and first in the line, so a file emptied and filled again never
// starts as it did before (spoolStart), even with the same event. Nothing reads it back: an older binary ignores it,
// and an older line has none.
type spoolLine struct {
	SpoolID string `json:"spool_id,omitempty"`
	types.AuditEvent
	DecisionReplay bool `json:"decision_replay,omitempty"`
}

// markStart records how the file and its waiting lines start. One emptied in place that has grown past counted again
// starts with another line, whose SpoolID comes first, which its size alone does not show; an append changes nothing
// there. Bytes that cannot be read leave no mark.
func (a *AuditSpool) markStart() {
	sum, ok := spoolStart(a.f, a.counted, a.consumed)
	if !ok {
		a.markAt = 0
		return
	}
	a.mark, a.markAt = sum, a.counted
}

// sameContent is whether a.f, size bytes long, still holds the bytes the cursor and the counts describe. Counted
// bytes with no mark, or whose mark cannot be read, are taken for other ones: reading a spool again only repeats
// lines, which the store looks up before it appends, and a cursor over other content skips lines.
func (a *AuditSpool) sameContent(size int64) bool {
	if a.moved || size < a.counted {
		return false
	}
	if a.markAt == 0 {
		return a.counted == 0
	}
	sum, ok := spoolStart(a.f, a.markAt, a.consumed)
	return ok && sum == a.mark
}

// trustedCursor is where the waiting lines of a.f, size bytes long, start for a caller that comes before catchUp:
// the cursor, or 0 when it may describe other content.
func (a *AuditSpool) trustedCursor(size int64) int64 {
	if !a.sameContent(size) {
		return 0
	}
	return min(a.consumed, size)
}

// spoolMovedMark ends a file whose waiting lines compact moved to the one that replaced it. It is blank lines, which
// a drain drops and no append ends with, so it does no harm if a host crash brings that file back.
const spoolMovedMark = "\n \n"

// compactedAway is whether compact replaced a.f, size bytes long.
func (a *AuditSpool) compactedAway(size int64) bool {
	end := make([]byte, len(spoolMovedMark))
	_, err := a.f.ReadAt(end, size-int64(len(end)))
	return err == nil && string(end) == spoolMovedMark
}

// errSpoolStartUnread ends a pass that retired nothing because the start of the spool could not be read.
var errSpoolStartUnread = errors.New("audit spool: the start of the file cannot be read")

// spoolStart digests the first size bytes of f and the ones before cursor, spoolCursorAnchor of each at most: new
// content an older binary wrote has no SpoolID and can repeat its first line, and then mostly differs before the
// cursor. A variable, so a test can fail it.
var spoolStart = func(f io.ReaderAt, size, cursor int64) (sum [sha256.Size]byte, ok bool) {
	start, done := make([]byte, min(size, spoolCursorAnchor)), make([]byte, min(cursor, spoolCursorAnchor))
	if _, err := f.ReadAt(start, 0); err != nil {
		return sum, false
	}
	if _, err := f.ReadAt(done, cursor-int64(len(done))); err != nil {
		return sum, false
	}
	return sha256.Sum256(append(start, done...)), true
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
		if _, ok := spoolStart(a.f, a.counted, a.consumed); !ok {
			// The next pass could not tell the content either and would replay the same window: wait for a tick.
			return errors.Join(replayErr, errSpoolStartUnread)
		}
		return replayErr
	}
	// Whatever the mark says, only lines this pass read are taken out. Others are replayed from the start. A torn line
	// that is no longer the last one ends in the newline an append gives it: any other byte is of a new line that starts
	// as the torn one did.
	ended := a.windowTorn && size > a.windowBase+chunkLen
	held := make([]byte, chunkLen, chunkLen+1)
	if ended {
		held = held[:chunkLen+1]
	}
	if _, err := a.f.ReadAt(held, a.windowBase); err != nil {
		return errors.Join(replayErr, err)
	}
	if nl := []byte{'\n'}; !bytes.Equal(bytes.TrimSuffix(held, nl), bytes.Join(lines, nl)) {
		a.consumed = 0
		a.recount(size)
		return replayErr
	}
	if ended {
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
	a.retired.Store(true)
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

// fileEndsUnterminated reports whether f's last byte is not '\n': a torn tail. An empty file is terminated. It reads
// with ReadAt, which O_APPEND leaves alone. On an error a writer puts a newline first: a line too many is an empty
// one, which Drain drops, and a torn tail with no newline after it would take the next event with it.
func fileEndsUnterminated(f *os.File) (bool, error) {
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return false, err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], fi.Size()-1); err != nil {
		return false, err
	}
	return last[0] != '\n', nil
}
