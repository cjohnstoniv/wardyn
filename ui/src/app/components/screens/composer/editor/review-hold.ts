/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which left-out entries of the server's checks hold a draft back from its way on: Review for a run, Propose or Save
// for a unit or a template. Every entry holds it except one the server filled in by itself: a clamped field the draft
// does not set is a default, shown and never held. A code this list has not heard of therefore holds too.
// (Codes: internal/assistant/dropped.go.)
import type { AssistantDropped } from "../../../../lib/api/assistant";

/** Whether the draft, as it would be saved, sets the field. */
export const draftSets = (draft: Record<string, unknown>, field?: string): boolean => !!field && draft[field] !== undefined && draft[field] !== null;

/** A clamped field the draft does not set: the server filling in a default, shown and never held. */
export const filledDefault = (d: { code?: string; host?: string; field?: string }, draft: Record<string, unknown>): boolean => d.code === "clamped" && !d.host && !!d.field && !draftSets(draft, d.field);

/** The entries that hold the draft back, in the server's order. */
export function heldEntries(dropped: readonly AssistantDropped[] | null | undefined, draft: Record<string, unknown>): AssistantDropped[] {
  return (dropped ?? []).filter((d) => !filledDefault(d, draft));
}
