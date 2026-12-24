// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil || daemon.Lines() != 4 {
		t.Errorf("once the spool can be read: err %v, %d lines waiting, want 4", err, daemon.Lines())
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

// A spool file deleted while the daemon has it open is made again: the next event is on disk under the spool's name
// and drains, and the loss of what waited is logged.
func TestAuditSpoolDeletedFileIsMadeAgain(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	ev := newTestEvent("run.kill")
	if err := daemon.Append(ev); err != nil {
		t.Fatalf("append after the file was deleted: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Count(string(data), ev.ID.String()) != 1 {
		t.Errorf("the new file holds %q (err %v), want the event once", data, err)
	}
	if !strings.Contains(logs.String(), "the audit spool file was deleted") || daemon.Lines() != 1 {
		t.Errorf("%d lines waiting, want 1; log: %s", daemon.Lines(), logs.String())
	}
	rec := &appendingRecorder{}
	if _, err := daemon.Drain(t.Context(), rec, 100); err != nil || !slices.Equal(rec.ids, []uuid.UUID{ev.ID}) {
		t.Errorf("drained %v (err %v), want the one event", rec.ids, err)
	}
}
