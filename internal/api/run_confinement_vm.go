// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// vmClass is the class a virtual machine run is held to on a target offering classes: the class itself when the
// target's runtimes enforce it, else CC3, the class family of the VM's own kernel boundary, which meets every floor
// (docs/CONFINEMENT.md). A container run, and a run that asks no class, keep class.
func vmClass(classes []types.ConfinementClass, class types.ConfinementClass, vm bool) types.ConfinementClass {
	if vm && class != "" && !slices.Contains(classes, class) {
		return types.CC3
	}
	return class
}

// classEnforced is the launch gates' membership test: the target's runtimes offer class, or the run is a virtual
// machine and class is CC3, which its own boundary enforces.
func classEnforced(classes []types.ConfinementClass, class types.ConfinementClass, vm bool) bool {
	return slices.Contains(classes, class) || (vm && class == types.CC3)
}

// confinementBoundary names what a run's class is enforced by: "vm" for a virtual machine run, else "container".
func confinementBoundary(k types.MachineKind) string {
	if k.IsVM() {
		return "vm"
	}
	return "container"
}

// vmBoundaryCounts reports whether a run of machine kind kind meets its class with its own VM boundary: it is a
// virtual machine, the deployment does not set WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY (ignore), and its profile does
// not set confinement_floors.ignore_vm_boundary. Either switch alone turns it off, for runs no profile governs too.
func vmBoundaryCounts(kind string, ceiling governanceCeiling, ignore bool) bool {
	f := ceiling.Limits.ConfinementFloors
	return !ignore && types.MachineKind(kind).IsVM() && (f == nil || !f.IgnoreVMBoundary)
}

// launchClass is the class a run's sandbox is created at on a target offering classes: the recorded class, unless
// vm (the run is a virtual machine whose own boundary counts) and its target does not offer the recorded class
// (vmClass raised it), when it is the strongest class the target offers. It is the class the runner is asked to
// accept and routes the create; it does not pick the VM's isolation (no VM driver reads it), and it is what a VM run
// reached its runner with before its own boundary counted, so the drivers and runners see no change.
func launchClass(classes []types.ConfinementClass, class types.ConfinementClass, vm bool) types.ConfinementClass {
	if !vm || class == "" || slices.Contains(classes, class) {
		return class
	}
	if best := bestClass(classes); best != "" {
		return best
	}
	return class
}

// runLaunchClass is run's launchClass on the target its row names: its runner's classes, its pool executor's, else
// the deployment's. A container run is its recorded class with nothing read. A target that cannot be read leaves
// the recorded class, which the create then refuses as before. So does a VM run its own boundary no longer counts
// for (runVMBoundaryCounts): it is held to the class it was admitted at, as a container run is, and a target that
// stopped offering that class refuses it rather than taking another.
func (s *Server) runLaunchClass(ctx context.Context, run types.AgentRun) types.ConfinementClass {
	if !run.MachineKind.IsVM() || run.ConfinementClass == "" {
		return run.ConfinementClass
	}
	var classes []types.ConfinementClass
	switch {
	case run.RunnerID != nil:
		facts, _ := s.runnerFacts(*run.RunnerID)
		classes = facts.Classes
	case run.RunnerPoolExecutor != "":
		facts, _ := s.executorFacts(ctx, run.RunnerPoolExecutor)
		classes = facts.Classes
	case s.cfg.Runner != nil:
		if caps, err := s.cfg.Runner.Capabilities(ctx); err == nil {
			classes = caps.ConfinementClasses
		}
	}
	// The boundary is read only when it decides: a target offering the recorded class, or none read, leaves it.
	vm := len(classes) > 0 && !slices.Contains(classes, run.ConfinementClass) && s.runVMBoundaryCounts(ctx, run)
	return launchClass(classes, run.ConfinementClass, vm)
}

// runVMBoundaryCounts is vmBoundaryCounts for a run already admitted: the deployment's switch, and the profile the
// run was created under with its captured restrictions as they stand now (runUnit), so a switch either one sets
// after admission binds too. A profile that cannot be read, or is gone from a live run, answers false.
func (s *Server) runVMBoundaryCounts(ctx context.Context, run types.AgentRun) bool {
	p, err := s.runUnit(ctx, run)
	if err != nil {
		return false
	}
	var c governanceCeiling
	if p != nil {
		c.Limits = p.Limits
	}
	return vmBoundaryCounts(string(run.MachineKind), c, s.cfg.IgnoreVMBoundary)
}
