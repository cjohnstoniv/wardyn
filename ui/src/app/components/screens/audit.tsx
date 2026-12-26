/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import {
  Activity,
  Globe,
  KeyRound,
  ScrollText,
  Search,
  ShieldCheck,
  Skull,
  TerminalSquare,
} from "lucide-react";
import type { ActorType, AuditEvent } from "../../lib/types";
import { AUDIT, unitEmptyPieces, unitNotePieces } from "./audit-copy";
import { audit as api } from "../../lib/api/audit";
import { LIST_LIMIT } from "../../lib/api/core";
import { health as healthApi } from "../../lib/api/health";
import { runs as runsApi } from "../../lib/api/runs";
import { Note } from "./governance/display";
import { mediumDate } from "../../lib/format";
import { usePoll } from "../../lib/use-poll";
import { queryClient } from "../../lib/query-client";
import { Input } from "../ui/input";
import { Button } from "../ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../ui/select";
import { Chip, SectionLabel } from "../wardyn/primitives";
import {
  EmptyState,
  ErrorState,
  failureSentence,
  TableSkeleton,
  TruncatedNote,
} from "../wardyn/states";
import { useSearchDraft, useUrlFilters } from "../../lib/use-url-filters";
import { toolRuleDecision } from "../wardyn/audit-decision";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { AuditRetention } from "./audit-retention";
import { useSecurityOperator } from "../wardyn/operator-context";
import { useConsoleMode } from "../wardyn/console-view";
import { AuditTabs, DrillBanner, EventRow, GroundTruthChip, renderPieces } from "./audit-event-row";

// Audit is append-only, so live-tailing is meaningful (unlike a poll on mutable
// state). Kept modest — this is a background refresh, not a chat stream.
const AUDIT_POLL_MS = 5000;
// The sensor's state turns degraded only once its heartbeat is two minutes old, so the screen reads it on load and
// then at most every 30 s, not on every 5 s refresh.
const SENSOR_HEALTH_EVERY_MS = 30_000;
const NO_EVENTS: AuditEvent[] = [];

