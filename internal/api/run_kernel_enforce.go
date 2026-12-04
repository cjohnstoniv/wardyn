// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kernelEnforceRefusal is why a run whose policy asks for kernel.enforce: on cannot have it, or "" when it can (or
// does not ask). It is honoured only by the server's own Kubernetes executor with WARDYN_K8S_KERNEL_ENFORCE on and
// the Kubernetes sensor running, and only where the host sensor sees the run: any sensorBypassReason (CC2, CC3, every
// VM) refuses it, since Tetragon's hooks never see inside such a guest. A runner, or the Docker executor, would start
// the run without it, so they refuse it too.
func (s *Server) kernelEnforceRefusal(run types.AgentRun, policy types.RunPolicySpec) string {
	if !policy.Kernel.EnforceOn() {
		return ""
	}
	switch {
	case !s.cfg.KernelEnforceK8s || !s.cfg.GroundtruthK8sSensor:
		return "kernel.enforce: on needs the Kubernetes executor's switch (WARDYN_K8S_KERNEL_ENFORCE) and the Kubernetes ground-truth sensor, and this deployment has not both."
	case sensorBypassReason(run, true) != "":
		return "kernel.enforce: on applies only where the host kernel sensor sees the run, which it does not here (" + sensorBypassReason(run, true) + ")."
	case run.ConfinementClass != types.CC1:
		return "kernel.enforce: on applies to CC1 runs only."
	case s.cfg.RunnerTarget != "k8s":
		return "kernel.enforce: on runs only on a Kubernetes executor, and this server's executor is not one."
	case run.RunnerID != nil || run.RunnerPoolID != nil:
		return "kernel.enforce: on runs only on the server's own Kubernetes cluster, not on a runner."
	}
	return ""
}

// kernelEnforceRefused fails, before anything is claimed or written, a run whose kernel.enforce: on cannot be
// honoured: it is never started without it.
func (s *Server) kernelEnforceRefused(ctx context.Context, run types.AgentRun, p dispatchParams) bool {
	why := s.kernelEnforceRefusal(run, p.Policy)
	if why == "" {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure",
		mustJSON(map[string]any{"reason": reasonKernelEnforceRefused})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending, why)
	return true
}
