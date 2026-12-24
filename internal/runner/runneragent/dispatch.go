// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package runneragent dispatches authenticated runner RPCs to a local substrate.
// Session admission, durable offline enforcement and stream bridges remain
// separate dependencies; no test server is used by the production daemon.
package runneragent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Config supplies the local executor and the production safety adapters.
type Config struct {
	RunnerID  string
	Substrate substrate.Substrate
	// HoldsSandbox reports whether a local ref is a sandbox this runner created
	// and durably holds. Any other ref reaches the substrate only when the
	// substrate proves it a sandbox created for this runner.
	HoldsSandbox func(string) bool
	// Covered reports whether Status can observe a local ref's sandbox now: false for a run whose
	// machine kind the substrate cannot enumerate now (macOS VMs off). Status and AgentStatus of such a
	// ref answer errUnobservable, never the substrate's "not found", which the org would read as gone.
	// Nil covers every ref.
	Covered func(localRef string) bool
	// BeforeCreate durably establishes a unique creation intent and live lease.
	// Nil proves a NEW run; every existing or ambiguous intent must refuse.
	BeforeCreate func(context.Context, runner.SandboxSpec) error
	// Created durably binds the run to its local ref before success is reported.
	Created func(context.Context, runner.SandboxSpec, string) error
	// CreateFailed durably contains a failed NEW intent, including partial
	// provisioning. It must retain output and retry proxy containment locally.
	CreateFailed func(context.Context, runner.SandboxSpec) error
	// BeforeRefCall enforces offline/lease policy before a state-changing call.
	// The generation is the explicit Exec/Start CALL identity, zero otherwise.
	BeforeRefCall func(context.Context, string, string, uuid.UUID) error
	// AfterRefCall persists successful state changes with the same generation.
	// The exec id is populated for MethodExec, empty otherwise. Persistence
	// failures must contain the proxy before returning their error.
	AfterRefCall func(context.Context, string, string, string, uuid.UUID) error
	// MutationFinished runs after every admitted mutation, including substrate
	// failures, output rollback and detached persistence. Create supplies run ID;
	// ref calls supply the checked local ref and explicit execution generation.
	MutationFinished func(context.Context, string, string, uuid.UUID, uuid.UUID, error) error
	// ExecutionResult recovers a durable intent/handle without executing it again.
	ExecutionResult func(context.Context, string, uuid.UUID) (runnerwire.ExecutionResult, error)
	// Streams serves attach/exec/resize/wait/output, with ref validation of its own.
	Streams      func(context.Context, *runnerwire.Peer, uint32, string, json.RawMessage) (any, error)
	Output       func(uuid.UUID) (io.Writer, error)
	BindOutput   func(uuid.UUID, string) error
	ForgetOutput func(uuid.UUID) error
	// CheckSelftest admits a BYOI selftest under the task's unattempted
	// generation without spending it; nil refuses the selftest.
	CheckSelftest func(context.Context, string, uuid.UUID) error
	// CheckStageInputs admits the staging of a run's inputs under the task's unattempted generation without
	// spending it, and answers the run id the binding names; nil refuses the staging.
	CheckStageInputs func(context.Context, string, uuid.UUID) (uuid.UUID, error)
	// CheckRelease admits a release_gate or await_gated_start on a local ref only while the runner would
	// give the run an execution, and records nothing; nil admits every owned ref.
	CheckRelease func(context.Context, string) error
	// Resident is the runner_resident adapter; nil refuses both verbs and any
	// create or proxy replacement that names a resident grant.
	Resident *Resident
	// LinuxVM says the substrate starts Linux VM sandboxes, as the runner's
	// caps say; false refuses create_vm before any intent is recorded.
	LinuxVM bool
	// MacOSVM is LinuxVM for macOS VM sandboxes (Caps.MacOSVM): false refuses a create_vm for
	// machine_kind macos_vm. Each kind has its own switch, so a runner that offers one starts none of
	// the other.
	MacOSVM bool
	// WindowsVM is LinuxVM for Windows VM sandboxes (Caps.WindowsVM): false refuses a create_vm for
	// machine_kind windows_vm, whatever the substrate would do with it.
	WindowsVM bool
	// WorkloadStatus patches the status of one WardynWorkload custom resource from the org's answer
	// (a k8s runner that lists workload namespaces); nil refuses workload_status.
	WorkloadStatus func(context.Context, runnerwire.WorkloadStatusArgs) error
	// SpoolDrained reports whether a local ref's run has no spooled decision the org has not taken (move.go);
	// nil answers an export SpoolDrained false.
	SpoolDrained func(ctx context.Context, localRef string) (bool, error)
	// MoveUnbound records the org's notice that a run was moved away from a local ref (move.go); nil refuses
	// the notice.
	MoveUnbound func(ctx context.Context, runID uuid.UUID, localRef string) error
}

