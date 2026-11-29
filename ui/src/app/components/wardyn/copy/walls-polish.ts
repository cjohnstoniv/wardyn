/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's polish strings: the keys strip, the keys and legend help, the Ultra quality and the run view's scrub. The rest of the view's words live in
// walls-view.ts and walls-citadel.ts.

export const WALLS_POLISH = {
  keysHome: "home", // PROPOSED
  keysBack: "back", // PROPOSED
  keysList: "list", // PROPOSED
  keysMotion: "motion", // PROPOSED
  keysSearch: "search", // PROPOSED
  keysStep: "step", // PROPOSED
  keysGates: "gates", // PROPOSED
  keysNext: "next", // PROPOSED
  keysHelp: "help", // PROPOSED
  keysApprovals: "jump to the approvals link", // PROPOSED
  helpTitle: "Keys and legend", // PROPOSED
  qualityUltra: "Ultra", // PROPOSED
  scrubPausedAt: (time: string) => `Paused at ${time}`, // PROPOSED
  scrubBackToLive: "Back to live", // PROPOSED
  scrubLabel: "Pick a moment in the last 15 minutes", // PROPOSED
} as const;
