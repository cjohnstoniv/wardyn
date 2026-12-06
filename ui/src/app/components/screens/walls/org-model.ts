/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's organisation model: every rule that decides what the org stop shows, in one pure file. It turns
// a topology read into a city of buildings (a machine each), floors (a pool on that machine) and rooms (one run each),
// with the org wall's gates, the roads' gates, the queues and the inspector's words. canvas/layout/citadel.ts places
// what this decides; the canvas and the HUD draw it and decide nothing.
//
// The run scene's two rules hold here too: `danger` is only refused traffic and `warning` only held traffic, and the
// unit projection carries neither. The unit projection also reads no security-only field: no runner, pool, device,
// gate or restriction list, and no run's owner_kind, attention, restriction_ids or egress.

import type { WallsAnyCounters, WallsElsewhere, WallsFrame, WallsGate, WallsRunItem, WallsTopology, WallsUnitCounters } from "../../../lib/api/walls-view";
import type { RunnerView } from "../../../lib/types/runners";
import { isTerminalRunState, type ConfinementClass, type RunState } from "../../../lib/types/runs";
import { relativeTime } from "../../../lib/format";
import { runStateLabel } from "../../wardyn/primitives";
import { shortRunId } from "../../wardyn/run-ref";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { CITADEL, type CitadelInput } from "./canvas/layout/citadel";
import { counterRows, ORG_EXIT_ID, plinthVm, runDoor, runShape, safeLabel, type CounterRow, type RunScene, type Tone } from "./walls-model";

/** How runs group into buildings. A pool-first grouping is a later value here, decided in groupOf only. */
export type OrgGrouping = "machine";
export type OrgProjection = "security" | "unit";
export type BuildingForm = "tower" | "campus" | "house" | "unlisted" | "machine";

/** The control plane's own executor: the building of every run with no runner. */
export const HOME_KEY = "home";
export const ORG_NODE_ID = "org";
export const KEEP_NODE_ID = "keep";
export const UNPLACED_QUEUE_ID = "queue:unplaced";
/** The gate id of the corporate proxies past MAX_UPSTREAM_GATES, folded into one gate. */
export const MORE_GATE_ID = "more";
/** A building's gate when its route is not served: a road that ends inside the wall. */
export const UNREPORTED_GATE = "unreported";
export const MAX_UPSTREAM_GATES = 7;
/** The most marks one beat makes per tone. */
export const MAX_MARKS = 64;

const DIRECT_GATE_ID = "direct";
const SITE_GATE_ID = "upstream-site";
const RUNNER_GATE_PREFIX = "upstream-runner-";
const NO_POOL = "pool:none";
const MAX_HOSTS = 10;
const MAX_SEARCH = 20;
const MAX_SPAN_NAMES = 5;
const BUSIEST_HOSTS = 3;
const SHORT_ID = 8;

export interface OrgTicks {
  refused: number;
  held: number;
}

export interface OrgRoom {
  nodeId: string;
  runId: string;
  unitId?: string;
  state: { value: RunState; text: string; tone: Tone };
  live: boolean;
  shape: RunScene["run"]["shape"];
  plinth: RunScene["run"]["plinth"];
  door: RunScene["run"]["door"];
  tone: Tone;
  label: string;
  idn: boolean;
  /** The 15-minute base counts; a tick shows for a count above 0, in tickTone's tone. */
  ticks: OrgTicks;
  createdAt: string;
  createdBy: string;
  confinement: ConfinementClass;
  /** The run's 15-minute base counters, for the inspector. */
  counters: CounterRow[];
}

export interface OrgFloor {
  nodeId: string;
  key: string;
  poolId: string | null;
  label: string;
  idn: boolean;
  rooms: OrgRoom[];
  /** The oldest rooms past CITADEL.FOLD_K, as one chip. `unitIds` and `people` are the folded runs' unit ids and
   *  creators (as a room shows them), kept for unit: and person: search. */
  folded: { nodeId: string; count: number; live: number; running: number; refused: number; held: number; unitIds: string[]; people: string[] } | null;
  queued: number;
  /** The pool's runner count: the security projection's listed pools only, else null. */
  runners: number | null;
}

export interface OrgBuilding {
  nodeId: string;
  key: string;
  form: BuildingForm;
  label: string;
  idn: boolean;
  lamp: { tone: Tone; word: string } | null;
  runnerIds: string[];
  floors: OrgFloor[];
  gates: string[];
  /** The summed base `allowed` of the building's runs, folded ones included. */
  weight: number;
}

export interface OrgGate {
  nodeId: string;
  id: string;
  label: string;
  addr?: string;
  caTrusted?: boolean;
}

export interface OrgModel {
  projection: OrgProjection;
  buildings: OrgBuilding[];
  unplacedQueue: number;
  gates: OrgGate[];
  idle: { machines: { id: string; label: string }[]; devices: number } | null;
  counters: CounterRow[];
  hosts: { label: string; idn: boolean; port: number; allowed: number }[];
  elsewhere?: WallsElsewhere;
  partial: boolean;
  runIndex: Record<string, { building: string; nodeId: string }>;
  /** units[] names by id, for the inspector and unit: search. */
  units: Record<string, { label: string; idn: boolean }>;
}

