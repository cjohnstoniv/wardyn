/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import {
  canDecideAdoCapability,
  canDecideApproval,
  isAdoCapabilityRequest,
  isExactCallRequest,
  rulesUnreadableOff,
  type ApprovalRequest,
} from "../../../lib/types";
import { runOnlyHost } from "../../../lib/rules-unreadable";

/**
 * True when the run waits on a decision this viewer cannot make (an admin-only credential or tool call).
 * The Runs list says "Waiting for an admin" for the same case, so the run page's header and Overview bar
 * use this one predicate rather than telling the viewer it is their turn.
 *
 * A re-auth row is excluded from the predicate: no admin decides it, and the person who can fix it is the
 * credential's own owner. An Azure DevOps escalation the viewer owns is excluded too, because
 * canDecideApproval does not know the ownership carve-out (canDecideAdoCapability does). One MCP call or held kubectl
 * write the viewer may decide (the server's per-row verdict, else ownership) is excluded the same way.
 */
// A marked row nobody can act on until the rules can be read: no server yes, or a hold that takes no one-request answer.
const retryRow = (p: ApprovalRequest): boolean => rulesUnreadableOff(p) || (!!p.rules_unreadable && runOnlyHost(p));

// A hold no one can decide under its current limit (the runs list's attention.by "none"): a marked hold that takes no
// one-request answer. Read here from the pending rows, since the run detail answer carries no attention.
const noDecisionRow = (p: ApprovalRequest): boolean => !!p.rules_unreadable && runOnlyHost(p);

/** Every decision the run waits on is one no one can make right now, whoever is looking. */
export function viewerNoDecision(pending: ApprovalRequest[]): boolean {
  const rows = pending.filter((p) => p.kind !== "credential_reauth");
  return rows.length > 0 && rows.every(noDecisionRow);
}

/** Every decision the run waits on is one to retry later, not one for an admin. */
export function viewerRetryOnly(pending: ApprovalRequest[]): boolean {
  const rows = pending.filter((p) => p.kind !== "credential_reauth");
  return rows.length > 0 && rows.every(retryRow);
}

export function viewerBlockedOnDecision(pending: ApprovalRequest[], securityOperator: boolean, isRunOwner: boolean): boolean {
  // A row marked rules_unreadable is actionable only with the server's own yes, for a security caller too, so the header
  // agrees with the buttons the strip and the cards draw.
  const mine = (p: ApprovalRequest) =>
    p.kind !== "credential_reauth" &&
    !retryRow(p) &&
    (securityOperator ||
      canDecideApproval(false, p.kind) ||
      (isAdoCapabilityRequest(p) && canDecideAdoCapability(false, isRunOwner)) ||
      (isExactCallRequest(p) && (p.decidable ?? isRunOwner)));
  return pending.some((p) => p.kind !== "credential_reauth") && !pending.some(mine);
}
