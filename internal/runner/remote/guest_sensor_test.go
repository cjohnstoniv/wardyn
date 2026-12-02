// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
)

// A runner whose linux_vm caps do not name guest_sensor is sent neither guest-sensor secret, answers the
// run unsupported, and still creates the VM; one that names it gets both.
func TestCreateSandbox_DropsGuestSensorTokenWithoutCap(t *testing.T) {
	for _, offered := range []bool{false, true} {
		rig := runnertest.NewRig(t, rid)
		advertiseVM(t, rig, &runnerwire.VMCaps{MachineType: "pc-q35-10.0", CPUModel: "Haswell-v4", QEMUVersion: "10.0.13", GuestSensor: offered})
		spec := vmSpec()
		spec.ProxyConfig.GuestSensorToken, spec.ProxyConfig.GuestSensorProxyKey = "token-token-token", "key-key-key-key-key"
		sb, err := rig.Sub.CreateSandbox(ctxT(t), spec)
		if err != nil {
			t.Fatalf("offered %v: %v", offered, err)
		}
		if len(rig.Fake.Created) != 1 {
			t.Fatalf("offered %v: the runner created %d sandboxes", offered, len(rig.Fake.Created))
		}
		got := rig.Fake.Created[0].ProxyConfig
		if offered {
			if got.GuestSensorToken != spec.ProxyConfig.GuestSensorToken || got.GuestSensorProxyKey != spec.ProxyConfig.GuestSensorProxyKey || sb.GuestSensor != "" {
				t.Errorf("offered: sent %q/%q, answer %q", got.GuestSensorToken, got.GuestSensorProxyKey, sb.GuestSensor)
			}
			continue
		}
		if got.GuestSensorToken != "" || got.GuestSensorProxyKey != "" {
			t.Errorf("not offered: the runner was sent %q/%q", got.GuestSensorToken, got.GuestSensorProxyKey)
		}
		if sb.GuestSensor != runner.GuestSensorUnsupported || sb.GuestSensorReason != "runner_unsupported" {
			t.Errorf("not offered: answer %q/%q, want unsupported/runner_unsupported", sb.GuestSensor, sb.GuestSensorReason)
		}
	}
}
