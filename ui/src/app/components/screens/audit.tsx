/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Link, useNavigate } from "react-router-dom";
import {
  ScrollText,
  Search,
  ArrowRight,
  Globe,
  TerminalSquare,
  KeyRound,
  ShieldCheck,
  Activity,
  Skull,
  CircleCheck,
  CircleX,
} from "lucide-react";
import type { AuditEvent, ActorType, AgentRun } from "../../lib/types";
import { isNetworkFault, runHeadline } from "../../lib/types";
import { describeEvent, hasNoCaller, inboundDetail, isInbound, serviceSource } from "../../lib/audit-copy";
import { RunRef, shortRunId } from "../wardyn/run-ref";
import { AUDIT, unitEmptyPieces, unitNotePieces } from "./audit-copy";
import type { CopyPiece } from "./audit-copy";
import { audit as api, gatewayCallId } from "../../lib/api/audit";
import { LIST_LIMIT } from "../../lib/api/core";
import { health as healthApi } from "../../lib/api/health";
import { runs as runsApi } from "../../lib/api/runs";
import { Note } from "./governance/display";
import { absoluteTime, clockTime, mediumDate } from "../../lib/format";
import { usePoll } from "../../lib/use-poll";
import { Input } from "../ui/input";
import { Button } from "../ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../ui/select";
import {
  ActorTypeChip,
  AgentBadge,
  Chip,
  ConfinementChip,
  OutcomeBadge,
  SectionLabel,
} from "../wardyn/primitives";
import { Mono } from "../wardyn/code-block";
import { CopyButton } from "../wardyn/copy-button";
import { EmptyState, ErrorState, failureSentence, TableSkeleton, TruncatedNote } from "../wardyn/states";
import { useSearchDraft, useUrlFilters } from "../../lib/use-url-filters";
import { InboundOutcome, NoCaller, SourceLabel } from "../wardyn/audit-inbound";
import { AuditDecision, ErasedFields, RuleSourceChip, toolRuleDecision } from "../wardyn/audit-decision";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/tabs";
import { RETENTION } from "../wardyn/copy/audit-retention";
import { AuditRetention } from "./audit-retention";
import { cn } from "../ui/utils";
import { useSecurityOperator } from "../wardyn/operator-context";
import { runPath, useConsoleMode, type ConsoleView } from "../wardyn/console-view";

// Audit is append-only, so live-tailing is meaningful (unlike a poll on mutable
// state). Kept modest — this is a background refresh, not a chat stream.
const AUDIT_POLL_MS = 5000;
// The sensor's state turns degraded only once its heartbeat is two minutes old, so the screen reads it on load and
// then at most every 30 s, not on every 5 s refresh.
const SENSOR_HEALTH_EVERY_MS = 30_000;

// The four /healthz ebpf_groundtruth states. "unavailable" is the DEFAULT for
// nearly every install (the ground-truth tier is an opt-in compose profile), so
// it stays neutral — a permanent red chip for a feature nobody enabled trains
// operators to ignore it. degraded/idle are the actionable ones.
const GROUND_TRUTH: Record<string, { tone: "success" | "warning" | "neutral"; hint: string }> = {
  healthy: { tone: "success", hint: "fresh sensor heartbeats and real kernel events observed" },
  idle: { tone: "warning", hint: "sensor is beating but has observed no kernel events" },
  degraded: { tone: "warning", hint: "sensor heartbeat is stale — the sensor has stalled or died" },
  unavailable: { tone: "neutral", hint: "no eBPF sensor heartbeat is on record — this tier is opt-in" },
};

// Event-kind bucketing. AuditEvent.action is an open dotted-verb string the
// backend owns (internal/types/types.go); these are the REAL prefixes/values
// wardynd emits today:
//   egress.allow / egress.deny / egress.hold, llm.scan.<action>
//   kernel.process.exec / kernel.network.connect / kernel.file.write / ...
//   credential.mint / credential.revoke, identity.mint / identity.revoke,
//   secret.read / secret.write / secret.delete, integration.*,
//   run.subscription.inject
//   approval.decide / approval.expire
//   run.kill
//   everything else — run.create/build/dispatch/complete/..., session.*,
//   policy.*, recording.upload — is run/session/policy lifecycle.
// Bucketing is prefix-based so an action the table below doesn't know about yet
// degrades into "lifecycle" (the catch-all) instead of vanishing from a facet.
type EventKind = "egress" | "tool" | "credentials" | "approvals" | "lifecycle" | "enforcement";

