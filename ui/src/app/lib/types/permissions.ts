/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Permissioning wire types (0.6 pillar 2) — mirrors internal/types.CapabilityGrant
// and the two response bodies in internal/api/permissions.go. `capability` is a
// plain string on the wire for the same reason it is in Go: the closed kind set
// lives in ONE place per side (capabilityKinds there, CAPABILITY_KINDS in
// lib/permissions-copy.ts here), and a stored kind this build doesn't know is
// inert rather than a parse error.

export type CapabilitySubjectType = "user" | "group" | "user_type" | "all";
export type CapabilityEffect = "allow" | "deny";

// One row of the grant table: "subject S may (or may not) use capability C at
// value V". `subject` is "" for subject_type "all" (there is nothing for it to
// name); user/group subjects are stored lowercased server-side, and a
// user_type subject is the type's id, verbatim.
export interface CapabilityGrant {
  id: string;
  subject_type: CapabilitySubjectType;
  subject: string;
  capability: string;
  value: string;
  effect: CapabilityEffect;
  created_at: string;
  created_by?: string;
  // F4-F5/F6-F5 — RESPONSE-ONLY: this row names a capability kind this build
  // doesn't know (internal/api/permissions.go's grantView embeds
  // types.CapabilityGrant + this flag), so the stored row is inert rather
  // than a parse error. Absent/false on a live capability.
  inert?: boolean;
}

// GET /permissions — the admin screen's whole data need in one call.
// `enforcement` is the per-kind switch map; an ABSENT key means "not enforced",
// which is the zero-config default an upgraded 0.5 deployment carries.
// `etag` is the response's ETag, which hashes `enforcement` alone (never the
// grants): the If-Match a PUT /permissions/enforcement built from this map sends.
export interface PermissionsSnapshot {
  grants: CapabilityGrant[];
  enforcement: Record<string, boolean>;
  etag?: string | null;
}

// GET /me/capabilities — the member-safe twin: only what the CALLER holds.
// groups_snapshot_stale is the nil-vs-empty distinction: a session recorded
// before Wardyn stamped groups can't have its group grants resolved at all,
// which reads as "can't tell yet", never as "holds no group grants".
export interface MeCapabilities {
  grants: CapabilityGrant[];
  enforcement: Record<string, boolean>;
  session_groups: string[];
  groups_snapshot_stale: boolean;
  // capKindsVersion: bumped when the set of capability kinds changes.
  kinds_version: number;
  // The self_host_runner feature, answered as POST /me/runners/tokens would. False: Personal runners are off for the
  // caller. Absent (an older server) reads as allowed: the refusal copy never shows on a guess.
  may_self_host_runner?: boolean;
}

// POST /permissions/grants — the natural key plus the effect. Identity
// (id/created_at/created_by) is always server-assigned and never sent.
export interface CapabilityGrantInput {
  subject_type: CapabilitySubjectType;
  subject: string;
  capability: string;
  value: string;
  effect: CapabilityEffect;
  // Refuse an allow whose key a deny holds (409 capability_grant_deny_held) rather than flip it: "Available to"
  // sends it, since its list shows no denies.
  keep_deny?: boolean;
}

// GET/PUT /permissions/availability/{kind}/{value} — one resource's
// "Available to" control (user-types design §2.6): the restricted bit, plus
// the allow rows that already name this exact value (the "Only…" list).
// Mirrors internal/api/permissions_availability.go's availabilityView.
export interface AvailabilityView {
  kind: string;
  value: string;
  restricted: boolean;
  allowed_by: CapabilityGrant[];
  // Images only, read-only: the registry-prefix allow rows that cover this value.
  covered_by?: { prefix: string; who: { subject_type: CapabilitySubjectType; subject: string } }[];
  // The `user` rows in allowed_by that no known person can match, or that match more than one (an OIDC
  // deployment only).
  warnings?: { grant_id: string; subject: string; kind: "unknown_person" | "unverified_email" | "email_unconfirmed" | "several_people" }[];
}
