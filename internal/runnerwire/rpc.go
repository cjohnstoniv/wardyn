// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CALL method names. The list mirrors substrate.Substrate and the optional
// interfaces implemented in 0.9; Classes has no call (it is served from the
// last `caps` event) and ExecOutput is a runner-opened `output` stream.
const (
	MethodCreateSandbox   = "create_sandbox"
	MethodExec            = "exec"
	MethodExecutionResult = "execution_result"
	MethodWait            = "wait"
	MethodAttach          = "attach"
	MethodResize          = "resize"
	MethodExecStream      = "exec_stream"
	MethodExecWait        = "exec_wait"
	MethodExecClose       = "exec_close"
	MethodStatus          = "status"
	MethodAgentStatus     = "agent_status"
	MethodStop            = "stop"
	MethodKill            = "kill"
	MethodEnd             = "end"
	MethodStopProxy       = "stop_proxy"
	MethodCanReplace      = "can_replace_proxy"
	MethodReplaceProxy    = "replace_proxy"
	MethodEnsureProxyImg  = "ensure_proxy_image"
	MethodStart           = "start"
	MethodProbeDrive      = "probe_drive"
	MethodRecoverOutput   = "recover_output"
	MethodOutputAck       = "output_ack"
	MethodSweep           = "sweep_orphans"
	MethodDeliverResident = "deliver_resident"
	MethodEraseResident   = "erase_resident"
	// MethodSelftest runs a BYOI image's contract check on a runner that
	// advertises Caps.BYOISelftest: never an Exec, so it spends no generation.
	MethodSelftest = "byoi_selftest"
	// MethodStageInputs stages a run's inputs into its sandbox on a runner that advertises Caps.StageInputs. It
	// carries no argv and no run id: the runner runs runner.StageInputsArgv for the run its own binding names. It
	// rides the task's issued Exec generation and never spends it, and runs at most once per sandbox.
	MethodStageInputs = "stage_inputs"
	// MethodCreateVM creates a Linux VM sandbox on a runner whose caps carry LinuxVM. It is its own
	// method so a runner that predates VMs refuses it instead of reading it as create_sandbox and
	// starting a container; every later verb on the VM's ref is the container one.
	MethodCreateVM = "create_vm"
	// MethodCreateGated creates a container sandbox whose agent pod is held (SandboxSpec.GateAgent). It is
	// its own method, so an older runner refuses it rather than start the pod unheld.
	MethodCreateGated = "create_gated"
	// MethodReleaseGate and MethodAwaitGatedStart release a held agent pod and wait for it to run. Their
	// args are runner.GateRelease.
	MethodReleaseGate     = "release_gate"
	MethodAwaitGatedStart = "await_gated_start"
	// MethodListFolders, MethodSyncFolder and MethodSyncFolderWait are a
	// folder-only runner's (Caps.Folders): the folders under its roots, and one
	// `wardyn sync` pass between one of them and a run's sandbox.
	MethodListFolders    = "list_folders"
	MethodSyncFolder     = "sync_folder"
	MethodSyncFolderWait = "sync_folder_wait"
	// MethodDialDesktop opens a `desktop` stream to a VM sandbox's display (QEMU's RFB socket) on a
	// runner whose caps carry LinuxVM.Desktop; an older runner never gets the call.
	MethodDialDesktop = "dial_desktop"
	// MethodPauseAgent and MethodResumeAgent stop and continue a VM sandbox's agent inside the guest
	// (runner.AgentPauser, AgentPauseArgs), on a runner whose caps carry LinuxVM.SignIns; an older one
	// never gets them.
	MethodPauseAgent  = "pause_agent"
	MethodResumeAgent = "resume_agent"
	// The local attach calls are sent only to a runner that advertises Caps.LocalAttach.
	// MethodLocalAttach opens a pty_tee stream and answers its id; MethodLocalAttachMode changes the
	// session's writer/observer mode and is answered once the runner has applied it;
	// MethodLocalAttachTeeAck acknowledges the tee bytes the org has handed to its recorder.
	MethodLocalAttach       = "local_attach"
	MethodLocalAttachMode   = "local_attach_mode"
	MethodLocalAttachTeeAck = "local_attach_tee_ack"
	// MethodLocalWindow opens a local_window stream that splices the CLI holding a window nonce on the
	// runner's local socket to a Linux VM run's display (LocalWindowArgs). It is sent only to a runner
	// advertising Caps.LocalWindow.
	MethodLocalWindow = "local_window"
	// MethodWorkloadStatus patches the status of one WardynWorkload custom resource from the org's
	// answer (WorkloadStatusArgs). It is sent only to a runner that reported a workload.
	MethodWorkloadStatus = "workload_status"
	// MethodReclaimDrive deletes a person's disk drive from the Mac it is kept on (a mac_disk
	// types.DriveMount), answered with ReclaimDriveResult. It is sent only to a runner whose caps carry
	// MacVMCaps.DiskDrives, and the runner refuses every other backend.
	MethodReclaimDrive = "reclaim_drive"
	// MethodMacWindow asks the runner to put an attended window (keyboard and pointer) on a macOS VM
	// run it holds (MacWindowArgs), on a runner whose caps carry MacVMCaps.Window; an older runner never
	// gets the call. The runner answers with a mac_window stream (KindMacWindow) that lives as long as
	// the window: the org ends the window by resetting or closing it, and the runner ends the stream when
	// the window ends first.
	MethodMacWindow = "mac_window"
	// MethodKeptMachine acts on one kept machine's folder on the Mac (KeptMachineArgs), answered with
	// KeptMachineResult. It is sent only to a runner whose caps carry MacVMCaps.KeptMachines.
	MethodKeptMachine = "kept_machine"
	// MethodSandboxUsage reads what each of up to 256 sandboxes has used (SandboxUsageArgs, answered with
	// SandboxUsageReply). An older runner refuses it, which the org reads as no reading.
	MethodSandboxUsage = "sandbox_usage"
	// MethodFenceProxy cuts a contained run's agent off every network it is attached to (RefArgs, an empty
	// reply). Sent only to a runner whose caps carry ProxyFence.
	MethodFenceProxy = "fence_proxy"
	// MethodNarrowProxy adds hosts to a Kubernetes sandbox's proxy deny list in place (NarrowProxyArgs, answered with
	// NarrowProxyResult); a model budget hold rides the same method. An empty Deny and no hold reads the list.
	// Sent only to a runner whose caps carry ProxyNarrow.
	MethodNarrowProxy = "narrow_proxy"
	// The snapshot calls (runner.Snapshotter, SnapshotArgs answered with SnapshotReply) are sent only to a
	// runner whose caps carry Snapshots: a cut that returns while its copy runs, then exactly one of
	// commit_snapshot or abort_snapshot for it; delete_snapshot and list_snapshots act on its kept layers.
	MethodSnapshotSandbox = "snapshot_sandbox"
	MethodCommitSnapshot  = "commit_snapshot"
	MethodAbortSnapshot   = "abort_snapshot"
	MethodDeleteSnapshot  = "delete_snapshot"
	MethodListSnapshots   = "list_snapshots"
	// MethodMoveExport, MethodMoveImport and MethodMoveUnbound carry a paused run's files to another placement
	// (move.go). They are sent only to a runner whose caps carry MoveState; an older runner would refuse them
	// as unknown calls.
	MethodMoveExport  = "move_export"
	MethodMoveImport  = "move_import"
	MethodMoveUnbound = "move_unbound"
)

