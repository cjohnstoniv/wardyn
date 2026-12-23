// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TargetFacts is what ONE placement target says about itself: the classes it
// can enforce and the most one run may use. A pool's admission reads them per
// target, never the deployment's union, so a heterogeneous pool cannot lend one
// member's strength to another. A runner asserts them (runner_asserted).
type TargetFacts struct {
	Classes []types.ConfinementClass
	// CapacityAdvertised says the target states a per-run bound (a runner always
	// does; an executor of this deployment does not). When it is true a 0 is a
	// real bound of nothing, never "no bound".
	CapacityAdvertised         bool
	CPUMillisMax, MemoryMiBMax int64
	// EphemeralDiskEnforcement is what binds a run's disk_mib on this target (Capabilities.EphemeralDiskEnforcement
	// for one executor). Empty is unknown: a caller that refuses on `none` never refuses on unknown.
	EphemeralDiskEnforcement types.StorageEnforcement
	// KeepsEnded: the target keeps a stopped sandbox at a run's end (runner.SandboxEnder).
	KeepsEnded bool
	// UserDrives: the target can bind a member's drive (Capabilities.UserDrives).
	UserDrives bool
	// Records: the target records a run its organisation asks it to (Capabilities.SessionRecording,
	// and for a self-hosted runner one that takes the per-run SandboxSpec.Record).
	Records bool
	// RecordingOnly: the target records a run its organisation asks it to and keeps its terminal output out of
	// every container log when SandboxSpec.RecordingOnly asks (substrate.ClassSupport.RecordingOnly).
	RecordingOnly bool
	// StagesInputs: the target mounts a run's inputs volume and stages them before the task (SandboxSpec.InputBytes).
	// A registered runner says so in Caps.StageInputs; an executor of this deployment is true, and the checks that
	// govern its eligibility stay with the server (run_inputs.go).
	StagesInputs bool
	// InputsWithheld: why a registered runner withholds run inputs for its proxy image, as a sentence about that image
	// (remote.InputsWithheld): it names neither stage_inputs nor run_inputs, though its release names run_inputs and it
	// names other proxy settings. Empty when it takes them, names no proxy settings, or predates run_inputs.
	InputsWithheld string
	// ExecLessClasses: the classes whose runtime runs the task as the container's only process (krun), where nothing can
	// be staged beside it (ExecLessOf). A run with inputs is not placed on a target at one of them.
	ExecLessClasses []types.ConfinementClass
	// ExecOutputUncaptured: the target cannot capture an exec's output (Capabilities.ExecOutputUncaptured).
	ExecOutputUncaptured bool
	// Freeze is, per class, whether this server can freeze a run on the target: the verified freeze of an executor of
	// this deployment whose substrate is a runner.Freezer. Nil for a registered runner, whose substrate never is one
	// (the server answers runner.ErrFreezeUnsupported whatever the runner's own docker could do).
	Freeze map[types.ConfinementClass]bool
	// GPU is, per class, the GPU kinds the target hands a run (substrate.ClassSupport.GPU of one executor of this
	// deployment); nil for a registered runner, which advertises none.
	GPU map[types.ConfinementClass][]types.GPUKind
	// ProbeErr comes only with a false answer: a configured executor whose probe failed. It might
	// enforce the run, so a caller with no other candidate cannot decide admission and answers that
	// it is unavailable, not that the target is offline.
	ProbeErr error

	// RunsNamespaces are the Kubernetes namespaces a k8s runner advertises (runnerwire.Caps.RunsNamespaces),
	// the first being its default; empty for every other target and for an older runner.
	RunsNamespaces []string

	// RecordsUnasked: a self-hosted runner older than per-run recording that records by its own
	// setting whatever its organisation asks (session recording without the per-run flag). Its
	// runner_declined mark is a guess, so a cast it uploads may clear it.
	RecordsUnasked bool
}

// TargetInspector answers per-target facts. The false answer means the facts are
// unknown (offline, nothing advertised yet, probe failed: then ProbeErr says why): a
// caller refuses on it and never reads it as zero or as everything.
type TargetInspector interface {
	RunnerFacts(runnerID string) (TargetFacts, bool)
	ExecutorFacts(ctx context.Context, executor string) (TargetFacts, bool)
}

// ExecOutputReporter answers whether the executor that runs a sandbox can capture
// an exec's output (Capabilities.ExecOutputUncaptured): the executor that holds
// ref, or with no ref yet the executor a create of that class would go to. A
// deployment with several executors answers per run, not for all of them. known
// is false when that executor cannot be named or asked.
type ExecOutputReporter interface {
	ExecOutputUncapturedFor(ctx context.Context, ref string, class types.ConfinementClass) (uncaptured, known bool)
}

// ExactExecutor creates the sandbox on the named configured executor and on no
// other: a run bound to a remote-provided pool goes where it was admitted, never
// to the first substrate that can enforce its class.
type ExactExecutor interface {
	CreateSandboxOn(ctx context.Context, executor string, spec SandboxSpec) (Sandbox, error)
}

// ErrExecutorUnavailable: the named executor is not one this deployment runs, or cannot enforce the
// run's class. A pinned placement is honoured or refused, never substituted.
var ErrExecutorUnavailable = errors.New("runner: the executor is not available")

// ExecLessRuntimePrefix starts the substrate label (Capabilities.Resolved) of an exec-less runtime: a krun microVM,
// whose container is the agent, so no exec can enter it.
const ExecLessRuntimePrefix = "oci/krun"

// ExecLessOf is the classes of resolved, a substrate label per class, whose runtime is exec-less.
func ExecLessOf(resolved map[types.ConfinementClass]string) []types.ConfinementClass {
	var out []types.ConfinementClass
	for cc, label := range resolved {
		if strings.HasPrefix(label, ExecLessRuntimePrefix) {
			out = append(out, cc)
		}
	}
	slices.Sort(out)
	return out
}

// FreezeOf is the freeze map a target advertises: class's verified freeze when its substrate can freeze at all
// (runner.Freezer), else none.
func FreezeOf(substrate any, verified map[types.ConfinementClass]bool) map[types.ConfinementClass]bool {
	if _, ok := substrate.(Freezer); !ok {
		return nil
	}
	return maps.Clone(verified)
}
