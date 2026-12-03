// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGuestActionFor_OnlyTheFourHostActions(t *testing.T) {
	want := map[string]string{
		ActionProcessExec:     ActionGuestProcessExec,
		ActionNetworkConnect:  ActionGuestNetworkConnect,
		ActionFileWrite:       ActionGuestFileWrite,
		ActionSensorHeartbeat: ActionGuestSensorPing,
	}
	for in, out := range want {
		if got, ok := GuestActionFor(in); !ok || got != out {
			t.Errorf("GuestActionFor(%q) = %q, %v; want %q", in, got, ok, out)
		}
	}
	for _, in := range []string{ActionGuestProcessExec, ActionGuestSensorPing, ActionGuestSensorProbe, ActionSensorBlind, "egress.allow", ""} {
		if got, ok := GuestActionFor(in); ok {
			t.Errorf("GuestActionFor(%q) = %q, true; want refused", in, got)
		}
	}
}

func TestGuestData_ForcesStreamAndClearsPlacement(t *testing.T) {
	in := json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","cgroup_id":9,"container_id":"c1","node":"n1","pod":"ns/p",` +
		`"argv":["/bin/sh"],"arguments":"-c id","dst":"1.2.3.4:5","path":"/etc/x","loader":true,"pid":7,"exec_id":"e1",` +
		`"parent_exec_id":"e0","correlation":"unmapped","reason":"r","extra":"x"}`)
	var got map[string]any
	if err := json.Unmarshal(GuestData(in), &got); err != nil {
		t.Fatal(err)
	}
	if got["stream"] != StreamGuest || got["correlation"] != string(CorrelationMapped) {
		t.Errorf("stream/correlation = %v/%v", got["stream"], got["correlation"])
	}
	for _, k := range []string{"cgroup_id", "container_id", "node", "pod", "reason", "extra"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s survived: %v", k, got)
		}
	}
	if got["arguments"] != "-c id" {
		t.Errorf("arguments = %v, want it kept for masking", got["arguments"])
	}
	if got["pid"] != float64(7) || got["exec_id"] != "e1" || got["parent_exec_id"] != "e0" || got["subtype"] != "process_exec" {
		t.Errorf("allowlisted fields lost: %v", got)
	}
	if bad := string(GuestData(json.RawMessage(`not json`))); bad != `{"stream":"ebpf-guest","correlation":"mapped"}` {
		t.Errorf("undecodable data = %s", bad)
	}
}

func TestMapExec_LineageIDs(t *testing.T) {
	m := NewMapper(mappedCorrelator())
	cases := map[string]string{
		"exec": `{"process_exec":{"process":{"binary":"/bin/ls","docker":"abc123def456","pid":42,"exec_id":"E42"},"parent":{"exec_id":"E1"}}}`,
		"connect": `{"process_kprobe":{"process":{"binary":"/usr/bin/curl","docker":"abc123def456","pid":42,"exec_id":"E42"},"parent":{"exec_id":"E1"},` +
			`"function_name":"tcp_connect","args":[{"sock_arg":{"daddr":"93.184.216.34","dport":443}}]}}`,
		"write": `{"process_kprobe":{"process":{"binary":"/bin/sh","docker":"abc123def456","pid":42,"exec_id":"E42"},"parent":{"exec_id":"E1"},` +
			`"function_name":"security_file_permission","args":[{"file_arg":{"path":"/etc/shadow"}},{"int_arg":2}],"return":{"int_arg":0}}}`,
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			ev, ok := m.MapLine([]byte(line))
			if !ok {
				t.Fatal("did not map")
			}
			d := decodeData(t, ev)
			if d.Pid != 42 || d.ExecID != "E42" || d.ParentExecID != "E1" {
				t.Errorf("lineage = %d %q %q", d.Pid, d.ExecID, d.ParentExecID)
			}
		})
	}
}

func TestGuestProbe_KeyedByToken(t *testing.T) {
	a, b := GuestProbe("token-a"), GuestProbe("token-b")
	if a == b || a != GuestProbe("token-a") {
		t.Errorf("probe not keyed by token: %q %q", a, b)
	}
	if !strings.HasPrefix(a, "wardyn-sensor-probe-") || len(a) != len("wardyn-sensor-probe-")+32 {
		t.Errorf("probe shape = %q", a)
	}
	if strings.Contains(a, "token-a") {
		t.Errorf("probe holds the token: %q", a)
	}
}

func TestIsGuestProbe_TypedArgumentsOnly(t *testing.T) {
	const probe = "wardyn-sensor-probe-abc"
	with := func(field string) json.RawMessage {
		return json.RawMessage(`{"` + field + `":"` + probe + `"}`)
	}
	if !IsGuestProbe(ActionProcessExec, with("arguments"), probe) {
		t.Error("probe in arguments of an exec must count")
	}
	for _, f := range []string{"target", "path", "dst"} {
		if IsGuestProbe(ActionProcessExec, with(f), probe) {
			t.Errorf("probe in %s counted", f)
		}
	}
	if IsGuestProbe(ActionProcessExec, json.RawMessage(`{"argv":["`+probe+`"]}`), probe) {
		t.Error("probe in argv counted")
	}
	for _, a := range []string{ActionNetworkConnect, ActionFileWrite, ActionSensorHeartbeat, ActionGuestProcessExec} {
		if IsGuestProbe(a, with("arguments"), probe) {
			t.Errorf("probe under %s counted", a)
		}
	}
	if IsGuestProbe(ActionProcessExec, with("arguments"), "") {
		t.Error("empty probe counted")
	}
}

func TestGuestPingData_NumbersAndFixedKeysOnly(t *testing.T) {
	in := json.RawMessage(`{"stream":"ebpf","subtype":"heartbeat","node":"n","reason":"r","arguments":"a","target":"t",` +
		`"dropped_total":3,"observed_total":4,"dropped_unmapped":5,` +
		`"observed_by_kind":{"kernel.process.exec":1,"kernel.network.connect":2,"kernel.file.write":3,"evil":9}}`)
	var got map[string]any
	if err := json.Unmarshal(GuestPingData(in), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Errorf("keys = %v, want stream, correlation, three counters and observed_by_kind", got)
	}
	by, _ := got["observed_by_kind"].(map[string]any)
	if len(by) != 3 || by[ActionGuestProcessExec] != float64(1) || by[ActionGuestNetworkConnect] != float64(2) || by[ActionGuestFileWrite] != float64(3) {
		t.Errorf("observed_by_kind = %v", by)
	}
	if got["dropped_total"] != float64(3) || got["observed_total"] != float64(4) || got["dropped_unmapped"] != float64(5) {
		t.Errorf("counters = %v", got)
	}
	if got["stream"] != StreamGuest {
		t.Errorf("stream = %v", got["stream"])
	}
}