// kept_machine's ops. KeptMachineOpDelete removes a machine whatever its deadline says: a person's or an
// operator's decision. KeptMachineOpDeleteExpired is the organisation's expiry-driven delete: under the machine's
// lock the Mac reads its own record and removes the folder only if the deadline there has passed with no
// session holding the machine, else it refuses and removes nothing. A runner that predates it refuses the
// op as unknown, which is why the organisation sends it only to a runner whose caps carry
// MacVMCaps.KeptConditionalDelete.
const (
	KeptMachineOpDelete        = "delete"
	KeptMachineOpDeleteExpired = "delete_expired"
)

// KeptMachineByExpiry is the By of a delete the organisation starts because the machine's deadline has
// passed; it is sent with KeptMachineOpDeleteExpired. Every other By is a person's or an operator's decision.
const KeptMachineByExpiry = "expiry"

// KeptMachineArgs is kept_machine's input. By says who asked, for the runner's log: the owner, an admin,
// erasure, expiry or a revoked runner.
type KeptMachineArgs struct {
	Op string `json:"op"`
	ID string `json:"id"`
	By string `json:"by,omitempty"`
}

// KeptMachineResult is kept_machine's answer. Outcome is KeptMachineDeleted, or KeptMachineAlreadyAbsent
// when the Mac holds no such folder; both end the delete.
type KeptMachineResult struct {
	Outcome string `json:"outcome"`
}

