// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The host sensor cannot see inside a gVisor (CC2) or Kata (CC3) guest. On a
// deployment that runs the Kubernetes sensor, wardynd records that gap itself,
// once per run, as the daemon. CC3 is recorded everywhere, as before; CC2 only
// where the Kubernetes sensor runs.
func TestDispatch_SensorBypassRecordedByClass(t *testing.T) {
	cases := []struct {
		name      string
		class     types.ConfinementClass
		k8sSensor bool
		want      string // "" = no bypass row
	}{
		{"cc2 with k8s sensor", types.CC2, true, "cc2-gvisor-host-ebpf-blind"},
		{"cc3 with k8s sensor", types.CC3, true, "cc3-kata-host-ebpf-blind"},
		{"cc1 with k8s sensor", types.CC1, true, ""},
		{"cc2 without k8s sensor", types.CC2, false, ""},
		{"cc3 without k8s sensor", types.CC3, false, "cc3-kata-host-ebpf-blind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rn := &killRaceRunner{fakeRunner: &fakeRunner{}}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			srv.cfg.GroundtruthK8sSensor = tc.k8sSensor
			run.ConfinementClass = tc.class
			st.mu.Lock()
			st.run.ConfinementClass = tc.class
			st.mu.Unlock()
			// End the dispatch at create: the bypass row is written before it.
			rn.onCreate = func() {
				st.mu.Lock()
				st.state = types.RunKilled
				st.mu.Unlock()
			}

			srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
				RunToken: "run-token", Image: "wardyn/claude-code:latest",
				Policy: types.RunPolicySpec{MinConfinementClass: tc.class},
			})

			var rows []types.AuditEvent
			for _, ev := range audit.snapshot() {
				if ev.Action == "kernel.sensor.bypass" && ev.RunID != nil && *ev.RunID == run.ID {
					rows = append(rows, ev)
				}
			}
			if tc.want == "" {
				if len(rows) != 0 {
					t.Fatalf("want no bypass row, got %d", len(rows))
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("want exactly one bypass row, got %d", len(rows))
			}
			ev := rows[0]
			if ev.ActorType != types.ActorSystem || ev.Actor != "wardynd" {
				t.Errorf("actor = %s/%s, want system/wardynd", ev.ActorType, ev.Actor)
			}
			var data struct {
				Reason string `json:"reason"`
				RunID  string `json:"run_id"`
			}
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.Reason != tc.want || data.RunID != run.ID.String() {
				t.Errorf("data = %+v, want reason %q for run %s", data, tc.want, run.ID)
			}
		})
	}
}

// A VM's own kernel is outside the host sensor's sight whatever class it asked for, so the machine kind decides the
// reason first, and a container run keeps the class reasons.
func TestSensorBypassReason_MachineKindFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		run    types.AgentRun
		k8s    bool
		gvisor bool
		want   string
	}{
		"linux vm cc1":              {types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1}, false, false, "linux-vm-host-ebpf-blind"},
		"linux vm cc3":              {types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC3}, true, false, "linux-vm-host-ebpf-blind"},
		"macos vm":                  {types.AgentRun{MachineKind: types.MachineMacOSVM, ConfinementClass: types.CC3}, false, false, "macos-vm-host-ebpf-blind"},
		"windows vm":                {types.AgentRun{MachineKind: types.MachineWindowsVM, ConfinementClass: types.CC3}, false, false, "windows-vm-host-ebpf-blind"},
		"container cc3":             {types.AgentRun{ConfinementClass: types.CC3}, false, false, "cc3-kata-host-ebpf-blind"},
		"container cc2 with k8":     {types.AgentRun{ConfinementClass: types.CC2}, true, false, "cc2-gvisor-host-ebpf-blind"},
		"container cc2 gvisor":      {types.AgentRun{ConfinementClass: types.CC2}, false, true, "cc2-gvisor-host-ebpf-blind"},
		"container cc2 neither":     {types.AgentRun{ConfinementClass: types.CC2}, false, false, ""},
		"container cc1":             {types.AgentRun{ConfinementClass: types.CC1}, true, false, ""},
		"container cc1 gvisor flag": {types.AgentRun{ConfinementClass: types.CC1}, false, true, ""},
	} {
		if got := sensorBypassReason(tc.run, tc.k8s, tc.gvisor); got != tc.want {
			t.Errorf("%s: reason %q, want %q", name, got, tc.want)
		}
	}
}

