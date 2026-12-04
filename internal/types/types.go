// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package types defines Wardyn's core domain vocabulary — AgentRun, RunPolicy, CredentialGrant,
// ApprovalRequest, and the audit event shape — shared by the control plane, runners, sidecars, and the CRD layer.
package types

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
)

// ConfinementClass declares how strongly a sandbox substrate confines an agent; policy may refuse
// high-trust credential scopes to weak classes. See threatmodel/.
type ConfinementClass string

const (
	// CC1: hardened shared-kernel runc (userns, seccomp, AppArmor, cap-drop).
	CC1 ConfinementClass = "CC1"
	// CC2: gVisor userspace kernel (the default — needs a native Docker engine with runsc registered).
	CC2 ConfinementClass = "CC2"
	// CC3: Kata microVM (requires /dev/kvm).
	CC3 ConfinementClass = "CC3"
)

// Rank orders classes weakest→strongest; unrecognised values rank 0 so a minimum-class gate fails
// closed. Matching is exact — normalise untrusted input first.
func (c ConfinementClass) Rank() int {
	switch c {
	case CC1:
		return 1
	case CC2:
		return 2
	case CC3:
		return 3
	default:
		return 0
	}
}

// ConfinementClassNames maps each wire code to its UI display label (mirrors cc-meta.ts CC_META).
var ConfinementClassNames = map[ConfinementClass]string{
	CC1: "Fence",
	CC2: "Wall",
	CC3: "Vault",
}

// RunState is the AgentRun lifecycle state machine.
type RunState string

const (
	// RunQueued is a launch waiting for a slot in a capped runner pool: non-terminal, before PENDING,
	// and holding nothing (no identity, no sandbox, no slot).
	RunQueued   RunState = "QUEUED"
	RunPending  RunState = "PENDING"
	RunStarting RunState = "STARTING"
	RunRunning  RunState = "RUNNING"
	// RunWaiting is reserved: unused, but kept wired end-to-end for the approval-gated-run feature.
	RunWaiting  RunState = "WAITING_FOR_CONFIRMATION"
	RunStopped  RunState = "STOPPED"
	RunArchived RunState = "ARCHIVED"
	RunFailed   RunState = "FAILED"
	RunKilled   RunState = "KILLED"
	// RunCompleted is terminal success (exit 0); a non-zero exit becomes RunFailed instead.
	RunCompleted RunState = "COMPLETED"
)

// IsTerminal reports whether the run has ended. SINGLE source of the terminal set — the UI's copy
// (runs.ts) is pinned equal by TestTerminalRunStates_UIParity.
func (s RunState) IsTerminal() bool {
	switch s {
	case RunCompleted, RunFailed, RunKilled, RunStopped, RunArchived:
		return true
	}
	return false
}

// NonTerminalRunStates is IsTerminal's complement, for the active-run quota query. POSITIVE, never
// `NOT IN (terminal)`: a forgotten member only undercounts here, but a negation would wedge capped
// accounts at their limit forever. Pinned against IsTerminal by test.
var NonTerminalRunStates = []RunState{RunQueued, RunPending, RunStarting, RunRunning, RunWaiting}

// SlotHoldingRunStates is NonTerminalRunStates minus RunQueued: the states whose runs hold a pool,
// deployment or host slot, and the only ones a sandbox reaper may age. A waiting run holds nothing.
var SlotHoldingRunStates = []RunState{RunPending, RunStarting, RunRunning, RunWaiting}

// RunQueue is what a QUEUED run says about its wait: the pool, when it joined, when its wait ends,
// how many runs are ahead of it in that pool (a count, never whose) and the wait reason token
// (runner_pool_at_capacity, runner_pool_no_runner_free, runner_pool_runners_at_capacity, runner_pool_recording_store_off,
// scheduled or owner_sign_in). A scheduled run also carries its start time and the time zone it was given in.
// LimitSentence is the wait sentence of a run held back by its runners' limits, naming the limit as the
// runners stand now; set only on a single-run read by the run's owner or an admin, and absent when it
// cannot be worked out, which leaves the sentence the reason alone gives.
type RunQueue struct {
	PoolID     uuid.UUID  `json:"pool_id"`
	QueuedAt   time.Time  `json:"queued_at"`
	DeadlineAt time.Time  `json:"deadline_at"`
	Position   int        `json:"position"`
	Reason     string     `json:"reason"`
	StartAt    *time.Time `json:"start_at,omitempty"`
	TimeZone   string     `json:"time_zone,omitempty"`

	LimitSentence string `json:"limit_sentence,omitempty"`
}

// PauseReason says why a run's agent is frozen (AgentRun.PausedReason).
type PauseReason string

const (
	PauseWaiting PauseReason = "waiting" // parked on an open request nobody has answered
	PauseIdle    PauseReason = "idle"    // unused past pause_idle_after_sec, CPU quiet

	PauseManual   PauseReason = "manual"   // a person paused it; frozen in place; only Resume resumes it
	PauseStopped  PauseReason = "stopped"  // a person paused it; agent stopped, sandbox, drive and harness state kept
	PauseResuming PauseReason = "resuming" // a person's Resume is starting a stopped agent again; still stopped-kind
)

// PauseKind is how a paused run's agent is held: "" (not paused), frozen in place, or stopped.
type PauseKind string

const (
	PauseFrozen PauseKind = "frozen"
	PauseStop   PauseKind = "stopped"
)

// PauseReasons is the closed vocabulary of PauseReason; the store refuses any other.
var PauseReasons = []PauseReason{PauseWaiting, PauseIdle, PauseManual, PauseStopped, PauseResuming}

// Kind is how a pause of reason r holds the agent: stopped for a person's stop and its resume, else frozen.
func (r PauseReason) Kind() PauseKind {
	switch r {
	case "":
		return ""
	case PauseStopped, PauseResuming:
		return PauseStop
	}
	return PauseFrozen
}

// Automatic reports whether the pause sweep set reason r, so presence and a closed request may resume it. A
// person's pause is resumed only by Resume.
func (r PauseReason) Automatic() bool { return r == PauseWaiting || r == PauseIdle }

// ActorType distinguishes who performed an action in the audit stream.
type ActorType string

const (
	ActorHuman  ActorType = "human"
	ActorAgent  ActorType = "agent"
	ActorSystem ActorType = "system"
	// ActorService is a service identity (#1508): actor "service:<name>", with its sponsor on every row.
	ActorService ActorType = "service"
)

// Valid reports whether a is an actor type audit_events stores (its actor_type CHECK constraint). A new
// ActorType constant is added here too; the device audit ingest admits exactly this set.
func (a ActorType) Valid() bool {
	switch a {
	case ActorHuman, ActorAgent, ActorSystem, ActorService:
		return true
	}
	return false
}

