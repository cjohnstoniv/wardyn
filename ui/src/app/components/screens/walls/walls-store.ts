/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's data store: the reads, the run stream and the viewer's display picks, as hooks. It holds no rule
// about what a viewer sees; walls-model.ts holds those. Every read stays inside the walls routes' rate limits
// (internal/api walls_routes.go): one call of a kind at a time, a floor between calls, and a refused read's
// Retry-After before the next one. A unit admin never calls GET /runs/{id}/walls, which records a refusal row for
// every read it refuses; their run comes from the topology page the list already read.

import * as React from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { queryClient } from "../../../lib/query-client";
import { HttpError } from "../../../lib/api/core";
import {
  wallsRateLimited,
  wallsView,
  type RunWalls,
  type WallsAnyCounters,
  type WallsEdge,
  type WallsFrame,
  type WallsRunItem,
  type WallsStreamHandlers,
  type WallsTopology,
  type WallsTopologyPage,
} from "../../../lib/api/walls-view";
import { SCRUB_WINDOW_MIN } from "../../wardyn/copy/walls-polish";
import { useSecurityOperator, useUnitAdminOf } from "../../wardyn/operator-context";
import { applyOrgFrame, buildOrgModel, MAX_MARKS, type OrgBeat, type OrgModel } from "./org-model";
import { applyFrame, buildRunModel, buildUnitRunModel, carryLive, projectionFor, unitRunInScope, withBase, type Impact, type Projection, type RunScene, type Tone } from "./walls-model";

// Every topology key carries the scope it is read under (wallsScope): a response read for another tier or other
// administered units sits under another key, so no list or scene is ever built from it.
export const WALLS_KEYS = {
  summary: (scope: string) => ["walls", "topology", "summary", scope] as const,
  // The unit list and a unit admin's run read this one key, so opening a run reuses the list's page.
  full: (scope: string) => ["walls", "topology", "full", scope] as const,
  run: (id: string) => ["walls", "run", id] as const,
};

/** The administered units as a set: sorted and without repeats, so only a change of the set changes it. */
const adminKeyOf = (ids: readonly string[]): string => [...new Set(ids)].sort().join("\n");

/** The scope a topology read is authorised for: the viewer's tier and the set of units they administer. */
export function wallsScope(securityOperator: boolean, adminUnitIds: readonly string[]): string {
  return `${securityOperator ? "security" : "unit"}|${adminKeyOf(adminUnitIds)}`;
}

export function useWallsScope(): { scope: string; adminKey: string } {
  const security = useSecurityOperator();
  const ids = useUnitAdminOf().map((u) => u.unit_id);
  return { scope: wallsScope(security, ids), adminKey: adminKeyOf(ids) };
}

const STALE_MS = 20_000;
/** The base refresh: every read is redone this often while the screen is open. */
export const WALLS_BASE_MS = 30_000;
/** The run stream reopens after these waits, then after the last one each time, until one opens. */
export const WALLS_REOPEN_MS = [30_000, 60_000, 120_000] as const;
/** A run absent from this many topology pages is not in the snapshot (at most 5000 runs, 1000 a page). */
export const WALLS_MAX_PAGES = 5;
export const IMPACTS_PER_TONE = 64;

// ---- calls: one kind at a time, with floors and Retry-After

type CallKind = "run" | "topology" | "page";

// Module-wide, as the server's limiters are per caller, not per screen. A continuation page has no floor of its own:
// its limiter is 60 a minute, and a run is looked for on at most four of them.
const FLOOR_MS: Record<CallKind, number> = { run: 2_000, topology: 20_000, page: 0 };
const gates: Record<CallKind, { last: number; holdUntil: number; waiting: number }> = {
  run: { last: -Infinity, holdUntil: 0, waiting: 0 },
  topology: { last: -Infinity, holdUntil: 0, waiting: 0 },
  page: { last: -Infinity, holdUntil: 0, waiting: 0 },
};

/** A read the store stopped before it left: the screen stays on what it last showed. */
class WallsStopped extends Error {}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

