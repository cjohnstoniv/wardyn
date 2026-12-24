// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// strandedWriteStore is the boot reconcile double with a scripted watcher heartbeat read and a count of the
// conditional end a sweep may make of a run it judged stranded.
type strandedWriteStore struct {
	*bootReconcileStore
	freshErr error
	// execAfter, when set, is the exec id GetRun reports: the dispatcher's publish landed after the claim.
	execAfter string
	mu        sync.Mutex
	stranded  int
}

func (s *strandedWriteStore) RunWatcherFresh(context.Context, uuid.UUID, time.Duration) (bool, error) {
	return false, s.freshErr
}

func (s *strandedWriteStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.bootReconcileStore.GetRun(ctx, id)
	if s.execAfter != "" {
		run.AgentExecID = s.execAfter
	}
	return run, err
}

func (s *strandedWriteStore) UpdateRunStateIfStranded(_ context.Context, _ uuid.UUID, _, to types.RunState, _, _ string, _ bool, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stranded++
	s.bootReconcileStore.mu.Lock()
	defer s.bootReconcileStore.mu.Unlock()
	s.bootReconcileStore.toState, s.bootReconcileStore.transitioned = to, true
	return true, nil
}

// wrote reports whether any state write was made: the plain CAS or the conditional end.
func (s *strandedWriteStore) wrote() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, plain := s.bootReconcileStore.finalTransition()
	return plain || s.stranded > 0
}

func undispatchedRun() types.AgentRun {
	old := time.Now().UTC().Add(-2 * undispatchedGrace)
	return types.AgentRun{
		ID: uuid.New(), CreatedAt: old, UpdatedAt: old, CreatedBy: "t@example.com",
		Agent: "claude-code", ConfinementClass: types.CC1, State: types.RunPending, RunnerTarget: "docker",
	}
}

// TestFinalizeUndispatchedRuns_AnUnreadableWatcherDefers: a heartbeat that cannot be read is not a stale
// watcher, so the run is left for a later pass; a heartbeat read as stale finalizes it.
func TestFinalizeUndispatchedRuns_AnUnreadableWatcherDefers(t *testing.T) {
	for _, c := range []struct {
		name     string
		freshErr error
		want     bool
	}{
		{"unreadable", errors.New("read failed"), false},
		{"stale", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			fake := &strandedWriteStore{bootReconcileStore: &bootReconcileStore{run: undispatchedRun()}, freshErr: c.freshErr}
			cfg := baseTestConfig(h, fake)
			cfg.Runner = &fakeRunner{}
			cfg.Broker = h.broker
			srv := testServer(t, cfg)
			if err := srv.finalizeUndispatchedRuns(context.Background()); err != nil {
				t.Fatalf("finalizeUndispatchedRuns: %v", err)
			}
			if got := fake.wrote(); got != c.want {
				t.Errorf("a state write was made = %v, want %v", got, c.want)
			}
		})
	}
}

// watcherErrStore is the sandbox sweep's store with a heartbeat read that fails.
type watcherErrStore struct {
	*sandboxOrphanStore
	err error
}

func (s *watcherErrStore) RunWatcherFresh(context.Context, uuid.UUID, time.Duration) (bool, error) {
	return false, s.err
}
func (s *watcherErrStore) ClaimStaleRunWatchers(context.Context, string, time.Duration, []uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}
func (s *watcherErrStore) HeartbeatRunWatcher(context.Context, uuid.UUID, string) error { return nil }