// KeptMachineResult.Outcome values.
const (
	KeptMachineDeleted       = "deleted"
	KeptMachineAlreadyAbsent = "already_absent"
)

// MacWindowArgs is mac_window's input. GrantID names the org's grant for this one open (the helper logs
// it, and a second open on the same run is refused whatever its id; letters, digits and . _ : -, at most
// 128). Title is the window's title, which
// names the run and the person.
type MacWindowArgs struct {
	Ref     string `json:"ref"`
	GrantID string `json:"grant_id"`
	Title   string `json:"title,omitempty"`
}

// ReclaimDriveResult is reclaim_drive's answer: Outcome when the disk is gone, or InUse when a run on
// this Mac holds it, which deletes nothing.
type ReclaimDriveResult struct {
	Outcome runner.DriveReclaimOutcome `json:"outcome,omitempty"`
	InUse   bool                       `json:"in_use,omitempty"`
}

// The tee window of a local attach session whose Tee is true. The runner shows at most
// LocalAttachTeeWindowBytes of output ahead of the org's last acknowledgement, stops writing to the
// CLI while that window is full, and ends the session when no acknowledgement covers the oldest
// unacknowledged byte within LocalAttachTeeWindowTimeout of it being sent, so a stalled recorder
// cannot let unrecorded output reach the screen. An idle session with nothing unacknowledged never
// stalls. With Tee false there are no acknowledgements and no window. The timeout matches the api package's
// attachLeaseCallTimeout, which this package cannot import.
const (
	LocalAttachTeeWindowBytes                 = 64 << 10
	LocalAttachTeeWindowTimeout time.Duration = 2 * time.Second
)

// CreateSandboxArgs carries the spec minus OnWaiting and ExecOutput (both are
// json:"-"). SECURITY: it never carries a runner_resident value; the spec holds
// a placeholder naming the grant, and the value travels only in DeliverResident.
type CreateSandboxArgs struct {
	Spec runner.SandboxSpec `json:"spec"`
	// ExecOutput says the org wants the agent's output: the runner opens an
	// `output` stream named by the run id (the writer itself cannot cross the wire).
	ExecOutput bool `json:"exec_output,omitempty"`
}

type CreateSandboxResult struct {
	Sandbox runner.Sandbox `json:"sandbox"`
}

type RefArgs struct {
	ExecutionGeneration uuid.UUID `json:"execution_generation,omitempty"`
	Ref                 string    `json:"ref"`
	// PolicyGeneration is the run's policy generation the call acts for, sent only to a runner whose caps
	// carry ProxyFence; 0 is none.
	PolicyGeneration int `json:"policy_generation,omitempty"`
}

// AgentPauseArgs is pause_agent's and resume_agent's. Generation is the run's pause generation, which
// the runner hands the guest agent (runner.AgentPauser). A runner that predates it reads only Ref, and a
// wardynd that predates it sends none, which the guest agent reads as 0 and signals as before.
type AgentPauseArgs struct {
	Ref        string `json:"ref"`
	Generation int64  `json:"generation,omitempty"`
}

// AwaitGatedStartResult is MethodAwaitGatedStart's reply.
type AwaitGatedStartResult struct {
	Where *runner.SandboxWhere `json:"where,omitempty"`
}

