// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/filelock"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// appendingRecorder takes every event, and runs during once, inside its first Record.
type appendingRecorder struct {
	ids    []uuid.UUID
	during func()
}

func (r *appendingRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	if r.during != nil {
		r.during()
		r.during = nil
	}
	r.ids = append(r.ids, ev.ID)
	return nil
}

// A maintenance command opens the serving daemon's spool. What it appends while the daemon replays, and after
// the daemon rewrote or emptied the file, reaches the store: each event once.
func TestAuditSpoolKeepsAnotherProcessesAppends(t *testing.T) {
	for name, batch := range map[string]int{"rewritten": 2, "emptied": 100} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
			daemon, err := NewAuditSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			other, err := NewAuditSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			var want []uuid.UUID
			add := func(sp *AuditSpool) {
				ev := newTestEvent("credential.mint")
				want = append(want, ev.ID)
				if err := sp.Append(ev); err != nil {
					t.Fatalf("Append: %v", err)
				}
			}
			for range 3 {
				add(daemon)
			}
			rec := &appendingRecorder{during: func() { add(other) }}
			if _, err := daemon.Drain(t.Context(), rec, batch); err != nil {
				t.Fatalf("first Drain: %v", err)
			}
			add(other)
			for range 3 {
				if _, err := daemon.Drain(t.Context(), rec, batch); err != nil {
					t.Fatalf("Drain: %v", err)
				}
			}
			if !slices.Equal(rec.ids, want) {
				t.Errorf("the store got %v, want each of %v once and in order", rec.ids, want)
			}
			if n := spoolLineCount(t, path); n != 0 || daemon.Lines() != 0 {
				t.Errorf("after the drain: %d lines on disk, gauge %d, want 0 and 0", n, daemon.Lines())
			}
			add(daemon)
			if daemon.Lines() != 1 {
				t.Errorf("gauge after one more append = %d, want 1", daemon.Lines())
			}
		})
	}
}

// spoolPair opens one spool twice, as wardynd and a maintenance command do.
func spoolPair(t *testing.T) (path string, daemon, other *AuditSpool) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "audit-spool.jsonl")
	daemon, err := NewAuditSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	if other, err = NewAuditSpool(path); err != nil {
		t.Fatal(err)
	}
	return path, daemon, other
}

// holdSpoolLock is a process that stopped while it held the spool's lock; the returned func lets it go.
func holdSpoolLock(t *testing.T, path string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := filelock.TryLock(f); err != nil {
		t.Fatalf("take the spool's lock: %v", err)
	}
	return func() { _ = filelock.Unlock(f) }
}

// Lines another process appended are in the waiting count while the store is still down, and one tick drains
// them all once it is back, however small its passes.
func TestAuditSpoolCountsAnotherProcessesAppends(t *testing.T) {
	path, daemon, other := spoolPair(t)
	for range 3 {
		if err := other.Append(newTestEvent("credential.mint")); err != nil {
			t.Fatal(err)
		}
	}
	rec := &fakeRecorder{fail: true}
	if _, err := daemon.Drain(t.Context(), rec, 100); err == nil || daemon.Lines() != 3 {
		t.Fatalf("a pass on a store that is down: err %v, %d lines waiting; want an error and 3", err, daemon.Lines())
	}
	if err := other.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil || daemon.Lines() != 5 {
		t.Fatalf("after one append each: err %v, %d lines waiting, want 5", err, daemon.Lines())
	}
	// The other process also stopped in the middle of a line.
	if _, err := other.f.WriteString(`{"torn`); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Drain(t.Context(), rec, 100); err == nil || daemon.Lines() != 6 {
		t.Fatalf("with a torn line: err %v, %d lines waiting, want an error and 6", err, daemon.Lines())
	}
	rec.fail = false
	if n, err := daemon.drainUntilIdle(t.Context(), rec, 1); err != nil || n != 5 || daemon.Lines() != 0 || spoolFileSize(path) != 0 {
		t.Fatalf("one tick drained %d (err %v), %d lines waiting, %d bytes left; want 5, 0 and 0", n, err, daemon.Lines(), spoolFileSize(path))
	}
}

