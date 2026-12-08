// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Governance profiles (migration 0052): the wire + store types for an
// ASSIGNABLE ceiling and the row that binds one to a subject.
//
// Named `governance*` throughout since "profile" already means two other
// things in this tree (Recording-Mode synthesis, workspace scan profile),
// and grep ambiguity here is a containment-bug risk.
package types

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
)

// GovernanceLimits carries the autonomy switches that BOUND A REQUEST rather
// than a policy (RunPolicySpec bounds what a sandbox may reach once
// running, enforced by the proxy). These refuse a run SHAPE before it
// exists, or (DenyUserDrive) leave state behind:
//
//   - DenyTaskModeExec: task_mode=exec has no agent and no toolgate, so no
//     tool_rules ceiling binds it.
//   - DenyInteractive: an interactive run refuses tool_approvals=hold by
//     design, so tool_rules can't express "supervised" there either.
//   - DenyUIApps: a UI app is relay access into the sandbox that no
//     tool_rules ceiling sees.
//   - DenyBackgroundDesktopWatch: a screen can show what a background run keeps
//     out of its logs, and no tool_rules ceiling sees a viewer.
//   - DenyUserDrive: a drive OUTLIVES the run, so no tool_rules ceiling
//     describes the escape — the storage itself is the escape.
//   - DenyPlacements: a placement the people under this profile may not run on;
//     a deny list, so absent means permitted.
//   - AllowedMacOSBases: the macOS bases they may pick; an allow list, so
//     absent means any base a Mac offers.
//   - RequiredImageSigners: the image signers that must also vouch for their images; a requirement, so
//     more names is tighter.
//   - AllowedModels: the hosted models their runs may ask for; an allow list,
//     so absent means no limit. The run's proxy holds every model request to it.
//   - MaxRunModelTokens/MaxRunModelRequestsPerMinute are a BUDGET, not a door or a clamp: the run's
//     proxy refuses model calls past them. 0 is unlimited.
//   - MaxConcurrentRuns is a QUOTA, not a door: 422 with no authz.denied,
//     not 403.
//   - MaxCPUMillis/MaxMemoryMiB/MaxEphemeralDiskMiB/MaxDriveSizeMiB are neither: they CLAMP — capped
//     and told so, never refused (disk_mib is policy-authored, so refusing
//     would break every stored policy the day a limit is first written).
//
// A CLOSED struct with `omitempty` on every field, not a map: small,
// complete, validated by the Go type itself, no DB CHECK needed. Every zero
// value means "unrestricted" except LocalSelfDefinedComponents and AllowChildRuns (default deny), so an omitted limits object behaves exactly
// as before this struct existed.
type GovernanceLimits struct {
	// LocalSelfDefinedComponents permits a local run to carry a component its launcher defined.
	// Omitted or false refuses it; runner-reported confinement is not platform attestation.
	LocalSelfDefinedComponents bool `json:"local_self_defined_components,omitempty"`
	// DenyTaskModeExec refuses task_mode=exec, an interactive run's shell startup command and extra containers
	// (CreateRunRequest.Containers) for a member under this profile, and a command sent through POST /runs/{id}/exec
	// into a background run launched under it.
	DenyTaskModeExec bool `json:"deny_task_mode_exec,omitempty"`
	// DenyInteractive refuses an interactive run under this profile.
	// Evaluated against POST-COERCION interactivity, since omitting the
	// task coerces to interactive later — a raw "did the caller ask" check
	// would be evaded by leaving the field out. It also refuses the terminal
	// attach and SSH into a run created under this profile, since a task or
	// exec run still has a sandbox to open a shell in (#1392).
	DenyInteractive bool `json:"deny_interactive,omitempty"`
	// DenyUIApps strips ui_apps from a run under this profile at create, and
	// the UI gateway refuses a session into a run created under it. A limit
	// rather than an empty ceiling ui_apps, which stays "no opinion" so
	// existing profiles keep their behaviour (#1391).
	DenyUIApps bool `json:"deny_ui_apps,omitempty"`
	// DenyBackgroundDesktopWatch refuses watching the desktop of a background macOS run created
	// under this profile, view only. A DOOR with no zero-value opinion: absent means allowed (the
	// watch is on by default), and the site switch (SiteMacOSVM.AllowBackgroundWatch) can turn it
	// off for everyone. It adds to DenyInteractive and DenyUIApps, which close the desktop too.
	DenyBackgroundDesktopWatch bool `json:"deny_background_desktop_watch,omitempty"`
	// MaxConcurrentRuns caps how many NON-TERMINAL runs a member under this
	// profile may hold at once. 0 is unlimited.
	MaxConcurrentRuns int `json:"max_concurrent_runs,omitempty"`
	// DenyUserDrive refuses a USER DRIVE mount under this profile, whatever
	// an admin allocated. A DOOR, NOT A QUOTA: a drive outlives the run, so
	// "may this principal persist anything at all" is the question (403 +
	// authz.denied), not "how big".
	DenyUserDrive bool `json:"deny_user_drive,omitempty"`
	// DenyMemberDrives refuses CREATING a member drive under this profile, on top of
	// storage.user_drive.member_create (the org switch). A DOOR with no zero-value
	// opinion: false inherits the switch, so an unset profile changes nothing. DenyUserDrive
	// also blocks creation (a person who may mount no drive may not make one); this door
	// narrows only the creating. Operators are exempt from both doors.
	DenyMemberDrives bool `json:"deny_member_drives,omitempty"`
	// DenyKeptMachines refuses keeping a machine under this profile, on top of the site switch
	// for kept machines. A DOOR with no zero-value opinion: false inherits the switch, so an
	// unset profile changes nothing. Deny wins in composition.
	DenyKeptMachines bool `json:"deny_kept_machines,omitempty"`
	// DenyScheduledRuns refuses a start time (start_at) on a run launched under this profile, and
	// ends a run already booked when its start comes, on top of the deployment's switch for
	// scheduled runs (WARDYN_SCHEDULED_RUNS), which stays the master: off there refuses everyone.
	// A DOOR with no zero-value opinion: false inherits the switch, so an unset profile changes
	// nothing and no existing install refuses more on upgrade. Deny wins in composition, so a
	// child unit can never re-open what a parent closed. Operators are exempt.
	DenyScheduledRuns bool `json:"deny_scheduled_runs,omitempty"`
	// DenyComponents lists stored components, by id, that a run under this profile may not attach
	// (403 component_denied, at create and again when a queued run starts). DenyModelProviders lists
	// model providers, by uid, that such a run may not use. Both are DENY LISTS and a hard wall, so
	// operators are not exempt. Empty means nothing is denied, so an upgrade changes no run and an
	// unset profile refuses nothing. Deny wins in composition: a child unit's list is the union of its
	// parents' and its own, and removing an id is a widening an update holds for a second human.
	// Inline and built-in components carry no id and are never named here; local_self_defined_components
	// governs the inline ones.
	DenyComponents     []string `json:"deny_components,omitempty"`
	DenyModelProviders []string `json:"deny_model_providers,omitempty"`
	// DenyPlacements refuses a run whose resolved placement is listed (403 placement_denied +
	// authz.denied). A DENY LIST: absent means every placement is permitted, including for a
	// member with no assigned profile. Values are `remote` and `local`; a profile denying both is
	// refused at write, since the people it binds could run nothing.
	DenyPlacements []Placement `json:"deny_placements,omitempty"`
	// AllowedMacOSBases are the macOS bases (MacOSStandardBase, or a Mac's other bases' names) a macOS VM
	// run under this profile may name in macos_base (MacOSBaseAllowed). An ALLOW LIST whose empty value
	// allows any base a Mac offers; a run naming another is refused 403 placement_denied. Operators are
	// exempt, as from DenyPlacements.
	AllowedMacOSBases []string `json:"allowed_macos_bases,omitempty"`
	// AllowedModels are the models a run under this profile may ask a hosted model provider for,
	// written exactly as the provider names them (ValidAllowedModels). An ALLOW LIST whose empty value
	// is no limit: there is no deny-all value. A set list is handed to the run's proxy at dispatch,
	// which refuses a request for any other model; local models keep their own lists. Operators are
	// exempt, as from every limit.
	AllowedModels []string `json:"allowed_models,omitempty"`
	// RequiredImageSigners are site image-admission signers (SiteImageAdmission.Signers, or the built-in
	// wardyn-release) that must also vouch for a member's image under this profile, whatever the site's own
	// coverage says. A REQUIREMENT, so more names is tighter: composition unions the lists and Leq asks for a
	// superset. Empty requires nothing extra. Under site mode off or audit the named signers are enforced
	// for this profile's members: a profile can opt its people into enforcement, never out. It names
	// signers only, never keys or identities, so a profile cannot add trust. Operators are exempt, as from
	// every limit. Off by default: an empty list changes nothing.
	RequiredImageSigners []string `json:"required_image_signers,omitempty"`
	// MaxCPUMillis and MaxMemoryMiB cap the sandbox's CPU (millicores) and memory a run under this
	// profile may be given, whatever its ceiling's own resources or a member's request say. 0 is
	// unlimited. A CLAMP, NOT A DOOR, like MaxEphemeralDiskMiB. Folded into composer.Clamp at
	// create and preflight and re-applied at dispatch; assigned members only, operators exempt.
	MaxCPUMillis int `json:"max_cpu_millis,omitempty"`
	MaxMemoryMiB int `json:"max_memory_mib,omitempty"`
	// MaxEphemeralDiskMiB caps the EPHEMERAL scratch (the writable layer when no drive is
	// mounted) a run under this profile may be given. 0 is unlimited. A CLAMP, NOT A DOOR: no
	// authz.denied at the bound. Enforced at dispatch only (runs_dispatch.go), folded with the
	// deployment's own storage.ephemeral.max_disk_mib; assigned members only, operators exempt.
	// Whether it actually binds depends on the substrate (Docker's overlay2 doesn't enforce
	// size at all) — render through StorageEnforcement, never claim a cap the substrate doesn't keep.
	MaxEphemeralDiskMiB int `json:"max_ephemeral_disk_mib,omitempty"`
	// MaxDriveSizeMiB caps how large a USER DRIVE may be under this profile. 0 is unlimited —
	// DenyUserDrive's twin ("may persist" vs "how much"). PER PRINCIPAL: a drive is one tree
	// belonging to one subject; a team-shared drive's ceiling is not the sum of its members'
	// and can't be derived from one, so sharing (0.8) adds a scope axis instead. Clamped in
	// newResolvedDrive, the one place holding both facts — never at grant write, where the
	// subject is claims-resolved and unreadable from the row. Folds with
	// storage.user_drive.max_size_mib in one min(), so launch, /me and preview can't disagree.
	MaxDriveSizeMiB int `json:"max_drive_size_mib,omitempty"`
	// MaxRunModelTokens is the tokens one run may spend across all its model calls, and
	// MaxRunModelRequestsPerMinute is how many model calls one run may make per minute. 0 is
	// unlimited. A budget, not a door or a clamp: the run's proxy refuses model calls past it.
	MaxRunModelTokens            int `json:"max_run_model_tokens,omitempty"`
	MaxRunModelRequestsPerMinute int `json:"max_run_model_requests_per_minute,omitempty"`
	// AllowChildRuns lets an agent in a run start child runs under it (default deny, like LocalSelfDefinedComponents).
	AllowChildRuns bool `json:"allow_child_runs,omitempty"`
	// AutonomyRubric maps a run's posture to a permitted AutonomyLevel
	// (0.8, #77). A POINTER so an unset rubric doesn't put
	// `"autonomy_rubric":{}` on every profile's wire body. Nil means "no
	// rubric" (resolveRunAutonomy, #97, treats it like no assigned profile).
	AutonomyRubric *AutonomyRubric `json:"autonomy_rubric,omitempty"`
	// ConfinementFloors raises a run's minimum confinement class by what the run does (ConfinementFloors). A
	// POINTER for the same reason as AutonomyRubric; nil raises nothing. It binds the members a profile governs,
	// as every limit here does, at create, Review and the policy preview.
	ConfinementFloors *ConfinementFloors `json:"confinement_floors,omitempty"`
	// RunLimits is embedded, so its seven fields sit flat on the limits wire
	// object beside the ones above — the same field set a run captures at
	// create (AgentRun.RunLimits).
	RunLimits
}