// AgentPauseResult is their answer: FencedPause is the guest agent's. A runner that predates it
// answers nothing, which reads as false.
type AgentPauseResult struct {
	FencedPause bool `json:"fenced_pause,omitempty"`
}

type ExecArgs struct {
	ExecutionGeneration uuid.UUID `json:"execution_generation"`
	Ref                 string    `json:"ref"`
	Argv                []string  `json:"argv"`
}

// SelftestArgs carries no argv: the runner execs only its own selftest. The
// generation is the task's issued, unattempted one, which the call must match
// and never spends.
type SelftestArgs struct {
	ExecutionGeneration uuid.UUID `json:"execution_generation"`
	Ref                 string    `json:"ref"`
}

type SelftestResult struct {
	ExitCode int `json:"exit_code"`
}

// StageInputsArgs carries no argv and no run id: the runner stages for the run its own binding names. The
// generation is the task's issued, unattempted one, which the call must match and never spends. Count is the
// number of inputs the run has, 1 to 4.
type StageInputsArgs struct {
	ExecutionGeneration uuid.UUID `json:"execution_generation"`
	Ref                 string    `json:"ref"`
	Count               int       `json:"count"`
}

// StageInputsResult is the staging script's exit code, 0 on success.
type StageInputsResult struct {
	ExitCode int `json:"exit_code"`
}

type ExecResult struct {
	ExecID string `json:"exec_id"`
}

type WaitResult struct {
	ExitCode int `json:"exit_code"`
}

type AttachArgs struct {
	Ref     string               `json:"ref"`
	Options runner.AttachOptions `json:"options"`
}

// DialDesktopArgs names the VM sandbox whose display dial_desktop opens.
type DialDesktopArgs struct {
	Ref string `json:"ref"`
}

// StreamResult names the byte stream a call opened (the pty stream of Attach).
type StreamResult struct {
	Stream uint32 `json:"stream"`
}

// ListFoldersArgs asks for the folders in Path, an absolute path under one of
// the runner's roots; empty lists the roots themselves. Survey also asks what a
// pass from Path would send, under the organisation's Deny patterns.
type ListFoldersArgs struct {
	Path   string   `json:"path,omitempty"`
	Survey bool     `json:"survey,omitempty"`
	Deny   []string `json:"deny,omitempty"`
}

// FolderList is list_folders' result. Only folder names, counts and sizes
// cross, and the names Survey.LeftOut lists: never another file name.
type FolderList struct {
	Path    string        `json:"path"`
	Folders []FolderEntry `json:"folders"`
	Survey  *FolderSurvey `json:"survey,omitempty"`
}

// FolderEntry is one folder. More says the count stopped at its bound, so
// Files and Bytes are at least what they say.
type FolderEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
	More  bool   `json:"more,omitempty"`
}

// FolderSurvey is what a pass from a folder would send, after every rule:
// LeftOut names the top-level paths the rules always leave out (.git and the
// like), and Ignored counts what the ignore files leave out.
type FolderSurvey struct {
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	LeftOut []string `json:"left_out"`
	Ignored int      `json:"ignored"`
}

// SyncFolderArgs starts one pass between Path on the runner and RemoteDir in
// run RunID's sandbox. The runner opens a `folder` stream for the call and
// speaks sftp over it as the client; the org joins that stream to the
// sandbox's own sftp-server. Pull also brings the sandbox's changes back,
// under the `wardyn sync --pull` rules; Deny is the organisation's patterns.
type SyncFolderArgs struct {
	RunID     uuid.UUID `json:"run_id"`
	Path      string    `json:"path"`
	RemoteDir string    `json:"remote_dir"`
	Pull      bool      `json:"pull,omitempty"`
	Deny      []string  `json:"deny,omitempty"`
	// DeadlineUnixMs is when the org stops waiting for the pass (Unix ms); the runner ends the pass by
	// then. Absent (an older org), the runner bounds only a pass back.
	DeadlineUnixMs int64 `json:"deadline_unix_ms,omitempty"`
}

// SyncFolderWaitArgs waits for the pass on Stream to end.
type SyncFolderWaitArgs struct {
	Stream uint32 `json:"stream"`
}

