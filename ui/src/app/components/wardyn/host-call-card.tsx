/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// HostCallCard: the console's rendering of an approval for ONE held request to a host a rule holds (the proxy holds
// the request and asks a person). Built on KubeCallCard's parts and mounted beside it.
//
// AN EXACT ROW (requested_scope.exact, effect approve_each) is a different card: it shows the origin, the proxy
// instance and the hashes and sizes of the one request a person decides, never the query or body text, and Approve
// sends "once" with no run choice (see the exact branch below).
//
// SCOPE IS THE WHOLE RUN: approving lets this method and path through on this host for the rest of the run, so the
// chip, the button and the blast radius say "this run", except where only once is possible. The scope has no body (the query and body are not covered by the key), so the card shows no body and no fingerprint.
//
// NO SCOPE MENU: Approve and Deny call straight through. A row whose proxy accepts once (requested_scope.accepts_once)
// adds "Just this request", which approves once; its Approve then names the run, and under a unit deciders rule whose
// max_scope is below run it is off. A row without accepts_once is decided as before: its proxy reads every yes as the run.
import * as React from "react";
import { Check, Loader2, X } from "lucide-react";
import type { AgentRun, ApprovalRequest, HostCallScope, HostExactCall } from "../../lib/types";
import { isHeld, isTerminalRunState, rulesUnreadableOff } from "../../lib/types";
import { relativeTime, absoluteTime, fmtBytes } from "../../lib/format";
import { APPROVAL, APPROVAL_BANNER_LABEL } from "./copy";
import { APPROVAL_HOST_EXACT as EX, APPROVAL_MCP_CALL as MCP, APPROVAL_SCOPE_LABEL, RULES_UNREADABLE } from "./copy/approvals";
import { RulesUnreadableNotice } from "./rules-unreadable-notice";
import { HOST_CALL_CARD as C } from "./copy/files-review";
import { Button } from "../ui/button";
import { ApprovalKindChip, Chip } from "./primitives";
import { DecidedByLine, SecondPersonLine } from "./decider-lines";
import { escapeUnsafeRunes } from "../../lib/escape-runes";
import { CopyButton } from "./copy-button";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { PolicyChangedBanner, PolicyStampLine, policyStale } from "./policy-changed-banner";

// One fingerprint line of an exact card: the text, and a button that copies the full value when there is one.
function FingerprintLine({ text, copy, label }: { text: string; copy?: string; label?: string }) {
  return (
    <div className="flex min-h-7 min-w-0 items-center gap-2">
      <span className="min-w-0 flex-1 break-all font-mono text-xs text-foreground">{text}</span>
      {copy && (
        <CopyButton
          text={copy}
          label={label}
          className="size-7 shrink-0 justify-center rounded-md border border-border bg-card text-muted-foreground hover:text-foreground"
          iconClassName="size-3.5"
        />
      )}
    </div>
  );
}

const withCommas = (n: number) => n.toLocaleString("en-US");

// What an exact request carries, line by line. An absent query, body, Content-Type or encoding says so in words; each
// digest shows 12 hex and copies the full SHA-256. The media type is validated text; its parameters live in the hash.
function ExactFingerprints({ exact }: { exact: HostExactCall }) {
  const rounded = exact.body_bytes >= 1024 ? fmtBytes(exact.body_bytes) : "";
  return (
    <div className="mt-3 space-y-1 rounded-lg border border-border bg-muted/40 py-2 pl-3 pr-2" data-testid="host-call-exact">
      <FingerprintLine text={EX.INSTANCE(escapeUnsafeRunes(exact.instance).slice(0, 12))} copy={exact.instance} label={EX.COPY_INSTANCE} />
      {exact.query_bytes === 0 ? (
        <FingerprintLine text={EX.QUERY_NONE} />
      ) : (
        <FingerprintLine text={EX.QUERY(withCommas(exact.query_bytes), exact.query_sha256.slice(0, 12))} copy={exact.query_sha256} label={EX.COPY_QUERY} />
      )}
      {exact.body_bytes === 0 ? (
        <FingerprintLine text={EX.BODY_EMPTY} />
      ) : (
        <FingerprintLine
          text={EX.BODY(withCommas(exact.body_bytes), rounded, escapeUnsafeRunes(exact.media_type), exact.body_sha256.slice(0, 12))}
          copy={exact.body_sha256}
          label={EX.COPY_BODY}
        />
      )}
      {exact.content_type_bytes === 0 ? (
        <FingerprintLine text={EX.CONTENT_TYPE_NONE} />
      ) : (
        <FingerprintLine
          text={EX.CONTENT_TYPE(withCommas(exact.content_type_bytes), exact.content_type_sha256.slice(0, 12))}
          copy={exact.content_type_sha256}
          label={EX.COPY_CONTENT_TYPE}
        />
      )}
      <FingerprintLine text={EX.ENCODING(escapeUnsafeRunes(exact.content_encoding))} />
    </div>
  );
}

