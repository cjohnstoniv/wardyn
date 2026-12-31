// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// strandedOnRunner leases and creates a task run on the fixture's runner, as dispatch does, and stops before its
// Exec: the server that was starting it is gone, and its last heartbeat is long past.
func (f *runnerLeaseFixture) strandedOnRunner(t *testing.T) (types.AgentRun, runnerExecution) {
	t.Helper()
	run := f.localRun(t, 0)
	e, err := f.srv.leaseRunOnRunner(f.ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.create(t, &run); err != nil {
		t.Fatal(err)
	}
	f.dispatcherGone(t, run)
	return run, e
}

func (f *runnerLeaseFixture) dispatcherGone(t *testing.T, run types.AgentRun) {
	t.Helper()
	if _, err := f.st.Pool.Exec(f.ctx, `UPDATE agent_runs SET state = 'RUNNING', watcher_heartbeat = now() - interval '5 minutes' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
}

// claimStranded is the sweep's claim of run, and endStranded the end it makes once the claim's grace has passed.
func (f *runnerLeaseFixture) claimStranded(t *testing.T) time.Time {
	t.Helper()
	runs, stamp, err := f.st.ClaimStaleRunWatchers(f.ctx, "sweep", watcherLeaseStaleAfter, f.srv.heldRunnerSessions())
	if err != nil || len(runs) != 1 {
		t.Fatalf("claimed %d runs, %v; want the stranded one", len(runs), err)
	}
	return stamp
}

func (f *runnerLeaseFixture) endStranded(run types.AgentRun, stamp time.Time) bool {
	return f.srv.reconcileFinalizeStranded(f.ctx, run.ID, types.RunFailed, "test", strandedSnapshot{ref: run.SandboxRef, claimed: stamp})
}

func (f *runnerLeaseFixture) wantState(t *testing.T, run types.AgentRun, want types.RunState) {
	t.Helper()
	got, err := f.st.GetRun(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != want {
		t.Fatalf("run is %s, want %s", got.State, want)
	}
}

// A run whose server stopped after its runner created the sandbox, and before its task was sent, is ended by the
// watcher sweep, and its sandbox is removed.
func TestPG_ARunItsRunnerWasNeverGivenTheTaskOfIsEnded(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, _ := f.strandedOnRunner(t)
	f.srv.strandGrace = time.Millisecond
	if err := f.srv.sweepRunWatchers(f.ctx); err != nil {
		t.Fatal(err)
	}
	haWait(t, 10*time.Second, "the runner removed the sandbox", func() bool { return f.fake.Called("stop", "fake-"+run.ID.String()) })
	f.wantState(t, run, types.RunFailed)
}

// A run its runner may be working on is left to its runner.
func TestPG_ARunItsRunnerMayHaveTheTaskOfIsKept(t *testing.T) {
	t.Run("the task was sent and its result lost", func(t *testing.T) {
		f := newRunnerLeaseFixture(t)
		run := f.localRun(t, 0)
		f.startedNotBound(t, &run)
		f.dispatcherGone(t, run)
		if f.endStranded(run, f.claimStranded(t)) {
			t.Error("the run was ended")
		}
		f.wantState(t, run, types.RunRunning)
	})
	t.Run("the runner is offline", func(t *testing.T) {
		f := newRunnerLeaseFixture(t)
		run, _ := f.strandedOnRunner(t)
		f.offline(t)
		if f.endStranded(run, f.claimStranded(t)) {
			t.Error("the run was ended")
		}
		f.wantState(t, run, types.RunRunning)
	})
	t.Run("an interactive run", func(t *testing.T) {
		f := newRunnerLeaseFixture(t)
		run, _ := f.strandedOnRunner(t)
		if _, err := f.st.Pool.Exec(f.ctx, `UPDATE agent_runs SET interactive = true WHERE id = $1`, run.ID); err != nil {
			t.Fatal(err)
		}
		if f.endStranded(run, f.claimStranded(t)) {
			t.Error("the run was ended")
		}
		f.wantState(t, run, types.RunRunning)
	})
	t.Run("the task is sent after the claim", func(t *testing.T) {
		f := newRunnerLeaseFixture(t)
		run, e := f.strandedOnRunner(t)
		stamp := f.claimStranded(t)
		if _, err := f.srv.dispatchedGeneration(e.bind(f.ctx), f.rn.ID, e.operation, run.SandboxRef); err != nil {
			t.Fatal(err)
		}
		if f.endStranded(run, stamp) { // the runner has not received the task yet, so it answers that it has none
			t.Error("the run was ended")
		}
		f.wantState(t, run, types.RunRunning)
	})
}

// Once the run is ended, a dispatcher that wakes up sends its task nowhere.
func TestPG_ATaskIsNotSentForAnEndedRun(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, e := f.strandedOnRunner(t)
	if !f.endStranded(run, f.claimStranded(t)) {
		t.Fatal("the run was not ended")
	}
	if _, err := f.srv.dispatchedGeneration(e.bind(f.ctx), f.rn.ID, e.operation, run.SandboxRef); !errors.Is(err, errRunnerExecutionUnbound) {
		t.Errorf("the task's generation after the end = %v, want it refused", err)
	}
}