// RunLimits bound how long a run lives and how long it waits for a decision
// (long-holds design rev 4, §2.2). Zero values keep today's behaviour: no
// end, the deployment's approval expiry as the wait, no idle pause.
//
// They bind every run under a profile, including a security admin's; only a
// super admin's run skips them (effectiveCeiling resolves no profile for an
// operator).
type RunLimits struct {
	// MaxEndAheadSec: furthest ahead of NOW a run's end may be set (0 = no limit).
	// Extending within it never needs UserChangesLimits — extending is the lease.
	MaxEndAheadSec int `json:"max_end_ahead_sec,omitempty"`
	// DefaultEndSec is a new run's end, from create; 0 means MaxEndAheadSec, and
	// a run has no end when both are 0.
	DefaultEndSec int `json:"default_end_sec,omitempty"`
	// AllowNoEnd offers "No end" to a user who may change limits.
	AllowNoEnd bool `json:"allow_no_end,omitempty"`
	// MaxWaitSec/DefaultWaitSec: longest and default wait for a decision; 0 =
	// the deployment's approval expiry, which also caps both.
	MaxWaitSec     int `json:"max_wait_sec,omitempty"`
	DefaultWaitSec int `json:"default_wait_sec,omitempty"`
	// UserChangesLimits is the one gate: the user may shorten the end, set No
	// end, or change the wait.
	UserChangesLimits bool `json:"user_changes_limits,omitempty"`
	// PauseIdleAfterSec pauses an unused run after this long (0 pauses only
	// runs waiting for a decision).
	PauseIdleAfterSec int `json:"pause_idle_after_sec,omitempty"`
}

