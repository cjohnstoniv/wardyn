// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for spooled call records and span ids. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const spoolSpanID = "00f067aa0ba902b7"

// spooledCall is a valid call record that ended now, with counted usage and the model the request named.
func spooledCall(runID uuid.UUID, now time.Time) egress.DecisionLog {
	answered := now.Add(-time.Second)
	usage := &egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "allowed.test", Model: "model-x", State: "counted", Input: 3, Output: 4}
	return egress.DecisionLog{Request: egress.Request{RunID: runID, Host: "allowed.test", Port: 443, Method: "POST", Time: now},
		Decision: egress.CallEnded, RuleSource: "policy:allowed", SpanID: spoolSpanID,
		Call: &egress.CallEnd{SpanID: spoolSpanID, Context: egress.CallContextRun, StartedAt: now.Add(-3 * time.Second),
			SentAt: now.Add(-2 * time.Second), AnsweredAt: &answered, EndedAt: now, Status: 200, Ending: egress.CallEndingComplete,
			RequestModel: "model-x", Usage: usage}}
}

// spoolRows appends logs to a fresh spool for run and returns its records, as the runner replays them.
func spoolRows(t *testing.T, runID uuid.UUID, logs ...egress.DecisionLog) []runnerspool.Record {
	t.Helper()
	spool, err := runnerspool.Open(filepath.Join(t.TempDir(), "spool"), runID)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	for _, d := range logs {
		if err := spool.Append(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := spool.After(context.Background(), 0, len(logs))
	if err != nil || len(rows) != len(logs) {
		t.Fatalf("spool rows %d %v, want %d", len(rows), err, len(logs))
	}
	return rows
}

// auditRow is the one row of run with action, as stored: actor, outcome and data.
func auditRow(t *testing.T, pool *pgxpool.Pool, runID uuid.UUID, action string) (string, string, map[string]any) {
	t.Helper()
	var actor, outcome string
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT actor,outcome,data FROM audit_events WHERE run_id=$1 AND action=$2`, runID, action).Scan(&actor, &outcome, &raw); err != nil {
		t.Fatalf("%s row: %v", action, err)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	return actor, outcome, data
}

// TestRunnerSpool_CallEndRow_PG: a spooled call record writes one egress.call.end row with the call's fields, the
// spool's fields, evidence_source runner_asserted and actor runner:<id>; a spooled allow keeps its span_id.
func TestRunnerSpool_CallEndRow_PG(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	allow := egress.DecisionLog{Request: egress.Request{RunID: run.ID, Host: "allowed.test", Time: now}, Decision: egress.Allow, RuleSource: "policy:allowed", SpanID: spoolSpanID}
	rows := spoolRows(t, run.ID, allow, spooledCall(run.ID, now))
	for _, r := range rows {
		if r.V != runnerspool.TraceRecordVersion {
			t.Fatalf("seq %d is version %d, want %d", r.Seq, r.V, runnerspool.TraceRecordVersion)
		}
		if first, err := st.IngestRunnerDecision(ctx, rn.ID, r, prepareSpoolTest); err != nil || !first {
			t.Fatalf("seq %d = %v %v, want taken", r.Seq, first, err)
		}
	}
	_, _, allowData := auditRow(t, pool, run.ID, "egress.allow")
	if allowData["span_id"] != spoolSpanID || allowData["evidence_source"] != string(types.RunEvidenceRunnerAsserted) {
		t.Fatalf("allow row span_id %v, evidence_source %v", allowData["span_id"], allowData["evidence_source"])
	}
	actor, outcome, data := auditRow(t, pool, run.ID, egress.CallEndAction)
	if actor != "runner:"+rn.ID.String() || outcome != "success" {
		t.Fatalf("call row actor %q outcome %q", actor, outcome)
	}
	call := rows[1]
	for k, want := range map[string]any{"span_id": spoolSpanID, "status": float64(200), "ending": egress.CallEndingComplete,
		"request_model": "model-x", "host": "allowed.test", "port": float64(443), "method": "POST", "rule_source": "policy:allowed",
		"evidence_source": string(types.RunEvidenceRunnerAsserted), "spooled": true, "spool_id": call.SpoolID.String(),
		"spool_seq": float64(call.Seq), "spool_hash": call.Hash} {
		if data[k] != want {
			t.Errorf("call row %s = %v, want %v", k, data[k], want)
		}
	}
	if data["usage"] == nil || data["call_invalid"] != nil {
		t.Fatalf("call row usage %v, call_invalid %v", data["usage"], data["call_invalid"])
	}
}

// TestRunnerSpool_CallEndUsageOptOut_PG: with the model-usage opt-out, the spooled call row keeps its times, status
// and ending, and has no usage and no request_model.
func TestRunnerSpool_CallEndUsageOptOut_PG(t *testing.T) {
	pool, st, rn, run, _ := spoolPGFixture(t)
	st.ModelUsageOff = true
	now := time.Now().UTC().Truncate(time.Microsecond)
	row := spoolRows(t, run.ID, spooledCall(run.ID, now))[0]
	if first, err := st.IngestRunnerDecision(context.Background(), rn.ID, row, prepareSpoolTest); err != nil || !first {
		t.Fatalf("call record = %v %v, want taken", first, err)
	}
	_, _, data := auditRow(t, pool, run.ID, egress.CallEndAction)
	for _, k := range []string{"started_at", "sent_at", "answered_at", "ended_at", "status", "ending"} {
		if data[k] == nil {
			t.Errorf("opt-out call row lost %s", k)
		}
	}
	if data["usage"] != nil || data["request_model"] != nil || data["call_invalid"] != nil {
		t.Fatalf("opt-out call row usage %v, request_model %v, call_invalid %v", data["usage"], data["request_model"], data["call_invalid"])
	}
}

// TestRunnerSpool_CallEndForeignRun_PG: a call record naming another runner's run is refused, as any record is, and
// stores nothing.
func TestRunnerSpool_CallEndForeignRun_PG(t *testing.T) {
	pool, st, _, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	other, err := st.CreateRunner(ctx, newRunner("other-owner"))
	if err != nil {
		t.Fatal(err)
	}
	if other, err = st.ClaimRunner(ctx, other.ID, other.Owner, other.KeyFingerprint, time.Now()); err != nil {
		t.Fatal(err)
	}
	row := spoolRows(t, run.ID, spooledCall(run.ID, time.Now().UTC().Truncate(time.Microsecond)))[0]
	if _, err := st.IngestRunnerDecision(ctx, other.ID, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
		t.Fatalf("another runner's call record = %v, want ErrRunnerSpoolRefused", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id=$1 AND action=$2`, run.ID, egress.CallEndAction).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d call rows, %v; want none", n, err)
	}
}

