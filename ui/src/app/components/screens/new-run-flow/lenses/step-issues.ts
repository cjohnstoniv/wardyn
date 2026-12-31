/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { FieldHome } from "../draft/field-homes";
import type { RunIntent } from "../draft/run-intent";

export type NewRunStep = "shape" | "run" | "harnesses" | "files" | "tools";
export const NEW_RUN_STEPS: readonly NewRunStep[] = ["shape", "run", "harnesses", "files", "tools"];

/** What is wrong with one field of a port row. */
export const APP_PROBLEM_CODES = ["app_name_invalid", "app_name_duplicate", "app_port_invalid", "app_port_duplicate", "app_path_invalid"] as const;
export type AppProblemCode = (typeof APP_PROBLEM_CODES)[number];

export type StepIssueCode =
  | AppProblemCode
  | "shape_required"
  | "harness_required"
  | "task_required"
  | "agent_task_required"
  | "command_required"
  | "pool_required"
  | "app_required"
  | "service_port_invalid"
  | "service_path_invalid"
  | "service_interval_invalid"
  | "service_failures_invalid"
  | "main_drive_size_required"
  | "files_choice_required"
  | "starts_here_required"
  | "doc_invalid"
  | "doc_unapplied";

/**
 * A local completeness issue. The sentence for each code is a canon string in
 * the copy modules; the issue carries only where the fix lives and which
 * control to focus.
 */
export interface StepIssue {
  home: FieldHome;
  code: StepIssueCode;
  /** DOM id of the control a failed Continue focuses. */
  focus: string;
  /** The port an application issue names (a duplicate says which). */
  port?: number;
  /** The name an application issue names (a duplicate says which). */
  name?: string;
}

/** The control ids step bodies give the fields an issue points at. */
export const ISSUE_FOCUS: Record<StepIssueCode, string> = {
  shape_required: "nr-workload",
  harness_required: "nr-harness",
  task_required: "nr-task",
  agent_task_required: "nr-task",
  command_required: "nr-command",
  pool_required: "nr-pool",
  app_required: "nr-app-add",
  service_port_invalid: "nr-service-port",
  service_path_invalid: "nr-service-path",
  service_interval_invalid: "nr-service-every",
  service_failures_invalid: "nr-service-failures",
  app_name_invalid: "nr-app-name-0",
  app_name_duplicate: "nr-app-name-0",
  app_port_invalid: "nr-app-port-0",
  app_port_duplicate: "nr-app-port-0",
  app_path_invalid: "nr-app-path-0",
  main_drive_size_required: "nr-main-drive-size",
  files_choice_required: "nr-files-choice",
  starts_here_required: "nr-starts-here",
  doc_invalid: "nr-document",
  doc_unapplied: "nr-document",
};

/** What a validator needs beyond the intent. Unknown facts never block: the server decides. */
export interface IssueContext {
  /** False only when the Run step's pool list is loaded and offers no default. */
  poolDefault?: boolean;
}

export const issue = (home: FieldHome, code: StepIssueCode): StepIssue => ({ home, code, focus: ISSUE_FOCUS[code] });

export type StepValidator = (intent: RunIntent, ctx: IssueContext) => StepIssue[];
