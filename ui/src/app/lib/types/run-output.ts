/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// GET /runs/{id}/output — mirrors runOutputResponse (internal/api/run_output.go).
export interface RunOutput {
  output: string;
  /** The output does not start at the run's first byte. */
  truncated: boolean;
  /** A final capture attempt; later recording uploads may improve it. */
  complete: boolean;
  /** "stdout", "pane_snapshot", or "recording"; the latter two require the recording reader gate. */
  source: string;
  incomplete: boolean;
  capture_gap: boolean;
  /** "run": masked against the run's complete manifest; "globals_only": not. */
  mask_scope?: string;
  captured_at?: string;
  /** No later upload to the capture this was read from will change it; a later start or new cast can replace it. Absent from an older server. */
  flushed?: boolean;
  /** Each agent's state in a background run with several agents; absent otherwise. */
  agents?: RunAgentState[];
}

/** One agent of a run with several agents: running, or exited with its code. */
export interface RunAgentState {
  agent: string;
  state: "running" | "exited";
  exit_code?: number;
}
