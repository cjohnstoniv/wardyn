/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Onboarded workspaces — admin-gated GET/POST/PUT/DELETE /api/v1/workspaces +
// POST /api/v1/workspaces/{id}/scan. A workspace is a pre-registered, reviewed
// local directory or repo; run-creation pickers offer ONLY these (never a
// free-text host path) — see internal/api/workspace_refs.go's
// validateWorkspaceSources, the un-bypassable server-side gate this UI mirrors.
import type { ProfileObservations } from "./profile";

export type WorkspaceKind = "local_dir" | "repo" | "ephemeral";
// The scan lifecycle. The import-pipeline stages a retired "Import v2" wave
// had widened this with (building/build_error/verifying/verify_failed/ready)
// are gone — the server collapsed every stored row back to this set — so a
// workspace is not-yet-scanned, mid-scan, scanned (ready to use), or errored.
// With attached sources the status is DERIVED: the worst of the attached
// sources' own statuses (error > scanning > pending_scan > scanned).
export type WorkspaceStatus = "pending_scan" | "scanning" | "scanned" | "error";

// One operator-approved (or scanner-detected) setup command run during the
// build/verify stage. `source` is provenance ("detected" | "operator" | …).
export interface SetupCommand {
  stage: string;
  command: string;
  source?: string;
}

// One secret a workspace's own committed files declare a NEED for — NAMES ONLY,
// values are never read (part of WorkspaceProfile.required_secrets). `kind` is an
// advisory category ("postgres"|"stripe"|"aws"|…); `optional` marks a deploy-time
// / non-blocking secret. Untrusted content-derived, so the panel renders it with
// an explicit provenance caveat and no value affordances.
export interface SecretNeed {
  name: string;
  kind?: string;
  optional?: boolean;
}

// The deterministic scan profile a workspace's committed files yield
// (internal/workspacescan). ADVISORY + untrusted-content-derived: names and hosts
// only, never values. Read via a typed cast off the loosely-typed
// Workspace.profile below — the wire field stays Record<string,unknown> so a
// newer/older scanner shape never breaks the type; the panel does a typed cast-read.
export interface WorkspaceProfile {
  languages?: string[];
  package_managers?: string[];
  tools?: string[];
  // Auto-allowed at launch (unioned into the run's egress allowlist).
  egress_domains?: string[];
  git_remotes?: { github?: string[]; other_hosts?: string[] };
  has_devcontainer?: boolean;
  has_dockerfile?: boolean;
  confidence?: string; // "high" | "medium" | "low"
  needs_review?: boolean;
  source?: string;
  required_secrets?: SecretNeed[];
  services_needed?: string[];
  // Content-derived hosts — ADVISORY, NOT auto-allowed (the operator approves each
  // one, moving it into Workspace.approved_egress).
  suggested_egress?: string[];
  // Rel paths of real .env-style files — PRESENCE only, never their contents.
  secret_files_present?: string[];
  // Largest detected build heap in MiB — ADVISORY (e.g. 24576 for a 24GB build).
  // Surfaced as a "Build wants ~N GB memory" hint only when >= 4096.
  build_memory_mib?: number;
  // CONTENT-FREE suspected committed secrets: path/kind/line ONLY — there is NEVER
  // a value field. `kind` is a detector id ("aws-access-key" | "github-token" | …).
  leak_findings?: { path: string; kind: string; line?: number; source?: string }[];
  // Scanner-DETECTED setup commands (build/install/test), proposed to the operator
  // in the import flow for approval/edit before they run in a verify.
  setup_commands?: SetupCommand[];
}

