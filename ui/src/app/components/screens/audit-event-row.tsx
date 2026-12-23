/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Link } from "react-router-dom";
import { ArrowRight, CircleCheck, CircleX } from "lucide-react";
import { type AgentRun, type AuditEvent, isNetworkFault, runHeadline } from "../../lib/types";
import {
  describeEvent,
  hasNoCaller,
  inboundDetail,
  isEgressDecision,
  isInbound,
  killWords,
  serviceSource,
} from "../../lib/audit-copy";
import { RunRef, shortRunId } from "../wardyn/run-ref";
import { AUDIT, type CopyPiece } from "./audit-copy";
import { gatewayCallId } from "../../lib/api/audit";
import { absoluteTime, clockTime } from "../../lib/format";
import {
  ActorTypeChip,
  AgentBadge,
  Chip,
  ConfinementChip,
  OutcomeBadge,
} from "../wardyn/primitives";
import { Mono } from "../wardyn/code-block";
import { CopyButton } from "../wardyn/copy-button";
import { InboundOutcome, NoCaller, SourceLabel } from "../wardyn/audit-inbound";
import {
  AuditDecision,
  ErasedFields,
  RuleSourceChip,
  toolRuleDecision,
} from "../wardyn/audit-decision";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/tabs";
import { RETENTION } from "../wardyn/copy/audit-retention";
import { cn } from "../ui/utils";
import { type ConsoleView, runPath } from "../wardyn/console-view";
import { eventKind, GROUND_TRUTH, KIND_META } from "./audit";

// The Events and Retention views sit in the active tab's panel, so each tab's aria-controls names a panel on the page.
export function AuditTabs({ show, tab, onTab, children }: { show: boolean; tab: "events" | "retention"; onTab: (t: "events" | "retention") => void; children: React.ReactNode }) {
  if (!show) return <>{children}</>;
  return (
    <Tabs value={tab} onValueChange={(v) => onTab(v as "events" | "retention")}>
      <TabsList className="mb-4">
        <TabsTrigger value="events">{RETENTION.TAB_EVENTS}</TabsTrigger>
        <TabsTrigger value="retention">{RETENTION.TAB}</TabsTrigger>
      </TabsList>
      <TabsContent value={tab}>{children}</TabsContent>
    </Tabs>
  );
}

// A sentence kept as pieces: a unit name renders mono, the rest as written.
export function renderPieces(pieces: CopyPiece[]): React.ReactNode {
  return pieces.map((p, i) => (typeof p === "string" ? <React.Fragment key={i}>{p}</React.Fragment> : <Mono key={i}>{p.mono}</Mono>));
}

// Per-run drill banner: real run fields only (id / agent / task / repo / the
// metals ConfinementChip). "Open run" deep-links to /runs/:id.
// A true 404 (getRun resolved undefined) reads as "archived or deleted"; a
// REJECTED fetch (500/network/403) is a distinct, transient failure with its
// own message + Retry — collapsing the two told an operator their run was
// gone when the control plane had just hiccuped (ui-auditRec-3).
export function DrillBanner({
  runId,
  run,
  loading,
  error,
  view,
  onRetry,
  onClear,
  unitRun,
}: {
  runId: string;
  run: AgentRun | undefined;
  loading: boolean;
  error: "not-found" | "failed" | null;
  view: ConsoleView;
  onRetry: () => void;
  onClear: () => void;
  /** A unit admin's drill of a run whose page is closed to them: the audit trail is all there is. */
  unitRun: boolean;
}) {
  return (
    <div className="mb-4 flex flex-wrap items-center gap-3 rounded-xl border border-primary/25 bg-primary/5 px-4 py-3">
      <Mono className="text-sm text-foreground" title={runId}>
        {runId.replace("run_", "")}
      </Mono>
      {loading ? (
        <span className="text-xs text-muted-foreground">Loading run…</span>
      ) : run ? (
        <>
          <AgentBadge agent={run.agent} />
          <span className="max-w-[280px] truncate text-sm text-muted-foreground" title={run.task || undefined}>
            {runHeadline(run)}
          </span>
          <span className="font-mono text-xs text-muted-foreground">{run.repo}</span>
          <ConfinementChip value={run.confinement_class} />
        </>
      ) : unitRun ? (
        <>
          <span className="text-sm font-medium text-foreground">{AUDIT.UNIT_DRILL_TITLE}</span>
          <span className="text-xs text-muted-foreground">{AUDIT.UNIT_DRILL_BODY}</span>
        </>
      ) : error === "failed" ? (
        <>
          <span className="text-xs text-muted-foreground">Couldn&apos;t load this run.</span>
          <button onClick={onRetry} className="text-xs font-medium text-primary hover:underline">
            Retry
          </button>
        </>
      ) : (
        <span className="text-xs text-muted-foreground">Run not found — it may have been archived or deleted.</span>
      )}
      <div className="ml-auto flex items-center gap-4">
        {!unitRun && (
          <Link
            to={runPath(view, runId)}
            className="inline-flex items-center gap-1 text-sm font-medium text-primary hover:underline"
          >
            Open run <ArrowRight className="size-3.5" />
          </Link>
        )}
        <button onClick={onClear} className="text-sm text-muted-foreground hover:text-foreground">
          {unitRun ? AUDIT.UNIT_DRILL_BACK : "Show all events"}
        </button>
      </div>
    </div>
  );
}