const KIND_META: Record<EventKind, { label: string; Icon: React.ElementType }> = {
  egress: { label: "Egress", Icon: Globe },
  tool: { label: "Tool calls", Icon: TerminalSquare },
  credentials: { label: "Credentials", Icon: KeyRound },
  approvals: { label: "Approvals", Icon: ShieldCheck },
  lifecycle: { label: "Lifecycle", Icon: Activity },
  enforcement: { label: "Enforcement", Icon: Skull },
};

// Display order for the Event facet — matches how an operator scans severity:
// network -> execution -> credentials -> human review -> everything else -> kill.
const ACTOR_TYPES: ActorType[] = ["human", "agent", "system", "service"];
const KIND_ORDER: EventKind[] = ["egress", "tool", "credentials", "approvals", "lifecycle", "enforcement"];

function eventKind(e: AuditEvent): EventKind {
  const action = e.action;
  if (action === "run.kill" || action === "run.kill.confirm") return "enforcement";
  // A call the run's own tool_rules answered rides an egress.allow/deny
  // envelope, but it is a TOOL call — the proxy answered it on the brokered
  // approval route, not on the wire. Bucketing it under Egress hides it from
  // the one facet an operator would look in.
  if (toolRuleDecision(e)) return "tool";
  // An inbound call is network traffic the run answers: the egress facet's counterpart.
  if (action.startsWith("egress.") || action.startsWith("llm.scan.") || action.startsWith("inbound.")) return "egress";
  if (action.startsWith("kernel.") || action === "run.exec") return "tool";
  if (
    action.startsWith("credential.") ||
    action.startsWith("identity.") ||
    action.startsWith("secret.") ||
    // A run's gateway token mint is a credential event, as identity.mint is.
    action.startsWith("gateway_identity.") ||
    // DEADCODE-4: an integration IS credential material by reference (hosts/
    // header/credentials) — writing, deleting or adopting one belongs beside
    // secret.*/credential.*, not lumped into the lifecycle catch-all.
    action.startsWith("integration.") ||
    // run.subscription.inject is the managed-subscription credential
    // being injected proxy-side — a credential event wearing a run.* prefix,
    // not a run lifecycle step. (run.bedrock.configure stays in the lifecycle
    // catch-all: it's dispatch-time model-access wiring, not itself named a
    // credential family the way the other rows in this branch are.)
    action === "run.subscription.inject"
  ) {
    return "credentials";
  }
  if (action.startsWith("approval.")) return "approvals";
  return "lifecycle";
}

// Day grouping. Groups are created in the order their day is first seen while
// walking the (already server-ordered) event list — never re-sorted by
// wall-clock time. That preserves append (seq) order both within a day and
// across days, whichever direction the current query returned (newest-first
// for the global window, oldest-first for a per-run trail).
interface DayGroup {
  key: number;
  label: string;
  events: AuditEvent[];
}

function dayStart(iso: string): number {
  const d = new Date(iso);
  return new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
}

function dayLabel(ts: number): string {
  const now = new Date();
  const todayStart = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const oneDayMs = 86_400_000;
  if (ts === todayStart) return "Today";
  if (ts === todayStart - oneDayMs) return "Yesterday";
  // A row with an unreadable time yields a NaN day; say so instead of throwing.
  return Number.isNaN(ts) ? "Unknown date" : mediumDate(new Date(ts).toISOString());
}

function groupByDay(events: AuditEvent[]): DayGroup[] {
  const groups: DayGroup[] = [];
  const index = new Map<number, number>();
  for (const e of events) {
    const key = dayStart(e.time);
    let idx = index.get(key);
    if (idx === undefined) {
      idx = groups.length;
      index.set(key, idx);
      groups.push({ key, label: dayLabel(key), events: [] });
    }
    groups[idx].events.push(e);
  }
  return groups;
}

