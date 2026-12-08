/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Governance profiles (0.7) — the seven securityOps routes behind the
// Governance screen. Mirrors internal/api/governance.go; every route is under
// /api/v1 via wfetch.
//
// The wire types live HERE rather than in lib/types/ because this is a NEW
// domain with exactly one consumer (the Governance screen) — a second module
// holding four interfaces nothing else imports is a file to keep in sync for no
// reader. Move them to lib/types/governance.ts the day a second domain needs
// them.
import type {
  CapabilitySubjectType,
  ChangeImpact,
  ConfinementClass,
  GovernanceChange,
  PolicyContact,
  PushRulesSpec,
  ResourceLimits,
  RunPolicySpec,
} from "../types";
import type { PlacementValue } from "../types/new-run-contract";
import type { PolicyProvenance } from "../types/runs";
import type { Boundary, BoundaryChange } from "./boundary";
import type { ApprovalCounts, ApprovalCountsWrite } from "../types/approval-counts";
import type { GovernanceChangeApprover } from "../types/governance-change";
import type { GovernanceEnvelope } from "../types/governance-envelope";
import type { RestrictionLimits, RestrictionSpec, RestrictionView } from "./restrictions";
import type { GovernanceDeciders } from "./deciders";
import type { UnitEgressCandidate } from "./egress-candidate";
import { USER_TYPE_STANDARD } from "../types/user-types";
import { asJson, asNoContent, errEnvelope, errText, HttpError, throwIfPending, unwrapList, wfetch } from "./core";

// The pending changes as listChanges returns them: the rows, marked truncated when the server cut the list. A
// bare array (every existing caller and mock) reads as not cut.
export type GovernanceChangeList = GovernanceChange[] & { truncated?: boolean };

// types.GovernanceLimits. ALL are `omitempty` on the wire, so an unrestricted
// profile arrives with the keys absent — optional here for the same reason,
// and `!!limits.deny_x` is how every read is written.
export interface GovernanceLimits extends RunLimits {
  // Default deny; runner-reported confinement does not grant platform attestation.
  local_self_defined_components?: boolean;
  deny_task_mode_exec?: boolean;
  deny_interactive?: boolean;
  // types.GovernanceLimits.DenyUIApps (#1391). The editor has no row for it
  // yet; it rides the limits object it saves back unchanged.
  deny_ui_apps?: boolean;
  // types.GovernanceLimits.DenyBackgroundDesktopWatch: refuses watching a background macOS run's
  // desktop. Absent means allowed (the watch is on by default); the profile editor's row writes it.
  deny_background_desktop_watch?: boolean;
  // types.GovernanceLimits.DenyUserDrive (0.7 user drives) — the door the
  // profile editor's third LimitRow writes. A run under this profile mounts no
  // user drive even when one is allocated to the person; denyUserDrive's 403
  // is what enforces it, and this is only what the editor authors.
  deny_user_drive?: boolean;
  // types.GovernanceLimits.DenyMemberDrives — refuses creating a member drive
  // under this profile, on top of the org's storage.user_drive.member_create.
  // False/absent inherits the org switch. The limits editor has no row for it
  // yet and saves the stored value back unchanged; composing a profile moves it
  // into the overlay through LIMIT_FIELDS (profile-overlay.tsx).
  deny_member_drives?: boolean;
  // types.GovernanceLimits.DenyKeptMachines — refuses keeping or resuming a macOS VM machine under this profile, on top of
  // the site switch macos_vm.allow_kept_machines. False/absent inherits the switch.
  deny_kept_machines?: boolean;
  // types.GovernanceLimits.DenyScheduledRuns — refuses a start time (start_at) under this profile and ends a booked run at its
  // start, on top of the deployment switch WARDYN_SCHEDULED_RUNS. False/absent inherits the switch; deny wins in composition.
  deny_scheduled_runs?: boolean;
  // types.GovernanceLimits.DenyComponents / DenyModelProviders — stored component ids and model provider uids a run under this
  // profile may not attach or use (403 component_denied / model_provider_denied; a hard wall, operators included). Empty denies
  // none. Deny wins in composition: a child's list is the union, and removing an id is a widening an update holds.
  deny_components?: string[];
  deny_model_providers?: string[];
  // types.GovernanceLimits.DenyPlacements (0.9, #114) — the placements a run
  // under this profile may not take. A deny list: absent means every placement
  // is permitted. The server refuses a profile denying both.
  deny_placements?: PlacementValue[];
  // types.GovernanceLimits.AllowedMacOSBases (0.10) — the macOS bases a macOS VM
  // run under this profile may pick. An allow list: absent or empty allows any
  // base a Mac offers.
  allowed_macos_bases?: string[];
  // types.GovernanceLimits.AllowedModels — the hosted models a run under this
  // profile may ask for, written as the provider names them. An allow list:
  // absent or empty is no limit. There is no deny-all value, so the console
  // omits the key when the box is blank and never sends [].
  allowed_models?: string[];
  // types.GovernanceLimits.RequiredImageSigners — site image signers
  // (images.admission.signers, or wardyn-release) that must also vouch for a
  // member's image. A requirement: more names is tighter. Absent requires nothing extra.
  required_image_signers?: string[];
  // 0/absent is unlimited (R4/F032). The editor's LimitNumberRow writes this.
  max_concurrent_runs?: number;
  // types.GovernanceLimits.MaxCPUMillis / MaxMemoryMiB — the sandbox CPU and
  // memory ceilings. 0/absent is unlimited. A CLAMP, like the disk one below.
  max_cpu_millis?: number;
  max_memory_mib?: number;
  // types.GovernanceLimits.MaxEphemeralDiskMiB (0.7.2) — the ephemeral scratch
  // ceiling. 0/absent is unlimited. A CLAMP, not a refusal: a run asking for
  // more is capped at dispatch and warned, never 403'd.
  max_ephemeral_disk_mib?: number;
  // types.GovernanceLimits.MaxDriveSizeMiB (0.7.2) — the per-principal user
  // drive ceiling, folded with the deployment's own in one min(). 0/absent is
  // unlimited.
  max_drive_size_mib?: number;
  // types.GovernanceLimits.MaxRunModelTokens / MaxRunModelRequestsPerMinute — a per-run budget on model
  // calls, refused by the run's proxy past it. 0/absent is unlimited.
  max_run_model_tokens?: number;
  max_run_model_requests_per_minute?: number;
  allow_child_runs?: boolean;
  // types.GovernanceLimits.AutonomyRubric (0.8, #77/#99) — maps a run's
  // posture to a permitted autonomy level. Absent means no rubric, same as
  // every field above: the Go side is a pointer so an unrestricted profile
  // still marshals `limits: {}`. Resolution/enforcement land in #97; this
  // mirror exists so the type is in step from the day the field appears.
  autonomy_rubric?: AutonomyRubric;
  // types.GovernanceLimits.ConfinementFloors: the minimum confinement class per run trait, ignore_vm_boundary,
  // which holds a virtual machine run to its runner's container classes, and strongest_offered, which raises every
  // run to the strongest class its placement offers. The console has no editor for it; seedOverlayLimits moves it
  // whole and limitsBoundNothing counts it.
  confinement_floors?: {
    own_image?: ConfinementClass;
    self_defined_component?: ConfinementClass;
    data_out_open?: ConfinementClass;
    ignore_vm_boundary?: boolean;
    strongest_offered?: boolean;
  };
}

