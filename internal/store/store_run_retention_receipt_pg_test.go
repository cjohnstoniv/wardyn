// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The audit row of the run-history retention sweep: one per tick that deleted runs, whatever happened between the
// deletes and the row. Guarded by WARDYN_TEST_PG like the rest of this package's Postgres tests.
package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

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

// The append fails (the audit chain is held past the call's deadline) after the runs are committed gone: no row
// and the count is still owed, so the next receipt, also covering runs deleted since, writes it once.
func TestRunRetentionReceiptFailedAppendIsOwedAgainPG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	addExpiredRuns(t, pool, 2)
	deleteExpired(t, st, 10)

	hold, err := pool.BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background()) //nolint:errcheck // already committed or rolled back below
	if _, err := hold.Exec(context.Background(), `SELECT pg_advisory_xact_lock($1)`, db.AuditChainLockKey); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := st.RecordRunRetentionReceipt(ctx); err == nil {
		t.Fatal("the receipt succeeded while the audit chain was held; want an error")
	}
	if err := hold.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := receiptRows(t, pool); len(got) != 0 {
		t.Fatalf("%d audit rows after the failed receipt, want 0", len(got))
	}

	addExpiredRuns(t, pool, 1)
	deleteExpired(t, st, 10)
	if n := recordReceipt(t, st); n != 3 {
		t.Fatalf("retried receipt counted %d runs, want 3", n)
	}
	if got := receiptRows(t, pool); len(got) != 1 || got[0].Deleted != 3 || got[0].Receipt != 1 {
		t.Fatalf("audit rows = %+v, want one counting 3 as receipt 1", got)
	}
	if n := recordReceipt(t, st); n != 0 || len(receiptRows(t, pool)) != 1 {
		t.Fatalf("a further receipt counted %d, rows %d; want 0 and 1", n, len(receiptRows(t, pool)))
	}
}

// Callers that never see each other's answer (a leader term that overlaps another's, or a retry after a lost
// reply) write the row once: the cursor and the row move in one transaction under the count's row lock, and
// the runs are counted in exactly one of the answers.
func TestRunRetentionReceiptConcurrentCallersWriteOncePG(t *testing.T) {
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