export type OrgAction = { kind: "fly"; runId: string } | { kind: "open_run"; runId: string } | { kind: "link"; label: string; href: string } | { kind: "pool"; poolKey: string };

export interface OrgBeat {
  live: Record<string, number | null>;
  marks: { nodeId: string; class: "refused" | "held"; tone: Tone; label: string; at: number }[];
  /** False when this beat puts the 15-minute base out of date (a stale frame); the caller keeps it false until the
   *  next topology read. */
  baseCurrent: boolean;
}

export interface OrgGroupContext {
  projection: OrgProjection;
  grouping: OrgGrouping;
  /** The runners[] ids (security only). */
  runnerIds: ReadonlySet<string>;
}

/** A run's place: `queued` runs stand in a queue, never a room. `building` is null only for a queued run with no
 *  runner, which takes the first building that has its pool's floor. */
export interface OrgGroup {
  queued: boolean;
  building: string | null;
}

// ---- small helpers

const num = (v: unknown): number => (typeof v === "number" && Number.isFinite(v) ? v : 0);
const byKey = (a: string, b: string): number => (a < b ? -1 : a > b ? 1 : 0);
const has = (o: object, k: string): boolean => Object.prototype.hasOwnProperty.call(o, k);
const ZERO: WallsUnitCounters = { allowed: 0, refused: 0, guest: 0, held: 0, fault: 0, fidelity: 0, unclassified: 0 };

/** The layout's building order: home first, then by key. */
const buildingOrder = (a: string, b: string): number => (a === b ? 0 : a === HOME_KEY ? -1 : b === HOME_KEY ? 1 : byKey(a, b));

// The sub-millisecond digits of a serialized instant (the wire carries nanoseconds, Date.parse keeps milliseconds).
// A UTC offset is whole minutes, so these digits do not depend on it.
const subMs = (s: string): number => {
  const m = /\.(\d+)/.exec(s);
  return m ? Number(m[1].padEnd(9, "0").slice(3, 9)) : 0;
};

// Oldest first by created_at at full precision, then by id for equal instants; an unreadable time sorts oldest.
function byCreated(a: WallsRunItem, b: WallsRunItem): number {
  const ta = Date.parse(a.created_at);
  const tb = Date.parse(b.created_at);
  const na = Number.isNaN(ta) ? -Infinity : ta;
  const nb = Number.isNaN(tb) ? -Infinity : tb;
  if (na !== nb) return na < nb ? -1 : 1;
  if (Number.isFinite(na)) {
    const fa = subMs(a.created_at);
    const fb = subMs(b.created_at);
    if (fa !== fb) return fa < fb ? -1 : 1;
  }
  return byKey(a.id, b.id);
}

const floorKeyOf = (poolId: string | undefined): string => (poolId ? `pool:${poolId}` : NO_POOL);
const runnerIdOf = (key: string): string => key.slice(key.indexOf(":") + 1);
const floorNodeId = (building: string, floor: string): string => `floor:${building}/${floor}`;

/** A floor's queue node id. */
export const queueNodeId = (floor: OrgFloor): string => `queue:${floor.nodeId.slice("floor:".length)}`;

/** The tone of a refused or held tick or mark: `danger` and `warning` for the security tier, grey for a unit admin. */
export function tickTone(projection: OrgProjection, cls: "refused" | "held"): Tone {
  if (projection === "unit") return "muted";
  return cls === "refused" ? "danger" : "warning";
}

const FORM_OF: Record<string, BuildingForm> = { home: "tower", runner: "campus", device: "house", unlisted: "unlisted", machine: "machine" };
const formOf = (key: string): BuildingForm => FORM_OF[key === HOME_KEY ? "home" : key.slice(0, key.indexOf(":"))] ?? "machine";

const FORM_WORD: Record<BuildingForm, string> = {
  tower: C.KEY_TOWER_WHAT,
  campus: C.KEY_CAMPUS_WHAT,
  house: C.KEY_HOUSE_WHAT,
  unlisted: C.KEY_UNLISTED_WHAT,
  machine: C.KEY_BUILDING_WHAT_UNIT,
};

// ---- grouping

/** The only place a run's building is decided. */
export function groupOf(item: WallsRunItem, ctx: OrgGroupContext): OrgGroup {
  const queued = item.state === "QUEUED";
  const r = item.runner_id;
  if (!r) return { queued, building: queued ? null : HOME_KEY };
  if (ctx.projection === "unit") return { queued, building: `machine:${r}` };
  if (ctx.runnerIds.has(r)) return { queued, building: `runner:${r}` };
  if (item.owner_kind === "person") return { queued, building: `device:${r}` };
  return { queued, building: `unlisted:${r}` };
}

// ---- gates