// The outcome of one open recording SESSION (opaque JSONB, keyed by a slug of the
// operator-chosen session name on Workspace.record_results). Sessions are
// user-named and interactive (no derived build/test taxonomy). `label` is the
// original name; `observations` is EXACTLY the ProfileObservations shape
// profile-review renders. `secret_names_minted` are the secret names proven-used
// (render-derived from the run's minted grants). The honesty fields are
// load-bearing: `record_failed` + `failure_hint` on an empty capture (control-plane
// reachability, never "needs no egress"); `kernel_sensor_blind` flags a CC3 microVM
// where the syscall sensor can't see; `caveats` carries the undeclared-secret note.
export interface RecordResult {
  run_id: string;
  label?: string;
  mode: "auto" | "interactive";
  // A confined VERIFY session (default-deny egress, limited to approved) vs an
  // open learning session. Learning sessions list on Record; confined on Verify.
  confined?: boolean;
  // The auth the session ran with (operator's configured provider), saved so it's
  // visible and a verify replay reflects the same setup: subscription | api-key | none.
  llm_mode?: string;
  model?: string;
  status: "recording" | "recorded" | "record_failed";
  started_at?: string;
  finished_at?: string;
  observations?: ProfileObservations;
  // The server's CleanReplay verdict, stamped ONLY on a CONFINED entry
  // (internal/api/record.go's RecordTaskResult.Clean). Absent = UNKNOWN, not
  // "not clean": old rows predate the field, and an open recording never gets
  // one — render neutral, never red, never green. Clean means clean FOR WHAT
  // WAS REPLAYED (reconcile finalizes on any terminal state, so a replay ended
  // early earns the same verdict as a full one) — the chip title says so.
  clean?: boolean;
  // How many observed domains were denied or held (CONFINED entries only) —
  // the "Replayed — caught N" count. Absent/0 on an open recording.
  caught?: number;
  secret_names_minted?: string[];
  egress_promoted?: boolean;
  kernel_sensor_blind?: boolean;
  failure_hint?: string;
  caveats?: string[];
}

// The OPERATOR-owned model-provider BINDING on a workspace/container: a run
// that picks this workspace uses the NAMED model provider unless it chooses
// one itself. A name only, never a credential. Absent / "" => no binding. Set
// via createWorkspace's `llm_cred` (create) or api.setWorkspaceLLMCred (edit).
export interface WorkspaceLLMCred {
  // The model provider (GET /model-providers id) a run on this workspace uses
  // unless it chooses one itself. internal/types/workspace.go ProviderRef.
  provider_ref?: string;
  // Set by the server on a read, in place of provider_ref, when the pinned
  // provider isn't available to this caller: the workspace is pinned, to a
  // provider they can't use, and its id isn't theirs to see (#1018).
  // internal/types/workspace.go ProviderUnavailable. Never sent.
  provider_unavailable?: boolean;
}

// The tier-1 source library's wire row (Source) lived here; its screen was
// deleted in 0.5. The image catalog is back as the Images tab (#923).

// One row of GET /base-images — internal/types.BaseImageEntry on the wire.
export interface BaseImageEntry {
  id: string;
  kind: "registry" | "custom" | "byo" | "prewrapped";
  name: string;
  image: string;
  steps?: string[];
  // A prewrapped row's check on the cluster (internal/types.BaseImageCheck); absent on every other kind.
  check?: BaseImageCheck;
  registered_by?: string;
  created_at: string;
  updated_at: string;
}

// reason is "<code>:<arch>[:<detail>]", or "check_interrupted" for an attempt that ran out of time.
// On a ready row it names an architecture left out; accepted_arches are those that passed.
export interface BaseImageCheck {
  status: "checking" | "ready" | "refused";
  reason?: string;
  accepted_arches?: string[];
  checked_at?: string;
}

export type WorkspaceSourceKind = "local_dir" | "repo" | "ephemeral";

// How a source's runner binding stands now (Go: WorkspaceSourceRunner*). Anything but
// "claimed" refuses a run by name.
export type WorkspaceSourceRunnerState = "claimed" | "revoked" | "missing" | "not_owner";

// One entry in a workspace's composition — a Workspace is one-or-more of
// these. Field relevance by kind: local_dir -> path/target/writable,
// repo -> source/ref/target, ephemeral -> target only.
export interface WorkspaceSourceInput {
  type: WorkspaceSourceKind;
  path?: string;
  source?: string;
  ref?: string;
  target?: string;
  writable?: boolean;
  // local_dir only: the id of the person's own runner the folder lives on; absent is the
  // control plane's host.
  runner_id?: string;
  // SERVER-OWNED, read-only, on a source with a runner_id: how that binding stands now.
  // Never sent on a write.
  runner_state?: WorkspaceSourceRunnerState;
  // SERVER-OWNED, read-only, on a source with a runner_id: the bound runner's name; absent
  // when the runner no longer exists. Never sent on a write.
  runner_name?: string;
  // SERVER-OWNED, read-only: does this deployment's workspace-provider policy
  // admit this repo source today? Present on repo sources only, and ABSENT on a
  // deployment with no provider rows — so `admitted === false` is the ONLY value
  // meaning "refused"; `undefined` means "nothing to say", never "no". Never sent
  // on a write (the server drops it), and never recomputed here: the match rule
  // has exactly one spelling, in Go.
  admitted?: boolean;
  // SERVER-OWNED, read-only, on repo sources: the absolute path the clone lands
  // at by default (its target, else /home/agent/work/<name>). Never sent on a write.
  clone_target?: string;
}

