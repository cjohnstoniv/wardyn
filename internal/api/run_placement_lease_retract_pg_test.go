// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// withoutTable runs fn while table is renamed away, so every statement on it fails.
func (f *runnerLeaseFixture) withoutTable(t *testing.T, table string, fn func()) {
	t.Helper()
	if _, err := f.st.Pool.Exec(f.ctx, `ALTER TABLE `+table+` RENAME TO `+table+`_hidden`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.st.Pool.Exec(f.ctx, `ALTER TABLE `+table+`_hidden RENAME TO `+table); err != nil {
			t.Fatal(err)
		}
	}()
	fn()
}

// revivable is a RUNNING run on the fixture's runner whose agent was started under a bound G1, with its recording
// sealed at part 3, as a run whose stopped agent's final upload landed.
func (f *runnerLeaseFixture) revivable(t *testing.T) (types.AgentRun, store.RunnerExecution) {
	t.Helper()
	run := f.localRun(t, 0)
	f.running(t, &run, nil)
	f.placed(t, &run)
	if err := sealRecordingAt(f.ctx, f.st, run.ID, 3); err != nil {
		t.Fatal(err)
	}
	return run, f.execution(t, run)
}

// startedOnce checks that a revive's Start went through after the failures before it: a new Start generation bound,
// the recording opened, one start on the runner.
func (f *runnerLeaseFixture) startedOnce(t *testing.T, run types.AgentRun, g1 store.RunnerExecution) {
	t.Helper()
	if err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); err != nil {
		t.Fatalf("the revive after the failure: %v", err)
	}
	if cur := f.execution(t, run); cur.Generation == g1.Generation || cur.Operation != runnerwire.MethodStart || cur.ExecID != runner.MainProcessExecID {
		t.Fatalf("execution after the revive = %+v, want a new Start generation bound", cur)
	}
	if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || sealed {
		t.Fatalf("sealed after the revive = %v, %v; want the cast opened", sealed, err)
	}
	if n := f.startCalls(run.ID); n != 1 {
		t.Fatalf("start calls = %d, want 1: %v", n, f.fake.Calls)
	}
}

// A revive whose lease cannot read the run's outage terms, or whose opening of the run's recording fails, writes no
// execution generation and starts nothing: the terms are read among the lease's checks, before the recording is opened,
// and the recording is opened before the generation is written. A failed terms read leaves the recording's seal, so
// the run's output keeps its flushed mark. The next revive of the same run starts its agent.
func TestPG_RunnerLease_FailedLeasePreparationLeavesTheRunStartable(t *testing.T) {
	for _, table := range []string{"run_outage_terms", "run_recording_seals"} {
		t.Run(table, func(t *testing.T) {
			f := newRunnerLeaseFixture(t)
			run, g1 := f.revivable(t)
			f.withoutTable(t, table, func() {
				if err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); err == nil {
					t.Fatalf("the revive started with %s unreadable", table)
				}
			})
			if cur := f.execution(t, run); cur != g1 {
				t.Fatalf("execution after the failed revive = %+v, want G1 %+v as it was", cur, g1)
			}
			if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || !sealed {
				t.Fatalf("sealed after the failed revive = %v, %v; want the seal kept", sealed, err)
			}
			if n := f.startCalls(run.ID); n != 0 {
				t.Fatalf("start calls after the failed revive = %d, want 0", n)
			}
			f.startedOnce(t, run, g1)
		})
	}
}

// A revive whose lease could not be sent (a session with no replay room) wrote its generation and then took it back:
// no Start carried it, so G1 is the run's execution again and the next revive, on a session that answers, starts
// the agent.
func TestPG_RunnerLease_UnsentLeaseGenerationIsTakenBack(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	f.mute(t)
	// The mute session is held here, so the lease's checks pass and its generation is written before the send fails.
	switch err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); {
	case err == nil:
		t.Fatal("a revive's lease went through a session with no replay room")
	case errors.Is(err, errRunnerNotReady):
		t.Fatalf("the revive was refused before its send (%v): the mute session is not held", err)
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the unsent lease = %+v, want G1 %+v put back", cur, g1)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls after the unsent lease = %d, want 0", n)
	}
	// A session that answers again: its READY re-lease reaching the runner shows it, not the mute one, is attached.
	f.disconnect()
	before := f.leaseFramesOf(run.ID)
	f.disconnect = f.connect(t)
	for deadline := time.Now().Add(10 * time.Second); f.leaseFramesOf(run.ID) == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new session never re-leased the run")
		}
	}
	f.startedOnce(t, run, g1)
}

// lostStarter is a Start whose answer was lost: the runner may have started the agent.
type lostStarter struct{ err error }

func (s lostStarter) StartSandbox(context.Context, string) error { return s.err }

// A Start that was asked for and failed is not taken back: its outcome is unknown, so its generation stays unbound
// and the next revive is refused, before it opens the run's recording.
func TestPG_RunnerLease_StartWithAnUnknownOutcomeStaysRefused(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	lost := errors.New("the start's answer was lost")
	if err := f.srv.startRevivedAgent(f.ctx, lostStarter{err: lost}, run); !errors.Is(err, lost) {
		t.Fatalf("revive with a lost Start = %v, want %v", err, lost)
	}
	g2 := f.execution(t, run)
	if g2.Generation == g1.Generation || g2.Operation != runnerwire.MethodStart || g2.ExecID != "" {
		t.Fatalf("execution after the lost Start = %+v, want its Start generation kept unbound", g2)
	}
	// That start opened the cast; a seal set since shows whether the refused revive below lifts it.
	if err := sealRecordingAt(f.ctx, f.st, run.ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("revive after a Start with an unknown outcome = %v, want store.ErrRunnerExecutionRefused", err)
	}
	if cur := f.execution(t, run); cur != g2 {
		t.Fatalf("execution after the refused revive = %+v, want %+v", cur, g2)
	}
	if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || !sealed {
		t.Fatalf("sealed after the refused revive = %v, %v; want the seal kept", sealed, err)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls = %d, want 0", n)
	}
}