// AgentRun is one governed execution of a coding agent on behalf of a human, with its own identity
// (SPIFFE ID), credential grants, and audit trail.
type AgentRun struct {
	ID        uuid.UUID `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	CreatedBy string    `json:"created_by"` // human principal (token `sub`)
	Agent     string    `json:"agent"`      // e.g. "claude-code", "codex-cli"
	Repo      string    `json:"repo"`       // e.g. "org/name"
	Task      string    `json:"task"`       // human task description
	// Title groups runs in the console's list; empty for legacy/system runs, which fall back to Task.
	Title string `json:"title,omitempty"`
	// Description is optional free-text context; display-only, never interpreted.
	Description      string           `json:"description,omitempty"`
	PolicyID         *uuid.UUID       `json:"policy_id,omitempty"`
	ConfinementClass ConfinementClass `json:"confinement_class"`
	Usage            *RunUsage        `json:"usage,omitempty"` // what the sandbox has used; absent until a reading is taken
	State            RunState         `json:"state"`
	SPIFFEID         string           `json:"spiffe_id"`     // spiffe://<trust-domain>/agent-run/<id>, or /workload/<owner>/<name>/run/<id> for a workload's run (identity.RunPath); empty while QUEUED, written when the run starts
	RunnerTarget     string           `json:"runner_target"` // "docker"
	// Placement is where the sandbox lives (OD-8): remote (the organisation's own
	// executor), local (a runner the person registered), or empty for a run from
	// before 0.9 and for one whose placement nothing has recorded yet. ALWAYS on
	// the wire — a run has a placement even when the value is the empty one.
	Placement Placement `json:"placement"`
	// PlacementFilled records that a placement was RESOLVED for this run rather
	// than asked for by name, so an incident review can tell "the person chose
	// local" from "local was the only eligible placement".
	PlacementFilled bool `json:"placement_filled,omitempty"`
	// RunnerID names the runner a local run landed on. NULL for a remote run and
	// for every run from before 0.9; omitted on the wire when NULL, never "".
	RunnerID *uuid.UUID `json:"runner_id,omitempty"`
	// RunnerName, RunnerOnline and RunnerLastSeenAt are read-side facts about that runner, projected on
	// the run routes and never stored. A remote-hosted runner's name is projected on the run read alone;
	// all three are absent when the runner could not be read. The name is the runner's current one, which equals the name at create: a runner is never
	// renamed and a claimed row is never deleted, so a revoked runner's run keeps it. RunnerOnline is
	// this process's live view, so a pointer: absent is unknown. false is a fact on a single replica (also
	// when the hub cannot be asked); under WARDYN_HA it is never sent, because a replica that does not hold
	// the runner's session cannot tell offline from connected elsewhere.
	RunnerName       string     `json:"runner_name,omitempty"`
	RunnerOnline     *bool      `json:"runner_online,omitempty"`
	RunnerLastSeenAt *time.Time `json:"runner_last_seen_at,omitempty"`
	// RunnerLabels is the runner's current operator labels, projected on the run routes and never stored;
	// the run's run.create row keeps the labels of its create. Absent when none or unreadable.
	RunnerLabels map[string]string `json:"runner_labels,omitempty"`
	// EvidenceSource says who can attest this run's evidence (OD-8): substrate or
	// runner_asserted, empty for a legacy or unresolved record. Not
	// `confinement_source`, which says who CHOSE the class.
	EvidenceSource RunEvidenceSource `json:"evidence_source,omitempty"`
	// NotRecorded says why the run has no session recording, decided once at dispatch and kept for
	// the run's life; empty when the run is recorded (or predates the field).
	NotRecorded RunNotRecorded `json:"not_recorded,omitempty"`
	// MachineKind is the kind of the run's sandbox: empty for a container (every run before the
	// field), linux_vm or macos_vm. Written once at create.
	MachineKind MachineKind `json:"machine_kind,omitempty"`
	// GPU is the GPU the run was given at create (GPUKind); empty for none. Written once at create.
	GPU GPUKind `json:"gpu,omitempty"`
	// VMMachine is the virtual hardware a VM run was started with, recorded after its create; nil
	// for a container. A macOS VM run that picked a base holds only its MacOSBase until then.
	VMMachine *VMMachine `json:"vm_machine,omitempty"`
	// RecordingLevel is the level the run is recorded at, resolved once at dispatch with NotRecorded
	// (RecordingChoice); empty for a run dispatched before the level existed, which reads as terminal.
	RecordingLevel  RecordingLevel  `json:"recording_level,omitempty"`
	RecordingOutput RecordingOutput `json:"recording_output,omitempty"` // resolved once at dispatch (applyRecordingOutput); empty is stream
	// ImageArches are the architectures the run's prewrapped image was checked on, recorded when its
	// image resolved; nil for any other image. Dispatch places the run by these, never by the catalog.
	ImageArches []string `json:"-"`
	// RunnerPoolID is the runner pool the run was admitted into, and the next three fields say how
	// (all written once at create). A pool is a label for a choice and never admission: the run
	// goes to the exact runner recorded in RunnerID (a self-hosted runner) or RunnerPoolExecutor (a
	// remote-hosted runner's id), whatever the pool or anyone's defaults say later. Nil for a run from
	// before pools and for a server-originated run that names none; RunnerPoolSelection is then empty.
	RunnerPoolID        *uuid.UUID          `json:"runner_pool_id,omitempty"`
	RunnerPoolRevision  int64               `json:"runner_pool_revision,omitempty"`
	RunnerPoolSelection RunnerPoolSelection `json:"runner_pool_selection,omitempty"`
	RunnerPoolExecutor  string              `json:"remote_runner_id,omitempty"`
	// SiteID is the organisation site of the run's pool when it was placed, written once at create while
	// sites are on; nil otherwise. A deleted site keeps its row, so the run keeps its record.
	SiteID *uuid.UUID `json:"site_id,omitempty"`
	// Reserved is what the run holds on its runner while it holds a sandbox there (0174): the CPU and
	// memory it was given and its main drive, written once at insert and summed as the runner's In use.
	Reserved RunnerAmounts `json:"-"`
	// LocalFolder is the folder on the creator's computer that `wardyn sync` seeds before the agent
	// starts (0195, run_local_folder.go): written with the row, read back only by dispatch's hold.
	LocalFolder *RunLocalFolder `json:"-"`
	SandboxRef  string          `json:"sandbox_ref,omitempty"`
	Image       string          `json:"image,omitempty"` // resolved sandbox image, kept for provenance; empty for legacy rows
	// ImageInput is the image ref create held to the digest rule (images.require_digest): the ref the member
	// named or an attached workspace's base image set, "" when the run named none (the convention image),
	// nil for a run created before 0249. A revive re-runs create's decision on it (site_config_images.go).
	ImageInput *string `json:"-"`
	// ImageAdmission is the image admission verdict for the member's image (ImageAdmissionVerdict); nil when
	// admission was off, the run named no member image, an operator started it, or the run predates it.
	ImageAdmission *ImageAdmissionVerdict `json:"image_admission,omitempty"`
	// Containers are the run's extra containers (run_containers). Set on the row create returns and on the
	// 201; a read of the run does not load them (store.RunContainers does).
	Containers []RunExtraContainer `json:"containers,omitempty"`
	// Interactive marks a human-driven run: sandbox comes up RUNNING, no task exec'd, no completion watcher.
	Interactive bool `json:"interactive"`
	// Experience is the canonical run mode chosen at launch (0.9 New Run), frozen at create and never re-derived. Empty for a run from an older client or before 0.9;
	// BackgroundOnly is the one predicate every interactive door reads. It is not Interactive, which is the legacy execution flag.
	Experience RunExperience `json:"experience,omitempty"`
	// Shape is the New Run shape the run was set up from, frozen at create: the request's own, else the one shape
	// its experience, workload and tools fit. Empty when they fit more than one, for an older client, or before 0245.
	Shape RunShape `json:"shape,omitempty"`
	// CorrelationID is the caller's own reference for the run (POST /runs correlation_id), stored once at create. It rides in the
	// data of the run's audit rows as they reach the audit sinks, never in the stored row, and is never a metric label.
	CorrelationID string `json:"correlation_id,omitempty"`
	// PolicyDigest is the SHA-256 of the run's current effective policy (RunPolicySpec.Digest), written at dispatch, just before
	// the run.policy.resolve row that records that policy, and moved by each revive to the policy its run.policy.generation row
	// records. The run's later audit rows carry their own policy's digest as data.policy_digest. Empty for a run not yet
	// dispatched, one dispatched before the field, or one whose write failed.
	PolicyDigest string `json:"policy_digest,omitempty"`
	// DataOut is the run's data_out rule as its row keeps it (agent_runs.data_out): written at dispatch just
	// before the run.policy.resolve row, raised by a revive whose seal makes it stricter, never lowered, and
	// kept when audit retention prunes the policy rows. nil for a run not yet dispatched, or one from before the
	// column that the upgrade (migration 0292) found no rule for and did not set to blocked: it then reads its
	// policy envelope, or allowed with none. Never on the wire: the run's policy view shows the rule.
	DataOut *TransferRule `json:"-"`
	// PolicyReadback is the run's current proxy start, as its policy readback stands (RunPolicyReadback);
	// filled on the single-run read only, nil elsewhere and for a run with no recorded start.
	PolicyReadback *RunPolicyReadback `json:"policy_readback,omitempty"`
	// ProxyAddr is the address the run's agent is pinned to for its proxy, from the driver's create
	// answer (runner.Sandbox.ProxyAddr); empty for an older driver or runner. Never on the wire.
	ProxyAddr string `json:"-"`
	// WorkspacePath is the run's primary host directory, denormalized so the control plane can warn (never block) a second run on it.
	WorkspacePath string `json:"workspace_path,omitempty"`
	// WorkspaceID marks a governed scan run: the driver runs wardyn-scan instead of the agent, trusted (not sandbox input) to persist the profile.
	WorkspaceID *uuid.UUID `json:"workspace_id,omitempty"`
	// WorkspaceIDs is the onboarded workspaces this run's policy referenced at create; grants nothing, only tells an `always` egress decision what to persist to.
	WorkspaceIDs []uuid.UUID `json:"workspace_ids,omitempty"`
	SourceID     *uuid.UUID  `json:"source_id,omitempty"` // trusted run→library-source linkage for a per-source scan run; never set by user runs
	// AutoStopAfterSec is the run's idle auto-stop cap, frozen at create so the reaper works with no policy_id to JOIN. 0 = never; <0 = explicit never.
	AutoStopAfterSec int    `json:"auto_stop_after_sec,omitempty"`
	AgentExecID      string `json:"agent_exec_id,omitempty"` // docker exec id, so the crash reconciler can check agent liveness across a wardynd restart
	FailureHint      string `json:"failure_hint,omitempty"`  // operator-facing reason a run FAILED (a start failure, or why its agent ended); display-only
	// ExitCode is the code the agent process was seen to exit with, stored by the same write that moved the run to
	// its terminal state; nil for a run still going and for one that ended with no exit of the agent's own seen (a kill, a
	// vanished sandbox, a driver's stand-in code, a lost kernel policy on the server's own cluster, or a policy record that could not be read). 0 is a clean exit, not absent.
	ExitCode *int `json:"exit_code,omitempty"`
	// StatusDetail is what the substrate says this run awaits while STARTING, and a lifetime end reason ("lifetime: end_reached", "lifetime: max_lifetime_reached") on a run KILLED at its end or its maximum; blanked on leaving STARTING except a TERMINAL failure reason or a lifetime end reason (kept for postmortem).
	StatusDetail string `json:"status_detail,omitempty"`
	StatusReason string `json:"status_reason,omitempty"` // reason token parsed out of StatusDetail, derived at read, never stored
	// AutonomyLevel freezes the level resolved at create, not the profile/posture that produced it (that's on the audit row).
	AutonomyLevel AutonomyLevel `json:"autonomy_level,omitempty"`
	// InnerWalls freezes the harness's own walls the run launched with (#2822); nil for a run with no catalog harness, or one created before this field.
	InnerWalls *HarnessInnerWalls `json:"inner_walls,omitempty"`
	// WallPreset is the frozen copy of the wall preset the run was launched with, taken at create and at a queued start; nil for none. Its spec never reaches the wire: the run read sends client.RunWallPreset.
	WallPreset *WallPresetOnRun `json:"-"`
	// AdmittedAt is when a queued run was promoted out of the queue; written by promotion only, so nil for a run that never waited.
	AdmittedAt *time.Time `json:"admitted_at,omitempty"`
	// Queue is a waiting run's place in its pool's queue, derived at read from the queue row and never stored on the run; absent once the run leaves QUEUED.
	Queue  *RunQueue  `json:"queue,omitempty"`
	EndsAt *time.Time `json:"ends_at"` // run's lease end, captured once at create from RunLimits, never re-resolved
	// LifetimeCapAt is the latest end the pool and the deployment allow, measured from launch (created_at plus the lowest of their maximums), or the end of the elevation the run was launched under when that is earlier;
	// absent when neither bounds the lifetime or for a run from before this column. LifetimeCapSource names which one bound it (pool, deployment or elevation).
	LifetimeCapAt     *time.Time  `json:"lifetime_cap_at,omitempty"`
	LifetimeCapSource LimitSource `json:"lifetime_cap_source,omitempty"`
	WaitBudgetSec     int         `json:"wait_budget_sec,omitempty"` // how long an approval this run raises stays open; 0 = deployment default alone applies
	// RunLimits are the owner's profile limits as they stood at create; later clamps use these captured bounds, never the profile's current ones.
	RunLimits RunLimits  `json:"run_limits"`
	UnitID    *uuid.UUID `json:"unit_id,omitempty"`
	// RestrictionIDs are the restrictions the run was launched under, captured at create and at a queued start; the seal, the doors and the sweep read their current specs. Empty for an ungoverned or break-glass run.
	RestrictionIDs []uuid.UUID `json:"restriction_ids,omitempty"`
	// LostAt/LostReason mark a run that lost its sandbox but is kept (no proxy/network, files stay); stays RUNNING until a kill or the ended-run grace.
	LostAt     *time.Time `json:"lost_at,omitempty"`
	LostReason LostReason `json:"lost_reason,omitempty"`
	// ContainmentError/At: latest/first stop-confirm failure for a kept run; the lease sweep retries and clears both once it lands.
	ContainmentError   string     `json:"containment_error,omitempty"`
	ContainmentErrorAt *time.Time `json:"containment_error_at,omitempty"`
	// EndedAt stamps the transition into a terminal RunState; a lease-ended run stays RUNNING until the ended-run grace, so its end time is LostAt, not EndedAt.
	EndedAt        *time.Time `json:"ended_at,omitempty"`
	EndTightenedAt *time.Time `json:"end_tightened_at,omitempty"` // profile re-clamp shortened the end
	// PausedAt/PausedReason mark a run frozen with nobody present; keeps state/memory/files/proxy until activity or resume. Not contained — kill still works.
	PausedAt     *time.Time  `json:"paused_at,omitempty"`
	PausedReason PauseReason `json:"paused_reason,omitempty"`
	ActiveAt     *time.Time  `json:"active_at,omitempty"` // presence clock: last human input/egress decision/proxied bytes, or a resume; keepalives never move it; nil reads as CreatedAt
	// ModelProviderID freezes the provider id at create; the kind is deliberately NOT frozen (can change later) and lives only on the run.create audit snapshot.
	ModelProviderID string `json:"model_provider_id,omitempty"`
	UserType        string `json:"user_type,omitempty"` // creator's resolved user type, frozen at create
	Preset          string `json:"preset,omitempty"`    // launch preset this run was expanded from; empty for an explicit-spec run
	PresetVersion   int    `json:"preset_version,omitempty"`
	OperatorOwned   bool   `json:"operator_owned,omitempty"` // mirrors identity.Claims.OperatorOwned so dispatch/revive re-mint read what create decided; the console reads it for the no-personal-owner entry carve-out
	// LaunchGoverned is whether the run's launch was governed (not runUngoverned): its creator was held to a unit's
	// ceiling and its pins. Nil on a run created before it was recorded. Never serialized.
	LaunchGoverned *bool `json:"-"`
	// BreakGlass marks an admin-token break-glass run (migration 0200).
	BreakGlass bool `json:"break_glass,omitempty"`
	// CreatedVia is the registered portal this run was launched through on the person's behalf; nil when self-launched. The owner is still the person.
	CreatedVia *uuid.UUID `json:"created_via,omitempty"`
	// CreatedViaActor is the agent that portal named when it launched the run (the subject and issuer of the
	// identity provider token the portal held for it); nil when it named none. It is recorded, never authorised.
	CreatedViaActor *DelegationActor `json:"created_via_actor,omitempty"`
	// PortalDrives marks a run that mounted a drive allocated to the portal in CreatedVia. Set at create, never
	// changed, and not part of the wire: a run that carries it is reachable only through that portal.
	PortalDrives bool `json:"-"`
	// HasRecording/RecordingBytes/RecordingDurationSec are derived, never stored: projected on every single-run read,
	// and on a list only with ?include=recording_meta. HasRecording is the only "no recording" signal. It is a pointer
	// so a list that did not ask is silent (nil, key omitted) rather than saying false for a stored recording; a
	// projected run always carries it, true or false.
	HasRecording         *bool         `json:"has_recording,omitempty"`
	RecordingBytes       int64         `json:"recording_bytes,omitempty"`
	RecordingDurationSec float64       `json:"recording_duration_sec,omitempty"`
	DiskMiB              int           `json:"disk_mib,omitempty"`  // effective ephemeral disk cap MiB; 0 = no cap resolved
	Attention            *RunAttention `json:"attention,omitempty"` // what this live run awaits and who can clear it; derived, only on view-opted-in read paths

	// Service is the spec of a background run that is kept running, frozen at create with its defaults filled; nil for any other run.
	Service *RunService `json:"service,omitempty"`
	// ServiceStatus is the last health observation of that service, written by wardynd's sweep; absent until the first one.
	ServiceStatus *RunServiceStatus `json:"service_status,omitempty"`

	// HumanAuthor is the principal accountable for the run at create, written once: the service identity's sponsor
	// at launch for a service identity's run, unchanged by a later sponsor change, and CreatedBy for any other run. A
	// record of accountability, not proof that a person was present. Empty for a run from before it was recorded.
	// Read by the second-human rules only.
	HumanAuthor string `json:"-"`
	// LaunchIntent is the setup kept for Run again (a kind Run document), written in the run row's own
	// transaction when set. Never on the wire and never read back onto a listed run: the creator reads it by
	// run id. On a created run it is set only when the store kept it.
	LaunchIntent json.RawMessage `json:"-"`
	// InputIDs are the run inputs (features.run_inputs) the create binds to the run in its insert transaction.
	// Never stored on the row or on the wire, and nil on a run read back: agent_runs.input_count is what lasts.
	InputIDs []uuid.UUID `json:"-"`
	// InputCount is agent_runs.input_count as dispatch read it, once, before anything was claimed; never stored or sent.
	InputCount int `json:"-"`
	// InputBytes is the inputs' total size, read with InputCount (never stored or sent): it sizes the run's inputs volume.
	InputBytes int64 `json:"-"`
	// InputSubstrate is the local substrate the run was placed on before it was claimed, read with InputCount (never
	// stored or sent): staging compares it with the substrate that holds the sandbox actually created.
	InputSubstrate string `json:"-"`
	// TraceDropCause is why dispatch starts this traced run without call tracing, "" if it carries it; never stored or sent.
	TraceDropCause string `json:"-"`
	// CapInputs are what the create decided EndsAt and LifetimeCapAt from, carried to the insert, which decides
	// them again once created_at is on the database's clock (RunCapInputs). Never stored or on the wire; nil on
	// a run read back.
	CapInputs *RunCapInputs `json:"-"`
	// ConcurrentRunLimit is the creator's max_concurrent_runs when it binds the run, carried to the insert, which
	// counts the creator's active runs under a lock on the creator and refuses at the limit, so two starts at once
	// cannot both pass. Never stored or on the wire; 0 is no limit.
	ConcurrentRunLimit int `json:"-"`

	// Model is the model the run picked from its provider's list (ModelProvider.Models) for its own agent, frozen
	// at create (migration 0456); empty when it picked none and the harness's model applies.
	Model string `json:"model,omitempty"`
	// TraceID is a traced run's W3C trace id, 32 lowercase hex digits that wardynd minted once at create
	// (features.run_tracing); "" for an untraced run.
	TraceID string `json:"trace_id,omitempty"`
}

// GrantKind enumerates broker-mintable credential kinds.
type GrantKind string

const (
	GrantGitHubToken GrantKind = "github_token"
	GrantCloudSTS    GrantKind = "cloud_sts" // HARD-REQUIRES SPIRE identity provider
	GrantAPIKey      GrantKind = "api_key"   // proxy-side injection only
	// GrantGitPAT returns a stored PAT to the git credential helper for a non-GitHub host (ADO/GitLab), an opaque CONNECT tunnel the proxy can't inject into.
	GrantGitPAT GrantKind = "git_pat"
	// GrantSSHKey is an SSH private key for git-over-SSH. SSH has no credential-helper seam, so the key stays in the run's proxy, whose ssh agent signs
	// the start-up clone's SSH sign-in and then closes (internal/egress/proxy/ssh_agent.go); the key never enters the sandbox. See broker.mintSSHKey.
	GrantSSHKey GrantKind = "ssh_key"
	// GrantEnvSecret places a stored secret into the sandbox environment at dispatch — the second DOCUMENTED EXCEPTION to the no-resident-secret invariant.
	// Unlike every other kind: NOT BROKERED (no mint/approval/TTL/JTI); RESIDENT FOR THE WHOLE RUN (readable via /proc/self/environ as the agent uid);
	// NO REVOCATION (killing the run doesn't un-disclose it). ADMIN-ONLY by default — see threatmodel/THREAT-MODEL.md §5.1a.
	GrantEnvSecret GrantKind = "env_secret"
	// GrantFileSecret places a stored secret in a FILE inside the sandbox at dispatch — the third DOCUMENTED EXCEPTION to the no-resident-secret invariant.
	// Like GrantEnvSecret: NOT BROKERED (no mint/approval/TTL/JTI), RESIDENT FOR THE WHOLE RUN, NO REVOCATION (killing the run doesn't un-disclose it).
	// The path is fixed, runner.ComponentSecretDir plus the scope's file name, never authored. ADMIN-ONLY by default for a policy author, under the same
	// switch as GrantEnvSecret; a person's OWN secret reaches a run this way through a custom component, under the component permission.
	GrantFileSecret GrantKind = "file_secret"
)

// GrantSpec is a credential scope description. The broker enforces the invariant: a minted
// credential's scope is exactly the approved scope — never wider.
type GrantSpec struct {
	Kind GrantKind `json:"kind"`
	// Scope is kind-specific: {repos,permissions} for github_token; {host,header} for api_key;
	// {host,secret_name,username?} for git_pat; {host,key_secret_ref,username?,known_hosts_secret_ref?} for ssh_key;
	// {name,secret_name} for env_secret; {file,secret_name} for file_secret.
	Scope json.RawMessage `json:"scope"`
	// TTL of the minted credential. Max (and default) 1h.
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// RequiresApproval forces a human approval to mint (vs auto-mint on policy).
	RequiresApproval bool `json:"requires_approval"`
	OwnerOnly        bool `json:"owner_only,omitempty"` // stored secret from the run owner's own row only, never the operator's
	// OwnerOnlyRefs is owner_only for the named stored secrets alone: a grant
	// with two refs (ssh_key's key and known_hosts) whose refs resolve from
	// different rows. Set at launch for a ref admitted only because the run's
	// owner holds a secret of that name.
	OwnerOnlyRefs []string `json:"owner_only_refs,omitempty"`
}

// OwnerOnlyFor reports whether the grant reads the stored secret ref from the
// run owner's own row only.
func (g GrantSpec) OwnerOnlyFor(ref string) bool {
	return g.OwnerOnly || slices.Contains(g.OwnerOnlyRefs, ref)
}

// CredentialGrant records what a run is ELIGIBLE for — not issuance: minting happens only via the
// broker, and for RequiresApproval grants only inside the transaction that verifies an APPROVED
// ApprovalRequest for this run+scope.
type CredentialGrant struct {
	ID        uuid.UUID `json:"id"`
	RunID     uuid.UUID `json:"run_id"`
	CreatedAt time.Time `json:"created_at"`
	Spec      GrantSpec `json:"spec"`
	// Delivery is how the grant reached a local run; empty for a remote run and for one from before 0.9.
	Delivery GrantDelivery `json:"delivery,omitempty"`
}

// ResolvedInjection is the wire contract of GET /api/v1/internal/injection/{grantID}: header name
// plus the server-formatted secret value. ExpiresAt (unix ms, 0 = never) marks a credential the
// proxy must re-resolve before it lapses; only a single-use approval-gated grant leaves it 0.
type ResolvedInjection struct {
	Host      string `json:"host"`
	Header    string `json:"header"`
	Value     string `json:"value"`
	JTI       string `json:"jti"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	// CredentialExpiresAt (unix ms, 0 = none stated) is the credential's own expiry, apart from the
	// re-check lease ExpiresAt also folds in: the proxy never adds the value at or past it, last-good included.
	CredentialExpiresAt int64 `json:"credential_expires_at,omitempty"`
	// Organisation is the ADO org a per-person credential was dispatched for — informational only;
	// the proxy's REST gate pins the org from its own dispatch-time config, never from a resolve.
	Organisation string `json:"organisation,omitempty"`
	// Capabilities is the same lane's granted capability set, read once to confirm an asked-for
	// capability came back granted. Empty on other lanes.
	Capabilities []string `json:"capabilities,omitempty"`
}