// types.RunLimits (long-holds rev 4 §2.2) — embedded in GovernanceLimits, so
// the seven keys sit flat on `limits`; a run carries the same set, captured at
// create (AgentRun.run_limits). Absent/0/false keeps today's behaviour: no end,
// the deployment's approval expiry as the wait, no idle pause.
export interface RunLimits {
  max_end_ahead_sec?: number;
  default_end_sec?: number;
  allow_no_end?: boolean;
  max_wait_sec?: number;
  default_wait_sec?: number;
  user_changes_limits?: boolean;
  pause_idle_after_sec?: number;
}

// types.AutonomyLevel — L0 (most supervised) through L3 (least). The codes
// stay internal; the console renders plain labels (#93), not spelled here yet.
export type AutonomyLevel = "L0" | "L1" | "L2" | "L3";

// types.AutonomyRubric — ten closed level fields (three egress postures, three
// secret postures, three confinement classes, and self_defined_component for
// runs that carry a component their launcher defined), each absent (caps
// nothing) or one of the four levels, and one boolean, agent_guardrail_locks,
// that caps no level. See internal/types/governance.go for what each
// posture means.
export interface AutonomyRubric {
  egress_open?: AutonomyLevel;
  egress_reviewed?: AutonomyLevel;
  egress_sealed?: AutonomyLevel;
  secrets_powerful?: AutonomyLevel;
  secrets_baseline?: AutonomyLevel;
  secrets_none?: AutonomyLevel;
  confinement_cc1?: AutonomyLevel;
  confinement_cc2?: AutonomyLevel;
  confinement_cc3?: AutonomyLevel;
  // Caps a run that carries a component its launcher defined. It can only tighten the deployment's own cap
  // (components.autonomy_cap), never loosen it; the key is distinct from that cap's custom_component cause.
  self_defined_component?: AutonomyLevel;
  // Selects the locked L2 managed-settings document for an L2 run; caps no level and is not a row.
  agent_guardrail_locks?: boolean;
}

// One of AutonomyRubric's ten level-capping field names — what internal/composer/
// autonomy.go's applicableAutonomyCaps names a cap by, and what
// AutonomyResolution.BoundBy (below) carries. keyof, not a hand-typed union,
// so the two can never drift apart.
export type AutonomyRubricRowKey = Exclude<keyof AutonomyRubric, "agent_guardrail_locks">;

