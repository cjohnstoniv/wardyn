/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Check, Loader2, X } from "lucide-react";
import type { ApprovalRequest, ApprovalScope } from "../../lib/types";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Label } from "../ui/label";
import { Textarea } from "../ui/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { cn } from "../ui/utils";
import { toDatetimeLocalValue } from "../../lib/datetime-local";
import { useDeferredBusy } from "../../lib/use-deferred-busy";
import { useUnsavedGuard } from "../../lib/use-unsaved-guard";
import { useSecurityOperator } from "./operator-context";
import { useRovingRadio } from "./use-roving-radio";
import {
  ALWAYS_NEEDS_WORKSPACE,
  APPROVAL_SCOPE_HINT,
  APPROVAL_SCOPE_LABEL,
  APPROVAL_SCOPE_ORDER,
  DENY_SCOPE_HINT,
  DENY_SCOPE_LABEL,
  SECURITY_ONLY_REASON,
  UNTIL_MISSING,
  UNTIL_PAST,
  UNTIL_PRESETS,
} from "./copy";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { RULES_UNREADABLE } from "./copy/approvals";
import { RulesUnreadableNotice } from "./rules-unreadable-notice";

// How far each scope reaches, narrowest first: a unit rule's max_scope allows nothing above its own rank.
const SCOPE_RANK: Record<ApprovalScope, number> = { once: 0, until: 1, run: 2, always: 3 };
export const aboveCap = (s: ApprovalScope, maxScope?: ApprovalScope) => !!maxScope && SCOPE_RANK[s] > SCOPE_RANK[maxScope];
// The widest choosable scope no broader than the current one. "once" has rank 0, is never above a cap and is never Always,
// so `choosable` always holds it and there is always an answer.
const clampScope = (cur: ApprovalScope, choosable: ApprovalScope[]): ApprovalScope =>
  choosable.filter((s) => SCOPE_RANK[s] <= SCOPE_RANK[cur]).reduce<ApprovalScope>((a, b) => (SCOPE_RANK[b] > SCOPE_RANK[a] ? b : a), "once");
// The dialog opens on This run, or on the widest scope the cap allows when that is wider.
export const openingScope = (maxScope?: ApprovalScope): ApprovalScope => (aboveCap("run", maxScope) ? (maxScope as ApprovalScope) : "run");

