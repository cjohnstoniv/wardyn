/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { TERMINAL_RUN_STATES, type AgentRun, type RunState } from "./runs";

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
