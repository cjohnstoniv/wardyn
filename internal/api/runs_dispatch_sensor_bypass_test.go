// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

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
		run  types.AgentRun
		k8s  bool
		want string
	}{
		"linux vm cc1":          {types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1}, false, "linux-vm-host-ebpf-blind"},
		"linux vm cc3":          {types.AgentRun{MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC3}, true, "linux-vm-host-ebpf-blind"},
		"macos vm":              {types.AgentRun{MachineKind: types.MachineMacOSVM, ConfinementClass: types.CC3}, false, "macos-vm-host-ebpf-blind"},
		"windows vm":            {types.AgentRun{MachineKind: types.MachineWindowsVM, ConfinementClass: types.CC3}, false, "windows-vm-host-ebpf-blind"},
		"container cc3":         {types.AgentRun{ConfinementClass: types.CC3}, false, "cc3-kata-host-ebpf-blind"},
		"container cc2 with k8": {types.AgentRun{ConfinementClass: types.CC2}, true, "cc2-gvisor-host-ebpf-blind"},
		"container cc1":         {types.AgentRun{ConfinementClass: types.CC1}, true, ""},
	} {
		if got := sensorBypassReason(tc.run, tc.k8s); got != tc.want {
			t.Errorf("%s: reason %q, want %q", name, got, tc.want)
		}
	}
}

// The bypass row of a VM run says whether an in-guest sensor was requested for it, and is written either way.
func TestRecordSensorBypass_NamesTheGuestSensor(t *testing.T) {
	for name, guest := range map[string]bool{"requested": true, "off": false} {
		h := newHarness(t)
		run := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1}
		h.srv.recordSensorBypass(context.Background(), run, guest)
		ev := lastAuditEvent(t, h.audit.snapshot(), "kernel.sensor.bypass")
		var data struct {
			Reason      string `json:"reason"`
			GuestSensor string `json:"guest_sensor"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Reason != "linux-vm-host-ebpf-blind" || data.GuestSensor != name {
			t.Errorf("%s: data %+v", name, data)
		}
	}
}