// applicableAutonomyCaps' own fixed field order (internal/composer/
// autonomy.go) — egress, then secrets, then confinement — the order
// FoldAutonomy lists tied causes in, so a rendered bound_by sentence reads the
// same on Review and at launch. Also the row order profile-rubric.tsx draws
// the editor's three groups in.
export const AUTONOMY_RUBRIC_ROW_KEYS: AutonomyRubricRowKey[] = [
  "egress_open",
  "egress_reviewed",
  "egress_sealed",
  "secrets_powerful",
  "secrets_baseline",
  "secrets_none",
  "confinement_cc1",
  "confinement_cc2",
  "confinement_cc3",
  "self_defined_component",
];

// AutonomyLevel's own weakest -> strongest ladder (internal/types/
// governance.go's AutonomyLevel.Rank()) — mirrors lib/types/runs.ts's
// CC_ORDER for the same reason: lib/ may not import from components/, so the
// rank order lives here beside the type it orders, and the display labels
// (AUTONOMY_META) live in components/wardyn/autonomy-meta.ts instead.
export const AUTONOMY_LEVEL_ORDER: AutonomyLevel[] = ["L0", "L1", "L2", "L3"];

// types.AutonomyEgressPosture / types.AutonomySecretsPosture — the two graded
// halves of a run's three-axis posture (internal/composer/autonomy.go).
export type AutonomyEgressPosture = "open" | "reviewed" | "sealed";
export type AutonomySecretsPosture = "powerful" | "baseline" | "none";

// types.AutonomyPosture — the three-axis shape #97's resolveRunAutonomy folds
// against a profile's AutonomyRubric.
export interface AutonomyPosture {
  egress: AutonomyEgressPosture;
  secrets: AutonomySecretsPosture;
  confinement: ConfinementClass;
  // Set when the run carries a component its launcher defined; it selects the rubric's self_defined_component row.
  custom_component?: boolean;
}

// What bound_by can name: a rubric row, or the organisation's cap on runs that
// carry a component the launcher defined (Go componentAutonomyCause,
// internal/api/runs_autonomy_components.go; wire-parity pins the spelling).
export type AutonomyBoundKey = AutonomyRubricRowKey | "custom_component";

// types.AutonomyResolution (0.8 #97/#93) — what resolveRunAutonomy decided for
// one run: the level, the posture that produced it, and every rubric row that
// bound the result.
//
// bound_by IS A LIST, not a string — a wire decision, not a rendering choice
// (#96's ruling on #93). The fold is a min() over three axes, so rows TIE at
// the resolved level routinely; naming only the first would send an admin to
// raise a row the level would not actually move on. governance-copy.ts's
// autonomyBoundSentence composes the FULL list into one sentence, never just
// bound_by[0].
export interface AutonomyResolution {
  level: AutonomyLevel;
  posture: AutonomyPosture;
  bound_by?: AutonomyBoundKey[];
}

// types.CeilingOverlay (0.8.6) — the part of a RunPolicySpec a composed profile narrows. Every member
// is optional because PRESENCE is the meaning: absent inherits the base, present (even an empty list) is
// a value. allowed_methods and azure_devops_capabilities may not be empty (an empty list reads as
// "everything"; the server refuses it). resources and push_rules are narrowed per field.
export type CeilingOverlay = Partial<Omit<RunPolicySpec, "resources" | "push_rules">> & {
  resources?: ResourceLimits;
  push_rules?: PushRulesSpec;
};

// types.LimitsOverlay (0.8.6) — CeilingOverlay's counterpart for GovernanceLimits, run-limit fields
// flat on the object as they are on `limits`.
export type LimitsOverlay = GovernanceLimits;

// governanceEffective (0.8.6) — what a profile resolves to once composed from its chain. On a
// standalone profile it is the stored ceiling and limits as resolved. ADMIN surfaces only: `warnings`
// and `error` carry base-level detail (a base's name) that never reaches a member. `error` is set, and
// ceiling and limits empty, when the chain cannot be composed.
export interface GovernanceEffective {
  ceiling: RunPolicySpec;
  limits: GovernanceLimits;
  warnings?: string[];
  error?: string;
}

