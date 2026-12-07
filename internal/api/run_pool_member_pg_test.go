// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run's runner pool membership re-check (runnerPoolMemberRefusal) against a real Postgres. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run on pool "Dev machines" and its remote-hosted runner is refused, naming the pool, once the runner is removed
// from the pool; with the runner added back it is not.
func TestPG_RunnerRemovedFromItsPoolIsRefused(t *testing.T) {
	e := newQueueEnv(t)
	ctx := context.Background()
	pool := e.cappedPool("Dev machines", 3)
	run := types.AgentRun{ID: uuid.New(), RunnerPoolID: &pool.ID, RunnerPoolExecutor: "alpha"}
	if ref, err := e.srv.runnerPoolMemberRefusal(ctx, run); err != nil || ref != nil {
		t.Fatalf("a member's run = %+v, %v; want no refusal", ref, err)
	}
	if removed, _, err := e.pg.RemoveRunnerPoolExecutor(ctx, pool.ID, "alpha", false); err != nil || !removed {
		t.Fatalf("remove the runner from the pool = %v, %v", removed, err)
	}
	ref, err := e.srv.runnerPoolMemberRefusal(ctx, run)
	if err != nil || ref == nil || ref.reason != reasonRunnerLeftPool || ref.msg != runnerLeftPoolMsg("Dev machines") {
		t.Fatalf("a run whose runner left its pool = %+v, %v; want %s naming the pool", ref, err, reasonRunnerLeftPool)
	}
	e.addExecutors(pool.ID, "alpha")
	if ref, err := e.srv.runnerPoolMemberRefusal(ctx, run); err != nil || ref != nil {
		t.Fatalf("a run whose runner is back in its pool = %+v, %v; want no refusal", ref, err)
	}
}

// The revive claim itself, under the pool's lock, refuses a run whose runner was removed from its pool: a removal
// that landed after the request's own check is seen there, and the run stays lost.
func TestPG_ReviveClaimRefusesARunnerRemovedFromItsPool(t *testing.T) {
	e := newQueueEnv(t)
	ctx := context.Background()
	pool := e.cappedPool("Dev machines", 3)
	run := e.occupy(pool)
	e.exec(`UPDATE agent_runs SET runner_pool_executor = 'alpha', lost_at = now(), lost_reason = 'reboot' WHERE id = $1`, run.ID)
	if removed, _, err := e.pg.RemoveRunnerPoolExecutor(ctx, pool.ID, "alpha", false); err != nil || !removed {
		t.Fatalf("remove the runner from the pool = %v, %v", removed, err)
	}
	_, claimed, err := e.pg.MarkRunRevivedOwingStart(ctx, run.ID, types.LostReboot, nil, 0, store.PolicySlot{})
	var left *store.RunnerLeftPoolError
	if !errors.As(err, &left) || left.Pool != "Dev machines" || claimed {
		t.Fatalf("claim = %v, %v; want a RunnerLeftPoolError naming the pool and no claim", claimed, err)
	}
	if got := e.run(run.ID); got.LostAt == nil || got.LostReason != types.LostReboot {
		t.Errorf("the refused claim changed the run: lost %v %q", got.LostAt, got.LostReason)
	}
}

// A pool deleted between the request's check and the claim is told apart from a runner that left a live pool: the
// claim answers ErrRunnerPoolGone, not the add-it-back refusal, and the run stays lost.
func TestPG_ReviveClaimRefusesADeletedPool(t *testing.T) {
	e := newQueueEnv(t)
	ctx := context.Background()
	pool := e.cappedPool("Dev machines", 3)
	run := e.occupy(pool)
	e.exec(`UPDATE agent_runs SET runner_pool_executor = 'alpha', lost_at = now(), lost_reason = 'reboot' WHERE id = $1`, run.ID)
	e.exec(`UPDATE runner_pools SET state = 'deleted' WHERE id = $1`, pool.ID)
	_, claimed, err := e.pg.MarkRunRevivedOwingStart(ctx, run.ID, types.LostReboot, nil, 0, store.PolicySlot{})
	if !errors.Is(err, store.ErrRunnerPoolGone) || claimed {
		t.Fatalf("claim on a deleted pool = %v, %v; want ErrRunnerPoolGone and no claim", claimed, err)
	}
	if got := e.run(run.ID); got.LostAt == nil || got.LostReason != types.LostReboot {
		t.Errorf("the refused claim changed the run: lost %v %q", got.LostAt, got.LostReason)
	}
}

// TestPG_ReviveClaimOnAFullDeletedPoolAnswersGone: deleting a pool keeps its occupants and its cap, so a pool at its
// cap that is deleted after the preflight must answer as gone, not as full. A member of a live pool at its cap still
// gets the capacity answer.
func TestPG_ReviveClaimOnAFullDeletedPoolAnswersGone(t *testing.T) {
	e := newQueueEnv(t)
	ctx := context.Background()
	pool := e.cappedPool("Dev machines", 1)
	e.occupy(pool)
	run := e.occupy(pool)
	e.exec(`UPDATE agent_runs SET runner_pool_executor = 'alpha', lost_at = now(), lost_reason = 'reboot' WHERE id = $1`, run.ID)
	_, claimed, err := e.pg.MarkRunRevivedOwingStart(ctx, run.ID, types.LostReboot, nil, 0, store.PolicySlot{})
	var full *store.RunnerPoolFullError
	if !errors.As(err, &full) || claimed {
		t.Fatalf("claim on a live pool at its cap = %v, %v; want a RunnerPoolFullError and no claim", claimed, err)
	}
	e.exec(`UPDATE runner_pools SET state = 'deleted' WHERE id = $1`, pool.ID)
	_, claimed, err = e.pg.MarkRunRevivedOwingStart(ctx, run.ID, types.LostReboot, nil, 0, store.PolicySlot{})
	if !errors.Is(err, store.ErrRunnerPoolGone) || claimed {
		t.Fatalf("claim on a full deleted pool = %v, %v; want ErrRunnerPoolGone and no claim", claimed, err)
	}
}
