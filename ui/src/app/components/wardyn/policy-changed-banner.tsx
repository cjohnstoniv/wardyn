/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The policy a bound approval was raised under, and the banner a row wears once that policy is no longer in force.
// A bound approval carries a stamp (a run's policy generation, or an MCP server's key) and the server refuses a
// decision on a row whose policy changed (409 approval_policy_changed), closing it. The three exempt kinds carry no
// stamp and never change, so they show neither the line nor the banner.
import * as React from "react";
import { CircleAlert } from "lucide-react";
import { toast } from "../../lib/account-toasts";
import type { ApprovalKind, ApprovalRequest } from "../../lib/types";
import { HttpError, isAlreadyDecided } from "../../lib/api/core";
import { approvals as approvalsApi } from "../../lib/api/approvals";
import { getErrorMessage } from "../../lib/format";
import { Button } from "../ui/button";
import { APPROVAL_POLICY as C } from "./copy/approvals";
import { CopyButton } from "./copy-button";

// Mirrors Go's types.PolicyExemptKind: the kinds no proxy policy judges.
const EXEMPT_KINDS: ReadonlySet<ApprovalKind> = new Set<ApprovalKind>(["credential_reauth", "human_takeover", "file_download"]);

type Stamped = Pick<
  ApprovalRequest,
  "kind" | "state" | "policy_generation" | "policy_digest" | "policy_mcp_server" | "policy_changed"
>;

/** The server's 409 for a decision on a row raised under a policy no longer in force; it has closed the row. */
export const isApprovalPolicyChanged = (e: unknown): boolean => e instanceof HttpError && e.reason === "approval_policy_changed";
/** The refusals of a Close on a run that has ended (approvals.go refuseIfRunEnded). */
const RUN_ENDED_REASONS = new Set(["approval_run_ended", "approval_run_past_lifetime"]);
/** A Close answered for a row that matches the current policy again: it stayed pending and can be decided. */
const isApprovalPolicyCurrent = (e: unknown): boolean => e instanceof HttpError && e.reason === "approval_policy_current";

/** True on a PENDING, non-exempt row whose policy changed: it cannot be decided, whoever the viewer is. */
export const policyStale = (item: Stamped): boolean => item.policy_changed === true && item.state === "PENDING" && !EXEMPT_KINDS.has(item.kind);

/**
 * The row's stamp line: the run's generation or the MCP server's policy, with a 12-hex digest and a button that copies
 * the full one. A pending row with no stamp says its policy is unknown; an exempt row, and a decided row with no
 * stamp, draw nothing.
 */
export function PolicyStampLine({ item, className = "" }: { item: Stamped; className?: string }) {
  if (EXEMPT_KINDS.has(item.kind)) return null;
  const digest = item.policy_digest ?? "";
  const digest12 = digest.slice(0, 12);
  let line: React.ReactNode;
  if (item.policy_mcp_server) {
    line = (
      <>
        {C.STAMP_MCP_PRE}
        <code className="font-mono">{item.policy_mcp_server}</code>
        {C.STAMP_MCP_POST(digest12)}
      </>
    );
  } else if ((item.policy_generation ?? 0) > 0) {
    line = C.STAMP_RUN(item.policy_generation!, digest12);
  } else if (item.state === "PENDING") {
    return (
      <p className={`text-xs text-muted-foreground ${className}`} data-testid="policy-stamp">
        {C.STAMP_UNKNOWN}
      </p>
    );
  } else {
    return null;
  }
  return (
    <p className={`flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground ${className}`} data-testid="policy-stamp">
      <span className="min-w-0 break-words">{line}</span>
      {digest && (
        <CopyButton
          text={digest}
          label={C.COPY_DIGEST}
          className="size-5 shrink-0 justify-center rounded-md border border-border bg-card text-muted-foreground hover:text-foreground"
          iconClassName="size-3"
        />
      )}
    </p>
  );
}

/**
 * Closes a stale row on its own route: the server closes it as policy_changed only while it is still stale, and
 * never denies it. "current" is a row that matches the current policy again (an undone edit), left pending for a
 * decision; "gone" is a row someone else decided or closed first; "unavailable" is a server without the route (a
 * route 404 or 405 with no reason, as during an upgrade), which leaves the row alone. It never falls back to a deny.
 */
export async function closeStaleApproval(id: string): Promise<"closed" | "gone" | "current" | "unavailable"> {
  try {
    await approvalsApi.closeStale(id, C.CLOSE_REASON);
  } catch (e) {
    if (isAlreadyDecided(e)) return "gone";
    if (isApprovalPolicyCurrent(e)) return "current";
    if (e instanceof HttpError && (e.status === 404 || e.status === 405) && !e.reason) return "unavailable";
    throw e;
  }
  return "closed";
}

/** The banner's Close: closeStaleApproval, then onClosed so the caller reads its list and count again. */
function StaleClose({ id, onClosed }: { id: string; onClosed: (id: string) => void | Promise<void> }) {
  const [busy, setBusy] = React.useState(false);
  const close = async () => {
    setBusy(true);
    try {
      const outcome = await closeStaleApproval(id);
      if (outcome === "unavailable") {
        toast.info(C.CLOSE_UNAVAILABLE);
        return;
      }
      if (outcome === "closed") toast.success(C.TOAST_CLOSED);
      if (outcome === "current") toast.info(C.NOW_CURRENT);
      await onClosed(id);
    } catch (e) {
      toast.error(C.CLOSE_FAILED, { description: getErrorMessage(e) });
      // A run that ended has cancelled its requests: read the list again so the row shows that.
      if (e instanceof HttpError && RUN_ENDED_REASONS.has(e.reason)) await onClosed(id);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="mt-2 flex flex-wrap items-center gap-2" data-testid="policy-stale-close">
      <Button size="sm" variant="outline" onClick={() => void close()} disabled={busy}>
        {C.CLOSE}
      </Button>
      <span className="text-xs text-muted-foreground">{C.CLOSE_HINT}</span>
    </div>
  );
}

/**
 * The banner on a row whose policy changed. It follows the row's state, not the viewer's role. onClosed, passed only
 * for a viewer who could decide the row, adds a Close under it that ends the row and then reads the caller's list again.
 */
export function PolicyChangedBanner({ item, className = "", onClosed }: { item: Stamped & { id?: string }; className?: string; onClosed?: (id: string) => void | Promise<void> }) {
  if (!policyStale(item)) return null;
  return (
    <>
      <div
        role="status"
        data-testid="policy-changed-banner"
        className={`flex items-start gap-2.5 rounded-lg border border-warning/25 bg-warning-subtle px-3 py-2.5 text-body leading-relaxed text-foreground ${className}`}
      >
        <CircleAlert className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />
        <p>{C.BANNER}</p>
      </div>
      {onClosed && item.id && <StaleClose id={item.id} onClosed={onClosed} />}
    </>
  );
}

/**
 * Wraps a card that has no policy state of its own: the stamp line and the banner above it, and the card's buttons
 * off while the row's policy has changed (a disabled fieldset turns off every control inside it).
 */
export function PolicyGate({ item, children, onClosed }: { item: Stamped & { id?: string }; children: React.ReactNode; onClosed?: (id: string) => void | Promise<void> }) {
  return (
    <>
      <PolicyStampLine item={item} />
      <PolicyChangedBanner item={item} onClosed={onClosed} />
      <fieldset disabled={policyStale(item)} className="min-w-0">
        {children}
      </fieldset>
    </>
  );
}
