// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the sinks' trace-id lookup and for the spool's refusal of call records. Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRunTraceID_PG: a traced run reads its minted id, an untraced run reads "" and is found, a missing run is not.
func TestRunTraceID_PG(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	const traceID = "0af7651916cd43dd8448eb211c80319c"
	for _, id := range []string{traceID, ""} {
		r := newRun(types.RunRunning)
		r.TraceID = id
		persistRun(t, ctx, pool, r)
		got, found, err := store.RunTraceID(ctx, pool, r.ID)
		if err != nil || !found || got != id {
			t.Errorf("RunTraceID of a run created with %q = %q, %v, %v; want it, found", id, got, found, err)
		}
	}
	if got, found, err := store.RunTraceID(ctx, pool, uuid.New()); err != nil || found || got != "" {
		t.Errorf("a missing run: %q, %v, %v; want not found", got, found, err)
	}
}

// TestRunnerSpool_CallRecordRefused_PG: a spooled call.end record, and a decision carrying a call, are refused as
// permanent (ErrRunnerSpoolRefused) and write no row; once the refusal moves the cursor past each, the next
// record replays.
func TestRunnerSpool_CallRecordRefused_PG(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	spool, err := runnerspool.Open(filepath.Join(t.TempDir(), "spool"), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	req := func() egress.Request {
		return egress.Request{RunID: run.ID, Host: "allowed.test", Time: time.Now().UTC().Truncate(time.Microsecond)}
	}
	call := &egress.CallEnd{SpanID: "00f067aa0ba902b7", Context: egress.CallContextRun, Ending: egress.CallEndingError}
	for _, dl := range []egress.DecisionLog{
		{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed"},
		{Request: req(), Decision: egress.CallEnded, RuleSource: "policy:allowed", SpanID: call.SpanID, Call: call},
		{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed", Call: call},
		{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed"},
	} {
		if err := spool.Append(ctx, dl); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := spool.After(ctx, 0, 4)
	if err != nil || len(rows) != 4 {
		t.Fatalf("spool rows %d %v, want 4", len(rows), err)
	}
	if first, err := st.IngestRunnerDecision(ctx, rn.ID, rows[0], prepareSpoolTest); err != nil || !first {
		t.Fatalf("the plain record = %v %v, want taken", first, err)
	}
	for i, name := range map[int]string{1: "a call.end record", 2: "a decision carrying a call"} {
		if _, err := st.IngestRunnerDecision(ctx, rn.ID, rows[i], prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
			t.Fatalf("%s = %v, want ErrRunnerSpoolRefused", name, err)
		}
	}
	var calls int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND (action='egress.call.end' OR data ? 'span_id')`, run.ID).Scan(&calls); err != nil {
		t.Fatal(err)
	}
	if receipts, events := spoolCounts(t, pool, run.ID); calls != 0 || receipts != 1 || events != 1 {
		t.Fatalf("after the refusals: %d call rows, %d cursors, %d spooled rows; want 0, 1, 1", calls, receipts, events)
	}
	// The runner acknowledges a permanent refusal and the store moves the cursor past the record, as the door does.
	for _, row := range rows[1:3] {
		sp := store.RunnerEventRefusalSpool{RunID: run.ID, SpoolID: row.SpoolID, Seq: row.Seq, Hash: row.Hash}
		r := store.RunnerEventRefusal{Kind: runnerwire.EventSpool, Code: runnerwire.RefusalStoreRefused, RunID: &run.ID, Spool: &sp}
		if _, _, err := st.RefuseRunnerEvent(ctx, rn.ID, r, prepareSpoolTest); err != nil {
			t.Fatal(err)
		}
	}
	if first, err := st.IngestRunnerDecision(ctx, rn.ID, rows[3], prepareSpoolTest); err != nil || !first {
		t.Fatalf("the record after the refusals = %v %v, want taken", first, err)
	}
}
