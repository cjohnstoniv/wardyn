// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package lifecycle_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/lifecycle"
)

// TestReap_PausedRunAgesAsBefore: a pause, a person's or automatic, does not extend a run's limits. The reaper reads
// no pause: a paused run whose last touch is past its idle threshold is stopped, and one past the maximum age is
// expired, exactly as an unpaused run is.
func TestReap_PausedRunAgesAsBefore(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	idle, old := uuid.New(), uuid.New()
	store := &fakeStore{rows: []lifecycle.RunSummary{
		// Paused 35 minutes ago under a 30-minute idle limit: nothing touched it since.
		{ID: idle, CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-35 * time.Minute), PolicyAutoStopAfterSec: int((30 * time.Minute).Seconds())},
		// Paused and touched a second ago, but created past the maximum age.
		{ID: old, CreatedAt: base.Add(-25 * time.Hour), UpdatedAt: base.Add(-time.Second)},
	}}
	stopper := newFakeStopper()
	maxAgeReaper(store, stopper, &fakeRecorder{}, base, 24*time.Hour).Tick(context.Background())
	if !stopper.wasStopped(idle) {
		t.Error("a paused run past its idle limit was not stopped")
	}
	if !slices.Equal(stopper.maxAgeStopped, []uuid.UUID{old}) {
		t.Errorf("max-age stops = %v, want %v", stopper.maxAgeStopped, old)
	}
}
