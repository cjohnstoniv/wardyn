/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A knob a list source keeps, read-only on a unit's editor and on the Wardyn boundary. Strings are the governance
// mock's States 24 (a unit), 25 (the boundary) and 26 (a source whose last update failed).
export const LIST_SOURCE = {
  KEPT: (source: string) => `Kept from the list ${source}. Change the list, not this field.`,
  UPDATED: (time: string, revision: string) => `Last updated ${time} (revision ${revision})`,
  FAILED: (source: string, at: string, from: string) => `Wardyn couldn't load ${source} at ${at}. The list from ${from} is still in force.`,
  REASON_HINT: "Reason, from the list",
  AT: (clock: string, day: string) => `${clock} on ${day}`,
  WHEN: (day: string, clock: string) => `${day}, ${clock}`,
  KNOB: { allowed_domains: "Allowed hosts", denied_domains: "Denied hosts" },
  NOT_KEPT: "Not kept from a list: edited here as before.",
} as const;
