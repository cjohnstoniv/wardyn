// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stopPaused persists a dispatched RUNNING run and pauses it with its agent stopped (a person's stop).
func stopPaused(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pg store.PG) types.AgentRun {
	t.Helper()
	run := newRun(types.RunRunning)
	run.SandboxRef = "ctr-" + run.ID.String()
	persistRun(t, ctx, pool, run)
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseStopped, nil); err != nil || !ok {
		t.Fatalf("MarkRunPausedBy(stopped) = %v, %v; want true", ok, err)
	}
	got, _ := pg.GetRun(ctx, run.ID)
	return got
}

// TestPG_MarkRunPausedBy_FencedAndClosedVocabulary: a person's mark takes only a person's reason, is fenced on the
// pause it converts, stamps agent_stopped_at only for a stop, and MarkRunPaused refuses a person's reason.
func TestPG_MarkRunPausedBy_FencedAndClosedVocabulary(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := newRun(types.RunRunning)
	run.SandboxRef = "ctr-" + run.ID.String()
	persistRun(t, ctx, pool, run)

	for _, reason := range []types.PauseReason{types.PauseWaiting, types.PauseIdle, types.PauseResuming, "napping"} {
		if _, err := pg.MarkRunPausedBy(ctx, run.ID, reason, nil); err == nil {
			t.Errorf("MarkRunPausedBy(%q) was not refused", reason)
		}
	}
	for _, reason := range []types.PauseReason{types.PauseManual, types.PauseStopped, types.PauseResuming} {
		if _, err := pg.MarkRunPaused(ctx, run.ID, reason, nil); err == nil {
			t.Errorf("MarkRunPaused(%q) was not refused", reason)
		}
	}
	wrong := time.Now().UTC()
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseManual, &wrong); err != nil || ok {
		t.Fatalf("a mark fenced on a pause the row does not hold = %v, %v; want false", ok, err)
	}
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseManual, nil); err != nil || !ok {
		t.Fatalf("MarkRunPausedBy(manual) = %v, %v; want true", ok, err)
	}
	manual, _ := pg.GetRun(ctx, run.ID)
	if owed, _ := pg.RunAgentStartOwedAt(ctx, run.ID); manual.PausedReason != types.PauseManual || owed != nil {
		t.Fatalf("manual pause = %q owed %v; want manual with no start owed", manual.PausedReason, owed)
	}
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseStopped, nil); err != nil || ok {
		t.Fatalf("a mark fenced on no pause over a manual pause = %v, %v; want false", ok, err)
	}
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseStopped, manual.PausedAt); err != nil || !ok {
		t.Fatalf("MarkRunPausedBy(stopped) from the manual pause = %v, %v; want true", ok, err)
	}
	stopped, _ := pg.GetRun(ctx, run.ID)
	if owed, _ := pg.RunAgentStartOwedAt(ctx, run.ID); stopped.PausedReason != types.PauseStopped || owed == nil {
		t.Fatalf("stopped pause = %q owed %v; want stopped with its start owed", stopped.PausedReason, owed)
	}

	// A kept or ended run takes no person's mark.
	if ok, err := pg.MarkRunLost(ctx, run.ID, types.LostReboot, time.Now().UTC(), 0); err != nil || !ok {
		t.Fatalf("MarkRunLost = %v, %v", ok, err)
	}
	kept, _ := pg.GetRun(ctx, run.ID)
	if ok, err := pg.MarkRunPausedBy(ctx, run.ID, types.PauseManual, kept.PausedAt); err != nil || ok {
		t.Fatalf("MarkRunPausedBy on a kept run = %v, %v; want false", ok, err)
	}
}