// ApprovalKind enumerates what a human is being asked to approve.
type ApprovalKind string

const (
	ApprovalCredential   ApprovalKind = "credential"
	ApprovalEgressDomain ApprovalKind = "egress_domain"
	ApprovalToolCall     ApprovalKind = "tool_call"
	// ApprovalCredentialReauth: the run's model credential lapsed mid-run, so the proxy holds the
	// next exchange while the owner signs in again. Not a decision — the row moves to APPROVED only
	// via ResolveReauth, never approval.decide.
	ApprovalCredentialReauth ApprovalKind = "credential_reauth"
	// ApprovalPushContent: a brokered git push touched a require_review_paths path, held for an
	// admin decision. Admin-only — a member deciding their own push is the exfiltration it stops.
	ApprovalPushContent ApprovalKind = "push_content"
	// ApprovalHumanTakeover: the run's agent asked a person to take over its desktop or terminal
	// ("Needs you", `wardyn needs-you <reason>`). Not decided with approve/deny: take over moves it
	// to APPROVED with a holder, hand back stamps handed_back_at, decline moves it to DENIED. It
	// grants the run nothing — the person drives what the agent already has.
	ApprovalHumanTakeover ApprovalKind = "human_takeover"
	// ApprovalFileDownload: a person asked to download one file from a run whose desktop.download is review.
	// Its scope is FileDownloadScope (name, size, hash, who asked), never the content. Decided once, by the
	// security tier or a unit's file_download deciders, never by the run's own people or the asker; an approval
	// releases those bytes once (store.PG.SpendFileDownloadApproval).
	ApprovalFileDownload ApprovalKind = "file_download"
)

