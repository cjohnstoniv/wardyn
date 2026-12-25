/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { CapabilitySubjectType } from "../types";
import { USER_TYPE_STANDARD } from "../types/user-types";
import type { GovernanceUnit } from "./governance";

// governanceUnitResponse: the saved row plus the OMISSION warnings the
// server composed. `warnings` is `omitempty` on the wire, so it is coerced to
// an array here and the screen never guards it.
//
// The console renders those strings VERBATIM, in response order — they are the
// server's own prose, more specific than any frozen sentence could be
// (governance-prompt.md section 7.4).
export interface GovernanceUnitWrite {
  unit: GovernanceUnit;
  warnings: string[];
}

// The POST /governance/memberships body.
export interface GovernanceMembershipInput {
  subject_type: CapabilitySubjectType;
  subject: string;
  unit_id: string;
  priority: number;
  home?: boolean;
}

// The POST /governance/check body — the two claim lists
// ResolveGovernanceUnit itself takes, so the server has nothing to derive.
//
// The console's claims field is kind-LESS (one textarea, the People step's own
// shape), so it sends every typed line in BOTH lists and the server offers each
// to both tiers. That is exactly what POST /access/preview already receives
// ({roles: lines, groups: lines}), and it is honest because the ANSWER names
// the tier that matched.
export interface GovernancePreviewInput {
  user_subjects: string[];
  groups: string[];
  // The user type id both previews send: the picker's choice, Standard when there is no picker. An empty value means "no type tier" to the
  // server, which is not what a signed-in person's run is given.
  user_type: string;
  // One of the person's units (id or exact name) to answer `effective` for; absent: the home one.
  run_in?: string;
}

// One kind-LESS claims textarea onto the two typed wire lists the governance
// preview takes. The user-drive preview posts the same body from a field with
// an order of its own: drivePreviewClaims below.
//
// The ONE thing decided here is ORDER, never precedence. The user tier's
// tie-break is POSITION in user_subjects (the resolver's array_position) and
// the enforcement path builds it sign-in-subject first, email second
// (capabilitySubjects) — so an "@" line sorts last and a preview agrees with
// what actually binds the member. Array.prototype.sort is stable, so every
// other line keeps the order it was typed in. The ranking itself stays in SQL.
export function previewClaims(claims: string, userType: string = USER_TYPE_STANDARD): GovernancePreviewInput {
  const lines = claims
    .split("\n")
    .map((c) => c.trim())
    .filter(Boolean);
  return {
    user_subjects: [...lines].sort((a, b) => Number(a.includes("@")) - Number(b.includes("@"))),
    groups: lines,
    user_type: userType || USER_TYPE_STANDARD,
  };
}

/** The drive preview's body. A launch names the storage object from the sign-in subject and then the email, by position,
 *  and matches groups apart from both, so the field takes them in that order: the subject on line 1, the email on line 2
 *  (empty when there is none), then roles and groups. A line 2 that is no address is the first of those. With none the
 *  list goes empty, which the server reads as groups it was not told, never as "in no group". */
export function drivePreviewClaims(claims: string, userType: string = USER_TYPE_STANDARD): GovernancePreviewInput {
  const [subject, second = "", ...rest] = claims.trimStart().split("\n").map((c) => c.trim());
  const email = second.includes("@") ? second : "";
  return {
    user_subjects: [subject, email].filter(Boolean),
    groups: (email ? rest : [second, ...rest]).filter(Boolean),
    user_type: userType || USER_TYPE_STANDARD,
  };
}

// governancePreviewResponse: which profile would bind a principal carrying
// those claims, and the tier of the assignment that won.
//
// EVERY field is `omitempty` on the wire, so an empty object is the answer for
// "no assignment matched" — the deployment ceiling. Same absent-key doctrine as
// DefaultPolicy's unit_name; the two present fields ship
// together, so the screen tests `unit_name` and reads the tier beside it.
export interface GovernancePreview {
  unit_id?: string;
  unit_name?: string;
  matched_tier?: CapabilitySubjectType;
  // Set (check route only) when a previewed subject is an issuer portal's person: the answer leaves out
  // the portal's unit pin.
  portal_pins_not_included?: boolean;
}