// Outcome, rendered per the event's real kind — never a fabricated field:
//  - run.kill is the ONE solid-red enforcement chip (saturated red reserved for it)
//  - an egress decision renders its decision (allow/deny/pending) as mono tinted text
//  - a successful credential.mint reads as "brokered" (still outcome=success on
//    the wire — this is just the honest word for what that success means)
//  - approval.decide reads as approved/denied with an icon
//  - everything else falls back to the shared OutcomeBadge (success/denied/failure)
export function EventOutcome({ e }: { e: AuditEvent }) {
  if (e.action === "run.kill") {
    return <Chip tone="danger" className="border-danger bg-danger text-danger-foreground">{killWords(e).chip}</Chip>;
  }
  if (isEgressDecision(e)) {
    // A network-fault deny prints "failed", not "deny": the connection was
    // allowed and then broke. It takes the warning tone (a fault to look at, not
    // a refusal), the same tone a held request uses.
    const decision = isNetworkFault(e) ? "failed" : e.action.slice("egress.".length);
    const tone =
      decision === "allow" ? "text-success" : decision === "deny" ? "text-danger" : "text-warning";
    return <span className={cn("font-mono text-xs font-semibold", tone)}>{decision}</span>;
  }
  if (isInbound(e)) return <InboundOutcome allowed={e.action === "inbound.allow"} />;
  const source = serviceSource(e);
  if (source) return <SourceLabel source={source} />;
  if (e.action === "credential.mint" && e.outcome === "success") {
    return <span className="font-mono text-xs font-semibold text-info">brokered</span>;
  }
  if (e.action === "approval.decide") {
    // The backend writes outcome:"success" for EVERY approval.decide — approve OR
    // deny — so the real verdict lives in data.decision. Branch on that; a denial
    // rendered as a green ✓ approved would falsify the audit record.
    const decision = e.data?.decision;
    if (decision === "DENIED") {
      return (
        <span className="inline-flex items-center gap-1 text-xs font-medium text-danger">
          <CircleX className="size-3.5" /> denied
        </span>
      );
    }
    if (decision === "APPROVED") {
      return (
        <span className="inline-flex items-center gap-1 text-xs font-medium text-success">
          <CircleCheck className="size-3.5" /> approved
        </span>
      );
    }
    return <OutcomeBadge outcome={e.outcome} />;
  }
  return <OutcomeBadge outcome={e.outcome} />;
}

// Kernel ground-truth health. The event list itself can only ever show a LIVE
// sensor (kernel.sensor.ping rows): "unavailable" (no heartbeat on record) and
// "degraded" (stale beat) are the ABSENCE of events, so they render as an empty
// list indistinguishable from a quiet window — exactly the blindness that has to
// stay visible. Nothing is claimed when the daemon doesn't report the field.
export function GroundTruthChip({ value }: { value?: { state?: string; reason?: string } }) {
  const state = value?.state;
  if (!state) return null;
  const meta = GROUND_TRUTH[state] ?? { tone: "neutral" as const, hint: "" };
  const hint = value?.reason ?? meta.hint;
  return (
    <Chip
      tone={meta.tone}
      dot
      title={hint}
      srLabel={hint ? `Kernel ground truth ${state} — ${hint}` : `Kernel ground truth ${state}`}
    >
      Ground truth · {state}
    </Chip>
  );
}