export type WorkspaceBaseImageKind = "recommended" | "registry" | "custom" | "byo" | "prewrapped";

export interface WorkspaceBaseImageInput {
  kind: WorkspaceBaseImageKind;
  // Required for every kind except "recommended".
  image?: string;
  // `steps` is DELIBERATELY ABSENT from this mirror (D3). The server still
  // carries it — it is a component of the base_images UNIQUE identity — but it
  // is never applied to an image and no UI surface reads or writes it. Modelling
  // it here only advertised a capability that does not exist. Verified before
  // removing: nothing in ui/src reads base-image steps, and the UI performs no
  // base-image WRITE at all, so there is no round-trip this could drop a field
  // out of. Re-add it ONLY alongside a write path that preserves it — dropping
  // it on a round-trip mints a duplicate catalog row.
}

export type RequirementLevel = "required" | "optional";
export type RequirementProvenance = "scan_seeded" | "operator_set";

// One entry in a requirements contract, keyed "<secret|egress|write|integration>:<rest>"
// (split on the FIRST colon only — a write:<path> suffix may itself legally
// contain colons).
export interface WorkspaceRequirement {
  level: RequirementLevel;
  provenance: RequirementProvenance;
}
export type WorkspaceRequirementsMap = Record<string, WorkspaceRequirement>;

// WorkspaceAttachment (the three-tier model's per-mount row) lived here. The
// screens that read it went with the sources library; the server field remains
// until Stage 3.

// The contract a run against `ws` is actually held to: the server's fold of
// the attached sources' contracts under this workspace's own overlay
// (effective_requirements), with the overlay itself as the identity fallback
// for rows the hydrate pass hasn't materialized. Mirrors the server's own
// effectiveRequirements helper.
export function effectiveWorkspaceRequirements(ws: Workspace): WorkspaceRequirementsMap {
  return ws.effective_requirements ?? ws.requirements ?? {};
}

