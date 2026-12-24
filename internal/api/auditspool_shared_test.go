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

// While another process keeps the file lock, an append and a drain pass give up with an error, at the bound or
// when their context ends, and one writer's wait holds up no other. Nothing is written or dropped meanwhile.
func TestAuditSpoolHeldLockIsABoundedWait(t *testing.T) {
	path, daemon, _ := spoolPair(t)
	if err := daemon.Append(newTestEvent("credential.mint")); err != nil {
		t.Fatal(err)
	}
	size := spoolFileSize(path)
	release := holdSpoolLock(t, path)

	old := spoolLockWait
	t.Cleanup(func() { spoolLockWait = old })
	spoolLockWait = time.Hour
	waiting, stop := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- daemon.AppendCtx(waiting, newTestEvent("run.kill")) }()
	time.Sleep(20 * time.Millisecond) // the first writer is waiting now
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := daemon.AppendCtx(ended, newTestEvent("run.kill")); !errors.Is(err, filelock.ErrLocked) {
		t.Errorf("append with an ended context = %v, want ErrLocked", err)
	}
	stop()
	if err := <-first; !errors.Is(err, filelock.ErrLocked) {
		t.Errorf("append whose context ended = %v, want ErrLocked", err)
	}

	spoolLockWait = 20 * time.Millisecond
	if err := daemon.Append(newTestEvent("run.kill")); !errors.Is(err, filelock.ErrLocked) {
		t.Errorf("append past the bound = %v, want ErrLocked", err)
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
