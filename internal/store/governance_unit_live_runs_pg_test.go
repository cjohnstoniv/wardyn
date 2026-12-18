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

// A run create and a unit delete that interleave never leave a live run bound to a deleted unit. A delete in flight
// holds the unit's row, so a create waits on it and is refused once the delete commits (ErrRunUnitGone), and a create
// after it is refused too. A create in flight holds the row FOR KEY SHARE (here a transaction that takes the row as the
// insert does and makes a run of the unit live), so the delete waits on it before it counts the unit's live runs, and
// then counts that run.
func TestPG_GovernanceUnit_RunCreateFencedAgainstDelete(t *testing.T) {
	pool := runsPGPool(t)
	st := store.NewPG(pool)
	ctx := context.Background()

	t.Run("delete first", func(t *testing.T) {
		unit, err := st.UpsertGovernanceUnit(ctx, newGovernanceUnit("fence-del-"+uuid.NewString()[:8]))
		if err != nil {
			t.Fatalf("seed unit: %v", err)
		}
		release := holdTx(t, pool, `DELETE FROM governance_units WHERE id = $1`, unit.ID)
		run := newRun(types.RunRunning)
		run.UnitID = &unit.ID
		blocked, result := parked(func() error { _, err := st.CreateRun(ctx, run); return err })
		if !blocked {
			t.Fatalf("create while the unit's delete is in flight answered %v, want it to wait on the unit's row", result())
		}
		release()
		if err := result(); !errors.Is(err, store.ErrRunUnitGone) {
			t.Fatalf("create after the unit's delete committed = %v, want ErrRunUnitGone", err)
		}
		if _, err := st.GetRun(ctx, run.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the refused run read back: %v, want ErrNotFound", err)
		}
		later := newRun(types.RunRunning)
		later.UnitID = &unit.ID
		if _, err := st.CreateRun(ctx, later); !errors.Is(err, store.ErrRunUnitGone) {
			t.Fatalf("create in a deleted unit = %v, want ErrRunUnitGone", err)
		}
	})

	t.Run("create first", func(t *testing.T) {
		unit, err := st.UpsertGovernanceUnit(ctx, newGovernanceUnit("fence-run-"+uuid.NewString()[:8]))
		if err != nil {
			t.Fatalf("seed unit: %v", err)
		}
		run := newRun(types.RunCompleted)
		run.UnitID = &unit.ID
		persistRun(t, ctx, pool, run)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		if _, err := tx.Exec(ctx, `SELECT 1 FROM governance_units WHERE id = $1 FOR KEY SHARE`, unit.ID); err != nil {
			t.Fatalf("take the unit's row as an insert does: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_runs SET state = $2 WHERE id = $1`, run.ID, string(types.RunRunning)); err != nil {
			t.Fatalf("make the unit's run live: %v", err)
		}
		blocked, result := parked(func() error { return st.DeleteGovernanceUnit(ctx, unit.ID) })
		if !blocked {
			t.Fatalf("delete while a create holds the unit's row answered %v, want it to wait", result())
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var live *store.ErrUnitHasLiveRuns
		if err := result(); !errors.As(err, &live) || live.Count != 1 {
			t.Fatalf("delete after the create committed = %v, want *ErrUnitHasLiveRuns counting 1", err)
		}
		if _, err := st.GetGovernanceUnit(ctx, unit.ID); err != nil {
			t.Fatalf("unit after the refused delete: %v, want it kept", err)
		}
	})
}
