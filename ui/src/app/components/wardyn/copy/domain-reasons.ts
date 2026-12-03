/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The written reason for a broad allowlist entry (a wildcard or a host many tenants share), on a unit's editor and
// on the Wardyn boundary. Strings are the governance mock's States 22 (a unit) and 23 (the boundary).
export const DOMAIN_REASONS = {
  // A new unit has no name yet: the title then has no separator after it.
  TITLE: (owner: string) => (owner ? `Allowed hosts · ${owner}` : "Allowed hosts"),
  LEAD: "Wildcards and shared hosts need a written reason. Security admins see it on each run that uses the entry; the run's owner does not.",
  SINGLE_HOST: "A single host needs no reason.",
  REASON_HINT: "Reason (required for wildcards and shared hosts)",
  PLACEHOLDER_UNIT: "Say why runs in this unit need every host under this name.",
  PLACEHOLDER_BOUNDARY: "Say why runs need every host under this name.",
  NO_REASON: "No reason recorded",
  LEGACY_HINT: "Saved before reasons were required. It keeps working; add a reason when you can.",
  REQUIRED_TITLE: "Add a reason before saving",
  REQUIRED_LINE: (entries: string) => `These entries need a written reason (a wildcard or shared host): ${entries}`,
} as const;
