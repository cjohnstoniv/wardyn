/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Whether a request's approval rules cannot be read, as the newest rows say, and what to tell the person after a choice above
// the cap was refused.
import type { ApprovalRequest } from "./types";
import { HttpError } from "./api/core";
import { RULES_UNREADABLE } from "../components/wardyn/copy/approvals";

// The newest row's own mark leads once the request is listed; the mark it opened with holds until then.
export const rulesUnreadableNow = (id: string, opening: boolean | undefined, ...lists: ApprovalRequest[][]): boolean => {
  const row = lists.flat().find((x) => x.id === id);
  return row ? !!row.rules_unreadable : !!opening;
};

// decision_scope_above_rule is refused for a unit's rule as well as for rules that cannot be read, so the refusal alone says
// nothing of an outage. The rows are read again and only the row's own mark switches the words to the Once wording; null
// leaves the server's refusal as it is.
export async function afterScopeRefusal(
  err: unknown,
  id: string,
  reread: () => Promise<unknown>,
  rows: () => ApprovalRequest[],
): Promise<string | null> {
  if (!(err instanceof HttpError) || err.reason !== "decision_scope_above_rule") return null;
  await reread().catch(() => {});
  return rows().find((x) => x.id === id)?.rules_unreadable ? RULES_UNREADABLE.AFTER_REFUSAL : null;
}