// FolderPass is one pass's outcome, as the runner counts it. Refused holds at
// most MaxFolderRefusals paths. Error is set when the pass did not complete; its
// file counts are then what it finished, and saved in its state, before it stopped.
type FolderPass struct {
	Pushed    int             `json:"pushed"`
	Pulled    int             `json:"pulled"`
	Conflicts int             `json:"conflicts"`
	Refused   []FolderRefusal `json:"refused"`
	Ignored   int             `json:"ignored"`
	BytesOut  int64           `json:"bytes_out"`
	BytesIn   int64           `json:"bytes_in"`
	// Unsynced is, on a pass back cut short, the sandbox's changed files it had not brought back.
	Unsynced int `json:"unsynced,omitempty"`
	// UnsyncedPaths names those files, sorted, at most MaxFolderUnsyncedPaths of them.
	UnsyncedPaths []string `json:"unsynced_paths,omitempty"`
	// NotPreserved, from a runner of this release, is the first reason a change the pass owed the
	// laptop was not proven kept there: an install, a directory sync or the state save failed, or a
	// conflict's sandbox copy could not be kept. A pass that sets it is never a success.
	NotPreserved string `json:"not_preserved,omitempty"`
	// Recovered is the base name of an unreadable sync record the pass moved aside before comparing every file.
	Recovered string `json:"recovered,omitempty"`
	Error     string `json:"error,omitempty"`
}

// FolderRefusal is one path a pass refused and why.
type FolderRefusal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// MaxFolderRefusals bounds FolderPass.Refused.
const MaxFolderRefusals = 50

// MaxFolderUnsyncedPaths bounds FolderPass.UnsyncedPaths.
const MaxFolderUnsyncedPaths = 50

type ResizeArgs struct {
	Stream uint32 `json:"stream"`
	Cols   uint16 `json:"cols"`
	Rows   uint16 `json:"rows"`
}

type ExecStreamArgs struct {
	Ref  string          `json:"ref"`
	Spec runner.ExecSpec `json:"spec"`
}

// ExecStreamResult names the two streams of one exec; stdin half-close is CLOSE on Exec.
type ExecStreamResult struct {
	Exec   uint32 `json:"exec"`
	Stderr uint32 `json:"stderr,omitempty"`
}

type ExecWaitArgs struct {
	Stream uint32 `json:"stream"`
}

type AgentStatusArgs struct {
	Ref         string `json:"ref"`
	AgentExecID string `json:"agent_exec_id"`
}

type ReplaceProxyArgs struct {
	Ref     string `json:"ref"`
	CfgJSON []byte `json:"cfg_json"`
	// PolicyGeneration is the run's policy generation the call acts for, sent only to a runner whose caps
	// carry ProxyFence; 0 is none.
	PolicyGeneration int `json:"policy_generation,omitempty"`
}

// ReplaceProxyResult is replace_proxy's answer: runner.ProxyReviverHashed's hash of the bytes the
// new proxy was handed. A runner that predates it answers nothing, which decodes as an empty hash.
type ReplaceProxyResult struct {
	ConfigSHA256 string `json:"config_sha256,omitempty"`
}

// NarrowProxyArgs is narrow_proxy's input. PolicyGeneration is for the runner's log only: the list only grows.
// BudgetHold is a model budget hold for the proxy to take; it only narrows.
type NarrowProxyArgs struct {
	Ref              string            `json:"ref"`
	Deny             []string          `json:"deny,omitempty"`
	BudgetHold       *proxy.BudgetHold `json:"budget_hold,omitempty"`
	PolicyGeneration int               `json:"policy_generation,omitempty"`
}

// NarrowProxyResult is narrow_proxy's answer: runner.ProxyNarrowState on the wire.
type NarrowProxyResult struct {
	ConfigSHA256 string   `json:"config_sha256"`
	BaseSHA256   string   `json:"base_sha256"`
	LiveDenies   []string `json:"live_denies"`
	Changed      bool     `json:"changed,omitempty"`
	BaseChecked  bool     `json:"base_checked,omitempty"`

	// Holds says the proxy applies a budget hold; BudgetHold is the hold it enforces now.
	Holds      bool              `json:"holds,omitempty"`
	BudgetHold *proxy.BudgetHold `json:"budget_hold,omitempty"`
}

