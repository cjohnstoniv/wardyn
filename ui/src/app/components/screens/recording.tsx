/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Link } from "react-router-dom";
import {
  ArrowRight,
  CircleX,
  FilterX,
  Loader2,
  Play,
  RotateCw,
  Search,
  SquareTerminal,
} from "lucide-react";
import type { AgentRun, Recording } from "../../lib/types";
import { runHeadline } from "../../lib/types";
import { recordings as api } from "../../lib/api/recordings";
import { runs as runsApi } from "../../lib/api/runs";
import { useRecordingDisabled } from "../../lib/hooks/use-recording-disabled";
import { absoluteTime, fmtBytes, formatDuration, relativeTime } from "../../lib/format";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../ui/select";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { AgentBadge, Chip, ConfinementChip, RunStateBadge } from "../wardyn/primitives";
import { RUNNER } from "../wardyn/copy/runners";
import { Mono } from "../wardyn/code-block";
import { EmptyState, ErrorState } from "../wardyn/states";
import { runPath, useConsoleMode } from "../wardyn/console-view";
import { RECORDING_DISABLED_DESC, RECORDING_DISABLED_TITLE } from "../wardyn/copy";
import {
  RECORDINGS,
  RECORDINGS_ALL_LOADED,
  RECORDINGS_FILTER_SCOPE,
  RECORDINGS_LOADING,
  RECORDINGS_LOAD_MORE,
  RECORDINGS_MORE_NOTE,
  RECORDINGS_NONE_SEARCHED_TITLE,
  RECORDINGS_NONE_SO_FAR,
  RECORDINGS_PAGE_ERROR_BODY,
  RECORDINGS_PAGE_ERROR_TITLE,
} from "./recording-copy";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { TerminalPlayer } from "../wardyn/terminal-player";

// #159: the server-side page size. `?limit=&offset=` has been supported by
// /runs for a while; nothing here read it until this screen — the client-side
// cap this replaced only re-sliced a window that listRuns() had already
// fetched (and, past LIST_LIMIT, already dropped rows from). 100 keeps the
// first paint cheap; four presses covers a thousand runs.
const PAGE_SIZE = 100;

// R4-F077: has_recording / recording_bytes / recording_duration_sec are
// DERIVED fields on AgentRun (internal/types.AgentRun; ui/lib/types/runs.ts
// mirrors them), projected server-side from RecordingStore.StatAndTail. This
// screen builds its WHOLE library from the one listRuns() call those fields
// ride on — has_recording filters the library, the other two render straight
// onto a card. It used to ask every run individually (api.probeRecording,
// since removed here) because "has a recording" used to be nothing but "does
// GET .../recording/{id} resolve" — answering that meant downloading every
// run's WHOLE cast just to learn yes/no/how-big/how-long (39.8 MB measured
// for 200 runs). A zero recording_duration_sec does NOT mean "no
// recording" (a header-only cast is a real, zero-length one) — has_recording
// is the only signal for that. The interactive-attach composite key
// (`<run-id>~<session-uuid>`) is still outside this projection; those
// recordings surface on Run Detail instead, from that run's own audit trail.
// A cast is fetched (api.getRecording) only once a viewer presses play.
// Only show search/facets once there's enough of a library to make them
// useful — a filter bar over two cards is just noise.
// fixed threshold; make it configurable if it ever matters.
const MIN_CARDS_FOR_FILTERS = 4;

