/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Review's one ordered blocker list, in the order the design fixes:
// local issues, unsupported document fields, the template's unmet setup, the
// server's refusal, missing setup items, then a stale or unchecked result.

import { KEEP_NEW_RUN } from "../../../wardyn/copy/keep-machine";
import { NR_DOCUMENT } from "../../../wardyn/copy/new-run/document";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import { NR_HARNESSES } from "../../../wardyn/copy/new-run/harnesses";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_RUN_IN } from "../../../wardyn/copy/new-run/run-in";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { NR_SHAPE } from "../../../wardyn/copy/new-run/shape";
import { NR_TEMPLATES } from "../../../wardyn/copy/new-run/templates";
import { WALL_PRESETS } from "../../../wardyn/copy/wall-presets";
import { SERVICE_FORM_ERRORS as SE } from "../../../wardyn/copy/run-service";
import { WALL_PRESET_REASON } from "../../../../lib/api/wall-presets";
import { DRIVE_AGENT_CONFIG_OFF } from "../../../wardyn/copy/agent-config";
import { DRIVE_REFUSAL_REASON } from "../../../../lib/drive-refusals";
import type { ElevationOffer } from "../../../../lib/types/governance-requests";
import type { SetupItem } from "../../../../lib/types/preflight";
import type { TemplateSetupNeed } from "../../../../lib/types/templates";
import {
  DESKTOP_WINDOW_FIELD, FIELD_HOME_OVERRIDES, FIELD_OF_REASON, groupOfPath, homeOfPath, homeOfRefusal, REVIEW_GROUP_OF_FIELD, type FieldHome, type ReviewGroupId,
} from "../draft/field-homes";
import type { NewRunLocation } from "../draft/new-run-url";
import type { RunIntent } from "../draft/run-intent";
import { harnessIds } from "../lenses/lens-keys";
import { setupDoor } from "../lenses/tools-lens";
import { APP_PROBLEM_CODES, type AppProblemCode, type StepIssue, type StepIssueCode } from "../lenses/step-issues";
import { appIssueText } from "../steps/run/app-issue-text";
import type { RefusalFix } from "./mcp-refusal-fix";
import type { RunInBlocker } from "../steps/run/run-in-model";

export type BlockerKind = "local" | "gateway_off" | "unsupported" | "template_setup" | "template_unread" | "refusal" | "setup_item" | "stale";

export interface Blocker {
  id: string;
  kind: BlockerKind;
  text: string;
  /** Where the fix lives; absent when it lives on Review itself. */
  to?: NewRunLocation;
  /** The one field it names, when it names one: only that field's Review group shows it. */
  field?: string;
  /** A second line under the text: what else the person can do. */
  hint?: string;
  /** A missing secret the person can store here: the door Tools has (an add-secret fix that names the secret). */
  addSecret?: SetupItem;
  /** A unit the person can only ask for: the elevation to request, with the unit's offer. */
  requestElevation?: { unitId: string; offer: ElevationOffer };
  /** Buttons for an MCP server's refusal: a place to go, or the server removed from the draft. */
  fixes?: readonly RefusalFix[];
}

/** The screen a field's fix lives on. Review and excluded fields have none to link to. */
export function locationOfHome(home: FieldHome | undefined): NewRunLocation | undefined {
  if (!home || home === "review" || home === "excluded") return undefined;
  return home === "document" ? { screen: "document", format: "yaml" } : { screen: "step", step: home };
}

