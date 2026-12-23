/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Live-run evidence reads (the run-detail cockpit's widgets). These mirror
// internal/api/run_files.go and internal/api/run_resources.go — hand-maintained,
// with no parity test between the two, so a field renamed on the Go side is a
// runtime TypeError the console only catches in e2e. Change both together.

// ONE changed path in a run's workspace (GET /runs/{id}/files).
export interface RunFileStat {
  path: string;
  // git's porcelain code, position padding trimmed: "M", "A", "D", "??", "MM"…
  // Absent when the file was in the diff but not in `git status`.
  status?: string;
  // Optional on purpose, and the widget must keep them optional: a count that
  // was never read — a binary file, an untracked file (numstat never lists
  // one) — is ABSENT, not 0. Rendering `+0 −0` for a binary asset the agent
  // just rewrote is a claim that nothing changed, which is false. Never
  // `?? 0` these at the render site.
  added?: number;
  deleted?: number;
  // git declined to count lines ("-" in numstat).
  binary?: boolean;
}

export interface RunFilesResult {
  // "git" when we read a work tree; "none" when the workspace genuinely isn't
  // one; "unknown" when git ran and failed for some OTHER reason (most often it
  // is missing from the sandbox image). The last two are deliberately distinct:
  // collapsing them made the console blame the workspace for an image problem.
  vcs: "git" | "none" | "unknown" | (string & {});
  files: RunFileStat[];
  /** The in-sandbox directory actually inspected. On vcs:"none" this is what
   *  separates "no repo here" from "we looked in the wrong place" — the mount
   *  target is configurable per workspace source. Show it. */
  path?: string;
  // We stopped counting. Always present, including when false.
  truncated: boolean;
}

// Sandbox resource usage (GET /runs/{id}/resources).
//
// EVERY metric is optional, and that is the entire point of this shape. gVisor
// (the Vault tier) presents a synthetic procfs/sysfs and may withhold the
// cgroup files, so a metric the sandbox did not report comes back ABSENT. The
// widget renders RUN_COCKPIT.metricUnavailable for it. A 0 here would tell an
// operator a governed workload is using no memory — do not default these.
export interface RunResources {
  /** 0–100, already divided by core count. */
  cpu_percent?: number;
  memory_used_bytes?: number;
  /** Only present when a real limit was readable — `memory.max: "max"` falls
   *  back to MemTotal, and stays absent if that was unreadable too. */
  memory_limit_bytes?: number;
  disk_written_bytes?: number;
  /** Space occupied now, not disk_written_bytes' running write total. Beside
   *  disk_cap_bytes it is the bytes that cap counts; without one, the
   *  sandbox's root filesystem, image included (run_resources.go diskReading). */
  disk_used_bytes?: number;
  /** The run's ephemeral disk cap, present ONLY when a driver enforces it AND
   *  disk_used_bytes was measured the way that enforcement counts — never a
   *  denominator for a number about other bytes. Absent means: render
   *  disk_used_bytes with no bar. */
  disk_cap_bytes?: number;
  process_count?: number;
}
