// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// Postgres-backed tests for SweepTicks: the shared per-sweep record every
// replica reads. Guarded by WARDYN_TEST_PG like every other *_pg_test.go here.

import (
	"context"
	"testing"
	"time"
)

func TestSweepTicks_RecordAndRead(t *testing.T) {
	ctx := context.Background()
	st := NewSweepTicks(pgPool(t))
	sweep := "test_" + t.Name()
	t.Cleanup(func() { _, _ = st.pool.Exec(ctx, `DELETE FROM sweep_ticks WHERE sweep = $1`, sweep) })

	t0 := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if err := st.RecordTick(ctx, sweep, "replica-a", false, t0); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	got, err := st.Ticks(ctx)
	if err != nil {
		t.Fatalf("Ticks: %v", err)
	}
	tk := got[sweep]
	if !tk.AttemptedAt.Equal(t0) || !tk.SucceededAt.IsZero() || tk.Replica != "replica-a" {
		t.Fatalf("after an attempt: %+v, want attempted at %s and no success", tk, t0)
	}

	t1 := t0.Add(time.Second)
	if err := st.RecordTick(ctx, sweep, "replica-b", true, t1); err != nil {
		t.Fatalf("success: %v", err)
	}
	got, _ = st.Ticks(ctx)
	tk = got[sweep]
	if !tk.AttemptedAt.Equal(t1) || !tk.SucceededAt.Equal(t1) || tk.Replica != "replica-b" {
		t.Fatalf("after a success: %+v, want both at %s from replica-b", tk, t1)
	}
}

// An older write does not move a timestamp backwards, for either column, and
// does not take the replica from the newer attempt.
func TestSweepTicks_OlderWriteDoesNotMoveTimeBackwards(t *testing.T) {
	ctx := context.Background()
	st := NewSweepTicks(pgPool(t))
	sweep := "test_" + t.Name()
	t.Cleanup(func() { _, _ = st.pool.Exec(ctx, `DELETE FROM sweep_ticks WHERE sweep = $1`, sweep) })

	newer := time.Now().UTC().Truncate(time.Microsecond)
	older := newer.Add(-time.Hour)
	if err := st.RecordTick(ctx, sweep, "new", true, newer); err != nil {
		t.Fatal(err)
	}
	for _, success := range []bool{false, true} {
		if err := st.RecordTick(ctx, sweep, "old", success, older); err != nil {
			t.Fatalf("older write (success=%v): %v", success, err)
		}
	}
	got, _ := st.Ticks(ctx)
	tk := got[sweep]
	if !tk.AttemptedAt.Equal(newer) || !tk.SucceededAt.Equal(newer) || tk.Replica != "new" {
		t.Fatalf("an older write moved the record: %+v, want both at %s from \"new\"", tk, newer)
	}
}

// An attempt never clears or lowers a recorded success.
func TestSweepTicks_AttemptKeepsSuccess(t *testing.T) {
	ctx := context.Background()
	st := NewSweepTicks(pgPool(t))
	sweep := "test_" + t.Name()
	t.Cleanup(func() { _, _ = st.pool.Exec(ctx, `DELETE FROM sweep_ticks WHERE sweep = $1`, sweep) })

	t0 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	if err := st.RecordTick(ctx, sweep, "r", true, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTick(ctx, sweep, "r", false, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Ticks(ctx)
	tk := got[sweep]
	if !tk.SucceededAt.Equal(t0) || !tk.AttemptedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("got %+v, want success %s kept and attempt %s", tk, t0, t0.Add(time.Minute))
	}
}

// A time later than the database's now is bounded to it: a replica whose clock runs ahead cannot hold a stalled
// sweep fresh. A record written that way before the bound existed is set to now when it is next read, and ages from
// there.
func TestSweepTicks_FutureTimesAreBoundedByTheDatabaseClock(t *testing.T) {
	ctx := context.Background()
	st := NewSweepTicks(pgPool(t))
	sweep := "test_" + t.Name()
	t.Cleanup(func() { _, _ = st.pool.Exec(ctx, `DELETE FROM sweep_ticks WHERE sweep = $1`, sweep) })

	ahead := time.Now().UTC().Add(24 * time.Hour)
	if err := st.RecordTick(ctx, sweep, "fast-clock", true, ahead); err != nil {
		t.Fatal(err)
	}
	got, err := st.Ticks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tk := got[sweep]; tk.SucceededAt.After(time.Now()) || tk.AttemptedAt.After(time.Now()) {
		t.Fatalf("a write from a fast clock is recorded in the future: %+v", tk)
	}

	// A later valid attempt from a replica with a true clock leaves no future success behind.
	if _, err := st.pool.Exec(ctx, `UPDATE sweep_ticks SET succeeded_at = now() + interval '1 day',
		attempted_at = now() + interval '1 day' WHERE sweep = $1`, sweep); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTick(ctx, sweep, "true-clock", false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var future bool
	if err := st.pool.QueryRow(ctx, `SELECT succeeded_at > now() OR attempted_at > now() FROM sweep_ticks WHERE sweep = $1`, sweep).Scan(&future); err != nil || future {
		t.Fatalf("a valid write left a future time in the record (err %v)", err)
	}

	// Rollout: a future record no writer touches is set to now by the read.
	if _, err := st.pool.Exec(ctx, `UPDATE sweep_ticks SET succeeded_at = now() + interval '1 day',
		attempted_at = now() + interval '1 day' WHERE sweep = $1`, sweep); err != nil {
		t.Fatal(err)
	}
	got, err = st.Ticks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tk := got[sweep]; tk.SucceededAt.After(time.Now()) || tk.AttemptedAt.After(time.Now()) || time.Since(tk.SucceededAt) > time.Minute {
		t.Fatalf("a stored future time was not set to now: %+v", tk)
	}
}
