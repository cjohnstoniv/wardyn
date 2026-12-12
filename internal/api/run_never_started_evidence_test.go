// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run failed before its agent started says so in its own audit trail, so `run --wait` ends at once. A run failed
// from RUNNING says it only where the caller knows the agent never started, and one whose win was lost says nothing.
func TestFailRun_NeverStartedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     types.RunState // the run's state when the failure lands
		from      types.RunState
		fail      func(context.Context, *Server, uuid.UUID, types.RunState)
		wantState types.RunState
		wantRow   bool
	}{
		{"failed from STARTING", types.RunStarting, types.RunStarting, failAndRevokeOf, types.RunFailed, true},
		{"failed from PENDING", types.RunPending, types.RunPending, failAndRevokeOf, types.RunFailed, true},
		{"failed from RUNNING, the agent may have started", types.RunRunning, types.RunRunning, failAndRevokeOf, types.RunFailed, false},
		{"failed from RUNNING after a failed Exec call", types.RunRunning, types.RunRunning, failAndRevokeOf, types.RunFailed, false},
		{"failed from RUNNING before the agent's exec", types.RunRunning, types.RunRunning, failAndRevokeNeverStartedOf, types.RunFailed, true},
		{"a kill won first", types.RunKilled, types.RunStarting, failAndRevokeOf, types.RunKilled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			runID := uuid.New()
			st := &dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: tc.state}
			audit := &syncAudit{}
			cfg := baseTestConfig(h, st)
			cfg.Approvals = newFakeApprovals()
			cfg.Audit = audit
			cfg.Broker = h.broker
			srv := New(cfg)

			tc.fail(context.Background(), srv, runID, tc.from)

			if got := st.State(); got != tc.wantState {
				t.Fatalf("state = %q, want %q", got, tc.wantState)
			}
			rows := audit.eventsFor(runID, "run.complete")
			if !tc.wantRow {
				if len(rows) != 0 {
					t.Fatalf("%d run.complete rows, want none: %s", len(rows), rows[0].Data)
				}
				return
			}
			if len(rows) != 1 || rows[0].Outcome != "failure" {
				t.Fatalf("run.complete rows = %+v, want exactly one failure row", rows)
			}
			var d struct {
				ExecStarted *bool  `json:"exec_started"`
				State       string `json:"state"`
			}
			if err := json.Unmarshal(rows[0].Data, &d); err != nil || d.ExecStarted == nil || *d.ExecStarted || d.State != string(types.RunFailed) {
				t.Errorf("row data = %s (%v), want exec_started:false, state FAILED", rows[0].Data, err)
			}
		})
	}
}

// A failed Exec call is not proof the agent never started (a timeout or a lost link can follow a started exec), so
// startAgentsOrIdle's Exec-error arm calls plain failAndRevoke; from RUNNING that writes no row. A step before the
// exec, here the input stage, goes through failAndRevokeNeverStarted end to end and does.
func TestFailRunInputStage_WritesTheNeverStartedRow(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	run := types.AgentRun{ID: runID, CreatedBy: "t@example.com", SandboxRef: "sbx-1"}
	st := &dispatchTestStore{run: run, state: types.RunRunning}
	audit := &syncAudit{}
	cfg := baseTestConfig(h, st)
	cfg.Approvals = newFakeApprovals()
	cfg.Audit = audit
	cfg.Broker = h.broker
	srv := New(cfg)

	if srv.failRunInputStage(context.Background(), run, "sbx-1", types.RunRunning, "count", -1, "", "the run's inputs could not be read") {
		t.Fatal("failRunInputStage = true, want false")
	}
	rows := audit.eventsFor(runID, "run.complete")
	if len(rows) != 1 || rows[0].Outcome != "failure" || st.State() != types.RunFailed {
		t.Fatalf("state %s, run.complete rows %+v; want FAILED and one failure row", st.State(), rows)
	}
	var d struct {
		ExecStarted *bool `json:"exec_started"`
	}
	if err := json.Unmarshal(rows[0].Data, &d); err != nil || d.ExecStarted == nil || *d.ExecStarted {
		t.Errorf("row data = %s (%v), want exec_started:false", rows[0].Data, err)
	}
}

func failAndRevokeOf(ctx context.Context, s *Server, id uuid.UUID, from types.RunState) {
	s.failAndRevoke(ctx, id, from, "the image could not be pulled")
}

func failAndRevokeNeverStartedOf(ctx context.Context, s *Server, id uuid.UUID, from types.RunState) {
	s.failAndRevokeNeverStarted(ctx, id, from, "the agent process could not be started in the sandbox")
}
