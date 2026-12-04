// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for agent_runs.exit_code (migration 0466): the agent's exit, bound to the end that won the
// run's terminal transition. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func exitOf(t *testing.T, pg store.PG, id uuid.UUID) *int {
	t.Helper()
	r, err := pg.GetRun(context.Background(), id)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	return r.ExitCode
}

// The exit is stored by the statement that ends the run, so a run never reads ended without it: 0 is kept as 0, a
// move to a live state or a lost race stores none, the first end's code stands, and an end with no code is the plain
// transition. The run read right after the move, with nothing else written, already has its code.
func TestPG_UpdateRunStateIfExit(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	code := func(n int) *int { return &n }

	starting := persistRun(t, ctx, pool, newRun(types.RunStarting))
	if ok, err := pg.UpdateRunStateIfExit(ctx, starting.ID, types.RunStarting, types.RunRunning, code(3)); err != nil || !ok {
		t.Fatalf("move to a live state = %v, %v", ok, err)
	}
	if got := exitOf(t, pg, starting.ID); got != nil {
		t.Errorf("a live run reads exit_code %d, want none", *got)
	}

	failed := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if ok, err := pg.UpdateRunStateIfExit(ctx, failed.ID, types.RunRunning, types.RunFailed, code(137)); err != nil || !ok {
		t.Fatalf("end the run = %v, %v", ok, err)
	}
	r, err := pg.GetRun(ctx, failed.ID)
	if err != nil || r.State != types.RunFailed || r.ExitCode == nil || *r.ExitCode != 137 || r.EndedAt == nil {
		t.Fatalf("run after its end = state %s exit %v ended %v (%v); want FAILED, 137 and an end time", r.State, r.ExitCode, r.EndedAt, err)
	}
	if ok, err := pg.UpdateRunStateIfExit(ctx, failed.ID, types.RunRunning, types.RunCompleted, code(9)); err != nil || ok {
		t.Fatalf("a second end = %v, %v; want false", ok, err)
	}
	if got := exitOf(t, pg, failed.ID); got == nil || *got != 137 {
		t.Errorf("exit_code = %v after a lost race, want 137", got)
	}

	clean := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if ok, err := pg.UpdateRunStateIfExit(ctx, clean.ID, types.RunRunning, types.RunCompleted, code(0)); err != nil || !ok {
		t.Fatalf("end the run = %v, %v", ok, err)
	}
	if got := exitOf(t, pg, clean.ID); got == nil || *got != 0 {
		t.Errorf("a clean exit reads %v, want 0 and not absent", got)
	}

	unknown := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if ok, err := pg.UpdateRunStateIfExit(ctx, unknown.ID, types.RunRunning, types.RunFailed, nil); err != nil || !ok {
		t.Fatalf("end the run with no code = %v, %v", ok, err)
	}
	if got := exitOf(t, pg, unknown.ID); got != nil {
		t.Errorf("an end with no code reads exit_code %d, want none", *got)
	}

	killed := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if ok, err := pg.UpdateRunStateIf(ctx, killed.ID, types.RunRunning, types.RunKilled); err != nil || !ok {
		t.Fatalf("kill the run: %v, %v", ok, err)
	}
	if got := exitOf(t, pg, killed.ID); got != nil {
		t.Errorf("a killed run reads exit_code %d, want none", *got)
	}
}

// A revive clears the exit code, so a run that is revived and then never starts its agent, or is killed, reads
// none and never an earlier incarnation's.
func TestPG_ReviveClearsTheExitCode(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)

	for _, end := range []struct {
		name string
		to   types.RunState
	}{{"no start", types.RunFailed}, {"kill", types.RunKilled}} {
		r := persistRun(t, ctx, pool, newRun(types.RunRunning))
		if err := pg.SetSandboxRef(ctx, r.ID, "wardyn-agent-"+r.ID.String()); err != nil {
			t.Fatal(err)
		}
		if ok, err := pg.MarkRunLost(ctx, r.ID, types.LostReboot, now, 0); err != nil || !ok {
			t.Fatalf("%s: MarkRunLost = %v, %v", end.name, ok, err)
		}
		// An exit left on the row by an earlier incarnation.
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET exit_code=137 WHERE id=$1`, r.ID); err != nil {
			t.Fatal(err)
		}
		if ok, err := pg.MarkRunRevived(ctx, r.ID, types.LostReboot, nil, 0, false); err != nil || !ok {
			t.Fatalf("%s: MarkRunRevived = %v, %v", end.name, ok, err)
		}
		if got := exitOf(t, pg, r.ID); got != nil {
			t.Errorf("%s: a revived run reads exit_code %d, want none", end.name, *got)
		}
		if ok, err := pg.UpdateRunStateIf(ctx, r.ID, types.RunRunning, end.to); err != nil || !ok {
			t.Fatalf("%s: end the run: %v, %v", end.name, ok, err)
		}
		if got := exitOf(t, pg, r.ID); got != nil {
			t.Errorf("%s: the revived run ended %s reads exit_code %d, want none", end.name, end.to, *got)
		}
	}
}

// A runner's exit receipt stores the exit and the server's wording of the runner's closed reason with the terminal
// write; a negative code is a stand-in and stays unknown; an exit 0 stores 0 and no hint.
func TestPG_RunnerExitStoresExitCodeAndReason(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		reason   types.AgentExitReason
		state    types.RunState
		wantCode *int
		wantHint string
	}{
		{"a memory kill", 137, types.ExitOOMKilled, types.RunFailed, ptr(137), "OOM killed"},
		{"a non-zero exit", 3, types.ExitNonZero, types.RunFailed, ptr(3), "exit code 3"},
		{"a non-zero exit from a runner that sends no reason", 3, "", types.RunFailed, ptr(3), ""},
		{"a clean exit", 0, "", types.RunCompleted, ptr(0), ""},
		{"a stand-in code", -1, "", types.RunFailed, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st, rn, run, _ := spoolPGFixture(t)
			ctx := context.Background()
			gen := uuid.New()
			ref := "runner:" + rn.ID.String() + "/agent"
			if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
				t.Fatal(err)
			}
			if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, gen, runnerwire.MethodExec); err != nil {
				t.Fatal(err)
			}
			if err := st.BindRunnerExecution(ctx, rn.ID, run.ID, gen, "exec"); err != nil {
				t.Fatal(err)
			}
			exit := runnerwire.AgentExit{Generation: gen, ExecID: "exec", Ref: ref, Code: tc.code, Reason: tc.reason, ObservedAt: time.Now()}
			if ok, err := st.AcceptRunnerExit(ctx, rn.ID, run.ID, exit, prepareSpoolTest); err != nil || !ok {
				t.Fatalf("AcceptRunnerExit = %v, %v", ok, err)
			}
			got, err := st.GetRun(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.state || got.FailureHint != tc.wantHint || (got.ExitCode == nil) != (tc.wantCode == nil) ||
				(got.ExitCode != nil && *got.ExitCode != *tc.wantCode) {
				t.Errorf("run = state %s, exit_code %v, failure_hint %q; want %s, %v, %q", got.State, got.ExitCode, got.FailureHint, tc.state, tc.wantCode, tc.wantHint)
			}
		})
	}
}