// ApprovalKinds is the closed set, checked by test against the constants above — closedEnumChecks
// once missed approvals.kind entirely, which would have let a DB-rejected constant pass every gate green.
var ApprovalKinds = []ApprovalKind{
	ApprovalCredential, ApprovalEgressDomain, ApprovalToolCall, ApprovalCredentialReauth,
	ApprovalPushContent, ApprovalHumanTakeover, ApprovalFileDownload,
}

// ApprovalState is the approval lifecycle.
type ApprovalState string

const (
	ApprovalPending  ApprovalState = "PENDING"
	ApprovalApproved ApprovalState = "APPROVED"
	ApprovalDenied   ApprovalState = "DENIED"
	ApprovalExpired  ApprovalState = "EXPIRED"
	// ApprovalCancelled: the run reached a terminal state while still PENDING; answering it would
	// mint a credential for a gone sandbox. Every reader treats it as a refusal.
	ApprovalCancelled ApprovalState = "CANCELLED"
)

// ApprovalStates is the closed set, in lifecycle order, so closedEnumChecks compares the DB CHECK
// against the Go set rather than a hand-typed test list.
var ApprovalStates = []ApprovalState{
	ApprovalPending, ApprovalApproved, ApprovalDenied, ApprovalExpired, ApprovalCancelled,
}

