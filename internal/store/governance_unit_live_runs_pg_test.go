// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// A governance unit is deleted only once the runs launched under it have ended: their entry limits are read
// from it. Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestPG_GovernanceUnit_DeleteRefusedWhileALiveRunIsLaunchedUnderIt(t *testing.T) {
	pool := runsPGPool(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	unit, err := st.UpsertGovernanceUnit(ctx, newGovernanceUnit("live-runs-"+uuid.NewString()[:8]))
	if err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	run := newRun(types.RunRunning)
	run.UnitID = &unit.ID
	persistRun(t, ctx, pool, run)
	unassigned := persistRun(t, ctx, pool, newRun(types.RunRunning))

	var live *store.ErrUnitHasLiveRuns
	if err := st.DeleteGovernanceUnit(ctx, unit.ID); !errors.As(err, &live) || live.Count != 1 {
		t.Fatalf("delete with a live run = %v, want *ErrUnitHasLiveRuns counting 1", err)
	}
	if _, err := st.GetGovernanceUnit(ctx, unit.ID); err != nil {
		t.Fatalf("unit after the refused delete: %v, want it kept", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = $2 WHERE id = $1`, run.ID, string(types.RunCompleted)); err != nil {
		t.Fatalf("end the run: %v", err)
	}
	if err := st.DeleteGovernanceUnit(ctx, unit.ID); err != nil {
		t.Fatalf("delete after the run ended = %v, want it deleted", err)
	}
	if got, err := st.GetRun(ctx, unassigned.ID); err != nil || got.State != types.RunRunning {
		t.Fatalf("a run launched under no unit = %+v, %v; want it untouched", got.State, err)
	}
}