// While another process keeps the file lock, an append and a drain pass give up with an error at the bound, an
// append also when its context has ended. Nothing is written or dropped meanwhile.
func TestAuditSpoolHeldLockIsABoundedWait(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	size := spoolFileSize(path)
	release := holdSpoolLock(t, path)

	old := spoolLockWait
	t.Cleanup(func() { spoolLockWait = old })
	spoolLockWait = 20 * time.Millisecond
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, ctx := range map[string]context.Context{"live": t.Context(), "ended": ended} {
		start := time.Now()
		if err := daemon.AppendCtx(ctx, newTestEvent("run.kill")); !errors.Is(err, filelock.ErrLocked) {
			t.Errorf("append under a %s context = %v, want ErrLocked", name, err)
		}
		if waited := time.Since(start); waited < spoolLockWait {
			t.Errorf("append under a %s context gave up after %s, want the whole bound", name, waited)
		}
	}
	rec := &appendingRecorder{}
	if _, err := daemon.Drain(t.Context(), rec, 100); !errors.Is(err, filelock.ErrLocked) || len(rec.ids) != 0 {
		t.Errorf("drain past the bound = %v after %d events, want ErrLocked and none", err, len(rec.ids))
	}
	logs := captureSlog(t)
	daemon.drainTick(t.Context(), rec, 100)
	if !strings.Contains(logs.String(), "another process holds the spool's file lock") {
		t.Errorf("a deferred tick does not name the held lock: %s", logs.String())
	}
	if spoolFileSize(path) != size || daemon.Lines() != 1 {
		t.Errorf("the spool holds %d bytes and %d lines, want the %d and 1 it had", spoolFileSize(path), daemon.Lines(), size)
	}

	release()
	if err := daemon.AppendCtx(ended, newTestEvent("run.kill")); err != nil {
		t.Errorf("append to a free spool with an ended context: %v", err)
	}
	if n, err := daemon.Drain(t.Context(), rec, 100); err != nil || n != 2 || daemon.Lines() != 0 {
		t.Errorf("drain once the lock is free: %d events, err %v, %d lines waiting; want 2 and 0", n, err, daemon.Lines())
	}
}

// poisonAppendingRecorder is appendingRecorder with the action poison refused.
type poisonAppendingRecorder struct{ appendingRecorder }

func (r *poisonAppendingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == "poison" {
		return errors.New("refused")
	}
	return r.appendingRecorder.Record(ctx, ev)
}

// A pass that replayed its window and then cannot have the lock keeps every line, and does not set the refused one
// aside, so the next pass does that once.
func TestAuditSpoolPassThatCannotRetireKeepsItsLines(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	for _, action := range []string{"poison", "good"} {
		if err := daemon.Append(newTestEvent(action)); err != nil {
			t.Fatal(err)
		}
	}
	rec := &poisonAppendingRecorder{}
	for range spoolPoisonAttempts - 1 {
		_, _ = daemon.Drain(t.Context(), rec, 100)
	}
	old := spoolLockWait
	t.Cleanup(func() { spoolLockWait = old })
	spoolLockWait = 20 * time.Millisecond
	// The last strike's pass proves the store up with the line behind, then finds the lock held.
	var release func()
	rec.during = func() { release = holdSpoolLock(t, path) }
	if _, err := daemon.Drain(t.Context(), rec, 100); !errors.Is(err, filelock.ErrLocked) {
		t.Fatalf("Drain with the lock held after the replay = %v, want ErrLocked", err)
	}
	if spoolLineCount(t, path) != 2 || daemon.Lines() != 2 || daemon.Quarantined() != 0 {
		t.Fatalf("%d lines on disk, %d waiting, %d set aside; want 2, 2 and 0", spoolLineCount(t, path), daemon.Lines(), daemon.Quarantined())
	}
	release()
	if _, err := daemon.drainUntilIdle(t.Context(), rec, 100); err != nil {
		t.Fatalf("the next tick: %v", err)
	}
	if spoolLineCount(t, path) != 0 || daemon.Lines() != 0 || spoolLineCount(t, path+".quarantine") != 1 {
		t.Errorf("%d lines on disk, %d waiting, %d set aside; want 0, 0 and 1",
			spoolLineCount(t, path), daemon.Lines(), spoolLineCount(t, path+".quarantine"))
	}
}