// types.GovernanceUnit — one named, assignable ceiling. A composed profile (overlay set) stores
// `ceiling: {}` and `limits: {}` and states its policy as parent_id (absent: the deployment
// default) plus overlay and overlay_limits; `effective` is what binds. A write that omits
// parent_id, overlay or overlay_limits keeps the stored value and null clears it.
export interface GovernanceUnit {
  id: string;
  name: string;
  ceiling: RunPolicySpec;
  limits: GovernanceLimits;
  created_at: string;
  updated_at: string;
  created_by?: string;
  contact?: PolicyContact;
  parent_id?: string;
  overlay?: CeilingOverlay;
  overlay_limits?: LimitsOverlay;
  // The written reason for each allowlist entry that has one, keyed by the entry as written.
  domain_reasons?: Record<string, string>;
  // The policy tree (0.10.0): kind "default" is the one Default unit (the deployment default);
  // mode "pass_through" is its parent's walls exactly; depth counts from the top (Default is 1).
  kind?: "unit" | "default";
  mode?: "own_walls" | "pass_through";
  depth?: number;
  // governanceUnitView.Effective: on GET /governance and the write responses.
  effective?: GovernanceEffective;
  // On GET /governance: the membership subjects in this unit or below it; absent for Default.
  people?: number;
  // On GET /governance: which unit on the path changed each knob (check's path_provenance for a
  // person homed here); absent when the unit has no effective walls.
  path_provenance?: Record<string, PolicyProvenance>;
  // The knobs this unit locks for every unit below it, a narrowing included (0.10.0).
  locked_knobs?: string[];
  // On GET /governance: the unit's candidate egress allowlist, checked against its runs' allowed requests and
  // enforcing nothing; absent when it has none.
  egress_candidate?: UnitEgressCandidate;
  // On GET /governance: each knob a list source keeps, with the revision it holds; absent when none is kept.
  list_bindings?: ListBinding[];
}

// unitListBinding: a knob a list source keeps. failing_since is set while the source's updates fail.
export interface ListBinding {
  knob: string;
  source: string;
  revision: string;
  fetched_at: string;
  failing_since?: string;
}

// types.GovernanceUnitAdmin — a person or an IdP group that governs a unit and every unit below it.
export interface GovernanceUnitAdmin {
  id: string;
  unit_id: string;
  subject_type: "user" | "group";
  subject: string;
  granted_by: string;
  approved_by?: string;
  created_at: string;
}

// unitParentWalls: for a unit admin, the walls one of their subtrees hangs from, knob by knob with the
// layer that set it (locked when a lock above fixes it).
export interface GovernanceParentWalls {
  unit_id: string;
  parent_id: string;
  parent_name: string;
  effective: GovernanceEffective;
  provenance?: Record<string, PolicyProvenance>;
}

// types.GovernanceMembership — one subject bound to one profile.
export interface GovernanceMembership {
  id: string;
  subject_type: CapabilitySubjectType;
  subject: string;
  unit_id: string;
  priority: number;
  created_at: string;
  created_by?: string;
  // home: the unit a person runs in when a run names none. legacy: a membership that existed
  // before the policy tree; only a person's first legacy membership by precedence is a context.
  home?: boolean;
  legacy?: boolean;
  // An elevation's end: the membership counts for nothing after it. Absent on a permanent membership.
  expires_at?: string;
}

// GET /governance's body: the whole picture in one read.
export interface GovernanceSnapshot {
  profiles: GovernanceUnit[];
  assignments: GovernanceMembership[];
  // The maximum unit depth in force (site_config.governance_max_depth, 16 when unset).
  max_depth?: number;
  // The Wardyn boundary, as GET /governance/boundary returns it; absent for a unit admin.
  boundary?: Boundary;
  // The unit-admin grants (a unit admin sees those on their units).
  unit_admins?: GovernanceUnitAdmin[];
  // A unit admin's view only: the walls each of their subtrees hangs from.
  parent_walls?: GovernanceParentWalls[];
  // The deny-only lists that follow people, each with how many people it names.
  restrictions?: RestrictionView[];
  // Each unit's hold-deciding rules and the unit whose rule governs each kind; absent when no unit has any.
  deciders?: GovernanceDeciders[];
  // The platform envelopes (a unit admin sees those on or above their units, and inside them).
  envelopes?: GovernanceEnvelope[];
  // Every unit's name by id, Default included, for a membership on a unit the list hides. A unit admin's read sends the
  // names of the units above their subtrees; the console adds every listed unit's.
  unit_names?: Record<string, string>;
}

// The POST/PUT body. id/created_at/updated_at/created_by are never sent — the
// server assigns provenance (governanceUnitRequest).
export interface GovernanceUnitInput {
  name: string;
  ceiling: RunPolicySpec;
  limits: GovernanceLimits;
  // Omitted keeps the stored contact; null clears it (internal/api: a PUT that
  // omits `contact` keeps it, `null` or `{}` clears it).
  contact?: PolicyContact | null;
  // Composition (0.8.6): absent keeps the stored value on a PUT, null clears it.
  parent_id?: string | null;
  overlay?: CeilingOverlay | null;
  overlay_limits?: LimitsOverlay | null;
  // Absent keeps the stored mode on a PUT (own_walls on a POST).
  mode?: "own_walls" | "pass_through";
  // Absent keeps the stored locks on a PUT; [] clears them.
  locked_knobs?: string[];
  // Absent keeps the stored reasons, less those of entries the list no longer holds; a map replaces them.
  domain_reasons?: Record<string, string>;
  // A PUT naming the updated_at it read is refused (409 governance_unit_stale) when the unit was saved since; absent, it is not compared.
  expected_updated_at?: string;
}

