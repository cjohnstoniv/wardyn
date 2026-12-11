/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Where each run-document field is changed, and which Review group shows it.
// Keys are the template field registry's request names and every policy name
// as `inline_policy.<name>`; a registry row without a home fails its test.

import { DRIVE_AGENT_CONFIG_OFF } from "../../../wardyn/copy/agent-config";
import { KEPT_MACHINE_REASON, type KeptMachineReason } from "../../../../lib/kept-machine-refusals";
import type { ComponentGateReason, ImageAdmissionReason, NewRunReason, PlacementReason, WorkspaceDoorReason } from "../../../../lib/new-run-refusals";
import type { RunModeReason } from "../../../../lib/run-mode-refusals";
import type { RunnerPoolReason } from "../../../../lib/runner-pool-refusals";
import type { ScheduleReason } from "../../../../lib/schedule-refusals";
import type { TemplateReason } from "../../../../lib/template-refusals";
import type { NewRunStep } from "../lenses/step-issues";

export type FieldHome = NewRunStep | "review" | "document" | "excluded";
export type ReviewGroupId = "run" | "where" | "work" | "tools" | "access" | "limits";

const homes = (home: FieldHome, names: string): Record<string, FieldHome> =>
  Object.fromEntries(names.split(" ").map((n) => [n, home]));
const groups = (group: ReviewGroupId, names: string): Record<string, ReviewGroupId> =>
  Object.fromEntries(names.split(" ").map((n) => [n, group]));
const policy = (names: string) => names.split(" ").map((n) => `inline_policy.${n}`).join(" ");

const POLICY_REVIEW = "allowed_domains denied_domains allow_all_egress first_use_approval first_use_hold_seconds max_holds " +
  "allowed_methods host_rules eligible_grants tool_rules tool_arg_rules harness_inner_walls git_push_any_branch push_rules azure_devops_capabilities github_capabilities";
const POLICY_DOCUMENT = "auto_stop_after_sec ui_apps desktop llm_inspection recording recording_output data_out outage local_folders kernel refuse_ip_literals min_confinement_class workspace_mounts workspace_repos resources";

/**
 * Policy rows go to Review, never to Tools and access: that step writes only
 * overrides and components, so a policy value is shown as set by the policy.
 */
export const FIELD_HOME: Record<string, FieldHome> = {
  ...homes("shape", "shape"),
  ...homes("run", "experience workload service runner_pool_id confinement_class run_in"),
  ...homes("harnesses", "tools startup"),
  ...homes("files", "workspaces drive drives start_folder no_repositories_or_drives"),
  ...homes("tools", "components overrides"),
  ...homes("review", "resources inline_policy"),
  ...homes("document", "ends_after_sec no_end image allowed_image devcontainer_repo devcontainer_ref placement runner_id containers " +
    "policy_id preset preset_version agent task repo workspace_id interactive task_mode interactive_start seed_auto_tools " +
    "tool_approvals integration_id model_provider"),
  ...homes("excluded", "title description correlation_id client environment mode_contract max_wait_sec start_at start_time_zone inputs policy_overlay local_folder keep_work_folder machine machine_kind gpu macos_base windows_image desktop_window wall_preset model"),
  ...homes("review", policy(POLICY_REVIEW)),
  ...homes("document", policy(POLICY_DOCUMENT)),
};

/** Known subpaths whose home differs from their top-level field's. Array indices are written `[]`. */
export const FIELD_HOME_OVERRIDES: Record<string, FieldHome> = {
  "workload.agent": "harnesses",
  "workload.task": "harnesses",
  "workload.command": "run",
  "resources.disk_mib": "files",
  "tools[].model_provider": "tools",
  "tools[].tool_rules": "tools",
  "tools[].default_effect": "tools",
};

export const REVIEW_GROUP_OF_FIELD: Record<string, ReviewGroupId> = {
  ...groups("run", policy("ui_apps") + " shape experience workload service interactive task_mode interactive_start agent task preset preset_version title description correlation_id client environment mode_contract max_wait_sec start_at start_time_zone policy_overlay local_folder containers"),
  ...groups("where", "machine machine_kind gpu macos_base windows_image desktop_window run_in runner_pool_id confinement_class placement runner_id image allowed_image devcontainer_repo devcontainer_ref " +
    policy("min_confinement_class")),
  ...groups("work", "workspaces drive drives start_folder no_repositories_or_drives keep_work_folder repo workspace_id inputs " + policy("workspace_mounts workspace_repos")),
  ...groups("tools", "tools startup components model_provider model integration_id seed_auto_tools tool_approvals wall_preset " + policy("desktop")),
  ...groups("access", "overrides policy_id inline_policy " + policy(`${POLICY_REVIEW} llm_inspection recording recording_output data_out outage local_folders kernel refuse_ip_literals`)),
  ...groups("limits", "resources ends_after_sec no_end " + policy("resources auto_stop_after_sec")),
};