async function call<T>(kind: CallKind, stopped: () => boolean, read: () => Promise<T>): Promise<T> {
  const g = gates[kind];
  const nextAt = () => Math.max(g.last + FLOOR_MS[kind], g.holdUntil);
  g.waiting++;
  try {
    for (let wait = nextAt() - Date.now(); wait > 0; wait = nextAt() - Date.now()) await sleep(wait);
  } finally {
    g.waiting--;
  }
  if (stopped()) throw new WallsStopped();
  g.last = Date.now();
  try {
    return await read();
  } catch (e) {
    const s = wallsRateLimited(e);
    if (s !== null) {
      g.holdUntil = Date.now() + s * 1000;
      // A refused topology read or continuation page holds the other too: they are one snapshot's reads.
      if (kind !== "run") gates.topology.holdUntil = gates.page.holdUntil = g.holdUntil;
    }
    throw e;
  }
}

const statusOf = (e: unknown): number => (e instanceof HttpError ? e.status : 0);
const reasonOf = (e: unknown): string => (e instanceof HttpError ? e.reason : "");
const SNAPSHOT_GONE = "walls_snapshot_gone";
/** A read that will refuse again until something else changes: the store stops reading until a remount. */
const ends = (e: unknown): boolean => [401, 403, 404].includes(statusOf(e));

// One refetch at a time: a request while a call waits at its gate joins it; one while a call is out runs once after.
function useRefetcher(kind: CallKind, refetch: () => Promise<unknown>, stopped: React.RefObject<boolean>): () => void {
  const busy = React.useRef(false);
  const again = React.useRef(false);
  const latest = React.useRef(refetch);
  latest.current = refetch;
  return React.useCallback(
    function run() {
      if (stopped.current) return;
      if (busy.current) {
        if (gates[kind].waiting === 0) again.current = true;
        return;
      }
      busy.current = true;
      void latest.current().finally(() => {
        busy.current = false;
        if (again.current) {
          again.current = false;
          run();
        }
      });
    },
    [kind, stopped],
  );
}

// ---- state the screen reads

export type WallsStatus = { kind: "loading" } | { kind: "ready" } | { kind: "notFound" } | { kind: "error"; reason: string };
/** The run stream: "reconnecting" while the stream waits to reopen, "unavailable" once it gave up. */
export type WallsLive = "connecting" | "open" | "reconnecting" | "unavailable";

/** One impact waiting to be drawn; `count` folds in the impacts of its tone that did not fit the queue. */
export interface QueuedImpact extends Impact {
  count: number;
}

export interface ImpactQueue {
  push(impacts: readonly Impact[]): void;
  /** Takes every waiting impact, oldest first. */
  drain(): QueuedImpact[];
}

/** At most `cap` impacts wait per tone; one more adds its count to the newest of that tone, so none is lost. */
export function createImpactQueue(cap = IMPACTS_PER_TONE): ImpactQueue {
  const byTone = new Map<Tone, QueuedImpact[]>();
  return {
    push(impacts) {
      for (const i of impacts) {
        const q = byTone.get(i.tone) ?? [];
        byTone.set(i.tone, q);
        if (q.length < cap) q.push({ ...i, count: 1 });
        else q[q.length - 1].count += 1;
      }
    },
    drain() {
      const all = [...byTone.values()].flat().sort((a, b) => a.at - b.at);
      byTone.clear();
      return all;
    },
  };
}

/** The projection this viewer reads; ViewGate has already waited for the role. */
export function useWallsProjection(scope?: "org" | "unit_subtree"): "security" | "unit" {
  return projectionFor(useSecurityOperator(), scope);
}

// ---- the list

export interface WallsListStore {
  projection: "security" | "unit";
  status: WallsStatus;
  topology: WallsTopology | null;
  /** True while the topology shown is from an earlier read and the latest read failed: the numbers are kept, not current. */
  stale: boolean;
}

function useStop(): [stop: { notFound: boolean; reason: string } | null, stoppedRef: React.RefObject<boolean>, setStop: (notFound: boolean, reason: string) => void] {
  const [stop, setStopState] = React.useState<{ notFound: boolean; reason: string } | null>(null);
  const stoppedRef = React.useRef(false);
  const setStop = React.useCallback((notFound: boolean, reason: string) => {
    if (stoppedRef.current) return;
    stoppedRef.current = true;
    setStopState({ notFound, reason });
  }, []);
  return [stop, stoppedRef, setStop];
}

// A snapshot is held by the replica that served page 1, so a page another replica refused is asked again.
const PAGE_ASKS = 6;

