/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { ShieldAlert, Clock, Check, Loader2, X } from "lucide-react";
import { rowCap, isHeld, type ApprovalRequest, type ApprovalScope } from "../../lib/types";
import { clip, isKnownTelemetryHost, rowLabel } from "./live-approvals-labels";
import { aboveCap } from "./reason-dialog";
import { Button } from "../ui/button";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../ui/alert-dialog";
import { Mono } from "./code-block";
import { Chip } from "./primitives";
import { APPROVAL_ASKED, RULES_UNREADABLE } from "./copy/approvals";
import { RulesUnreadableNotice } from "./rules-unreadable-notice";
import { PolicyChangedBanner, PolicyStampLine, policyStale } from "./policy-changed-banner";
import { TELEMETRY_TAG, credentialKind, denyDialogCopy } from "./copy";
import { ScopeMenu, ReauthRow } from "./live-approvals-rows";
import { mcpSandboxOf } from "../../lib/api/run-mcp";
import { MCP_ROW } from "./copy/run-detail/mcp-servers";
import { deriveBanner, deriveTitle } from "../screens/approvals";
import { CardShell } from "./live-approvals-focus";

// One plain row of the live approvals strip, and the deny confirmation the rows open.

// Whether the strip renders this pending request as a row of its own. The run page's decision bar covers
// the rest, so the two together account for every pending request.
export function stripCarries(a: ApprovalRequest): boolean {
  return (
    a.kind === "egress_domain" ||
    a.kind === "tool_call" ||
    // credential_reauth is raised MID-RUN, about THIS run's own model credential, and the surface the
    // person is already watching is where the sign-in belongs.
    a.kind === "credential_reauth" ||
    // #181 — a held push parks git on the open connection for at most push_rules.hold_seconds (isHeld's own
    // push_content doc, lib/types/approvals.ts), and the row then stays a decidable passive pending the rest
    // of the way; a retry of the same push rejoins this same row and re-enters the hold.
    a.kind === "push_content" ||
    (a.kind === "credential" && credentialKind(a.requested_scope) === "api_key")
  );
}

// A pending deny, carrying the scope the caret menu picked (or "run", the
// bare Deny button's default — today's behavior). Deny always confirms
// regardless of scope, so picking a scope from the menu
// opens this same dialog rather than deciding immediately — unlike Approve,
// where a non-default scope decides on the spot (see decide() below).
export interface DenyTarget {
  request: ApprovalRequest;
  scope: ApprovalScope;
  until?: string;
}

export interface StripRowProps {
  agentName: (harness: string) => string;
  a: ApprovalRequest;
  asker: (a: ApprovalRequest) => string | undefined;
  adminView: boolean;
  runId: string;
  wallsRefused: ReadonlySet<string>;
  wallsHeld?: ReadonlySet<string>;
  canDecide: (a: ApprovalRequest) => boolean;
  busyRows: ReadonlySet<string>;
  decidingSpinner: boolean;
  hasWorkspace: boolean;
  securityOperator: boolean;
  latestCap: (id: string) => ApprovalScope | undefined;
  menuLost: (id: string) => void;
  actableNow: (id: string, approve: boolean) => boolean;
  decide: (a: ApprovalRequest, approve: boolean, scope?: ApprovalScope, until?: string) => unknown;
  denyOpener: React.MutableRefObject<{ id: string; el: HTMLElement | null } | null>;
  denyCaretEls: React.MutableRefObject<Map<string, HTMLButtonElement>>;
  setDenyTarget: (t: DenyTarget | null) => void;
  rowRef: (id: string) => (el: HTMLDivElement | null) => void;
}

