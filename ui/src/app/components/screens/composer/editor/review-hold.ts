/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which left-out entries of the server's checks hold a draft back from its way on: Review for a run, Propose or Save
// for a unit or a template. Every entry holds it except one the server filled in by itself: a clamped field the draft
// does not set is a default, shown and never held. A code this list has not heard of therefore holds too.
// (Codes: internal/assistant/dropped.go.)
import type { AssistantDropped } from "../../../../lib/api/assistant";

const isObject = (v: unknown): v is Record<string, unknown> => v !== null && typeof v === "object" && !Array.isArray(v);

/**
 * The policy the server clamps, as the draft would be saved: a run's body is its policy, and a template carries it in
 * its document's intent (inline_policy). Nothing else in a template is clamped, and the intent's own fields (its
 * resources, for one, the run's size request) are not the policy's.
 */
function policyOf(draft: unknown): Record<string, unknown> | null {
  if (!isObject(draft)) return null;
  if (!("document" in draft)) return draft;
  const doc = draft.document;
  const policy = isObject(doc) && isObject(doc.intent) ? doc.intent.inline_policy : undefined;
  return isObject(policy) ? policy : null;
}

/** Whether the draft, as it would be saved, sets the field. The server names a clamped field by its policy key (for example `first_use_approval`). */
export function draftSets(draft: unknown, field?: string): boolean {
  const policy = policyOf(draft);
  return !!field && !!policy && policy[field] !== undefined && policy[field] !== null;
}

/** A clamped field the draft does not set: the server filling in a default, shown and never held. */
export const filledDefault = (d: { code?: string; host?: string; field?: string }, draft: unknown): boolean => d.code === "clamped" && !d.host && !!d.field && !draftSets(draft, d.field);

/** The entries that hold the draft back, in the server's order. */
export function heldEntries(dropped: readonly AssistantDropped[] | null | undefined, draft: unknown): AssistantDropped[] {
  return (dropped ?? []).filter((d) => !filledDefault(d, draft));
}
