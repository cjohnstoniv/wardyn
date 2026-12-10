/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { relativeTime } from "../../../lib/format";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { type CounterRow, ORG_EXIT_ID, plinthVm, safeLabel } from "./walls-model";
import {
  BUSIEST_HOSTS,
  FORM_WORD,
  has,
  HOME_KEY,
  KEEP_NODE_ID,
  MAX_SEARCH,
  MAX_SPAN_NAMES,
  ORG_NODE_ID,
  type OrgAction,
  type OrgBuilding,
  type OrgFloor,
  type OrgGate,
  type OrgModel,
  type OrgRoom,
  poolSpan,
  queueNodeId,
  UNPLACED_QUEUE_ID,
  UNREPORTED_GATE,
} from "./org-model";

export const SEARCH_PREFIXES = ["building", "pool", "run", "runner", "unit", "person"] as const;
export type SearchPrefix = (typeof SEARCH_PREFIXES)[number];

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

export type Found =
  | { kind: "org" }
  | { kind: "keep" }
  | { kind: "gate"; gate: OrgGate }
  | { kind: "building"; b: OrgBuilding }
  | { kind: "floor"; b: OrgBuilding; f: OrgFloor }
  | { kind: "room"; b: OrgBuilding; f: OrgFloor; r: OrgRoom }
  | { kind: "chip"; b: OrgBuilding; f: OrgFloor }
  | { kind: "queue"; b: OrgBuilding | null; f: OrgFloor | null; n: number }
  | { kind: "road"; gate: string; b: OrgBuilding | null };

export function find(model: OrgModel, nodeId: string): Found | null {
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

export function gateText(model: OrgModel, id: string): string {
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

export const countsText = (rows: CounterRow[]): string => rows.map((r) => `${r.label} ${r.value}`).join(" · ");

export function buildingRuns(b: OrgBuilding): { live: number; ended: number } {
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