export interface Workspace {
  id: string;
  name: string;
  // "" means multi-source: the server (internal/types/workspace.go's Kind
  // doc comment) leaves this mirror zero whenever len(Sources) != 1, since a
  // multi-source workspace has no single "the" kind. Readers must handle it.
  kind: WorkspaceKind | "";
  // Host directory path (local_dir) or repo slug/clone URL (repo).
  source: string;
  // repo only: branch/tag/commit to clone. Optional.
  ref?: string;
  // Optional default in-container mount/clone target; a run selection may
  // override it. Omitted => the server's convention default.
  default_target?: string;
  // Opaque to the UI — internal/workspacescan owns the shape
  // (WorkspaceProfile: languages, package managers, egress domains, …).
  // Kept loosely typed; the needs panel does a typed cast-read (WorkspaceProfile).
  profile?: Record<string, unknown> | null;
  // Operator-owned egress allowlist for this workspace — unioned into a run's
  // allowlist at launch just like the profile's egress_domains, but these were
  // EXPLICITLY approved by the operator (from suggested_egress) rather than
  // auto-derived. Managed via api.setApprovedEgress (full-replacement PUT).
  approved_egress?: string[];
  // The OPERATOR-owned mirror of approved_egress: hosts explicitly blocked for
  // this workspace, written by a `deny · always` approval decision or the
  // denied-egress PUT (api.setDeniedEgress). Folded into a run's denied
  // domains at create time, where deny beats allow, allow_all_egress, and a
  // runtime first-use approval alike. UNLIKE approved_egress, this is NOT
  // cleared when the workspace's sources change — a permanent deny needs no
  // re-review against new content. Mirrors internal/types/workspace.go's
  // Workspace.DeniedEgress.
  denied_egress?: string[];
  image_ref?: string;
  // Operator-owned model/harness credential binding — see WorkspaceLLMCred.
  // Absent/mode="" => no binding; a picking run falls back to the global
  // provider config. Settable via createWorkspace (create) or
  // api.setWorkspaceLLMCred (standalone edit) — NOT via updateWorkspace.
  llm_cred?: WorkspaceLLMCred;
  status: WorkspaceStatus;
  // The record/verify run currently holding this workspace's slot, if any.
  active_run_id?: string;
  // Record step (optional, skippable): per-session recording outcomes, keyed by a
  // slug of the operator-chosen session name. Absent on a fresh workspace (no
  // sessions recorded yet) — the UI offers a "New session" affordance.
  record_results?: Record<string, RecordResult>;
  // ---- Composition (three-tier) ----
  // The derived sources view, in attachment order (sources[0] is primary).
  // Response-only; writes go through `sources` on create/update (upserted into
  // the shared library and attached) or the attachments themselves.
  sources?: WorkspaceSourceInput[];
  // The base-image choice (catalog row when bound; absent => the derived
  // recommended build).
  base_image?: WorkspaceBaseImageInput;
  base_image_id?: string;
  // This workspace's OWN requirement rows — the overlay. What a run is
  // actually held to is effective_requirements (the fold); read via
  // effectiveWorkspaceRequirements().
  requirements?: WorkspaceRequirementsMap;
  // The server-side fold of attached sources' contracts under the overlay —
  // read-only, recomputed at every read.
  effective_requirements?: WorkspaceRequirementsMap;
  // F5-F1 — the MEMBER who created this workspace (their lowercased OIDC sub
  // or email), or absent/"" for an OPERATOR-owned row: every workspace an
  // admin creates, and every workspace that existed before migration 0048.
  // Set only by the server at create time; never accepted on a write. Mirrors
  // internal/types/workspace.go's Workspace.OwnedBy — the ownership relation
  // useCanMutate(ws.owned_by) reads to decide whether a member may mutate
  // this row.
  owned_by?: string;
  // The unit this workspace is pinned to (B1): a run on it runs in that unit or one below, set only by
  // PUT /workspaces/{id}/owning-unit. owning_unit_name is the unit's name, joined at read.
  owning_unit_id?: string;
  owning_unit_name?: string;
  // A strict pin: only people whose own unit is the pin or below it run on the workspace.
  owning_unit_strict?: boolean;
  created_at: string;
  updated_at: string;
  // #1267: a member-safe, per-row, per-CALLER bit — would the SAME decide
  // path a launch runs admit THIS workspace for the person reading it?
  // Computed fresh at every GET /workspaces{,/{id}} read, never stored.
  // Always true for an operator. Optional so an OLDER server (the field
  // absent entirely, not `false`) falls back to the pre-#1267 client-only
  // check — see workspaceUnavailableToCaller (new-run-flow/checks/workspace-availability.ts).
  available_to_you?: boolean;
}

// POST /workspaces and PUT /workspaces/{id} response: the workspace's fields PLUS
// an optional advisory `warnings` list — today the legacy-`scm_hosts` grace
// (ADMIT.LEGACY_HOST), said at the door the admin who can close it actually uses.
// The workspace WAS created; warnings never block. Structurally assignable to
// Workspace, so every caller that expects one keeps working. CreateRunResult's
// shape (lib/types/runs.ts) for the same reason.
export type WorkspaceWriteResult = Workspace & { warnings?: string[] };

// A run-creation-time selection of an onboarded workspace: WHICH workspace,
// plus an optional per-run target/read-only override. The wizard resolves
// workspaceId -> the onboarded Workspace's kind/source when composing the wire
// spec (the run document's workspaces carrier) — this type intentionally
// carries only the operator's per-attachment choices, not a duplicated copy of
// the workspace record.
export interface WorkspaceSelection {
  workspaceId: string;
  target?: string;
  readOnly?: boolean;
}

// A platform secret is referenced by NAME only — values are write-only and never
// returned by the API. listSecrets() yields these names.
export type SecretName = string;
