// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// The window input lease (migration 0701) against Postgres: one live row per run, taken only when free or lapsed,
// renewed and released only by its own grant, and deleted with its run.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func windowLeaseFor(run uuid.UUID) store.WindowLease {
	return store.WindowLease{RunID: run, GrantID: uuid.New(), Surface: "mac_window", Replica: "r1"}
}

// A free row and a lapsed row are claimed, and another grant's live row is not.
func TestWindowLease_ClaimFreeLapsedLive_PG(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	a, b := windowLeaseFor(run), windowLeaseFor(run)
	b.Surface, b.Replica = "local_window", "r2"

	if ok, err := pg.ClaimWindowLease(ctx, a, time.Minute); err != nil || !ok {
		t.Fatalf("claim of a free run = %v, %v, want true", ok, err)
	}
	if ok, err := pg.ClaimWindowLease(ctx, b, time.Minute); err != nil || ok {
		t.Fatalf("claim over a live row = %v, %v, want false", ok, err)
	}
	srExec(t, pool, `UPDATE run_window_leases SET expires_at = now() - interval '1 second' WHERE run_id = $1`, run)
	if ok, err := pg.ClaimWindowLease(ctx, b, time.Minute); err != nil || !ok {
		t.Fatalf("claim over a lapsed row = %v, %v, want true", ok, err)
	}
	var grant uuid.UUID
	var surface, replica string
	if err := pool.QueryRow(ctx, `SELECT grant_id, surface, replica FROM run_window_leases WHERE run_id = $1`, run).Scan(&grant, &surface, &replica); err != nil {
		t.Fatal(err)
	}
	if grant != b.GrantID || surface != "local_window" || replica != "r2" {
		t.Fatalf("row = %s %s %s, want the second claim's", grant, surface, replica)
	}
}

// A renew extends only a row its grant still holds and has not lapsed; the others are left out of the answer.
func TestWindowLease_RenewOnlyOwnUnlapsed_PG(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	runOwn := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	runOther := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	runLapsed := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	own, other, lapsed := windowLeaseFor(runOwn), windowLeaseFor(runOther), windowLeaseFor(runLapsed)
	for _, l := range []store.WindowLease{own, other, lapsed} {
		if ok, err := pg.ClaimWindowLease(ctx, l, 10*time.Second); err != nil || !ok {
			t.Fatalf("claim %s = %v, %v", l.RunID, ok, err)
		}
	}
	srExec(t, pool, `UPDATE run_window_leases SET expires_at = now() - interval '1 second' WHERE run_id = $1`, runLapsed)

	keys := []store.WindowLeaseKey{
		{RunID: runOwn, GrantID: own.GrantID},
		{RunID: runOther, GrantID: uuid.New()}, // not the row's grant
		{RunID: runLapsed, GrantID: lapsed.GrantID},
		{RunID: uuid.New(), GrantID: uuid.New()}, // no row
	}
	got, err := pg.RenewWindowLeases(ctx, keys, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[keys[0]] {
		t.Fatalf("renewed = %v, want only the own unlapsed key", got)
	}
	left := func(run uuid.UUID) float64 {
		t.Helper()
		var s float64
		if err := pool.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - now()) FROM run_window_leases WHERE run_id = $1`, run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := left(runOwn); s < 50 || s > 60 {
		t.Errorf("renewed row has %.0fs left, want about 60", s)
	}
	if s := left(runOther); s > 10 {
		t.Errorf("another grant's row has %.0fs left, want it untouched (at most 10)", s)
	}
	if s := left(runLapsed); s > 0 {
		t.Errorf("lapsed row has %.0fs left, want it still lapsed", s)
	}
	if got, err := pg.RenewWindowLeases(ctx, nil, time.Minute); err != nil || len(got) != 0 {
		t.Errorf("a renew of no keys = %v, %v, want an empty answer", got, err)
	}
}

// A release by another grant leaves the row; the holder's own release deletes it, and a repeat is quiet.
func TestWindowLease_ReleaseOnlyOwnGrant_PG(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	l := windowLeaseFor(run)
	if ok, err := pg.ClaimWindowLease(ctx, l, time.Minute); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	count := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_window_leases WHERE run_id = $1`, run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := pg.ReleaseWindowLease(ctx, run, uuid.New()); err != nil || count() != 1 {
		t.Fatalf("release by another grant: err=%v rows=%d, want the row kept", err, count())
	}
	if err := pg.ReleaseWindowLease(ctx, run, l.GrantID); err != nil || count() != 0 {
		t.Fatalf("release by the grant: err=%v rows=%d, want the row gone", err, count())
	}
	if err := pg.ReleaseWindowLease(ctx, run, l.GrantID); err != nil {
		t.Fatalf("repeated release: %v", err)
	}
}

// LiveWindowLeaseRuns names the runs with an unlapsed row, and deleting a run deletes its row.
func TestWindowLease_LiveRunsAndRunDeleteCascade_PG(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	live := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	lapsed := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	free := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	for _, run := range []uuid.UUID{live, lapsed} {
		if ok, err := pg.ClaimWindowLease(ctx, windowLeaseFor(run), time.Minute); err != nil || !ok {
			t.Fatalf("claim %s = %v, %v", run, ok, err)
		}
	}
	srExec(t, pool, `UPDATE run_window_leases SET expires_at = now() - interval '1 second' WHERE run_id = $1`, lapsed)

	got, err := pg.LiveWindowLeaseRuns(ctx, []uuid.UUID{live, lapsed, free, uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[live] {
		t.Fatalf("live runs = %v, want only %s", got, live)
	}
	if got, err := pg.LiveWindowLeaseRuns(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("no run ids = %v, %v, want an empty answer", got, err)
	}

	srExec(t, pool, `DELETE FROM agent_runs WHERE id = $1`, live)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_window_leases WHERE run_id = $1`, live).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after the run's delete = %d, %v, want 0", n, err)
	}
}
