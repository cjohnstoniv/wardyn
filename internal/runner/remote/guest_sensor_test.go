// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// A runner whose linux_vm caps do not name guest_sensor is sent neither guest-sensor secret, answers the
// run unsupported, and still creates the VM; one that names it gets both. The stand-in runner answers create_vm, which
// the test rig's server does not serve.
func TestCreateSandbox_DropsGuestSensorTokenWithoutCap(t *testing.T) {
	for _, offered := range []bool{false, true} {
		var calls gatedCalls
		vm := &runnerwire.VMCaps{MachineType: "pc-q35-10.0", CPUModel: "Haswell-v4", QEMUVersion: "10.0.13", GuestSensor: offered}
		org := gatedOrg(t, rid, gatedCaps(false, vm), &calls, func(_ context.Context, _ *runnerwire.Peer, _ uint32, method string, _ json.RawMessage) (any, error) {
			if method != runnerwire.MethodCreateVM {
				return nil, runnerwire.Refuse("the stand-in runner serves only create_vm, not %s", method)
			}
			return runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(rid) + "vm-1"}}, nil
		})
		spec := vmSpec()
		spec.ProxyConfig.GuestSensorToken, spec.ProxyConfig.GuestSensorProxyKey = "token-token-token", "key-key-key-key-key"
		sb, err := org.CreateSandbox(ctxT(t), spec)
		if err != nil {
			t.Fatalf("offered %v: %v", offered, err)
		}
		sent := calls.all()
		if len(sent) != 1 || sent[0].method != runnerwire.MethodCreateVM {
			t.Fatalf("offered %v: the runner was asked %v, want one create_vm", offered, sent)
		}
		var args runnerwire.CreateSandboxArgs
		if err := json.Unmarshal(sent[0].args, &args); err != nil {
			t.Fatalf("offered %v: read the create: %v", offered, err)
		}
		got := args.Spec.ProxyConfig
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