// SweepArgs is the crash-orphan sweep. A func cannot cross the wire, so it runs
// in two calls: with Remove nil the runner answers the run ids older than
// MinAge it holds a sandbox for; the org keeps those it no longer tracks and
// sends them back as Remove, and the runner removes exactly those.
type SweepArgs struct {
	MinAge time.Duration `json:"min_age"`
	Remove []uuid.UUID   `json:"remove,omitempty"`
}

type SweepResult struct {
	Candidates []uuid.UUID `json:"candidates,omitempty"`
	Removed    int         `json:"removed"`
	// MacOSVMDisks is every macOS VM disk report the runner still keeps; an older runner sends none.
	MacOSVMDisks []runner.MacOSVMDisk `json:"macos_vm_disks,omitempty"`
}

// RecoverOutputArgs are recover_output's arguments. Gap says the org takes a copy whose first bytes
// the runner has already discarded; without it (an older org) such a copy is Unrecoverable.
type RecoverOutputArgs struct {
	Ref string `json:"ref"`
	Gap bool   `json:"gap,omitempty"`
}

// RecoverResult names the `output` stream a recover_output call opened; the
// runner sets Unrecoverable instead when it holds no copy. Gap is the offset
// the stream starts at when the runner had already discarded the bytes before
// it; it is set only when the call asked for Gap.
type RecoverResult struct {
	Stream        uint32 `json:"stream,omitempty"`
	Unrecoverable bool   `json:"unrecoverable,omitempty"`
	Gap           int64  `json:"gap,omitempty"`
}

// DeliverResidentArgs is the runner-only call that hands one runner_resident
// value to the runner's keystore, after claim and before CreateSandbox.
type DeliverResidentArgs struct {
	RunID    uuid.UUID `json:"run_id"`
	GrantID  uuid.UUID `json:"grant_id"`
	Kind     string    `json:"kind"`
	Value    string    `json:"value"`
	NotAfter time.Time `json:"not_after"`
	// Sandbox lets the runner place the value in SecretEnv or ManagedFiles;
	// false keeps it in the runner's own proxy configuration only.
	Sandbox bool `json:"sandbox,omitempty"`
}

type EraseResidentArgs struct {
	RunID uuid.UUID `json:"run_id"`
}

// ResidentErase is the `resident_erase` event's data: one grant's erase at run end.
type ResidentErase struct {
	GrantID uuid.UUID `json:"grant_id"`
	Outcome string    `json:"outcome"`
	// ReportID identifies this outcome of the grant: a report resent after a
	// lost acknowledgement carries the same one, and each new outcome a fresh one.
	ReportID uuid.UUID `json:"report_id,omitzero"`
}

// ResidentErase outcomes.
const (
	ResidentErased      = "erased"
	ResidentEraseFailed = "failed"
)

// OutputAckArgs acknowledges bytes accepted by the org's output writer, never
// merely bytes received in the transport's buffer. Offset is the next byte.
type OutputAckArgs struct {
	RunID  uuid.UUID `json:"run_id"`
	Offset int64     `json:"offset"`
}

// ExecutionResultArgs requests reconciliation of one exact org-issued intent.
type ExecutionResultArgs struct {
	Ref        string    `json:"ref"`
	Generation uuid.UUID `json:"generation"`
}

// ExecutionResult reports durable local state; it never starts or retries work.
// Attempted false, with no operation or handle, says the run was never given any
// Exec or Start. A runner before 0.12.3 answers an error instead.
type ExecutionResult struct {
	Containment     *types.RunnerMutationFailure `json:"containment,omitempty"`
	MutationFailure *types.RunnerMutationFailure `json:"mutation_failure,omitempty"`
	Generation      uuid.UUID                    `json:"generation"`
	Operation       string                       `json:"operation"`
	ExecID          string                       `json:"exec_id"`
	Attempted       bool                         `json:"attempted"`
}