// TestRunnerSpool_RunSpanIDRefused_PG: on a traced run, a spooled allow whose span id is the run span's own id stores
// no span_id, and a call record naming it is call_invalid: an export would otherwise carry two spans with the run
// span's id.
func TestRunnerSpool_RunSpanIDRefused_PG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	rn, err := st.CreateRunner(ctx, newRunner("spool-owner"))
	if err != nil {
		t.Fatal(err)
	}
	if rn, err = st.ClaimRunner(ctx, rn.ID, rn.Owner, rn.KeyFingerprint, time.Now()); err != nil {
		t.Fatal(err)
	}
	run := newRun(types.RunRunning)
	run.CreatedBy, run.Placement, run.RunnerID, run.EvidenceSource = rn.Owner, types.PlacementLocal, &rn.ID, types.RunEvidenceRunnerAsserted
	run.TraceID = tracectx.NewTraceID()
	if run, err = st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	runSpan := tracectx.RunSpanID(run.TraceID, run.ID)
	if runSpan == "" || runSpan == spoolSpanID {
		t.Fatalf("run span id %q", runSpan)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	allow := egress.DecisionLog{Request: egress.Request{RunID: run.ID, Host: "allowed.test", Time: now}, Decision: egress.Allow,
		RuleSource: "policy:allowed", SpanID: runSpan}
	call := spooledCall(run.ID, now)
	call.SpanID, call.Call.SpanID = runSpan, runSpan
	for _, r := range spoolRows(t, run.ID, allow, call) {
		if first, err := st.IngestRunnerDecision(ctx, rn.ID, r, prepareSpoolTest); err != nil || !first {
			t.Fatalf("seq %d = %v %v, want taken", r.Seq, first, err)
		}
	}
	if _, _, data := auditRow(t, pool, run.ID, "egress.allow"); data["span_id"] != nil {
		t.Fatalf("allow row span_id %v, want none for the run span's id", data["span_id"])
	}
	_, outcome, data := auditRow(t, pool, run.ID, egress.CallEndAction)
	if data["call_invalid"] != true || data["span_id"] != nil || outcome != "failure" {
		t.Fatalf("call row outcome %q call_invalid %v span_id %v, want an invalid call", outcome, data["call_invalid"], data["span_id"])
	}
}