// poisonRefusingRecorder is appendingRecorder with every poison event refused after during ran.
type poisonRefusingRecorder struct{ appendingRecorder }

func (r *poisonRefusingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action != "poison" {
		return r.appendingRecorder.Record(ctx, ev)
	}
	if r.during != nil {
		r.during()
		r.during = nil
	}
	return errors.New("refused")
}

// failStatSpool makes the nth size lookup of the spool fail, and gives a func that ends the fault.
func failStatSpool(t *testing.T, nth int) (heal func()) {
	t.Helper()
	real, calls := statSpool, 0
	heal = func() { statSpool = real }
	t.Cleanup(heal)
	statSpool = func(name string) (os.FileInfo, error) {
		if calls++; calls == nth {
			return nil, errors.New("stat fault")
		}
		return real(name)
	}
	return heal
}

// A pass that drops a torn line behind a held-back one rewrites the file. Whichever lookup of its size fails,
// the row another process appended behind the window stays in the spool.
func TestAuditSpoolRewriteKeepsTheTailWhenItsSizeCannotBeRead(t *testing.T) {
	for nth := 1; nth <= 4; nth++ {
		path, daemon, other := spoolPair(t)
		if err := daemon.Append(newTestEvent("poison")); err != nil {
			t.Fatal(err)
		}
		if _, err := daemon.f.WriteString("{torn\n"); err != nil {
			t.Fatal(err)
		}
		if err := daemon.Append(newTestEvent("poison")); err != nil {
			t.Fatal(err)
		}
		rec := &poisonRefusingRecorder{}
		for range spoolPoisonAttempts - 1 {
			_, _ = daemon.Drain(t.Context(), rec, 100)
		}
		late := newTestEvent("credential.mint")
		rec.during = func() {
			if err := other.Append(late); err != nil {
				_ = other.Append(late) // the fault hit this append, which said so
			}
		}
		heal := failStatSpool(t, nth)
		_, _ = daemon.Drain(t.Context(), rec, 100)
		heal()
		if rec.during != nil {
			_ = other.Append(late) // the fault ended the pass before its replay
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), late.ID.String()) {
			t.Errorf("size lookup %d failed: the row behind the window is gone from the spool: %q", nth, data)
		}
	}
}

