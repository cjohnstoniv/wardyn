// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// The live state a second wardynd must see (migration 0129), against Postgres: the exec tail's
// chunks, the attach lease and the sign-in end counter.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Chunks come back in order, are trimmed to about one tail as new ones arrive, die in the
// transaction that writes the final row, are refused once that row exists, and stop at an
// erasure tombstone.
func TestPG_RunOutputChunks(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID

	if got, err := pg.ReadRunOutputChunks(ctx, run, 100); err != nil || got.Found {
		t.Fatalf("a run with no chunks read %+v err=%v, want none found", got, err)
	}
	for _, p := range []string{"one ", "two ", "three"} {
		if wrote, err := pg.AppendRunOutputChunk(ctx, run, "replica-a", []byte(p), 0, 0, 1<<20); err != nil || !wrote {
			t.Fatalf("append %q: wrote=%v err=%v", p, wrote, err)
		}
	}
	got, err := pg.ReadRunOutputChunks(ctx, run, 100)
	if err != nil || !got.Found || string(got.Bytes) != "one two three" || got.Truncated {
		t.Fatalf("read = %+v err=%v, want the chunks in order and not truncated", got, err)
	}
	if got, _ = pg.ReadRunOutputChunks(ctx, run, 5); string(got.Bytes) != "three" || !got.Truncated {
		t.Fatalf("a read capped at 5 bytes = %+v, want the last five, truncated", got)
	}

	// Trimming keeps the fewest newest chunks that hold keep bytes.
	run2 := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	for _, p := range []string{"aaaa", "bbbb", "cccc", "dddd"} {
		if _, err := pg.AppendRunOutputChunk(ctx, run2, "r", []byte(p), 0, 0, 6); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ = pg.ReadRunOutputChunks(ctx, run2, 100); string(got.Bytes) != "ccccdddd" || !got.Truncated {
		t.Fatalf("after trimming to 6 bytes the chunks = %q truncated=%v, want the newest two", got.Bytes, got.Truncated)
	}

	// The final row replaces the chunks, in its own transaction, and no later chunk is written.
	if _, err := pg.SaveFinalRunOutput(ctx, store.RunOutput{RunID: run, Output: []byte("one two three"), Source: "stdout"}); err != nil {
		t.Fatal(err)
	}
	if got, _ = pg.ReadRunOutputChunks(ctx, run, 100); got.Found {
		t.Fatalf("chunks survived the final row: %q", got.Bytes)
	}
	if wrote, err := pg.AppendRunOutputChunk(ctx, run, "slow", []byte("late"), 0, 0, 1<<20); err != nil || wrote {
		t.Fatalf("a chunk after the final row: wrote=%v err=%v, want it dropped", wrote, err)
	}
	if got, _ = pg.ReadRunOutputChunks(ctx, run, 100); got.Found {
		t.Fatal("a late chunk recreated what the final row replaced")
	}

	// A row from chunks: a capture gap, incomplete, with the bytes; never over a final row.
	if res, err := pg.SaveGapRunOutput(ctx, run2, "stdout", "", "run", 100); err != nil || res != store.GapRowFromChunks {
		t.Fatalf("a row from chunks: %v err=%v", res, err)
	}
	row, found, _ := pg.GetRunOutput(ctx, run2)
	if !found || row.CapturedAt == nil || !row.CaptureGap || !row.Incomplete || !row.Truncated || string(row.Output) != "ccccdddd" || row.MaskScope != "run" {
		t.Fatalf("row from chunks = %+v, want an incomplete capture gap holding the chunk bytes", row)
	}
	if got, _ = pg.ReadRunOutputChunks(ctx, run2, 100); got.Found {
		t.Fatal("chunks survived the row written from them")
	}
	if res, err := pg.SaveGapRunOutput(ctx, run, "stdout", "", "run", 100); err != nil || res != store.GapRowNone {
		t.Fatalf("a gap row over the final row: %v err=%v, want GapRowNone", res, err)
	}

	// An erasure deletes the chunks with the rows, and every writer and reader then refuses.
	run3 := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if _, err := pg.AppendRunOutputChunk(ctx, run3, "r", []byte("secret-ish output"), 0, 0, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := pg.EraseRunOutputs(ctx, []uuid.UUID{run3}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_output_chunks WHERE run_id = $1`, run3).Scan(&left); err != nil {
		t.Fatalf("count the erased run's chunks: %v", err)
	}
	if left != 0 {
		t.Fatalf("%d chunks left after the erasure", left)
	}
	if _, err := pg.AppendRunOutputChunk(ctx, run3, "late", []byte("x"), 0, 0, 1<<20); !errors.Is(err, store.ErrRunOutputErased) {
		t.Errorf("a chunk after the erasure: %v, want ErrRunOutputErased", err)
	}
	if _, err := pg.ReadRunOutputChunks(ctx, run3, 10); !errors.Is(err, store.ErrRunOutputErased) {
		t.Errorf("a read after the erasure: %v, want ErrRunOutputErased", err)
	}
	if _, err := pg.SaveGapRunOutput(ctx, run3, "stdout", "", "", 10); !errors.Is(err, store.ErrRunOutputErased) {
		t.Errorf("a row from chunks after the erasure: %v, want ErrRunOutputErased", err)
	}
}

// One holder at a time; a lapsed lease is free; the holder is the identity every check is made
// against; a take-over deletes the row.
func TestPG_AttachLeases(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	a, b := uuid.New(), uuid.New()
	lease := func(id uuid.UUID, replica string) store.AttachLease {
		return store.AttachLease{RunID: run, HolderID: id, Replica: replica, Principal: "alice", Source: "web", Since: time.Now().UTC()}
	}

	if ok, err := pg.AcquireAttachLease(ctx, lease(a, "A"), uuid.Nil, time.Minute); err != nil || !ok {
		t.Fatalf("a free lease: ok=%v err=%v", ok, err)
	}
	if ok, err := pg.AcquireAttachLease(ctx, lease(b, "B"), uuid.Nil, time.Minute); err != nil || ok {
		t.Fatalf("a held lease taken by another: ok=%v err=%v, want refused", ok, err)
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, a); !held {
		t.Error("the holder does not hold its lease")
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, b); held {
		t.Error("another holder holds a lease it was refused")
	}
	if ok, _ := pg.RenewAttachLease(ctx, run, b, time.Minute); ok {
		t.Error("a non-holder renewed the lease")
	}
	// A hand-off names the holder it takes from.
	if ok, err := pg.AcquireAttachLease(ctx, lease(b, "B"), a, time.Minute); err != nil || !ok {
		t.Fatalf("a hand-off from the holder: ok=%v err=%v", ok, err)
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, a); held {
		t.Error("the previous holder still holds the lease after a hand-off")
	}
	got, found, err := pg.GetAttachLease(ctx, run)
	if err != nil || !found || got.HolderID != b || got.Replica != "B" || !got.Live || got.Epoch < 2 {
		t.Fatalf("lease = %+v found=%v err=%v, want B's, live, a later epoch", got, found, err)
	}

	// A take-over reserves the slot for the taker: the displaced holder fails its next check,
	// another client cannot take the slot, the taker's client can, and a release by a non-holder
	// deletes nothing.
	if released, _ := pg.ReleaseAttachLease(ctx, run, a); released {
		t.Error("a non-holder released the lease")
	}
	prev, reservation, found, err := pg.ReserveAttachLease(ctx, run, uuid.Nil, "admin", "B", time.Minute)
	if err != nil || !found || prev.HolderID != b || reservation == uuid.Nil || reservation == b {
		t.Fatalf("take-over replaced %+v (reservation %s) found=%v err=%v, want B's lease replaced by a reservation", prev, reservation, found, err)
	}
	if ok, _ := pg.RenewAttachLease(ctx, run, b, time.Minute); ok {
		t.Error("the displaced holder renewed a lease that was taken over")
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, b); held {
		t.Error("the displaced holder still holds the lease")
	}
	if ok, _ := pg.AcquireAttachLease(ctx, store.AttachLease{RunID: run, HolderID: a, Replica: "A", Principal: "alice", Source: "web", Since: time.Now().UTC()}, uuid.Nil, time.Minute); ok {
		t.Error("a bystander took the slot reserved for the taker")
	}
	if _, _, found, _ := pg.ReserveAttachLease(ctx, run, b, "admin", "B", time.Minute); found {
		t.Error("a take-over named a holder that no longer holds the lease and still replaced the lease")
	}
	if _, _, found, _ := pg.ReserveAttachLease(ctx, run, uuid.Nil, "other", "B", time.Minute); found {
		t.Error("a second take-over replaced the first taker's reservation and named it the displaced holder")
	}
	taker := uuid.New()
	if ok, err := pg.AcquireAttachLease(ctx, store.AttachLease{RunID: run, HolderID: taker, Replica: "B", Principal: "admin", Source: "web", Since: time.Now().UTC()}, uuid.Nil, time.Minute); err != nil || !ok {
		t.Fatalf("the taker's client could not take its reservation: ok=%v err=%v", ok, err)
	}
	if got, _, _ = pg.GetAttachLease(ctx, run); got.HolderID != taker || got.Source != "web" {
		t.Fatalf("lease after the taker took it = %+v, want the taker's client as a web holder", got)
	}

	// A released lease is free, and a lapsed one is free to anyone.
	if released, _ := pg.ReleaseAttachLease(ctx, run, taker); !released {
		t.Fatal("the holder could not release its lease")
	}
	if ok, _ := pg.AcquireAttachLease(ctx, lease(a, "A"), uuid.Nil, time.Minute); !ok {
		t.Fatal("could not take a free lease")
	}
	// The ttl sets the expiry: a minute from the database's now when it was taken, so at most a
	// minute from now, and not far less.
	var left float64
	if err := pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM expires_at - now())::float8 FROM run_attach_leases WHERE run_id = $1`, run).Scan(&left); err != nil {
		t.Fatalf("read the lease expiry: %v", err)
	}
	if left <= 30 || left > 60 {
		t.Fatalf("the lease expires %.1fs from now, want the one-minute ttl (30s, 60s]", left)
	}
	// Lapse the lease by moving its expiry into the past instead of sleeping past a short ttl,
	// so a loaded box or a stepped clock cannot change the outcome.
	if _, err := pool.Exec(ctx, `UPDATE run_attach_leases SET expires_at = now() - interval '1 second' WHERE run_id = $1`, run); err != nil {
		t.Fatalf("lapse the lease: %v", err)
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, a); held {
		t.Error("a lapsed lease is still held")
	}
	if ok, err := pg.AcquireAttachLease(ctx, lease(b, "B"), uuid.Nil, time.Minute); err != nil || !ok {
		t.Fatalf("a lapsed lease taken by another: ok=%v err=%v", ok, err)
	}
}

// A holder takes its own lease back when the row is gone, lapsed or still its own, and never
// when another holder has it live, a take-over's reservation for the holder's own principal
// included.
func TestPG_ReacquireAttachLease(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	a, b := uuid.New(), uuid.New()
	lease := func(id uuid.UUID) store.AttachLease {
		return store.AttachLease{RunID: run, HolderID: id, Replica: "A", Principal: "alice", Source: "web", Since: time.Now().UTC()}
	}
	lapse := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE run_attach_leases SET expires_at = now() - interval '1 second' WHERE run_id = $1`, run); err != nil {
			t.Fatalf("lapse the lease: %v", err)
		}
	}
	holder := func() uuid.UUID {
		t.Helper()
		got, found, err := pg.GetAttachLease(ctx, run)
		if err != nil || !found {
			return uuid.Nil
		}
		return got.HolderID
	}

	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || !ok {
		t.Fatalf("a free lease: ok=%v err=%v", ok, err)
	}
	lapse()
	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || !ok {
		t.Fatalf("its own lapsed lease: ok=%v err=%v", ok, err)
	}
	if held, _ := pg.HoldsAttachLease(ctx, run, a); !held {
		t.Fatal("the holder does not hold the lease it took back")
	}
	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || !ok {
		t.Fatalf("its own live lease: ok=%v err=%v", ok, err)
	}

	lapse()
	if ok, _ := pg.AcquireAttachLease(ctx, lease(b), uuid.Nil, time.Minute); !ok {
		t.Fatal("another client could not take the lapsed lease")
	}
	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || ok || holder() != b {
		t.Fatalf("another holder's live lease: ok=%v err=%v holder=%s, want refused and b still the holder", ok, err, holder())
	}

	_, reservation, found, err := pg.ReserveAttachLease(ctx, run, b, "alice", "B", time.Minute)
	if err != nil || !found {
		t.Fatalf("reserve for alice: found=%v err=%v", found, err)
	}
	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || ok || holder() != reservation {
		t.Fatalf("a live reservation for the holder's own principal: ok=%v err=%v holder=%s, want refused and the reservation kept", ok, err, holder())
	}

	lapse()
	if ok, err := pg.ReacquireAttachLease(ctx, lease(a), time.Minute); err != nil || !ok || holder() != a {
		t.Fatalf("a lapsed reservation: ok=%v err=%v holder=%s, want a's again", ok, err, holder())
	}
}

// One statement renews every key whose holder still holds a live lease, and only those: a key that names
// another holder, or a lapsed row, is left out and its row is not moved.
func TestPG_RenewAttachLeases(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	var runs [4]uuid.UUID
	for i := range runs {
		runs[i] = persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	}
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	acquire := func(run, holder uuid.UUID, ttl time.Duration) {
		t.Helper()
		l := store.AttachLease{RunID: run, HolderID: holder, Replica: "A", Principal: "alice", Source: "web", Since: time.Now().UTC()}
		if ok, err := pg.AcquireAttachLease(ctx, l, uuid.Nil, ttl); err != nil || !ok {
			t.Fatalf("acquire: ok=%v err=%v", ok, err)
		}
	}
	acquire(runs[0], a, time.Second*30)
	acquire(runs[1], b, time.Second*30)
	acquire(runs[2], c, time.Millisecond)
	acquire(runs[3], d, time.Second*30)
	time.Sleep(20 * time.Millisecond)
	expiry := func(run uuid.UUID) time.Time {
		t.Helper()
		got, found, err := pg.GetAttachLease(ctx, run)
		if err != nil || !found {
			t.Fatalf("read the lease of %s: found=%v err=%v", run, found, err)
		}
		return got.ExpiresAt
	}
	before := [4]time.Time{expiry(runs[0]), expiry(runs[1]), expiry(runs[2]), expiry(runs[3])}

	// B's key names the wrong holder and C's row has lapsed.
	got, err := pg.RenewAttachLeases(ctx, []store.AttachLeaseKey{{RunID: runs[0], HolderID: a}, {RunID: runs[1], HolderID: a}, {RunID: runs[2], HolderID: c}, {RunID: runs[3], HolderID: d}}, time.Minute)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if len(got) != 2 || !got[store.AttachLeaseKey{RunID: runs[0], HolderID: a}] || !got[store.AttachLeaseKey{RunID: runs[3], HolderID: d}] {
		t.Fatalf("renewed = %v, want exactly A's and D's keys", got)
	}
	for i, want := range [4]bool{true, false, false, true} {
		if moved := expiry(runs[i]).After(before[i]); moved != want {
			t.Errorf("run %d expiry moved = %v, want %v", i, moved, want)
		}
	}
	if got, err := pg.RenewAttachLeases(ctx, nil, time.Minute); err != nil || len(got) != 0 {
		t.Fatalf("no keys: got %v err=%v, want an empty map", got, err)
	}
}

// The count moves at each end's start and finish, and an end that never finished stops counting
// as running after ADOSignInEndsStaleAfter.
func TestPG_ADOSignInEnds(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)

	st, err := pg.ADOSignInEnds(ctx, "alice")
	if err != nil || st.Gen != 0 || st.Running {
		t.Fatalf("a person with no row = %+v err=%v, want gen 0 and nothing running", st, err)
	}
	if err := pg.BeginADOSignInEnd(ctx, "alice", "disconnect"); err != nil {
		t.Fatal(err)
	}
	st, _ = pg.ADOSignInEnds(ctx, "alice")
	if st.Gen != 1 || !st.Running || st.Reason != "disconnect" {
		t.Fatalf("after begin = %+v, want gen 1, running, reason disconnect", st)
	}
	if err := pg.FinishADOSignInEnd(ctx, "alice", "disconnect"); err != nil {
		t.Fatal(err)
	}
	st, _ = pg.ADOSignInEnds(ctx, "alice")
	if st.Gen != 2 || st.Running {
		t.Fatalf("after finish = %+v, want gen 2 and nothing running", st)
	}
	if other, _ := pg.ADOSignInEnds(ctx, "bob"); other.Gen != 0 {
		t.Fatalf("another person's count moved: %+v", other)
	}

	// An end whose replica died.
	if err := pg.BeginADOSignInEnd(ctx, "alice", "offboarding"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ado_signin_ends SET updated_at = now() - interval '11 minutes' WHERE owner = 'alice'`); err != nil {
		t.Fatal(err)
	}
	if st, _ = pg.ADOSignInEnds(ctx, "alice"); st.Running {
		t.Fatalf("an end that began 11 minutes ago and never finished still counts as running: %+v", st)
	}
	if st.Reason != "offboarding" {
		t.Errorf("reason = %q", st.Reason)
	}
}