// errUnobservable is Status's and AgentStatus's answer for a sandbox Covered says this runner cannot
// observe now. It is internal on the wire (runnerwire.ErrorFor), so the org reads it as unknown: never
// runner.ErrSandboxGone, never runner.ErrRunnerOffline.
var errUnobservable = errors.New("runner: this sandbox's machine kind cannot be observed on this runner now (macOS VMs are off)")

type Dispatcher struct {
	cfg Config
	// selftests holds the local refs of BYOI sandboxes whose selftest has not
	// run yet (awaitSelftest).
	selftests sync.Map
	// stages holds the local refs of sandboxes created with a run-inputs volume whose staging has not run yet
	// (awaitStage).
	stages sync.Map
}

// Residents reports whether the runner holds runner_resident credentials, its
// caps' Resident.
func (d *Dispatcher) Residents() bool { return d.cfg.Resident != nil }

func New(cfg Config) (*Dispatcher, error) {
	id, err := uuid.Parse(cfg.RunnerID)
	if err != nil || id.String() != cfg.RunnerID || cfg.Substrate == nil || cfg.HoldsSandbox == nil || cfg.BeforeCreate == nil || cfg.Created == nil || cfg.CreateFailed == nil || cfg.BeforeRefCall == nil || cfg.AfterRefCall == nil || cfg.MutationFinished == nil || cfg.ExecutionResult == nil {
		return nil, errors.New("runner dispatcher requires a registered id, local substrate and durable lifecycle handlers")
	}
	if substrate.IsRemote(cfg.Substrate) {
		return nil, errors.New("runner dispatcher requires a local substrate")
	}
	return &Dispatcher{cfg: cfg}, nil
}

