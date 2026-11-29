// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The audit row of the run-history retention sweep: one per tick that deleted runs, whatever happened between the
// deletes and the row. Guarded by WARDYN_TEST_PG like the rest of this package's Postgres tests.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// addExpiredRuns makes n ended runs past the retention window.
func addExpiredRuns(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	for range n {
		r := persistRun(t, context.Background(), pool, newRun(types.RunRunning))
		endRun(t, pool, r.ID, types.RunStopped, 40)
	}
}

type retentionReceipt struct{ Deleted, RetentionSec, Receipt int64 }

// receiptRows reads every run.retention.sweep audit row, oldest first.
func receiptRows(t *testing.T, pool *pgxpool.Pool) []retentionReceipt {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT data FROM audit_events WHERE action = 'run.retention.sweep' ORDER BY seq + 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []retentionReceipt
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var d struct {
			Deleted      int64 `json:"deleted"`
			RetentionSec int64 `json:"retention_sec"`
			Receipt      int64 `json:"receipt"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, retentionReceipt{d.Deleted, d.RetentionSec, d.Receipt})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func recordReceipt(t *testing.T, st store.PG) int {
	t.Helper()
	n, err := st.RecordRunRetentionReceipt(context.Background())
	if err != nil {
		t.Fatalf("RecordRunRetentionReceipt: %v", err)
	}
	return n
}

// A tick's batches commit one after another and the process then restarts: the receipt, written by a store that
// never saw a batch, counts all of them in ONE row, carries the window, and a second call writes nothing.
func TestRunRetentionReceiptSumsBatchesAcrossARestartPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	addExpiredRuns(t, pool, 5)
	for _, want := range []int{2, 2, 1} {
		if n := deleteExpired(t, store.NewPG(pool), 2); n != want {
			t.Fatalf("batch deleted %d, want %d", n, want)
		}
	}
	if rows := receiptRows(t, pool); len(rows) != 0 {
		t.Fatalf("%d audit rows before any receipt, want 0", len(rows))
	}

	restarted := store.NewPG(pool) // a new process: nothing in memory
	if n := recordReceipt(t, restarted); n != 5 {
		t.Fatalf("receipt counted %d runs, want 5", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 || got[0] != (retentionReceipt{5, int64(retentionWindow.Seconds()), 1}) {
		t.Fatalf("audit rows = %+v, want one {Deleted:5 RetentionSec:%d Receipt:1}", got, int64(retentionWindow.Seconds()))
	}
	if n := recordReceipt(t, restarted); n != 0 {
		t.Fatalf("second receipt counted %d, want 0", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 {
		t.Fatalf("%d audit rows after the second call, want still 1", len(got))
	}
}

// A tick that deleted nothing and owes nothing writes no row, before and after a receipt.
func TestRunRetentionReceiptNothingOwedWritesNothingPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	if n := recordReceipt(t, st); n != 0 {
		t.Fatalf("receipt with no runs deleted counted %d, want 0", n)
	}
	addExpiredRuns(t, pool, 1)
	deleteExpired(t, st, 10)
	recordReceipt(t, st)
	if n := deleteExpired(t, st, 10); n != 0 {
		t.Fatalf("second sweep deleted %d, want 0", n)
	}
	if n := recordReceipt(t, st); n != 0 {
		t.Fatalf("receipt after an empty sweep counted %d, want 0", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 {
		t.Fatalf("%d audit rows, want 1", len(got))
	}
}

// The append fails after the runs are committed gone: no row, and the count is still owed. The next tick pays it
// first, as its own row, before it deletes under its own window: the retried row counts only what that tick owed,
// and the runs deleted since get a row of their own. The call is shown to be waiting on the audit chain lock (a
// backend of this database waiting on an advisory lock, read from pg_stat_activity) before it is cancelled.
func TestPG_RunRetentionReceiptFailedAppendIsOwedAgain(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	addExpiredRuns(t, pool, 2)
	deleteExpired(t, st, 10)

	// The lock is held on a connection outside pool, so this goroutine polls through pool (WARDYN_TEST_POOL_GUARD).
	// A poll inside the held transaction would read one pg_stat_activity snapshot for the whole transaction.
	hold, err := outsideConn(t, pool).BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background()) //nolint:errcheck // already rolled back below
	if _, err := hold.Exec(context.Background(), `SELECT pg_advisory_xact_lock($1)`, db.AuditChainLockKey); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := st.RecordRunRetentionReceipt(ctx)
		done <- err
	}()
	waiting := false
	for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if !waiting {
		t.Fatal("the receipt never waited on the audit chain lock; the held lock was not what it met")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the receipt succeeded while the audit chain was held; want an error")
	}
	if err := hold.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := receiptRows(t, pool); len(got) != 0 {
		t.Fatalf("%d audit rows after the failed receipt, want 0", len(got))
	}

	// The next tick: its opening receipt, then its own deletes and receipt.
	if n := recordReceipt(t, st); n != 2 {
		t.Fatalf("retried receipt counted %d runs, want 2", n)
	}
	addExpiredRuns(t, pool, 1)
	deleteExpired(t, st, 10)
	if n := recordReceipt(t, st); n != 1 {
		t.Fatalf("the next tick's own receipt counted %d runs, want 1", n)
	}
	got := receiptRows(t, pool)
	w := int64(retentionWindow.Seconds())
	if len(got) != 2 || got[0] != (retentionReceipt{2, w, 1}) || got[1] != (retentionReceipt{1, w, 2}) {
		t.Fatalf("audit rows = %+v, want [{2 %d 1} {1 %d 2}]", got, w, w)
	}
	if n := recordReceipt(t, st); n != 0 || len(receiptRows(t, pool)) != 2 {
		t.Fatalf("a further receipt counted %d, rows %d; want 0 and 2", n, len(receiptRows(t, pool)))
	}
}

// The window changes across a restart: the count owed under the old window is written with the old window, and the
// new tick's own deletes with the new one, as two rows. A count still owed when a batch under another window
// commits keeps the window it was owed under (the tick never lets that happen, the store does not allow it).
func TestRunRetentionReceiptKeepsTheWindowItWasOwedUnderPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	old, wider := 30*24*time.Hour, 45*24*time.Hour
	oldRun := func() {
		r := persistRun(t, ctx, pool, newRun(types.RunRunning))
		endRun(t, pool, r.ID, types.RunStopped, 90)
	}
	oldRun()
	if n, err := store.NewPG(pool).DeleteExpiredRuns(ctx, old, 10); err != nil || n != 1 {
		t.Fatalf("delete under 30 days = %d, %v; want 1", n, err)
	}
	restarted := store.NewPG(pool)
	if n := recordReceipt(t, restarted); n != 1 { // the new tick's opening receipt
		t.Fatalf("opening receipt counted %d, want 1", n)
	}
	oldRun()
	if n, err := restarted.DeleteExpiredRuns(ctx, wider, 10); err != nil || n != 1 {
		t.Fatalf("delete under 45 days = %d, %v; want 1", n, err)
	}
	recordReceipt(t, restarted)
	got := receiptRows(t, pool)
	if len(got) != 2 || got[0] != (retentionReceipt{1, int64(old.Seconds()), 1}) || got[1] != (retentionReceipt{1, int64(wider.Seconds()), 2}) {
		t.Fatalf("audit rows = %+v, want one under each window", got)
	}

	oldRun()
	oldRun()
	if _, err := restarted.DeleteExpiredRuns(ctx, old, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.DeleteExpiredRuns(ctx, wider, 1); err != nil {
		t.Fatal(err)
	}
	recordReceipt(t, restarted)
	if got := receiptRows(t, pool); len(got) != 3 || got[2] != (retentionReceipt{2, int64(old.Seconds()), 3}) {
		t.Fatalf("audit rows = %+v, want a third row counting 2 under the 30-day window it was first owed under", got)
	}
}

// A leader that lost its term finishes late: its closing receipt, for tick N, runs after the successor's tick N+1 has
// paid N's count and begun to accumulate its own. N's late receipt finds a count that is not its own and leaves
// it, and a batch of N that is still going cannot add to it either (its delete is rolled back); N+1's count survives
// whole and is written as N+1's one row.
func TestRunRetentionReceiptLateDrainSparesTheNextTickPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	tickN, tickN1 := store.WithRunRetentionTick(ctx, uuid.New()), store.WithRunRetentionTick(ctx, uuid.New())

	addExpiredRuns(t, pool, 2)
	if n, err := st.DeleteExpiredRuns(tickN, retentionWindow, 10); err != nil || n != 2 {
		t.Fatalf("tick N batch = %d, %v; want 2", n, err)
	}
	if n := recordReceipt(t, st); n != 2 { // N+1's opening receipt: whatever is owed
		t.Fatalf("opening receipt counted %d, want 2", n)
	}
	addExpiredRuns(t, pool, 3)
	if n, err := st.DeleteExpiredRuns(tickN1, retentionWindow, 2); err != nil || n != 2 {
		t.Fatalf("tick N+1 batch = %d, %v; want 2", n, err)
	}

	if n, err := st.RecordRunRetentionReceipt(tickN); err != nil || n != 0 {
		t.Fatalf("late receipt of tick N = %d, %v; want 0 and no error", n, err)
	}
	stale := persistRun(t, ctx, pool, newRun(types.RunRunning))
	endRun(t, pool, stale.ID, types.RunStopped, 40)
	if _, err := st.DeleteExpiredRuns(tickN, retentionWindow, 10); !errors.Is(err, store.ErrRunRetentionOwed) {
		t.Fatalf("a late batch of tick N = %v, want ErrRunRetentionOwed", err)
	}
	if !runExists(t, pool, stale.ID) {
		t.Fatal("the late batch's delete was not rolled back")
	}
	if got := receiptRows(t, pool); len(got) != 1 {
		t.Fatalf("%d audit rows after the late calls, want 1 (tick N's)", len(got))
	}

	if n, err := st.DeleteExpiredRuns(tickN1, retentionWindow, 10); err != nil || n != 2 { // N+1's second batch: 1 left of its 3, plus the late run
		t.Fatalf("tick N+1 second batch = %d, %v; want 2", n, err)
	}
	if n, err := st.RecordRunRetentionReceipt(tickN1); err != nil || n != 4 {
		t.Fatalf("tick N+1's receipt = %d, %v; want 4", n, err)
	}
	got := receiptRows(t, pool)
	w := int64(retentionWindow.Seconds())
	if len(got) != 2 || got[0] != (retentionReceipt{2, w, 1}) || got[1] != (retentionReceipt{4, w, 2}) {
		t.Fatalf("audit rows = %+v, want [{2 %d 1} {4 %d 2}]", got, w, w)
	}
}

// A leadership change can split one sweep's deletions across two receipts: the successor's opening receipt pays
// tick N's count, then a batch of N that was still running commits its delete and reopens the empty counter, and N's
// closing receipt writes it as a second row. Each row keeps its own count and no run goes uncounted.
func TestRunRetentionReceiptLateBatchOfASupersededTickGetsItsOwnRowPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	tickN := store.WithRunRetentionTick(ctx, uuid.New())

	addExpiredRuns(t, pool, 2)
	if n, err := st.DeleteExpiredRuns(tickN, retentionWindow, 10); err != nil || n != 2 {
		t.Fatalf("tick N batch = %d, %v; want 2", n, err)
	}
	if n := recordReceipt(t, st); n != 2 { // the successor's opening receipt, no tick named
		t.Fatalf("opening receipt counted %d, want 2", n)
	}
	addExpiredRuns(t, pool, 1)
	if n, err := st.DeleteExpiredRuns(tickN, retentionWindow, 10); err != nil || n != 1 {
		t.Fatalf("late batch of tick N = %d, %v; want 1", n, err)
	}
	if n, err := st.RecordRunRetentionReceipt(tickN); err != nil || n != 1 {
		t.Fatalf("tick N's closing receipt = %d, %v; want 1", n, err)
	}
	got := receiptRows(t, pool)
	w := int64(retentionWindow.Seconds())
	if len(got) != 2 || got[0] != (retentionReceipt{2, w, 1}) || got[1] != (retentionReceipt{1, w, 2}) {
		t.Fatalf("audit rows = %+v, want [{2 %d 1} {1 %d 2}] (3 runs in all)", got, w, w)
	}
}

// The batches of one tick share one cutoff, the database time of the first batch minus the window. After the first
// batch the edge run's end is set to one microsecond inside the window measured from a database time read back
// then, so it is inside the first batch's window too, and strictly before any later database time: the same tick's
// second batch keeps it, and a fresh tick, once the first tick's count is paid, deletes it. No sleep.
func TestDeleteExpiredRunsBatchesOfATickShareACutoffPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	tick := store.WithRunRetentionTick(ctx, uuid.New())

	addExpiredRuns(t, pool, 1)
	edge := persistRun(t, ctx, pool, newRun(types.RunRunning))
	retentionExec(t, pool, `UPDATE agent_runs SET state = $2, ended_at = now(), sandbox_ref = '' WHERE id = $1`, edge.ID, string(types.RunStopped))
	if n, err := st.DeleteExpiredRuns(tick, retentionWindow, 10); err != nil || n != 1 {
		t.Fatalf("first batch = %d, %v; want 1 (the old run; the edge run ended just now)", n, err)
	}
	// The tick's cutoff was taken at or before this instant.
	var after time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	retentionExec(t, pool, `UPDATE agent_runs SET ended_at = $2::timestamptz - make_interval(secs => $3::bigint) + interval '1 microsecond' WHERE id = $1`,
		edge.ID, after, int64(retentionWindow.Seconds()))
	var moved bool
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp() > $1::timestamptz + interval '1 microsecond'`, after).Scan(&moved); err != nil || !moved {
		t.Fatalf("the database clock did not move past the edge run's end: %v, %v", moved, err)
	}
	if n, err := st.DeleteExpiredRuns(tick, retentionWindow, 10); err != nil || n != 0 {
		t.Fatalf("second batch of the same tick = %d, %v; want 0 (same cutoff)", n, err)
	}
	if !runExists(t, pool, edge.ID) {
		t.Fatal("the second batch deleted a run the first batch's cutoff keeps")
	}

	// A fresh tick measures from its own time, past the edge run's end; the first tick's count is paid first.
	if n, err := st.RecordRunRetentionReceipt(tick); err != nil || n != 1 {
		t.Fatalf("the first tick's receipt = %d, %v; want 1", n, err)
	}
	fresh := store.WithRunRetentionTick(ctx, uuid.New())
	if n, err := st.DeleteExpiredRuns(fresh, retentionWindow, 10); err != nil || n != 1 {
		t.Fatalf("a fresh tick's batch = %d, %v; want 1 (it measures from its own time)", n, err)
	}
	if runExists(t, pool, edge.ID) {
		t.Fatal("the fresh tick kept the edge run")
	}
}