// governanceUnitResponse: the saved row plus the OMISSION warnings the
// server composed. `warnings` is `omitempty` on the wire, so it is coerced to
// an array here and the screen never guards it.
//
// The console renders those strings VERBATIM, in response order — they are the
// server's own prose, more specific than any frozen sentence could be
// (governance-prompt.md §7.4).
export interface GovernanceUnitWrite {
  unit: GovernanceUnit;
  warnings: string[];
}

// The POST /governance/memberships body.
export interface GovernanceMembershipInput {
  subject_type: CapabilitySubjectType;
  subject: string;
  unit_id: string;
  priority: number;
  home?: boolean;
}

// The POST /governance/check body — the two claim lists
// ResolveGovernanceUnit itself takes, so the server has nothing to derive.
//
// The console's claims field is kind-LESS (one textarea, the People step's own
// shape), so it sends every typed line in BOTH lists and the server offers each
// to both tiers. That is exactly what POST /access/preview already receives
// ({roles: lines, groups: lines}), and it is honest because the ANSWER names
// the tier that matched.
export interface GovernancePreviewInput {
  user_subjects: string[];
  groups: string[];
  // The user type id both previews send: the picker's choice, Standard when there is no picker. An empty value means "no type tier" to the
  // server, which is not what a signed-in person's run is given.
  user_type: string;
  // One of the person's units (id or exact name) to answer `effective` for; absent: the home one.
  run_in?: string;
}

// One kind-LESS claims textarea onto the two typed wire lists both previews
// take — the governance one and the user-drive one, which post the identical
// body and are folded by the identical server-side normalizer.
//
// The ONE thing decided here is ORDER, never precedence. The user tier's
// tie-break is POSITION in user_subjects (the resolver's array_position) and
// the enforcement path builds it sign-in-subject first, email second
// (capabilitySubjects) — so an "@" line sorts last and a preview agrees with
// what actually binds the member. The drive resolver reads the same order
// positionally to pick which claim an `email_local` home is named from. Array
// .prototype.sort is stable, so every other line keeps the order it was typed
// in. The ranking itself stays in SQL.
export function previewClaims(claims: string, userType: string = USER_TYPE_STANDARD): GovernancePreviewInput {
  const lines = claims
    .split("\n")
    .map((c) => c.trim())
    .filter(Boolean);
  return {
    user_subjects: [...lines].sort((a, b) => Number(a.includes("@")) - Number(b.includes("@"))),
    groups: lines,
    user_type: userType || USER_TYPE_STANDARD,
  };
}

// governancePreviewResponse: which profile would bind a principal carrying
// those claims, and the tier of the assignment that won.
//
// EVERY field is `omitempty` on the wire, so an empty object is the answer for
// "no assignment matched" — the deployment ceiling. Same absent-key doctrine as
// DefaultPolicy's unit_name; the two present fields ship
// together, so the screen tests `unit_name` and reads the tier beside it.
export interface GovernancePreview {
  unit_id?: string;
  unit_name?: string;
  matched_tier?: CapabilitySubjectType;
  // Set (check route only) when a previewed subject is an issuer portal's person: the answer leaves out
  // the portal's unit pin.
  portal_pins_not_included?: boolean;
}

// governanceCheckResponse (internal/api/governance_check.go): the preview's home fields plus every
// context of the person (path leaf first), their dormant memberships, and the walls of the context
// asked for (run_in) or the home one, with the layer that set each knob.
export interface GovernanceUnitLink {
  id: string;
  name: string;
}
export interface GovernanceCheckContext {
  unit_id: string;
  unit_name: string;
  home: boolean;
  legacy: boolean;
  path: GovernanceUnitLink[];
}
export interface GovernanceDormantMembership {
  membership_id: string;
  unit_id: string;
  unit_name: string;
}
// A restriction covering the person (checkRestriction), and their workspaces grouped by owning unit
// (checkWorkspaceGroup; a null unit_id is the group pinned to none).
export interface GovernanceCheckRestriction {
  id: string;
  name: string;
  spec: RestrictionSpec;
  limits: RestrictionLimits;
  contact?: PolicyContact;
}
export interface GovernanceCheckWorkspaceGroup {
  unit_id: string | null;
  unit_name?: string;
  count: number;
  names: string[];
}
export interface GovernanceCheck extends GovernancePreview {
  contexts: GovernanceCheckContext[];
  dormant: GovernanceDormantMembership[];
  restrictions?: GovernanceCheckRestriction[];
  workspaces?: GovernanceCheckWorkspaceGroup[];
  // provenance: the leaf-level answer a run gets; path_provenance: which unit on the path changed each
  // knob, a security-tier read (absent for a unit admin).
  effective: {
    ceiling: RunPolicySpec;
    limits: GovernanceLimits;
    provenance: Record<string, PolicyProvenance>;
    path_provenance?: Record<string, PolicyProvenance>;
  } | null;
}

