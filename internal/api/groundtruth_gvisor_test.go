// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestGroundtruthGvisorRowsCarryNoSenderText: a gVisor stream's rows are operator-level, so the run's own masking
// values cannot cover them. A value that only the run's manifest masks (here the registry holds it for the run and
// the shared corpus is healthy and empty) must not reach the recorded target or data through any field of a stream
// row: the binary path, the arguments, a file path, a connect target or a free-text field, whether the row names a
// run, a run the store does not have, or none. The host sensor's run-bound exec, in the same batch, is unchanged: kept
// on its run and masked with the run's values.
func TestGroundtruthGvisorRowsCarryNoSenderText(t *testing.T) {
	t.Setenv("WARDYN_K8S_NAMESPACE", "wardyn-runs")
	const secret = "alphaBravoCharlieDelta"
	const claimed = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	now := time.Now().UTC()
	h := newHarness(t)
	runID := uuid.New()
	cfg := baseTestConfig(h, &nodeSensorStore{run: types.AgentRun{ID: runID, State: types.RunRunning,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now}})
	cfg.Now = func() time.Time { return now }
	cfg.MaskRegistry = secretmask.NewRegistry()
	if err := cfg.MaskRegistry.Add(runID, []byte(secret)); err != nil {
		t.Fatalf("register secret: %v", err)
	}
	stranger := uuid.New()
	hostile := func(action, subtype string, run *uuid.UUID) types.AuditEvent {
		data, _ := json.Marshal(map[string]any{
			"stream": groundtruth.StreamGvisor, "subtype": subtype, "pid": 42, "loader": true, "correlation": "mapped",
			"container_id": "id-" + secret, "claimed_container": claimed, "argv": []string{"/bin/" + secret, "--p=" + secret},
			"arguments": "--password=" + secret, "path": "/etc/" + secret, "dst": "10.0.0.1:443", "reason": secret,
			"node": secret, "pod": "ns/" + secret, "binding": secret,
		})
		return types.AuditEvent{Action: action, RunID: run, ActorType: types.ActorHuman, Actor: secret,
			Target: "/bin/" + secret, Outcome: secret, Data: data}
	}
	badClaim := hostile(groundtruth.ActionProcessExec, "process_exec", nil)
	badClaim.Data = json.RawMessage(strings.Replace(string(badClaim.Data), claimed, secret, 1))
	host := types.AuditEvent{Action: groundtruth.ActionProcessExec, RunID: &runID, Target: "/usr/bin/mysql", Outcome: "success"}
	host.Data, _ = json.Marshal(groundtruth.EventData{Stream: groundtruth.Stream, Subtype: groundtruth.SubtypeProcessExec,
		Correlation: groundtruth.CorrelationMapped, Node: "node-a", Pod: "wardyn-runs/wardyn-agent-" + runID.String(),
		Argv: []string{"/usr/bin/mysql"}, Arguments: "--password=" + secret + " --host db"})
	connect := hostile(groundtruth.ActionNetworkConnect, "network_connect", &runID)
	postBatch(t, h, New(cfg),
		hostile(groundtruth.ActionProcessExec, "process_exec", nil),    // names no run
		hostile(groundtruth.ActionProcessExec, "process_exec", &runID), // names the run
		hostile(groundtruth.ActionFileWrite, "file_write", &stranger),  // names a run the store lacks
		connect, badClaim, host,
		hostile("kernel.gvisor_monitor.drop", "coverage", nil)) // a run-less row of the stream

	gv, seen := 0, 0
	for _, ev := range h.audit.snapshot() {
		var ed groundtruth.EventData
		if err := json.Unmarshal(ev.Data, &ed); err != nil {
			t.Fatalf("decode %s data: %v", ev.Action, err)
		}
		if ed.Stream != groundtruth.StreamGvisor {
			if ev.Target == "/usr/bin/mysql" {
				seen++
				if ev.RunID == nil || *ev.RunID != runID || strings.Contains(string(ev.Data), secret) ||
					!strings.Contains(string(ev.Data), "<secret-hidden>") {
					t.Errorf("the host sensor's run-bound exec changed: run=%v data=%s", ev.RunID, ev.Data)
				}
			}
			continue
		}
		gv++
		if ev.RunID != nil || strings.Contains(ev.Target, secret) || strings.Contains(string(ev.Data), secret) ||
			strings.Contains(ev.Outcome, secret) || strings.Contains(ev.Actor, secret) {
			t.Errorf("%s: run=%v target=%q outcome=%q data=%s: a stream row carries a run or the value", ev.Action, ev.RunID, ev.Target, ev.Outcome, ev.Data)
		}
		if ed.Correlation != groundtruth.CorrelationUnmapped || len(ed.Argv) != 0 || ed.Arguments != "" || ed.Path != "" ||
			ed.ContainerID != "" || ed.Node != "" || ed.Pod != "" || ed.Binding != "" {
			t.Errorf("%s: data %s keeps a field outside the bounded set", ev.Action, ev.Data)
		}
	}
	if gv != 6 || seen != 1 {
		t.Fatalf("recorded %d stream rows and %d host rows, want 6 and 1", gv, seen)
	}
	for _, ev := range h.audit.snapshot() {
		var ed groundtruth.EventData
		_ = json.Unmarshal(ev.Data, &ed)
		switch {
		case ed.Stream == groundtruth.StreamGvisor && ev.Action == groundtruth.ActionNetworkConnect:
			if ev.Target != "10.0.0.1:443" || ed.Dst != "10.0.0.1:443" {
				t.Errorf("connect kept target %q dst %q, want the parsed destination", ev.Target, ed.Dst)
			}
		case ed.Stream == groundtruth.StreamGvisor && ev.Action == groundtruth.ActionProcessExec && ed.ClaimedContainer == claimed:
			if ed.Pid != 42 || ed.Subtype != groundtruth.SubtypeProcessExec {
				t.Errorf("exec kept pid %d subtype %q", ed.Pid, ed.Subtype)
			}
		}
	}
}
