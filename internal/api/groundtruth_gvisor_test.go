// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	gvTestSecret  = "alphaBravoCharlieDelta"
	gvTestClaimed = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// gvStreamRows is what the ingest recorded, without the identity.mint rows the harness's own sensor token writes
// to the same recorder (they carry no data and are not the batch's).
func gvStreamRows(h *harness) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range h.audit.snapshot() {
		if ev.Action != "identity.mint" {
			out = append(out, ev)
		}
	}
	return out
}

// gvHostile is a gVisor stream row that carries the value in every field a sender controls, plus extra data keys.
func gvHostile(action, subtype string, run *uuid.UUID, extra map[string]any) types.AuditEvent {
	m := map[string]any{
		"stream": groundtruth.StreamGvisor, "subtype": subtype, "pid": 42, "loader": true, "correlation": "mapped",
		"container_id": "id-" + gvTestSecret, "claimed_container": gvTestClaimed, "argv": []string{"/bin/" + gvTestSecret, "--p=" + gvTestSecret},
		"arguments": "--password=" + gvTestSecret, "path": "/etc/" + gvTestSecret, "dst": "10.0.0.1:443", "reason": gvTestSecret,
		"node": gvTestSecret, "pod": "ns/" + gvTestSecret, "binding": gvTestSecret, "exec_id": gvTestSecret,
	}
	for k, v := range extra {
		m[k] = v
	}
	data, _ := json.Marshal(m)
	return types.AuditEvent{Action: action, RunID: run, ActorType: types.ActorHuman, Actor: gvTestSecret,
		Target: "/bin/" + gvTestSecret, Outcome: gvTestSecret, Data: data}
}