// POST /governance/dry-run with a unit or membership_move target (governance_dry_run.go). The
// boundary target's body and report are boundary.ts's.
export type TreeDryRunInput =
  | ({ target: "unit"; id?: string } & GovernanceUnitInput)
  | { target: "membership_move"; id: string; unit_id: string };
export interface TreeDryRunPerson {
  membership_id: string;
  subject_type: CapabilitySubjectType;
  subject: string;
  from_unit_id: string;
  from_unit_name: string;
  unit_id: string;
  unit_name: string;
  changes: BoundaryChange[];
  error?: string;
}
export interface TreeDryRunReport {
  target: "unit" | "membership_move";
  people: TreeDryRunPerson[];
  live_runs: string[];
  // Who could decide the write were it held, the caller left out.
  approvers: GovernanceChangeApprover[];
  // A legacy membership move: the units it may make someone's context, and the units it may take
  // someone out of; absent when none.
  activates?: { unit_id: string; unit_name: string }[];
  vacates?: { unit_id: string; unit_name: string }[];
}

// The server composes a grant-bound refusal as "invalid ceiling: " + the
// comparator's own error, and EVERY leg of that comparator opens "eligible
// grant " (governanceGrantWithinCeiling, internal/api/governance_grantbound.go).
// A spec-VALIDATION 400 shares the "invalid ceiling: " prefix but never that
// clause, which is what makes this a safe discriminator: the console heads the
// grant-bound body with GRANT_BOUND_TITLE and renders every other 400 as the
// server's own message under no heading at all.
//
// A discriminator, not copy: it is matched against the wire, never rendered.
const GRANT_BOUND_PREFIX = "invalid ceiling: eligible grant ";

export function isGrantBoundError(e: unknown): boolean {
  return e instanceof HttpError && e.status === 400 && e.message.startsWith(GRANT_BOUND_PREFIX);
}

