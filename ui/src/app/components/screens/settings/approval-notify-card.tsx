/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// notify-e4 (packet M6 S3, approved 2026-10-03) — "Approval notifications": the
// seventh Admin Settings card. The destinations are read-only: the channels are
// set by WARDYN_APPROVAL_NOTIFY at boot. The card says whether each one is
// delivering, and (#4675) each row's "Send test" button sends one marked test
// message to that channel and says whether the endpoint took it. It reads
// GET /approval-notify/status, which carries a destination HOST and a failure
// class and never a URL. A test result lives in this component's state only: a
// reload clears it, and the audit trail keeps it. Mounted only from
// AdminSettingsScreen, which a super admin alone can open.
import * as React from "react";
import { approvalNotify, type ApprovalNotifyStatus } from "../../../lib/api/approval-notify";
import { Button } from "../../ui/button";
import { HttpError, TIMEOUT_STATUS } from "../../../lib/api/core";
import { absoluteTime, relativeTime } from "../../../lib/format";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../ui/table";
import { Mono } from "../../wardyn/code-block";
import { CollapsibleCard } from "../../wardyn/collapsible-card";
import { APPROVAL_NOTIFY as COPY } from "../../wardyn/copy/approval-notify";
import { ErrorState, failureSentence, TableSkeleton } from "../../wardyn/states";
import { CARD_STATUS } from "../../wardyn/copy/card-status";

/** The sentence for a test that did not report a result. The server's own sentence is for an answer that says it did not
 *  send: a 4xx that carries a reason (a refused id, the rate limit, a tier refusal). Everything else leaves the outcome
 *  unknown, because the server may still have sent: no HTTP answer, a timeout, a 5xx, an answer with no reason or
 *  "internal_error", and a 2xx the client could not read as a result. */
function refusalSentence(e: unknown): string {
  if (
    e instanceof HttpError &&
    e.status !== TIMEOUT_STATUS &&
    e.status >= 400 &&
    e.status < 500 &&
    e.reason &&
    e.reason !== "internal_error"
  ) {
    return failureSentence(e) ?? COPY.TEST.NO_RESULT;
  }
  return COPY.TEST.NO_RESULT;
}

/** One row's latest test: what the endpoint answered, or the sentence the server (or the default) gave. */
type TestOutcome =
  | { kind: "accepted"; at: string }
  | { kind: "failed"; at: string; error: string }
  | { kind: "refused"; message: string };