// LocalAttachArgs asks the runner to attach the CLI that holds Nonce (granted on the runner's local
// socket) to ref's sandbox. Tee says the org records the run: the runner then sends every output
// chunk on the pty_tee stream before it shows it. With Tee false the stream carries no bytes and only
// lets the org end the session.
type LocalAttachArgs struct {
	Ref     string               `json:"ref"`
	Nonce   string               `json:"nonce"`
	Options runner.AttachOptions `json:"options"`
	Tee     bool                 `json:"tee,omitempty"`
}

// LocalWindowArgs asks the runner to show ref's display to the CLI that holds Nonce (a window nonce
// granted on the runner's local socket). GrantID names the organisation's grant for this one open, and
// Title is the window's title. It carries no clipboard rules: the runner passes no cut text either way.
type LocalWindowArgs struct {
	Ref     string    `json:"ref"`
	Nonce   string    `json:"nonce"`
	GrantID uuid.UUID `json:"grant_id"`
	Title   string    `json:"title,omitempty"`
}

// LocalAttachModeArgs sets the writer or observer mode of the session whose pty_tee stream is Stream.
// Cols and Rows are the window size when the session becomes a writer.
type LocalAttachModeArgs struct {
	Stream   uint32 `json:"stream"`
	Observer bool   `json:"observer"`
	Cols     uint16 `json:"cols,omitempty"`
	Rows     uint16 `json:"rows,omitempty"`
}

// LocalAttachTeeAckArgs acknowledges that the org has handed Offset bytes of the session's pty_tee
// stream to its recorder. Cumulative; an offset at or below the last ack is a no-op; above the bytes
// sent is refused.
type LocalAttachTeeAckArgs struct {
	Stream uint32 `json:"stream"`
	Offset int64  `json:"offset"`
}

// The WorkloadReport ops.
const (
	WorkloadOpApply  = "apply"
	WorkloadOpDelete = "delete"
	WorkloadOpSync   = "sync"
)

// Workload report bounds. MaxWorkloadSpecBytes is the most a custom resource's spec may take; the
// org refuses a larger one. MaxWorkloadSyncNames bounds a sync's name list, and MaxWorkloadUID a
// resource's metadata.uid (a Kubernetes UID is 36 bytes).
const (
	MaxWorkloadSpecBytes = 256 << 10
	MaxWorkloadSyncNames = 1000
	MaxWorkloadMessage   = 512
	MaxWorkloadUID       = 128
)

// WorkloadReport is the `workload` event's data. Namespace is where the custom resource lives; the
// org reads it only as the key of a binding, never as the namespace a run is placed in.
//
//   - apply: Name, UID, Generation (metadata.generation) and Spec (the resource's spec, as written).
//   - delete: Name and UID.
//   - sync: Names, every workload the runner saw in Namespace after its informer synced; the org
//     deletes the workloads it holds for the namespace that the list omits.
type WorkloadReport struct {
	Op         string          `json:"op"`
	Namespace  string          `json:"namespace"`
	Name       string          `json:"name,omitempty"`
	UID        string          `json:"uid,omitempty"`
	Generation int64           `json:"generation,omitempty"`
	Spec       json.RawMessage `json:"spec,omitempty"`
	Names      []string        `json:"names,omitempty"`
}