function orgGates(topo: WallsTopology, security: boolean): { gates: OrgGate[]; route: (key: string) => string } {
  if (!security) return { gates: [{ nodeId: ORG_EXIT_ID, id: ORG_EXIT_ID, label: V.ORG_EXIT }], route: () => ORG_EXIT_ID };
  const served = topo.gates ?? [];
  const node = (id: string, label: string, g: WallsGate | undefined): OrgGate => {
    const out: OrgGate = { nodeId: `gate:${id}`, id, label };
    if (g?.addr) out.addr = safeLabel(g.addr).text;
    if (g?.ca_trusted !== undefined) out.caTrusted = g.ca_trusted;
    return out;
  };
  // The direct gate is always there (wallsGatesBuild); its served row only adds what it carries.
  const gates = [node(DIRECT_GATE_ID, V.DIRECT, served.find((g) => g.id === DIRECT_GATE_ID))];
  const upstream = served.filter((g) => g.kind === "upstream").sort((a, b) => num(a.ordinal) - num(b.ordinal) || byKey(a.id, b.id));
  const shown = new Map<string, string>();
  upstream.forEach((g, i) => {
    if (i < MAX_UPSTREAM_GATES) {
      gates.push(node(g.id, V.CORPORATE_PROXY(num(g.ordinal)), g));
      shown.set(g.id, g.id);
    } else shown.set(g.id, MORE_GATE_ID);
  });
  if (upstream.length > MAX_UPSTREAM_GATES) gates.push({ nodeId: `gate:${MORE_GATE_ID}`, id: MORE_GATE_ID, label: C.MORE_PROXIES(upstream.length - MAX_UPSTREAM_GATES) });
  const route = (key: string): string =>
    key === HOME_KEY ? (shown.get(SITE_GATE_ID) ?? DIRECT_GATE_ID) : (shown.get(`${RUNNER_GATE_PREFIX}${runnerIdOf(key)}`) ?? UNREPORTED_GATE);
  return { gates, route };
}

// ---- the model

function roomOf(item: WallsRunItem, projection: OrgProjection): OrgRoom {
  const { shape, plinth } = runShape(item);
  const live = !isTerminalRunState(item.state);
  const c = item.counters ?? ZERO;
  const label = safeLabel(shortRunId(item.id));
  const room: OrgRoom = {
    nodeId: `run:${item.id}`,
    runId: item.id,
    state: { value: item.state, text: safeLabel(runStateLabel(item.state) ?? "").text, tone: "muted" },
    live,
    shape,
    plinth,
    door: runDoor(item, projection),
    tone: live ? "foreground" : "muted",
    label: label.text,
    idn: label.idn,
    ticks: { refused: num(c.refused), held: num(c.held) },
    createdAt: item.created_at,
    createdBy: safeLabel(item.created_by).text,
    confinement: item.confinement_class,
    counters: counterRows(projection, c),
  };
  if (item.unit_id) room.unitId = item.unit_id;
  return room;
}

function sumCounters(items: WallsRunItem[]): WallsAnyCounters {
  const sum: Record<string, number> = { ...ZERO };
  for (const item of items) {
    for (const [k, v] of Object.entries(item.counters ?? {})) sum[k] = (sum[k] ?? 0) + num(v);
  }
  return sum as unknown as WallsAnyCounters;
}

interface FloorDraft {
  items: WallsRunItem[];
  queued: number;
}