// AutonomyLevel is one rung on the autonomy ladder a governance profile's
// AutonomyRubric caps against, L0 (most supervised) through L3 (least). The
// codes stay internal — the console renders plain labels, like
// ConfinementClass's CC1/CC2/CC3 (0.8 #77):
//
//   - L0 "attended": interactive only, supervised seeding.
//   - L1 "gated": adds non-interactive runs, but tool approvals derive to hold.
//   - L2 "unattended": adds auto-approval and seeded auto tools.
//   - L3: adds task_mode=exec, the door around every other gate — the top rung.
type AutonomyLevel string

const (
	AutonomyL0 AutonomyLevel = "L0"
	AutonomyL1 AutonomyLevel = "L1"
	AutonomyL2 AutonomyLevel = "L2"
	AutonomyL3 AutonomyLevel = "L3"
)

// Valid reports whether l is one of the four defined rungs. Unlike
// ConfinementClass (whose every Rank() caller already tolerates rank 0),
// AutonomyRubric needs this gate: an author-facing field, so a typo must 400
// rather than silently rank as "below L0".
func (l AutonomyLevel) Valid() bool {
	switch l {
	case AutonomyL0, AutonomyL1, AutonomyL2, AutonomyL3:
		return true
	}
	return false
}

// Rank orders AutonomyLevel weakest (most supervised) -> strongest (least),
// mirroring ConfinementClass.Rank(): resolving a rubric folds several
// applicable caps to their MINIMUM level (#97), and Rank is what "minimum"
// compares on. An unrecognised value ranks below L0 so it never wins a min()
// against a real level.
func (l AutonomyLevel) Rank() int {
	switch l {
	case AutonomyL0:
		return 0
	case AutonomyL1:
		return 1
	case AutonomyL2:
		return 2
	case AutonomyL3:
		return 3
	default:
		return -1
	}
}