// workloadLabel is a namespace: a DNS label. workloadName is a workload's name, the same label
// starting with a letter, the grammar pkg/client and the workloads table hold.
var (
	workloadLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	workloadName  = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// ValidWorkloadName reports whether n is a name a workload frame may carry. A Kubernetes name
// may start with a digit; such a resource can never be a workload, so a sync leaves it out.
func ValidWorkloadName(n string) bool { return workloadName.MatchString(n) }

// Validate refuses a report outside the shape of its op.
func (r WorkloadReport) Validate() error {
	if !workloadLabel.MatchString(r.Namespace) {
		return fmt.Errorf("%w: workload namespace %q", ErrBadFrame, r.Namespace)
	}
	switch r.Op {
	case WorkloadOpApply, WorkloadOpDelete:
		if !workloadName.MatchString(r.Name) || r.UID == "" || len(r.UID) > MaxWorkloadUID || len(r.Names) > 0 {
			return fmt.Errorf("%w: workload %s needs a name and uid, and no names", ErrBadFrame, r.Op)
		}
		if r.Op == WorkloadOpDelete {
			if r.Generation != 0 || len(r.Spec) > 0 {
				return fmt.Errorf("%w: workload delete carries no generation or spec", ErrBadFrame)
			}
			return nil
		}
		if r.Generation < 1 || len(r.Spec) == 0 || len(r.Spec) > MaxWorkloadSpecBytes {
			return fmt.Errorf("%w: workload apply needs a generation and a spec of at most %d bytes", ErrBadFrame, MaxWorkloadSpecBytes)
		}
	case WorkloadOpSync:
		if r.Name != "" || r.UID != "" || r.Generation != 0 || len(r.Spec) > 0 || len(r.Names) > MaxWorkloadSyncNames {
			return fmt.Errorf("%w: workload sync carries only a namespace and at most %d names", ErrBadFrame, MaxWorkloadSyncNames)
		}
		for _, n := range r.Names {
			if !workloadName.MatchString(n) {
				return fmt.Errorf("%w: workload name %q", ErrBadFrame, n)
			}
		}
	default:
		return fmt.Errorf("%w: unknown workload op %q", ErrBadFrame, r.Op)
	}
	return nil
}

// The phases of WorkloadStatusArgs, as a WardynWorkload's status.phase shows them.
const (
	WorkloadPhasePending         = "Pending"
	WorkloadPhaseQueued          = "Queued"
	WorkloadPhaseRunning         = "Running"
	WorkloadPhaseUnhealthy       = "Unhealthy"
	WorkloadPhaseCompleted       = "Completed"
	WorkloadPhaseEnded           = "Ended"
	WorkloadPhaseRefused         = "Refused"
	WorkloadPhaseInvalid         = "Invalid"
	WorkloadPhaseNotBound        = "NotBound"
	WorkloadPhaseBindingInactive = "BindingInactive"
)

// WorkloadPhases is the closed list.
var WorkloadPhases = []string{WorkloadPhasePending, WorkloadPhaseQueued, WorkloadPhaseRunning, WorkloadPhaseUnhealthy, WorkloadPhaseCompleted,
	WorkloadPhaseEnded, WorkloadPhaseRefused, WorkloadPhaseInvalid, WorkloadPhaseNotBound, WorkloadPhaseBindingInactive}

// WorkloadStatusArgs is workload_status's. The runner writes it to the resource's status
// subresource and nowhere else; the org ignores the status of every resource it reads. UID and
// ObservedGeneration are the resource the org answers, as its report named them: the runner writes the
// status only to that resource (metadata.uid) at that metadata.generation, so a late answer never lands
// on a resource recreated under the same name, nor on a newer spec.
type WorkloadStatusArgs struct {
	Namespace          string `json:"namespace"`
	Name               string `json:"name"`
	UID                string `json:"uid"`
	ObservedGeneration int64  `json:"observed_generation"`
	Phase              string `json:"phase"`
	RunID              string `json:"run_id,omitempty"`
	// Reason is a Wardyn reason token on Refused, Invalid and the like.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Validate refuses a status outside the closed phase list or past its bounds.
func (a WorkloadStatusArgs) Validate() error {
	if !workloadLabel.MatchString(a.Namespace) || !workloadName.MatchString(a.Name) || a.UID == "" || len(a.UID) > MaxWorkloadUID {
		return fmt.Errorf("%w: workload status for %q/%q (uid %q)", ErrBadFrame, a.Namespace, a.Name, a.UID)
	}
	if !slices.Contains(WorkloadPhases, a.Phase) {
		return fmt.Errorf("%w: unknown workload phase %q", ErrBadFrame, a.Phase)
	}
	if a.ObservedGeneration < 0 || len(a.Reason) > MaxRefusalReason || len(a.Message) > MaxWorkloadMessage {
		return fmt.Errorf("%w: workload status out of bounds", ErrBadFrame)
	}
	return nil
}
