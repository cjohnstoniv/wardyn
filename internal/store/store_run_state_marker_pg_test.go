// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The state move lands only while status_detail still equals the marker it names: a changed marker moves
// nothing, and a matching one ends the run.
func TestUpdateRunStateIfDetail_RequiresTheMarker(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	s := store.NewPG(pool)

	run := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if err := s.SetRunStatusDetail(ctx, run.ID, "prep: done"); err != nil {
		t.Fatal(err)
	}
	applied, err := s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running")
	if err != nil || applied {
		t.Fatalf("a moved marker: applied=%v err=%v, want not applied", applied, err)
	}
	if got, _ := s.GetRun(ctx, run.ID); got.State != types.RunRunning {
		t.Fatalf("state = %q, want RUNNING left alone", got.State)
	}
	if err := s.SetRunStatusDetail(ctx, run.ID, "prep: running"); err != nil {
		t.Fatal(err)
	}
	applied, err = s.UpdateRunStateIfDetail(ctx, run.ID, types.RunRunning, types.RunFailed, "prep: running")
	if err != nil || !applied {
		t.Fatalf("a matching marker: applied=%v err=%v, want applied", applied, err)
	}
	if got, _ := s.GetRun(ctx, run.ID); got.State != types.RunFailed || got.EndedAt == nil {
		t.Fatalf("state = %q ended_at = %v, want FAILED and ended", got.State, got.EndedAt)
	}
}
