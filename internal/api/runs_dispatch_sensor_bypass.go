// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GroundtruthSensorConfig is Config's view of the ground-truth sensor, embedded
// so its wiring lives beside the feature rather than in server.go.
type GroundtruthSensorConfig struct {
	// GroundtruthK8sSensor is set when wardynd delivers the sensor token to a
	// Kubernetes Secret (WARDYN_GROUNDTRUTH_TOKEN_SECRET), that is, when the
	// deployment runs the Kubernetes sensor DaemonSet. Default false: Compose
	// records the CC3 gap only, exactly as before, and keeps the sensor's own
	// WARDYN_GROUNDTRUTH_BLIND_RUNS list.
	GroundtruthK8sSensor bool
	// KernelEnforceK8s is WARDYN_K8S_KERNEL_ENFORCE, read by the Kubernetes executor and here: dispatch refuses
	// kernel.enforce: on unless it is set (kernelEnforceRefusal).
	KernelEnforceK8s bool
}

// sensorBypassReason is why the host sensor cannot see a run, or "" when it can.
// Host eBPF sees the host kernel only: a VM guest has its own kernel, a Kata (CC3)
// guest likewise, and a gVisor (CC2) guest's syscalls are served by the gVisor
// kernel, so the agent's processes never reach the host's process events. A VM's
// machine kind decides first, whatever class it asked for. CC3 is recorded on every
// deployment (the long-standing behaviour); CC2 only where the Kubernetes sensor
// runs, which is where it replaces a static list.
//
// A CC2 run that asks for gVisor runtime monitoring gets the gVisor reason on every
// deployment: the host stays blind to it, and the gVisor stream is recorded apart.
//
// The reason reads only the run and the control plane's switches, never where the run
// runs: a CC2 container run on a registered runner still gets the gVisor reason.
func sensorBypassReason(run types.AgentRun, k8sSensor, gvisorMonitor bool) string {
	switch {
	case run.MachineKind == types.MachineLinuxVM:
		return "linux-vm-host-ebpf-blind"
	case run.MachineKind == types.MachineMacOSVM:
		return "macos-vm-host-ebpf-blind"
	case run.MachineKind == types.MachineWindowsVM:
		return "windows-vm-host-ebpf-blind"
	case run.ConfinementClass == types.CC3:
		return "cc3-kata-host-ebpf-blind"
	case run.ConfinementClass == types.CC2 && (k8sSensor || gvisorMonitor):
		return "cc2-gvisor-host-ebpf-blind"
	}
	return ""
}

// recordSensorBypass writes the run's one kernel.sensor.bypass row, as the
// daemon (actor_type system, actor wardynd, never the sensor's identity), so
// the gap is visible whether or not an operator listed the run anywhere. Same
// data shape as the sensor's own bypass event (reason, run_id), so downstream
// correlation reads both alike, plus guest_sensor: "requested" when the run was
// minted an in-guest sensor token, else "off", and gvisor_monitor: "requested"
// when the run asks for gVisor runtime monitoring, else "off". The row is written
// either way: the host stays blind, and the in-guest and gVisor streams are the
// weaker ones, with their coverage on rows of their own.
func (s *Server) recordSensorBypass(ctx context.Context, run types.AgentRun, guestSensor, gvisorMonitor bool) {
	reason := sensorBypassReason(run, s.cfg.GroundtruthK8sSensor, gvisorMonitor)
	if reason == "" {
		return
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "kernel.sensor.bypass",
		run.ID.String(), "success", mustJSON(map[string]any{
			"reason": reason, "run_id": run.ID.String(), "guest_sensor": requestedOrOff(guestSensor),
			"gvisor_monitor": requestedOrOff(gvisorMonitor),
		})))
}

// requestedOrOff is a sensor's word on the bypass row.
func requestedOrOff(requested bool) string {
	if requested {
		return "requested"
	}
	return "off"
}

// gvisorMonitorRequested says whether run asks for gVisor runtime monitoring: features.gvisor_monitor is on and the
// run is a Wall-tier (CC2) container. The substrate then runs it under the traced runtime or refuses it
// (runner.ErrGvisorMonitorUnavailable). A site config that cannot be read reads off, as the guest sensor's switch
// does (guestSensorSecrets), and is logged: the run then starts unmonitored, with no gvisor_monitor ask.
func (s *Server) gvisorMonitorRequested(ctx context.Context, run types.AgentRun) bool {
	if run.ConfinementClass != types.CC2 || run.MachineKind.Normalize() != "" || s.cfg.Store == nil {
		return false
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: site config unreadable at dispatch; gVisor runtime monitoring reads off",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return false
	}
	return siteFeatureOn(sc, featureGvisorMonitor)
}