/** The org stop's model of one topology read. `items` is every page's runs, in any order. */
export function buildOrgModel(topo: WallsTopology, items: WallsRunItem[], projection: OrgProjection, grouping: OrgGrouping): OrgModel {
  const security = projection === "security";
  const runners = new Map<string, RunnerView>((security ? (topo.runners ?? []) : []).map((r) => [r.id, r]));
  const pools = new Map((security ? (topo.pools ?? []) : []).map((p) => [p.id, p]));
  const ctx: OrgGroupContext = { projection, grouping, runnerIds: new Set(runners.keys()) };
  const { gates, route } = orgGates(topo, security);

  // Rooms and runner-bound queues first; then each runnerless queue takes the first building with its floor.
  const drafts = new Map<string, Map<string, FloorDraft>>();
  const draftOf = (building: string, floor: string): FloorDraft => {
    let floors = drafts.get(building);
    if (!floors) drafts.set(building, (floors = new Map()));
    let d = floors.get(floor);
    if (!d) floors.set(floor, (d = { items: [], queued: 0 }));
    return d;
  };
  const runnerless: string[] = [];
  for (const item of items) {
    const g = groupOf(item, ctx);
    const fk = floorKeyOf(item.runner_pool_id);
    if (g.building === null) runnerless.push(fk);
    else if (g.queued) draftOf(g.building, fk).queued++;
    else draftOf(g.building, fk).items.push(item);
  }
  const keys = [...drafts.keys()].sort(buildingOrder);
  let unplacedQueue = 0;
  const firstWith = new Map<string, string | null>();
  for (const fk of runnerless) {
    let home = firstWith.get(fk);
    if (home === undefined) firstWith.set(fk, (home = keys.find((k) => drafts.get(k)!.has(fk)) ?? null));
    if (home !== null) drafts.get(home)!.get(fk)!.queued++;
    else unplacedQueue++;
  }

  // A unit admin's numbers: one per machine, and one per pool across every building.
  const machineRank = new Map(keys.filter((k) => k.startsWith("machine:")).map((k, i) => [k, i + 1]));
  const poolIds = new Set<string>();
  for (const floors of drafts.values()) for (const fk of floors.keys()) if (fk !== NO_POOL) poolIds.add(fk.slice("pool:".length));
  const poolRank = new Map([...poolIds].sort(byKey).map((id, i) => [id, i + 1]));

  const runIndex: OrgModel["runIndex"] = {};
  const buildings = keys.map((key): OrgBuilding => {
    const form = formOf(key);
    const runnerId = key === HOME_KEY ? null : runnerIdOf(key);
    const view = runnerId !== null && form === "campus" ? runners.get(runnerId) : undefined;
    let label: { text: string; idn: boolean } = { text: "", idn: false };
    if (form === "tower") label.text = security ? C.HOME_SECURITY : C.HOME_UNIT;
    else if (form === "campus") label = safeLabel(view?.name ?? "");
    else if (form === "house" || form === "unlisted") {
      const id = safeLabel(runnerId!.slice(0, SHORT_ID));
      label = { text: (form === "house" ? C.DEVICE : C.UNLISTED)(id.text), idn: id.idn };
    }
    else label.text = C.MACHINE(machineRank.get(key) ?? 0);
    const lamp = form === "campus" ? (view?.online ? { tone: "info" as Tone, word: C.ONLINE } : { tone: "muted" as Tone, word: C.OFFLINE }) : null;

    let weight = 0;
    const floorDrafts = drafts.get(key)!;
    const floors = [...floorDrafts.keys()].sort(byKey).map((fk): OrgFloor => {
      const d = floorDrafts.get(fk)!;
      const poolId = fk === NO_POOL ? null : fk.slice("pool:".length);
      const pool = poolId !== null ? pools.get(poolId) : undefined;
      let fl: { text: string; idn: boolean } = { text: C.POOL_NONE, idn: false };
      if (poolId !== null) {
        if (!security) fl = { text: C.POOL_N(poolRank.get(poolId) ?? 0), idn: false };
        else if (pool) fl = safeLabel(pool.name);
        else fl = { text: form === "house" ? C.POOL_PERSONAL : C.POOL_NOT_LISTED, idn: false };
      }
      const nodeId = floorNodeId(key, fk);
      const sorted = d.items.slice().sort(byCreated);
      const cut = Math.max(0, sorted.length - CITADEL.FOLD_K);
      const rooms = sorted.slice(cut).map((it) => roomOf(it, projection));
      const foldedRooms = sorted.slice(0, cut).map((it) => roomOf(it, projection));
      for (const it of sorted) weight += num(it.counters?.allowed);
      for (const r of rooms) runIndex[r.runId] = { building: key, nodeId: r.nodeId };
      let folded: OrgFloor["folded"] = null;
      if (foldedRooms.length) {
        const chip = `chip:${key}/${fk}`;
        const unitIds = new Set<string>();
        const people = new Set<string>();
        folded = { nodeId: chip, count: foldedRooms.length, live: 0, running: 0, refused: 0, held: 0, unitIds: [], people: [] };
        for (const r of foldedRooms) {
          if (r.unitId) unitIds.add(r.unitId);
          people.add(r.createdBy);
          folded.live += r.live ? 1 : 0;
          folded.running += r.state.value === "RUNNING" ? 1 : 0;
          folded.refused += r.ticks.refused;
          folded.held += r.ticks.held;
          runIndex[r.runId] = { building: key, nodeId: chip };
        }
        folded.unitIds = [...unitIds];
        folded.people = [...people];
      }
      return { nodeId, key: fk, poolId, label: fl.text, idn: fl.idn, rooms, folded, queued: d.queued, runners: security && pool ? (pool.runner_ids ?? []).length : null };
    });
    return { nodeId: `building:${key}`, key, form, label: label.text, idn: label.idn, lamp, runnerIds: runnerId !== null ? [runnerId] : [], floors, gates: [route(key)], weight };
  });

  let idle: OrgModel["idle"] = null;
  if (security) {
    const machines = [...runners.values()]
      .filter((r) => !drafts.has(`runner:${r.id}`))
      .sort((a, b) => byKey(a.id, b.id))
      .map((r) => ({ id: r.id, label: safeLabel(r.name).text }));
    const houses = keys.filter((k) => k.startsWith("device:")).length;
    idle = { machines, devices: Math.max(0, num(topo.devices?.count) - houses) };
  }

  const units: OrgModel["units"] = {};
  for (const u of topo.units ?? []) {
    const l = safeLabel(u.name);
    units[u.id] = { label: l.text, idn: l.idn };
  }

  const model: OrgModel = {
    projection,
    buildings,
    unplacedQueue,
    gates,
    idle,
    counters: counterRows(projection, sumCounters(items)),
    hosts: (topo.hosts ?? []).slice(0, MAX_HOSTS).map((h) => {
      const l = safeLabel(h.host);
      return { label: l.text, idn: l.idn, port: num(h.port), allowed: num(h.counters?.allowed) };
    }),
    partial: !!topo.partial,
    runIndex,
    units,
  };
  if (!security && topo.elsewhere) model.elsewhere = topo.elsewhere;
  return model;
}