// The bypass row of a VM run says whether an in-guest sensor was requested for it, and is written either way.
func TestRecordSensorBypass_NamesTheGuestSensor(t *testing.T) {
	for name, guest := range map[string]bool{"requested": true, "off": false} {
		h := newHarness(t)
		run := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1}
		h.srv.recordSensorBypass(context.Background(), run, guest, false)
		ev := lastAuditEvent(t, h.audit.snapshot(), "kernel.sensor.bypass")
		var data struct {
			Reason        string `json:"reason"`
			GuestSensor   string `json:"guest_sensor"`
			GvisorMonitor string `json:"gvisor_monitor"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Reason != "linux-vm-host-ebpf-blind" || data.GuestSensor != name || data.GvisorMonitor != "off" {
			t.Errorf("%s: data %+v", name, data)
		}
	}
}

// A CC2 run that asks for gVisor runtime monitoring keeps its bypass row on a Compose deployment (no Kubernetes
// sensor), with gvisor_monitor requested: the host stays blind, and coverage is on the receiver's own rows.
func TestRecordSensorBypass_GvisorMonitorRequestedKeepsTheRow(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.GroundtruthK8sSensor = false
	run := types.AgentRun{ID: uuid.New(), ConfinementClass: types.CC2}
	h.srv.recordSensorBypass(context.Background(), run, false, true)
	ev := lastAuditEvent(t, h.audit.snapshot(), "kernel.sensor.bypass")
	var data struct {
		Reason        string `json:"reason"`
		GuestSensor   string `json:"guest_sensor"`
		GvisorMonitor string `json:"gvisor_monitor"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Reason != "cc2-gvisor-host-ebpf-blind" || data.GvisorMonitor != "requested" || data.GuestSensor != "off" {
		t.Errorf("data %+v", data)
	}
}

// The request is made only for a CC2 container run while features.gvisor_monitor is on; it never changes a default.
func TestGvisorMonitorRequested_OnlyCC2ContainersWithSwitch(t *testing.T) {
	for name, tc := range map[string]struct {
		run  types.AgentRun
		on   bool
		want bool
	}{
		"cc2 container, switch on":  {types.AgentRun{ConfinementClass: types.CC2}, true, true},
		"cc2 container, switch off": {types.AgentRun{ConfinementClass: types.CC2}, false, false},
		"cc1 container":             {types.AgentRun{ConfinementClass: types.CC1}, true, false},
		"cc3 container":             {types.AgentRun{ConfinementClass: types.CC3}, true, false},
		"cc2 linux vm":              {types.AgentRun{ConfinementClass: types.CC2, MachineKind: types.MachineLinuxVM}, true, false},
	} {
		h := newHarness(t)
		on := tc.on
		site := types.SiteConfig{FeatureSwitches: &types.SiteFeatureSwitches{GvisorMonitor: &types.GvisorMonitorFeature{Enabled: &on}}}
		st := &gatewayStore{site: site, sealed: map[uuid.UUID][]byte{}, fakeDelegateStore: newFakeDelegateStore()}
		srv := New(baseTestConfig(h, st))
		tc.run.ID = uuid.New()
		if got := srv.gvisorMonitorRequested(context.Background(), tc.run); got != tc.want {
			t.Errorf("%s: requested %v, want %v", name, got, tc.want)
		}
	}
}

// Dispatch carries the request to the substrate on the spec, and records it on the bypass row, only while
// features.gvisor_monitor is on; a CC2 run with the switch off is dispatched exactly as before.
func TestDispatch_GvisorMonitorOnTheSpecWithSwitch(t *testing.T) {
	for name, on := range map[string]bool{"switch on": true, "switch off": false} {
		t.Run(name, func(t *testing.T) {
			fr := &fakeRunner{}
			rn := &killRaceRunner{fakeRunner: fr}
			srv, st, audit, run := dispatchTeardownFixture(t, rn, types.RunPending)
			run.ConfinementClass = types.CC2
			st.mu.Lock()
			st.run.ConfinementClass = types.CC2
			st.site = types.SiteConfig{FeatureSwitches: &types.SiteFeatureSwitches{GvisorMonitor: &types.GvisorMonitorFeature{Enabled: &on}}}
			st.mu.Unlock()
			rn.onCreate = func() {
				st.mu.Lock()
				st.state = types.RunKilled
				st.mu.Unlock()
			}
			srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
				RunToken: "run-token", Image: "wardyn/claude-code:latest",
				Policy: types.RunPolicySpec{MinConfinementClass: types.CC2},
			})
			fr.mu.Lock()
			got := fr.lastSpec.GvisorMonitor
			fr.mu.Unlock()
			if got != on {
				t.Errorf("spec.GvisorMonitor = %v, want %v", got, on)
			}
			var rows int
			for _, ev := range audit.snapshot() {
				if ev.Action == "kernel.sensor.bypass" && ev.RunID != nil && *ev.RunID == run.ID {
					rows++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[on]; rows != want {
				t.Errorf("%d bypass rows, want %d (the Kubernetes sensor is off)", rows, want)
			}
		})
	}
}

// A monitored run refused for want of the traced runtime fails with its own reason and a hint naming the fix.
func TestSandboxCreateFailure_GvisorMonitorUnavailable(t *testing.T) {
	err := fmt.Errorf("orchestrator: %w: k8s", runner.ErrGvisorMonitorUnavailable)
	hint, reason := sandboxCreateFailure(err)
	if reason != reasonGvisorMonitorUnavailable || !strings.Contains(hint, "runsc-trace") || !strings.Contains(hint, "features.gvisor_monitor off") {
		t.Fatalf("hint %q reason %q", hint, reason)
	}
}
