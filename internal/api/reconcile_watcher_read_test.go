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

func (s *strandedWriteStore) UpdateRunStateIfStranded(_ context.Context, _ uuid.UUID, _, to types.RunState, _, _ string, _ time.Time, _ time.Duration) (bool, error) {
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
func (s *watcherErrStore) ClaimStaleRunWatchers(context.Context, string, time.Duration, []uuid.UUID) ([]types.AgentRun, time.Time, error) {
	return nil, time.Time{}, nil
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

// graceStampStore is a strandedWriteStore that keeps the lease's heartbeat. With restamp, a dispatcher that is still
// alive stamps the lease once, just after the claim.
type graceStampStore struct {
	*strandedWriteStore
	restamp   bool
	heartbeat time.Time
}

func (s *graceStampStore) ClaimStaleRunWatchers(ctx context.Context, owner string, staleAfter time.Duration, held []uuid.UUID) ([]types.AgentRun, time.Time, error) {
	runs, stamp, err := s.strandedWriteStore.ClaimStaleRunWatchers(ctx, owner, staleAfter, held)
	s.heartbeat = stamp
	if s.restamp {
		s.heartbeat = stamp.Add(time.Millisecond)
	}
	return runs, stamp, err
}

func (s *graceStampStore) UpdateRunStateIfStranded(ctx context.Context, id uuid.UUID, from, to types.RunState, ref, execID string, claimed time.Time, staleAfter time.Duration) (bool, error) {
	if !claimed.Equal(s.heartbeat) {
		return false, nil
	}
	return s.strandedWriteStore.UpdateRunStateIfStranded(ctx, id, from, to, ref, execID, claimed, staleAfter)
}

// TestSweepRunWatchers_AnyStampSinceTheClaimKeepsTheRun: a stale lease alone does not end a run whose agent has not
// started. The end waits out the grace and lands only on the heartbeat the claim wrote, so a dispatcher that stamped
// once since, however long ago by then, keeps its run, and a run nobody stamped is ended.
func TestSweepRunWatchers_AnyStampSinceTheClaimKeepsTheRun(t *testing.T) {
	for name, restamp := range map[string]bool{"stamped once": true, "never stamped": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			run := execRun(t, "")
			run.Task = "t"
			fake := &graceStampStore{restamp: restamp, strandedWriteStore: &strandedWriteStore{bootReconcileStore: &bootReconcileStore{run: run}}}
			cfg := baseTestConfig(h, fake)
			cfg.Runner = &fakeRunner{}
			cfg.Broker = h.broker
			srv := testServer(t, cfg)
			srv.strandGrace = 20 * time.Millisecond

			if err := srv.sweepRunWatchers(context.Background()); err != nil {
				t.Fatalf("sweepRunWatchers: %v", err)
			}
			srv.WaitBackground()
			if fake.wrote() == restamp {
				t.Errorf("ended = %v for a run whose dispatcher stamped since the claim = %v", fake.wrote(), restamp)
			}
		})
	}
	if strandedDispatchGrace <= 2*watcherHeartbeatInterval || strandedDispatchGrace >= watcherLeaseStaleAfter {
		t.Errorf("strandedDispatchGrace %s must lie between two heartbeat intervals and the stale limit", strandedDispatchGrace)
	}
}

// TestEndLostStart_GraceCountsFromTheClaim: a run reached late in its batch is not given a new grace, which would
// outlast the claim.
func TestEndLostStart_GraceCountsFromTheClaim(t *testing.T) {
	srv := testServer(t, baseTestConfig(newHarness(t), &bootReconcileStore{}))
	ended := make(chan struct{})
	srv.endLostStart(uuid.New(), watcherClaim{graceEnds: time.Now().Add(-time.Second)}, func(context.Context) bool {
		close(ended)
		return true
	})
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the end waited again after the claim's grace had passed")
	}
}