// TestPG_MarkRunResuming_AdvancesAndFences: the claim advances paused_at strictly, takes only a stopped row or a
// resuming row whose claim is older than claimTTL, at that paused_at, and leaves agent_stopped_at.
func TestPG_MarkRunResuming_AdvancesAndFences(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := stopPaused(t, ctx, pool, pg)
	owedBefore, _ := pg.RunAgentStartOwedAt(ctx, run.ID)

	if _, ok, err := pg.MarkRunResuming(ctx, run.ID, run.PausedAt.Add(-time.Second), time.Hour); err != nil || ok {
		t.Fatalf("a claim at another paused_at = %v, %v; want false", ok, err)
	}
	at, ok, err := pg.MarkRunResuming(ctx, run.ID, *run.PausedAt, time.Hour)
	if err != nil || !ok || !at.After(*run.PausedAt) {
		t.Fatalf("MarkRunResuming = %v %v, %v; want a claim strictly after %v", at, ok, err, run.PausedAt)
	}
	got, _ := pg.GetRun(ctx, run.ID)
	owed, _ := pg.RunAgentStartOwedAt(ctx, run.ID)
	if got.PausedReason != types.PauseResuming || !got.PausedAt.Equal(at) || owed == nil || !owed.Equal(*owedBefore) {
		t.Fatalf("after the claim: %q at %v owed %v; want resuming at %v with the start still owed", got.PausedReason, got.PausedAt, owed, at)
	}
	if _, ok, err := pg.MarkRunResuming(ctx, run.ID, at, time.Hour); err != nil || ok {
		t.Fatalf("a second claim inside claimTTL = %v, %v; want false", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET paused_at = paused_at - interval '2 hours' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	stale, _ := pg.GetRun(ctx, run.ID)
	again, ok, err := pg.MarkRunResuming(ctx, run.ID, *stale.PausedAt, time.Hour)
	if err != nil || !ok || !again.After(*stale.PausedAt) {
		t.Fatalf("a claim past claimTTL = %v %v, %v; want taken", again, ok, err)
	}

	// A manual pause is not a stopped one: no claim.
	other := newRun(types.RunRunning)
	other.SandboxRef = "ctr-" + other.ID.String()
	persistRun(t, ctx, pool, other)
	if ok, err := pg.MarkRunPausedBy(ctx, other.ID, types.PauseManual, nil); err != nil || !ok {
		t.Fatal(err)
	}
	manual, _ := pg.GetRun(ctx, other.ID)
	if _, ok, err := pg.MarkRunResuming(ctx, other.ID, *manual.PausedAt, time.Hour); err != nil || ok {
		t.Fatalf("a claim on a manual pause = %v, %v; want false", ok, err)
	}
}

// TestPG_ReleaseRunResuming_Fenced: a claim is given back only at its own paused_at, and the clear is fenced alike.
func TestPG_ReleaseRunResuming_Fenced(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := stopPaused(t, ctx, pool, pg)
	at, ok, err := pg.MarkRunResuming(ctx, run.ID, *run.PausedAt, time.Hour)
	if err != nil || !ok {
		t.Fatalf("MarkRunResuming = %v, %v", ok, err)
	}
	if ok, err := pg.ReleaseRunResuming(ctx, run.ID, *run.PausedAt); err != nil || ok {
		t.Fatalf("a release at the stop's paused_at = %v, %v; want false", ok, err)
	}
	if ok, err := pg.ReleaseRunResuming(ctx, run.ID, at); err != nil || !ok {
		t.Fatalf("ReleaseRunResuming = %v, %v; want true", ok, err)
	}
	if got, _ := pg.GetRun(ctx, run.ID); got.PausedReason != types.PauseStopped || !got.PausedAt.Equal(at) {
		t.Fatalf("after the release: %q at %v; want stopped at %v", got.PausedReason, got.PausedAt, at)
	}
	if ok, err := pg.ClearRunPausedAt(ctx, run.ID, *run.PausedAt); err != nil || ok {
		t.Fatalf("a clear at an older paused_at = %v, %v; want false", ok, err)
	}
	if ok, err := pg.ClearRunPausedAt(ctx, run.ID, at); err != nil || !ok {
		t.Fatalf("ClearRunPausedAt = %v, %v; want true", ok, err)
	}
	if got, _ := pg.GetRun(ctx, run.ID); got.PausedAt != nil || got.PausedReason != "" {
		t.Fatalf("after the clear: %v %q; want unpaused", got.PausedAt, got.PausedReason)
	}
}

// TestPG_ListStaleResumingRuns: the backstop lists a resuming claim older than claimTTL whose agent was started, and
// not one whose start is still owed or whose claim is fresh.
func TestPG_ListStaleResumingRuns(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	started, owed, fresh := stopPaused(t, ctx, pool, pg), stopPaused(t, ctx, pool, pg), stopPaused(t, ctx, pool, pg)
	for _, r := range []types.AgentRun{started, owed, fresh} {
		if _, ok, err := pg.MarkRunResuming(ctx, r.ID, *r.PausedAt, time.Hour); err != nil || !ok {
			t.Fatalf("MarkRunResuming = %v, %v", ok, err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET agent_stopped_at=NULL WHERE id = ANY($1)`, []uuid.UUID{started.ID, fresh.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET paused_at = paused_at - interval '2 hours' WHERE id = ANY($1)`, []uuid.UUID{started.ID, owed.ID}); err != nil {
		t.Fatal(err)
	}
	rows, err := pg.ListStaleResumingRuns(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if !slices.Contains(ids, started.ID) || slices.Contains(ids, owed.ID) || slices.Contains(ids, fresh.ID) {
		t.Fatalf("listed %v; want the started stale claim %s only", ids, started.ID)
	}
}

// TestPG_ClaimStaleRunWatchers_SkipsStoppedPause: no watcher adopts a stopped or resuming pause whose agent is stopped;
// such a row whose agent was started again is adopted.
func TestPG_ClaimStaleRunWatchers_SkipsStoppedPause(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	for _, resuming := range []bool{false, true} {
		run := stopPaused(t, ctx, pool, pg)
		if resuming {
			if _, ok, err := pg.MarkRunResuming(ctx, run.ID, *run.PausedAt, time.Hour); err != nil || !ok {
				t.Fatalf("MarkRunResuming = %v, %v", ok, err)
			}
		}
		stopHeartbeating(t, pool, run.ID, 5*time.Minute)
		if sweepClaims(t, pg, "A", 0, run.ID) {
			t.Fatalf("resuming=%v: the sweep claimed a stopped pause", resuming)
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET agent_stopped_at=NULL WHERE id=$1`, run.ID); err != nil {
			t.Fatal(err)
		}
		if !sweepClaims(t, pg, "A", 0, run.ID) {
			t.Fatalf("resuming=%v: the sweep left a pause whose agent was started", resuming)
		}
	}
}

// TestPG_ListLapsedTokenRuns_SkipsStoppedPause: a stopped or resuming pause whose agent is stopped renews no token and
// is not lapsed; such a row whose agent was started again is.
func TestPG_ListLapsedTokenRuns_SkipsStoppedPause(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	for _, resuming := range []bool{false, true} {
		run := stopPaused(t, ctx, pool, pg)
		if resuming {
			if _, ok, err := pg.MarkRunResuming(ctx, run.ID, *run.PausedAt, time.Hour); err != nil || !ok {
				t.Fatalf("MarkRunResuming = %v, %v", ok, err)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET token_renewed_at = now() - interval '2 hours' WHERE id=$1`, run.ID); err != nil {
			t.Fatal(err)
		}
		listed := func() bool {
			t.Helper()
			runs, err := pg.ListLapsedTokenRuns(ctx, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(runs, func(r types.AgentRun) bool { return r.ID == run.ID })
		}
		if listed() {
			t.Fatalf("resuming=%v: a stopped pause was listed as lapsed", resuming)
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET agent_stopped_at=NULL WHERE id=$1`, run.ID); err != nil {
			t.Fatal(err)
		}
		if !listed() {
			t.Fatalf("resuming=%v: a pause whose agent was started was not listed", resuming)
		}
	}
}

// TestPG_RunnerState_StoppedPauseNotLapsed: a stopped pause stamped two hours ago is not lapsed to its runner: the
// runner's next STATE page is accepted, the offline pass does not list it, and the run stays paused.
func TestPG_RunnerState_StoppedPauseNotLapsed(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := t.Context()
	ref := "runner:" + rn.ID.String() + "/sandbox"
	if err := st.SetSandboxRef(ctx, run.ID, ref); err != nil {
		t.Fatal(err)
	}
	gen := uuid.New()
	if _, err := st.BeginRunnerExecution(ctx, rn.ID, run.ID, uuid.Nil, gen, runnerwire.MethodExec); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.MarkRunPausedBy(ctx, run.ID, types.PauseStopped, nil); err != nil || !ok {
		t.Fatalf("MarkRunPausedBy(stopped) = %v, %v", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET token_renewed_at=now()-interval '2 hours', paused_at=now()-interval '2 hours' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	row := runnerwire.RunState{RunID: run.ID, SandboxPresent: true, Execution: &runnerwire.ExecutionResult{Generation: gen, Operation: runnerwire.MethodExec, Attempted: true}}
	if res, err := finalPage(t, st, rn.ID, row); err != nil || res.NeedsReconciliation {
		t.Fatalf("STATE of a stopped pause: %+v %v; want accepted", res, err)
	}
	if lapsed, err := st.ListRunnerLapsedRuns(ctx, rn.ID, uuid.Nil); err != nil || len(lapsed) != 0 {
		t.Fatalf("ListRunnerLapsedRuns = %d %v; want none", len(lapsed), err)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.LostAt != nil || got.PausedReason != types.PauseStopped {
		t.Fatalf("run lost %v reason %q; want still paused, stopped", got.LostAt, got.PausedReason)
	}
	// Its agent started again, the same row is lapsed as before.
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET agent_stopped_at=NULL WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := finalPage(t, st, rn.ID, row); err != nil || !res.NeedsReconciliation {
		t.Fatalf("STATE of a started pause: %+v %v; want lapsed", res, err)
	}
}
