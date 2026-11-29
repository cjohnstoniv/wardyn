// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run identity owed a revoke is kept until its row is deleted: it waits out its grace, a second write keeps the
// first, a refused insert makes it due with its SPIFFE id, a claim says whether its run row exists, counts the try
// and holds the row off for 30 seconds, doubled with each try up to an hour, a row another claim holds is skipped,
// and a delete, repeated or not, leaves nothing.
func TestPG_PendingIdentityRevokes(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	a := uuid.New()
	if err := pg.AddPendingIdentityRevoke(ctx, a, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := pg.AddPendingIdentityRevoke(ctx, a, 0); err != nil {
		t.Fatalf("a second write for the run: %v, want the row kept", err)
	}
	holdSecs := func(id uuid.UUID) float64 {
		t.Helper()
		var s float64
		if err := pool.QueryRow(ctx, `SELECT extract(epoch FROM next_attempt_at - now()) FROM pending_identity_revokes WHERE run_id = $1`,
			id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	makeDue := func(id uuid.UUID) {
		t.Helper()
		srExec(t, pool, `UPDATE pending_identity_revokes SET next_attempt_at = now() - interval '1 second' WHERE run_id = $1`, id)
	}

	if h := holdSecs(a); h < 115 || h > 120 {
		t.Errorf("a new row waits %.0fs, want its grace of 120 kept by the second write", h)
	}
	if got, err := pg.ClaimPendingIdentityRevokes(ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("a claim inside the grace = %+v, %v, want nothing", got, err)
	}
	if err := pg.DuePendingIdentityRevoke(ctx, a, "spiffe://wardyn.test/agent-run/a"); err != nil {
		t.Fatal(err)
	}
	if err := pg.DuePendingIdentityRevoke(ctx, uuid.New(), "spiffe://wardyn.test/agent-run/none"); err != nil {
		t.Fatalf("making a missing row due: %v, want no error", err)
	}
	got, err := pg.ClaimPendingIdentityRevokes(ctx, 10)
	if err != nil || len(got) != 1 || got[0].RunID != a || got[0].SPIFFEID != "spiffe://wardyn.test/agent-run/a" || got[0].Attempts != 1 || got[0].RunStored {
		t.Fatalf("first claim = %+v, %v, want run a once, its SPIFFE id, attempt 1, no run row", got, err)
	}
	if h := holdSecs(a); h < 25 || h > 35 {
		t.Errorf("after the first try the row waits %.0fs, want about 30", h)
	}
	if again, err := pg.ClaimPendingIdentityRevokes(ctx, 10); err != nil || len(again) != 0 {
		t.Fatalf("a claim inside the hold = %+v, %v, want nothing", again, err)
	}
	makeDue(a)
	if got, err := pg.ClaimPendingIdentityRevokes(ctx, 10); err != nil || len(got) != 1 || got[0].Attempts != 2 {
		t.Fatalf("second claim = %+v, %v, want attempt 2", got, err)
	}
	if h := holdSecs(a); h < 55 || h > 65 {
		t.Errorf("after the second try the row waits %.0fs, want about 60", h)
	}
	srExec(t, pool, `UPDATE pending_identity_revokes SET attempts = 20 WHERE run_id = $1`, a)
	makeDue(a)
	if _, err := pg.ClaimPendingIdentityRevokes(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if h := holdSecs(a); h < 3590 || h > 3600 {
		t.Errorf("after many tries the row waits %.0fs, want an hour", h)
	}

	// A row another claim holds is skipped, not waited for; b's run row is stored, and the claim says so.
	run := newRun(types.RunPending)
	b := run.ID
	if _, err := pg.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := pg.AddPendingIdentityRevoke(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	makeDue(a)
	// The hold is on a pool of its own: the claim asks pool for a connection on this goroutine (WARDYN_TEST_POOL_GUARD).
	holder, err := pgxpool.New(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a rollback after the commit below is a no-op
	if _, err := tx.Exec(ctx, `SELECT 1 FROM pending_identity_revokes WHERE run_id = $1 FOR UPDATE`, a); err != nil {
		t.Fatal(err)
	}
	if got, err := pg.ClaimPendingIdentityRevokes(ctx, 10); err != nil || len(got) != 1 || got[0].RunID != b || !got[0].RunStored {
		t.Fatalf("a claim beside a held row = %+v, %v, want run b alone, its run row stored", got, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := pg.DeletePendingIdentityRevoke(ctx, a); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pending_identity_revokes WHERE run_id = $1`, a).Scan(&left); err != nil || left != 0 {
		t.Fatalf("run a's rows after its delete = %d, %v, want none", left, err)
	}
}