// AutonomyRubric maps a run's posture to a permitted AutonomyLevel: three
// egress postures, three secret postures, three confinement classes, each
// unset (caps nothing) or one of the four levels. A run resolves to the
// MINIMUM over every field whose posture applies
// (internal/composer/autonomy.go, #97); an all-unset rubric caps nothing,
// like a nil rubric.
//
// It also carries one boolean, AgentGuardrailLocks, that caps no level: it selects the locked L2
// managed-settings document and is not part of the nine-field fold.
//
// A closed struct with `omitempty` on every field, not a map — same
// doctrine as GovernanceLimits: small, complete, validated by the Go type
// (Validate), no DB CHECK needed.
type AutonomyRubric struct {
	// EgressOpen caps the level when egress is OPEN: allow-all, or any allowlisted host beyond baseline.
	EgressOpen AutonomyLevel `json:"egress_open,omitempty"`
	// EgressReviewed caps the level when egress is REVIEWED: first-use approval raises approvals, nothing wide open.
	EgressReviewed AutonomyLevel `json:"egress_reviewed,omitempty"`
	// EgressSealed caps the level when egress is SEALED: neither of the above.
	EgressSealed AutonomyLevel `json:"egress_sealed,omitempty"`
	// SecretsPowerful caps the level when the run holds a POWERFUL secret: a write-capable grant, an
	// api_key to a non-baseline host, or a git_pat/ssh_key/env_secret grant.
	SecretsPowerful AutonomyLevel `json:"secrets_powerful,omitempty"`
	// SecretsBaseline caps the level when the run holds any grant, none of them powerful.
	SecretsBaseline AutonomyLevel `json:"secrets_baseline,omitempty"`
	// SecretsNone caps the level when the run holds no grant at all.
	SecretsNone AutonomyLevel `json:"secrets_none,omitempty"`
	// ConfinementCC1/CC2/CC3 cap the level by the run's ENFORCED confinement
	// class (an empty enforced class reads as CC1 — see AutonomyPosture).
	ConfinementCC1 AutonomyLevel `json:"confinement_cc1,omitempty"`
	ConfinementCC2 AutonomyLevel `json:"confinement_cc2,omitempty"`
	ConfinementCC3 AutonomyLevel `json:"confinement_cc3,omitempty"`
	// AgentGuardrailLocks selects the locked L2 managed-settings document for a run that resolves to L2:
	// repository hooks and permission rules cannot override the agent-side guardrails. It caps no level
	// and changes nothing at any other rung.
	AgentGuardrailLocks bool `json:"agent_guardrail_locks,omitempty"`
	// SelfDefinedComponent caps the level for a run that carries a component its launcher defined.
	// It composes with the deployment's own cap (components.autonomy_cap) as a minimum, so a unit
	// can tighten below that cap and never loosen it. It is named apart from the deployment cap's
	// custom_component cause so bound_by says which one decided. Empty caps nothing, so a rubric
	// that leaves it unset changes no run.
	SelfDefinedComponent AutonomyLevel `json:"self_defined_component,omitempty"`
}