// TestSweepOrphanedSandboxes_AnUnreadableWatcherKeepsTheSandbox: a live run with no sandbox reference whose
// heartbeat cannot be read keeps its labelled sandbox, and the sweep reports the read error.
func TestSweepOrphanedSandboxes_AnUnreadableWatcherKeepsTheSandbox(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	readErr := errors.New("read failed")
	st := &watcherErrStore{
		sandboxOrphanStore: &sandboxOrphanStore{runs: []types.AgentRun{{ID: runID, State: types.RunRunning, SandboxRef: ""}}},
		err:                readErr,
	}
	rn := &sandboxOrphanRunner{fakeRunner: &fakeRunner{}, live: []uuid.UUID{runID}}
	cfg := baseTestConfig(h, st)
	cfg.Runner = rn
	srv := New(cfg)

	err := srv.sweepOrphanedSandboxes(context.Background())
	if len(rn.tornDown) != 0 {
		t.Errorf("the sandbox of a run whose heartbeat could not be read was removed: %v", rn.tornDown)
	}
	if !errors.Is(err, readErr) {
		t.Errorf("sweepOrphanedSandboxes = %v, want an error wrapping the read error", err)
	}
}

// TestSweepRunWatchers_AnExecRecordedAfterTheClaimKeepsTheRun: the adoption sweep judged a task run stranded
// from the claim's snapshot, whose exec id was empty; the dispatcher then recorded the exec, so the run stays.
func TestSweepRunWatchers_AnExecRecordedAfterTheClaimKeepsTheRun(t *testing.T) {
	h := newHarness(t)
	run := execRun(t, "")
	run.Task = "t"
	fake := &strandedWriteStore{bootReconcileStore: &bootReconcileStore{run: run}, execAfter: "exec-1"}
	cfg := baseTestConfig(h, fake)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	srv := testServer(t, cfg)
	srv.strandGrace = time.Millisecond

	if err := srv.sweepRunWatchers(context.Background()); err != nil {
		t.Fatalf("sweepRunWatchers: %v", err)
	}
	srv.WaitBackground()
	if fake.wrote() {
		t.Error("a run whose dispatcher recorded its agent after the claim was ended from the stale snapshot")
	}
}

// graceStampStore is a strandedWriteStore whose lease is stamped by a live dispatcher after the claim: its
// guarded write lands only when it does not ask about the watcher's heartbeat.
type graceStampStore struct {
	*strandedWriteStore
	asked time.Duration
}

func (s *graceStampStore) UpdateRunStateIfStranded(ctx context.Context, id uuid.UUID, from, to types.RunState, ref, execID string, checkWatcher bool, staleAfter time.Duration) (bool, error) {
	s.asked = staleAfter
	if checkWatcher {
		return false, nil
	}
	return s.strandedWriteStore.UpdateRunStateIfStranded(ctx, id, from, to, ref, execID, checkWatcher, staleAfter)
}

// TestSweepRunWatchers_ADispatcherThatStampsInTheGraceKeepsItsRun: a stale lease alone does not end a run whose
// agent has not started. The end waits out the grace and asks for a heartbeat no younger than it, so a dispatcher
// that outlived a database outage keeps its run.
func TestSweepRunWatchers_ADispatcherThatStampsInTheGraceKeepsItsRun(t *testing.T) {
	h := newHarness(t)
	run := execRun(t, "")
	run.Task = "t"
	fake := &graceStampStore{strandedWriteStore: &strandedWriteStore{bootReconcileStore: &bootReconcileStore{run: run}}}
	cfg := baseTestConfig(h, fake)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	srv := testServer(t, cfg)
	srv.strandGrace = 20 * time.Millisecond

	if err := srv.sweepRunWatchers(context.Background()); err != nil {
		t.Fatalf("sweepRunWatchers: %v", err)
	}
	srv.WaitBackground()
	if fake.asked != 20*time.Millisecond {
		t.Errorf("the end asked for a heartbeat older than %s, want the grace", fake.asked)
	}
	if fake.wrote() {
		t.Error("a run whose dispatcher stamped its lease in the grace was ended")
	}
	if strandedDispatchGrace <= watcherHeartbeatInterval || strandedDispatchGrace >= watcherLeaseStaleAfter {
		t.Errorf("strandedDispatchGrace %s must lie between the heartbeat interval and the stale limit", strandedDispatchGrace)
	}
}