// Call is RunnerHooks.Call. Byte stream verbs go to the H4 adapter; everything
// else calls the same substrate interfaces as the local orchestrator.
func (d *Dispatcher) Call(ctx context.Context, peer *runnerwire.Peer, id uint32, method string, args json.RawMessage) (any, error) {
	if !peer.Online() {
		return nil, runner.ErrRunnerOffline
	}
	switch method {
	case runnerwire.MethodCreateSandbox, runnerwire.MethodCreateVM, runnerwire.MethodCreateGated:
		return d.create(ctx, peer, id, method, args)
	case runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart:
		return d.gate(ctx, peer, id, method, args)
	case runnerwire.MethodExecutionResult:
		return d.executionResult(ctx, args)
	case runnerwire.MethodAttach, runnerwire.MethodDialDesktop, runnerwire.MethodExecStream, runnerwire.MethodResize, runnerwire.MethodExecWait, runnerwire.MethodRecoverOutput, runnerwire.MethodOutputAck, runnerwire.MethodExecClose,
		runnerwire.MethodLocalAttach, runnerwire.MethodLocalAttachMode, runnerwire.MethodLocalAttachTeeAck, runnerwire.MethodMacWindow,
		runnerwire.MethodLocalWindow:
		if d.cfg.Streams == nil {
			return nil, runnerwire.Refuse("runner stream adapter is unavailable")
		}
		return d.cfg.Streams(ctx, peer, id, method, args)
	case runnerwire.MethodDeliverResident, runnerwire.MethodEraseResident:
		if d.cfg.Resident == nil {
			return nil, runnerwire.Refuse("runner credential delivery is unavailable")
		}
		return d.cfg.Resident.Call(ctx, peer, method, args)
	case runnerwire.MethodEnsureProxyImg:
		proxy, ok := d.cfg.Substrate.(runner.ProxyReviver)
		if !ok {
			return nil, runner.ErrReviveUnsupported
		}
		return nil, proxy.EnsureProxyImage(ctx)
	case runnerwire.MethodProbeDrive:
		probe, ok := d.cfg.Substrate.(runner.DriveProber)
		if !ok {
			return nil, runnerwire.Refuse("runner cannot probe drives")
		}
		var drive types.DriveMount
		if err := runnerwire.Unmarshal(args, &drive); err != nil {
			return nil, err
		}
		return probe.ProbeDrive(ctx, drive)
	case runnerwire.MethodWorkloadStatus:
		if d.cfg.WorkloadStatus == nil {
			return nil, runnerwire.Refuse("this runner serves no workload namespaces")
		}
		var a runnerwire.WorkloadStatusArgs
		if err := runnerwire.Unmarshal(args, &a); err != nil {
			return nil, err
		}
		if err := a.Validate(); err != nil {
			return nil, err
		}
		return nil, d.cfg.WorkloadStatus(ctx, a)
	case runnerwire.MethodSweep:
		return d.sweep(ctx, args)
	case runnerwire.MethodSelftest:
		return d.selftest(ctx, args)
	case runnerwire.MethodStageInputs:
		return d.stageInputs(ctx, args)
	case runnerwire.MethodReclaimDrive:
		return d.reclaimDrive(ctx, args)
	case runnerwire.MethodKeptMachine:
		return d.keptMachine(ctx, args)
	case runnerwire.MethodSandboxUsage:
		return d.sandboxUsage(ctx, args)
	case runnerwire.MethodSnapshotSandbox, runnerwire.MethodCommitSnapshot, runnerwire.MethodAbortSnapshot, runnerwire.MethodDeleteSnapshot, runnerwire.MethodListSnapshots:
		return d.snapshot(ctx, method, args)
	case runnerwire.MethodMoveExport, runnerwire.MethodMoveImport, runnerwire.MethodMoveUnbound:
		return d.move(ctx, peer, id, method, args)
	}
	return d.refCall(ctx, method, args)
}

// reclaimDrive deletes a person's disk drive from this Mac. Only a disk drive is ever reclaimed over
// the wire: every other backend's storage is the deployment's own, never a runner's.
func (d *Dispatcher) reclaimDrive(ctx context.Context, args json.RawMessage) (any, error) {
	var drive types.DriveMount
	if err := runnerwire.Unmarshal(args, &drive); err != nil {
		return nil, err
	}
	rc, ok := d.cfg.Substrate.(runner.DriveReclaimer)
	if drive.Backend != types.DriveBackendMacDisk || !ok {
		return nil, runnerwire.Refuse("this runner deletes only the disk drives it keeps")
	}
	outcome, err := rc.ReclaimDrive(ctx, drive)
	switch {
	case errors.Is(err, runner.ErrDriveInUse):
		return runnerwire.ReclaimDriveResult{InUse: true}, nil
	case err != nil:
		return nil, err
	}
	return runnerwire.ReclaimDriveResult{Outcome: outcome}, nil
}

// KeptMachineDeleter is a substrate that keeps people's kept machines on its Mac (the Docker driver with
// macOS VMs). DeleteKeptMachine answers runnerwire.KeptMachineDeleted, or KeptMachineAlreadyAbsent when
// the Mac holds no such machine; it refuses a machine a VM has booted. by is who asked, for its log.
type KeptMachineDeleter interface {
	DeleteKeptMachine(ctx context.Context, id uuid.UUID, by string) (string, error)
}