// Validate reports the first field carrying an undefined AutonomyLevel,
// naming it — governanceLimitsRefusal prefixes the field name onto its 400
// so an admin knows which of the ten to fix. An empty field is always
// valid: unset caps nothing.
func (a AutonomyRubric) Validate() error {
	for _, f := range []struct {
		field string
		level AutonomyLevel
	}{
		{"egress_open", a.EgressOpen},
		{"egress_reviewed", a.EgressReviewed},
		{"egress_sealed", a.EgressSealed},
		{"secrets_powerful", a.SecretsPowerful},
		{"secrets_baseline", a.SecretsBaseline},
		{"secrets_none", a.SecretsNone},
		{"confinement_cc1", a.ConfinementCC1},
		{"confinement_cc2", a.ConfinementCC2},
		{"confinement_cc3", a.ConfinementCC3},
		{"self_defined_component", a.SelfDefinedComponent},
	} {
		if f.level != "" && !f.level.Valid() {
			return fmt.Errorf("%s: %q is not a valid autonomy level", f.field, f.level)
		}
	}
	return nil
}

// AutonomyEgressPosture is one of the three egress states an AutonomyRubric
// caps against (internal/composer/autonomy.go's posture arithmetic, #97).
type AutonomyEgressPosture string

const (
	AutonomyEgressOpen     AutonomyEgressPosture = "open"
	AutonomyEgressReviewed AutonomyEgressPosture = "reviewed"
	AutonomyEgressSealed   AutonomyEgressPosture = "sealed"
)