export const governance = {
  // GET /api/v1/governance -> {profiles, assignments}. Nil Go slices encode as
  // null, so both halves are coerced and every caller can map over them.
  async getGovernance(): Promise<GovernanceSnapshot> {
    const res = await wfetch("/governance", { method: "GET" });
    const body = await asJson<{
      units?: unknown;
      memberships?: unknown;
      max_depth?: number;
      restrictions?: unknown;
      unit_admins?: unknown;
      parent_walls?: unknown;
      deciders?: unknown;
      envelopes?: unknown;
      unit_names?: Record<string, string>;
    }>(res);
    return {
      profiles: unwrapList<GovernanceUnit>(body.units),
      assignments: unwrapList<GovernanceMembership>(body.memberships),
      restrictions: unwrapList<RestrictionView>(body.restrictions),
      max_depth: body.max_depth,
      unit_admins: unwrapList<GovernanceUnitAdmin>(body.unit_admins),
      parent_walls: unwrapList<GovernanceParentWalls>(body.parent_walls),
      deciders: unwrapList<GovernanceDeciders>(body.deciders),
      envelopes: unwrapList<GovernanceEnvelope>(body.envelopes),
      unit_names: body.unit_names,
    };
  },

  // POST /api/v1/governance/units/{id}/admins -> 201 the grant, or PendingChangeError when held
  // (always, for a unit admin's grant).
  async grantUnitAdmin(unitId: string, subjectType: "user" | "group", subject: string): Promise<GovernanceUnitAdmin> {
    const res = await wfetch(`/governance/units/${encodeURIComponent(unitId)}/admins`, {
      method: "POST",
      asPerson: true,
      body: JSON.stringify({ subject_type: subjectType, subject }),
    });
    return asJson<GovernanceUnitAdmin>(res);
  },

  // DELETE /api/v1/governance/units/{id}/admins/{admin} -> 204, or PendingChangeError when held.
  async revokeUnitAdmin(unitId: string, adminId: string): Promise<void> {
    const res = await wfetch(`/governance/units/${encodeURIComponent(unitId)}/admins/${encodeURIComponent(adminId)}`, {
      method: "DELETE",
      asPerson: true,
    });
    await throwIfPending(res);
    await asNoContent(res);
  },

  // POST /api/v1/governance/units -> 201 {profile, warnings}. A 400 whose
  // message opens "invalid ceiling: eligible grant " is the monotone-⊆ bound
  // refusing a profile that would MINT credential eligibility; every 4xx
  // surfaces as an HttpError carrying the server's own message.
  // `headers`: a save of a draft an assistant session made names that session (assistantSessionHeader).
  async createProfile(input: GovernanceUnitInput, headers?: Record<string, string>): Promise<GovernanceUnitWrite> {
    return writeProfile(await wfetch("/governance/units", { method: "POST", asPerson: true, body: JSON.stringify(input), ...(headers ? { headers } : {}) }));
  },

  // PUT /api/v1/governance/units/{id} -> 200 {profile, warnings}. Rename
  // included: ON DELETE RESTRICT makes delete-and-recreate impossible for an
  // assigned profile, so the update path has to carry the name.
  async updateProfile(id: string, input: GovernanceUnitInput, headers?: Record<string, string>): Promise<GovernanceUnitWrite> {
    return writeProfile(
      await wfetch(`/governance/units/${encodeURIComponent(id)}`, { method: "PUT", asPerson: true, body: JSON.stringify(input), ...(headers ? { headers } : {}) }),
    );
  },

  // DELETE /api/v1/governance/units/{id} -> 204.
  //
  // The 409 MUST reach the caller: it is the ON DELETE RESTRICT refusal, and it
  // is authoritative for the race the console's own assignment count cannot see
  // (another admin assigning the profile a second ago). A 404 is tolerated as
  // "already gone" — the row is absent either way, which is what was asked for.
  async deleteProfile(id: string): Promise<void> {
    const res = await wfetch(`/governance/units/${encodeURIComponent(id)}`, { method: "DELETE" });
    await throwIfPending(res);
    if (!res.ok && res.status !== 404) {
      const { message, reason } = await errEnvelope(res);
      throw new HttpError(res.status, message, reason);
    }
  },

  // POST /api/v1/governance/memberships -> the stored row. Keyed on the natural
  // (subject_type, subject): re-assigning a subject REPOINTS its single row
  // (200) rather than accumulating a second (201). The console reloads either
  // way, so the status is not surfaced.
  async upsertAssignment(input: GovernanceMembershipInput): Promise<GovernanceMembership> {
    const res = await wfetch("/governance/memberships", { method: "POST", asPerson: true, body: JSON.stringify(input) });
    return asJson<GovernanceMembership>(res);
  },

  // DELETE /api/v1/governance/memberships/{id} -> 204. This is the SUPPORTED
  // way to widen a principal back to the deployment ceiling.
  async deleteAssignment(id: string): Promise<void> {
    const res = await wfetch(`/governance/memberships/${encodeURIComponent(id)}`, { method: "DELETE" });
    await throwIfPending(res);
    if (!res.ok && res.status !== 404) {
      throw new HttpError(res.status, await errText(res));
    }
  },

  // PUT /api/v1/governance/memberships/{id} -> the moved row, or PendingChangeError when held.
  async moveAssignment(id: string, unitId: string): Promise<GovernanceMembership> {
    const res = await wfetch(`/governance/memberships/${encodeURIComponent(id)}`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify({ unit_id: unitId }),
    });
    return asJson<GovernanceMembership>(res);
  },

  // POST /api/v1/governance/memberships/{id}/promote -> the row as a context, or PendingChangeError when held.
  async promoteAssignment(id: string): Promise<GovernanceMembership> {
    const res = await wfetch(`/governance/memberships/${encodeURIComponent(id)}/promote`, { method: "POST", asPerson: true });
    return asJson<GovernanceMembership>(res);
  },

  // POST /api/v1/governance/check -> the full check: the person's contexts and the walls of one.
  async checkGovernance(input: GovernancePreviewInput): Promise<GovernanceCheck> {
    const res = await wfetch("/governance/check", { method: "POST", body: JSON.stringify(input) });
    return asJson<GovernanceCheck>(res);
  },

  // POST /api/v1/governance/dry-run with a unit or membership_move target. Writes nothing.
  async dryRunTree(input: TreeDryRunInput): Promise<TreeDryRunReport> {
    const res = await wfetch("/governance/dry-run", { method: "POST", asPerson: true, body: JSON.stringify(input) });
    return asJson<TreeDryRunReport>(res);
  },

  // POST /api/v1/governance/check -> 200, the resolved profile or {}.
  //
  // The dry run runs THE resolver server-side —
  // Store.ResolveGovernanceUnit, the same call the enforcement path makes on
  // every run. There is deliberately NO client-side precedence here: a second
  // implementation of the SQL ORDER BY precedence rule in TypeScript is a
  // second implementation of the answer. It saves nothing and enforces
  // nothing, but it must not be able to disagree with what actually binds a
  // member.
  async previewGovernance(input: GovernancePreviewInput): Promise<GovernancePreview> {
    const res = await wfetch("/governance/check", { method: "POST", body: JSON.stringify(input) });
    return asJson<GovernancePreview>(res);
  },

  // GET /api/v1/governance/changes -> the pending changes (the server's default state), newest first. A
  // change of a kind the caller may not approve is not listed. `approver: "security"` narrows it to the
  // changes only a security admin can decide. The server cuts the queue at 500 changes the caller may see and
  // says so with X-Wardyn-Truncated, which the list carries as `truncated`.
  async listChanges(opts?: { approver?: "security" }): Promise<GovernanceChangeList> {
    const res = await wfetch(`/governance/changes${opts?.approver ? `?approver=${opts.approver}` : ""}`, { method: "GET" });
    const rows = unwrapList<GovernanceChange>(await asJson<GovernanceChange[] | null>(res));
    return res.headers.get("X-Wardyn-Truncated") === "true" ? Object.assign(rows, { truncated: true }) : rows;
  },

  // GET /api/v1/governance/changes/{id} -> the change in whatever state it is now (pending, applied, rejected, expired).
  async getChange(id: string): Promise<GovernanceChange> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}`, { method: "GET" });
    return asJson<GovernanceChange>(res);
  },

  // GET /api/v1/governance/changes/{id}/impact -> 200 who and what approving the change would reach. 404 when the
  // caller cannot see the change, 409 when it is no longer pending.
  async getChangeImpact(id: string): Promise<ChangeImpact> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}/impact`, { method: "GET" });
    return asJson<ChangeImpact>(res);
  },

  // PUT /api/v1/governance/changes/{id}/note -> 200 the change. Only its proposer, only while it is pending; the
  // note replaces the one before, and both empty clears the note.
  async noteChange(id: string, note: { reason: string; ticket: string }): Promise<GovernanceChange> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}/note`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify({ reason: note.reason, ticket: note.ticket }),
    });
    return asJson<GovernanceChange>(res);
  },

  // POST /api/v1/governance/changes/{id}/approve -> 200 the change: applied, or still pending with its approvals
  // block when more people must approve. The reason is optional and sent only when given. The server judges who may
  // approve (another human, with the authority to make that write): a 403 or 409 reaches the caller as an
  // HttpError whose message is its own sentence. A role-mapping change that applied but could not revoke
  // every token holding the old role adds tokens_revocation_failed and the remedy in detail.
  async approveChange(id: string, reason?: string): Promise<GovernanceChange & { tokens_revocation_failed?: boolean; detail?: string }> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}/approve`, {
      method: "POST",
      asPerson: true,
      ...(reason ? { body: JSON.stringify({ reason }) } : {}),
    });
    return asJson<GovernanceChange & { tokens_revocation_failed?: boolean; detail?: string }>(res);
  },

  // DELETE /api/v1/governance/changes/{id}/approval -> 200 the change, without the caller's approval. 404 when the
  // caller has no counting approval to take back.
  async takeBackApproval(id: string): Promise<GovernanceChange> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}/approval`, { method: "DELETE", asPerson: true });
    return asJson<GovernanceChange>(res);
  },

  // GET /api/v1/governance/approval-counts -> 200 how many approvals each kind of change needs (security tier).
  async getApprovalCounts(): Promise<ApprovalCounts> {
    const res = await wfetch("/governance/approval-counts", { method: "GET" });
    return asJson<ApprovalCounts>(res);
  },

  // PUT /api/v1/governance/approval-counts -> 200 the counts (the admin token only), or PendingChangeError when held
  // for a second approver (every person's edit). The body replaces every row.
  async putApprovalCounts(body: ApprovalCountsWrite): Promise<ApprovalCounts> {
    const res = await wfetch("/governance/approval-counts", { method: "PUT", asPerson: true, body: JSON.stringify(body) });
    return asJson<ApprovalCounts>(res);
  },

  // POST /api/v1/governance/changes/{id}/reject -> 200 the change, rejected. The reason is optional and is
  // kept on the change and in the audit trail; the proposer may reject their own change.
  async rejectChange(id: string, reason: string): Promise<GovernanceChange> {
    const res = await wfetch(`/governance/changes/${encodeURIComponent(id)}/reject`, {
      method: "POST",
      asPerson: true,
      body: JSON.stringify(reason ? { reason } : {}),
    });
    return asJson<GovernanceChange>(res);
  },

  // PUT /api/v1/governance/units/{id}/envelope -> 200 the envelope, or PendingChangeError when held.
  async setEnvelope(unitId: string, approvedGroups: string[]): Promise<GovernanceEnvelope> {
    const res = await wfetch(`/governance/units/${encodeURIComponent(unitId)}/envelope`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify({ approved_groups: approvedGroups }),
    });
    return asJson<GovernanceEnvelope>(res);
  },

  // DELETE /api/v1/governance/units/{id}/envelope -> 204, or PendingChangeError when held.
  async clearEnvelope(unitId: string): Promise<void> {
    const res = await wfetch(`/governance/units/${encodeURIComponent(unitId)}/envelope`, {
      method: "DELETE",
      asPerson: true,
    });
    await throwIfPending(res);
    await asNoContent(res);
  },
};

async function writeProfile(res: Response): Promise<GovernanceUnitWrite> {
  const body = await asJson<GovernanceUnitWrite>(res);
  return { unit: body.unit, warnings: unwrapList<string>(body.warnings) };
}