/** The layout's input: the model's keys, in the model's order. */
export function toLayoutInput(model: OrgModel): CitadelInput {
  return {
    keepQueue: model.unplacedQueue > 0,
    buildings: model.buildings.map((b) => ({
      key: b.key,
      home: b.key === HOME_KEY,
      gates: b.gates.slice(),
      floors: b.floors.map((f) => ({ key: f.key, rooms: f.rooms.map((r) => r.nodeId), chip: f.folded !== null, queue: f.queued > 0 })),
    })),
    gates: model.gates.map((g) => g.id),
  };
}

// ---- frames

const MARK_WORD: Record<"refused" | "held", string> = { refused: V.REFUSED, held: V.HELD };

/** One beat of the org stream: each building's live traffic and the refused and held marks. It never changes a
 *  count or a tick. */
export function applyOrgFrame(model: OrgModel, frame: WallsFrame, nowMs: number): OrgBeat {
  const live: OrgBeat["live"] = {};
  if (frame.stale) {
    for (const b of model.buildings) live[b.key] = null;
    return { live, marks: [], baseCurrent: false };
  }
  const sums = new Map<string, number>();
  const marks: OrgBeat["marks"] = [];
  const kept = new Map<Tone, number>();
  // Dropped samples per tone and class: a unit admin's refused and held share one tone, never one count.
  const over = new Map<string, { tone: Tone; cls: "refused" | "held"; n: number; last: string }>();
  for (const entry of frame.runs ?? []) {
    if (!has(model.runIndex, entry.run_id)) continue;
    const at = model.runIndex[entry.run_id];
    sums.set(at.building, (sums.get(at.building) ?? 0) + num(entry.counters?.allowed));
    for (const s of entry.samples ?? []) {
      if (s.class !== "refused" && s.class !== "held") continue;
      const tone = tickTone(model.projection, s.class);
      const n = kept.get(tone) ?? 0;
      if (n >= MAX_MARKS) {
        const k = `${tone}/${s.class}`;
        const o = over.get(k);
        if (o) {
          o.n++;
          o.last = at.nodeId;
        } else over.set(k, { tone, cls: s.class, n: 1, last: at.nodeId });
        continue;
      }
      kept.set(tone, n + 1);
      // The label is the class word only, whatever else the sample carries.
      marks.push({ nodeId: at.nodeId, class: s.class, tone, label: MARK_WORD[s.class], at: nowMs });
    }
  }
  // How many samples each mark stands for. A class's dropped samples go to its newest mark in that tone. A class with
  // dropped samples and no kept mark (a unit admin's one grey tone, full of the other class) takes the place of the
  // other class's oldest mark, as its own newest sample carrying every dropped one; the evicted mark's count moves to
  // its class's newest mark. So neither class hides the other, and the counts still sum to the samples.
  const counts = marks.map(() => 1);
  const newestOf = (tone: Tone, cls: string): number => {
    for (let i = marks.length - 1; i >= 0; i--) if (marks[i].tone === tone && marks[i].class === cls) return i;
    return -1;
  };
  for (const o of over.values()) {
    const i = newestOf(o.tone, o.cls);
    if (i >= 0) {
      counts[i] += o.n;
      continue;
    }
    const other = o.cls === "refused" ? "held" : "refused";
    const j = marks.findIndex((m) => m.tone === o.tone && m.class === other);
    const k = newestOf(o.tone, other);
    if (j < 0 || k === j) continue;
    counts[k] += counts[j];
    marks[j] = { nodeId: o.last, class: o.cls, tone: o.tone, label: MARK_WORD[o.cls], at: nowMs };
    counts[j] = o.n;
  }
  marks.forEach((m, i) => {
    if (counts[i] > 1) marks[i] = { ...m, label: C.MARK_MORE(counts[i], m.label) };
  });
  for (const b of model.buildings) live[b.key] = sums.has(b.key) ? sums.get(b.key)! : frame.overflow ? null : 0;
  return { live, marks, baseCurrent: true };
}

// ---- pools, search, hover and the inspector

export interface PoolSpan {
  buildings: string[];
  live: number;
  /** Only runs in the RUNNING state: a starting or pending run is live but not yet running. */
  running: number;
  ended: number;
  runners: number | null;
}

