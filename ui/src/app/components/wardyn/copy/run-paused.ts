/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's banner for a run a person paused (paused_reason "manual" or "stopped") and for one whose Resume is
// starting the agent again ("resuming"). The two automatic pauses ("waiting", "idle") keep their words in run-lifetime.ts.
// A paused run stays RUNNING: paused_at and paused_reason are the pause, set before the pause answers.

export const RUN_PAUSED = {
  /** paused_reason "manual": a person paused it and its agent is frozen in place. */
  MANUAL_TITLE: "Paused by a person",
  MANUAL_BODY: "The agent is frozen and keeps its memory. Press Resume to carry on where it left off.",
  /** paused_reason "stopped": a person paused it and the agent was stopped; the sandbox, drive and harness state are kept. */
  STOPPED_TITLE: "Paused by a person, agent stopped",
  STOPPED_BODY: "The sandbox and its files are kept. Press Resume to start the agent again.",
  /** paused_reason "resuming": a Resume claimed the stopped pause. A resume that ended before the agent started leaves it so, for a retry. */
  RESUMING_TITLE: "Resuming",
  RESUMING_BODY: "A resume was started. If the agent has not come back, resume again.",
  /** The run header's sentence for a RUNNING run with a pause on record, in place of "working". */
  HEADER_SENTENCE: "Paused. Nothing is running until it is resumed.",
} as const;