// These sentinels live here (shared by internal/store and internal/approval) so the FSM can
// errors.Is instead of matching message text, which silently breaks on rewording.
var (
	// ErrApprovalAlreadyDecided: a decision was attempted on an approval that already left PENDING.
	// Fail closed — never let a second decision overwrite the first.
	ErrApprovalAlreadyDecided = errors.New("approval already decided")
	// ErrDuplicatePendingApproval: a partial unique index rejected a second open PENDING approval for
	// the same dedup key — a dedup signal (re-read the winner), not a hard failure.
	ErrDuplicatePendingApproval = errors.New("duplicate pending approval")
	// ErrApprovalPolicyChanged: the approval was raised under a policy that is no longer in force, so it is
	// refused a decision. ApprovalPolicyChangedError carries the two policies and matches this with errors.Is.
	ErrApprovalPolicyChanged = errors.New("approval raised under an earlier policy")
	// ErrApprovalPolicyCurrent: a close asked for an approval whose policy changed found it current again (an
	// undone revive or edit restored that policy), so it stays PENDING and can be decided.
	ErrApprovalPolicyCurrent = errors.New("approval policy is current again")
	// ErrApprovalPolicyUnknown: the raiser's policy cannot be named from the request, so nothing is raised.
	ErrApprovalPolicyUnknown = errors.New("approval raiser's policy is unknown")
)

// ApprovalScope is how far a human's approve/deny decision reaches — orthogonal to FirstUseMode,
// which decides whether to escalate at all. egress_domain carries any of the four; tool_call
// carries none; credential carries only ScopeRun, re-mintable for the rest of the run.
type ApprovalScope string

const (
	// ScopeOnce releases exactly one connection — one CONNECT tunnel for HTTPS, one request for HTTP.
	ScopeOnce ApprovalScope = "once"
	// ScopeRun holds for the rest of the run — the legacy default meaning.
	ScopeRun ApprovalScope = "run"
	// ScopeUntil holds until DecisionExpiresAt or run end, whichever comes first.
	ScopeUntil ApprovalScope = "until"
	// ScopeAlways also persists the host onto the run's workspace so future runs inherit it. Operator-only.
	ScopeAlways ApprovalScope = "always"
)

// Valid reports whether s is empty (legacy run-scoped) or a known scope — rejects garbage at the
// API write boundary; runtime reads still fail closed via Normalize.
func (s ApprovalScope) Valid() bool {
	switch s {
	case "", ScopeOnce, ScopeRun, ScopeUntil, ScopeAlways:
		return true
	default:
		return false
	}
}

// Normalize resolves a stored/wire value for every runtime read: empty means legacy run-scoped =>
// ScopeRun; an unknown non-empty value can only come from a newer control plane, and treating it as
// ScopeRun would be fail-open across versions, so it floors to ScopeOnce. Caveat: on a DENY, once is
// actually WIDER (it re-raises), so this isn't uniformly fail-closed, just re-denied with extra queue noise.
func (s ApprovalScope) Normalize() ApprovalScope {
	switch s {
	case ScopeOnce, ScopeRun, ScopeUntil, ScopeAlways:
		return s
	case "":
		return ScopeRun
	default:
		return ScopeOnce
	}
}