async function readPage(from: string, edges: "summary" | "full", stopped: () => boolean): Promise<WallsTopologyPage> {
  for (let ask = 1; ; ask++) {
    try {
      return await call("page", stopped, () => wallsView.topologyPage(from, edges));
    } catch (e) {
      if (ask >= PAGE_ASKS || reasonOf(e) !== SNAPSHOT_GONE) throw e;
    }
  }
}

// The first page and every page after it, as one result: the runs of all pages, and with edges=full their run_host
// edges. It has no next_cursor, and is partial when any page was or when a cursor was left after the last page
// read. A page that fails throws, so the query keeps its last whole result and no half of this one is ever shown.
async function readAllPages(edges: "summary" | "full", stopped: () => boolean): Promise<WallsTopology> {
  const first = await call("topology", stopped, () => wallsView.topology({ edges }));
  let cursor: string | undefined = first.runs.next_cursor;
  if (!cursor) return first;
  const items = [...first.runs.items];
  const runHost = [...(first.edges.run_host ?? [])];
  let partial = !!first.partial;
  for (let page = 2; cursor && page <= WALLS_MAX_PAGES; page++) {
    const p: WallsTopologyPage = await readPage(cursor, edges, stopped);
    partial ||= !!p.partial;
    items.push(...p.runs.items);
    if (edges === "full") runHost.push(...(p.edges.run_host ?? []));
    cursor = p.runs.next_cursor;
  }
  const merged: WallsTopology = { ...first, runs: { items }, edges: edges === "full" ? { ...first.edges, run_host: runHost } : first.edges };
  if (partial || cursor) merged.partial = true;
  return merged;
}

function useTopology(edges: "summary" | "full", scope: string, on: boolean, stopped: boolean, stoppedRef: React.RefObject<boolean>) {
  return useQuery(
    {
      queryKey: edges === "full" ? WALLS_KEYS.full(scope) : WALLS_KEYS.summary(scope),
      queryFn: () => readAllPages(edges, () => stoppedRef.current),
      enabled: on && !stopped,
      staleTime: STALE_MS,
      refetchInterval: stopped ? false : WALLS_BASE_MS,
      refetchOnWindowFocus: false,
    },
    queryClient,
  );
}

/** One read of the topology key, as the list and the organisation stop share it. `error` is the reason of the last
 *  read when it failed, whether or not an earlier read still shows. `stale` is true when an earlier read still shows
 *  and the last one failed for a reason other than a refusal or a stop. An expired snapshot counts: it is read again
 *  at once, and that read can fail the same way. The query clears its error when a read succeeds, so it is false again
 *  from then on. */
function useTopologyRead(): WallsListStore & { error: string | null } {
  const unitKey = useWallsProjection() === "unit";
  const { scope } = useWallsScope();
  const [stop, stoppedRef, setStop] = useStop();
  const q = useTopology(unitKey ? "full" : "summary", scope, true, stop !== null, stoppedRef);
  // A refused read wins over the rows read before it, from the render that first sees it: the query keeps its last
  // data on an error, so the rows are hidden here and the refused snapshot is dropped from the cache.
  const refused = ends(q.error);
  React.useEffect(() => {
    if (!refused) return;
    setStop(false, reasonOf(q.error));
    queryClient.removeQueries({ queryKey: unitKey ? WALLS_KEYS.full(scope) : WALLS_KEYS.summary(scope), exact: true });
  }, [refused, q.error, setStop, unitKey, scope]);
  // A continuation page from a snapshot that expired: read page 1 again, which starts a new snapshot.
  const refetchBase = useRefetcher("topology", () => q.refetch({ cancelRefetch: false }), stoppedRef);
  React.useEffect(() => {
    if (reasonOf(q.error) === SNAPSHOT_GONE) refetchBase();
  }, [q.error, refetchBase]);
  const projection = projectionFor(useSecurityOperator(), q.data?.scope);
  const topology = stop || refused ? null : (q.data ?? null);
  let status: WallsStatus;
  if (stop) status = { kind: "error", reason: stop.reason };
  else if (refused) status = { kind: "error", reason: reasonOf(q.error) };
  else if (topology) status = { kind: "ready" };
  else if (q.error && !(q.error instanceof WallsStopped)) status = { kind: "error", reason: reasonOf(q.error) };
  else status = { kind: "loading" };
  const error = q.error && !(q.error instanceof WallsStopped) ? reasonOf(q.error) : null;
  const stale = topology !== null && error !== null;
  return { projection, status, topology, stale, error };
}

