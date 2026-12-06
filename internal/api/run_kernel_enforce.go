// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/enforcegate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kernelEnforceRefusal is why a run whose policy asks for kernel.enforce: on cannot have it, or "" when it can (or
// does not ask). It is honoured only by the server's own Kubernetes executor with WARDYN_K8S_KERNEL_ENFORCE on and
// the Kubernetes sensor running, and only where the host sensor sees the run: any sensorBypassReason (CC2, CC3, every
// VM) refuses it, since Tetragon's hooks never see inside such a guest. A runner, or the Docker executor, would start
// the run without it, so they refuse it too. So does a run with inputs (run.InputCount), which are staged by an exec
// into the sandbox that enforcement refuses.
func (s *Server) kernelEnforceRefusal(run types.AgentRun, policy types.RunPolicySpec) string {
	if !policy.Kernel.EnforceOn() {
		return ""
	}
	switch {
	case !s.cfg.KernelEnforceK8s || !s.cfg.GroundtruthK8sSensor:
		return "kernel.enforce: on needs the Kubernetes substrate's switch (WARDYN_K8S_KERNEL_ENFORCE) and the Kubernetes ground-truth sensor, and this deployment has not both."
	case sensorBypassReason(run, true, false) != "":
		return "kernel.enforce: on applies only where the host kernel sensor sees the run, which it does not here (" + sensorBypassReason(run, true, false) + ")."
	case run.ConfinementClass != types.CC1:
		return "kernel.enforce: on applies to CC1 runs only."
	case s.cfg.RunnerTarget != "k8s":
		return "kernel.enforce: on runs only on the Kubernetes substrate, and this server's substrate is not one."
	case run.RunnerID != nil || run.RunnerPoolID != nil:
		return "kernel.enforce: on runs only on the server's own Kubernetes cluster, not on a runner."
	case run.InputCount > 0:
		return "kernel.enforce: on does not cover run inputs, which are staged by an exec into the sandbox."
	}
	return ""
}

// kernelEnforceRefused fails, before anything is claimed or written, a run whose kernel.enforce: on cannot be
// honoured: it is never started without it. Only such a run reads its input count, which runInputsPlaceable keeps on
// run later; a count that cannot be read refuses.
func (s *Server) kernelEnforceRefused(ctx context.Context, run types.AgentRun, p dispatchParams) bool {
	why := ""
	if p.Policy.Kernel.EnforceOn() {
		if ris, ok := s.runInputStore(); ok {
			n, err := ris.RunInputCount(ctx, run.ID)
			if err != nil {
				slog.ErrorContext(ctx, "wardynd: the run's input count could not be read", slog.String("run_id", run.ID.String()), slog.Any("err", err))
				why = "kernel.enforce: on needs the run's inputs read, and they could not be."
			}
			run.InputCount = n
		}
	}
	if why == "" {
		why = s.kernelEnforceRefusal(run, p.Policy)
	}
	if why == "" {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure",
		mustJSON(map[string]any{"reason": reasonKernelEnforceRefused})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending, why)
	return true
}

// kernelEnforceLostExit is the agent's exit code when its run's Tetragon policy stopped taking effect, or its check
// could not run, which fails closed. The gate reports an agent's own exit of that code as 1.
const kernelEnforceLostExit = enforcegate.ExitLost

// withKernelEnforceLost adds reason kernel_enforce_lost to a run.complete row's data when the agent exited
// kernelEnforceLostExit on a run whose recorded sandbox spec carried kernel.enforce: on. A spec that cannot be read
// adds nothing.
func (s *Server) withKernelEnforceLost(ctx context.Context, runID uuid.UUID, data map[string]any) map[string]any {
	if data["exit_code"] != kernelEnforceLostExit {
		return data
	}
	if rec, err := s.loadRunSandboxSpec(ctx, runID); err == nil && rec.KernelEnforce {
		data["reason"] = reasonKernelEnforceLost
	}
	return data
}