export function StripRow({
  a, asker, agentName, adminView, runId, wallsRefused, wallsHeld, canDecide, busyRows, decidingSpinner, hasWorkspace,
  securityOperator, latestCap, menuLost, actableNow, decide, denyOpener, denyCaretEls, setDenyTarget, rowRef,
}: StripRowProps) {
  const capOf = rowCap;
    const label = rowLabel(a);
    const title = deriveTitle(a.kind, a.requested_scope ?? {});
    const held = isHeld(a);
    // A row stripCarries does not admit is here only because carryCredentialKinds named its kind.
    const banner = stripCarries(a) ? null : deriveBanner(a.kind, a.requested_scope ?? {});
    // Only egress decisions carry a scope (decide rule 4) — see decide().
    const scoped = a.kind === "egress_domain";
    const telemetry = scoped && isKnownTelemetryHost(label);
    // A hold raised by an MCP server's sandbox, not by the agent: it is named, and decided for the run at most.
    const mcpSandbox = scoped ? mcpSandboxOf(a.requested_scope) : "";
    if (a.kind === "credential_reauth") {
      return (
        <CardShell key={a.id} shellRef={rowRef(a.id)}>
          <ReauthRow request={a} adminView={adminView} runId={runId} />
        </CardShell>
      );
    }
    // One state per verb for the bare button and its caret, so a menu never offers what its button refuses.
    const walled = !!a.walls_block || wallsRefused.has(a.id) || !!wallsHeld?.has(a.id);
    // A row whose policy changed cannot be decided: the banner says so and both verbs go off.
    const stale = policyStale(a);
    const approveOff = !canDecide(a) || stale || walled || busyRows.has(a.id);
    const denyOff = !canDecide(a) || stale || busyRows.has(a.id);
    return (
      <div
        key={a.id}
        ref={rowRef(a.id)}
        tabIndex={-1}
        className="flex flex-wrap items-center gap-2 outline-none focus-visible:ring-ring focus-visible:ring-[3px]"
        data-testid="live-approval-row"
      >
        {held ? (
          <Clock className="size-3.5 shrink-0 text-warning" aria-label="request held live" />
        ) : (
          <ShieldAlert className="size-3.5 shrink-0 text-warning" />
        )}
        {/* #2912: under 640px the title takes its own line, whole, and the verdict controls sit under it at the right. */}
        <span className="flex min-w-0 flex-1 items-baseline gap-2 max-sm:basis-full">
          {/* #3030: the Approvals screen's own title (deriveTitle), so a request reads the same on the card and the strip. */}
          <span className="min-w-0 text-sm text-foreground sm:truncate" title={title}>
            {clip(title)}
          </span>
          {asker(a) && <span className="text-xs text-muted-foreground">{APPROVAL_ASKED.STRIP(agentName(asker(a)!))}</span>}
          {mcpSandbox && <span className="text-xs text-muted-foreground">{MCP_ROW.source(mcpSandbox)}</span>}
        </span>
        <div className="flex items-center gap-2 max-sm:ml-auto">
        {mcpSandbox && (
          <Chip tone="neutral" className="h-5 shrink-0 px-1.5">
            {MCP_ROW.chip(mcpSandbox)}
          </Chip>
        )}
        {telemetry && (
          <Chip tone="neutral" className="h-5 shrink-0 px-1.5" title={TELEMETRY_TAG.title}>
            {TELEMETRY_TAG.label}
          </Chip>
        )}
        {held && <span className="text-meta uppercase tracking-wide text-warning">waiting</span>}
        {/* Split button: the bare click is "This run" (scope's default,
            unchanged from before this feature existed) — the caret opens
            the other three. Console page confirm buttons stay named
            exactly "Approve"/"Deny" for e2e; this caret's own accessible
            name must never contain "approve" (an unanchored /approve/i
            query in the suite would then match two buttons). */}
        {/* F-12: align with server truth (authorizeUserDecision,
            internal/api/approvals.go) instead of a blanket !operator —
            canDecideApproval mirrors decide() exactly: a member may
            decide an egress_domain approval (this strip only ever shows
            rows on runs the viewer owns — see canDecideApproval's own
            doc), credential and tool_call stay admin-only regardless. */}
        <Button
          size="sm"
          variant="info"
          // Squared on the right only when the scope caret is drawn next to it.
          className={scoped && !walled ? "h-7 rounded-r-none border-r-0" : "h-7"}
          disabled={approveOff}
          // A row marked as unreadable promises one request, so it sends Once itself: an unset scope reads as the run if the
          // rules were read again between this render and the send.
          onClick={() => decide(a, true, scoped && a.rules_unreadable ? "once" : undefined)}
        >
          {busyRows.has(a.id) && decidingSpinner ? (
            <Loader2 className="size-3.5 animate-spin" />
          ) : (
            <Check className="size-3.5" />
          )}{" "}
          Approve
        </Button>
        {scoped && !walled && (
          <ScopeMenu
            verb="approve"
            hasWorkspace={hasWorkspace}
            securityOperator={securityOperator}
            hideAlways={!!mcpSandbox}
            maxScope={capOf(a)}
            rulesUnreadable={!!a.rules_unreadable}
            latestCap={() => latestCap(a.id)}
            triggerClassName="rounded-l-none"
            disabled={approveOff}
            onMenuLost={() => menuLost(a.id)}
            onPick={(scope, until) => decide(a, true, scope, until)}
          />
        )}
        <Button
          size="sm"
          variant="outline"
          className={scoped ? "h-7 ml-1 rounded-r-none border-r-0" : "h-7 ml-1"}
          disabled={denyOff}
          // A row capped below This run is denied for Once: Until would need an expiry the bare button has no picker for.
          onClick={(e) => {
            if (!actableNow(a.id, false)) return;
            denyOpener.current = { id: a.id, el: e.currentTarget };
            setDenyTarget({ request: a, scope: scoped && aboveCap("run", capOf(a)) ? "once" : "run" });
          }}
        >
          {busyRows.has(a.id) && decidingSpinner ? (
            <Loader2 className="size-3.5 animate-spin" />
          ) : (
            <X className="size-3.5" />
          )}{" "}
          Deny
        </Button>
        {scoped && (
          <ScopeMenu
            verb="deny"
            hasWorkspace={hasWorkspace}
            securityOperator={securityOperator}
            hideAlways={!!mcpSandbox}
            maxScope={capOf(a)}
            rulesUnreadable={!!a.rules_unreadable}
            latestCap={() => latestCap(a.id)}
            triggerClassName="rounded-l-none"
            disabled={denyOff}
            triggerRef={(el) => {
              if (el) denyCaretEls.current.set(a.id, el);
              else denyCaretEls.current.delete(a.id);
            }}
            onMenuLost={() => menuLost(a.id)}
            onPick={(scope, until) => {
              if (!actableNow(a.id, false)) return;
              denyOpener.current = { id: a.id, el: denyCaretEls.current.get(a.id) ?? null };
              setDenyTarget({ request: a, scope, until });
            }}
          />
        )}
        </div>
        <PolicyStampLine item={a} className="basis-full pl-[22px]" />
        <PolicyChangedBanner item={a} className="basis-full" />
        {scoped && a.rules_unreadable && (
          <RulesUnreadableNotice className="basis-full pl-[22px]" note={approveOff ? undefined : RULES_UNREADABLE.DEFAULT_ONCE_NOTE} />
        )}
        {banner && (
          <div className="basis-full pl-[22px]" data-testid={`live-approval-banner-${a.id}`}>
            <div className="text-meta text-foreground">{banner.what}</div>
            <div className="text-meta text-muted-foreground">{banner.blast}</div>
          </div>
        )}
      </div>
    );
}

