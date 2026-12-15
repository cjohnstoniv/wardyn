// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A KILLED run leaves ListRunsToEndBy, as it leaves ListNonTerminalRunsBy, unless it carries the teardown owed mark;
// the mark keeps it listed until it is cleared. Another creator's runs are never listed.
func TestPG_TeardownOwedKeepsAKilledRunListed(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	live := manifestRun(t, pool, "service:ops-bot")
	killed := manifestRun(t, pool, "service:ops-bot")
	other := manifestRun(t, pool, "service:other-bot")
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = $2 WHERE id = $1`, killed, string(types.RunKilled)); err != nil {
		t.Fatal(err)
	}
	listed := func() []uuid.UUID {
		t.Helper()
		runs, err := pg.ListRunsToEndBy(ctx, "service:ops-bot")
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]uuid.UUID, 0, len(runs))
		for _, r := range runs {
			ids = append(ids, r.ID)
		}
		return ids
	}

	if got := listed(); !slices.Equal(got, []uuid.UUID{live}) {
		t.Fatalf("before the mark: %v, want only the live run %s", got, live)
	}
	for range 2 {
		if err := pg.MarkTeardownOwed(ctx, killed); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.MarkTeardownOwed(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 2 || !slices.Contains(got, live) || !slices.Contains(got, killed) {
		t.Fatalf("with the mark: %v, want the live run and the marked KILLED run", got)
	}
	for range 2 {
		if err := pg.ClearTeardownOwed(ctx, killed); err != nil {
			t.Fatal(err)
		}
	}
	if got := listed(); !slices.Equal(got, []uuid.UUID{live}) {
		t.Fatalf("after the clear: %v, want only the live run %s", got, live)
	}
}