// TestGroundtruthGvisorRowsCarryNoSenderText: a gVisor stream's rows are operator-level, so the run's own masking
// values cannot cover them. A value that only the run's manifest masks (the registry holds it for the run, and the
// shared corpus is healthy and empty) must not reach the recorded target or data through any field of a stream row,
// whatever the row's action, its spelling of `stream`, or its run: one it names, one the store does not have, one a
// downgrade clears, or none. The one row that keeps a run is a coverage row of the receiver's exact shape. The host
// sensor's run-bound exec in the same batch is unchanged: kept on its run and masked with the run's values.
func TestGroundtruthGvisorRowsCarryNoSenderText(t *testing.T) {
	t.Setenv("WARDYN_K8S_NAMESPACE", "wardyn-runs")
	now := time.Now().UTC()
	h := newHarness(t)
	runID := uuid.New()
	cfg := baseTestConfig(h, &nodeSensorStore{run: types.AgentRun{ID: runID, State: types.RunRunning,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now}})
	cfg.Now = func() time.Time { return now }
	cfg.MaskRegistry = secretmask.NewRegistry()
	if err := cfg.MaskRegistry.Add(runID, []byte(gvTestSecret)); err != nil {
		t.Fatalf("register secret: %v", err)
	}
	stranger := uuid.New()
	badClaim := gvHostile(groundtruth.ActionProcessExec, "process_exec", nil, map[string]any{"claimed_container": gvTestSecret})
	host := types.AuditEvent{Action: groundtruth.ActionProcessExec, RunID: &runID, Target: "/usr/bin/mysql", Outcome: "success"}
	host.Data, _ = json.Marshal(groundtruth.EventData{Stream: groundtruth.Stream, Subtype: groundtruth.SubtypeProcessExec,
		Correlation: groundtruth.CorrelationMapped, Node: "node-a", Pod: "wardyn-runs/wardyn-agent-" + runID.String(),
		Argv: []string{"/usr/bin/mysql"}, Arguments: "--password=" + gvTestSecret + " --host db"})
	honest := groundtruth.GvisorCoverageEvent(runID, gvTestClaimed, groundtruth.GvisorCoveragePartial, 3)
	honestGone := groundtruth.GvisorCoverageEvent(stranger, gvTestClaimed, groundtruth.GvisorCoverageLost, 0)
	postBatch(t, h, New(cfg),
		gvHostile(groundtruth.ActionProcessExec, "process_exec", nil, nil),    // names no run
		gvHostile(groundtruth.ActionProcessExec, "process_exec", &runID, nil), // names the run
		gvHostile(groundtruth.ActionFileWrite, "file_write", &stranger, nil),  // names a run the store lacks
		gvHostile(groundtruth.ActionNetworkConnect, "network_connect", &runID, nil),
		badClaim, host,
		gvHostile("kernel.gvisor_monitor.drop", "coverage", nil, nil),       // run-less coverage row
		gvHostile("kernel.gvisor_monitor.drop", "coverage", &stranger, nil), // names a run the store lacks: its downgrade clears it
		gvHostile("kernel.gvisor_monitor.drop", "coverage", &runID, nil),    // names the run, not the receiver's shape
		gvHostile(groundtruth.ActionProcessExec, "process_exec", &runID, map[string]any{"Stream": "ebpf"}),
		gvHostile(groundtruth.ActionProcessExec, "process_exec", nil, map[string]any{"stream": "ebpf", "STREAM": "gvisor"}),
		honest, honestGone)

	gv, seen, kept := 0, 0, 0
	for _, ev := range gvStreamRows(h) {
		var ed groundtruth.EventData
		if err := json.Unmarshal(ev.Data, &ed); err != nil {
			t.Fatalf("decode %s data: %v", ev.Action, err)
		}
		if ed.Stream != groundtruth.StreamGvisor {
			if ev.Target == "/usr/bin/mysql" {
				seen++
				if ev.RunID == nil || *ev.RunID != runID || strings.Contains(string(ev.Data), gvTestSecret) ||
					!strings.Contains(string(ev.Data), "<secret-hidden>") {
					t.Errorf("the host sensor's run-bound exec changed: run=%v data=%s", ev.RunID, ev.Data)
				}
			}
			continue
		}
		gv++
		if strings.Contains(ev.Target, gvTestSecret) || strings.Contains(string(ev.Data), gvTestSecret) ||
			strings.Contains(ev.Outcome, gvTestSecret) || strings.Contains(ev.Actor, gvTestSecret) {
			t.Errorf("%s: target=%q outcome=%q data=%s: a stream row carries the value", ev.Action, ev.Target, ev.Outcome, ev.Data)
		}
		if ev.RunID != nil { // only the receiver's own coverage row keeps its run
			kept++
			if *ev.RunID != runID || ev.Action != groundtruth.ActionGvisorMonitorDrop || ev.Target != runID.String() ||
				!strings.Contains(string(ev.Data), `"dropped_total":3`) {
				t.Errorf("%s kept run %v: data %s", ev.Action, ev.RunID, ev.Data)
			}
			continue
		}
		if ed.Correlation != groundtruth.CorrelationUnmapped || len(ed.Argv) != 0 || ed.Arguments != "" || ed.Path != "" ||
			ed.ContainerID != "" || ed.Node != "" || ed.Pod != "" || ed.ExecID != "" || (ed.Binding != "" && ed.Binding != groundtruth.GvisorBindingClaimed) {
			t.Errorf("%s: data %s keeps a field outside the bounded set", ev.Action, ev.Data)
		}
	}
	if gv != 12 || seen != 1 || kept != 1 {
		t.Fatalf("recorded %d stream rows (%d kept a run) and %d host rows, want 12, 1 and 1", gv, kept, seen)
	}
	var sawGone, sawConnect bool
	for _, ev := range gvStreamRows(h) {
		var ed groundtruth.EventData
		_ = json.Unmarshal(ev.Data, &ed)
		switch {
		case ed.Stream == groundtruth.StreamGvisor && ev.Action == groundtruth.ActionNetworkConnect:
			sawConnect = true
			if ev.Target != "10.0.0.1:443" || ed.Dst != "10.0.0.1:443" {
				t.Errorf("connect kept target %q dst %q, want the parsed destination", ev.Target, ed.Dst)
			}
		case ed.Stream == groundtruth.StreamGvisor && ev.Action == groundtruth.ActionGvisorMonitorDisconnect:
			// An honest row of a run the store no longer has: run-less, and still saying what it was and why.
			sawGone = true
			if ev.RunID != nil || ed.Reason != "run_id_not_found" || ed.ClaimedContainer != gvTestClaimed || ed.Binding != groundtruth.GvisorBindingClaimed {
				t.Errorf("a purged run's coverage row: run=%v data=%s", ev.RunID, ev.Data)
			}
		}
	}
	if !sawGone || !sawConnect {
		t.Errorf("missing rows: purged run's coverage %v, connect %v", sawGone, sawConnect)
	}
}

// TestGroundtruthGvisorUnknownActionRefused: an action is text too, so a row of the gVisor stream whose action is
// none of the six the stream writes is refused, however the action is spelled or the stream is written.
func TestGroundtruthGvisorUnknownActionRefused(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &nodeSensorStore{}))
	for name, ev := range map[string]types.AuditEvent{
		"case-folded action": gvHostile("kernel.Process.Exec", "process_exec", nil, nil),
		"trailing space":     gvHostile("kernel.process.exec ", "process_exec", nil, nil),
		"another action":     gvHostile("kernel."+gvTestSecret, "process_exec", nil, nil),
		"another monitor":    gvHostile("kernel.gvisor_monitor.extra", "coverage", nil, nil),
		// The prefix is reserved: an action under it is the stream's whatever its stream field says, or with none.
		"monitor, ebpf stream": gvHostile("kernel.gvisor_monitor.extra", "coverage", nil, map[string]any{"stream": "ebpf"}),
		"monitor, no data":     {Action: "kernel.gvisor_monitor.extra"},
		"stream spelled":       gvHostile("kernel.anything", "x", nil, map[string]any{"stream": "ebpf", "Stream": "gvisor"}),
	} {
		body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{ev}})
		w := do(t, srv, http.MethodPost, "/api/v1/internal/groundtruth", h.mintGroundtruthToken(t), string(body))
		if w.Code != http.StatusBadRequest || errorReason(w) != reasonGroundtruthActionRefused {
			t.Errorf("%s: %d %s, want 400 %s", name, w.Code, w.Body.String(), reasonGroundtruthActionRefused)
		}
	}
	if n := len(gvStreamRows(h)); n != 0 {
		t.Errorf("%d rows recorded from refused batches", n)
	}
}

