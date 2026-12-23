// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// `run get` on a waiting run says where it stands and when its wait ends, and prints nothing of the
// kind for a run that is not waiting.
func TestRunGetCmd_QueuedShowsPositionAndDeadline(t *testing.T) {
	runID, poolID := uuid.New(), uuid.New()
	queuedAt := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name  string
		queue *types.RunQueue
		want  []string
	}{
		{"waiting", &types.RunQueue{PoolID: poolID, QueuedAt: queuedAt, DeadlineAt: queuedAt.Add(24 * time.Hour), Position: 2, Reason: "runner_pool_at_capacity"},
			[]string{"QUEUED", "waiting: 2 ahead", poolID.String(), queuedAt.Add(24 * time.Hour).Format(time.RFC3339), "runner_pool_at_capacity"}},
		{"not waiting", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := types.RunRunning
			if tc.queue != nil {
				state = types.RunQueued
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, Agent: "claude-code", State: state, Queue: tc.queue, CreatedAt: queuedAt})
			}))
			defer srv.Close()
			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("run get output lacks %q:\n%s", w, out)
				}
			}
			if tc.queue == nil && strings.Contains(out.String(), "waiting:") {
				t.Errorf("a run that is not waiting printed a wait line:\n%s", out)
			}
		})
	}
}

// T18: `run get` prints the Azure DevOps decline when the run has a
// run.ado_lane.skip row, and nothing of the kind otherwise.
func TestRunGetCmd_PrintsTheADOLaneDecline(t *testing.T) {
	runID := uuid.New()
	const detail = "This run was not given an Azure DevOps credential: its repositories span more than one Azure DevOps organisation."
	for _, withRow := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/audit" {
				var rows []types.AuditEvent
				if withRow && r.URL.Query().Get("action_prefix") == "run.ado_lane.skip" {
					data, _ := json.Marshal(map[string]string{"reason": "cross_repo_conflict", "detail": detail})
					rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.ado_lane.skip", Outcome: "denied", Data: data})
				}
				_ = json.NewEncoder(w).Encode(rows)
				return
			}
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, Agent: "claude-code", State: types.RunRunning})
		}))
		out := &strings.Builder{}
		root := rootCmd()
		root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
		root.SetOut(out)
		root.SetErr(&strings.Builder{})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if got := strings.Contains(out.String(), "azure devops: "+detail); got != withRow {
			t.Errorf("row=%v: output carries the decline = %v:\n%s", withRow, got, out)
		}
	}
}

// A skipped Azure CLI sign-in (run.ado_cli.skip) is printed the same way, and the lane's own decline wins when a run
// somehow has both.
func TestRunGetCmd_PrintsTheADOCLISkip(t *testing.T) {
	runID := uuid.New()
	const cliDetail = "The run's Azure CLI was not signed in to Azure DevOps: the run's policy allows all egress."
	const laneDetail = "This run was not given an Azure DevOps credential: no Azure DevOps provider admits its repository."
	for _, tc := range []struct {
		name          string
		cli, lane     bool
		want, notWant string
	}{
		{"cli skip", true, false, "azure devops: " + cliDetail, ""},
		{"lane decline wins", true, true, "azure devops: " + laneDetail, cliDetail},
		{"neither", false, false, "", "azure devops:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/audit" {
					var rows []types.AuditEvent
					switch r.URL.Query().Get("action_prefix") {
					case "run.ado_cli.skip":
						if tc.cli {
							data, _ := json.Marshal(map[string]string{"reason": "policy_reaches_entra", "detail": cliDetail})
							rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.ado_cli.skip", Outcome: "success", Data: data})
						}
					case "run.ado_lane.skip":
						if tc.lane {
							data, _ := json.Marshal(map[string]string{"reason": "row_not_admitted", "detail": laneDetail})
							rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.ado_lane.skip", Outcome: "denied", Data: data})
						}
					}
					_ = json.NewEncoder(w).Encode(rows)
					return
				}
				_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, Agent: "codex-cli", State: types.RunRunning})
			}))
			defer srv.Close()
			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && !strings.Contains(out.String(), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			if tc.notWant != "" && strings.Contains(out.String(), tc.notWant) {
				t.Errorf("output carries %q:\n%s", tc.notWant, out)
			}
		})
	}
}