// KeptMachineExpiredDeleter is a KeptMachineDeleter that also runs the expiry-driven delete: it removes the
// machine only if the Mac's own record, read under the machine's lock, says it has expired. It refuses (a
// refused reply, nothing removed) when the record's deadline is later or a session holds the machine.
type KeptMachineExpiredDeleter interface {
	DeleteExpiredKeptMachine(ctx context.Context, id uuid.UUID, by string) (string, error)
}

// keptMachine acts on one kept machine's folder on this Mac. Its ops are delete and delete_expired, of a
// machine named by its full id.
func (d *Dispatcher) keptMachine(ctx context.Context, args json.RawMessage) (any, error) {
	var a runnerwire.KeptMachineArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(a.ID)
	switch {
	case a.Op != runnerwire.KeptMachineOpDelete && a.Op != runnerwire.KeptMachineOpDeleteExpired:
		return nil, runnerwire.Refuse("kept_machine op %q is unknown", a.Op)
	case err != nil || id == uuid.Nil || id.String() != a.ID:
		return nil, runnerwire.Refuse("kept_machine needs a machine's full id")
	}
	km, ok := d.cfg.Substrate.(KeptMachineDeleter)
	if !ok {
		return nil, runnerwire.Refuse("this runner keeps no machines")
	}
	del := km.DeleteKeptMachine
	// An expiry delete from a control plane of the earlier release is op delete with by expiry: it is the same
	// request as delete_expired, and runs only the conditional delete.
	if a.Op == runnerwire.KeptMachineOpDeleteExpired || a.By == runnerwire.KeptMachineByExpiry {
		ex, ok := d.cfg.Substrate.(KeptMachineExpiredDeleter)
		if !ok {
			return nil, runnerwire.Refuse("this runner cannot delete only an expired machine")
		}
		del = ex.DeleteExpiredKeptMachine
	}
	outcome, err := del(ctx, id, a.By)
	switch {
	case err != nil:
		return nil, err
	case outcome != runnerwire.KeptMachineDeleted && outcome != runnerwire.KeptMachineAlreadyAbsent:
		// The delete ran: the machine may be gone, so this is no refusal (a refusal means nothing was removed).
		return nil, fmt.Errorf("kept_machine outcome %q is unknown", outcome)
	}
	return runnerwire.KeptMachineResult{Outcome: outcome}, nil
}

func (d *Dispatcher) local(ref string) (string, error) {
	local, ok := strings.CutPrefix(ref, placement.RunnerRefPrefix(d.cfg.RunnerID))
	if !ok || local == "" {
		return "", runnerwire.Refuse("sandbox reference does not belong to this runner")
	}
	return local, nil
}