export function HostCallCard({
  item,
  canDecide,
  rulesRefused = false,
  run,
  busy,
  onApprove,
  onDeny,
  onStaleClosed,
}: {
  item: ApprovalRequest & { requested_scope: HostCallScope };
  /** The viewer may decide this row (the same verdict the kubectl card takes). */
  canDecide: boolean;
  /** The server refused this viewer with the unit's deciders rule: the line names that, not a missing role. */
  rulesRefused?: boolean;
  run: Pick<AgentRun, "state"> | null | undefined;
  busy: "approve" | "deny" | null;
  /** "run" or "once" on a row whose proxy accepts once; no scope on any other row. */
  onApprove: (scope?: "run" | "once") => void;
  /** "once" when the row is in its one-request state (its rules cannot be read, or a rule caps it), so a bodyless Deny cannot widen. */
  onDeny: (scope?: "once") => void;
  /** Set for a viewer who may decide a row whose policy changed: its Close, then the caller's list read again. */
  onStaleClosed?: (id: string) => void | Promise<void>;
}) {
  const scope = item.requested_scope;
  const exact = scope.exact;
  // A row whose policy changed cannot be decided by anyone: both buttons stay drawn and go off.
  const stale = policyStale(item);
  const acceptsOnce = scope.accepts_once === true;
  // The server decides such a row once at most under a cap below run: run is refused, a bodyless Deny is once.
  // An exact request keeps its own once semantics whatever the rules read; any other row under unreadable rules is capped at Once,
  // which a legacy run-only hold cannot be: its yes reads as the run, so nothing on it can be approved.
  const unreadable = item.rules_unreadable === true && !exact;
  const legacyOff = unreadable && !acceptsOnce;
  const capped = acceptsOnce && ((!!item.max_scope && item.max_scope !== "run") || unreadable);
  const [picked, setPicked] = React.useState<"run" | "once">("run");
  const what = capped ? C.WHAT_ONE : acceptsOnce ? C.WHAT_EITHER : C.WHAT;
  const heldExpired = capped ? C.HELD_EXPIRED_ONE : acceptsOnce ? C.HELD_EXPIRED_EITHER : C.HELD_EXPIRED;
  const runEnded = !!run && isTerminalRunState(run.state);
  const host = escapeUnsafeRunes(scope.host);
  const method = escapeUnsafeRunes(scope.method);
  const path = escapeUnsafeRunes(scope.path);

  // The held / no-longer-waiting note renders only when the wire supplies a reliable hold deadline (held_until). The
  // line flips when that deadline passes, as the kubectl card's does.
  const [, rerender] = React.useReducer((n: number) => n + 1, 0);
  React.useEffect(() => {
    if (!item.held_until) return;
    const msLeft = Date.parse(item.held_until) - Date.now();
    if (!(msLeft > 0)) return;
    const id = setTimeout(rerender, msLeft);
    return () => clearTimeout(id);
  }, [item.held_until]);
  const hasDeadline = !!item.held_until && !Number.isNaN(Date.parse(item.held_until));
  const held = isHeld(item);

  return (
    <div className="rounded-xl border border-warning/30 bg-warning/5 p-4" data-testid="host-call-card">
      <div className="flex flex-wrap items-center gap-2">
        <ApprovalKindChip kind="tool_call" />
        <span className="text-sm font-semibold text-foreground">{exact ? EX.TITLE : C.TITLE}</span>
        {exact ? <Chip tone="info">{EX.BADGE}</Chip> : <Chip tone="neutral">{capped ? APPROVAL_SCOPE_LABEL.once : APPROVAL_SCOPE_LABEL.run}</Chip>}
      </div>
      <PolicyStampLine item={item} className="mt-1" />
      <PolicyChangedBanner item={item} className="mt-3" onClosed={onStaleClosed} />
      <DecidedByLine item={item} />
      <SecondPersonLine item={item} />

      {exact ? (
        <>
          <p className="mt-3 break-all font-mono text-xs text-foreground">
            {escapeUnsafeRunes(exact.scheme)}://{host}:{exact.port} · {method} {path}
          </p>
          <ExactFingerprints exact={exact} />
        </>
      ) : (
        <dl className="mt-3 grid grid-cols-[max-content_1fr] gap-x-3 gap-y-1 text-sm">
          <dt className="text-muted-foreground">{C.FIELD_HOST}</dt>
          <dd className="min-w-0 break-all font-mono text-xs text-foreground">{host}</dd>
          <dt className="text-muted-foreground">{C.FIELD_METHOD}</dt>
          <dd className="min-w-0 break-all font-mono text-xs text-foreground">{method}</dd>
          <dt className="text-muted-foreground">{C.FIELD_PATH}</dt>
          <dd className="min-w-0 break-all font-mono text-xs text-foreground">{path}</dd>
        </dl>
      )}

      <div className="mt-3 space-y-1 rounded-lg border border-border bg-background px-3 py-2.5 text-sm leading-relaxed">
        <p className="min-w-0 break-words text-foreground">
          <span className="font-semibold">{APPROVAL_BANNER_LABEL.what}</span>{" "}
          {exact ? EX.WHAT(method, path, `${host}:${exact.port}`) : what(method, path, host)}
        </p>
        <p className="text-muted-foreground">
          <span className="font-semibold text-foreground/80">{APPROVAL_BANNER_LABEL.blast}</span> {exact ? EX.BLAST : C.BLAST}
        </p>
        {exact && <p className="text-xs text-muted-foreground">{EX.CHECKED}</p>}
      </div>

      <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3">
        {runEnded ? (
          <p className="text-xs text-muted-foreground">{APPROVAL.CANCELLED_BODY}</p>
        ) : canDecide && exact ? (
          <>
            <Button size="sm" variant="info" disabled={busy !== null || stale} onClick={() => onApprove("once")}>
              {busy === "approve" ? <Loader2 className="size-4 animate-spin" /> : <Check className="size-4" />} {EX.APPROVE}
            </Button>
            <Button size="sm" variant="outline" disabled={busy !== null || stale} onClick={() => onDeny()}>
              {busy === "deny" ? <Loader2 className="size-4 animate-spin" /> : <X className="size-4" />} {MCP.DENY}
            </Button>
          </>
        ) : canDecide ? (
          <>
            <Button
              size="sm"
              variant="info"
              disabled={busy !== null || capped || stale || legacyOff}
              onClick={() => {
                setPicked("run");
                onApprove(acceptsOnce ? "run" : undefined);
              }}
            >
              {busy === "approve" && picked === "run" ? <Loader2 className="size-4 animate-spin" /> : <Check className="size-4" />} {C.APPROVE}
            </Button>
            {acceptsOnce && (
              <Button
                size="sm"
                variant="outline"
                disabled={busy !== null || stale}
                onClick={() => {
                  setPicked("once");
                  onApprove("once");
                }}
              >
                {busy === "approve" && picked === "once" ? <Loader2 className="size-4 animate-spin" /> : <Check className="size-4" />} {C.APPROVE_ONCE}
              </Button>
            )}
            <Button size="sm" variant="outline" disabled={busy !== null || stale || legacyOff} onClick={() => onDeny(capped ? "once" : undefined)}>
              {busy === "deny" ? <Loader2 className="size-4 animate-spin" /> : <X className="size-4" />} {MCP.DENY}
            </Button>
          </>
        ) : (
          <Chip tone="neutral">{rulesUnreadableOff(item) ? RULES_UNREADABLE.RETRY_ONLY : rulesRefused ? DECIDERS_INBOX.NOT_ONE_OF_DECIDERS : MCP.CANNOT_DECIDE}</Chip>
        )}
        <span className="ml-auto text-xs text-muted-foreground" title={absoluteTime(item.requested_at)}>
          requested {relativeTime(item.requested_at)}
        </span>
      </div>

      {legacyOff && !runEnded && <p className="mt-2.5 text-xs text-muted-foreground" data-testid="rules-unreadable-retry">{RULES_UNREADABLE.RETRY_ONLY}</p>}
      {unreadable && acceptsOnce && !runEnded && <RulesUnreadableNotice className="mt-2.5" />}
      {unreadable && !runEnded && canDecide && acceptsOnce && (
        <p className="mt-1 text-xs text-muted-foreground">{`${RULES_UNREADABLE.SCOPE_HINT} ${RULES_UNREADABLE.ONCE_HINT}`}</p>
      )}
      {exact ? (
        !runEnded &&
        canDecide && (
          <div className="mt-2.5 space-y-1">
            <p className="text-xs text-muted-foreground">{EX.WAIT_NOTE(scope.hold_seconds || 90)}</p>
            <p className="text-xs text-muted-foreground">{EX.DENY_NOTE}</p>
          </div>
        )
      ) : (
        <>
          {!runEnded && hasDeadline && <p className="mt-2.5 text-xs text-muted-foreground">{held ? C.HELD_NOTE : heldExpired}</p>}
          {!runEnded && canDecide && acceptsOnce && <p className="mt-1 text-xs text-muted-foreground">{C.ONCE_NOTE}</p>}
          {!runEnded && canDecide && !legacyOff && (
            <p className="mt-1 text-xs text-muted-foreground">{unreadable ? C.DENY_ONE_NOTE : capped ? C.CAP_NOTE : C.DENY_NOTE}</p>
          )}
        </>
      )}
    </div>
  );
}
