/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's banner for a run a person paused (paused_reason "manual" or "stopped") and for one whose Resume is
// starting the agent again ("resuming"). The two automatic pauses ("waiting", "idle") keep their words in run-lifetime.ts.
// A paused run stays RUNNING: paused_at and paused_reason are the pause, set before the pause answers.

export const RUN_PAUSED = {
  /** paused_reason "manual": a person paused it. */
  MANUAL_TITLE: "Paused by a person",
  MANUAL_BODY: "A person paused this run. Press Resume to carry on where it left off.",
  /** paused_reason "stopped": a person paused it and asked for the agent to be stopped; the sandbox, drive and harness state are kept. */
  STOPPED_TITLE: "Paused by a person, agent stop requested",
  STOPPED_BODY: "A person asked for the agent to be stopped. The sandbox and its files are kept. Press Resume to start the agent again.",
  /** paused_reason "resuming": a Resume claimed the stopped pause. A resume that ended before the agent started leaves it so, for a retry. */
  RESUMING_TITLE: "Resuming",
  RESUMING_BODY: "A resume was started. If the agent has not come back, resume again.",
  /** The run header's sentence for a RUNNING run with a pause on record, in place of "working". It states the record only: an agent may have started, and a frozen sandbox keeps its proxy running. */
  HEADER_SENTENCE: "A pause is recorded for this run.",
  /** The header's sentence while a resume is recorded as claimed (paused_reason "resuming"), including one whose clear was interrupted. */
  HEADER_RESUMING_SENTENCE: "A resume was requested.",
} as const;