/** The buildings that hold a pool's floor, in model order, with its room counts. */
export function poolSpan(model: OrgModel, poolKey: string): PoolSpan {
  const span: PoolSpan = { buildings: [], live: 0, running: 0, ended: 0, runners: null };
  for (const b of model.buildings) {
    const f = b.floors.find((x) => x.key === poolKey);
    if (!f) continue;
    span.buildings.push(b.key);
    for (const r of f.rooms) {
      span[r.live ? "live" : "ended"]++;
      if (r.state.value === "RUNNING") span.running++;
    }
    if (f.folded) {
      span.live += f.folded.live;
      span.running += f.folded.running;
      span.ended += f.folded.count - f.folded.live;
    }
    if (model.projection === "security" && f.runners !== null) span.runners = f.runners;
  }
  return span;
}

const SEARCH_PREFIXES = ["building", "pool", "run", "runner", "unit", "person"] as const;
type SearchPrefix = (typeof SEARCH_PREFIXES)[number];

/** Node ids matching a search, at most 20, in model order. */
export function searchOrg(model: OrgModel, query: string): string[] {
  const m = /^\s*([a-z]+):(.*)$/i.exec(query);
  const prefix = m && (SEARCH_PREFIXES as readonly string[]).includes(m[1].toLowerCase()) ? (m[1].toLowerCase() as SearchPrefix) : null;
  const q = (prefix ? m![2] : query).trim().toLowerCase();
  if (!q) return [];
  const out: string[] = [];
  const add = (id: string): void => {
    if (out.length < MAX_SEARCH && !out.includes(id)) out.push(id);
  };
  const label = (s: string): boolean => s.toLowerCase().includes(q);
  const runHit = (id: string): boolean => id.toLowerCase().startsWith(q);
  // A folded run is found on its chip: by run id, and by the unit and creator its chip keeps.
  const chipRuns = new Map<string, string[]>();
  if (prefix === null || prefix === "run") {
    for (const [runId, at] of Object.entries(model.runIndex)) {
      if (!at.nodeId.startsWith("chip:")) continue;
      let list = chipRuns.get(at.nodeId);
      if (!list) chipRuns.set(at.nodeId, (list = []));
      list.push(runId);
    }
  }

  if (prefix === "runner" && model.projection !== "security") return [];
  for (const b of model.buildings) {
    if ((prefix === null || prefix === "building") && label(b.label)) add(b.nodeId);
    if (prefix === "runner" && (b.runnerIds.some(runHit) || (b.form === "campus" && b.label.toLowerCase().startsWith(q)))) add(b.nodeId);
    for (const f of b.floors) {
      if ((prefix === null || prefix === "pool") && label(f.label)) add(f.nodeId);
      for (const r of f.rooms) {
        if ((prefix === null || prefix === "run") && runHit(r.runId)) add(r.nodeId);
        if (prefix === "unit" && r.unitId && has(model.units, r.unitId) && label(model.units[r.unitId].label)) add(r.nodeId);
        if (prefix === "person" && label(r.createdBy)) add(r.nodeId);
      }
      if (f.folded) {
        const c = f.folded;
        if ((prefix === null || prefix === "run") && (chipRuns.get(c.nodeId) ?? []).some(runHit)) add(c.nodeId);
        if (prefix === "unit" && c.unitIds.some((u) => has(model.units, u) && label(model.units[u].label))) add(c.nodeId);
        if (prefix === "person" && c.people.some(label)) add(c.nodeId);
      }
    }
  }
  return out;
}

type Found =
  | { kind: "org" }
  | { kind: "keep" }
  | { kind: "gate"; gate: OrgGate }
  | { kind: "building"; b: OrgBuilding }
  | { kind: "floor"; b: OrgBuilding; f: OrgFloor }
  | { kind: "room"; b: OrgBuilding; f: OrgFloor; r: OrgRoom }
  | { kind: "chip"; b: OrgBuilding; f: OrgFloor }
  | { kind: "queue"; b: OrgBuilding | null; f: OrgFloor | null; n: number }
  | { kind: "road"; gate: string; b: OrgBuilding | null };

function find(model: OrgModel, nodeId: string): Found | null {
  if (nodeId === ORG_NODE_ID) return { kind: "org" };
  if (nodeId === KEEP_NODE_ID) return { kind: "keep" };
  if (nodeId === UNPLACED_QUEUE_ID) return model.unplacedQueue > 0 ? { kind: "queue", b: null, f: null, n: model.unplacedQueue } : null;
  const gate = model.gates.find((g) => g.nodeId === nodeId);
  if (gate) return { kind: "gate", gate };
  const road = /^(spur|trunk):(.+):([^:]+)$/.exec(nodeId);
  if (road) return { kind: "road", gate: road[3], b: road[1] === "spur" ? (model.buildings.find((b) => b.key === road[2]) ?? null) : null };
  for (const b of model.buildings) {
    if (b.nodeId === nodeId) return { kind: "building", b };
    for (const f of b.floors) {
      if (f.nodeId === nodeId) return { kind: "floor", b, f };
      if (f.folded?.nodeId === nodeId) return { kind: "chip", b, f };
      if (f.queued > 0 && queueNodeId(f) === nodeId) return { kind: "queue", b, f, n: f.queued };
      const r = f.rooms.find((x) => x.nodeId === nodeId);
      if (r) return { kind: "room", b, f, r };
    }
  }
  return null;
}