// The four /healthz ebpf_groundtruth states. "unavailable" is the DEFAULT for
// nearly every install (the ground-truth tier is an opt-in compose profile), so
// it stays neutral — a permanent red chip for a feature nobody enabled trains
// operators to ignore it. degraded/idle are the actionable ones.
export const GROUND_TRUTH: Record<string, { tone: "success" | "warning" | "neutral"; hint: string }> = {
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

export const KIND_META: Record<EventKind, { label: string; Icon: React.ElementType }> = {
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

export function eventKind(e: AuditEvent): EventKind {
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

// Day grouping. A group is a run of CONTIGUOUS rows of one day, walking the (already server-ordered) event
// list — never re-sorted and never merged across a gap. That preserves append (seq) order both within a day and
// across days, whichever direction the current query returned (newest-first for the global window, oldest-first
// for a per-run trail), so Tue, Mon, Tue is three groups. A group is keyed by its first row's id.
interface DayGroup {
  key: string;
  day: number;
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
  for (const e of events) {
    const day = dayStart(e.time);
    const last = groups[groups.length - 1];
    // Object.is: two rows with an unreadable time (NaN) are one run of "Unknown date", as before.
    if (last && Object.is(last.day, day)) last.events.push(e);
    else groups.push({ key: e.id, day, label: dayLabel(day), events: [e] });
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
  const unitsReadId = React.useId();
  const unitsKey = React.useMemo(() => ["whoami", "audit-units", unitsReadId], [unitsReadId]);
  const unitsRead = useQuery({ queryKey: unitsKey, queryFn: () => healthApi.whoami().then((me) => me?.unit_admin_of ?? []) }, queryClient);
  const unitsAdmin = unitsRead.data ?? null;
  // null until /me answers (a failed read answers []: the member view). Until then no empty state may speak.
  const unitsKnown = securityOperator || unitsAdmin !== null;
  const unitAdmin = !securityOperator && (unitsAdmin?.length ?? 0) > 0;
  const view = useConsoleMode();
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
  // ui-auditRec-3: a true 404 (getRun resolves undefined) is a PERMANENT
  // "archived or deleted" — a REJECTED fetch (500/network/403) is a transient
  // failure the operator can retry. Collapsing both into one message told an
  // operator their run was gone when the control plane had just hiccuped.
  // getRun answers undefined for a 404; a query may not resolve undefined, so "not found" is null here.
  const drillQuery = useQuery(
    {
      queryKey: ["audit", runFilter, "run"],
      queryFn: async () => (await runsApi.getRun(runFilter)) ?? null,
      enabled: runFilter !== "",
    },
    queryClient,
  );
  const drillRun = drillQuery.isError ? undefined : (drillQuery.data ?? undefined);
  const drillLoading = drillQuery.isFetching;
  const drillError: "not-found" | "failed" | null = drillQuery.isError ? "failed" : drillQuery.data === null ? "not-found" : null;

  // When a run_id filter is set, query the SERVER with run_id so we get that
  // run's authoritative, complete per-run trail (not a client filter over a
  // truncated global window that may have scrolled the run's events off).
  // Must NOT client re-sort by wall-clock time — the server returns events in
  // authoritative append (seq) order; re-sorting by `time` can reorder events
  // that share a timestamp and misrepresent causality. Preserve as-is.
  // The read is keyed by the run filter, so an answer for an earlier filter lands under that filter's key and is never shown under this one.
  // A run's trail is served oldest-first, so a long one is cut off at its END, the part an operator is
  // investigating: ask for its newest page.
  const eventsQuery = useQuery(
    {
      queryKey: ["audit", runFilter, "events"],
      // Held beside the rows: the query's sharing of equal data would drop a property set on the array itself.
      queryFn: async () => {
        const rows = await (runFilter ? api.listAudit(runFilter, { newest: true }) : api.listAudit(undefined));
        return { rows, truncated: !!rows.truncated };
      },
    },
    queryClient,
  );
  const events = eventsQuery.data?.rows ?? NO_EVENTS;
  const status: "loading" | "error" | "ready" = eventsQuery.data ? "ready" : eventsQuery.isError ? "error" : "loading";
  // The kernel sensor's health rides along with the audit refresh: "unavailable" and "degraded" are the ABSENCE
  // of events, so an event list structurally cannot show them — a dead sensor reads exactly like a quiet one.
  // A load or a filter change reads it at once; a poll tick only when the last answer is SENSOR_HEALTH_EVERY_MS
  // old. health() never rejects.
  // keepPreviousData keeps the chip on screen across a filter change until the new answer lands.
  const sensorQuery = useQuery(
    { queryKey: ["audit", runFilter, "sensor"], queryFn: () => healthApi.health(), placeholderData: keepPreviousData },
    queryClient,
  );
  const groundTruth = sensorQuery.data?.ebpf_groundtruth?.state ? sensorQuery.data.ebpf_groundtruth : undefined;
  // The kind in the URL, dropped when the list a read just answered with lacks it. Called after every read of this
  // filter that answered, on the list that read set. A kind that
  // leaves the window must not stay in the URL to narrow the list again when a later tick brings it back.
  const dropAbsentKind = React.useCallback((list: AuditEvent[] | null) => {
    const { urlKind: kind, setFilters: drop } = dropKindRef.current;
    if (list && kind !== "all" && !list.some((e) => eventKind(e) === kind)) drop({ kind: "" });
  }, []);
  const { data: eventsData, dataUpdatedAt } = eventsQuery;
  React.useEffect(() => {
    if (eventsData) dropAbsentKind(eventsData.rows);
  }, [eventsData, dataUpdatedAt, dropAbsentKind]);

  // Whether the LAST read actually answered. `status` cannot carry this: the
  // live tail deliberately keeps the last good view on a failed tick and so
  // stays "ready" forever, which is what let the green chip below keep
  // claiming the trail was appending over a feed that had stopped answering
  // (CONSOLE-RULES §10 — a result verb needs a real result behind it).
  const pollStale = eventsQuery.isRefetchError;

  const loadMessage = eventsQuery.isError ? failureSentence(eventsQuery.error) : undefined;

  // Live-tail: audit is append-only, so a background poll is meaningful (new
  // events only ever get added). Refresh quietly — never flip back to the
  // loading skeleton, that would flicker the whole list every tick.
  // Returned, so usePoll's in-flight guard holds the next tick until this read answers: a read slower than the
  // interval would otherwise be overtaken by the next tick and dropped by the request-id guard above, every time.
  // With a list on screen a tick joins a read still in flight. With none yet it replaces that read, so a first read
  // that hangs is not waited on for good (TanStack joins a read with no data instead of cancelling it).
  const { refetch: refetchEvents } = eventsQuery;
  const { refetch: refetchSensor } = sensorQuery;
  const tick = React.useCallback(() => {
    const sensorAt = queryClient.getQueryState(["audit", runFilter, "sensor"])?.dataUpdatedAt ?? 0;
    if (Date.now() - sensorAt >= SENSOR_HEALTH_EVERY_MS) void refetchSensor({ cancelRefetch: false });
    const key = ["audit", runFilter, "events"];
    return queryClient.getQueryData(key) === undefined
      ? queryClient.cancelQueries({ queryKey: key, exact: true }).then(() => refetchEvents())
      : refetchEvents({ cancelRefetch: false });
  }, [refetchEvents, refetchSensor, runFilter]);
  // The poll's hold follows the screen one render late, as the status state did: a refocus that lands in the commit
  // of a filter change still reads, and replaces the new filter's first read.
  const [pollHeld, setPollHeld] = React.useState(true);
  React.useEffect(() => setPollHeld(status !== "ready" || showRetention), [status, showRetention]);
  usePoll(tick, AUDIT_POLL_MS, pollHeld);

  const retry = () => {
    void queryClient.resetQueries({ queryKey: ["audit", runFilter, "events"], exact: true });
    void sensorQuery.refetch();
  };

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
          onRetry={() => void drillQuery.refetch()}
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
      {/* The server says when rows were left out: a run with exactly a page of events has none. */}
      {status === "ready" && (
        <TruncatedNote count={eventsQuery.data?.truncated ? LIST_LIMIT : 0} cap={LIST_LIMIT}>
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
          <ErrorState message={loadMessage} onRetry={retry} />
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
