/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Whether a request's approval rules cannot be read, as the newest rows say; what is sent for a row from a handler held
// across a read; and what to tell the person after a choice above the cap was refused.
import { isHostCallRequest, isKubeCallRequest, rowCap, rulesUnreadableOff, type ApprovalRequest, type ApprovalScope } from "./types";
import { HttpError } from "./api/core";
import { RULES_UNREADABLE } from "../components/wardyn/copy/approvals";
import { aboveCap } from "../components/wardyn/reason-dialog";
import { policyStale } from "../components/wardyn/policy-changed-banner";

// The newest row's own mark leads once the request is listed; the mark it opened with holds until then.
export const rulesUnreadableNow = (id: string, opening: boolean | undefined, ...lists: ApprovalRequest[][]): boolean => {
  const row = lists.flat().find((x) => x.id === id);
  return row ? !!row.rules_unreadable : !!opening;
};

// A host hold whose proxy takes no Once: its yes reads as the run, so under unreadable rules nothing can be sent for it.
export const runOnlyHost = (r: ApprovalRequest): boolean =>
  isHostCallRequest(r) && !r.requested_scope.exact && r.requested_scope.accepts_once !== true;

// A decision from a handler that was drawn before the newest read: judged against the NEWEST row. Blocked when that row is
// no longer pending (a list that carries decided rows keeps the request under the same id), is marked and has no yes from the server, when the scope asked for is above the row's cap, or when it is a run-only host hold
// under unreadable rules. No row (not listed yet) is left to the server's own check.
export const sendBlocked = (row: ApprovalRequest | undefined, scope?: ApprovalScope): boolean =>
  !!row && (row.state !== "PENDING" || rulesUnreadableOff(row) || (!!scope && aboveCap(scope, rowCap(row))) || (!!row.rules_unreadable && runOnlyHost(row)));

// The newest row says its viewer cannot decide it. A row whose policy changed is marked for everyone, so its mark says
// nothing of the viewer and the stale-policy banner speaks for it instead (as on the live strip).
export const undecidableNow = (row: ApprovalRequest | undefined): boolean => !!row && row.decidable === false && !policyStale(row);

// At the moment of a direct send: nothing goes for a row the newest read marks undecidable or whose policy changed (the
// stale-policy banner closes the card's form; a handler drawn before it must not send either), as the strip's
// cardActableNow.
export const directSendOff = (row: ApprovalRequest | undefined): boolean => !!row && (row.decidable === false || policyStale(row));

// An approval of a held kubectl write is sent only while the newest row still names the same held call and carries its
// exact projection; a deny needs neither. A projection with empty arguments is a valid one.
export const kubeApproveBlocked = (row: ApprovalRequest | undefined, callSha256: string): boolean =>
  !row || row.state !== "PENDING" || !isKubeCallRequest(row) || row.requested_scope.call_sha256 !== callSha256 || row.call_text == null;

// decision_scope_above_rule is refused for a unit's rule as well as for rules that cannot be read, so the refusal alone says
// nothing of an outage. `reread` returns the rows of a read that landed, or null when it failed or an older answer was
// dropped; only a landed row's own mark switches the words to the Once wording, and never for a hold that takes no Once.
// null leaves the server's refusal as it is.
export async function afterScopeRefusal(
  err: unknown,
  id: string,
  reread: () => Promise<ApprovalRequest[] | null>,
): Promise<string | null> {
  if (!(err instanceof HttpError) || err.reason !== "decision_scope_above_rule") return null;
  const row = (await reread().catch(() => null))?.find((x) => x.id === id);
  // Only a viewer the server says may decide can choose Once; for anyone else the advice would point at a button that is off.
  return row?.rules_unreadable && row.decidable === true && !runOnlyHost(row) ? RULES_UNREADABLE.AFTER_REFUSAL : null;
}