// TestGroundtruthGvisorReservedActionsNeedTheirShape: the three coverage actions are the gVisor stream's whatever the
// data's stream marker says. Through the ingest, a row with each keeps its run only with the receiver's exact tuple
// (action, outcome, coverage word, binding, container id, target); a missing, empty or inconsistent marker, or an
// outcome other than the one the receiver writes for the action, is reduced to bounded operator data with no run.
func TestGroundtruthGvisorReservedActionsNeedTheirShape(t *testing.T) {
	now := time.Now().UTC()
	h := newHarness(t)
	runID := uuid.New()
	cfg := baseTestConfig(h, &nodeSensorStore{run: types.AgentRun{ID: runID, State: types.RunRunning,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now}})
	cfg.Now = func() time.Time { return now }
	cfg.MaskRegistry = secretmask.NewRegistry()
	type tuple struct{ action, coverage, outcome string }
	tuples := []tuple{
		{groundtruth.ActionGvisorMonitorConnect, groundtruth.GvisorCoverageLive, "success"},
		{groundtruth.ActionGvisorMonitorDrop, groundtruth.GvisorCoveragePartial, "failure"},
		{groundtruth.ActionGvisorMonitorDisconnect, groundtruth.GvisorCoverageLost, "failure"},
	}
	row := func(tp tuple, data, outcome string) types.AuditEvent {
		ev := types.AuditEvent{Action: tp.action, RunID: &runID, Target: runID.String(), Outcome: outcome}
		if data != "" { // an empty RawMessage does not marshal: no data is sent as none
			ev.Data = json.RawMessage(data)
		}
		return ev
	}
	good := func(tp tuple) string {
		return `{"stream":"gvisor","subtype":"coverage","container_id":"` + gvTestClaimed + `","binding":"claimed","correlation":"mapped","coverage":"` + tp.coverage + `"}`
	}
	var events []types.AuditEvent
	for _, tp := range tuples {
		events = append(events, row(tp, good(tp), tp.outcome))
		for _, data := range []string{
			strings.Replace(good(tp), `"stream":"gvisor"`, `"stream":"ebpf"`, 1), // inconsistent marker
			strings.Replace(good(tp), `"stream":"gvisor",`, ``, 1),               // missing marker
			``, `{}`, // no data
			strings.Replace(good(tp), `"coverage":"`+tp.coverage+`"`, `"coverage":"other"`, 1),
		} {
			events = append(events, row(tp, data, tp.outcome))
		}
		for _, o := range []string{"success", "failure", "denied", ""} {
			if o != tp.outcome {
				events = append(events, row(tp, good(tp), o)) // an outcome the receiver never writes for this action
			}
		}
	}
	postBatch(t, h, New(cfg), events...)

	got := gvStreamRows(h)
	if len(got) != len(events) {
		t.Fatalf("recorded %d rows of %d", len(got), len(events))
	}
	word := map[string]string{}
	for _, tp := range tuples {
		word[tp.action] = tp.coverage
	}
	kept := 0
	for i, ev := range got {
		var ed groundtruth.EventData
		_ = json.Unmarshal(ev.Data, &ed)
		// The coverage key itself, decoded: a reduced row still says "subtype":"coverage", so no substring will do.
		var m map[string]json.RawMessage
		_ = json.Unmarshal(ev.Data, &m)
		raw, hasCoverage := m["coverage"]
		var cov string
		_ = json.Unmarshal(raw, &cov)
		if ev.RunID != nil {
			kept++
			if ed.Stream != groundtruth.StreamGvisor || ev.Target != runID.String() || !hasCoverage || cov != word[ev.Action] {
				t.Errorf("row %d (%s) kept its run with data %s", i, ev.Action, ev.Data)
			}
			continue
		}
		if ed.Stream != groundtruth.StreamGvisor || ed.Correlation != groundtruth.CorrelationUnmapped || ed.Reason != "gvisor_unattributed" ||
			ev.Target != "" || hasCoverage {
			t.Errorf("row %d (%s) reduced to %s target %q", i, ev.Action, ev.Data, ev.Target)
		}
	}
	if kept != 3 {
		t.Errorf("%d rows kept a run, want the three valid tuples", kept)
	}
}