/** /admin/walls: the security tier reads the summary topology, a unit admin the full one their runs open from. */
export function useWallsList(): WallsListStore {
  const { projection, status, topology, stale } = useTopologyRead();
  return { projection, status, topology, stale };
}

// ---- the organisation stop

export interface WallsOrgStore {
  /** The org stop's model of the topology read; null until one is in hand. */
  model: OrgModel | null;
  status: WallsStatus;
  /** The reason of the last read when it failed; null when it did not. */
  error: string | null;
  /** True while the model shown is from an earlier read and the latest read failed. */
  stale: boolean;
}

/** The org stop: the same shared key as the list (`summary` for security, `full` for a unit admin), every page of it. */
export function useWallsOrg(): WallsOrgStore {
  const { projection, status, topology, error, stale } = useTopologyRead();
  const { adminKey } = useWallsScope();
  const adminIds = React.useMemo(() => (adminKey ? adminKey.split("\n") : []), [adminKey]);
  // A unit admin's stop, like the run stop, shows only runs whose unit chain reaches one of the viewer's units.
  const model = React.useMemo(() => {
    if (!topology) return null;
    const items = projection === "unit" ? topology.runs.items.filter((i) => unitRunInScope(i, topology.units, adminIds)) : topology.runs.items;
    return buildOrgModel(topology, items, projection, "machine");
  }, [topology, projection, adminIds]);
  return { model, status, error, stale };
}

// ---- the streams

interface ReopeningStream {
  open(on: WallsStreamHandlers): () => void;
  frame(f: WallsFrame): void;
  /** A notice, a gap, an open after an error and a CLOSED stream each ask for a base read. */
  refetch(): void;
  setLive(live: WallsLive): void;
  /** False once the store stopped: a closed stream is then not reopened. */
  canReopen(): boolean;
}

// Opens a walls stream and keeps it open: a dropped one reopens on its own from the last event id (error(false)); a
// refused one (error(true)) is closed here, refetched once and reopened after the next wait of WALLS_REOPEN_MS. Returns the function that ends it all.
function runReopeningStream(p: ReopeningStream): () => void {
  let alive = true;
  let close: (() => void) | null = null;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let failures = 0;
  let hadError = false;
  // Every open counts against the stream's 12 a minute; the reopen waits keep this well under it.
  const open = () => {
    close = p.open({
      frame: (f) => p.frame(f),
      notice: () => p.refetch(),
      gap: () => p.refetch(),
      open: () => {
        failures = 0;
        p.setLive("open");
        if (hadError) {
          hadError = false;
          p.refetch();
        }
      },
      error: (closed) => {
        hadError = true;
        // The stream is reopening on its own and resends Last-Event-ID.
        if (!closed) {
          p.setLive("reconnecting");
          return;
        }
        p.setLive("unavailable");
        close?.();
        close = null;
        // Once, so a unit admin whose grant went falls to notFound.
        p.refetch();
        if (timer) clearTimeout(timer);
        const wait = WALLS_REOPEN_MS[Math.min(failures, WALLS_REOPEN_MS.length - 1)];
        failures++;
        timer = setTimeout(() => {
          timer = null;
          if (alive && p.canReopen()) open();
        }, wait);
      },
    });
  };
  open();
  return () => {
    alive = false;
    if (timer) clearTimeout(timer);
    close?.();
  };
}

/** The org stream's marks, newest last, with at most MAX_MARKS of each tone: a mark that takes its tone past the cap
 *  drops that tone's oldest. Each mark keeps the label it came with. */
function capMarks(held: OrgBeat["marks"], added: OrgBeat["marks"]): OrgBeat["marks"] {
  const all = held.concat(added);
  const seen = new Map<Tone, number>();
  const keep = new Array<boolean>(all.length).fill(false);
  for (let i = all.length - 1; i >= 0; i--) {
    const n = seen.get(all[i].tone) ?? 0;
    if (n >= MAX_MARKS) continue;
    seen.set(all[i].tone, n + 1);
    keep[i] = true;
  }
  return all.filter((_, i) => keep[i]);
}

/** Stream-driven topology refetches are at most one in this long, per tab; the key's own interval runs as before. */
const ORG_REFETCH_FLOOR_MS = 60_000;
let orgRefetchedAt = -Infinity;

