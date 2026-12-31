/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #1197 D2 — the Runs landing page, rewritten (design.md, the owner-approved
// home-runs packet): one calm
// page, a composer, a filter bar that lives in the URL, and sections ordered
// need-then-time (H-1/H-6) instead of a Board/Table density switch over every
// run at once. The row anatomy, colour/glyph rule and the server's own
// `attention` projection replace this screen's old client-side hold join —
// see runs/runs-model.ts for the one rule that used to be split across this
// file, board-groups.ts and App.tsx's badge.
import * as React from "react";
import { useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { FilterX, HeartPulse, Hexagon } from "lucide-react";
import { toast } from "../../lib/account-toasts";
import { useQuery } from "@tanstack/react-query";
import type { AgentRun, SetupStatus } from "../../lib/types";
import { runs as api } from "../../lib/api/runs";
import { LIST_LIMIT } from "../../lib/api/core";
import type { RunsListFilter, RunsListFilteredResult } from "../../lib/api/runs";
import { queryClient } from "../../lib/query-client";
import { boardCut, mergeBoardDelta } from "./runs/board-delta";
import { setup as setupApi } from "../../lib/api/setup";
import { usePoll } from "../../lib/use-poll";
import { deriveReadiness } from "../../lib/readiness";
import { useShellSetupStatus } from "../wardyn/model-access-context";
import { RunsFirstRun } from "./runs-first-run";
import { RunsMemberEmpty } from "./runs-member-empty";
import { Button } from "../ui/button";
import { cn } from "../ui/utils";
import { EmptyState, ErrorState, failureSentence } from "../wardyn/states";
import { PageHeader } from "../wardyn/page-header";
import { SchedulesLink } from "./schedules-link";
import { PageContainer } from "../wardyn/page-container";
import { useRequestIdentity, useRole } from "../wardyn/operator-context";
import { useConsoleMode } from "../wardyn/console-view";
import { RunsComposer } from "./runs/runs-composer";
import { RunsFilterBar } from "./runs/runs-filter-bar";
import { RunsSegmentBar } from "./runs/runs-segment-bar";
import { filterBySegment, RUN_SEGMENTS, segmentCounts, type RunSegment, type RunsSegmentFilter } from "./runs/runs-segment";
import { RunRowList } from "./runs/run-row";
import { AdminOlderLimitsCard } from "./runs/admin-older-limits-card";
import { FleetCapacityCard } from "./runs/fleet-capacity-card";
import {
  applySavedViewOwner,
  DEFAULT_RUNS_FILTERS,
  parseRunsFilters,
  runsFilterToServerOwner,
  runsFilterToServerStatus,
  runsFiltersAreDefault,
  serializeRunsFilters,
  type RunsFilterState,
} from "./runs/runs-filters";
import { isTopQuiet, nonAttentionRuns, sectionRuns, type RunSections } from "./runs/runs-model";
import { groupRunsBy } from "./runs/runs-groups";
import { WorkspaceNamesContext } from "./runs/board-groups";
import { useWorkspaceList } from "../../lib/use-workspace-list";
import { BUILTIN_RUNS_VIEWS, loadSavedRunsViews, saveRunsView, type SavedRunsView } from "./runs/runs-saved-views";
import {
  RUNS_AGED_WINDOW_LABEL,
  RUNS_INCLUDE_KILLED,
  RUNS_QUIET,
  RUNS_NO_MATCH_BODY,
  RUNS_SECTION,
  RUNS_SEGMENTS,
  RUNS_SHOW_30,
  runsSegmentPartialTitle,
  runsTruncatedNote,
  runsAgedNote,
  runsViewSaved,
} from "../wardyn/copy/runs-landing";

const SEGMENT_EMPTY: Record<RunSegment, string> = {
  agent_tasks: RUNS_SEGMENTS.AGENT_TASKS_EMPTY,
  environments: RUNS_SEGMENTS.ENVIRONMENTS_EMPTY,
  apps: RUNS_SEGMENTS.APPS_EMPTY,
  services: RUNS_SEGMENTS.SERVICES_EMPTY,
};

const POLL_MS = 3000;
// The hidden-run counts are a count over the caller's whole history, so the board reads them on load and at most
// once a minute, not on every poll; a poll in between keeps the last counts it read.
const COUNTS_EVERY_MS = 60_000;
const SETUP_POLL_MS = 5000;

// The board as last read for one key: the plain page and, on the Services segment, the service-only page, each joined
// onto the last answer between full reads (runs/board-delta.ts), and the hidden counts as of the last read that took
// them.
type RunsBoard = {
  res: RunsListFilteredResult;
  svc: RunsListFilteredResult | null;
  countsAt: number;
  plainHidden: number;
  hiddenOlder: number;
  hiddenKilled: number;
};
const NO_RUNS: AgentRun[] = [];

// One read of the board, given the key's last answer. A key's first read, and a read once a minute, takes the hidden
// counts and reads whole; a poll between them keeps the last counts, sends each page's cut and joins the answer onto
// the last.
async function readBoard(filter: RunsListFilter, servicesPicked: boolean, prev: RunsBoard | undefined): Promise<RunsBoard> {
  const skipCounts = prev !== undefined && Date.now() - prev.countsAt < COUNTS_EVERY_MS;
  const last = skipCounts ? prev : undefined;
  const since = (r: RunsListFilteredResult | null | undefined) => {
    const cut = r ? boardCut(r) : undefined;
    return cut ? { endedAfter: cut } : {};
  };
  // The segment counts and the "your runs" total read the plain page; the Services segment's rows, hidden
  // counts and truncation read the service-only one.
  const [read, svcRead] = await Promise.all([
    api.listRunsFiltered({ ...filter, skipCounts, ...since(last?.res) }),
    servicesPicked ? api.listRunsFiltered({ ...filter, service: true, skipCounts, ...since(last?.svc) }) : Promise.resolve(null),
  ]);
  const res = last ? mergeBoardDelta(last.res, read, LIST_LIMIT) : read;
  const svc = svcRead && last?.svc ? mergeBoardDelta(last.svc, svcRead, LIST_LIMIT) : svcRead;
  const shown = svc ?? res;
  return {
    res,
    svc,
    countsAt: res.countsRead ? Date.now() : (prev?.countsAt ?? 0),
    plainHidden: res.countsRead ? res.hiddenOlder + res.hiddenKilled : (prev?.plainHidden ?? 0),
    hiddenOlder: shown.countsRead ? shown.hiddenOlder : (prev?.hiddenOlder ?? 0),
    hiddenKilled: shown.countsRead ? shown.hiddenKilled : (prev?.hiddenKilled ?? 0),
  };
}

export function RunsScreen() {
  const navigate = useNavigate();
  const view = useConsoleMode();
  const adminView = view === "admin";
  const role = useRole();
  const location = useLocation();
  const [searchParams, setSearchParams] = useSearchParams();
  const filters = React.useMemo(() => parseRunsFilters(searchParams), [searchParams]);
  const setFilters = React.useCallback(
    (next: RunsFilterState) => setSearchParams(serializeRunsFilters(next), { replace: true }),
    [setSearchParams],
  );

  const { workspaces: workspaceList, reload: reloadWorkspaces } = useWorkspaceList();
  // The hook fetches nothing until asked; the names are what a run on a named workspace shows in place of "no repo".
  React.useEffect(() => {
    reloadWorkspaces();
  }, [reloadWorkspaces]);
  const workspaceNames = React.useMemo(() => Object.fromEntries(workspaceList.map((w) => [w.id, w.name])), [workspaceList]);

  const [earlierOpen, setEarlierOpen] = React.useState(false);
  // H-8: built-ins first, then whatever this browser has saved. Loaded once
  // (localStorage is synchronous) and refreshed locally on Save — no fetch,
  // no server round trip, per design.md §3.6.
  // Saved views belong to the person the shell confirmed; with no one confirmed, nothing is read or kept.
  const { principal, operatorResolved } = useRequestIdentity();
  const viewsOwner = operatorResolved ? principal : "";
  const [savedViews, setSavedViews] = React.useState<SavedRunsView[]>(() => [
    ...BUILTIN_RUNS_VIEWS,
    ...loadSavedRunsViews(viewsOwner),
  ]);

  const serverFilter = React.useMemo(
    () => ({
      view,
      // Only meaningful in the Admin view (H-4) — the User view forces
      // owner=me server-side regardless, so this never sends it there.
      owner: adminView ? runsFilterToServerOwner(filters.scope) : undefined,
      status: runsFilterToServerStatus(filters.status),
      endedWithin: filters.endedWithin,
      includeKilled: filters.includeKilled,
      workspace: filters.workspace === "all" ? undefined : filters.workspace,
      q: filters.q || undefined,
    }),
    [view, adminView, filters.scope, filters.status, filters.endedWithin, filters.includeKilled, filters.workspace, filters.q],
  );
  const servicesPicked = filters.segment === "services";
  // One key per filter, per navigation to /runs (location.key changes on every navigation, the shell's "New run"
  // coming back included) and per Retry: each reads whole with the counts, and no read begun before it answers for it.
  const [attempt, setAttempt] = React.useState(0);
  const key = React.useMemo(
    () => ["runs", "board", serverFilter, servicesPicked, location.key, attempt],
    [serverFilter, servicesPicked, location.key, attempt],
  );
  // gcTime Infinity: a board read leaves no collection timer behind (gcTime 0 sets one after every read). A key leaves
  // the cache here instead: a key the board has moved off, once useQuery has moved to the new one (its effect runs
  // before this one), and this key at the last unmount.
  const q = useQuery({ queryKey: key, queryFn: () => readBoard(serverFilter, servicesPicked, queryClient.getQueryData<RunsBoard>(key)), gcTime: Infinity }, queryClient);
  const { refetch } = q;
  React.useEffect(() => {
    queryClient.removeQueries({ queryKey: ["runs", "board"], predicate: (old) => old.getObserversCount() === 0 });
    return () => {
      if (queryClient.getQueryCache().find({ queryKey: key, exact: true })?.getObserversCount() === 0) queryClient.removeQueries({ queryKey: key, exact: true });
    };
  }, [key]);
  // The last answer that landed, under any key: while another key reads, or after it fails, the header, the segment
  // counts and the filter bar keep it.
  const [last, setLast] = React.useState<RunsBoard | null>(null);
  React.useEffect(() => {
    if (q.data) setLast(q.data);
  }, [q.data]);
  const shown = q.data ?? last;
  const runsList = shown?.res.runs ?? NO_RUNS;
  // The Services segment's own page: the server keeps only service runs before it pages, so an old service
  // is found under any other filter. Null on every other segment.
  const serviceRuns = shown?.svc ? shown.svc.runs : null;
  const hiddenOlder = shown?.hiddenOlder ?? 0;
  const hiddenKilled = shown?.hiddenKilled ?? 0;
  const truncated = shown ? (shown.svc ?? shown.res).truncated : false;
  // Whether the plain page (the one the segment counts read) was cut short, apart from the service page's own flag.
  const plainTruncated = shown?.res.truncated ?? false;
  // whether ANY fetch has ever landed. Only the very first load
  // shows the full-page skeleton (the design's "Loading" state); every
  // later one (a filter/search change, a view switch) is a REFETCH, and must
  // not unmount the filter bar under it — see the render below.
  const loadedOnce = shown !== null;
  const status: "loading" | "error" | "ready" = q.data !== undefined ? "ready" : q.isError ? "error" : "loading";
  const loadMessage = status === "error" ? failureSentence(q.error) : undefined;
  // Every run the caller owns, as of the last fetch no filter narrowed: a search, a status or a
  // workspace filter changes the rows shown, not how many runs there are. Read off this key's answer in render, so the
  // header never shows another key's count for a frame; the state keeps the last unfiltered value.
  const ownedNow =
    q.data && !adminView && filters.q === "" && filters.status === "all" && filters.workspace === "all"
      ? { n: q.data.res.runs.length + q.data.plainHidden, more: q.data.res.truncated }
      : null;
  const [owned, setOwned] = React.useState<{ n: number; more: boolean } | null>(null);
  const ownedN = ownedNow?.n;
  const ownedMore = ownedNow?.more;
  React.useEffect(() => {
    if (ownedN !== undefined) setOwned({ n: ownedN, more: !!ownedMore });
  }, [ownedN, ownedMore]);
  const ownedShown = ownedNow ?? owned;
  const retry = React.useCallback(() => setAttempt((n) => n + 1), []);

  // #10/D14: workspace-detail's "Start a run" CTA lands here with route
  // state instead of a stale pre-seed promise — New run is its own page, so
  // the intent is a redirect. `replace` keeps Back going where the operator
  // came from rather than bouncing through this screen again, and clearing
  // it isn't needed: a fresh navigate() replaces location.state outright.
  React.useEffect(() => {
    const s = location.state as { openNewRun?: boolean } | null;
    if (!s?.openNewRun) return;
    void navigate("/runs/new", { replace: true });
  }, [location.state, navigate]);

  // The page polls the filtered window instead of a flat 1000-row read
  // (design.md §4) — no manual-refresh control or "Live" chip; polling alone
  // carries the "alive" fact now.
  usePoll(() => refetch({ cancelRefetch: false }), POLL_MS, status !== "ready");

  // Setup status backs RunsFirstRun's own content
  // (readiness/confinementClasses/secretNames) — NOT the true-first-run
  // decision itself. `has_runs` is a bare deployment-wide existence check
  // (internal/api/setup.go), so it is the wrong signal for a member, or an
  // admin's own User view, on a deployment that has OTHER people's runs; see
  // `trueEmpty` below, which reads this caller's own scoped fetch instead.
  // The shell already reads /setup/status (and re-reads it on its Re-check), so that answer is used when there
  // is one; the page fetches its own only when it renders without a shell.
  const { status: shellStatus } = useShellSetupStatus();
  const [ownStatus, setOwnStatus] = React.useState<SetupStatus | null>(null);
  const loadSetupStatus = React.useCallback(
    () => setupApi.getSetupStatus().then(setOwnStatus).catch(() => {}),
    [],
  );
  React.useEffect(() => {
    if (!shellStatus) void loadSetupStatus();
  }, [loadSetupStatus, shellStatus]);
  const setupStatus = shellStatus ?? ownStatus;
  const readiness = setupStatus ? deriveReadiness(setupStatus) : null;
  const confinementClasses = setupStatus?.runner?.confinement_classes ?? [];
  usePoll(loadSetupStatus, SETUP_POLL_MS, !!shellStatus || !!setupStatus?.unreachable);

  // R17-N3: the segment narrows the fetched rows here; its counts follow the other filters.
  const counts = React.useMemo(() => {
    const c = segmentCounts(runsList);
    // The same rows the list shows: an older daemon ignores the service filter and returns every shape.
    return serviceRuns ? { ...c, services: filterBySegment(serviceRuns, "services").length } : c;
  }, [runsList, serviceRuns]);
  // A count is exact only when the page it came from was whole: the plain page for the shapes, the service-only
  // page for Services while that segment is picked.
  const countsAtLeast = React.useMemo(() => {
    const segs: RunsSegmentFilter[] = ["all", ...RUN_SEGMENTS];
    return segs.filter((seg) => (seg === "services" && serviceRuns ? truncated : plainTruncated));
  }, [plainTruncated, truncated, serviceRuns]);
  const shownRuns = React.useMemo(
    () => (serviceRuns ? filterBySegment(serviceRuns, "services") : filterBySegment(runsList, filters.segment)),
    [runsList, serviceRuns, filters.segment],
  );
  // Grouped as of the read, not only when the rows change: unchanged rows still move across midnight and 7 or 30 days.
  const readAt = q.dataUpdatedAt;
  const sections: RunSections = React.useMemo(() => sectionRuns(shownRuns, readAt || Date.now()), [shownRuns, readAt]);
  const workspaceOptions = React.useMemo(
    () => {
      const labels = [...runsList, ...(serviceRuns ?? [])].map((r) => r.repo || r.workspace_path).filter((l): l is string => !!l);
      if (filters.workspace !== "all") labels.push(filters.workspace);
      return Array.from(new Set(labels)).sort();
    },
    [runsList, serviceRuns, filters.workspace],
  );

  // scope only ever narrows anything in the Admin view (H-4) — a stray
  // ?owner=me surviving a view switch must not read as an active filter in
  // the User view, which ignores it entirely (serverFilter above never sends it
  // there either).
  const effectiveFilters = adminView ? filters : { ...filters, scope: "all" as const };
  const activeFilter =
    filters.q !== "" ||
    filters.status !== "all" ||
    filters.workspace !== "all" ||
    effectiveFilters.scope !== "all";
  const nothingHidden = hiddenOlder + hiddenKilled === 0;
  // The true first-run state: this caller's OWN scoped fetch (server-scoped
  // by view/owner, unlike setup/status's has_runs, which is a bare
  // deployment-wide existence check — internal/api/setup.go's own doc — and
  // so is wrong for a member, or an admin's User view, on a deployment that
  // has OTHER people's history) found nothing, under the DEFAULT filters,
  // with nothing hidden by the window either. Only reachable with default
  // filters, so a deliberate filter that matches nothing still reads as
  // "no match", never as first-run.
  const trueEmpty =
    status === "ready" && runsList.length === 0 && nothingHidden && runsFiltersAreDefault(effectiveFilters);
  // the full-page skeleton is for the FIRST load only. A later
  // "loading" (a filter/search change reading its new key) is a refetch —
  // the filter bar (and its focused input) stays mounted; `refetching` below
  // swaps in a rows-only skeleton under it instead.
  const firstLoad = status === "loading" && !loadedOnce;
  const refetching = status === "loading" && loadedOnce;
  const noMatch = status === "ready" && !trueEmpty && shownRuns.length === 0 && (nothingHidden || activeFilter || filters.segment !== "all");
  // A segment's own empty state (Services is the approved one): none of that shape, and no other filter or hidden
  // run to blame.
  // The hidden counts cover every segment unless the server read this one alone (Services), so only then are they shown.
  const agedNoteCounts = filters.segment === "all" || !!serviceRuns;
  // A first page that was cut short cannot say the segment is empty: the run it wants may be on a later page.
  const segmentEmpty = noMatch && filters.segment !== "all" && !activeFilter && nothingHidden && !truncated ? SEGMENT_EMPTY[filters.segment] : undefined;
  const segmentPartial = noMatch && filters.segment !== "all" && truncated;
  const quiet =
    status === "ready" && !trueEmpty && !noMatch && isTopQuiet(sections) && runsFiltersAreDefault(effectiveFilters);

  // N counts every run the
  // caller owns, BEFORE filters and ageing (home-runs-1197-packet.html:672,
  // S.RUNS_DESC_USER(sc.length)) — not just the rows this fetch happens to
  // show. Under the default filters the two hidden counts (the ageing
  // window, killed-exclusion) are exactly the gap between the shown rows and
  // the true total, so adding them back in matches the mock's own worked
  // example (13 shown + 4 older + 1 killed = "Your runs · 18").
  const description = adminView
    ? "Every run, live — each confined behind its own barrier."
    : // No number until an unfiltered read has given one: a filtered count is not the total.
      `Your runs${ownedShown ? ` · ${ownedShown.n}${ownedShown.more ? "+" : ""}` : ""}`;

  const clearFilters = () => setFilters(DEFAULT_RUNS_FILTERS);

  return (
    <WorkspaceNamesContext.Provider value={workspaceNames}>
    <PageContainer width="list">
      <PageHeader title="Runs" description={description} actions={<SchedulesLink admin={adminView} />} />

      {adminView && <AdminOlderLimitsCard />}
      {adminView && <FleetCapacityCard />}

      {!adminView && <RunsComposer />}

      {status === "error" ? (
        <div className="mt-4 overflow-hidden rounded-xl border border-border bg-card">
          <ErrorState message={loadMessage} onRetry={retry} />
          {/* Retry resends the same filters, and one of them may be what was refused. */}
          {!runsFiltersAreDefault(effectiveFilters) && (
            <div className="flex justify-center pb-6">
              <Button variant="outline" onClick={clearFilters}>
                Clear filters
              </Button>
            </div>
          )}
        </div>
      ) : firstLoad ? (
        <RunsLoadingSkeleton />
      ) : trueEmpty ? (
        adminView ? (
          <div className="mt-4 overflow-hidden rounded-xl border border-border bg-card">
            <EmptyState icon={Hexagon} title="No runs yet" />
          </div>
        ) : role !== "admin" ? (
          <RunsMemberEmpty />
        ) : (
          <RunsFirstRun
            readiness={readiness}
            statusUnknown={!!setupStatus?.unreachable}
            confinementClasses={confinementClasses}
            secretNames={setupStatus?.secrets.present ?? []}
            onNewRun={() => navigate("/runs/new")}
          />
        )
      ) : (
        <>
          <RunsSegmentBar value={filters.segment} counts={counts} atLeast={countsAtLeast} onChange={(segment) => setFilters({ ...filters, segment })} />
          <RunsFilterBar
            filters={filters}
            workspaces={workspaceOptions}
            adminView={adminView}
            currentSearch={searchParams.toString()}
            savedViews={savedViews}
            runCount={shownRuns.length}
            runsTruncated={truncated}
            onChange={setFilters}
            onSelectView={(search) =>
              setSearchParams(applySavedViewOwner(search, adminView, filters.scope), { replace: true })
            }
            onSaveView={(name) => {
              setSavedViews([...BUILTIN_RUNS_VIEWS, ...saveRunsView(viewsOwner, name, searchParams.toString())]);
              toast(runsViewSaved(name));
            }}
          />

          {refetching ? (
            <RunsLoadingSkeleton />
          ) : segmentEmpty ? (
            <div className="mt-4 overflow-hidden rounded-xl border border-border bg-card">
              <EmptyState icon={HeartPulse} title={segmentEmpty} />
            </div>
          ) : segmentPartial ? (
            <div className="mt-4 overflow-hidden rounded-xl border border-border bg-card">
              <EmptyState
                icon={HeartPulse}
                title={runsSegmentPartialTitle(LIST_LIMIT)}
                description={runsTruncatedNote(LIST_LIMIT)}
              />
            </div>
          ) : noMatch ? (
            <div className="mt-4 overflow-hidden rounded-xl border border-border bg-card">
              <EmptyState
                icon={FilterX}
                title="No runs match these filters"
                description={RUNS_NO_MATCH_BODY}
                action={
                  <Button variant="outline" onClick={clearFilters}>
                    Clear filters
                  </Button>
                }
              />
              {agedNoteCounts && (
                <div className="px-4 pb-4 text-center">
                  <RunsAgedNote
                    older={hiddenOlder}
                    killed={hiddenKilled}
                    endedWithin={filters.endedWithin}
                    onShow30={() => setFilters({ ...filters, endedWithin: "30d" })}
                    onIncludeKilled={() => setFilters({ ...filters, includeKilled: true })}
                  />
                </div>
              )}
            </div>
          ) : (
            <div className="mt-4 space-y-5">
              {quiet && <p className="rounded-xl border border-dashed border-border-strong px-3.5 py-2.5 text-sm text-muted-foreground">{RUNS_QUIET}</p>}

              <RunsSection title={adminView ? RUNS_SECTION.NEEDS_ADMIN : RUNS_SECTION.NEEDS} runs={sections.decide} />
              {/* H-3: owners' sign-ins and lost runs. The User view has them too, for the runs of service
                  identities the viewer sponsors. No row here carries an action. */}
              <RunsSection title={RUNS_SECTION.OWNER} runs={sections.waitingOwner} />
              {filters.group === "sections" ? (
                <>
                  <RunsSection title={RUNS_SECTION.RUNNING} runs={sections.running} />
                  <RunsSection title={RUNS_SECTION.ENDED_TODAY} runs={sections.endedToday} />
                  <RunsCollapsibleSection
                    title={RUNS_SECTION.EARLIER}
                    runs={sections.earlier}
                    open={earlierOpen}
                    onToggle={() => setEarlierOpen((o) => !o)}
                  />
                  {sections.older.map((bucket) => (
                    <RunsSection key={bucket.label} title={bucket.label} runs={bucket.runs} />
                  ))}
                </>
              ) : (
                // H-6: Group by Workspace/Title replaces the time sections
                // with one section per group — Needs you / Waiting on the
                // owner above still show their own fixed sections either way.
                groupRunsBy(nonAttentionRuns(shownRuns), filters.group, workspaceNames).map((g) => (
                  <RunsSection key={g.label} title={g.label} runs={g.runs} />
                ))
              )}

              {agedNoteCounts && (
                <RunsAgedNote
                  older={hiddenOlder}
                  killed={hiddenKilled}
                  endedWithin={filters.endedWithin}
                  onShow30={() => setFilters({ ...filters, endedWithin: "30d" })}
                  onIncludeKilled={() => setFilters({ ...filters, includeKilled: true })}
                />
              )}
              {truncated && <p className="text-meta text-muted-foreground">{runsTruncatedNote(LIST_LIMIT)}</p>}
            </div>
          )}
        </>
      )}
    </PageContainer>
    </WorkspaceNamesContext.Provider>
  );
}

function RunsSection({ title, runs }: { title: string; runs: AgentRun[] }) {
  // React's own id, not a slug of `title` — Group by Workspace/Title (H-6)
  // feeds arbitrary, caller-typed labels through here, and two different
  // titles can slugify to the same string (or, for a non-Latin title, to the
  // same empty one), which duplicated this section's own DOM id and left
  // `aria-labelledby` resolving to the WRONG heading.
  const id = React.useId();
  if (runs.length === 0) return null;
  return (
    <section aria-labelledby={id}>
      <div className="mb-2 flex items-center gap-2">
        {/* Axe heading-order: PageHeader's title is the page's
            one h1 — a section heading directly under it must be h2, not h3. */}
        <h2 id={id} className="label-eyebrow">
          {title}
        </h2>
        <span className="rounded-full bg-muted px-1.5 text-meta font-semibold text-muted-foreground">
          {runs.length}
        </span>
      </div>
      <RunRowList runs={runs} />
    </section>
  );
}

function RunsCollapsibleSection({
  title,
  runs,
  open,
  onToggle,
}: {
  title: string;
  runs: AgentRun[];
  open: boolean;
  onToggle: () => void;
}) {
  const id = React.useId();
  if (runs.length === 0) return null;
  return (
    <section aria-labelledby={id}>
      <button
        type="button"
        id={id}
        aria-expanded={open}
        onClick={onToggle}
        className="mb-2 flex items-center gap-2 label-eyebrow"
      >
        {/* The mock's own caret (home-runs-1197-packet.html:585), rotated
            open. */}
        <span
          aria-hidden="true"
          className={cn("text-[10px] transition-transform", open && "rotate-90")}
        >
          ▶
        </span>
        {title}
        <span className="rounded-full bg-muted px-1.5 text-meta font-semibold text-muted-foreground">
          {runs.length}
        </span>
      </button>
      {open && <RunRowList runs={runs} />}
    </section>
  );
}

function RunsAgedNote({
  older,
  killed,
  endedWithin,
  onShow30,
  onIncludeKilled,
}: {
  older: number;
  killed: number;
  endedWithin: string;
  onShow30: () => void;
  onIncludeKilled: () => void;
}) {
  if (older + killed === 0) return null;
  const windowLabel = RUNS_AGED_WINDOW_LABEL[endedWithin] ?? endedWithin;
  return (
    <p className="text-meta text-muted-foreground">
      {runsAgedNote(older, killed, windowLabel)}{" "}
      {older > 0 && endedWithin !== "30d" && endedWithin !== "all" && (
        <button type="button" onClick={onShow30} className="text-info underline underline-offset-4">
          {RUNS_SHOW_30}
        </button>
      )}
      {older > 0 && killed > 0 && endedWithin !== "30d" && endedWithin !== "all" && " · "}
      {killed > 0 && (
        <button type="button" onClick={onIncludeKilled} className="text-info underline underline-offset-4">
          {RUNS_INCLUDE_KILLED}
        </button>
      )}
    </p>
  );
}

// design.md §2.1: "skeleton: 2 section bars and 5 rows, aria-busy".
function RunsLoadingSkeleton() {
  return (
    <div aria-busy="true" aria-label="Loading runs" className="mt-4 space-y-5">
      {[2, 3].map((rowCount, i) => (
        <div key={i}>
          <div className="mb-2 h-3 w-24 animate-pulse rounded bg-muted" />
          <div className="overflow-hidden rounded-xl border border-border bg-card">
            {Array.from({ length: rowCount }).map((_, r) => (
              <div key={r} className="flex items-center gap-3 border-t border-border px-3 py-3 first:border-t-0">
                <div className="size-3.5 shrink-0 animate-pulse rounded-full bg-muted" />
                <div className="h-3.5 flex-1 animate-pulse rounded bg-muted" />
                <div className="h-3.5 w-16 animate-pulse rounded bg-muted" />
              </div>
            ))}
          </div>
        </div>
      ))}
    </div>
  );
}
