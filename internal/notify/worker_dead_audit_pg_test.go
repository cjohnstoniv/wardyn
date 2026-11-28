// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// committedFailedRows counts the approval.notify.failed rows in the audit table for one approval.
func (h *harness) committedFailedRows(t *testing.T, approvalID uuid.UUID) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = 'approval.notify.failed' AND target = $1`, approvalID.String()).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	return n
}

// TestWorker_ADeadRowWaitsForItsAuditRow: the dead state and its audit row commit together, so a row whose
// audit write fails stays sending and a later claim finishes it with exactly one row.
func TestWorker_ADeadRowWaitsForItsAuditRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	h := newHarness(t, chanJSON(srv.URL, ""))
	a := h.raise(t, h.run(t), `{"host":"x.example"}`, "")
	if _, err := h.pool.Exec(context.Background(), `UPDATE approval_notifications SET due_at = now() - interval '61 minutes', next_attempt_at = now() - interval '61 minutes' WHERE approval_id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	w := notify.NewWorker(notify.Deps{Pool: h.pool, Config: h.cfg, DeadAudit: notify.DeadAudit{
		Append: func(ctx context.Context, tx pgx.Tx, ev *types.AuditEvent) error {
			if calls.Add(1) == 1 {
				return errors.New("audit write refused")
			}
			return store.InsertAuditEventTx(ctx, tx, ev)
		},
		Sink: recSink{h.rec},
	}})
	if _, err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := h.row(t, a.ID); r.State != "sending" || r.Attempts != 1 {
		t.Fatalf("after a failed audit write the row = %+v, want sending with 1 attempt", r)
	}
	if n := h.committedFailedRows(t, a.ID); n != 0 {
		t.Fatalf("%d committed rows after the failed write, want 0", n)
	}
	if n := len(h.rec.byAction("approval.notify.failed")); n != 0 {
		t.Fatalf("%d events reached the sink for a write that did not commit, want 0", n)
	}
	if _, err := h.pool.Exec(context.Background(), `UPDATE approval_notifications SET lease_until = now() - interval '1 second' WHERE approval_id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := h.row(t, a.ID); r.State != "dead" || r.LastError != "expired" {
		t.Fatalf("after the lease lapsed the row = %+v, want dead/expired", r)
	}
	if n := h.committedFailedRows(t, a.ID); n != 1 {
		t.Fatalf("%d committed rows, want 1", n)
	}
	if n := len(h.rec.byAction("approval.notify.failed")); n != 1 {
		t.Fatalf("%d events reached the sink, want 1", n)
	}
}

// TestWorker_ADeadRowAfterAFactsReadFailureCarriesItsRun: when the last attempt cannot read the approval's
// facts, the dead row still names the approval's run.
func TestWorker_ADeadRowAfterAFactsReadFailureCarriesItsRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	h := newHarness(t, chanJSON(srv.URL, ""))
	runID := h.run(t)
	a := h.raise(t, runID, `{"host":"x.example"}`, "")
	if _, err := h.pool.Exec(context.Background(), `UPDATE approval_notifications SET attempts = 4 WHERE approval_id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notify.SetFactsQueryForTest(`SELECT 1 FROM no_such_table`))
	if _, err := h.worker(nil, nil).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := h.row(t, a.ID); r.State != "dead" || r.LastError != "store_error" {
		t.Fatalf("row = %+v, want dead/store_error", r)
	}
	if n := h.committedFailedRows(t, a.ID); n != 1 {
		t.Fatalf("%d committed rows, want 1", n)
	}
	var got *uuid.UUID
	if err := h.pool.QueryRow(context.Background(),
		`SELECT run_id FROM audit_events WHERE action = 'approval.notify.failed' AND target = $1`, a.ID.String()).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != runID {
		t.Fatalf("committed row's run_id = %v, want %s", got, runID)
	}
	evs := h.rec.byAction("approval.notify.failed")
	if len(evs) != 1 || evs[0].RunID == nil || *evs[0].RunID != runID {
		t.Fatalf("sink events = %+v, want one carrying run %s", evs, runID)
	}
}

// TestWorker_AStaleDeadFinaliserWritesNoAuditRow: a replica whose lease was reclaimed and whose send ended
// dead writes neither the dead state nor its audit row; the new claimant's result stands.
func TestWorker_AStaleDeadFinaliserWritesNoAuditRow(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-release // the first claimant is stuck mid-send
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}))
	defer srv.Close()
	h := newHarness(t, chanJSON(srv.URL, ""))
	a := h.raise(t, h.run(t), `{"host":"x.example"}`, "")

	slow := h.worker(nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := slow.Tick(context.Background()); err != nil {
			t.Errorf("slow tick: %v", err)
		}
	}()
	<-started
	if _, err := h.pool.Exec(context.Background(), `UPDATE approval_notifications SET lease_until = now() - interval '1 second' WHERE approval_id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := h.worker(nil, nil).Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("reclaim tick claimed %d rows, err %v; want 1", n, err)
	}
	if r := h.row(t, a.ID); r.State != "sent" || r.Attempts != 2 {
		t.Fatalf("after reclaim row = %+v, want sent with 2 attempts", r)
	}
	close(release)
	<-done
	if r := h.row(t, a.ID); r.State != "sent" || r.LastError != "" {
		t.Fatalf("the stale finaliser overwrote the result: %+v", r)
	}
	if n := h.committedFailedRows(t, a.ID); n != 0 {
		t.Fatalf("%d committed rows from the stale finaliser, want 0", n)
	}
	if n := len(h.rec.byAction("approval.notify.failed")); n != 0 {
		t.Fatalf("the stale finaliser's failure reached the sink %d times", n)
	}
}
