// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// Removing a pool returns, for each run it cancelled, the time the run joined the queue and the removal's own
// stamp of the run's end, so the wait is read on the database's one clock.
func TestPG_DeleteRunnerPoolReturnsEachRunsQueueAndEndStamps(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	p := cappedPool(t, pg, 1)
	var ids []uuid.UUID
	queued := map[uuid.UUID]time.Time{}
	for i, owner := range []string{"alice", "bob"} {
		r, err := enqueue(t, pg, p, owner, time.Now().UTC().Add(time.Duration(i)*time.Second - 5*time.Second), 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT queued_at FROM run_queue WHERE run_id=$1`, r.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		queued[r.ID] = at
	}
	del, err := pg.DeleteRunnerPool(ctx, p.ID)
	if err != nil {
		t.Fatalf("delete a pool with waiting runs: %v", err)
	}
	if len(del.CancelledRuns) != len(ids) {
		t.Fatalf("cancelled runs = %v, want both", del.CancelledRuns)
	}
	for _, c := range del.CancelledRuns {
		want, ok := queued[c.ID]
		if !ok {
			t.Errorf("cancelled run %s was not one of the queued runs", c.ID)
			continue
		}
		if !c.QueuedAt.Equal(want) {
			t.Errorf("run %s QueuedAt = %v, want its run_queue.queued_at %v", c.ID, c.QueuedAt, want)
		}
		var ended time.Time
		if err := pool.QueryRow(ctx, `SELECT ended_at FROM agent_runs WHERE id=$1`, c.ID).Scan(&ended); err != nil {
			t.Fatal(err)
		}
		if !c.EndedAt.Equal(ended) {
			t.Errorf("run %s EndedAt = %v, want its agent_runs.ended_at %v", c.ID, c.EndedAt, ended)
		}
		if c.EndedAt.Before(c.QueuedAt) {
			t.Errorf("run %s ended %v before it queued %v", c.ID, c.EndedAt, c.QueuedAt)
		}
	}
}