// The receipt row's lock is held by another transaction: the call is bounded by its own deadline, whatever its
// context says (it runs detached from the leader term), returns an error, writes no row, and leaves the count owed
// for the next call. This is the row lock, apart from the audit chain lock of the failed-append test.
func TestRunRetentionReceiptHeldRowLockIsBoundedAndKeepsTheCountPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	addExpiredRuns(t, pool, 2)
	deleteExpired(t, st, 10)

	// The row is held on a connection outside pool: this goroutine then records through pool (WARDYN_TEST_POOL_GUARD).
	hold, err := outsideConn(t, pool).BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(ctx) //nolint:errcheck // already rolled back below
	if _, err := hold.Exec(ctx, `SELECT 1 FROM run_retention_receipts WHERE id = 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	store.SetRunRetentionReceiptTimeout(t, 500*time.Millisecond)
	start := time.Now()
	_, err = st.RecordRunRetentionReceipt(context.WithoutCancel(ctx)) // no deadline of its own, as the worker's
	if err == nil {
		t.Fatal("the receipt succeeded while another transaction held the receipt row; want an error")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the receipt took %v on a held row, want it bounded near 500ms", took)
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := receiptRows(t, pool); len(got) != 0 {
		t.Fatalf("%d audit rows after the bounded call, want 0", len(got))
	}
	store.SetRunRetentionReceiptTimeout(t, 30*time.Second)
	if n := recordReceipt(t, st); n != 2 {
		t.Fatalf("the next call counted %d runs, want 2 (still owed)", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 || got[0].Deleted != 2 {
		t.Fatalf("audit rows = %+v, want exactly one counting 2", got)
	}
}

// With the window off, the worker only calls the receipt: a count owed from before the setting was turned off gets
// its one row, a run that is past a window stays, and a later call writes nothing.
func TestRunRetentionReceiptWithTheWindowOffDeletesNothingPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	addExpiredRuns(t, pool, 2)
	deleteExpired(t, store.NewPG(pool), 10)
	eligible := persistRun(t, ctx, pool, newRun(types.RunRunning))
	endRun(t, pool, eligible.ID, types.RunStopped, 40)

	restarted := store.NewPG(pool)
	if n := recordReceipt(t, restarted); n != 2 {
		t.Fatalf("receipt counted %d runs, want 2", n)
	}
	if n := recordReceipt(t, restarted); n != 0 {
		t.Fatalf("a later receipt counted %d, want 0", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 || got[0].Deleted != 2 {
		t.Fatalf("audit rows = %+v, want exactly one counting 2", got)
	}
	if !runExists(t, pool, eligible.ID) {
		t.Fatal("a run past the window was deleted by the receipt")
	}
	var runs, tombstones int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM agent_runs), (SELECT count(*) FROM run_history_tombstones)`).Scan(&runs, &tombstones); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || tombstones != 2 {
		t.Fatalf("runs = %d, tombstones = %d after the receipts; want 1 and 2 (nothing deleted by them)", runs, tombstones)
	}
}