/** Every local issue code has a sentence of its own; a port row's problems name the name or port, so appIssueText builds them. */
const ISSUE_TEXT: Record<Exclude<StepIssueCode, AppProblemCode>, string> = {
  shape_required: NR_SHAPE.SHAPE_REQUIRED,
  harness_required: NR_HARNESSES.HARNESS_REQUIRED,
  task_required: NR_HARNESSES.TASK_ERROR,
  agent_task_required: NR_HARNESSES.AGENT_TASK_ERROR,
  command_required: NR_RUN.COMMAND_REQUIRED,
  pool_required: NR_RUN.POOL_HELP,
  app_required: NR_RUN.PORT_REQUIRED,
  service_port_invalid: SE.PORT_INVALID,
  service_path_invalid: SE.PATH_INVALID,
  service_interval_invalid: SE.EVERY_INVALID,
  service_failures_invalid: SE.FAILURES_INVALID,
  main_drive_size_required: NR_FILES.SIZE_ERROR,
  files_choice_required: NR_FILES.CHOOSE_FILES,
  starts_here_required: NR_FILES.STARTS_HERE_REQUIRED,
  doc_invalid: NR_DOCUMENT.DOC_INVALID,
  doc_unapplied: NR_DOCUMENT.DOC_UNAPPLIED,
};

const isAppProblem = (code: StepIssueCode): code is AppProblemCode => (APP_PROBLEM_CODES as readonly StepIssueCode[]).includes(code);