export function RecordingScreen() {
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  const [runs, setRuns] = React.useState<AgentRun[]>([]);
  // Whether the server told us (X-Wardyn-Truncated) that more rows exist past
  // the pages fetched so far. No total ever comes with it (#159) — this is a
  // yes/no, never a count of what's left.
  const [truncated, setTruncated] = React.useState(false);
  const [loadingMore, setLoadingMore] = React.useState(false);
  // A failed LOAD MORE, not a failed first page (that's `status === "error"`,
  // unchanged below) — the rows already on screen stay put and Retry resumes
  // from the same offset, because the failed fetch never touched `runs`.
  const [pageError, setPageError] = React.useState(false);

  const [query, setQuery] = React.useState("");
  const [agentFacet, setAgentFacet] = React.useState("all");
  const [stateFacet, setStateFacet] = React.useState("all");
  const [playing, setPlaying] = React.useState<AgentRun | null>(null);
  // The ONE cast a viewer pressed play on — fetched (never at load time) by
  // the effect below, which also owns the loading/error state for that fetch.
  const [playingRecording, setPlayingRecording] = React.useState<Recording | null>(null);
  const [playError, setPlayError] = React.useState<string | null>(null);

  // Now the shared hook: the same /healthz read the run cockpit and
  // the New Run rail make. See use-recording-disabled.ts.
  const recordingDisabled = useRecordingDisabled() === true;

  // How many raw rows the server has handed back across the pages fetched so far: the next page's offset.
  // Not `runs.length` — the held rows are de-duplicated, so a page of rows already shown would advance
  // nothing, and every later click would ask for that same offset again.
  const consumed = React.useRef(0);
  // Only the newest read applies. A read started by the first load, a Refresh or a page request takes the
  // next number, and an older read that answers later is dropped, so a slow page can never land after a
  // Refresh and advance the offset past rows it never fetched.
  const readGen = React.useRef(0);
  const supersede = React.useCallback(() => ++readGen.current, []);

  const load = React.useCallback(() => {
    const gen = supersede();
    setStatus("loading");
    setPageError(false);
    setLoadingMore(false);
    consumed.current = 0;
    runsApi
      .listRuns({ includeRecordingMeta: true, limit: PAGE_SIZE, offset: 0 })
      .then((got) => {
        if (readGen.current !== gen) return;
        consumed.current = got.runs.length;
        setRuns(got.runs);
        setTruncated(got.truncated);
        setStatus("ready");
      })
      .catch(() => {
        if (readGen.current === gen) setStatus("error");
      });
  }, [supersede]);

  React.useEffect(() => {
    load();
    return () => {
      supersede();
    };
  }, [load, supersede]);

  // #159: fetch the next PAGE_SIZE rows starting where the last page ended.
  // `consumed` is the next offset, advanced by the rows the server returned and
  // left alone when a page fails. A run created since the last page shifts the
  // window, so a row already held is replaced in place; that never moves the
  // offset (ponytail: offset paging; keyset paging if a deleted run's skipped
  // neighbour matters).
  const loadMore = React.useCallback(() => {
    const gen = supersede();
    setLoadingMore(true);
    setPageError(false);
    runsApi
      .listRuns({ includeRecordingMeta: true, limit: PAGE_SIZE, offset: consumed.current })
      .then((got) => {
        if (readGen.current !== gen) return;
        consumed.current += got.runs.length;
        setRuns((prev) => {
          // A row already held is replaced by the fresh one in place: a run that comes back on a later page
          // may carry a recording it did not have before.
          const fresh = new Map(got.runs.map((r) => [r.id, r] as const));
          const held = new Set(prev.map((r) => r.id));
          return [...prev.map((r) => fresh.get(r.id) ?? r), ...got.runs.filter((r) => !held.has(r.id))];
        });
        setTruncated(got.truncated);
      })
      .catch(() => {
        if (readGen.current === gen) setPageError(true);
      })
      .finally(() => {
        if (readGen.current === gen) setLoadingMore(false);
      });
  }, [supersede]);

  // Fetches the cast for `playing` — and ONLY `playing` — whenever it
  // changes. Nothing here runs while the library is just being browsed.
  React.useEffect(() => {
    if (!playing) {
      setPlayingRecording(null);
      setPlayError(null);
      return;
    }
    let cancelled = false;
    setPlayingRecording(null);
    setPlayError(null);
    api
      .getRecording(playing.id)
      .then((rec) => {
        if (cancelled) return;
        if (!rec) {
          setPlayError("This run's recording could not be loaded.");
          return;
        }
        setPlayingRecording(rec);
      })
      .catch(() => {
        if (!cancelled) setPlayError("This run's recording could not be loaded.");
      });
    return () => {
      cancelled = true;
    };
  }, [playing]);

  const library = React.useMemo(() => runs.filter((r) => r.has_recording), [runs]);

  const agentOptions = React.useMemo(
    () => Array.from(new Set(library.map((r) => r.agent))),
    [library],
  );
  const stateOptions = React.useMemo(
    () => Array.from(new Set(library.map((r) => r.state))),
    [library],
  );

  const q = query.trim().toLowerCase();
  const filtered = library
    .filter((r) => {
      if (agentFacet !== "all" && r.agent !== agentFacet) return false;
      if (stateFacet !== "all" && r.state !== stateFacet) return false;
      if (q) {
        const hay = `${r.title ?? ""} ${r.task} ${r.repo} ${r.id} ${r.agent}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    })
    .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime());

  const clearFilters = () => {
    setQuery("");
    setAgentFacet("all");
    setStateFacet("all");
  };
  const filtersActive = query !== "" || agentFacet !== "all" || stateFacet !== "all";
  const showFilters = library.length > MIN_CARDS_FOR_FILTERS || filtersActive;

  // The paged footer, shared by the list and by an empty first page: runs
  // without a recording fill a page too, so "no recordings yet" with
  // truncated set must still offer the next page (#2519). #159: the house
  // pattern for a paged list is a text link matching the Runs board's own
  // "Load N more" (runs.tsx#RunsTable), never a second button convention. No
  // total ever renders; see recording-copy.ts.
  const pager = (
    <div className="mt-4">
      {pageError ? (
        <div className="flex items-start gap-2.5 rounded-xl border border-danger/30 bg-danger-subtle p-3.5">
          <CircleX className="mt-0.5 size-4 shrink-0 text-danger" />
          <div className="min-w-0 flex-1">
            <p className="text-sm font-medium text-foreground">{RECORDINGS_PAGE_ERROR_TITLE}</p>
            <p className="mt-0.5 text-xs text-muted-foreground">
              {RECORDINGS_PAGE_ERROR_BODY(library.length)}
            </p>
          </div>
          <Button variant="outline" size="sm" onClick={loadMore}>
            <RotateCw className="size-3.5" /> Retry
          </Button>
        </div>
      ) : truncated ? (
        <p className="text-center text-xs text-muted-foreground">
          {library.length === 0 ? RECORDINGS_NONE_SO_FAR(runs.length) : RECORDINGS_MORE_NOTE(library.length)}{" "}
          <button
            type="button"
            onClick={loadMore}
            disabled={loadingMore}
            className="font-medium text-info hover:underline disabled:pointer-events-none disabled:opacity-60"
          >
            {loadingMore ? RECORDINGS_LOADING : RECORDINGS_LOAD_MORE(PAGE_SIZE)}
          </button>
        </p>
      ) : (
        <p className="text-center text-xs text-muted-foreground">{RECORDINGS_ALL_LOADED(library.length)}</p>
      )}
    </div>
  );

  return (
    <PageContainer width="list">
      <PageHeader
        title="Recordings"
        description={RECORDINGS.LEDE}
        actions={
          <Button variant="outline" size="sm" onClick={load}>
            <RotateCw className="size-3.5" /> Refresh
          </Button>
        }
      />

      {status === "error" ? (
        <div className="rounded-xl border border-border bg-card">
          <ErrorState message="Couldn't load the list of runs." onRetry={load} />
        </div>
      ) : status === "loading" ? (
        <div className="flex h-[300px] items-center justify-center rounded-xl border border-border bg-card">
          <Loader2 className="size-5 animate-spin text-muted-foreground" />
        </div>
      ) : runs.length === 0 ? (
        <div className="rounded-xl border border-dashed border-border">
          <EmptyState
            icon={SquareTerminal}
            title={recordingDisabled ? RECORDING_DISABLED_TITLE : RECORDINGS.EMPTY_TITLE}
            description={recordingDisabled ? RECORDING_DISABLED_DESC : RECORDINGS.EMPTY_BODY}
            action={
              recordingDisabled ? undefined : (
                <Button asChild size="sm">
                  <Link to="/runs">
                    Go to Runs <ArrowRight className="size-4" />
                  </Link>
                </Button>
              )
            }
          />
        </div>
      ) : library.length === 0 ? (
        <div className="rounded-xl border border-dashed border-border">
          <EmptyState
            icon={SquareTerminal}
            title={
              recordingDisabled
                ? RECORDING_DISABLED_TITLE
                : truncated
                  ? RECORDINGS_NONE_SEARCHED_TITLE(runs.length)
                  : RECORDINGS.NONE_TITLE
            }
            description={
              recordingDisabled
                ? RECORDING_DISABLED_DESC
                : RECORDINGS.NONE_BODY
            }
            action={
              recordingDisabled ? undefined : (
                <Button asChild size="sm">
                  <Link to="/runs">
                    Go to Runs <ArrowRight className="size-4" />
                  </Link>
                </Button>
              )
            }
          />
          {!recordingDisabled && (truncated || pageError) ? <div className="px-4 pb-4">{pager}</div> : null}
        </div>
      ) : (
        <>
          {showFilters && (
            <div className="mb-5 flex flex-wrap items-center gap-2.5">
              <div className="w-full max-w-xs">
                <div className="relative">
                  <Search className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
                  <Input
                    placeholder="Search tasks, repos, run IDs…"
                    aria-label="Search recordings"
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    className="pl-9"
                  />
                </div>
              </div>
              {agentOptions.length > 1 && (
                <Select value={agentFacet} onValueChange={setAgentFacet}>
                  <SelectTrigger className="w-[170px]" aria-label="Filter by agent">
                    <SelectValue placeholder="Agent · All" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">Agent · All</SelectItem>
                    {agentOptions.map((a) => (
                      <SelectItem key={a} value={a}>
                        <AgentBadge agent={a} />
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
              {stateOptions.length > 1 && (
                <Select value={stateFacet} onValueChange={setStateFacet}>
                  <SelectTrigger className="w-[170px]" aria-label="Filter by outcome">
                    <SelectValue placeholder="Outcome · All" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">Outcome · All</SelectItem>
                    {stateOptions.map((s) => (
                      <SelectItem key={s} value={s}>
                        <RunStateBadge state={s} />
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              )}
              <span className="ml-auto text-xs text-muted-foreground">
                Showing {filtered.length} of {library.length} recording{library.length === 1 ? "" : "s"}
                {/* #159: filters only ever ran over the pages fetched so far —
                    an honest caveat only earns its place once there's
                    genuinely more, unfetched, that a filter can't see. */}
                {filtersActive && truncated && <> · {RECORDINGS_FILTER_SCOPE(library.length)}</>}
              </span>
            </div>
          )}

          {filtered.length === 0 ? (
            <div className="rounded-xl border border-dashed border-border">
              <EmptyState
                icon={FilterX}
                title="No recordings match these filters"
                action={
                  <Button variant="outline" size="sm" onClick={clearFilters}>
                    Clear filters
                  </Button>
                }
              />
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2 lg:grid-cols-3">
              {filtered.map((run) => (
                <RecordingCard key={run.id} run={run} onPlay={() => setPlaying(run)} />
              ))}
            </div>
          )}

          {pager}
        </>
      )}

      {playing && (
        <Dialog open onOpenChange={(open) => !open && setPlaying(null)}>
          <DialogContent className="sm:max-w-3xl">
            <DialogHeader>
              <DialogTitle className="truncate pr-6">{runHeadline(playing)}</DialogTitle>
              <DialogDescription className="flex flex-wrap items-center gap-2">
                <AgentBadge agent={playing.agent} />
                <ConfinementChip value={playing.confinement_class} />
                <Mono>{playing.repo}</Mono>
                {/* A runner's own recording: the same words run detail's Evidence row uses. */}
                {playing.evidence_source === "runner_asserted" && <Chip tone="warning">{RUNNER.REPORTED}</Chip>}
              </DialogDescription>
            </DialogHeader>
            {playError ? (
              <ErrorState message={playError} onRetry={() => setPlaying({ ...playing })} />
            ) : playingRecording ? (
              <TerminalPlayer recording={playingRecording} />
            ) : (
              <div className="flex h-[300px] items-center justify-center">
                <Loader2 className="size-5 animate-spin text-muted-foreground" />
              </div>
            )}
          </DialogContent>
        </Dialog>
      )}
    </PageContainer>
  );
}

function RecordingCard({ run, onPlay }: { run: AgentRun; onPlay: () => void }) {
  const view = useConsoleMode();
  const durationSec = run.recording_duration_sec;
  const bytes = run.recording_bytes ?? 0;
  return (
    // ui-auditRec-4: the "Open run" link used to nest INSIDE this role=button
    // card (an ARIA nested-interactive anti-pattern — the stopPropagation on
    // both click and keydown was already papering over the collision that
    // caused). Only the thumbnail+task surface below is the button now; the
    // metadata/link row is a separate, non-clickable footer sibling, so
    // there's exactly one focusable target per subtree and the link needs no
    // propagation guard at all (it's no longer a descendant of the button).
    <div className="flex flex-col overflow-hidden rounded-xl border border-border bg-card transition-colors hover:border-border-strong">
      <div
        role="button"
        tabIndex={0}
        onClick={onPlay}
        onKeyDown={(e) => {
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            onPlay();
          }
        }}
        className="flex cursor-pointer flex-col"
      >
        {/* skipped a fake per-card terminal-output preview (the design
            mock used static demo lines) — rendering real captured ANSI output
            safely at thumbnail size needs its own escaping/parsing pass. This
            shows real signals only (icon + measured duration); add a genuine
            text preview later if it earns its complexity. */}
        <div className="relative flex h-24 items-end border-b border-border bg-surface-2/60 px-4 py-3">
          <SquareTerminal className="absolute left-4 top-3.5 size-5 text-border" aria-hidden />
          <span className="pointer-events-none absolute right-3 top-3 inline-flex size-9 items-center justify-center rounded-full border border-primary/40 bg-primary/15 text-primary">
            <Play className="size-4 translate-x-px" />
          </span>
          {durationSec != null && (
            <span className="absolute bottom-2.5 right-3 rounded-md border border-border bg-background/85 px-1.5 py-0.5 font-mono text-meta text-muted-foreground">
              {formatDuration(Math.round(durationSec) * 1000, "clock")}
            </span>
          )}
        </div>

        <div className="flex flex-1 flex-col gap-2.5 p-3.5 pb-0">
          <div className="flex items-start gap-2.5">
            <div className="min-w-0 flex-1">
              <p className="truncate text-sm font-medium text-foreground" title={run.task || undefined}>
                {runHeadline(run)}
              </p>
              <div className="mt-1 flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
                <AgentBadge agent={run.agent} />
                <span>·</span>
                <span className="truncate font-mono">{run.repo}</span>
              </div>
            </div>
          </div>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-2 border-t border-border p-3.5 pt-2.5">
        <ConfinementChip value={run.confinement_class} />
        <RunStateBadge state={run.state} />
        <Mono>{fmtBytes(bytes)}</Mono>
        <span className="text-xs text-muted-foreground" title={absoluteTime(run.created_at)}>
          {relativeTime(run.created_at)}
        </span>
        <Link
          to={runPath(view, run.id)}
          className="ml-auto text-xs font-medium text-primary hover:underline"
        >
          Open run →
        </Link>
      </div>
    </div>
  );
}
