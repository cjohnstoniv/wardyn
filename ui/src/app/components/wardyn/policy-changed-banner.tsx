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
import type { ApprovalKind, ApprovalRequest } from "../../lib/types";
import { HttpError } from "../../lib/api/core";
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

/** The banner on a row whose policy changed. It follows the row's state, not the viewer's role. */
export function PolicyChangedBanner({ item, className = "" }: { item: Stamped; className?: string }) {
  if (!policyStale(item)) return null;
  return (
    <div
      role="status"
      data-testid="policy-changed-banner"
      className={`flex items-start gap-2.5 rounded-lg border border-warning/25 bg-warning-subtle px-3 py-2.5 text-body leading-relaxed text-foreground ${className}`}
    >
      <CircleAlert className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />
      <p>{C.BANNER}</p>
    </div>
  );
}

/**
 * Wraps a card that has no policy state of its own: the stamp line and the banner above it, and the card's buttons
 * off while the row's policy has changed (a disabled fieldset turns off every control inside it).
 */
export function PolicyGate({ item, children }: { item: Stamped; children: React.ReactNode }) {
  return (
    <>
      <PolicyStampLine item={item} />
      <PolicyChangedBanner item={item} />
      <fieldset disabled={policyStale(item)} className="min-w-0">
        {children}
      </fieldset>
    </>
  );
}