/** The request-rule refusals of a run (internal/api/reasons_component_request_rules.go): the person fixes each by removing a component on the Tools step. */
export const COMPONENT_REQUEST_RULES_REASONS = ["component_request_rules_off", "component_request_rules_limit"] as const;
export type ComponentRequestRulesReason = (typeof COMPONENT_REQUEST_RULES_REASONS)[number];

/** Every reason a preflight or create refusal can carry that the console names. */
export type KnownLaunchReason = ComponentGateReason | ComponentRequestRulesReason | ImageAdmissionReason | KeptMachineReason | NewRunReason | PlacementReason | RunModeReason | RunnerPoolReason | ScheduleReason | TemplateReason | WorkspaceDoorReason;

/** Written out key by key, so a new reason without a home fails typecheck. */
export const HOME_OF_REASON: Record<KnownLaunchReason, FieldHome> = {
  placement_invalid: "document", image_conflict: "document", image_digest_required: "document", image_admission_no_policy: "document", image_signature_missing: "document",
  image_signature_invalid: "document", image_attestation_missing: "document", image_admission_unavailable: "document", allowed_image_invalid: "document",
  workspace_target_invalid: "files", workspace_target_overlap: "files", workspace_pin_conflict: "files",
  workspace_selection_invalid: "files", workspace_repo_unknown: "files", run_ref_invalid: "files",
  workspace_ado_org_conflict: "files",
  workspace_repo_not_admitted: "files", repo_url_credentials: "files", capability_workspace: "files", capability_workspace_provider: "files",
  resources_invalid: "review", request_field_unavailable: "review",
  override_invalid: "tools", override_refused: "tools",
  // The way out is the Tools step, where the component can be removed; the run's image is set in the run document.
  component_image_unmet: "tools",
  placement_unavailable: "run", placement_denied: "run", placement_trusted_output: "run",
  runner_offline: "run", runner_at_capacity: "run", runner_limits_unset: "run", runner_ambiguous: "run", runner_not_found: "run", runner_unclaimed: "run", runner_revoked: "run",
  runner_token_invalid: "run", runner_claim_mismatch: "run", runner_posture_unmet: "run", runner_trust_changed: "run", runner_trust_required: "run", runner_keystore_unavailable: "run",
  runner_recording_off: "run", recording_store_off: "run",
  runner_action_pending: "run", runner_draining: "run", relay_runner_mismatch: "run", relay_required: "run", relay_route_refused: "run",
  placement_credential: "run", placement_component_self_defined: "tools", placement_capability: "tools",
  component_request_rules_off: "tools", component_request_rules_limit: "tools",
  delivery_via_org: "tools", delivery_runner_resident: "tools", delivery_not_via_org: "tools",
  via_org_destination_refused: "tools", via_org_cap_exceeded: "tools",
  placement_local_path: "files",
  run_mode_required: "run", run_mode_invalid: "run", run_mode_conflict: "run", run_background_only: "run",
  start_folder_invalid: "files", main_drive_unenforceable: "files",
  run_shape_conflict: "shape",
  run_service_shape: "run",
  // An application needs its app, so the way out is the shape: pick another, since the console has no field for the app.
  run_application_ui_apps_denied: "shape",
  runner_pool_invalid: "run", runner_pool_required: "run", runner_pool_not_found: "run", runner_pool_unavailable: "run",
  runner_pool_default_unavailable: "run", runner_pool_stale: "run", runner_pool_no_eligible_member: "run",
  runner_pool_member_mismatch: "run", runner_pools_unavailable: "run", runner_pool_run_type_not_allowed: "run", runner_pool_run_type_missing: "run",
  runner_pool_barrier_not_allowed: "run", runner_pool_queue_full: "run", runner_pool_full: "run",
  scheduled_runs_off: "run", scheduled_runs_unavailable: "run", start_at_invalid: "run", start_at_past: "run", start_at_too_far: "run",
  template_document_invalid: "document", template_version_unsupported: "document", template_field_unknown: "document",
  template_field_invalid: "document", template_field_excluded: "document", template_secret_refused: "document",
  template_run_state_refused: "document", template_metadata_in_content: "document", template_field_unavailable: "document",
  template_coverage_invalid: "document",
  template_dependency_missing: "tools",
  template_shared_field_refused: "review", template_scope_forbidden: "review", template_group_unverified: "review",
  template_not_found: "review", template_revision_conflict: "review", templates_unavailable: "review",
  template_name_taken: "review", template_limit_reached: "review", template_policy_field_refused: "review",
  harness_not_installed: "harnesses", harness_set_no_image: "harnesses", harness_set_custom_image: "harnesses",
  harness_providers_conflict: "harnesses", multi_agent_tasks_off: "harnesses",
  // A refusal of the run's kept machine: the choice is on the Run step, under Where should it run.
  ...(Object.fromEntries(Object.values(KEPT_MACHINE_REASON).map((r) => [r, "run"])) as Record<KeptMachineReason, FieldHome>),
};

