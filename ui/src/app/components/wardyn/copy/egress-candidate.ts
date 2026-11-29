/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The candidate egress list section of a profile: an allowlist checked against the unit's allowed requests, a dry
// run that enforces nothing. The hint keeps `*.suffix` apart so it shows in mono.
export const EGRESS_CANDIDATE = {
  TITLE: "Candidate egress list",
  LEAD: "A candidate list changes nothing. Allowed requests are checked against it and counted in Walls.",
  HOSTS_LABEL: "Allowed hosts",
  HOSTS_HINT_BEFORE: "One host or ",
  HOSTS_HINT_SUFFIX: "*.suffix",
  HOSTS_HINT_AFTER:
    " per line, with an optional port. Sorted and lower-cased when saved. An empty list is a valid candidate. With an empty list, every request checked against a host counts as unlisted. Brokered requests are counted separately.",
  REVISION_LABEL: "Revision",
  REVISION_HINT: "The first 12 characters of the list's hash. Saving the same list keeps this revision.",
  SAVE: "Save",
  CLEAR: "Clear",
} as const;