func (d *Dispatcher) create(ctx context.Context, peer *runnerwire.Peer, id uint32, method string, args json.RawMessage) (result any, err error) {
	var a runnerwire.CreateSandboxArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.Spec.RunID == uuid.Nil || a.Spec.RunnerID != d.cfg.RunnerID {
		return nil, runnerwire.Refuse("create must name this runner and a run id")
	}
	// Each create method starts exactly one kind: a container is never started for a VM run, nor a
	// VM for a container run.
	if err := a.Spec.MachineKind.Validate(); err != nil {
		return nil, runnerwire.Refuse("%v", err)
	}
	switch kind := a.Spec.MachineKind; {
	case method == runnerwire.MethodCreateSandbox && kind.Normalize() != "":
		return nil, runnerwire.Refuse("create_sandbox starts containers only; a %s sandbox needs create_vm", kind)
	case method == runnerwire.MethodCreateVM && !kind.IsVM():
		return nil, runnerwire.Refuse("create_vm starts VM sandboxes only")
	case kind == types.MachineLinuxVM && !d.cfg.LinuxVM:
		return nil, runnerwire.Refuse("this runner does not offer Linux VM sandboxes")
	case kind.IsMacOSVM() && !d.cfg.MacOSVM:
		return nil, runnerwire.Refuse("this runner does not offer macOS VM sandboxes")
	case kind == types.MachineWindowsVM && !d.cfg.WindowsVM:
		return nil, runnerwire.Refuse("this runner does not offer Windows VM sandboxes")
	}
	if err := d.refuseGatedCreate(ctx, method, a.Spec); err != nil {
		return nil, err
	}
	if err := d.cfg.BeforeCreate(ctx, a.Spec); err != nil {
		return nil, err
	}
	defer func() { err = d.finishMutation(ctx, runnerwire.MethodCreateSandbox, "", a.Spec.RunID, uuid.Nil, err) }()
	defer func() {
		if err != nil {
			contain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			err = errors.Join(err, d.cfg.CreateFailed(contain, a.Spec))
			// A run that was never created keeps no resident value: erase
			// what was delivered for it (the org's erase retries any rest).
			if d.cfg.Resident != nil {
				err = errors.Join(err, d.cfg.Resident.erase(contain, peer, a.Spec.RunID))
			}
		}
	}()
	if a.ExecOutput {
		if d.cfg.Output == nil || d.cfg.BindOutput == nil || d.cfg.ForgetOutput == nil {
			return nil, runnerwire.Refuse("durable output adapter is unavailable")
		}
		var err error
		a.Spec.ExecOutput, err = d.cfg.Output(a.Spec.RunID)
		if err != nil {
			return nil, err
		}
	}
	a.Spec.OnWaiting = func(detail string) {
		data, _ := runnerwire.Marshal(runnerwire.Waiting{Detail: detail})
		_ = peer.Event(ctx, runnerwire.Event{Kind: runnerwire.EventWaiting, Call: id, RunID: &a.Spec.RunID, Data: data})
	}
	// Only the substrate sees resident values; a.Spec, which the lifecycle
	// handlers persist, keeps the placeholders.
	filled, err := d.cfg.Resident.fill(ctx, a.Spec)
	if err != nil {
		return nil, err
	}
	// The label is what proves the sandbox this runner's own once its durable
	// record is lost.
	filled.Labels = maps.Clone(filled.Labels)
	if filled.Labels == nil {
		filled.Labels = map[string]string{}
	}
	filled.Labels[runner.LabelRunnerID] = d.cfg.RunnerID
	sandbox, err := d.cfg.Substrate.CreateSandbox(ctx, filled)
	if err != nil {
		// A substrate may lose its create response or fail best-effort rollback.
		// Without a known ref and confirmed cleanup, retain the output history.
		return nil, err
	}
	// Once provisioning succeeds, link cancellation alone must not prevent
	// durable local state from keeping the existing sandbox enforceable.
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	err = d.cfg.Created(persist, a.Spec, sandbox.Ref)
	cancel()
	if err != nil {
		return nil, d.rollbackCreate(ctx, a, sandbox.Ref, err)
	}
	if a.ExecOutput {
		if err := d.cfg.BindOutput(a.Spec.RunID, sandbox.Ref); err != nil {
			return nil, d.rollbackCreate(ctx, a, sandbox.Ref, err)
		}
	}
	d.awaitSelftest(sandbox.Ref, a.Spec.Image)
	d.awaitStage(sandbox.Ref, a.Spec)
	sandbox.Ref = placement.RunnerRefPrefix(d.cfg.RunnerID) + sandbox.Ref
	return runnerwire.CreateSandboxResult{Sandbox: sandbox}, nil
}

func (d *Dispatcher) rollbackCreate(ctx context.Context, a runnerwire.CreateSandboxArgs, ref string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if cleanupErr := d.cfg.Substrate.KillSandbox(cleanup, ref); cleanupErr != nil {
		return errors.Join(err, cleanupErr)
	}
	// Only confirmed cleanup of this durably new attempt permits deletion.
	// Its lifecycle intent remains durable, so an ambiguous retry refuses.
	if a.ExecOutput {
		return errors.Join(err, d.cfg.ForgetOutput(a.Spec.RunID))
	}
	return err
}