export interface WallsOrgStream {
  /** The stream's state; null while it is disabled. */
  live: WallsLive | null;
  /** Each building's live allowed traffic in the last beat (null: not known), by building key. Never React state. */
  liveRef: React.MutableRefObject<OrgBeat["live"]>;
  /** The marks the stream made and no one has taken, at most MAX_MARKS per tone. */
  marksRef: React.MutableRefObject<OrgBeat["marks"]>;
  /** Called once for each frame that adds a mark; the canvas sets it to its invalidate. */
  onBeatRef: React.MutableRefObject<(() => void) | null>;
  /** False once a stale frame put the 15-minute base out of date, until the next base read. */
  baseCurrent: boolean;
}

/** GET /walls/stream while `enabled`: beats for the org stop's roads and marks. It reads `model` through a ref, so a
 *  new base read never reopens the stream; only `enabled` and the viewer's scope do. */
export function useWallsOrgStream(enabled: boolean, model: OrgModel | null): WallsOrgStream {
  const { scope } = useWallsScope();
  const unitKey = useWallsProjection() === "unit";
  const modelRef = React.useRef(model);
  modelRef.current = model;
  const liveRef = React.useRef<OrgBeat["live"]>({});
  const marksRef = React.useRef<OrgBeat["marks"]>([]);
  const onBeatRef = React.useRef<(() => void) | null>(null);
  const [live, setLive] = React.useState<WallsLive>("connecting");
  const [baseCurrent, setBaseCurrent] = React.useState(true);
  // A base read is a new model: the 15-minute counts are current again.
  React.useEffect(() => {
    setBaseCurrent(true);
  }, [model]);

  // A new scope retires the stream opened for the last one before any frame of the next applies.
  React.useEffect(() => {
    if (!enabled) return;
    liveRef.current = {};
    marksRef.current = [];
    setLive("connecting");
    const key = unitKey ? WALLS_KEYS.full(scope) : WALLS_KEYS.summary(scope);
    let refused = false;
    const refetch = () => {
      const now = Date.now();
      if (now - orgRefetchedAt < ORG_REFETCH_FLOOR_MS) return;
      orgRefetchedAt = now;
      void queryClient.refetchQueries({ queryKey: key, exact: true }, { cancelRefetch: false }).then(() => {
        if (ends(queryClient.getQueryState(key)?.error)) refused = true;
      });
    };
    return runReopeningStream({
      open: (on) => wallsView.openOrgStream(on),
      frame: (f) => {
        const m = modelRef.current;
        if (!m) return;
        const beat = applyOrgFrame(m, f, Date.now());
        liveRef.current = beat.live;
        if (!beat.baseCurrent) setBaseCurrent(false);
        if (beat.marks.length === 0) return;
        marksRef.current = capMarks(marksRef.current, beat.marks);
        onBeatRef.current?.();
      },
      refetch,
      setLive,
      canReopen: () => !refused,
    });
  }, [enabled, scope, unitKey]);

  return { live: enabled ? live : null, liveRef, marksRef, onBeatRef, baseCurrent };
}

// ---- a run

/** The error reason of a run that a snapshot cut at its caps does not list. It is this console's own, not the server's. */
export const RUN_LIST_CUT = "run_list_cut";

export interface WallsRunStore {
  projection: "security" | "unit";
  /** Who the scene is for: the projection, the run and, for a unit admin, the units they administer. The screen
   *  keys the run view on it, so a change mounts a fresh canvas, HUD and inspector. */
  sceneKey: string;
  status: WallsStatus;
  scene: RunScene | null;
  live: WallsLive;
  /** The impacts waiting to be drawn. A consumer drains it; with none the per-tone cap holds. */
  impactsRef: React.RefObject<ImpactQueue>;
}

interface UnitSource {
  item: WallsRunItem;
  units: WallsTopology["units"];
  edges: WallsEdge[];
  partial: boolean;
}

// The pages after the first, until the run is on one: null when it is on none of them.
async function findOnPages(first: WallsTopology, id: string, stopped: () => boolean): Promise<Omit<UnitSource, "units"> | null> {
  let partial = !!first.partial;
  let cursor = first.runs.next_cursor;
  for (let page = 2; cursor && page <= WALLS_MAX_PAGES; page++) {
    const from = cursor;
    const p = await call("page", stopped, () => wallsView.topologyPage(from, "full"));
    partial ||= !!p.partial;
    const item = p.runs.items.find((r) => r.id === id);
    if (item) return { item, edges: p.edges.run_host ?? [], partial };
    cursor = p.runs.next_cursor;
  }
  return null;
}