export function DenyDialog({ denyTarget, setDenyTarget, denyClosed, denyOff, busyRows, confirmDeny }: {
  denyTarget: DenyTarget | null;
  setDenyTarget: (t: DenyTarget | null) => void;
  denyClosed: () => void;
  denyOff: boolean;
  busyRows: ReadonlySet<string>;
  confirmDeny: () => Promise<void>;
}) {
  return (
    <AlertDialog open={!!denyTarget} onOpenChange={(o) => !o && setDenyTarget(null)}>
      <AlertDialogContent
        onCloseAutoFocus={(e) => {
          e.preventDefault();
          denyClosed();
        }}
      >
        <AlertDialogHeader>
          <AlertDialogTitle>
            Deny <Mono>{denyTarget ? clip(rowLabel(denyTarget.request)) : ""}</Mono>?
          </AlertDialogTitle>
          {/* Scope-dependent — replaces a sentence that was
              false for two of the four scopes: `once` re-raises on the next
              attempt, and `always` outlives "the session" AND can be undone
              in the workspace's egress settings, neither of which "no undo
              and no re-raise" allowed for. */}
          <AlertDialogDescription>
            {/* denyDialogCopy is egress-shaped ("blocks this host…") and every
                one of its four scopes is false for a tool hold, which has no
                host and no scope at all: a deny refuses THIS call, the agent
                is told no, and the run carries on. It is equally false for a
                credential mint refusal — denying withholds the CREDENTIAL,
                not the host; the allowlist (unaffected by this decision)
                still governs what the run can reach. Two strings, two uses —
                they stay here rather than in copy.ts, same as the tool_call
                one below. */}
            {denyTarget?.request.kind === "tool_call"
              ? "Denying refuses this tool call. The agent is told no and carries on — its next one asks again."
              : denyTarget?.request.kind === "credential"
                ? "Denying refuses this credential mint — the agent gets no key. The allowlist still governs what the run can reach; this decision doesn't touch it."
                : denyDialogCopy(denyTarget?.scope ?? "run", { until: denyTarget?.until })}
            {denyOff && (
              <span className="mt-2 block" data-testid="deny-off-note">
                {RULES_UNREADABLE.RETRY_ONLY}
              </span>
            )}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction
            // A double-click (or a second
            // Enter while the first decide() was still in flight) could fire
            // confirmDeny() twice concurrently, same race the row buttons
            // already guard against via busyRows.
            disabled={denyOff || (!!denyTarget && busyRows.has(denyTarget.request.id))}
            onClick={(e) => {
              e.preventDefault();
              void confirmDeny();
            }}
            variant="destructive"
          >
            <X className="size-3.5" /> Deny
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
