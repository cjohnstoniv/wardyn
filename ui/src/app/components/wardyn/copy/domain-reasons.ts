/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The written reason for a broad allowlist entry (a wildcard or a host many tenants share), on a unit's editor.
// Strings are the governance mock's States 22 and 23.
export const DOMAIN_REASONS = {
  TITLE: "Reasons for broad entries",
  LEAD: "Wildcards and shared hosts need a written reason. Security admins see it on each run that uses the entry; the run's owner does not.",
  REASON_HINT: "Reason (required for wildcards and shared hosts)",
  PLACEHOLDER: "Say why runs in this unit need every host under this name.",
  NO_REASON: "No reason recorded",
  LEGACY_HINT: "Saved before reasons were required. It keeps working; add a reason when you can.",
  REQUIRED_TITLE: "Add a reason before saving",
} as const;