/** The one field a refusal names, where it names one: the run's runner, chosen through its pool. */
export const FIELD_OF_REASON: Partial<Record<KnownLaunchReason, string>> = {
  placement_credential: "runner_pool_id",
  // A refusal of the run's kept machine marks the Where row, where Review shows the machine.
  ...(Object.fromEntries(Object.values(KEPT_MACHINE_REASON).map((r) => [r, "machine"])) as Record<KeptMachineReason, string>),
};

/** A document path's Review group: its top-level field's (or `inline_policy.<name>`). */
export function groupOfPath(path: string): ReviewGroupId | undefined {
  const [top, policyField] = path.replace(/\[\d*\]/g, "").split(".");
  return (top === "inline_policy" && policyField && REVIEW_GROUP_OF_FIELD[`inline_policy.${policyField}`]) || REVIEW_GROUP_OF_FIELD[top];
}

/** A refusal's step; a reason the console does not know goes to Review. */
export const homeOfReason = (reason: string): FieldHome =>
  (HOME_OF_REASON as Record<string, FieldHome>)[reason] ?? "review";

/** The request field every refusal of a window on the Mac names: the console clears that choice, never blocks on it. */
export const DESKTOP_WINDOW_FIELD = "desktop_window";

/** The step that changes the request field a refusal names (the envelope's `field`), where it differs by field
 *  within one reason: a macOS VM's placement refusal names the machine kind, a harness or the run's size, and every
 *  refusal of a window on the Mac names desktop_window, which the Run step sets. */
export const HOME_OF_REFUSAL_FIELD: Record<string, FieldHome> = {
  machine_kind: "run", macos_base: "run", desktop_window: "run", interactive_start: "harnesses", harness: "harnesses", resources: "review",
  // The wall preset is chosen on Tools: a run that the No network preset cannot serve goes back there (B1).
  wall_preset: "tools",
};

/** The create refusal for a run that needs a host while its wall preset allows none; the console has no typed reason for it. */
export const NO_NETWORK_NEEDS_EGRESS = "no_network_needs_egress";

/** A refusal's step: its field's, when the console knows that field, else its reason's. */
export const homeOfRefusal = (reason: string, field = ""): FieldHome =>
  HOME_OF_REFUSAL_FIELD[field] ?? (reason === NO_NETWORK_NEEDS_EGRESS ? "tools" : reason === DRIVE_AGENT_CONFIG_OFF ? "files" : homeOfReason(reason));

/** A document path's home: the longest known subpath, else its top-level field (or `inline_policy.<name>`). */
export function homeOfPath(path: string): FieldHome | undefined {
  const parts = path.replace(/\[\d+\]|\.\d+(?=\.|$)/g, "[]").split(".");
  for (let n = parts.length; n > 1; n--) {
    const home = FIELD_HOME_OVERRIDES[parts.slice(0, n).join(".")];
    if (home) return home;
  }
  const [top, policyField] = parts.map((p) => p.replace(/\[\]$/, ""));
  return top === "inline_policy" && policyField ? FIELD_HOME[`inline_policy.${policyField}`] : FIELD_HOME[top];
}