// AutonomySecretsPosture is one of the three secret-power states an
// AutonomyRubric caps against.
type AutonomySecretsPosture string

const (
	AutonomySecretsPowerful AutonomySecretsPosture = "powerful"
	AutonomySecretsBaseline AutonomySecretsPosture = "baseline"
	AutonomySecretsNone     AutonomySecretsPosture = "none"
)

// AutonomyPosture is a run's three-axis shape — egress reach, secret power,
// enforced confinement class — the input resolveRunAutonomy (#97) folds
// against a profile's AutonomyRubric. Computed, never stored on its own; it
// travels inside AutonomyResolution.
type AutonomyPosture struct {
	Egress      AutonomyEgressPosture  `json:"egress"`
	Secrets     AutonomySecretsPosture `json:"secrets"`
	Confinement ConfinementClass       `json:"confinement"`
	// CustomComponent is set when the run carries a component its launcher defined; it selects the
	// rubric's self_defined_component field. Omitted when false, so a run without one records the
	// posture it always did.
	CustomComponent bool `json:"custom_component,omitempty"`
}

// AutonomyResolution is what resolveRunAutonomy (#97) decides for one run: the level, the
// posture that produced it, and every rubric field that bound the result — provenance for the
// create audit row, the frozen AgentRun.AutonomyLevel, and the preflight response.
//
// BoundBy is a LIST, deliberately: the fold is a min() over three axes, so rows routinely TIE
// at the resolved level, and naming just one cause would leave an admin editing a row that
// can't move the level while other causes stay hidden — every tied cause is named, in the
// fixed field order internal/composer/autonomy.go folds in.
//
// Empty when nothing capped the level (no profile, no rubric, or an unset posture).
type AutonomyResolution struct {
	Level   AutonomyLevel   `json:"level"`
	Posture AutonomyPosture `json:"posture"`
	BoundBy []string        `json:"bound_by,omitempty"`
}

// GovernanceUnit is one named, assignable ceiling (the governance_units row of migrations 0052 and 0125).
//
// A STANDALONE profile (Overlay nil) is a full RunPolicySpec with replacement semantics: an
// assigned profile IS the principal's ceiling; with no assignment a principal falls through to
// Config.DefaultPolicy byte for byte. A COMPOSED profile (Overlay set) stores no raw Ceiling or
// Limits, only a base (ParentID; the Default unit stands for the deployment default) and an overlay that can
// only narrow it; the effective ceiling is composer.ApplyOverlay over the resolved base, computed
// whenever authority is read (internal/api/governance_compose.go is the only reader). composer.Clamp
// is NOT that meet (it drops workspace_mounts unconditionally, is order-dependent through
// llm_inspection and defaults unnamed tools to hold), so composition has its own function.
//
// Name is the UNIQUE human handle: what an admin assigns by, what the console lists, and the
// resolver's last ORDER BY tie-break.
type GovernanceUnit struct {
	ID        uuid.UUID        `json:"id"`
	Name      string           `json:"name"`
	Ceiling   RunPolicySpec    `json:"ceiling"`
	Limits    GovernanceLimits `json:"limits"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
	CreatedBy string           `json:"created_by,omitempty"`
	// Contact is who owns the profile and how to ask for a change; nil is none.
	// Validated on write and re-validated on every read (internal/policyref).
	// Never inherited from a base: disclosing a base's contact would disclose the base.
	Contact *policyref.Contact `json:"contact,omitempty"`
	// ContactSet is a write instruction, never stored or serialized: true makes an
	// upsert write Contact (nil clears it), false keeps the stored value.
	ContactSet bool `json:"-"`
	// ParentID is the profile this one composes on; nil with a non-nil Overlay means the
	// deployment default. Only a composed profile has one.
	ParentID *uuid.UUID `json:"parent_id,omitempty"`
	// Overlay marks the profile composed. A non-nil pointer to an empty overlay is valid: it is the
	// base unchanged.
	Overlay *CeilingOverlay `json:"overlay,omitempty"`
	// OverlayLimits narrows the base's limits. Only with an Overlay; nil is no narrowing.
	OverlayLimits *LimitsOverlay `json:"overlay_limits,omitempty"`
	// Kind is UnitKindUnit, or UnitKindDefault for the one Default unit, whose walls are the
	// deployment default (unit-tree migration). Mode is UnitModeOwnWalls or UnitModePassThrough (its
	// parent's walls exactly). Depth is the unit's place from the top, Default and every
	// parent-less unit being 1; the store keeps it, and a write never sets it.
	Kind  string `json:"kind,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Depth int    `json:"depth,omitempty"`
	// LockedKnobs are the knobs (overlay and limits JSON names, and desktop.<direction> for one desktop
	// direction) this unit fixes for every unit below it: no write to a unit below may change one, a
	// narrowing included.
	LockedKnobs []string `json:"locked_knobs,omitempty"`
	// DomainReasons is the written reason for each wildcard or shared-host entry of the unit's own allowlist
	// (ceiling.allowed_domains, or overlay.allowed_domains when composed), keyed by the entry as stored there
	// (internal/egressreason). An entry stored before reasons existed may have none.
	DomainReasons map[string]string `json:"domain_reasons,omitempty"`
	// ListStamps names the list source and revision each bound knob holds. It is read from the row and set only by
	// the store's stamp writes, never by a unit write, so it is not part of the JSON.
	ListStamps ListStamps `json:"-"`
}

