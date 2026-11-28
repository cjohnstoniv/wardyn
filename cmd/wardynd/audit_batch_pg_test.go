// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestFanoutRecorderBatch_HeldRowsNotReEmitted_PG: the same batch recorded twice as a replay is appended once
// and sent to the sinks once, each row with the hashes the database computed; the second call notes every row
// held and emits nothing.
func TestFanoutRecorderBatch_HeldRowsNotReEmitted_PG(t *testing.T) {
	pool := pgPool(t)
	sink := &recordedSink{}
	rec := fanoutRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}
	evs := plantedRows(3)
	for attempt, want := range []audit.BatchStatus{audit.BatchAppended, audit.BatchHeld} {
		ctx, out := audit.WithBatchOutcome(store.WithAuditReplay(t.Context()))
		if err := rec.RecordBatch(ctx, evs); err != nil {
			t.Fatalf("attempt %d: %v", attempt+1, err)
		}
		out.Release(ctx, true)
		for _, ev := range evs {
			if st := out.Status(ev.ID); st != want {
				t.Fatalf("attempt %d: event %s noted %d, want %d", attempt+1, ev.ID, st, want)
			}
		}
	}
	got := sink.got()
	if len(got) != len(evs) {
		t.Fatalf("the sinks got %d rows over two attempts, want each of %d once", len(got), len(evs))
	}
	for i, ev := range got {
		if ev.ID != evs[i].ID || ev.RowHash == "" {
			t.Fatalf("sink row %d = %s with row_hash %q, want %s with its hash", i, ev.ID, ev.RowHash, evs[i].ID)
		}
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE run_id = $1`, evs[0].RunID).Scan(&n); err != nil || n != len(evs) {
		t.Fatalf("stored rows = %d (%v), want %d", n, err, len(evs))
	}
}

// TestFanoutRecorderBatch_MidBatchFailureEmitsNoHash_PG: a batch whose third row the table refuses, after the
// first two were appended in its transaction, is spooled whole; once the door releases the emits, every row the
// sinks get carries no hash, since the rows scanned before the failure were rolled back.
func TestFanoutRecorderBatch_MidBatchFailureEmitsNoHash_PG(t *testing.T) {
	pool := pgPool(t)
	spool, err := api.NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordedSink{}
	rec := spoolingRecorder{inner: fanoutRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}, spool: spool}
	evs := plantedRows(4)
	evs[2].Outcome = "not-an-outcome" // the table's outcome check refuses it at row 3 of 4

	ctx, out := audit.WithBatchOutcome(t.Context())
	if err := rec.RecordBatch(ctx, evs); !errors.Is(err, audit.ErrSpooled) {
		t.Fatalf("RecordBatch = %v, want ErrSpooled", err)
	}
	out.Release(ctx, true)
	got := sink.got()
	if len(got) != len(evs) {
		t.Fatalf("the sinks got %d rows, want %d", len(got), len(evs))
	}
	for i, ev := range got {
		if ev.PrevHash != "" || ev.RowHash != "" {
			t.Fatalf("sink row %d carries the hashes (%q, %q) of a rolled-back row", i, ev.PrevHash, ev.RowHash)
		}
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE run_id = $1`, evs[0].RunID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stored rows = %d (%v), want none", n, err)
	}
}

// TestFanoutRecorder_HeldDecisionEmitsTheStoredRow_PG: a decision recorded again under another time is held,
// and what the sinks are sent for it is the stored row, time included, so its content and hash agree.
func TestFanoutRecorder_HeldDecisionEmitsTheStoredRow_PG(t *testing.T) {
	pool := pgPool(t)
	sink := &recordedSink{}
	rec := fanoutRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}
	run := uuid.New()
	first := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC().Truncate(time.Microsecond), RunID: &run,
		ActorType: types.ActorAgent, Actor: "spiffe://test", Action: "egress.deny", Outcome: "denied"}
	again := first
	again.Time = first.Time.Add(-3 * time.Hour)
	ctx := store.WithDecisionReplay(t.Context(), 24*time.Hour)
	for _, ev := range []types.AuditEvent{first, again} {
		if err := rec.Record(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	got := sink.got()
	if len(got) != 2 || !got[1].Time.Equal(first.Time) || got[1].RowHash != got[0].RowHash || got[1].RowHash == "" {
		t.Fatalf("sink events %+v, want the held retry sent as the stored row (time %v, hash of the first)", got, first.Time)
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE id = $1`, first.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored rows = %d (%v), want 1", n, err)
	}
}