function gateText(model: OrgModel, id: string): string {
  if (id === UNREPORTED_GATE) return C.ROUTE_NOT_REPORTED;
  return model.gates.find((g) => g.id === id)?.label ?? C.ROUTE_NOT_REPORTED;
}

/** The hover line: "This is <kind>: <name>". Empty for a node the model does not hold. */
export function describeNode(model: OrgModel, nodeId: string): string {
  const n = find(model, nodeId);
  if (!n) return "";
  switch (n.kind) {
    case "org":
      return "";
    case "keep":
      return C.DESCRIBE(C.KIND_KEEP, C.KEEP_NAME);
    case "gate":
      return n.gate.id === ORG_EXIT_ID ? C.DESCRIBE(C.KIND_ORG_EXIT, n.gate.label) : C.DESCRIBE(C.KIND_GATE, n.gate.label);
    case "building":
      return C.DESCRIBE(C.KIND_BUILDING, n.b.label);
    case "floor":
      return C.DESCRIBE(C.KIND_FLOOR, n.f.label);
    case "room":
      return C.DESCRIBE(C.KIND_ROOM, n.r.label);
    case "chip":
      return C.DESCRIBE(C.KIND_CHIP, C.FOLDED(n.f.folded!.count));
    case "queue":
      return C.DESCRIBE(C.KIND_QUEUE, n.f ? `${C.QUEUE(n.n)} · ${C.QUEUE_WAITING(n.f.label)}` : C.QUEUE_UNPLACED(n.n));
    case "road":
      return C.DESCRIBE(C.KIND_ROAD, gateText(model, n.gate));
  }
}

const countsText = (rows: CounterRow[]): string => rows.map((r) => `${r.label} ${r.value}`).join(" · ");

function buildingRuns(b: OrgBuilding): { live: number; ended: number } {
  let live = 0;
  let ended = 0;
  for (const f of b.floors) {
    for (const r of f.rooms) {
      if (r.live) live++;
      else ended++;
    }
    if (f.folded) {
      live += f.folded.live;
      ended += f.folded.count - f.folded.live;
    }
  }
  return { live, ended };
}

export interface OrgInspect {
  what: string;
  facts: { label: string; value: string }[];
  actions: OrgAction[];
}

/** The inspector: what this is, its state, and what this viewer can do here. An empty `actions` reads as
 *  WALLS_CITADEL.NOTHING_TO_DO. */