// ApprovalRequest is a blocking human-in-the-loop gate. RequestedScope is EXACTLY what the
// approver saw; the broker writes MintedJTI back in the same transaction as the mint.
type ApprovalRequest struct {
	ID             uuid.UUID       `json:"id"`
	RunID          uuid.UUID       `json:"run_id"`
	GrantID        *uuid.UUID      `json:"grant_id,omitempty"`
	Kind           ApprovalKind    `json:"kind"`
	RequestedScope json.RawMessage `json:"requested_scope"`
	State          ApprovalState   `json:"state"`
	RequestedAt    time.Time       `json:"requested_at"`
	DecidedAt      *time.Time      `json:"decided_at,omitempty"`
	DecidedBy      string          `json:"decided_by,omitempty"`
	MintedJTI      string          `json:"minted_jti,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	// DecisionScope is how far the decision reaches (see ApprovalScope); empty on a PENDING row. Named
	// decision_scope to avoid clashing with RequestedScope (the unrelated host JSON).
	DecisionScope ApprovalScope `json:"decision_scope,omitempty"`
	// DecisionExpiresAt is set only when DecisionScope is until — a different clock than the EXPIRED-state sweeper, which ages out stale PENDING requests.
	DecisionExpiresAt *time.Time `json:"decision_expires_at,omitempty"`
	// DecisionBasis is how a DECIDED row was decided under the unit deciders rule that governed it (owner,
	// unit_admin:<unit>, group:<name>, security, policy or admin_token), and DecisionRuleUnit is the unit that
	// holds that rule. Both are stored with the decision and empty when no rule governed it.
	DecisionBasis    string     `json:"decision_basis,omitempty"`
	DecisionRuleUnit *uuid.UUID `json:"decision_rule_unit,omitempty"`
	// PolicyGeneration is the policy generation of the run's proxy that raised this approval. A run stamp has it;
	// an MCP stamp (PolicyMCPServer set) omits it, and an exempt or unstamped row has none of the three fields.
	PolicyGeneration int `json:"policy_generation,omitempty"`
	// PolicyDigest is the sha256 of the policy the approval was raised under: on a run stamp the run's policy
	// digest, when one was recorded; on an MCP stamp the server's sandbox digest, always set beside its key.
	PolicyDigest string `json:"policy_digest,omitempty"`
	// PolicyMCPServer is the key of the MCP server whose proxy raised this approval, empty for the run's own proxy.
	PolicyMCPServer string `json:"policy_mcp_server,omitempty"`
	// PolicyChanged is true on a PENDING row whose policy is no longer the one in force, so a decision on it is
	// refused. It is projected on read and never stored.
	PolicyChanged bool `json:"policy_changed,omitempty"`
	// ExpiresAt is when a PENDING request stops waiting: min(requested_at+WaitBudgetSec, EndsAt); computed on read, never stored.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Held      bool       `json:"held,omitempty"` // Held/HeldUntil project approval.Hold(this, now) at response time, never stored; both zero on a DECIDED row
	HeldUntil *time.Time `json:"held_until,omitempty"`
	// Decidable is the list route's verdict on whether THIS caller may act on a PENDING row (mayDecide, the egress_host
	// grant included), projected at response time and never stored. Nil on a row the verdict was not computed for.
	Decidable *bool `json:"decidable,omitempty"`
	// Deciders is who may decide this PENDING row under the unit deciders rule that governs it (owner,
	// unit_admins, group:<name>, then security), projected at response time and never stored. Nil when no rule
	// governs the row.
	Deciders []string `json:"deciders,omitempty"`
	// MaxScope and SecondHuman are that rule's own max_scope and second_human, projected beside Deciders and
	// never stored. A deployment's four-eyes switch can require a second person where the rule does not.
	MaxScope    ApprovalScope `json:"max_scope,omitempty"`
	SecondHuman bool          `json:"second_human,omitempty"`
	// RequestedBy is the run's creator, projected at response time and never stored, on a PENDING row served to
	// a decider who is not that creator (GET /approvals?decidable_by=me). Absent on the creator's own row.
	RequestedBy string `json:"requested_by,omitempty"`
	// CallText is the exact text of an MCP call row's arguments and extra params (MCPCallText), projected at
	// response time and never stored. The console and the CLI show and copy it as it is, never through a JSON
	// number. Nil on every other row.
	CallText *MCPCallText `json:"call_text,omitempty"`
	// WallsBlock is true on a PENDING egress_domain row whose host a walls layer of the run denies (WallsBlockLayer
	// says which): no approver can admit it, so the console draws Approve disabled. Projected at response time and
	// never stored; absent when no layer denies the host or a layer could not be read.
	WallsBlock bool `json:"walls_block,omitempty"`
	// WallsBlockLayer names the layer whose deny set WallsBlock: the first one, in the approve gate's order, that
	// would refuse the approve, so it agrees with the refusal's reason. One of the WallsBlock* consts; empty
	// without WallsBlock.
	WallsBlockLayer string `json:"walls_block_layer,omitempty"`
	// WallsBlockPolicy is the policy the refusal names when WallsBlockLayer is "unit" or "boundary": the
	// restriction's name and contact, or the boundary's contact, re-validated by policyref.Project and stamped
	// by policyref.Layered, so the card names the contact the refusal names. Nil otherwise.
	WallsBlockPolicy *policyref.Ref `json:"walls_block_policy,omitempty"`
	// WallsBlockName is the agent's display name when WallsBlockLayer is "agent_rules"; empty otherwise.
	WallsBlockName string `json:"walls_block_name,omitempty"`
	// WallsBlockRunner is the runner whose walls deny the host, when WallsBlockLayer is "runner".
	WallsBlockRunner *WallsBlockRunner `json:"walls_block_runner,omitempty"`
	// LastRejoinedAt is when a held request last re-entered the hold on this PENDING row (nil until
	// then); approval.Hold measures a bounded hold from it when it is later than RequestedAt. Not on the wire.
	LastRejoinedAt *time.Time `json:"-"`
	// EscalationTier is the highest notification tier whose due time has passed, and SLADueAt is the
	// next tier's due time. Both are projected from approval_notifications at response time on PENDING
	// rows only, never stored; tier 0 (the first notice) and "no later tier" leave them zero.
	EscalationTier int16      `json:"escalation_tier,omitempty"`
	SLADueAt       *time.Time `json:"sla_due_at,omitempty"`
	// TakeoverHolder is the person who has control on an APPROVED human_takeover row (the latest one
	// to take over), and HandedBackAt is when they handed control back. Empty/nil on every other kind.
	TakeoverHolder string     `json:"takeover_holder,omitempty"`
	HandedBackAt   *time.Time `json:"handed_back_at,omitempty"`
}

// The layers ApprovalRequest.WallsBlockLayer names, each with the reason an approve it blocks answers.
const (
	WallsBlockBoundary    = "boundary"    // boundary_host: the Wardyn boundary
	WallsBlockUnit        = "unit"        // restriction_host: a restriction on the run's owner
	WallsBlockPreset      = "preset"      // wall_preset_host: the run's wall preset
	WallsBlockAgentRules  = "agent_rules" // agent_rules_host: an organisation's rules for an agent the run includes
	WallsBlockRunnerLayer = "runner"      // runner_walls_host: the walls of the runner the run is placed on
	WallsBlockOwn         = "own"         // personal_walls_host: the run owner's own walls
)

// WallsBlockRunner names the runner whose walls deny an approval's host. Owner is the person who owns a
// person's runner, empty for an organisation's (OwnerKind says which).
type WallsBlockRunner struct {
	ID        uuid.UUID       `json:"id"`
	Name      string          `json:"name"`
	OwnerKind RunnerOwnerKind `json:"owner_kind"`
	Owner     string          `json:"owner,omitempty"`
}

// TakeoverScope is the requested_scope of an ApprovalHumanTakeover row: the agent's own words, shown
// to the person quoted and unedited. MaxTakeoverReason bounds it where it is raised.
type TakeoverScope struct {
	Reason string `json:"reason"`
}

// MaxTakeoverReason caps a takeover reason in bytes: a sentence or two for a person, not a payload.
const MaxTakeoverReason = 1000

// ApprovalDecision is what a human (or the sweeper, for a stale-PENDING expiry) is deciding,
// threaded as one value instead of growing DecideApproval's signature. ExpireStale leaves Scope at
// "" (never ScopeRun) — an expiry is a sweep nobody decided.
type ApprovalDecision struct {
	State     ApprovalState
	DecidedBy string
	Reason    string
	Scope     ApprovalScope // meaningful only for an egress_domain approval; others leave the zero value
	ExpiresAt *time.Time
	Policy    *ApprovalPolicyMatch // the approval rule that decided, nil for a person or the admin token
	// Basis is how the decider decides under a unit's deciders rule: owner, unit_admin:<unit>, group:<name>,
	// security, policy or admin_token. Rule is that rule. Both are empty when no rule governs the request, so
	// the decision is recorded as it is without deciders.
	Basis string
	Rule  *DeciderRuleRef
	// DecidersUnreadable: the unit deciders, the unit tree or the run could not be read, and a security caller
	// decided under the narrowest rule. Basis and Rule are then empty.
	DecidersUnreadable bool
}

// DeciderRuleRef names the unit deciders rule a decision was made under: the unit that holds it and the kind.
type DeciderRuleRef struct {
	Unit uuid.UUID `json:"unit"`
	Kind string    `json:"kind"`
}

// AuditEvent is one append-only audit record. Every credential mint/revoke, approval decision,
// policy change, egress decision, and lifecycle change emits one, carrying the delegation chain
// (human sub + agent run). credential.*/identity.*/approval.*/policy.*/egress.*/run.*/recording.*
// are control-plane and agent self-report events; kernel.* is the eBPF/Tetragon ground-truth
// stream, emitted ONLY by the host-scoped sensor via POST /api/v1/internal/groundtruth, which
// FORCES actor_type=system+actor="wardyn-tetragon-ingest" and rejects any action without the
// "kernel." prefix. kernel.* Data carries stream/subtype/cgroup_id/container_id, a kind-specific
// argv/dst/path, loader (the documented mmap execve-hook bypass surface, flagged not blocked), and
// correlation ("mapped"|"unmapped" — unmapped => run_id NULL, never silently dropped). Outcome
// stays within "success"|"failure"|"denied": kernel events use failure for an escape/coverage-gap
// signal and never denied — a detection stream, it does not block. See internal/groundtruth.
type AuditEvent struct {
	ID        uuid.UUID       `json:"id"`
	Time      time.Time       `json:"time"`
	RunID     *uuid.UUID      `json:"run_id,omitempty"`
	ActorType ActorType       `json:"actor_type"`
	Actor     string          `json:"actor"`  // human sub, agent SPIFFE ID, or component name
	Action    string          `json:"action"` // dotted verb, e.g. "credential.mint", "egress.deny", "kernel.process.exec"
	Target    string          `json:"target,omitempty"`
	Outcome   string          `json:"outcome"` // "success" | "failure" | "denied"
	SourceIP  string          `json:"source_ip,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`

	// DeviceID names the enrolled device that forwarded this row; derived on read, never taken from a caller.
	DeviceID *uuid.UUID `json:"device_id,omitempty"`

	// PrevHash/RowHash form the tamper-evidence chain: RowHash = SHA-256(PrevHash || canonical serialization
	// of the fields above), computed BY POSTGRES in a BEFORE INSERT trigger, never by the caller; sinks use
	// the head hash to detect truncation. Verified via GET /api/v1/audit/chain/verify.
	PrevHash string `json:"prev_hash,omitempty"`
	RowHash  string `json:"row_hash,omitempty"`
}