// A topology item with no counters had no decisions in the window.
const NO_COUNTERS = {} as WallsAnyCounters;

/** One beat of the run stream for one run: the counters of the frame's own entry for it, null when the frame had none.
 *  `stale`: the beat's reads failed, so nothing in it is known. */
export interface RunBeat {
  t: string;
  counters: WallsAnyCounters | null;
  stale: boolean;
  /** When this browser received the frame (Date.now()). The window is counted from it, never from `t`, which is the
   *  server's clock and serves display and order only. */
  rx: number;
}

/** The scrub's reach: a beat received longer ago than this is dropped. */
export const BEAT_WINDOW_MS = SCRUB_WINDOW_MIN * 60_000;

/** The window's worth of one-second beats. */
export const BEAT_RING_MAX = BEAT_WINDOW_MS / 1000;

// The current run's last beats for one projection, oldest first. Outside React state, so a frame renders nothing new
// by itself.
let ring: { runId: string; projection: Projection; beats: RunBeat[] } | null = null;

// Drops the beats received more than BEAT_WINDOW_MS before `now`, in place. Arrival times only grow, so they are a prefix.
function dropOld(beats: RunBeat[], now: number): void {
  const from = now - BEAT_WINDOW_MS;
  let old = 0;
  while (old < beats.length && beats[old].rx < from) old++;
  if (old > 0) beats.splice(0, old);
}

/** The run's last BEAT_RING_MAX beats under the projection, oldest first, or none for any other run or projection. The
 *  array changes as frames arrive. None was received more than BEAT_WINDOW_MS before `now` (the clock by default), so a
 *  read after the stream went quiet drops what has aged out. */
export function beatRing(runId: string, projection: Projection, now: number = Date.now()): readonly RunBeat[] {
  if (ring?.runId !== runId || ring.projection !== projection) return [];
  dropOld(ring.beats, now);
  return ring.beats;
}

/** Adds one frame's beat for the run under the projection. A new run id or projection drops the last beats; a frame
 *  at the last beat's time replaces it; past BEAT_RING_MAX, or received more than BEAT_WINDOW_MS before `now` (the clock
 *  by default), the oldest go. */
export function recordBeat(runId: string, projection: Projection, f: WallsFrame, now: number = Date.now()): void {
  if (ring?.runId !== runId || ring.projection !== projection) ring = { runId, projection, beats: [] };
  const entry = f.stale ? undefined : f.runs.find((r) => r.run_id === runId);
  const beat: RunBeat = { t: f.t, counters: entry?.counters ?? null, stale: !!f.stale, rx: now };
  const beats = ring.beats;
  if (beats.length > 0 && beats[beats.length - 1].t === f.t) beats[beats.length - 1] = beat;
  else beats.push(beat);
  if (beats.length > BEAT_RING_MAX) beats.splice(0, beats.length - BEAT_RING_MAX);
  dropOld(beats, now);
}

/** /admin/walls/runs/:id. The security tier reads GET /runs/{id}/walls; a unit admin reads the run from the
 *  topology key the list shares, never that route. Both follow the run stream for motion. */