// GovernanceUnitAdmin makes a person (a user subject: sub or email) or an IdP group the admin of one
// unit and every unit below it (migration governance_unit_admins). GrantedBy proposed the grant and
// ApprovedBy is the second human who approved it ("" when it applied directly).
type GovernanceUnitAdmin struct {
	ID          uuid.UUID             `json:"id"`
	UnitID      uuid.UUID             `json:"unit_id"`
	SubjectType CapabilitySubjectType `json:"subject_type"`
	Subject     string                `json:"subject"`
	GrantedBy   string                `json:"granted_by"`
	ApprovedBy  string                `json:"approved_by,omitempty"`
	CreatedAt   time.Time             `json:"created_at"`
}

// The unit kinds and modes (unit-tree migration).
const (
	UnitKindUnit        = "unit"
	UnitKindDefault     = "default"
	UnitModeOwnWalls    = "own_walls"
	UnitModePassThrough = "pass_through"
)

// Composed reports whether the profile is a base plus an overlay rather than a standalone ceiling.
func (p GovernanceUnit) Composed() bool { return p.Overlay != nil }

// GovernanceMembership binds one profile to one subject (migration 0052's governance_memberships row).
//
// SubjectType REUSES CapabilitySubjectType — the same vocabulary capability_grants is written
// against; a second enum for the same thing is the dual-matcher drift this codebase warns
// against elsewhere.
//
// Priority breaks ties WITHIN a tier (higher wins), the group tier's working lever since a
// member is often in several groups. Never crosses tiers: a user-tier row beats every
// group-tier row at any priority.
type GovernanceMembership struct {
	ID          uuid.UUID             `json:"id"`
	SubjectType CapabilitySubjectType `json:"subject_type"`
	Subject     string                `json:"subject"`
	UnitID      uuid.UUID             `json:"unit_id"`
	Priority    int                   `json:"priority"`
	CreatedAt   time.Time             `json:"created_at"`
	CreatedBy   string                `json:"created_by,omitempty"`
	// Home marks the context a run uses when the person holds several and names none.
	Home bool `json:"home,omitempty"`
	// Legacy marks a membership that existed before the tree (unit-tree migration): per person only the
	// precedence winner among legacy rows is a context; the rest are dormant for that person.
	Legacy bool `json:"legacy,omitempty"`
	// ExpiresAt is an elevation's end (governance_elevation.go): the membership counts until then and the sweep deletes it after. Nil is a permanent membership.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}