export function ApprovalNotifyCard() {
  const [data, setData] = React.useState<ApprovalNotifyStatus | null>(null);
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();

  const load = React.useCallback(() => {
    setStatus("loading");
    approvalNotify
      .getStatus()
      .then((s) => {
        setData(s);
        setStatus("ready");
      })
      .catch((e) => {
        setLoadMessage(failureSentence(e));
        setStatus("error");
      });
  }, []);
  React.useEffect(load, [load]);

  const [sending, setSending] = React.useState<ReadonlySet<string>>(new Set());
  // A Map, not a plain object: "constructor" and "__proto__" are valid channel ids.
  const [outcomes, setOutcomes] = React.useState<ReadonlyMap<string, TestOutcome>>(new Map());
  const setOutcome = (id: string, o: TestOutcome) => setOutcomes((m) => new Map(m).set(id, o));
  const sendTest = (id: string) => {
    setSending((s) => new Set(s).add(id));
    approvalNotify
      .sendTest(id)
      .then((r) => setOutcome(id, r.accepted ? { kind: "accepted", at: r.at } : { kind: "failed", at: r.at, error: r.error ?? "" }))
      .catch((e) => setOutcome(id, { kind: "refused", message: refusalSentence(e) }))
      .finally(() =>
        setSending((s) => {
          const next = new Set(s);
          next.delete(id);
          return next;
        }),
      );
  };

  const channels = data?.channels ?? [];
  // "N failed" counts channels with a dead row in the last hour (M6: 3 channels · 1 failed), not rows.
  const failed = channels.filter((c) => c.failed_last_hour > 0).length;
  // Absent while unloaded or failed, like every other card's summary: the
  // expanded body's ErrorState already says the read failed.
  const summary =
    status !== "ready"
      ? undefined
      : channels.length === 0
        ? COPY.SUMMARY_OFF
        : failed > 0
          ? COPY.SUMMARY_FAILED(channels.length, failed)
          : COPY.SUMMARY_OK(channels.length);

  return (
    <CollapsibleCard
      title={COPY.TITLE}
      summary={summary}
      status={status === "ready" && failed > 0 ? { tone: "attention", label: CARD_STATUS.NEEDS_ATTENTION } : undefined}
      testId="approval-notify-card"
    >
      {status === "loading" ? (
        <TableSkeleton rows={1} cols={6} />
      ) : status === "error" ? (
        <ErrorState message={loadMessage} onRetry={load} />
      ) : channels.length === 0 ? (
        <p className="text-body leading-snug text-muted-foreground">
          {COPY.OFF_BODY[0]}
          <Mono>{COPY.ENV_NAME}</Mono>
          {COPY.OFF_BODY[1]}
        </p>
      ) : (
        <>
          <p className="text-body leading-snug text-muted-foreground">
            {COPY.LEDE[0]}
            <Mono>{COPY.ENV_NAME}</Mono>
            {COPY.LEDE[1]}
          </p>
          <div className="mt-3 overflow-hidden rounded-lg border border-border">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>{COPY.COLS.CHANNEL}</TableHead>
                  <TableHead>{COPY.COLS.TYPE}</TableHead>
                  <TableHead>{COPY.COLS.DESTINATION}</TableHead>
                  <TableHead>{COPY.COLS.DELIVERED}</TableHead>
                  <TableHead>{COPY.COLS.ERROR}</TableHead>
                  <TableHead className="text-right">{COPY.COLS.FAILED}</TableHead>
                  <TableHead className="text-right">{COPY.COLS.TEST}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {channels.map((c) => (
                  <TableRow key={c.id}>
                    <TableCell>
                      <Mono>{c.id}</Mono>
                    </TableCell>
                    <TableCell>{COPY.TYPE[c.type] ?? c.type}</TableCell>
                    <TableCell>
                      <Mono>{c.destination_host}</Mono>
                    </TableCell>
                    <TableCell>
                      {c.last_success_at ? (
                        <span title={absoluteTime(c.last_success_at)}>{relativeTime(c.last_success_at)}</span>
                      ) : (
                        COPY.NEVER
                      )}
                    </TableCell>
                    <TableCell>
                      {c.last_error ? (
                        <span className="inline-flex items-baseline gap-1.5">
                          <Mono>{c.last_error}</Mono>
                          {c.last_error_at && (
                            <span className="text-muted-foreground" title={absoluteTime(c.last_error_at)}>
                              {relativeTime(c.last_error_at)}
                            </span>
                          )}
                        </span>
                      ) : (
                        COPY.NONE
                      )}
                    </TableCell>
                    <TableCell className="text-right">{c.failed_last_hour}</TableCell>
                    <TableCell className="text-right">
                      <Button
                        variant="outline"
                        size="sm"
                        aria-label={COPY.TEST.BUTTON_LABEL(c.id)}
                        disabled={sending.has(c.id)}
                        onClick={() => sendTest(c.id)}
                      >
                        {sending.has(c.id) ? COPY.TEST.BUSY : COPY.TEST.BUTTON}
                      </Button>
                      {/* Always rendered, so a screen reader announces the line when it appears or changes. */}
                      <div role="status" aria-live="polite" className="mt-1 text-meta text-muted-foreground">
                        <TestResultLine outcome={outcomes.get(c.id)} />
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
          <p className="mt-3 text-meta text-muted-foreground">{COPY.TEST.NOTE}</p>
          <p className="mt-3 text-meta text-muted-foreground">
            {COPY.AUDIT_NOTE[0]}
            <Mono>{COPY.AUDIT_ACTION}</Mono>
            {COPY.AUDIT_NOTE[1]}
          </p>
        </>
      )}
    </CollapsibleCard>
  );
}

function TestResultLine({ outcome }: { outcome: TestOutcome | undefined }) {
  if (!outcome) return null;
  if (outcome.kind === "refused") return <>{outcome.message}</>;
  const when = (
    <span title={absoluteTime(outcome.at)}>{relativeTime(outcome.at)}</span>
  );
  if (outcome.kind === "accepted") return <>{COPY.TEST.ACCEPTED}{when}</>;
  return (
    <>
      {COPY.TEST.FAILED[0]}
      <Mono>{outcome.error}</Mono>
      {COPY.TEST.FAILED[1]}
      {when}
    </>
  );
}