export function AuditScreen() {
  const navigate = useNavigate();
  // useSecurityOperator, not useOperator (0.7 §B): handleQueryAudit and
  // handleExportAudit scope the ORG-WIDE feed on isSecurityOperator
  // (internal/api/audit.go:73,169), so a security admin reaches the same
  // unfiltered trail an admin does — reading and verifying it is that tier's
  // job. The "admin-only" empty state below is all this gates.
  const securityOperator = useSecurityOperator();
  // A unit admin: not a security admin, and `/me` names at least one unit they administer. The units are read
  // here, once, and only as served; operator-context keeps no copy of them.
  const [unitsAdmin, setUnitsAdmin] = React.useState<{ unit_id: string; unit_name: string }[] | null>(null);
  React.useEffect(() => {
    let alive = true;
    void healthApi.whoami().then((me) => {
      if (alive) setUnitsAdmin(me?.unit_admin_of ?? []);
    });
    return () => {
      alive = false;
    };
  }, []);
  // null until /me answers (a failed read answers []: the member view). Until then no empty state may speak.
  const unitsKnown = securityOperator || unitsAdmin !== null;
  const unitAdmin = !securityOperator && (unitsAdmin?.length ?? 0) > 0;
  const view = useConsoleMode();
  const [events, setEvents] = React.useState<AuditEvent[]>([]);
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  // W25-W25.2-3: the run filter lives in the URL (?run_id=), not component
  // state. A member's ONLY reachable trail is a run they own (the server 200s
  // an empty list for any unfiltered /audit query), so the filter has to be
  // reachable from outside this screen — run-detail's "open full Audit" link
  // carries the run into it. Deep-linkable and survives a reload for free.
  // The search text and the Event/Actor facets live there too (q, kind, actor), so Back from a row lands on the
  // same filtered list. Opening a run is a drill-in: it pushes an entry, and Back removes it.
  const [searchParams, setFilters] = useUrlFilters();
  const runFilter = searchParams.get("run_id") ?? "";
  const setRunFilter = React.useCallback(
    (id: string) => setFilters({ run_id: id }, { push: id !== "" && id !== runFilter }),
    [setFilters, runFilter],
  );
  const query = searchParams.get("q") ?? "";
  const [draft, setQuery] = useSearchDraft(query, (q) => setFilters({ q }));
  // The Retention tab (mock packet M4) is the security tier's; everyone else
  // has the feed alone.
  const [tab, setTab] = React.useState<"events" | "retention">("events");
  const showRetention = securityOperator && tab === "retention";
  const kindParam = searchParams.get("kind") ?? "";
  const urlKind: EventKind | "all" = (KIND_ORDER as string[]).includes(kindParam) ? (kindParam as EventKind) : "all";
  // What load reads, so a change of kind (or of the router's setter, which follows the URL) does not reload.
  const dropKindRef = React.useRef({ urlKind, setFilters });
  React.useEffect(() => {
    dropKindRef.current = { urlKind, setFilters };
  }, [urlKind, setFilters]);
  const setKindFilter = (k: EventKind | "all") => setFilters({ kind: k === "all" ? "" : k });
  const actorParam = searchParams.get("actor") ?? "";
  const actorFilter: ActorType | "all" = ACTOR_TYPES.includes(actorParam as ActorType) ? (actorParam as ActorType) : "all";
  const setActorFilter = (a: ActorType | "all") => setFilters({ actor: a === "all" ? "" : a });
  const [groundTruth, setGroundTruth] = React.useState<{ state?: string; reason?: string }>();

  // #3036: run titles for the rows' run references, read once from the runs list. A failed or partial read only
  // leaves the id alone after "Run"; the rows never wait on it.
  const [runTitles, setRunTitles] = React.useState<ReadonlyMap<string, string>>(new Map());
  React.useEffect(() => {
    let live = true;
    void Promise.resolve()
      .then(() => runsApi.listRuns())
      .then((rs) => {
        if (live) setRunTitles(new Map(rs.map((r) => [r.id, r.title?.trim() || r.task])));
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);

  // Drill-in run context (id + agent + task + repo + barrier), fetched via the
  // real GET /runs/{id} — never invented from the audit event fields, which
  // don't carry them.
  const [drillRun, setDrillRun] = React.useState<AgentRun | undefined>(undefined);
  const [drillLoading, setDrillLoading] = React.useState(false);
  // ui-auditRec-3: a true 404 (getRun resolves undefined) is a PERMANENT
  // "archived or deleted" — a REJECTED fetch (500/network/403) is a transient
  // failure the operator can retry. Collapsing both into one message told an
  // operator their run was gone when the control plane had just hiccuped.
  const [drillError, setDrillError] = React.useState<"not-found" | "failed" | null>(null);

  // When a run_id filter is set, query the SERVER with run_id so we get that
  // run's authoritative, complete per-run trail (not a client filter over a
  // truncated global window that may have scrolled the run's events off).
  // Must NOT client re-sort by wall-clock time — the server returns events in
  // authoritative append (seq) order; re-sorting by `time` can reorder events
  // that share a timestamp and misrepresent causality. Preserve as-is.
  // Only the LATEST events read may write anything: a poll tick or load still in flight for the previous run
  // filter would otherwise land after the new filter's read and show the wrong run's trail, status, error,
  // liveness or sensor state under it. A superseded read resolves null, success or failure alike.
  const eventsRequestId = React.useRef(0);
  const healthReadAt = React.useRef(0);
  const healthRequestId = React.useRef(0);
  const fetchEvents = React.useCallback((withHealth = true) => {
    const requestId = ++eventsRequestId.current;
    // The kernel sensor's health rides along with the audit refresh: "unavailable" and "degraded" are the ABSENCE
    // of events, so an event list structurally cannot show them — a dead sensor reads exactly like a quiet one.
    // A load reads it at once; a poll tick only when the last read is SENSOR_HEALTH_EVERY_MS old. Its own request
    // id, since a tick that skips it must not drop a read still in flight. health() never rejects.
    if (withHealth || Date.now() - healthReadAt.current >= SENSOR_HEALTH_EVERY_MS) {
      healthReadAt.current = Date.now();
      const healthId = ++healthRequestId.current;
      void healthApi.health().then((h) => {
        if (healthRequestId.current === healthId) setGroundTruth(h.ebpf_groundtruth?.state ? h.ebpf_groundtruth : undefined);
      });
    }
    // A run's trail is served oldest-first, so a long one is cut off at its END, the part an operator is
    // investigating: ask for its newest page.
    // Resolves with the list it set, or null when a newer read superseded it.
    return (runFilter ? api.listAudit(runFilter, { newest: true }) : api.listAudit(undefined)).then(
      (list) => {
        if (eventsRequestId.current !== requestId) return null;
        setEvents(list);
        return list;
      },
      (e: unknown) => {
        if (eventsRequestId.current !== requestId) return null;
        throw e;
      },
    );
  }, [runFilter]);
  // A read that answers after the screen is gone is superseded: it must not write the URL from a screen that has left.
  React.useEffect(
    () => () => {
      eventsRequestId.current++;
      healthRequestId.current++;
    },
    [],
  );
  // The kind in the URL, dropped when the list a read just answered with lacks it. Called from a load and from a
  // poll tick, on the list that read set (null: superseded or unmounted, so nothing is judged). A kind that
  // leaves the window must not stay in the URL to narrow the list again when a later tick brings it back.
  const dropAbsentKind = (list: AuditEvent[] | null) => {
    const { urlKind: kind, setFilters: drop } = dropKindRef.current;
    if (list && kind !== "all" && !list.some((e) => eventKind(e) === kind)) drop({ kind: "" });
  };

  // Whether the LAST read actually answered. `status` cannot carry this: the
  // live tail deliberately keeps the last good view on a failed tick and so
  // stays "ready" forever, which is what let the green chip below keep
  // claiming the trail was appending over a feed that had stopped answering
  // (CONSOLE-RULES §10 — a result verb needs a real result behind it).
  const [pollStale, setPollStale] = React.useState(false);

  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();
  const load = React.useCallback(() => {
    setStatus("loading");
    fetchEvents()
      .then((list) => {
        if (!list) return;
        setPollStale(false);
        setStatus("ready");
        dropAbsentKind(list);
      })
      .catch((e) => {
        setLoadMessage(failureSentence(e));
        setStatus("error");
      });
  }, [fetchEvents]);
  React.useEffect(load, [load]);

  // Live-tail: audit is append-only, so a background poll is meaningful (new
  // events only ever get added). Refresh quietly — never flip back to the
  // loading skeleton, that would flicker the whole list every tick.
  // Returned, so usePoll's in-flight guard holds the next tick until this read answers: a read slower than the
  // interval would otherwise be overtaken by the next tick and dropped by the request-id guard above, every time.
  const tick = React.useCallback(() => {
    return fetchEvents(false)
      .then((list) => {
        if (!list) return;
        setPollStale(false);
        setStatus("ready");
        dropAbsentKind(list);
      })
      .catch((e) => {
        /* transient poll failure — keep the last good view and retry next
           tick, but stop asserting the trail is live while it is not. */
        setPollStale(true);
        // A tick that overtook the filter's first read is that first read: nothing else will end the loading state.
        setLoadMessage(failureSentence(e));
        setStatus((s) => (s === "loading" ? "error" : s));
      });
  }, [fetchEvents]);
  usePoll(tick, AUDIT_POLL_MS, status !== "ready" || showRetention);

  // Monotonic guard: the runFilter effect below and a manual Retry can each
  // start a fetch, and either can still be in flight when the other starts
  // (or when runFilter changes/clears again) — only the LATEST request's
  // resolution is allowed to write state, so a stale response can never
  // clobber a newer one.
  const drillRequestId = React.useRef(0);

  const fetchDrillRun = React.useCallback((id: string) => {
    const requestId = ++drillRequestId.current;
    setDrillLoading(true);
    runsApi
      .getRun(id)
      .then((r) => {
        if (drillRequestId.current !== requestId) return;
        setDrillLoading(false);
        setDrillRun(r);
        setDrillError(r ? null : "not-found");
      })
      .catch(() => {
        if (drillRequestId.current !== requestId) return;
        setDrillLoading(false);
        setDrillRun(undefined);
        setDrillError("failed");
      });
  }, []);

  React.useEffect(() => {
    if (!runFilter) {
      drillRequestId.current++; // invalidate any request still in flight
      setDrillRun(undefined);
      setDrillError(null);
      setDrillLoading(false);
      return;
    }
    fetchDrillRun(runFilter);
  }, [runFilter, fetchDrillRun]);

  // Which event-kind facets actually have data in the loaded window — an "only
  // include facets that exist" rule so an operator never sees a dead filter for
  // a kind (e.g. Approvals) this window has none of.
  const presentKinds = React.useMemo(() => {
    const s = new Set<EventKind>();
    for (const e of events) s.add(eventKind(e));
    return s;
  }, [events]);

  // The Event facet's own SelectItem list is `KIND_ORDER.filter((k) =>
  // presentKinds.has(k))` — when the loaded window narrows (a run_id drill-in
  // whose authoritative trail lacks the selected kind) that item unmounts
  // while the URL still names it, leaving the trigger blank over a filter that
  // now matches nothing. So the kind in force is "all" once the loaded window
  // lacks it. It is derived, not written back to the URL: on Back or Forward
  // the events still belong to the previous filter for one render, and a write
  // from that render would drop a kind the entry being returned to carries.
  // Not before the first answer: a kind from the URL is not absent from a window that has not loaded.
  const kindFilter: EventKind | "all" = status === "ready" && urlKind !== "all" && !presentKinds.has(urlKind) ? "all" : urlKind;

  // Query / kind / actor are sub-filters applied over the loaded window. The
  // run_id filter is enforced server-side (above), so it is not re-applied here.
  const filtered = events.filter((e) => {
    const q = query.trim().toLowerCase();
    const matchQ =
      !q ||
      e.action.toLowerCase().includes(q) ||
      e.actor.toLowerCase().includes(q) ||
      (e.target ?? "").toLowerCase().includes(q) ||
      (e.run_id ?? "").toLowerCase().includes(q);
    const matchKind = kindFilter === "all" || eventKind(e) === kindFilter;
    const matchActor = actorFilter === "all" || e.actor_type === actorFilter;
    return matchQ && matchKind && matchActor;
  });

  const groups = React.useMemo(() => groupByDay(filtered), [filtered]);

  // A unit admin is refused the run page of a run they do not own with the same 404 as a missing run, so a
  // 404 alone cannot say which. A trail that came back with rows can only be a run in their units.
  const unitRun = unitAdmin && drillError === "not-found" && status === "ready" && events.length > 0;

  const noFiltersActive = !query && kindFilter === "all" && actorFilter === "all" && !runFilter;

  const clearFilters = () => setFilters({ q: "", kind: "", actor: "", run_id: "" });

  return (
    <PageContainer width="list">
      <PageHeader
        title="Audit"
        description={
          unitAdmin
            ? AUDIT.UNIT_DESCRIPTION
            : "Append-only. Recorded egress decisions, brokered credentials, approvals and enforcement actions, across the runs you can see."
        }
      />

      <AuditTabs show={securityOperator} tab={tab} onTab={setTab}>
      {showRetention ? (
        <AuditRetention />
      ) : (
      <>
      <div className="mb-4 flex flex-wrap items-center gap-3">
        <div className="relative w-full max-w-sm">
          <Search className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            aria-label="Search events"
            placeholder="Search events, domains, run IDs…"
            value={draft}
            onChange={(e) => setQuery(e.target.value)}
            className="pl-9"
          />
        </div>

        <Select value={kindFilter} onValueChange={(v) => setKindFilter(v as EventKind | "all")}>
          <SelectTrigger size="sm" className="w-[150px]" aria-label="Event">
            <SelectValue placeholder="Event" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All events</SelectItem>
            {KIND_ORDER.filter((k) => presentKinds.has(k)).map((k) => (
              <SelectItem key={k} value={k}>
                {KIND_META[k].label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>

        <Select value={actorFilter} onValueChange={(v) => setActorFilter(v as ActorType | "all")}>
          <SelectTrigger size="sm" className="w-[130px]" aria-label="Actor">
            <SelectValue placeholder="Actor" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All actors</SelectItem>
            <SelectItem value="human">Human</SelectItem>
            <SelectItem value="agent">Agent</SelectItem>
            <SelectItem value="system">System</SelectItem>
            <SelectItem value="service">Service</SelectItem>
          </SelectContent>
        </Select>

        <div className="ml-auto flex flex-wrap items-center gap-3">
          <GroundTruthChip value={groundTruth} />
          {status === "ready" && !pollStale && (
            <Chip tone="success" dot pulse title="Polling for new events">
              Live · appending
            </Chip>
          )}
          {status === "ready" && pollStale && (
            <Chip tone="warning" dot>
              Not updating — retrying
            </Chip>
          )}
          <span className="whitespace-nowrap text-sm text-muted-foreground">
            {status === "ready" && `${filtered.length} event${filtered.length === 1 ? "" : "s"}`}
          </span>
        </div>
      </div>

      {runFilter && (
        <DrillBanner
          runId={runFilter}
          run={drillRun}
          loading={drillLoading || !unitsKnown || (unitAdmin && drillError === "not-found" && status !== "ready")}
          error={drillError}
          view={view}
          onRetry={() => fetchDrillRun(runFilter)}
          onClear={() => setRunFilter("")}
          unitRun={unitRun}
        />
      )}

      {unitAdmin && !unitRun && (
        <div className="mb-4">
          <Note>
            <p className="font-medium text-foreground">{AUDIT.UNIT_NOTE_TITLE}</p>
            <p>{renderPieces(unitNotePieces((unitsAdmin ?? []).map((u) => u.unit_name)))}</p>
          </Note>
        </div>
      )}

      {/* MEDIUM/fix: when the window is capped, say so explicitly — otherwise
          the operator may believe they're seeing the full log when they're not.
          Filtering by a specific run pulls that run's complete trail server-side
          (its own page, not a slice of the global one), but a long-running/chatty
          run can still hit the cap — this used to be suppressed unconditionally
          whenever runFilter was set, silently hiding that this run's own trail
          was cut off too. Only the real page cap is stated — no invented
          retention/pruning numbers. Both branches ask for LIST_LIMIT and the
          server honors it (its own max), so one cap covers both. */}
      {status === "ready" && (
        <TruncatedNote count={events.length} cap={LIST_LIMIT}>
          {runFilter
            ? `Showing the newest ${LIST_LIMIT} events for this run (truncated) — its earliest events are not shown here.`
            : `Showing the newest ${LIST_LIMIT} events. Older events aren't shown here. Filter by a run to see that run's own trail.`}
        </TruncatedNote>
      )}

      {status === "loading" || !unitsKnown ? (
        <div className="overflow-hidden rounded-xl border border-border bg-card">
          <TableSkeleton rows={8} cols={5} />
        </div>
      ) : status === "error" ? (
        <div className="overflow-hidden rounded-xl border border-border bg-card">
          <ErrorState message={loadMessage} onRetry={load} />
        </div>
      ) : filtered.length === 0 ? (
        <div className="overflow-hidden rounded-xl border border-border bg-card">
          {noFiltersActive && unitAdmin ? (
            <EmptyState
              icon={ScrollText}
              title={AUDIT.UNIT_EMPTY_TITLE}
              description={renderPieces(unitEmptyPieces((unitsAdmin ?? [])[0].unit_name))}
              action={
                <Button variant="outline" onClick={() => navigate("/runs")}>
                  Open Runs
                </Button>
              }
            />
          ) : noFiltersActive && !securityOperator ? (
            // W25-W25.2-3: a member's global feed (no run_id) is ALWAYS empty —
            // handleQueryAudit scopes members to a run they own and requires
            // ?run_id= to do it (internal/api/audit.go). "The trail starts with
            // your first run" is false here: the member may well have runs with
            // events, they're just not reachable from this unfiltered view.
            <EmptyState
              icon={ScrollText}
              title={AUDIT.MEMBER_FEED_TITLE}
              description="You can still see a run's own trail: open the run and use its Audit tab — its “open full Audit” link brings that run's events here."
              action={
                <Button variant="outline" onClick={() => navigate("/runs")}>
                  Open Runs
                </Button>
              }
            />
          ) : noFiltersActive ? (
            <EmptyState
              icon={ScrollText}
              title="The trail starts with your first run."
              description="Recorded egress decisions, brokered credentials, approvals and enforcement actions appear here the moment you launch a run."
              action={
                // An audit screen doesn't need to own a run-launcher — /runs
                // is already the canonical "Launch your first run" CTA (its
                // own empty state). This just points there instead of
                // duplicating a second NewRunDialog mount.
                <Button variant="outline" onClick={() => navigate("/runs")}>
                  Open Runs
                </Button>
              }
            />
          ) : (
            <EmptyState
              icon={ScrollText}
              title="No events match these filters."
              description="Try a different search term or facet."
              action={
                <Button variant="outline" onClick={clearFilters}>
                  Clear filters
                </Button>
              }
            />
          )}
        </div>
      ) : (
        <div className="space-y-4">
          {groups.map((g) => (
            <div key={g.key} className="overflow-hidden rounded-xl border border-border bg-card">
              <div className="border-b border-border bg-surface-2/60 px-4 py-2">
                <SectionLabel>{g.label}</SectionLabel>
              </div>
              <div className="divide-y divide-border">
                {g.events.map((e) => (
                  <EventRow key={e.id} event={e} runTitles={runTitles} onDrill={setRunFilter} plainRunRef={unitRun} />
                ))}
              </div>
            </div>
          ))}
        </div>
      )}
      </>
      )}
      </AuditTabs>

    </PageContainer>
  );
}

// The Events and Retention views sit in the active tab's panel, so each tab's aria-controls names a panel on the page.
function AuditTabs({ show, tab, onTab, children }: { show: boolean; tab: "events" | "retention"; onTab: (t: "events" | "retention") => void; children: React.ReactNode }) {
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
function renderPieces(pieces: CopyPiece[]): React.ReactNode {
  return pieces.map((p, i) => (typeof p === "string" ? <React.Fragment key={i}>{p}</React.Fragment> : <Mono key={i}>{p.mono}</Mono>));
}

// Per-run drill banner: real run fields only (id / agent / task / repo / the
// metals ConfinementChip). "Open run" deep-links to /runs/:id.
// A true 404 (getRun resolved undefined) reads as "archived or deleted"; a
// REJECTED fetch (500/network/403) is a distinct, transient failure with its
// own message + Retry — collapsing the two told an operator their run was
// gone when the control plane had just hiccuped (ui-auditRec-3).
function DrillBanner({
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
//  - egress.* renders its decision (allow/deny/pending) as mono tinted text
//  - a successful credential.mint reads as "brokered" (still outcome=success on
//    the wire — this is just the honest word for what that success means)
//  - approval.decide reads as approved/denied with an icon
//  - everything else falls back to the shared OutcomeBadge (success/denied/failure)
function EventOutcome({ e }: { e: AuditEvent }) {
  if (e.action === "run.kill") {
    return <Chip tone="danger" className="border-danger bg-danger text-danger-foreground">Killed</Chip>;
  }
  if (e.action.startsWith("egress.")) {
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
function GroundTruthChip({ value }: { value?: { state?: string; reason?: string } }) {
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

function EventRow({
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
