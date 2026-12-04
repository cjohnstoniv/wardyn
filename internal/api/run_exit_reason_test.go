// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// agentStatusRunner ends the agent with a chosen exit code and answers its status probe with a chosen status.
type agentStatusRunner struct {
	*exitRunner
	status runner.Status
}

func (r *agentStatusRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return r.status, nil
}

func newExitReasonRun(t *testing.T, code int, status runner.Status, priorHint string) *faultRun {
	t.Helper()
	f := newFaultRun(t, code)
	f.srv.cfg.Runner = &agentStatusRunner{exitRunner: &exitRunner{fakeRunner: &fakeRunner{}, code: code}, status: status}
	if priorHint != "" {
		_ = f.st.SetRunFailureHint(context.Background(), f.id, priorHint)
	}
	return f
}

// A Kubernetes run whose agent was killed carries the driver's reason as its failure hint, as the run read serves it.
func TestStampAgentExitHint_FailedRunCarriesTheDriversReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		status runner.Status
		prior  string
		want   string
	}{
		{"memory kill", 137, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "", "OOM killed"},
		{"exit 3", 3, runner.Status{State: types.RunFailed, ExitCode: intp(3), FailureHint: "exit code 3"}, "", "exit code 3"},
		{"a status of another exit is not this run's reason", 3, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "", ""},
		{"a status with no code is not this run's reason", 3, runner.Status{State: types.RunStopped, FailureHint: "agent exec not found"}, "", ""},
		{"a hint the run already has stays", 3, runner.Status{State: types.RunFailed, ExitCode: intp(3), FailureHint: "exit code 3"}, "the model refused it", "the model refused it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExitReasonRun(t, tc.code, tc.status, tc.prior)
			f.end(types.RunFailed)
			if got := f.hint(); got != tc.want {
				t.Errorf("failure hint = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStampAgentExitHint_CompletedRunHasNone(t *testing.T) {
	f := newExitReasonRun(t, 0, runner.Status{State: types.RunStopped, ExitCode: intp(0)}, "")
	f.end(types.RunCompleted)
	if got := f.hint(); got != "" {
		t.Errorf("failure hint = %q on a completed run, want none", got)
	}
}

// auditOnlyStore answers a run's audit trail from a fixed list, as a store that is not a Pager does.
type auditOnlyStore struct {
	store.Store
	events []types.AuditEvent
}

func (s auditOnlyStore) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return s.events, nil
}

func completeRow(t *testing.T, data map[string]any) types.AuditEvent {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return types.AuditEvent{Action: "run.complete", Data: b}
}

func TestRunExitCode_ReadsTheRunCompleteRow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state types.RunState
		rows  []types.AuditEvent
		want  *int
	}{
		{"failed with a code", types.RunFailed, []types.AuditEvent{completeRow(t, map[string]any{"exit_code": 137, "state": "FAILED"})}, intp(137)},
		{"a clean exit is 0, not absent", types.RunCompleted, []types.AuditEvent{completeRow(t, map[string]any{"exit_code": 0})}, intp(0)},
		{"a row with no code reads as none", types.RunFailed, []types.AuditEvent{completeRow(t, map[string]any{"error": "wait"})}, nil},
		{"a driver's negative stand-in is not the agent's exit", types.RunFailed, []types.AuditEvent{completeRow(t, map[string]any{"exit_code": -1})}, nil},
		{"a run still going has none", types.RunRunning, []types.AuditEvent{completeRow(t, map[string]any{"exit_code": 1})}, nil},
		{"the newest row with a code wins", types.RunFailed, []types.AuditEvent{completeRow(t, map[string]any{"exit_code": 1}), completeRow(t, map[string]any{"exit_code": 2}), completeRow(t, map[string]any{"error": "x"})}, intp(2)},
		{"other actions are ignored", types.RunFailed, []types.AuditEvent{{Action: "run.exec", Data: []byte(`{"exit_code":9}`)}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{Store: auditOnlyStore{events: tc.rows}}}
			got := s.runExitCode(context.Background(), types.AgentRun{ID: uuid.New(), State: tc.state})
			switch {
			case got == nil && tc.want == nil:
			case got == nil || tc.want == nil || *got != *tc.want:
				t.Errorf("exit code = %v, want %v", got, tc.want)
			}
		})
	}
}