/** "inline_policy.model_provider" as "Model provider": the field named, not a sentence about it. */
const fieldLabel = (field: string): string => {
  const words = field.replace(/^inline_policy\./, "").replace(/_/g, " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
};

/**
 * Where a draft in the run-mode fields says what an older field said (run-mode-map.ts). Guided setup writes only
 * these, and the server refuses the older field beside them, so a need that names one is met here.
 */
const CARRIED: Record<string, (i: RunIntent) => boolean> = {
  interactive: (i) => i.experience !== undefined,
  task_mode: (i) => i.experience === "interactive" || i.workload !== undefined,
  interactive_start: (i) => i.experience !== undefined,
  agent: (i) => harnessIds(i).length > 0,
  task: (i) => Boolean((i.workload?.task ?? i.workload?.command ?? i.startup?.prompt ?? i.startup?.command)?.trim()),
};

/** True when the draft now specifies the field a template left for the person to set. */
export function specifies(intent: RunIntent, field: string): boolean {
  const record = intent as Record<string, unknown>;
  const policy = field.startsWith("inline_policy.") ? (intent.inline_policy as Record<string, unknown> | undefined) : undefined;
  return (policy ? policy[field.slice("inline_policy.".length)] : record[field]) !== undefined || Boolean(CARRIED[field]?.(intent));
}

export interface BlockerInput {
  issues: readonly StepIssue[];
  /** A CPU or memory field open on Review holds text the draft did not take: Launch would send the earlier figure. */
  limitsInvalid?: boolean;
  /** A later start with no time the server would take: the sentence the Run step shows under its timing inputs. */
  startProblem?: string;
  /** The draft keeps its work folder as a drive and the person is at their drive limit (#1991). */
  keepLimit?: { text: string; hint: string };
  unsupported: readonly string[];
  /** The refusal for harnesses no one declared image carries together (combinationReason), when the draft has them. */
  combination?: string;
  /** A macOS VM's CPU or memory ask is under the base's minimum: the sentence, which names the minimum. */
  macOSMinimum?: string;
  templateNeeds: readonly TemplateSetupNeed[];
  /** The template's needs are unread or could not be read: fail closed with the stale line. */
  templateUnread?: boolean;
  /** The server's refusal of this draft: its own sentence and reason, and the request field it names, if any. */
  refusal: { text: string; reason: string; field?: string } | null;
  setupItems: readonly SetupItem[];
  /** The buttons that answer the server's refusal of an MCP server that starts from a command (mcpRefusalFixes). */
  refusalFixes?: readonly RefusalFix[];
  /** An application server is drafted and this server's web app gateway is off, so its ports could never be opened. */
  gatewayOff?: boolean;
  /** The wall preset the draft chose, and whether this caller can no longer pick it (a launch or the list said so). */
  wallPreset?: { name: string; unavailable: boolean };
  /** The unit the draft runs in is one the person can only ask for: Launch waits for the ask, then for its answer. */
  runIn?: RunInBlocker;
  /** The draft keeps or resumes a machine and the read of the kept machines failed: Launch waits for the Run step's retry. */
  keptReadFailed?: boolean;
  /** The result for this draft is missing or older than a minute. */
  stale: boolean;
  /** The stale result is one the server did answer for this draft, now more than a minute old. */
  expired?: boolean;
}

export function buildBlockers(input: BlockerInput): Blocker[] {
  const out: Blocker[] = [];
  for (const i of input.issues) {
    out.push({ id: `local:${i.code}`, kind: "local", text: isAppProblem(i.code) ? appIssueText({ ...i, code: i.code }) : ISSUE_TEXT[i.code], to: locationOfHome(i.home) });
  }
  if (input.limitsInvalid) out.push({ id: "local:limits", kind: "local", text: NR_REVIEW.BLOCKER_LIMITS, field: "resources" });
  // Filed under the Run group, and linked to the step that holds the timing inputs.
  if (input.startProblem) out.push({ id: "local:start", kind: "local", text: input.startProblem, to: locationOfHome("run"), field: "experience" });
  if (input.combination) out.push({ id: "local:combination", kind: "local", text: input.combination, to: locationOfHome("harnesses") });
  if (input.macOSMinimum) out.push({ id: "local:macos_minimum", kind: "local", text: input.macOSMinimum, field: "resources" });
  if (input.keepLimit) out.push({ id: "keep:limit", kind: "local", ...input.keepLimit, to: locationOfHome("files"), field: "keep_work_folder" });
  if (input.keptReadFailed) out.push({ id: "kept:read", kind: "local", text: KEEP_NEW_RUN.READ_FAILED, to: locationOfHome("run"), field: "machine" });
  for (const path of input.unsupported) {
    out.push({ id: `unsupported:${path}`, kind: "unsupported", text: NR_REVIEW.BLOCKER_UNSUPPORTED(path), to: locationOfHome(homeOfPath(path) ?? "document"), field: path });
  }
  for (const need of input.templateNeeds) {
    out.push({ id: `template:${need.field}`, kind: "template_setup", text: NR_TEMPLATES.NEEDS_SETUP(fieldLabel(need.field)), to: locationOfHome(homeOfPath(need.field)), field: need.field });
  }
  if (input.templateUnread) out.push({ id: "template:unread", kind: "template_unread", text: NR_REVIEW.BLOCKER_STALE });
  // A wall preset that is gone is never swapped for Open: the choice stays, and Launch is held until another is picked.
  // The server's own sentence rides under it when it refused the check.
  const presetRefused = input.refusal?.reason === WALL_PRESET_REASON.UNKNOWN;
  if (input.wallPreset?.unavailable || presetRefused) {
    out.push({
      id: "wall_preset_unknown", kind: "refusal", text: WALL_PRESETS.UNAVAILABLE(input.wallPreset?.name || WALL_PRESETS.UNAVAILABLE_UNNAMED),
      to: { screen: "step", step: "tools" }, field: "wall_preset", ...(presetRefused && input.refusal && { hint: input.refusal.text }),
    });
  }
  // A unit the person can only ask for holds Launch with the ask; the server's own refusal of the same pick says it in
  // other words, and this blocker stands for it. A unit that left while Review was open is the server's sentence.
  const runIn = input.runIn;
  if (runIn?.kind === "ask") {
    out.push({
      id: "run_in:ask", kind: "refusal", text: NR_RUN_IN.BLOCKER_ASK(runIn.name), to: { screen: "step", step: "run" }, field: "run_in",
      requestElevation: { unitId: runIn.unitId, offer: runIn.offer },
    });
  } else if (runIn) {
    out.push({ id: "run_in:waiting", kind: "refusal", text: NR_RUN_IN.BLOCKER_WAITING(runIn.name), to: { screen: "step", step: "run" }, field: "run_in" });
  }
  // The server's own refusal of the same conflict says it in other words; the blocker above stands for it. The keep
  // blocker likewise says the member limit. A refusal of the window on the Mac is never a blocker: the choice is cleared
  // with its sentence and the draft checked again without it (window-choice.ts).
  if (
    input.refusal &&
    !presetRefused &&
    !(runIn && input.refusal.reason === "unit_not_a_context") &&
    input.refusal.field !== DESKTOP_WINDOW_FIELD &&
    !(input.keepLimit && input.refusal.reason === DRIVE_REFUSAL_REASON.MEMBER_LIMIT_REACHED)
  ) {
    const { reason, field: named = "" } = input.refusal;
    // The field the refusal names marks its Review group when Review shows that field (machine_kind, resources).
    const field = (groupOfPath(named) && named) || (FIELD_OF_REASON as Record<string, string | undefined>)[reason] || (reason === DRIVE_AGENT_CONFIG_OFF ? "drives" : undefined);
    out.push({ id: "refusal", kind: "refusal", text: input.refusal.text, to: locationOfHome(homeOfRefusal(reason, named)), ...(field && { field }), ...(input.refusalFixes?.length && { fixes: input.refusalFixes }) });
  }
  for (const item of input.setupItems) {
    out.push({ id: `setup:${item.id}`, kind: "setup_item", text: item.detail || item.label, to: { screen: "step", step: "tools" }, ...(setupDoor(item) === "add" && { addSecret: item }) });
  }
  if (input.gatewayOff) {
    out.push({ id: "gateway_off", kind: "gateway_off", text: NR_REVIEW.BLOCKER_GATEWAY_OFF, to: { screen: "step", step: "run" }, field: "inline_policy.ui_apps" });
  }
  // A stale result only matters when nothing else already holds Launch.
  if (input.stale && out.length === 0) out.push({ id: "stale", kind: "stale", text: input.expired ? NR_REVIEW.BLOCKER_EXPIRED : NR_REVIEW.BLOCKER_STALE });
  return out;
}

/** Every path with a home: the registry fields and the subpaths homed apart from their field. */
const HOMED_PATHS = [...Object.keys(REVIEW_GROUP_OF_FIELD), ...Object.keys(FIELD_HOME_OVERRIDES)];

/**
 * The Review groups a blocker's fix lives under: the group of the one field it names, else every group
 * showing a field the step it links to edits.
 */
export function groupsBlockedBy(blockers: readonly Blocker[]): Set<ReviewGroupId> {
  const out = new Set<ReviewGroupId>();
  for (const b of blockers) {
    const step = b.to?.screen === "step" ? b.to.step : undefined;
    const groups = b.field ? [groupOfPath(b.field)] : HOMED_PATHS.filter((p) => step && homeOfPath(p) === step).map(groupOfPath);
    for (const g of groups) if (g) out.add(g);
  }
  return out;
}

/** The Azure DevOps sign-in item: its Tools-step door lives in the policy preview, not in the preflight alone. */
const isAdoSignIn = (i: SetupItem): boolean => i.kind === "repo_credential" && i.fix?.action === "sign_in" && i.fix.target === "azure_devops";

/**
 * Missing setup items of a result: the checklist and the access block's own, once each.
 * The Azure DevOps sign-in item holds Launch only when the policy preview shows the same
 * item, so the Tools step it links to has its door; otherwise Launch stays open and the
 * launch refusal opens that door.
 */
export function missingSetup(
  result: { setup_items?: SetupItem[]; access?: { setup: SetupItem[] } } | null,
  preview?: { access?: { setup: SetupItem[] } } | null,
): SetupItem[] {
  const seen = new Set<string>();
  return [...(result?.setup_items ?? []), ...(result?.access?.setup ?? [])].filter((i) => {
    if (i.status !== "missing" || seen.has(i.id)) return false;
    if (isAdoSignIn(i) && !preview?.access?.setup.some((p) => p.id === i.id && p.status === "missing")) return false;
    seen.add(i.id);
    return true;
  });
}