export function EventRow({
  event,
  runTitles,
  onDrill,
  plainRunRef,
}: {
  event: AuditEvent;
  runTitles: ReadonlyMap<string, string>;
  onDrill: (runId: string) => void;
  /** Inside a drill that is already open on this run, the reference has nowhere to go: text, no button. */
  plainRunRef?: boolean;
}) {
  const kind = eventKind(event);
  // A rule-decided call says who decided it instead of naming a host it never
  // dialled — the decision log for one of these carries the CONTROL PLANE as
  // its host, so "Allowed egress to …" would be false on the row.
  const ruled = toolRuleDecision(event);
  const Icon = KIND_META[kind].Icon;
  const detail = inboundDetail(event, true);
  const callId = gatewayCallId(event);
  // Below sm the row is up to three lines: time, actor, icon and outcome, then the description, then the run reference (#3036).
  // `order` moves the outcome up without touching the DOM order; from sm up it is the one line it always was (#2849).
  return (
    <div className="flex flex-wrap items-center gap-3 px-4 py-3 hover:bg-surface-2/50 xl:flex-nowrap">
      <span
        className="w-[84px] shrink-0 font-mono text-xs text-muted-foreground"
        title={absoluteTime(event.time)}
      >
        {clockTime(event.time)}
      </span>
      {/* Fixed-width cells so the description and the run chip start at the same x on every row (#2852). */}
      <span data-testid="audit-actor-cell" className="w-[96px] shrink-0">
        {hasNoCaller(event) ? <NoCaller /> : <ActorTypeChip type={event.actor_type} />}
      </span>
      <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      {ruled ? (
        <AuditDecision event={event} className="order-2 flex min-w-[12rem] flex-1 items-center gap-2 text-sm sm:order-none sm:min-w-0" />
      ) : (
        <span className="order-2 flex min-w-[12rem] flex-1 items-center gap-2 sm:order-none sm:min-w-0">
          {detail || callId ? (
            <span className="flex min-w-0 flex-1 flex-col gap-0.5 sm:min-w-[10rem]">
              <span className="truncate text-sm text-foreground" title={`${describeEvent(event)}\n${event.action}`}>
                {describeEvent(event)}
              </span>
              {detail ? (
                <span data-testid="audit-detail" className="truncate font-mono text-xs text-muted-foreground" title={detail}>
                  {detail}
                </span>
              ) : (
                // Cut at a narrow width, and Copy still takes the whole value.
                <span data-testid="audit-call-id" className="flex min-w-0 items-center gap-1 font-mono text-xs text-muted-foreground">
                  <span className="min-w-0 truncate" title={callId!}>
                    {AUDIT.CALL_ID_LINE(callId!)}
                  </span>
                  <CopyButton
                    text={callId!}
                    label={AUDIT.COPY_CALL_ID}
                    iconClassName="size-3"
                    className="shrink-0 rounded-sm p-0.5 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                  />
                </span>
              )}
            </span>
          ) : (
            <span className="flex-1 truncate sm:min-w-[10rem] text-sm text-foreground" title={`${describeEvent(event)}\n${event.action}`}>
              {describeEvent(event)}
            </span>
          )}
          <RuleSourceChip event={event} />
          <ErasedFields event={event} className="shrink-0 text-xs" />
        </span>
      )}
      {event.run_id && plainRunRef && (
        <span className="order-3 max-w-[14rem] shrink-0 text-sm text-muted-foreground sm:order-none sm:min-w-0 sm:shrink">
          Run <Mono title={event.run_id}>{shortRunId(event.run_id)}</Mono>
        </span>
      )}
      {event.run_id && !plainRunRef && (
        <RunRef
          runId={event.run_id}
          title={runTitles.get(event.run_id)}
          onOpen={() => onDrill(event.run_id!)}
          className="order-3 max-w-[14rem] shrink-0 sm:order-none sm:shrink"
        />
      )}
      <div data-testid="audit-outcome-cell" className="order-1 ml-auto w-[72px] shrink-0 sm:order-none sm:ml-0">
        <EventOutcome e={event} />
      </div>
    </div>
  );
}