// Shared approve/deny reason dialog (deny requires a reason for the audit
// trail). Kind-aware: approving authorizes the broker to MINT a short-lived
// scoped token — that copy only applies to a "credential" prompt, since an
// egress_domain/tool_call approve doesn't mint anything.
//
// egress_domain ALSO gets a decision-scope segmented control above the reason
// field (once / this run / until / always — see copy.ts's canon strings).
// Credential/tool_call approvals stay binary: the server 400s a scope on any
// other kind, so the control simply doesn't render for them and this dialog's
// scope stays at its "run" default, invisibly — see onSubmit below.
export function ReasonDialog({
  prompt,
  hasWorkspace = false,
  onClose,
  onSubmit,
}: {
  // maxScope: the governing unit rule's cap on how far one decision reaches; scopes wider than it are disabled.
  prompt: { id: string; action: "approve" | "deny"; kind: ApprovalRequest["kind"]; maxScope?: ApprovalScope; hideAlways?: boolean; rulesUnreadable?: boolean; decideOff?: string } | null;
  // Whether THIS run resolves to an onboarded workspace — Always writes there,
  // so it's greyed out without one. Default false: a caller that forgets to
  // pass it shows Always disabled rather than offering a click the server
  // will 400. The standalone /approvals console page doesn't have the run in
  // hand and deliberately opts back IN (passes true) rather than inheriting
  // this default — see approvals.tsx's own comment at its mount.
  hasWorkspace?: boolean;
  onClose: () => void;
  // Resolves true when the decision committed (dialog closes itself via the
  // parent's onClose); false when it failed so we re-enable the button. scope
  // is always "run" for a non-egress_domain prompt (the control never
  // rendered, never changed) — callers use decisionArgs(scope, until) from
  // lib/types/approvals so a "run" decision keeps posting the old two-field
  // body instead of a needless-but-harmless third argument.
  onSubmit: (reason: string, scope: ApprovalScope, until?: string) => Promise<boolean>;
}) {
  // useSecurityOperator, not useOperator (0.7 §B): decision_scope=always is
  // gated by isSecurityOperator (approvals.go:604), in LOCKSTEP with
  // authorizeUserDecision — same power, same tier. This dialog's ONLY
  // role-aware control is that scope.
  const securityOperator = useSecurityOperator();
  const [reason, setReason] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const { disabled: submitDisabled, showSpinner } = useDeferredBusy(busy);
  // The cap and Always's removal only matter where a scope can be chosen (egress_domain). Every other kind keeps the
  // invisible "run" default, so decisionArgs sends what it always has.
  const showScope = prompt?.kind === "egress_domain";
  // The approval rules cannot be read: the decision reaches Once at most, whatever cap the row carries.
  const unreadable = showScope && !!prompt?.rulesUnreadable;
  const maxScope = showScope ? (unreadable ? "once" : prompt?.maxScope) : undefined;
  const overCap = (s: ApprovalScope) => aboveCap(s, maxScope);
  const [scope, setScope] = React.useState<ApprovalScope>(() => openingScope(maxScope));
  // ISO string once chosen; null until the operator picks a preset or a time.
  const [until, setUntil] = React.useState<string | null>(null);
  // The preset that set `until`, so it reads as selected; null once a time is typed.
  const [preset, setPreset] = React.useState<string | null>(null);
  // The dialog starts over only for a different request (it opens, closes, or its id or action changes). A caller that
  // rebuilds the prompt object on a refresh hands over the same request, and the operator's choices stay as they are.
  const requestKey = prompt ? `${prompt.id}\u0000${prompt.action}` : "";
  const [seenKey, setSeenKey] = React.useState(requestKey);
  if (seenKey !== requestKey) {
    setSeenKey(requestKey);
    setReason("");
    setBusy(false);
    setScope(openingScope(maxScope));
    setUntil(null);
    setPreset(null);
  }

  // DR-0021: a typed reason is work the page would lose on a reload or a navigation, so it is guarded like the other editors.
  useUnsavedGuard("reason-dialog", !!prompt && reason.trim().length > 0, () => reason);

  const approve = prompt?.action === "approve";
  // Rule 6 (server-side, internal/api/approvals.go): always is
  // security-operator-only, on top of the workspace gate above. Both surfaces
  // that mount this dialog (approvals.tsx, run-detail.tsx) already know the
  // caller's tier via the same useSecurityOperator() hook — reading it here
  // once, rather than threading it through as a prop, keeps both callers'
  // code unchanged.
  const alwaysDisabled = !hasWorkspace || !securityOperator;
  const alwaysReason = !securityOperator ? SECURITY_ONLY_REASON : ALWAYS_NEEDS_WORKSPACE;
  // Rule 2 (server-side): until demands an expiry. Mirrored here so the
  // confirm button can't submit a scope the server will 400.
  const untilMissing = scope === "until" && !until;
  // Re-render so untilPast is read against the clock at the moment of the click.
  const [, recheck] = React.useReducer((n: number) => n + 1, 0);
  // A time that is already past is refused by the server (decision_expires_at in the past), after the dialog has closed on it.
  const untilPast = scope === "until" && !!until && Date.parse(until) <= Date.now();
  // One Tab stop for the scope radios, arrows move between them; the disabled "always" is skipped.
  // A hold from an MCP server's sandbox is decided for the run at most: Always is not offered at all.
  const scopes = APPROVAL_SCOPE_ORDER.filter((s) => !(s === "always" && prompt?.hideAlways));
  const choosable = scopes.filter((s) => !(s === "always" && alwaysDisabled) && !overCap(s));
  // When the same request's limits tighten under a chosen scope, the scope narrows to the widest one still allowed at or
  // below it; it never widens, and the reason, the expiry and a decision in flight stay. Functional, so it never
  // overwrites a reset that landed in the same render.
  const choosableKey = choosable.join(",");
  const [seenChoosable, setSeenChoosable] = React.useState(choosableKey);
  if (seenChoosable !== choosableKey) {
    setSeenChoosable(choosableKey);
    setScope((cur) => (choosable.includes(cur) ? cur : clampScope(cur, choosable)));
  }
  const scopeGroup = useRovingRadio(choosable.length, Math.max(0, choosable.indexOf(scope)), (i) => setScope(choosable[i]));

  // Always reset busy in finally so a failed approve/deny doesn't leave the
  // button spinning forever — the user can retry or cancel after the toast
  // reports the error.
  const submit = async () => {
    // The time may have passed while the dialog sat open: a re-render shows the hint, and nothing is sent.
    if (scope === "until" && until && Date.parse(until) <= Date.now()) return recheck();
    setBusy(true);
    try {
      await onSubmit(reason.trim(), scope, scope === "until" ? (until ?? undefined) : undefined);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={!!prompt} onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{approve ? "Approve request" : "Deny request"}</DialogTitle>
          <DialogDescription>
            {/* Approving authorizes the mint — the broker mints the short-lived
                scoped token later, in a separate transaction, and only for a
                credential prompt. Don't imply a token is minted at approval
                time, and don't claim a mint for egress_domain/tool_call. */}
            {approve && prompt?.kind === "credential"
              ? "This authorizes the broker to mint a short-lived scoped token bound to the run identity. Add a reason for the audit trail."
              : "Record a reason for the audit trail. This decision is immutable."}
          </DialogDescription>
        </DialogHeader>

        {prompt?.decideOff && (
          <p className="rounded-lg border border-border bg-muted/40 px-3 py-2 text-sm text-muted-foreground" data-testid="decide-off-note">
            {prompt.decideOff}
          </p>
        )}
        {unreadable && approve && !prompt?.decideOff && <RulesUnreadableNotice className="rounded-lg border border-border bg-muted/40 px-3 py-2" />}
        {showScope && !prompt?.decideOff && (
          <div className="space-y-2 py-1">
            <div className="space-y-2" role="radiogroup" aria-label="Decision scope" {...scopeGroup.containerProps}>
              {scopes.map((s) => {
                const capped = overCap(s);
                const disabled = capped || (s === "always" && alwaysDisabled);
                const item = disabled ? null : scopeGroup.itemProps(choosable.indexOf(s));
                const label = approve ? APPROVAL_SCOPE_LABEL[s] : DENY_SCOPE_LABEL[s];
                const hint = capped
                  ? unreadable
                    ? RULES_UNREADABLE.SCOPE_HINT
                    : DECIDERS_INBOX.SCOPE_CAP(APPROVAL_SCOPE_LABEL[maxScope!].replace(/…$/, ""))
                  : unreadable && approve && s === "once"
                    ? RULES_UNREADABLE.ONCE_HINT
                    : disabled
                    ? alwaysReason
                    : approve ? APPROVAL_SCOPE_HINT[s] : DENY_SCOPE_HINT[s];
                return (
                  <button
                    key={s}
                    type="button"
                    role="radio"
                    aria-checked={scope === s}
                    disabled={disabled}
                    tabIndex={item?.tabIndex}
                    ref={item?.radioRef}
                    onClick={() => setScope(s)}
                    className={cn(
                      "flex w-full flex-col items-start gap-0.5 rounded-lg border px-3 py-2 text-left text-sm transition-colors disabled:cursor-not-allowed disabled:opacity-50",
                      scope === s ? "border-primary bg-primary/5" : "border-border hover:border-border-strong",
                    )}
                  >
                    <span className="font-medium text-foreground">{label}</span>
                    <span className="text-meta text-muted-foreground">{hint}</span>
                  </button>
                );
              })}
            </div>
            {scope === "until" && (
              <div className="flex flex-wrap items-center gap-1.5 pl-1 pt-0.5">
                {UNTIL_PRESETS.map((p) => (
                  <button
                    key={p.label}
                    type="button"
                    aria-pressed={preset === p.label}
                    onClick={() => {
                      setPreset(p.label);
                      setUntil(new Date(Date.now() + p.ms).toISOString());
                    }}
                    className={cn(
                      "rounded-full border px-2.5 py-1 text-xs text-foreground",
                      preset === p.label ? "border-primary bg-primary/5" : "border-border hover:border-border-strong",
                    )}
                  >
                    {p.label}
                  </button>
                ))}
                <Input
                  type="datetime-local"
                  aria-label="Pick a time"
                  className="h-7 w-auto flex-1 min-w-[10rem] text-xs"
                  min={toDatetimeLocalValue(new Date())}
                  value={until ? toDatetimeLocalValue(new Date(until)) : ""}
                  onChange={(e) => {
                    setPreset(null);
                    setUntil(e.target.value ? new Date(e.target.value).toISOString() : null);
                  }}
                />
                {untilMissing && (
                  <p id="reason-until-missing" className="w-full text-meta text-muted-foreground">
                    {UNTIL_MISSING}
                  </p>
                )}
                {untilPast && (
                  <p role="alert" className="w-full text-meta text-danger">
                    {UNTIL_PAST}
                  </p>
                )}
              </div>
            )}
          </div>
        )}

        <div className="space-y-2 py-1">
          <Label htmlFor="reason">
            Reason <span className="text-muted-foreground">{approve ? "(optional)" : "(required)"}</span>
          </Label>
          <Textarea
            id="reason"
            aria-required={!approve}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            // The server refuses a reason over 512 characters (approvals.go); stop typing there instead of at a 400.
            maxLength={512}
            rows={3}
            placeholder={approve ? "Verified scope is minimal and time-boxed…" : "Domain not on allowlist…"}
          />
        </div>
        <DialogFooter>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            onClick={submit}
            disabled={submitDisabled || !!prompt?.decideOff || (!approve && !reason.trim()) || untilMissing || untilPast}
            variant={approve ? "default" : "destructive"}
          >
            {showSpinner ? <Loader2 className="size-4 animate-spin" /> : approve ? <Check className="size-4" /> : <X className="size-4" />}
            {/* Approval does NOT mint — it AUTHORIZES the broker to mint later
                in a separate transaction. Don't over-claim "& mint". Never
                fold the scope into this label either — it stays exactly
                "Approve"/"Confirm deny" regardless of which scope is picked
                above (ui/e2e/approvals.spec.ts pins "Approve" exact:true). */}
            {approve ? "Approve" : "Confirm deny"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