// SSHPublicKey is a human's registered public key for the SSH gateway, distinct from GrantSpec's
// ssh_key grant (a private key for git-over-SSH, held by the run's proxy — see GrantSSHKey). This is the gateway's
// trust root: it authenticates an incoming connection ONLY against rows here, then authorizes
// owner-or-admin. Fingerprint is computed server-side from the parsed key, never client-supplied.
// Role is the registering session's own role, stamped at registration and refreshed on every OIDC
// login — a BOUNDED-STALE stamp, not a live check: a demoted admin's key keeps its override until
// RoleCheckedAt exceeds WARDYN_SSH_ROLE_TTL, or re-registration; nil RoleCheckedAt reads as
// infinitely stale. Capped marks a key registered while an admin's session was in the user view:
// Role stays user through every re-stamp, and the admin override is never granted.
type SSHPublicKey struct {
	Fingerprint   string     `json:"fingerprint"`
	Principal     string     `json:"principal"`
	Name          string     `json:"name"`
	PublicKey     string     `json:"public_key"` // authorized_keys line; never a secret
	Role          string     `json:"role"`
	RoleCheckedAt *time.Time `json:"role_checked_at,omitempty"`
	Capped        bool       `json:"capped"`
	CreatedAt     time.Time  `json:"created_at"`
	// RevSeq is the revocation sequence read when the key was registered; migration 0176 gave the keys
	// that existed their order once. 0 only for a key written by a replica that predates it, which a
	// revocation cutoff orders on CreatedAt. Never on the wire.
	RevSeq int64 `json:"-"`
}

// APIToken is a per-user, long-lived bearer credential a human mints for scripts/CI, replacing
// shared use of the deployment-wide admin token; grants/RBAC/ownership bind to the owning human.
// Email/Role/Groups are a snapshot of the creating session (a bearer token carries no ID token to
// re-derive them from) — same bounded-stale ceiling as SSHPublicKey.Role: a demotion doesn't reach
// an outstanding token; revoke it. Groups distinguishes nil ("snapshot unavailable") from empty
// ("IdP sent no usable groups"); UserType change on the People page revokes tokens rather than
// re-stamping them. Token carries the plaintext credential, populated only on the create response
// — never stored, listed or logged. GroupsTruncated is THREE-VALUED: true = cut off by the cookie
// byte cap at mint; false = complete; nil = unknown (pre-dates this bit) and reads as TRUNCATED
// (fail closed) — nil-as-false would let a holder silently shed a group-assigned governance profile.
type APIToken struct {
	ID              uuid.UUID  `json:"id"`
	Principal       string     `json:"principal"`
	Email           string     `json:"email,omitempty"`
	Role            string     `json:"role"`
	UserType        string     `json:"user_type"`
	Groups          []string   `json:"groups,omitempty"`
	GroupsTruncated *bool      `json:"groups_truncated,omitempty"`
	Name            string     `json:"name"`
	CreatedAt       time.Time  `json:"created_at"`
	LastUsedAt      *time.Time `json:"last_used_at,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"` // nil = never expires; an expired token authenticates nothing
	MintedBy        string     `json:"minted_by,omitempty"`  // admin who minted this for its owner; empty when the owner minted it
	// Disposition is where an admin-minted token stands, derived at read (#1508); empty on any other token.
	Disposition TokenDisposition `json:"disposition,omitempty"`
	// ServiceIdentity names the service identity an admin linked this token to, set with Disposition on
	// a token that has a move row (#1508); empty on any other token.
	ServiceIdentity string `json:"service_identity,omitempty"`
	// OwnerRefused marks a live token in the admin-minted inventory that apiTokenAuth refuses for its
	// owner: a reserved principal, a deactivated or purged owner, a revocation cutoff on its owner after it
	// was made, or a role stamp older than WARDYN_ROLE_STAMP_TTL. False on any other row.
	OwnerRefused bool `json:"owner_refused,omitempty"`
	// Inbound marks a token of APITokenKindInbound: it calls the inbound ports that name its principal as a
	// caller, through the app gateway, and authenticates nothing on the API. Read from Kind.
	Inbound bool   `json:"inbound,omitempty"`
	Token   string `json:"token,omitempty"` // plaintext, create response ONLY
	// IdentityStampedAt is when Role and Groups were last stamped: at mint, then at each sign-in of
	// the owner. Nil reads as stale under WARDYN_ROLE_STAMP_TTL. Never on the wire.
	IdentityStampedAt *time.Time `json:"-"`
	// RevSeq is the revocation sequence read when the token was minted; migration 0176 gave the tokens
	// that existed their order once. 0 only for a token written by a replica that predates it, which a
	// revocation cutoff orders on CreatedAt. Never on the wire.
	RevSeq int64 `json:"-"`
	// Kind is APITokenKindAPI for a personal token, APITokenKindInbound for an inbound one, or a CLI kind
	// (cli_sign_in.go). Never on the wire (Inbound says the one kind a list needs): the name says which
	// computer a CLI token belongs to.
	Kind string `json:"-"`
	// CLISessionID is the CLI session a CLI token belongs to; the token stops authenticating when the
	// session ends. Nil on a personal token. Never on the wire.
	CLISessionID *uuid.UUID `json:"-"`
}