// `run get` names the hosts whose credentials were withheld (the run's policy did not allow them exactly, or a wall denied them),
// from the dropped_injection_hosts of the run.ceiling.reassert and run.revive rows, and prints nothing of the kind
// when no row names a host.
func TestRunGetCmd_PrintsWithheldCredentialHosts(t *testing.T) {
	runID := uuid.New()
	const want = "credentials withheld for api.anthropic.com, api.other.test: the run's policy does not allow these hosts exactly, or a wall denies them; the run's run.ceiling.reassert and run.revive audit rows say which"
	for _, withRow := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/audit" {
				var rows []types.AuditEvent
				if withRow {
					switch r.URL.Query().Get("action_prefix") {
					case "run.ceiling.reassert":
						data, _ := json.Marshal(map[string]any{"dropped_injection_hosts": []string{"api.anthropic.com"}})
						rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.ceiling.reassert", Outcome: "success", Data: data})
					case "run.revive":
						data, _ := json.Marshal(map[string]any{"dropped_injection_hosts": []string{"api.anthropic.com", "api.other.test"}})
						rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.revive", Outcome: "success", Data: data})
					}
				} else if r.URL.Query().Get("action_prefix") == "run.ceiling.reassert" {
					data, _ := json.Marshal(map[string]any{"dropped_injection_hosts": []string{}})
					rows = append(rows, types.AuditEvent{RunID: &runID, Action: "run.ceiling.reassert", Outcome: "success", Data: data})
				}
				_ = json.NewEncoder(w).Encode(rows)
				return
			}
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, Agent: "claude-code", State: types.RunRunning})
		}))
		out := &strings.Builder{}
		root := rootCmd()
		root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
		root.SetOut(out)
		root.SetErr(&strings.Builder{})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if got := strings.Contains(out.String(), want); got != withRow {
			t.Errorf("row=%v: output carries the withheld line = %v:\n%s", withRow, got, out)
		}
		if !withRow && strings.Contains(out.String(), "credentials withheld") {
			t.Errorf("no host named, yet output has a withheld line:\n%s", out)
		}
	}
}

// `run get` prints a service's health on one line, Wardyn's own check on a second for a service that opted in, and
// nothing of the kind for a run that is not a service.
func TestServiceLine(t *testing.T) {
	now := time.Now()
	svc := &types.RunService{Restart: types.ServiceRestartOnFailure}
	probed := &types.RunService{Restart: types.ServiceRestartOnFailure, Port: 8080,
		Health: &types.ServiceHealth{IntervalSec: 15, FailureThreshold: 3, Probe: types.ServiceProbeControlPlane}}
	withProbe := func(st *types.RunServiceStatus, p *types.RunServiceProbe) *types.RunServiceStatus {
		st.Probe = p
		return st
	}
	status := func(h types.ServiceHealthState, reason string, restarts int, ago time.Duration) *types.RunServiceStatus {
		return &types.RunServiceStatus{Health: h, Reason: reason, Restarts: restarts, ObservedAt: now.Add(-ago)}
	}
	for _, tc := range []struct {
		name string
		run  types.AgentRun
		want string
	}{
		{"healthy", types.AgentRun{Service: svc, ServiceStatus: status(types.ServiceHealthHealthy, "", 3, 40*time.Second)}, "service: healthy \u00b7 3 restarts \u00b7 checked 40s ago"},
		{"one restart, minutes", types.AgentRun{Service: svc, ServiceStatus: status(types.ServiceHealthStarting, "", 1, 5*time.Minute+9*time.Second)}, "service: starting \u00b7 1 restart \u00b7 checked 5m ago"},
		{"unhealthy carries its reason", types.AgentRun{Service: svc, ServiceStatus: status(types.ServiceHealthUnhealthy, "probe_failing", 0, 3*time.Hour)}, "service: unhealthy (probe_failing) \u00b7 0 restarts \u00b7 checked 3h ago"},
		{"not observed yet", types.AgentRun{Service: svc}, "service: not checked yet"},
		{"not a service", types.AgentRun{ServiceStatus: status(types.ServiceHealthHealthy, "", 0, 0)}, ""},
		{"Wardyn's check under the sandbox's", types.AgentRun{Service: probed, ServiceStatus: withProbe(status(types.ServiceHealthHealthy, "", 0, 40*time.Second),
			&types.RunServiceProbe{Health: types.ServiceHealthUnhealthy, Reason: "bad_status", HTTPStatus: 503, Failures: 3, ObservedAt: now.Add(-40 * time.Second)})},
			"service: healthy \u00b7 0 restarts \u00b7 checked 40s ago\nwardyn's check: unhealthy (bad_status, HTTP 503) \u00b7 3 failed in a row \u00b7 checked 40s ago"},
		{"Wardyn's check passing", types.AgentRun{Service: probed, ServiceStatus: withProbe(status(types.ServiceHealthHealthy, "", 0, 40*time.Second),
			&types.RunServiceProbe{Health: types.ServiceHealthHealthy, HTTPStatus: 200, ObservedAt: now.Add(-40 * time.Second)})},
			"service: healthy \u00b7 0 restarts \u00b7 checked 40s ago\nwardyn's check: healthy \u00b7 checked 40s ago"},
		{"Wardyn's check not run yet", types.AgentRun{Service: probed, ServiceStatus: status(types.ServiceHealthStarting, "", 0, 0)},
			"service: starting \u00b7 0 restarts \u00b7 checked 0s ago\nwardyn's check: not checked yet"},
		{"neither checked yet", types.AgentRun{Service: probed}, "service: not checked yet\nwardyn's check: not checked yet"},
	} {
		if got := serviceLine(tc.run, now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// `run get` on a RUNNING or PAUSED run with a recorded pause prints the time and reason, worded as Wardyn's record; a
// run with no recorded pause, and a terminal run, print none.
func TestRunGetCmd_PrintsTheRecordedPause(t *testing.T) {
	runID := uuid.New()
	pausedAt := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name   string
		state  types.RunState
		paused *time.Time
		want   string
	}{
		{"recorded", types.RunRunning, &pausedAt, "paused since " + pausedAt.Format(time.RFC3339) + " (manual), as Wardyn's record has it"},
		{"read as PAUSED", types.RunPaused, &pausedAt, "paused since " + pausedAt.Format(time.RFC3339) + " (manual), as Wardyn's record has it"},
		{"none recorded", types.RunRunning, nil, ""},
		{"terminal", types.RunCompleted, &pausedAt, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				run := types.AgentRun{ID: runID, Agent: "claude-code", State: tc.state, CreatedAt: pausedAt}
				if tc.paused != nil {
					run.PausedAt, run.PausedReason = tc.paused, types.PauseManual
				}
				_ = json.NewEncoder(w).Encode(run)
			}))
			defer srv.Close()
			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && !strings.Contains(out.String(), tc.want) {
				t.Errorf("run get output lacks %q:\n%s", tc.want, out)
			}
			if tc.want == "" && strings.Contains(out.String(), "paused since") {
				t.Errorf("run get printed a pause it should not have:\n%s", out)
			}
		})
	}
}