export function useWallsRun(id: string): WallsRunStore {
  const { scope: scopeKey, adminKey } = useWallsScope();
  // The scope the list last read, once per mount: it cannot change while this run is open.
  const [scope] = React.useState(() => queryClient.getQueryData<WallsTopology>(WALLS_KEYS.summary(scopeKey))?.scope);
  const projection = useWallsProjection(scope);
  const unit = projection === "unit";
  const [stop, stoppedRef, setStop] = useStop();
  const stopped = stop !== null;

  const runQ = useQuery(
    {
      queryKey: WALLS_KEYS.run(id),
      queryFn: () => call("run", () => stoppedRef.current, () => wallsView.run(id)),
      enabled: !unit && !stopped,
      staleTime: STALE_MS,
      refetchInterval: stopped ? false : WALLS_BASE_MS,
      refetchOnWindowFocus: false,
      // Each base read is a new object, so an unchanged answer still rebuilds the scene and a hold's wait moves on.
      structuralSharing: false,
    },
    queryClient,
  );
  const topoQ = useTopology("full", scopeKey, unit, stopped, stoppedRef);
  const first = unit ? topoQ.data : undefined;
  const onFirst = first?.runs.items.find((r) => r.id === id);
  const findQ = useQuery(
    {
      queryKey: [...WALLS_KEYS.full(scopeKey), "find", id, first?.as_of ?? ""],
      queryFn: () => findOnPages(first!, id, () => stoppedRef.current),
      enabled: !!first && !onFirst && !!first.runs.next_cursor && !stopped,
      staleTime: Infinity,
      placeholderData: keepPreviousData,
      refetchOnWindowFocus: false,
    },
    queryClient,
  );

  const refetchBase = useRefetcher(
    unit ? "topology" : "run",
    // Joins a read already out rather than cancelling it: its call has already counted against the limiter.
    () => (unit ? topoQ.refetch({ cancelRefetch: false }) : runQ.refetch({ cancelRefetch: false })),
    stoppedRef,
  );

  // Not in the snapshot: on none of its pages, or on the first with no page after it.
  const unlisted = !!first && !onFirst && (!first.runs.next_cursor || (findQ.isSuccess && !findQ.isPlaceholderData && findQ.data === null));
  // A snapshot cut at its caps may have left the run out: that is unknown, and the next base read asks again.
  const cut = unlisted && !!first.partial;
  const absent = unlisted && !cut;
  const failed = unit ? (topoQ.error ?? findQ.error) : runQ.error;
  React.useEffect(() => {
    if (absent) setStop(true, "");
    else if (ends(failed)) {
      setStop(statusOf(failed) !== 401, reasonOf(failed));
      // The refused base is dropped from the cache, so no later mount starts from it.
      queryClient.removeQueries({ queryKey: unit ? WALLS_KEYS.full(scopeKey) : WALLS_KEYS.run(id), exact: true });
    }
  }, [absent, failed, setStop, unit, id, scopeKey]);
  // A continuation page from a snapshot that expired, read by the search or by the topology read itself: read page 1
  // again, which starts a new snapshot.
  const gone = reasonOf(findQ.error) === SNAPSHOT_GONE || (unit && reasonOf(topoQ.error) === SNAPSHOT_GONE);
  React.useEffect(() => {
    if (gone) refetchBase();
  }, [gone, findQ.error, topoQ.error, refetchBase]);

  // Each base read rebuilds the scene, keeping the last beat's motion and the paths frames added.
  const source = React.useMemo((): { kind: "run"; body: RunWalls } | ({ kind: "unit" } & UnitSource) | null => {
    if (!unit) return runQ.data ? { kind: "run", body: runQ.data } : null;
    if (!first) return null;
    if (onFirst) return { kind: "unit", item: onFirst, units: first.units, edges: first.edges.run_host ?? [], partial: !!first.partial };
    if (findQ.data && !findQ.isPlaceholderData) return { kind: "unit", units: first.units, ...findQ.data };
    return null;
  }, [unit, runQ.data, first, onFirst, findQ.data, findQ.isPlaceholderData]);
  const adminIds = React.useMemo(() => (adminKey ? adminKey.split("\n") : []), [adminKey]);
  // A unit run whose chain reaches none of this viewer's units is not found, as an absent one is: no scene is built
  // for it, no frame applies, and no stream stays open for it.
  const outside = source?.kind === "unit" && !unitRunInScope(source.item, source.units, adminIds);
  React.useEffect(() => {
    if (outside) setStop(true, "");
  }, [outside, setStop]);

  // The scene belongs to the viewer it was built for. A scene built for another key (the other projection, another
  // run, or another set of administered units) is never returned, from the first render after the change: it waits
  // for a rebuild from a read made under this viewer's scope.
  const sceneKey = unit ? `unit:${id}:${scopeKey}` : `security:${id}`;
  const sceneRef = React.useRef<{ key: string; scene: RunScene } | null>(null);
  const [built, setBuilt] = React.useState<{ key: string; scene: RunScene } | null>(null);
  React.useEffect(() => {
    if (!source || outside) return;
    const rebuilt =
      source.kind === "run"
        ? withBase(buildRunModel(source.body), source.body.counters, !!source.body.partial)
        : withBase(buildUnitRunModel(source.item, source.units, source.edges, adminIds), source.item.counters ?? NO_COUNTERS, source.partial);
    const prev = sceneRef.current?.key === sceneKey ? sceneRef.current.scene : null;
    sceneRef.current = { key: sceneKey, scene: carryLive(prev, rebuilt) };
    setBuilt(sceneRef.current);
  }, [source, outside, adminIds, sceneKey]);

  // ---- the run stream
  const [queue] = React.useState(createImpactQueue);
  const impactsRef = React.useRef(queue);
  // Impacts queued for another key are dropped in the render that sees the change, before anything drains them.
  const queueKey = React.useRef(sceneKey);
  if (queueKey.current !== sceneKey) {
    queueKey.current = sceneKey;
    queue.drain();
  }
  const keyRef = React.useRef(sceneKey);
  keyRef.current = sceneKey;
  const [live, setLive] = React.useState<WallsLive>("connecting");
  const onFrame = React.useRef<(f: WallsFrame) => void>(() => {});
  onFrame.current = (f) => {
    const cur = sceneRef.current;
    if (!cur || cur.key !== keyRef.current || outside) return;
    recordBeat(cur.scene.run.id, cur.scene.projection, f);
    const next = applyFrame(cur.scene, f, Date.now());
    sceneRef.current = { key: cur.key, scene: next.scene };
    setBuilt(sceneRef.current);
    impactsRef.current.push(next.impacts);
  };
  const refetchRef = React.useRef(refetchBase);
  refetchRef.current = refetchBase;
  // A new scene key (another viewer scope) retires the stream opened for the last one and opens a fresh one.
  React.useEffect(() => {
    if (stopped || outside) return;
    return runReopeningStream({
      open: (on) => wallsView.openRunStream(id, on),
      frame: (f) => onFrame.current(f),
      refetch: () => refetchRef.current(),
      setLive,
      canReopen: () => !stoppedRef.current,
    });
  }, [id, stopped, outside, stoppedRef, sceneKey]);

  // Ready only for a scene built for this viewer's key, and never once a refusal or a fresh snapshot without the
  // run is in hand: each of those shows in the render that first sees it, not after an effect.
  const refused = ends(failed);
  const shown = built && built.key === sceneKey && !stop && !refused && !unlisted && !outside ? built.scene : null;
  // A base read that failed for a reason that may pass (429, 5xx, a network error) keeps the scene, but its counts
  // are no longer current until a read succeeds.
  const baseFailed = !!failed && !refused && !(failed instanceof WallsStopped);
  const scene = React.useMemo(() => (shown && baseFailed && shown.baseCurrent ? { ...shown, baseCurrent: false } : shown), [shown, baseFailed]);
  let status: WallsStatus;
  if (stop) status = stop.notFound ? { kind: "notFound" } : { kind: "error", reason: stop.reason };
  else if (refused) status = statusOf(failed) !== 401 ? { kind: "notFound" } : { kind: "error", reason: reasonOf(failed) };
  else if (absent || outside) status = { kind: "notFound" };
  else if (scene) status = { kind: "ready" };
  else if (cut) status = { kind: "error", reason: RUN_LIST_CUT };
  else if (failed && !(failed instanceof WallsStopped)) status = { kind: "error", reason: reasonOf(failed) };
  else status = { kind: "loading" };
  return { projection, sceneKey, status, scene, live, impactsRef };
}

// ---- the viewer's picks

export type WallsQuality = "ultra" | "high" | "low" | "2d";

export interface WallsPrefs {
  reducedMotion: boolean;
  quality: WallsQuality;
  /** The viewer picked the quality: automatic drops stop. */
  manualQuality: boolean;
  setReducedMotion(on: boolean): void;
  /** `by: "auto"` is a drop the frame-rate monitor makes; anything else is the viewer's pick. */
  setQuality(q: WallsQuality, by?: "viewer" | "auto"): void;
}

const prefersReducedMotion = (): boolean =>
  typeof window !== "undefined" && typeof window.matchMedia === "function" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;

export function useWallsPrefs(): WallsPrefs {
  const [reducedMotion, setReducedMotion] = React.useState(prefersReducedMotion);
  const [quality, setQualityState] = React.useState<WallsQuality>("high");
  const [manualQuality, setManual] = React.useState(false);
  const setQuality = React.useCallback((q: WallsQuality, by: "viewer" | "auto" = "viewer") => {
    setQualityState(q);
    if (by === "viewer") setManual(true);
  }, []);
  return { reducedMotion, quality, manualQuality, setReducedMotion, setQuality };
}