// A process whose spool was rewritten since its last append must not report a row as kept while it cannot tell
// which file it has open.
func TestAuditSpoolAppendRefusesAFileItCannotIdentify(t *testing.T) {
	path, daemon, other := spoolPair(t)
	for range 3 {
		if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := daemon.Drain(t.Context(), &appendingRecorder{}, 2); err != nil { // rewrites the file
		t.Fatal(err)
	}
	ev := newTestEvent("credential.mint")
	heal := failStatSpool(t, 1)
	if err := other.Append(ev); err == nil {
		t.Error("an append to a file that may be the replaced one was reported as kept")
	}
	heal()
	if err := other.Append(ev); err != nil {
		t.Fatalf("append once the file can be identified: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Count(string(data), ev.ID.String()) != 1 {
		t.Errorf("the spool holds %q (err %v), want the event once", data, err)
	}
}

// A torn line, and then another process's lines while the pass replays: the newline it ends the torn line with is
// a line of its own to the next pass, and is not one of the waiting events.
func TestAuditSpoolCountsLinesBehindATornOneItRetired(t *testing.T) {
	_, daemon, other := spoolPair(t)
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.f.WriteString(`{"torn`); err != nil {
		t.Fatal(err)
	}
	rec := &appendingRecorder{during: func() {
		for range 2 {
			if err := other.Append(newTestEvent("credential.mint")); err != nil {
				t.Error(err)
			}
		}
	}}
	if _, err := daemon.Drain(t.Context(), rec, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Drain(t.Context(), &fakeRecorder{fail: true}, 100); err == nil || daemon.Lines() != 2 {
		t.Fatalf("a pass the store refused: err %v, %d lines waiting; want an error and 2", err, daemon.Lines())
	}
	if _, err := daemon.drainUntilIdle(t.Context(), rec, 100); err != nil || len(rec.ids) != 3 || daemon.Lines() != 0 {
		t.Errorf("the next tick: err %v, %d events in the store, %d lines waiting; want 3 and 0", err, len(rec.ids), daemon.Lines())
	}
}

// While the spool cannot be read back its count is not 0, whatever is appended meanwhile, and it is right again
// at the first lock under which the spool can be read.
func TestAuditSpoolRecountsOnceItCanBeRead(t *testing.T) {
	path, daemon, other := spoolPair(t)
	for range 2 {
		if err := other.Append(newTestEvent("credential.mint")); err != nil {
			t.Fatal(err)
		}
	}
	readable := daemon.f
	blind, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer blind.Close()
	daemon.f = blind
	if daemon.seed(spoolFileSize(path)); daemon.Lines() == 0 {
		t.Error("a spool that holds 2 lines nobody could count reports 0 waiting")
	}
	long := newTestEvent("credential.mint")
	long.Target = strings.Repeat("x", 4096) // longer than both lines before it
	if err := daemon.Append(long); err != nil {
		t.Fatal(err)
	}
	daemon.f = readable
	// Five, not four: the append that could not read the last byte put an empty line before its own.
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil || daemon.Lines() != 5 {
		t.Errorf("once the spool can be read: err %v, %d lines waiting, want 5", err, daemon.Lines())
	}
	if _, err := daemon.Drain(t.Context(), &appendingRecorder{}, 100); err != nil || daemon.Lines() != 0 {
		t.Errorf("after a drain: err %v, %d lines waiting, want 0", err, daemon.Lines())
	}
}

// A pass whose deadline ran out during its replay does not wait for a held lock on top of it.
func TestAuditSpoolRetireWaitEndsWithThePass(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	old := spoolDrainDeadline
	t.Cleanup(func() { spoolDrainDeadline = old })
	spoolDrainDeadline = 50 * time.Millisecond
	rec := &appendingRecorder{during: func() { holdSpoolLock(t, path) }}
	start := time.Now()
	if _, err := daemon.Drain(t.Context(), rec, 100); !errors.Is(err, filelock.ErrLocked) || daemon.Lines() != 1 {
		t.Errorf("Drain = %v with %d lines waiting, want ErrLocked and 1", err, daemon.Lines())
	}
	if waited := time.Since(start); waited >= spoolLockWait {
		t.Errorf("the pass kept the spool for %s, want its own deadline and no lock wait after it", waited)
	}
}

// spoolDrained drains sp and fails the test unless exactly want landed, in that order, and nothing is left.
func spoolDrained(t *testing.T, sp *AuditSpool, want ...types.AuditEvent) {
	t.Helper()
	var ids []uuid.UUID
	for _, ev := range want {
		ids = append(ids, ev.ID)
	}
	rec := &appendingRecorder{}
	if _, err := sp.Drain(t.Context(), rec, 100); err != nil || !slices.Equal(rec.ids, ids) {
		t.Errorf("drained %v (err %v), want %v", rec.ids, err, ids)
	}
	if size := spoolFileSize(sp.path); sp.Lines() != 0 || size != 0 {
		t.Errorf("%d lines waiting and %d bytes in the file after the drain, want none", sp.Lines(), size)
	}
}

// A spool file deleted while the daemon has it open is made again with what waited in it, another process's line
// too, and without what was replayed already. The directory sync it owes is tried again.
func TestAuditSpoolDeletedFileIsMadeAgain(t *testing.T) {
	path, daemon, other := spoolPair(t)
	if err := daemon.Append(newTestEvent("run.create")); err != nil {
		t.Fatal(err)
	}
	if n, err := daemon.Drain(t.Context(), &appendingRecorder{}, 100); n != 1 || err != nil {
		t.Fatalf("Drain = %d, %v", n, err)
	}
	mint, kill := newTestEvent("credential.mint"), newTestEvent("run.kill")
	if err := other.Append(mint); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	logs, syncs := captureSlog(t), 0
	spoolDirSyncs(t, func(string) error {
		if syncs++; syncs == 1 {
			return syscall.EIO
		}
		return nil
	})
	if err := daemon.Append(kill); err != nil {
		t.Fatalf("append after the file was deleted: %v", err)
	}
	if !strings.Contains(logs.String(), "the audit spool file was deleted") || daemon.Lines() != 2 {
		t.Errorf("%d lines waiting, want 2; log: %s", daemon.Lines(), logs.String())
	}
	if syncs != 2 || daemon.dirUnsynced {
		t.Errorf("%d directory syncs, still owed %v; want the failed one tried again", syncs, daemon.dirUnsynced)
	}
	spoolDrained(t, daemon, mint, kill)
	after := newTestEvent("run.create")
	if err := other.Append(after); err != nil {
		t.Fatal(err)
	}
	spoolDrained(t, daemon, after)
}

// A file deleted after the append looked for it is made again with the new line in it, and one replaced by another
// file fails the append.
func TestAuditSpoolFileDeletedDuringAnAppend(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		path, daemon, _ := spoolPair(t)
		old, looks := statSpool, 0
		t.Cleanup(func() { statSpool = old })
		statSpool = func(p string) (os.FileInfo, error) {
			if looks++; looks == 2 {
				if err := os.Remove(p); err != nil {
					t.Error(err)
				}
				if replaced {
					if err := os.WriteFile(p, nil, 0o600); err != nil {
						t.Error(err)
					}
				}
			}
			return old(p)
		}
		ev := newTestEvent("run.kill")
		if err := daemon.Append(ev); (err != nil) != replaced {
			t.Errorf("replaced %v: Append = %v", replaced, err)
		}
		statSpool = old
		if replaced {
			continue
		}
		if data, err := os.ReadFile(path); err != nil || strings.Count(string(data), ev.ID.String()) != 1 {
			t.Errorf("the spool holds %q (err %v), want the event once", data, err)
		}
		spoolDrained(t, daemon, ev)
	}
}

// An append whose file is deleted under it, and whose name another process takes before the copy is published, fails.
func TestAuditSpoolRestoreFindsAnotherSpool(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("run.create")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".restore-1", nil, 0o600); err != nil { // an interrupted restore's
		t.Fatal(err)
	}
	if err := daemon.restoreDeleted(daemon.counted); !errors.Is(err, errSpoolReplaced) {
		t.Errorf("restoreDeleted beside a spool at the path = %v, want errSpoolReplaced", err)
	}
	left, err := filepath.Glob(path + ".restore-*")
	if err != nil || len(left) != 1 {
		t.Errorf("staging files %q (err %v), want the interrupted one alone", left, err)
	}
	if daemon.Lines() != 1 {
		t.Errorf("%d lines waiting, want the spool untouched with 1", daemon.Lines())
	}
}

// An append that cannot read the spool's last byte puts a newline first, so a torn tail does not take the event
// with it, and the count is right again once the file can be read.
func TestAuditSpoolAppendWhenTheLastByteCannotBeRead(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := os.WriteFile(path, []byte(`{"id":"torn`), 0o600); err != nil {
		t.Fatal(err)
	}
	readable := daemon.f
	unreadable, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unreadable.Close()
	daemon.f = unreadable
	ev := newTestEvent("run.kill")
	if err := daemon.Append(ev); err != nil {
		t.Fatal(err)
	}
	daemon.f = readable
	spoolDrained(t, daemon, ev)
	if daemon.Lines() != 0 {
		t.Errorf("%d lines waiting after the drain, want 0", daemon.Lines())
	}
}

// A pass that empties or rewrites the spool leaves another file that took its place alone.
func TestAuditSpoolRewriteLeavesAnotherFileAlone(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("run.create")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("another process's line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := daemon.reclaimAll(daemon.counted); err != nil {
		t.Errorf("reclaimAll: %v", err)
	}
	if err := daemon.compact(nil, 0, 0); !errors.Is(err, errSpoolReplaced) {
		t.Errorf("compact = %v, want errSpoolReplaced", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "another process's line\n" {
		t.Errorf("the other file holds %q (err %v), want its line", data, err)
	}
}

// Another daemon that drains the spool empties it in place, and what it appends can grow past what this one had
// read. This one reads the new content from the start, and skips none of it.
func TestAuditSpoolEmptiedAndGrownPastTheOldSize(t *testing.T) {
	_, daemon, other := spoolPair(t)
	first, second, third := newTestEvent("run.create"), newTestEvent("credential.mint"), newTestEvent("run.kill")
	if err := daemon.Append(first); err != nil {
		t.Fatal(err)
	}
	rec := &appendingRecorder{during: func() {
		if _, err := other.Drain(t.Context(), &appendingRecorder{}, 100); err != nil {
			t.Errorf("the other daemon's Drain: %v", err)
		}
		for _, ev := range []types.AuditEvent{second, third} {
			if err := other.Append(ev); err != nil {
				t.Errorf("Append: %v", err)
			}
		}
	}}
	for range 3 {
		if _, err := daemon.Drain(t.Context(), rec, 100); err != nil {
			t.Fatalf("Drain: %v", err)
		}
	}
	if want := []uuid.UUID{first.ID, second.ID, third.ID}; !slices.Equal(rec.ids, want) {
		t.Errorf("the store got %v, want %v", rec.ids, want)
	}
}

// A spool deleted and made again by another process before this one next takes the lock takes the waiting events
// with it, and says how much waited.
func TestAuditSpoolReplacedWithEventsWaitingSaysSo(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("run.create")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAuditSpool(path); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	if err := daemon.Append(newTestEvent("run.kill")); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); !strings.Contains(got, "took the audit spool's place") || !strings.Contains(got, "waiting_bytes=") {
		t.Errorf("log = %q, want the loss and the waiting byte count", got)
	}
}

// halfReplayed is spoolPair over a spool of three lines of one length, the first replayed and the cursor behind it.
func halfReplayed(t *testing.T) (path string, daemon, other *AuditSpool) {
	t.Helper()
	path, daemon, other = spoolPair(t)
	spoolAppend(t, daemon, 3)
	if n, err := daemon.Drain(t.Context(), &appendingRecorder{}, 1); err != nil || n != 1 || daemon.consumed == 0 {
		t.Fatalf("Drain = %d, %v with the cursor at %d; want 1 and a cursor behind the first line", n, err, daemon.consumed)
	}
	return path, daemon, other
}

// spoolAppend appends n events whose lines have one length.
func spoolAppend(t *testing.T, sp *AuditSpool, n int) (evs []types.AuditEvent) {
	t.Helper()
	for range n {
		ev := newTestEvent("credential.mint")
		if err := sp.Append(ev); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	return evs
}

// spoolRefilled empties the spool through sp and appends n new events.
func spoolRefilled(t *testing.T, sp *AuditSpool, n int) []types.AuditEvent {
	t.Helper()
	if _, err := sp.drainUntilIdle(t.Context(), &appendingRecorder{}, 100); err != nil || spoolFileSize(sp.path) != 0 {
		t.Fatalf("drain: %v, %d bytes left", err, spoolFileSize(sp.path))
	}
	return spoolAppend(t, sp, n)
}

// A process reads the cursor as it opens the spool, with no lock. Another one that empties the spool and fills it to
// the same size before the first lock costs no line.
func TestAuditSpoolRefilledWhileItIsOpened(t *testing.T) {
	path, _, other := halfReplayed(t)
	opened, err := NewAuditSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	if opened.consumed == 0 || opened.markAt != 0 {
		t.Fatalf("cursor %d, mark at %d; want the saved cursor and no mark taken without the lock", opened.consumed, opened.markAt)
	}
	spoolDrained(t, opened, spoolRefilled(t, other, 3)...)
}

// A spool emptied and filled again by another process, then deleted, is made again whole: the cursor of the old
// content does not hide the start of the new one, whether it is shorter or as long as the old one.
func TestAuditSpoolRefilledThenDeletedIsMadeAgainWhole(t *testing.T) {
	for _, n := range []int{1, 3} {
		path, daemon, other := halfReplayed(t)
		want := spoolRefilled(t, other, n)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		spoolDrained(t, daemon, want...)
	}
}

// A refill as long as the old content, whose long last line reads the same past its id, is read from its start: after
// it, after it was deleted too, and when it lands during a pass.
func TestAuditSpoolRefilledWithTheSameLongLastLine(t *testing.T) {
	fill := func(sp *AuditSpool) []types.AuditEvent {
		evs := spoolAppend(t, sp, 2)
		long := newTestEvent("credential.mint")
		long.Target = strings.Repeat("x", 2*spoolCursorAnchor)
		if err := sp.Append(long); err != nil {
			t.Fatal(err)
		}
		return append(evs, long)
	}
	for _, when := range []string{"kept", "deleted", "during a pass"} {
		t.Run(when, func(t *testing.T) {
			path, daemon, other := spoolPair(t)
			fill(daemon)
			if n, err := daemon.Drain(t.Context(), &appendingRecorder{}, 1); err != nil || n != 1 || daemon.consumed == 0 {
				t.Fatalf("Drain = %d, %v with the cursor at %d; want 1 and a cursor behind the first line", n, err, daemon.consumed)
			}
			size := spoolFileSize(path)
			var fresh []types.AuditEvent
			refill := func() {
				spoolRefilled(t, other, 0)
				if fresh = fill(other); spoolFileSize(path) != size {
					t.Errorf("the refill has %d bytes, want the %d of the old content", spoolFileSize(path), size)
				}
			}
			if when == "during a pass" {
				if _, err := daemon.Drain(t.Context(), &appendingRecorder{during: refill}, 100); err != nil {
					t.Fatal(err)
				}
			} else {
				refill()
			}
			if when == "deleted" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			spoolDrained(t, daemon, fresh...)
		})
	}
}

// When the start of the spool could not be read as a pass let go of the lock, and another process emptied and filled
// it during the replay, the pass retires none of the new lines.
func TestAuditSpoolRefilledDuringAPassWithNoMark(t *testing.T) {
	_, daemon, other := spoolPair(t)
	old := spoolAppend(t, daemon, 3)
	var fresh []types.AuditEvent
	rec := &appendingRecorder{during: func() {
		daemon.markAt = 0 // as markStart leaves it after a failed read
		fresh = spoolRefilled(t, other, 3)
	}}
	if n, err := daemon.Drain(t.Context(), rec, 100); err != nil || n != len(old) {
		t.Fatalf("Drain = %d, %v", n, err)
	}
	spoolDrained(t, daemon, fresh...)
}

// spoolRecorderOnce takes max events and refuses any more, so lines replayed again end the drain.
type spoolRecorderOnce struct {
	appendingRecorder
	max int
}

func (r *spoolRecorderOnce) Record(ctx context.Context, ev types.AuditEvent) error {
	if len(r.ids) >= r.max {
		return errors.New("replayed again")
	}
	return r.appendingRecorder.Record(ctx, ev)
}

// While the start of the spool cannot be read, at every read or only as a pass lets go of the lock, the pass retires
// nothing and the tick ends instead of replaying the same lines at once. They are retired once it can be read.
func TestAuditSpoolUnreadableStartEndsTheTick(t *testing.T) {
	was := spoolStart
	t.Cleanup(func() { spoolStart = was })
	for name, tc := range map[string]struct {
		fails func(read int) bool
		want  error
	}{
		"always":       {func(int) bool { return true }, errSpoolStartUnread},
		"now and then": {func(read int) bool { return read%4 == 2 }, nil}, // the second read of a pass is the first unlock's
	} {
		t.Run(name, func(t *testing.T) {
			_, daemon, _ := spoolPair(t)
			evs := spoolAppend(t, daemon, 3)
			read := 0
			spoolStart = func(f io.ReaderAt, size, cursor int64) (sum [sha256.Size]byte, ok bool) {
				if read++; tc.fails(read) {
					return sum, false
				}
				return was(f, size, cursor)
			}
			rec := &spoolRecorderOnce{max: len(evs)}
			if n, err := daemon.drainUntilIdle(t.Context(), rec, 100); !errors.Is(err, tc.want) || n != len(evs) || daemon.Lines() != len(evs) {
				t.Fatalf("drainUntilIdle = %d, %v with %d lines waiting; want %d replayed once, %v and all of them waiting", n, err, daemon.Lines(), len(evs), tc.want)
			}
			spoolStart = was
			spoolDrained(t, daemon, evs...)
		})
	}
}

// A refill as long as the old content that repeats its long first line, as a retried append does, is read whole: when
// it lands during a pass, and when it lands after one that moved the cursor.
func TestAuditSpoolRefilledWithTheSameLongFirstLine(t *testing.T) {
	long := func(times int) types.AuditEvent {
		ev := newTestEvent("credential.mint")
		ev.Target = strings.Repeat("x", times*spoolCursorAnchor)
		return ev
	}
	first := long(2)
	fill := func(sp *AuditSpool) []types.AuditEvent {
		evs := []types.AuditEvent{first, newTestEvent("credential.mint"), long(8)}
		for _, ev := range evs {
			if err := sp.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		return evs
	}
	for _, during := range []bool{true, false} {
		path, daemon, other := spoolPair(t)
		fill(daemon)
		size := spoolFileSize(path)
		var fresh []types.AuditEvent
		refill := func() {
			spoolRefilled(t, other, 0)
			if fresh = fill(other); spoolFileSize(path) != size {
				t.Errorf("the refill has %d bytes, want the %d of the old content", spoolFileSize(path), size)
			}
		}
		rec := &appendingRecorder{}
		if during {
			rec.during = refill
		}
		if n, err := daemon.Drain(t.Context(), rec, 2); err != nil || n != 2 || (daemon.consumed == 0) != during {
			t.Fatalf("during %v: Drain = %d, %v with the cursor at %d", during, n, err, daemon.consumed)
		}
		if !during {
			refill()
		}
		spoolDrained(t, daemon, fresh...)
	}
}

// The spool is emptied or rewritten only once its saved cursor is taken back. While that fails the file stays as it is
// and the pass ends; a cursor that cannot be written but can be deleted does not keep a full volume from draining.
func TestAuditSpoolKeepsTheFileWhenTheCursorCannotBeReset(t *testing.T) {
	for _, tc := range []struct {
		name, blocked string
		batch         int
		kept          bool
	}{
		{"emptied", ".consumed", 3, true},
		{"rewritten", ".consumed", 2, true},
		{"emptied, cursor deleted", ".consumed.tmp", 3, false},
		{"rewritten, cursor deleted", ".consumed.tmp", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, daemon, _ := spoolPair(t)
			evs := spoolAppend(t, daemon, 4)
			if _, err := daemon.Drain(t.Context(), &appendingRecorder{}, 1); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// A directory with something in it is neither written over nor deleted.
			if err := os.Remove(path + tc.blocked); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(path+tc.blocked, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
			n, err := daemon.Drain(t.Context(), &appendingRecorder{}, tc.batch)
			after, rerr := os.ReadFile(path)
			if n != tc.batch || rerr != nil || (err != nil) != tc.kept || bytes.Equal(before, after) != tc.kept {
				t.Fatalf("Drain = %d, %v with the file kept %v (%v); want %d and the file kept %v",
					n, err, bytes.Equal(before, after), rerr, tc.batch, tc.kept)
			}
			next := daemon
			if !tc.kept { // a restart reads the saved cursor
				if next, err = NewAuditSpool(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.RemoveAll(path + tc.blocked); err != nil {
				t.Fatal(err)
			}
			spoolDrained(t, next, evs[1+tc.batch:]...)
		})
	}
}

// Another process's compaction is not reported as a lost spool: what waited is in the new file.
func TestAuditSpoolCompactedByAnotherProcessIsNoLoss(t *testing.T) {
	_, daemon, other := spoolPair(t)
	evs := spoolAppend(t, daemon, 4)
	middle := spoolAppend(t, other, 1)
	logs := captureSlog(t)
	if n, err := daemon.Drain(t.Context(), &appendingRecorder{}, 3); err != nil || n != 3 || daemon.consumed != 0 {
		t.Fatalf("Drain = %d, %v with the cursor at %d; want 3 and a compacted file", n, err, daemon.consumed)
	}
	last := spoolAppend(t, other, 1)
	if strings.Contains(logs.String(), "took the audit spool's place") {
		t.Errorf("a compaction was logged as a loss: %s", logs.String())
	}
	spoolDrained(t, other, evs[3], middle[0], last[0])
}
