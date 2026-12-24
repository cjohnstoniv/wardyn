// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The state move lands only while status_detail still equals the marker it names and the watcher heartbeat is the one
// the claim wrote: a changed marker, a stamp since the claim or a run kept since moves nothing, and a match on both ends the run.
func TestUpdateRunStateIfDetail_RequiresTheMarker(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)

	run := watchedRun(t, ctx, pool, types.RunRunning)
	claim := func() time.Time {
		t.Helper()
		stopHeartbeating(t, pool, run.ID, 5*time.Minute)
		runs, stamp, err := s.ClaimStaleRunWatchers(ctx, "sweeper", 90*time.Second, nil)
		if err != nil || !slices.ContainsFunc(runs, func(r types.AgentRun) bool { return r.ID == run.ID }) {
			t.Fatalf("the sweep did not claim the run: %v", err)
		}
		return stamp
	}
	stamp := claim()
	if err := s.SetRunStatusDetail(ctx, run.ID, "prep: done"); err != nil {
		t.Fatal(err)
	}
	applied, err := s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running", stamp)
	if err != nil || applied {
		t.Fatalf("a moved marker: applied=%v err=%v, want not applied", applied, err)
	}
	if got, _ := s.GetRun(ctx, run.ID); got.State != types.RunRunning {
		t.Fatalf("state = %q, want RUNNING left alone", got.State)
	}
	if err := s.SetRunStatusDetail(ctx, run.ID, "prep: running"); err != nil {
		t.Fatal(err)
	}
	if err := s.HeartbeatRunWatcher(ctx, run.ID, "dispatcher"); err != nil {
		t.Fatal(err)
	}
	applied, err = s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running", stamp)
	if err != nil || applied {
		t.Fatalf("a lease stamped since the claim: applied=%v err=%v, want not applied", applied, err)
	}
	stamp = claim()
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now() WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	applied, err = s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running", stamp)
	if err != nil || applied {
		t.Fatalf("a run kept since the claim: applied=%v err=%v, want not applied", applied, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = NULL WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	applied, err = s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running", stamp)
	if err != nil || !applied {
		t.Fatalf("a matching marker and heartbeat: applied=%v err=%v, want applied", applied, err)
	}
	if got, _ := s.GetRun(ctx, run.ID); got.State != types.RunFailed || got.EndedAt == nil {
		t.Fatalf("state = %q ended_at = %v, want FAILED and ended", got.State, got.EndedAt)
	}
}
