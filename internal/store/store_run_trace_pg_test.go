// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the sinks' trace-id lookup and for the spool's call records. Guarded by WARDYN_TEST_PG;
// skipped cleanly when unset.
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

// TestRunnerSpool_CallShapesRefused_PG: in sequence order, a decision carrying a call, a decision carrying both a
// call and top-level usage, and a call record carrying top-level usage are each refused as permanent
// (ErrRunnerSpoolRefused) under either WARDYN_MODEL_USAGE setting, write no audit or usage row and leave the cursor
// where it was. The runner's acknowledged refusal then moves the cursor past each, and the ordinary record after
// them replays. Each record is next in line when it is tried, so only the shape check can refuse them: with it
// removed the decision carrying a call is taken.
func TestRunnerSpool_CallShapesRefused_PG(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(map[bool]string{false: "usage on", true: "usage off"}[off], func(t *testing.T) {
			pool, st, rn, run, _ := spoolPGFixture(t)
			st.ModelUsageOff = off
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
			usage := &egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "allowed.test", State: "counted", Input: 1, Output: 1}
			type step struct {
				name string
				dl   egress.DecisionLog
				want string // "taken" or "refused"
			}
			steps := []step{
				{"the plain record", egress.DecisionLog{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed"}, "taken"},
				{"a decision carrying a call", egress.DecisionLog{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed", Call: call}, "refused"},
				{"a decision carrying a call and usage", egress.DecisionLog{Request: req(), Decision: egress.Allow, RuleSource: "llm:usage", Call: call, Usage: usage}, "refused"},
				{"a call record carrying usage", egress.DecisionLog{Request: req(), Decision: egress.CallEnded, RuleSource: "policy:allowed", SpanID: call.SpanID, Call: call, Usage: usage}, "refused"},
				{"the ordinary record after them", egress.DecisionLog{Request: req(), Decision: egress.Allow, RuleSource: "policy:allowed"}, "taken"},
			}
			for _, sp := range steps {
				if err := spool.Append(ctx, sp.dl); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := spool.After(ctx, 0, len(steps))
			if err != nil || len(rows) != len(steps) {
				t.Fatalf("spool rows %d %v, want %d", len(rows), err, len(steps))
			}
			lastSeq := func() int64 {
				var n int64
				if err := pool.QueryRow(ctx, `SELECT last_seq FROM runner_spool_cursors WHERE run_id=$1`, run.ID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			for i, sp := range steps {
				first, err := st.IngestRunnerDecision(ctx, rn.ID, rows[i], prepareSpoolTest)
				if sp.want == "taken" {
					if err != nil || !first {
						t.Fatalf("%s = %v %v, want taken", sp.name, first, err)
					}
					continue
				}
				if !errors.Is(err, store.ErrRunnerSpoolRefused) {
					t.Fatalf("%s = %v %v, want ErrRunnerSpoolRefused", sp.name, first, err)
				}
				if got := lastSeq(); got != rows[i].Seq-1 {
					t.Fatalf("%s: the refusal left the cursor at %d, want %d", sp.name, got, rows[i].Seq-1)
				}
				// The runner acknowledges a permanent refusal and the store moves the cursor past the record, as the door does.
				refusal := store.RunnerEventRefusalSpool{RunID: run.ID, SpoolID: rows[i].SpoolID, Seq: rows[i].Seq, Hash: rows[i].Hash}
				r := store.RunnerEventRefusal{Kind: runnerwire.EventSpool, Code: runnerwire.RefusalStoreRefused, RunID: &run.ID, Spool: &refusal}
				if _, _, err := st.RefuseRunnerEvent(ctx, rn.ID, r, prepareSpoolTest); err != nil {
					t.Fatal(err)
				}
				if got := lastSeq(); got != rows[i].Seq {
					t.Fatalf("%s: the acknowledged refusal left the cursor at %d, want %d", sp.name, got, rows[i].Seq)
				}
			}
			var calls, usages int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND (action='egress.call.end' OR data ? 'span_id')`, run.ID).Scan(&calls); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_model_usage WHERE run_id=$1`, run.ID).Scan(&usages); err != nil {
				t.Fatal(err)
			}
			if _, events := spoolCounts(t, pool, run.ID); calls != 0 || usages != 0 || events != 2 {
				t.Fatalf("%d call rows, %d usage rows, %d spooled rows; want 0, 0, 2", calls, usages, events)
			}
		})
	}
}