type refArgs struct {
	Ref         string   `json:"ref"`
	Argv        []string `json:"argv"`
	AgentExecID string   `json:"agent_exec_id"`
	Deny        []string `json:"deny"`
	CfgJSON     []byte   `json:"cfg_json"`
	Generation  int64    `json:"generation"` // runnerwire.AgentPauseArgs
	// BudgetHold is runnerwire.NarrowProxyArgs' hold.
	BudgetHold *proxy.BudgetHold `json:"budget_hold"`
	// PolicyGeneration is runnerwire.RefArgs' and ReplaceProxyArgs': the policy generation the call acts for.
	PolicyGeneration int `json:"policy_generation"`
}

func (d *Dispatcher) refCall(ctx context.Context, method string, args json.RawMessage) (result any, err error) {
	var a refArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	ref, err := d.local(a.Ref)
	if err != nil {
		return nil, err
	}
	if err := d.owned(ctx, ref); err != nil {
		return nil, err
	}
	changing := changesRef(method)
	generation, err := executionGeneration(method, args)
	if err != nil {
		return nil, err
	}
	if changing {
		ctx = runner.WithCallID(ctx)
		if err := d.cfg.BeforeRefCall(ctx, method, ref, generation); err != nil {
			return nil, err
		}
		defer func() { err = d.finishMutation(ctx, method, ref, uuid.Nil, generation, err) }()
		if method == runnerwire.MethodExec || method == runnerwire.MethodKill || method == runnerwire.MethodEnd {
			// An attempted Exec generation can no longer admit the selftest, and a
			// killed or ended sandbox has none to run.
			d.selftests.Delete(ref)
			d.stages.Delete(ref)
		}
	}
	result, err = d.dispatchRef(ctx, method, ref, a)
	if err != nil || !changing {
		return result, err
	}
	execID := ""
	if exec, ok := result.(runnerwire.ExecResult); ok {
		execID = exec.ExecID
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := d.cfg.AfterRefCall(persist, method, ref, execID, generation); err != nil {
		if method == runnerwire.MethodReplaceProxy { // the old proxy is gone, and the new one is contained
			err = fmt.Errorf("%w: %w", runner.ErrProxyReplaceFailed, err)
		}
		return nil, err
	}
	if method == runnerwire.MethodStop || method == runnerwire.MethodKill || method == runnerwire.MethodEnd {
		result = runnerwire.TeardownReply(d.cfg.Substrate, ref) // the run's macOS VM disk report, if any
	}
	return result, nil
}

// owned refuses a ref the runner neither durably holds nor can prove it
// created, so the control plane cannot stop, remove or read any other
// container on the runner's engine. The proof keeps containment working for a
// run whose local identity was lost.
func (d *Dispatcher) owned(ctx context.Context, ref string) error {
	if d.cfg.HoldsSandbox(ref) {
		return nil
	}
	prover, ok := d.cfg.Substrate.(runner.RunnerSandboxProver)
	if !ok {
		return runnerwire.Refuse("sandbox reference is not a sandbox this runner created")
	}
	if err := prover.ProveRunnerSandbox(ctx, ref, d.cfg.RunnerID); err != nil {
		return runnerwire.Refuse("sandbox reference is not a sandbox this runner created: %v", err)
	}
	return nil
}

func executionGeneration(method string, args json.RawMessage) (uuid.UUID, error) {
	switch method {
	case runnerwire.MethodExec:
		var a runnerwire.ExecArgs
		err := runnerwire.Unmarshal(args, &a)
		return a.ExecutionGeneration, err
	case runnerwire.MethodStart:
		var a runnerwire.RefArgs
		err := runnerwire.Unmarshal(args, &a)
		return a.ExecutionGeneration, err
	default:
		return uuid.Nil, nil
	}
}

func changesRef(method string) bool {
	switch method {
	case runnerwire.MethodExec, runnerwire.MethodStop, runnerwire.MethodKill, runnerwire.MethodEnd, runnerwire.MethodStopProxy, runnerwire.MethodStart, runnerwire.MethodReplaceProxy:
		return true
	default:
		return false
	}
}

func (d *Dispatcher) dispatchRef(ctx context.Context, method, ref string, a refArgs) (any, error) {
	sub := d.cfg.Substrate
	switch method {
	case runnerwire.MethodExec:
		id, err := sub.Exec(ctx, ref, a.Argv)
		return runnerwire.ExecResult{ExecID: id}, err
	case runnerwire.MethodWait:
		code, err := sub.Wait(ctx, ref)
		return runnerwire.WaitResult{ExitCode: code}, err
	case runnerwire.MethodStatus:
		if d.cfg.Covered != nil && !d.cfg.Covered(ref) {
			return nil, errUnobservable
		}
		return sub.Status(ctx, ref)
	case runnerwire.MethodPauseAgent, runnerwire.MethodResumeAgent:
		p, ok := sub.(runner.AgentPauser)
		if !ok {
			return nil, runner.ErrAgentPauseUnsupported
		}
		call := p.ResumeAgent
		if method == runnerwire.MethodPauseAgent {
			call = p.PauseAgent
		}
		fenced, err := call(ctx, ref, a.Generation)
		return runnerwire.AgentPauseResult{FencedPause: fenced}, err
	case runnerwire.MethodAgentStatus:
		if d.cfg.Covered != nil && !d.cfg.Covered(ref) {
			return nil, errUnobservable
		}
		return sub.AgentStatus(ctx, ref, a.AgentExecID)
	case runnerwire.MethodStop:
		d.selftests.Delete(ref)
		d.stages.Delete(ref)
		return nil, sub.StopSandbox(ctx, ref)
	case runnerwire.MethodKill:
		d.selftests.Delete(ref)
		d.stages.Delete(ref)
		return nil, sub.KillSandbox(ctx, ref)
	case runnerwire.MethodEnd:
		d.selftests.Delete(ref)
		d.stages.Delete(ref)
		return nil, endRef(ctx, sub, ref, a.PolicyGeneration)
	case runnerwire.MethodFenceProxy:
		return nil, fenceRef(ctx, sub, ref)
	case runnerwire.MethodNarrowProxy:
		n, ok := sub.(runner.ProxyNarrower)
		if !ok {
			return nil, runner.ErrNarrowUnsupported
		}
		var st runner.ProxyNarrowState
		var err error
		if len(a.Deny) == 0 && a.BudgetHold == nil {
			st, err = n.ProxyNarrowState(ctx, ref)
		} else {
			st, err = n.NarrowProxy(ctx, ref, runner.ProxyNarrowing{Denies: a.Deny, BudgetHold: a.BudgetHold})
		}
		if err != nil {
			return nil, err
		}
		return runnerwire.NarrowProxyResult{ConfigSHA256: st.ConfigSHA256, BaseSHA256: st.BaseSHA256,
			LiveDenies: st.LiveDenies, Changed: st.Changed, BaseChecked: st.BaseChecked,
			Holds: st.Holds, BudgetHold: st.BudgetHold}, nil
	case runnerwire.MethodStopProxy:
		return nil, stopProxyRef(ctx, sub, ref, a.PolicyGeneration)
	case runnerwire.MethodStart:
		if start, ok := sub.(runner.SandboxStarter); ok {
			return nil, start.StartSandbox(ctx, ref)
		}
		return nil, runner.ErrReviveUnsupported
	case runnerwire.MethodCanReplace, runnerwire.MethodReplaceProxy:
		proxy, ok := sub.(runner.ProxyReviver)
		if !ok {
			return nil, runner.ErrReviveUnsupported
		}
		if method == runnerwire.MethodCanReplace {
			return nil, proxy.CanReplaceProxy(ctx, ref)
		}
		cfg, err := d.cfg.Resident.fillReplacedProxy(ctx, a.CfgJSON)
		if err != nil {
			return nil, err
		}
		return replaceProxyRef(ctx, proxy, ref, cfg, a.PolicyGeneration)
	default:
		return nil, runnerwire.Refuse("unknown runner method")
	}
}

// endRef ends the sandbox, acting for policy generation gen when it names one and the substrate reads it.
func endRef(ctx context.Context, sub substrate.Substrate, ref string, gen int) error {
	if at, ok := sub.(runner.ProxyGenerationStopper); ok && gen > 0 {
		return runner.KeptDespiteAWSCacheWipe(ctx, ref, at.EndSandboxAt(ctx, ref, gen))
	}
	if end, ok := sub.(runner.SandboxEnder); ok {
		return runner.KeptDespiteAWSCacheWipe(ctx, ref, end.EndSandbox(ctx, ref))
	}
	return runner.ErrEndUnsupported
}

// fenceRef cuts the agent off its networks; a substrate that cannot answers runner.ErrEndUnsupported.
func fenceRef(ctx context.Context, sub substrate.Substrate, ref string) error {
	if fence, ok := sub.(runner.ProxyFencer); ok {
		return fence.FenceProxy(ctx, ref)
	}
	return runner.ErrEndUnsupported
}

// stopProxyRef stops the proxy alone, acting for policy generation gen when it names one and the substrate reads it.
func stopProxyRef(ctx context.Context, sub substrate.Substrate, ref string, gen int) error {
	if at, ok := sub.(runner.ProxyGenerationStopper); ok && gen > 0 {
		return at.StopProxyAt(ctx, ref, gen)
	}
	if stop, ok := sub.(runner.ProxyStopper); ok {
		return stop.StopProxy(ctx, ref)
	}
	return runner.ErrEndUnsupported
}

// replaceProxyRef replaces the proxy with cfg, answering the hash when the substrate hashes and acting for
// policy generation gen when it names one and the substrate reads it.
func replaceProxyRef(ctx context.Context, proxy runner.ProxyReviver, ref string, cfg []byte, gen int) (any, error) {
	if at, ok := proxy.(runner.ProxyReviverAt); ok && gen > 0 {
		sum, err := at.ReplaceProxyHashedAt(ctx, ref, cfg, gen)
		return runnerwire.ReplaceProxyResult{ConfigSHA256: sum}, err
	}
	if hashed, ok := proxy.(runner.ProxyReviverHashed); ok {
		sum, err := hashed.ReplaceProxyHashed(ctx, ref, cfg)
		return runnerwire.ReplaceProxyResult{ConfigSHA256: sum}, err
	}
	return nil, proxy.ReplaceProxy(ctx, ref, cfg)
}

// sweep uses the established two-call orphan-sweep protocol. The driver still
// proves age and ownership of its sandboxes; the org supplies the removal set.
func (d *Dispatcher) sweep(ctx context.Context, args json.RawMessage) (any, error) {
	var a runnerwire.SweepArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.MinAge < 0 {
		return nil, runnerwire.Refuse("negative sweep age")
	}
	sweep, ok := d.cfg.Substrate.(interface {
		SweepOrphanedSandboxes(context.Context, time.Duration, func(uuid.UUID) bool) (int, error)
	})
	if !ok {
		return runnerwire.SweepResult{}, nil
	}
	if a.Remove == nil {
		var candidates []uuid.UUID
		_, err := sweep.SweepOrphanedSandboxes(ctx, a.MinAge, func(id uuid.UUID) bool { candidates = append(candidates, id); return false })
		// An error from the same pass (a leftover drive seed that would not go)
		// must not hide the candidates it listed: the reply carries one or the
		// other, and the org removes nothing without the list. The local path
		// sweeps its candidates whatever the seed sweep answered too.
		if err != nil && len(candidates) > 0 {
			slog.WarnContext(ctx, "runner: orphan sweep listed its candidates with an error", slog.String("err", err.Error()))
			err = nil
		}
		return runnerwire.SweepResult{Candidates: candidates, MacOSVMDisks: runnerwire.SweepDisks(d.cfg.Substrate)}, err
	}
	remove := make(map[uuid.UUID]bool, len(a.Remove))
	for _, id := range a.Remove {
		remove[id] = true
	}
	n, err := sweep.SweepOrphanedSandboxes(ctx, a.MinAge, func(id uuid.UUID) bool { return remove[id] })
	return runnerwire.SweepResult{Removed: n, MacOSVMDisks: runnerwire.SweepDisks(d.cfg.Substrate)}, err
}