// Person is an identity an admin created or confirmed before its first sign-in, keyed by the
// identity provider's subject — or, on Entra ID, by Issuer, TenantID and ObjectID, all three set
// or none (#1195).
type Person struct {
	Principal       string     `json:"principal"`
	Email           string     `json:"email,omitempty"`
	Issuer          string     `json:"issuer,omitempty"`
	TenantID        string     `json:"tenant_id,omitempty"`
	ObjectID        string     `json:"object_id,omitempty"`
	CreatedBy       string     `json:"created_by"`
	CreatedAt       time.Time  `json:"created_at"`
	FirstSignedInAt *time.Time `json:"first_signed_in_at,omitempty"`
}

// PersonSummary is one row of GET /people: a person this deployment knows, with the counts behind
// the leaver actions. ActiveSessions is 0 or 1: sessions are stateless cookies, so it says whether
// the last sign-in could still hold a live one, not how many cookies are out. Role is the role the
// person's email and last verified groups derive: "denied" when sign-in would refuse them, "unknown"
// when that sign-in's groups were truncated, and empty when sign-in is not SSO.
type PersonSummary struct {
	Principal       string     `json:"principal"`
	Email           string     `json:"email,omitempty"`
	IssuerKind      string     `json:"issuer_kind"`
	PreCreated      bool       `json:"pre_created"`
	FirstSignedInAt *time.Time `json:"first_signed_in_at,omitempty"`
	LastSignedInAt  *time.Time `json:"last_signed_in_at,omitempty"`
	DeactivatedAt   *time.Time `json:"deactivated_at,omitempty"`
	Role            string     `json:"role,omitempty"`
	ActiveSessions  int        `json:"active_sessions"`
	APITokens       int        `json:"api_tokens"`
	SSHKeys         int        `json:"ssh_keys"`
	Credentials     int        `json:"credentials"`
	ActiveRuns      int        `json:"active_runs"`
	// Issuer and InternalAddress are set for a portal person only: the issuer the person's portal
	// registered, and the internal address its binding fetches keys from ("" when the issuer's own
	// address is used).
	Issuer          string `json:"issuer,omitempty"`
	InternalAddress string `json:"internal_address,omitempty"`
}

// PersonList is one page of GET /people. NextCursor is empty on the last page.
type PersonList struct {
	People     []PersonSummary `json:"people"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// RecordingMaxParts bounds how many parts one run's session recording may be
// stored as (RL-12: wardyn-rec uploads a long run's cast every 24 h, or as soon
// as half the 64 MiB per-upload cap is waiting). It exists for the reason that
// cap does: a hostile sandbox must not grow its stored recording without bound,
// and the Recordings list reads every part of a run.
//
// No existing limit bounds the honest part count: a governance profile may let
// a run have no end, and the deployment's ephemeral disk ceiling is optional.
// So this is a named ceiling, sized so an honest run does not reach it: 2048
// parts is more than five and a half years of 24 h parts, or 64 GiB of
// terminal output in 32 MiB parts, and bounds one run's store at 2048 uploads
// of at most 64 MiB (128 GiB) and a replay or list render at 2048 reads. The
// control plane refuses a higher part (413), and the proxy never forwards one.
const RecordingMaxParts = 2048

// RunLocalFolder is a run's folder on the person's computer, which reaches a remote sandbox by
// `wardyn sync` or through their runner. Name is how that computer names it (its base name), for the messages that
// refer to it; RemoteDir is where in the sandbox it lands. A run that has one does not start its
// agent until the first sync of that folder into RemoteDir has completed.
//
// RunnerID, when set, names the person's own folder-only runner that holds the folder at Path, an
// absolute path on that computer: Wardyn then seeds the folder through that runner itself, with no
// `wardyn sync` (run_computer_folder.go). Direction is ComputerFolderBoth (the sandbox's changes come
// back when the run ends) or ComputerFolderIn (a copy in only).
type RunLocalFolder struct {
	Name      string     `json:"name"`
	RemoteDir string     `json:"remote_dir,omitempty"`
	RunnerID  *uuid.UUID `json:"runner_id,omitempty"`
	Path      string     `json:"path,omitempty"`
	Direction string     `json:"direction,omitempty"`
}

// RunLocalFolder.Direction values.
const (
	ComputerFolderBoth = "both"
	ComputerFolderIn   = "in"
)

// RunLocalFolderStatus is what Wardyn knows of the passes a runner made for a run's computer folder
// (0198): the first sync in, and the one that brought the sandbox's changes back. Both are nil until
// that pass ends.
type RunLocalFolderStatus struct {
	Seed *FolderPassRecord `json:"seed,omitempty"`
	Back *FolderPassRecord `json:"back,omitempty"`
	// Resume is set while a pass back that was cut short keeps the run's sandbox for a later
	// sweep to resume it.
	Resume *FolderResume `json:"resume,omitempty"`
	// Gen is the record's generation: a pass back's owner moves it on before its pass and writes the
	// record only at the generation it moved it to, so a stale owner's write cannot land. Absent is 0.
	Gen int `json:"gen,omitempty"`
	// Settled is the latest generation whose pass the runner answered for, or that sent nothing.
	Settled int `json:"settled,omitempty"`
	// GenAt is when the record was moved to Gen, so when that generation's pass was sent at the
	// earliest. Absent (a record from before it) is not taken as long ago: the first pass back that
	// finds it absent stamps it, and the wait for an unanswered pass runs from there.
	GenAt time.Time `json:"gen_at,omitzero"`
}

// FolderResume is a pass back kept for a resume: Stalled counts the cut passes in a row that
// saved nothing, and Unsynced is the sandbox's changed files the latest pass that counted them
// had not brought back.
type FolderResume struct {
	Stalled  int `json:"stalled"`
	Unsynced int `json:"unsynced,omitempty"`
	// Counted is set when Unsynced came from a runner's counting cut: a count of zero that is not
	// set is a count nobody made. Paths names those files (at most 50, as the runner sent them);
	// a count with no names keeps its count and has no list.
	Counted bool     `json:"counted,omitempty"`
	Paths   []string `json:"paths,omitempty"`
}

// FolderPassRecord is one pass as the runner counted it. Error is set when it did not complete.
type FolderPassRecord struct {
	At      time.Time       `json:"at"`
	Files   int             `json:"files"`
	Bytes   int64           `json:"bytes"`
	Refused []FolderRefusal `json:"refused"`
	Error   string          `json:"error,omitempty"`
	// GivenUpAt is when the sandbox's keep ended with changes not yet back: the record is final from
	// then, and no pass runs again. GivenUpCount is the count of those changes, nil when nobody
	// counted them; GivenUpPaths names up to 50 of them and GivenUpPathsMore says how many more the
	// count has. GivenUpAudited is set once the run.folder.transfer given_up row was written.
	GivenUpAt        *time.Time `json:"given_up_at,omitempty"`
	GivenUpCount     *int       `json:"given_up_count,omitempty"`
	GivenUpPaths     []string   `json:"given_up_paths,omitempty"`
	GivenUpPathsMore int        `json:"given_up_paths_more,omitempty"`
	GivenUpAudited   bool       `json:"given_up_audited,omitempty"`
}

// FolderRefusal is one path a pass refused and why.
type FolderRefusal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}
