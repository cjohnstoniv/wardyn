/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { AgentRun, RunState } from "./runs";

// Terminal run states: the run has finished and can no longer be killed.
// Mirrors the backend terminal guard in internal/api/runs.go. COMPLETED is the
// terminal-success state (agent exited 0) and MUST be included — omitting it
// left the Kill button enabled on finished runs (the backend then 409s).
export const TERMINAL_RUN_STATES: readonly RunState[] = [
  "COMPLETED",
  "STOPPED",
  "ARCHIVED",
  "FAILED",
  "KILLED",
];

export function isTerminalRunState(state: RunState): boolean {
  return (TERMINAL_RUN_STATES as readonly string[]).includes(state as string);
}

// The ONE display fallback for "what is this run called?", used everywhere a run
// is named (the board, the table, the run-detail h1, audit, recording).
//
// It has to be shared because NEITHER field is sufficient alone: an interactive
// run may carry no task at all (an idle run with no boot seed — see
// CreateRunInput.interactive_start), and every run created before titles
// existed — plus every system run — carries no title. A site that reads one
// field directly renders a bare "—" for half the runs on the board.
export function runHeadline(run: Pick<AgentRun, "title" | "task">): string {
  return (run.title ?? "").trim() || run.task || "—";
}
