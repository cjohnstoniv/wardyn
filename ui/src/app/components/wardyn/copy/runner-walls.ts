/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A runner's walls: the limits on every run that starts on one runner, set by its owner (a person's runner) or by an
// admin or a security admin (an organisation's). The card never reuses Your walls' strings, which speak of "your"
// walls and runs and of the CLI (personal-walls.ts).
export const RUNNER_WALLS = {
  TITLE: "Walls for runs on this runner",
  LEDE: "Limits for every run that starts on this runner. They only narrow what a run already gets.",
  EMPTY: "No walls set. Runs on this runner follow their own policy.",
  REMOVE_ALL_TITLE: "Remove this runner's walls?",
  REMOVE_ALL_BODY: "Runs that start on this runner go back to their own policy.",
  SAVED: "Saved. Runs that start on this runner from now on use these walls.",
  LOAD_FAILED: "Couldn't load this runner's walls.",
  SAVE_FAILED: "Couldn't save this runner's walls.",
  /** Record at least with No minimum: the form's line when the runner sets none. */
  RECORDING_UNSET: "Runs on this runner are recorded at the level their policy or organisation sets.",
  /** The Policy tab's caption names this as the source of a setting the runner's walls changed. */
  RUN_SOURCE: "this runner's walls",
} as const;
