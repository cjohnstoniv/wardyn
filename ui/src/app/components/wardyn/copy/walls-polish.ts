/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's polish strings: the keys strip, the keys and legend help, the Ultra quality and the run view's scrub. The rest of the view's words live in
// walls-view.ts and walls-citadel.ts.

export const WALLS_POLISH = {
  keysHome: "home",
  keysBack: "back",
  keysList: "list",
  keysMotion: "motion",
  keysSearch: "search",
  keysStep: "step",
  keysGates: "gates",
  keysNext: "next",
  keysHelp: "help",
  keysApprovals: "jump to the approvals link",
  helpTitle: "Keys and legend",
  qualityUltra: "Ultra",
  scrubPausedAt: (time: string) => `Paused at ${time}`,
  scrubBackToLive: "Back to live",
  scrubLabel: "Pick a moment in the last 15 minutes",
} as const;
