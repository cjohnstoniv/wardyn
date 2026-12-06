// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run's runner pool membership re-check (runnerPoolMemberRefusal) against a real Postgres. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"testing"

	"github.com/google/uuid"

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