// Callers that never see each other's answer (a leader term that overlaps another's, or a retry after a lost
// reply) write the row once: the cursor and the row move in one transaction under the count's row lock, and
// the runs are counted in exactly one of the answers.
func TestPG_RunRetentionReceiptConcurrentCallersWriteOnce(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	addExpiredRuns(t, pool, 4)
	deleteExpired(t, st, 10)

	var wg sync.WaitGroup
	counts := make([]int, 6)
	errs := make([]error, len(counts))
	for i := range counts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i], errs[i] = store.NewPG(pool).RecordRunRetentionReceipt(context.Background())
		}()
	}
	wg.Wait()
	total := 0
	for i := range counts {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		total += counts[i]
	}
	if total != 4 {
		t.Fatalf("callers counted %d runs between them, want 4", total)
	}
	if got := receiptRows(t, pool); len(got) != 1 || got[0].Deleted != 4 {
		t.Fatalf("audit rows = %+v, want exactly one counting 4", got)
	}
	var pending, cursor int64
	if err := pool.QueryRow(context.Background(), `SELECT pending_deleted, receipts FROM run_retention_receipts WHERE id = 1`).Scan(&pending, &cursor); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || cursor != 1 {
		t.Fatalf("pending = %d, cursor = %d; want 0 and 1", pending, cursor)
	}
}