// `run get` says when a virtual machine is the run's boundary, and prints no such line for a container run.
func TestRunGetCmd_PrintsTheVMBoundary(t *testing.T) {
	runID := uuid.New()
	for _, tc := range []struct {
		name string
		kind types.MachineKind
		want string
	}{
		{"macos vm", types.MachineMacOSVM, "boundary: vm (macos_vm)"},
		{"linux vm", types.MachineLinuxVM, "boundary: vm (linux_vm)"},
		{"container", types.MachineContainer, ""},
		{"unset", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, Agent: "claude-code", State: types.RunRunning, MachineKind: tc.kind, CreatedAt: time.Now().UTC()})
			}))
			defer srv.Close()
			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && !strings.Contains(out.String(), tc.want) {
				t.Errorf("run get output lacks %q:\n%s", tc.want, out)
			}
			if tc.want == "" && strings.Contains(out.String(), "boundary:") {
				t.Errorf("run get printed a boundary line for a container run:\n%s", out)
			}
		})
	}
}

// `run get --json` prints the read's whole answer: an adopted run's pod and the run's sync rules are beside the run
// in it, not part of the run.
func TestRunGetCmd_JSONIsTheWholeAnswer(t *testing.T) {
	runID := uuid.New()
	for _, adoption := range []string{
		`{"namespace":"build","state":"waiting"}`,
		`{"namespace":"build","state":"bound","pod":"job-1"}`,
		`{"namespace":"build","state":"refused","refusal":"the pod has no ticket"}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"id":%q,"state":"PENDING","adoption":%s,"agents":[{"agent":"claude-code"}],"sync":{"deny":["*.pem"]}}`, runID, adoption)
		}))
		out := &strings.Builder{}
		root := rootCmd()
		root.SetArgs([]string{"run", "get", runID.String(), "--json", "--url", srv.URL, "--token", "tok"})
		root.SetOut(out)
		root.SetErr(&strings.Builder{})
		err := root.Execute()
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, got["adoption"]); err != nil || compact.String() != adoption {
			t.Errorf("adoption = %s (%v), want %s", compact.String(), err, adoption)
		}
		if got["agents"] == nil || got["sync"] == nil || got["id"] == nil {
			t.Errorf("the answer lost a field:\n%s", out)
		}
	}
}