export function inspectNode(model: OrgModel, nodeId: string): OrgInspect {
  const security = model.projection === "security";
  const n = find(model, nodeId);
  const audit: OrgAction = { kind: "link", label: C.VIEW_AUDIT, href: "/admin/audit" };
  if (!n) return { what: "", facts: [], actions: [] };
  switch (n.kind) {
    case "org": {
      let live = 0;
      for (const b of model.buildings) live += buildingRuns(b).live;
      const facts: OrgInspect["facts"] = [
        { label: C.F_BUILDINGS, value: String(model.buildings.length) },
        { label: C.F_RUNS, value: C.F_RUNS_LIVE(live) },
      ];
      if (security && model.idle) {
        facts.push({ label: C.F_IDLE_MACHINES, value: String(model.idle.machines.length) }, { label: C.F_IDLE_DEVICES, value: String(model.idle.devices) });
      }
      const hosts = model.hosts.slice(0, BUSIEST_HOSTS).map((h) => h.label);
      facts.push({ label: C.F_HOSTS, value: hosts.length ? hosts.join(" · ") : V.NO_VALUE });
      return { what: security ? C.WHAT_ORG : C.WHAT_ORG_UNIT, facts, actions: [audit] };
    }
    case "keep":
      return {
        what: C.WHAT_KEEP,
        facts: [
          { label: C.F_HOLDS, value: C.KEEP_NAME },
          { label: C.F_TRAFFIC, value: C.F_NO_TRAFFIC },
        ],
        actions: [audit],
      };
    case "gate": {
      const exit = n.gate.id === ORG_EXIT_ID;
      const facts: OrgInspect["facts"] = [{ label: C.F_ROUTE, value: exit ? C.F_ROUTE_UNIT : C.F_ROUTE_OUT(n.gate.label) }];
      if (n.gate.addr) facts.push({ label: C.F_ADDR, value: n.gate.addr });
      if (n.gate.caTrusted) facts.push({ label: C.F_CA, value: V.CA_TRUSTED });
      const roads = model.buildings.filter((b) => b.gates.includes(n.gate.id)).map((b) => C.F_USED_BY_ROAD(b.label, b.weight));
      const shownRoads = roads.slice(0, MAX_SPAN_NAMES);
      if (roads.length > MAX_SPAN_NAMES) shownRoads.push(C.MORE_NAMES(roads.length - MAX_SPAN_NAMES));
      facts.push({ label: C.F_USED_BY, value: shownRoads.length ? shownRoads.join(" · ") : C.F_USED_BY_NONE });
      return { what: exit ? C.WHAT_ORG_EXIT : C.WHAT_GATE, facts, actions: [] };
    }
    case "building": {
      const b = n.b;
      const r = buildingRuns(b);
      const facts: OrgInspect["facts"] = [
        { label: C.F_KIND, value: !security && b.form === "tower" ? C.KEY_BUILDING_WHAT_UNIT : FORM_WORD[b.form] },
        { label: C.F_FLOORS, value: String(b.floors.length) },
        { label: C.F_RUNS, value: C.F_RUNS_LIVE(r.live) },
      ];
      if (b.lamp) facts.push({ label: C.F_RUNNER, value: b.lamp.word });
      facts.push({ label: C.F_GATE, value: gateText(model, b.gates[0] ?? UNREPORTED_GATE) });
      const actions: OrgAction[] = security && b.key !== HOME_KEY ? [{ kind: "link", label: C.VIEW_RUNNERS, href: "/admin/runners" }] : [];
      return { what: C.WHAT_BUILDING, facts, actions };
    }
    case "floor": {
      const f = n.f;
      const span = poolSpan(model, f.key);
      const spans = span.buildings.length;
      const shown = span.buildings.slice(0, MAX_SPAN_NAMES).map((k) => model.buildings.find((b) => b.key === k)!.label);
      if (spans > MAX_SPAN_NAMES) shown.push(C.MORE_NAMES(spans - MAX_SPAN_NAMES));
      let queued = 0;
      for (const b of model.buildings) for (const x of b.floors) if (x.key === f.key) queued += x.queued;
      const facts: OrgInspect["facts"] = [
        { label: C.F_POOL, value: f.label },
        { label: C.F_SPANS, value: C.F_SPANS_VALUE(spans, shown.join(" · ")) },
        { label: C.F_RUNS, value: C.F_RUNS_VALUE(span.running, span.ended) },
        { label: C.F_QUEUED, value: C.F_QUEUED_VALUE(queued) },
      ];
      if (security) facts.push({ label: C.F_RUNNERS, value: span.runners === null ? V.NO_VALUE : String(span.runners) });
      const actions: OrgAction[] = [];
      if (security && f.poolId !== null && f.runners !== null) {
        actions.push({ kind: "link", label: C.VIEW_POOL, href: `/admin/runners/pools/${encodeURIComponent(f.poolId)}/edit` });
      }
      actions.push({ kind: "pool", poolKey: f.key });
      return { what: C.WHAT_FLOOR, facts, actions };
    }
    case "room": {
      const r = n.r;
      const unit = r.unitId && has(model.units, r.unitId) ? model.units[r.unitId].label : V.NO_VALUE;
      // A start stamped ahead of this clock reads "just now", never as a time still to come.
      const started = Date.parse(r.createdAt) > Date.now() ? new Date().toISOString() : r.createdAt;
      const actions: OrgAction[] = [{ kind: "fly", runId: r.runId }];
      if (security) actions.push({ kind: "open_run", runId: r.runId });
      return {
        what: C.WHAT_ROOM,
        facts: [
          { label: C.F_STATE, value: r.state.text },
          { label: C.F_CONFINEMENT, value: C.F_CONFINEMENT_VALUE(safeLabel(r.confinement).text, V.SHAPE[r.shape], plinthVm(r.plinth)) },
          { label: C.F_MACHINE, value: n.b.label },
          { label: C.F_POOL, value: n.f.label },
          { label: C.F_UNIT, value: unit },
          { label: C.F_STARTED_BY, value: r.createdBy },
          { label: C.F_STARTED, value: relativeTime(started) },
          { label: C.F_LAST_15, value: countsText(r.counters) },
        ],
        actions,
      };
    }
    case "chip": {
      const k = n.f.folded!;
      return {
        what: C.WHAT_CHIP,
        facts: [
          { label: C.F_EARLIER, value: String(k.count) },
          { label: C.F_LIVE, value: String(k.live) },
          { label: C.F_LAST_15, value: `${V.REFUSED} ${k.refused} · ${V.HELD} ${k.held}` },
        ],
        actions: [],
      };
    }
    case "queue":
      return {
        what: C.WHAT_QUEUE,
        facts: [
          { label: C.F_QUEUED, value: C.F_QUEUED_VALUE(n.n) },
          ...(n.f ? [{ label: C.F_POOL, value: n.f.label }] : []),
          { label: C.F_MACHINE, value: n.b ? n.b.label : C.F_NO_MACHINE },
        ],
        actions: [],
      };
    case "road":
      return {
        what: C.WHAT_ROAD,
        facts: [{ label: C.F_GATE, value: gateText(model, n.gate) }, ...(n.b ? [{ label: C.F_MACHINE, value: n.b.label }] : [])],
        actions: [],
      };
  }
}
