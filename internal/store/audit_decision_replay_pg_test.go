// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// The decision replay lookup (store.WithDecisionReplay) against a real Postgres: an event is found again by its
// run and id however its time was stamped, within the window of the first row's recorded_at, and not beyond it.
// Guarded by the same Postgres variable as the other store PG tests; first run at the train's PG shards.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func decisionEvent(run uuid.UUID, id uuid.UUID, at time.Time) types.AuditEvent {
	return types.AuditEvent{ID: id, Time: at, RunID: &run, ActorType: types.ActorAgent, Actor: "spiffe://test",
		Action: "egress.allow", Outcome: "success"}
}

func rowsOfRun(t *testing.T, pool *pgxpool.Pool, id, run uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE id = $1 AND run_id = $2`, id, run).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPG_DecisionReplayFindsByRunAndID: a second write of one event under another time is held, a write for
// another run is appended, and a write that is not a decision replay still matches on time as before.
func TestPG_DecisionReplayFindsByRunAndID(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := store.WithDecisionReplay(context.Background(), 24*time.Hour)
	run, other, id := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()

	first := decisionEvent(run, id, now)
	if err := store.InsertAuditEvent(ctx, pool, &first); err != nil {
		t.Fatal(err)
	}
	again := decisionEvent(run, id, now.Add(-3*time.Hour)) // stamped differently on the retry
	if err := store.InsertAuditEvent(ctx, pool, &again); err != nil {
		t.Fatal(err)
	}
	if again.RowHash != first.RowHash || again.PrevHash != first.PrevHash {
		t.Fatalf("the held retry carries hashes %q/%q, want the stored row's %q/%q", again.PrevHash, again.RowHash, first.PrevHash, first.RowHash)
	}
	if n := rowsOfRun(t, pool, id, run); n != 1 {
		t.Fatalf("one decision written twice under two times left %d rows, want 1", n)
	}

	foreign := decisionEvent(other, id, now)
	if err := store.InsertAuditEvent(ctx, pool, &foreign); err != nil {
		t.Fatal(err)
	}
	if n := rowsOfRun(t, pool, id, other); n != 1 {
		t.Fatalf("the same id on another run left %d rows there, want its own", n)
	}

	// The batch entry point finds it too, and appends only what is new.
	fresh := decisionEvent(run, uuid.New(), now)
	dup := decisionEvent(run, id, now.Add(time.Minute))
	held, err := store.InsertAuditEvents(ctx, pool, []*types.AuditEvent{&dup, &fresh})
	if err != nil || len(held) != 2 || !held[0] || held[1] {
		t.Fatalf("batch held = %v, %v; want the stored one held and the new one appended", held, err)
	}
	if n := rowsOfRun(t, pool, id, run); n != 1 {
		t.Fatalf("after the batch the decision has %d rows, want 1", n)
	}

	// Without the mark the shared read-back matches on time, so another time stores another row (unchanged).
	plain := decisionEvent(run, id, now.Add(-4*time.Hour))
	if err := store.InsertAuditEvent(store.WithAuditReplay(context.Background()), pool, &plain); err != nil {
		t.Fatal(err)
	}
	if n := rowsOfRun(t, pool, id, run); n != 2 {
		t.Fatalf("a plain replay under another time left %d rows, want 2 (the shared read-back is unchanged)", n)
	}
	if st, err := store.NewPG(pool).VerifyAuditChain(context.Background()); err != nil || !st.OK {
		t.Fatalf("VerifyAuditChain = %+v, %v", st, err)
	}
}

// TestPG_DecisionReplayWindowLimit: the documented limit. A decision first stored longer ago than the window is
// no longer found, so a delivery after that stores a second row. No row is updated to show it: the cutoff is
// moved past the first row's recorded_at (store.WithDecisionReplayCutoff), and the window itself is shortened
// in a second run of the same check.
func TestPG_DecisionReplayWindowLimit(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	run := uuid.New()
	now := time.Now().UTC()
	base := context.Background()

	for _, tc := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"cutoff after the first row", func() context.Context {
			return store.WithDecisionReplayCutoff(store.WithDecisionReplay(base, 24*time.Hour), time.Now().Add(time.Hour))
		}},
		{"window shorter than the first row's age", func() context.Context {
			time.Sleep(50 * time.Millisecond)
			return store.WithDecisionReplay(base, time.Millisecond)
		}},
	} {
		id := uuid.New()
		first := decisionEvent(run, id, now)
		if err := store.InsertAuditEvent(store.WithDecisionReplay(base, 24*time.Hour), pool, &first); err != nil {
			t.Fatal(err)
		}
		late := decisionEvent(run, id, now.Add(time.Minute))
		if err := store.InsertAuditEvent(tc.ctx(), pool, &late); err != nil {
			t.Fatal(err)
		}
		if n := rowsOfRun(t, pool, id, run); n != 2 {
			t.Fatalf("%s: %d rows, want 2 (a delivery past the window stores a second row)", tc.name, n)
		}
	}
	if st, err := store.NewPG(pool).VerifyAuditChain(base); err != nil || !st.OK {
		t.Fatalf("VerifyAuditChain = %+v, %v", st, err)
	}
}
