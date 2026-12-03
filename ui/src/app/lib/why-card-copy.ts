/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The "Why can't I?" card beside a refusal (approved board M2, Option A).
// Strings are byte-exact from the board; WHY_CARD.TEAM_FALLBACK is the one
// string the boards do not carry (see the lane's PR body).
export const WHY_CARD = {
  SET_BY: "Set by",
  OWNER: "Owner",
  ENFORCED: "Enforced",
  CAN_CHANGE: "Can change",
  NOT_LISTED: "Not listed",
  COPY_DETAILS: "Copy details",
  COPIED: "Copied",
  BOUNDARY: "Wardyn boundary",
  RUN_POLICY: "This run's policy",
  TEAM: (name: string) => `${name} walls`,
  TEAM_FALLBACK: "Your team's walls",
  // T4-c (board R16): the limit is the person's own walls, not an organisation's. Another reader of the run
  // sees whose they are.
  PERSONAL: "Your walls",
  PERSONAL_OTHER: (owner: string) => `${owner}'s walls`,
  CAN_CHANGE_PERSONAL: "You can, in Settings.",
  CAN_CHANGE_NOT_HERE: "Not from here. The owner can.",
  ENFORCED_AT_ATTACH: "By Wardyn, before the terminal opens",
  NO_WAY_TO_ASK: (owner: string) => `No way to ask is listed. Contact ${owner} directly.`,
  NO_OWNER: "This limit names no owner. Ask your Wardyn admin.",
  // The approval card's other walls: a runner's, an organisation's rules for an agent, and the Wardyn boundary, whose
  // ask line is the boundary refusal's own words, never its contact. A runner's owner and an organisation's runner get
  // no Can change row: the console has no place to change a runner's walls.
  RUNNER_WALLS: "This runner's walls",
  AGENT_RULES: (name: string) => `Your organisation's rules for ${name}`,
  CAN_CHANGE_RUNNER_OTHER: "Not from here. The runner's owner can.",
  CAN_CHANGE_AGENT_RULES: "A security admin can change them.",
  CAN_CHANGE_BOUNDARY: "A security admin can change the boundary.",
  ASK_BOUNDARY: "Ask a security admin to change the boundary.",
} as const;
