/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Seeded, pure scale fixtures for the Walls view: the run scene at its path cap, and an org of 5000 runs, 500 hosts and
// 2000 runners paged as the topology route pages it. Nothing here reads a clock or a random source, so a second call
// returns the same bytes. Only types are imported.
import type {
  RunWalls,
  WallsCounters,
  WallsEdge,
  WallsFrame,
  WallsRunItem,
  WallsTopology,
  WallsTopologyPage,
  WallsUnit,
  WallsUnitCounters,
} from "../../../../lib/api/walls-view";
import type { RunnerView } from "../../../../lib/types/runners";

export const SCALE_SEED = 1;

const MAX_PATHS = 500;
const RUNS = 5000;
const RUNS_PER_PAGE = 1000;
const HOSTS = 500;
const RUN_HOST_EDGES = 8;
const RUNNERS = 2000;
const UNITS = 50;
const STRUCK = 256;
const BASE_MS = Date.UTC(2026, 0, 1, 12, 0, 0);
const AT = new Date(BASE_MS).toISOString();
const LAYERS = ["member", "operator", "boundary", "deployment", "unit", "restriction", "personal", "wall_preset", "agent_rules"];

/** A seeded generator in [0, 1). */
export function mulberry32(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const hex = (rng: () => number, n: number): string => {
  let s = "";
  for (let i = 0; i < n; i++) s += Math.floor(rng() * 16).toString(16);
  return s;
};
const uuid = (rng: () => number): string => `${hex(rng, 8)}-${hex(rng, 4)}-4${hex(rng, 3)}-a${hex(rng, 3)}-${hex(rng, 12)}`;
const pick = <T,>(rng: () => number, xs: readonly T[]): T => xs[Math.floor(rng() * xs.length)];

const counters = (rng: () => number): WallsCounters => ({
  allowed: Math.floor(rng() * 900),
  refused: Math.floor(rng() * 40),
  guest: Math.floor(rng() * 5),
  held: Math.floor(rng() * 3),
  fault: Math.floor(rng() * 4),
  fidelity: Math.floor(rng() * 2),
  tool_rule: Math.floor(rng() * 6),
  unclassified: Math.floor(rng() * 8),
  control: Math.floor(rng() * 3),
  config: Math.floor(rng() * 2),
  late: Math.floor(rng() * 2),
});
const unitCounters = (rng: () => number): WallsUnitCounters => ({
  allowed: Math.floor(rng() * 900),
  refused: Math.floor(rng() * 40),
  guest: Math.floor(rng() * 5),
  held: Math.floor(rng() * 3),
  fault: Math.floor(rng() * 4),
  fidelity: Math.floor(rng() * 2),
  unclassified: Math.floor(rng() * 8),
});

/** The security body at the caps: 500 paths over every path kind and exit route, 8 gates, 16 inner nodes, 256 struck
 *  rows, 16 holds and every layer name. */
export function scaleRunWalls(seed = SCALE_SEED): RunWalls {
  const rng = mulberry32(seed);
  const run: WallsRunItem = {
    id: uuid(rng),
    unit_id: uuid(rng),
    state: "RUNNING",
    confinement_class: "CC2",
    placement: "remote",
    created_by: "scale@example.com",
    created_at: AT,
    egress: "allowlist",
  };
  const paths: RunWalls["paths"] = Array.from({ length: MAX_PATHS }, (_, i) => {
    if (i === 0) return { entry: "*", kind: "allow_all" as const };
    if (i <= 24) return { entry: `*.c${i}.scale.example`, kind: "wildcard" as const };
    return { entry: `p${i}.scale.example`, kind: "host" as const };
  });
  const gates: NonNullable<RunWalls["gates"]> = [
    { id: "direct", kind: "direct", ordinal: 0, source: "site" },
    ...Array.from({ length: 7 }, (_, i) => ({ id: `up${i + 1}`, kind: "upstream" as const, ordinal: i + 1, source: i % 2 ? ("runner" as const) : ("site" as const), ca_trusted: i % 3 === 0 })),
  ];
  const inner: NonNullable<RunWalls["inner"]> = Array.from({ length: 16 }, (_, i) => ({
    id: `in${i}`,
    kind: (["internal_host", "redirect", "control_plane", "secret_store"] as const)[i % 4],
    label: `inner ${i}.corp`,
  }));
  const exits: NonNullable<RunWalls["exits"]> = paths.map((p, i) => {
    const r = i % 3;
    const base = { path: p.entry, hairpin: i % 17 === 0, ...(i % 11 === 0 ? { discovered: pick(rng, ["approval", "wildcard", "allow_all"] as const) } : {}) };
    if (r === 0) return { ...base, route: "internal" as const, inner: inner[i % inner.length].id };
    if (r === 1) return { ...base, route: "direct" as const, gate: "direct" };
    return { ...base, route: "upstream" as const, gate: gates[1 + (i % 7)].id };
  });
  return {
    run,
    projection: "security",
    layers: LAYERS.map((layer) => ({ layer, name: `L-${layer}`, knobs: ["allowed_domains"], ...(layer === "restriction" ? { locked: ["allow_all_egress"] } : {}) })),
    paths,
    struck: Array.from({ length: STRUCK }, (_, i) => ({
      entry: `s${i}.struck.example`,
      field: i % 2 ? ("denied_domains" as const) : ("allowed_domains" as const),
      cause: "narrowed",
      ...(i % 5 ? { removed_by: { layer: LAYERS[i % LAYERS.length], name: `L-${LAYERS[i % LAYERS.length]}`, verified: i % 3 !== 0 } } : {}),
    })),
    exits,
    gates,
    inner,
    grants: [
      { id: "g1", kind: "api_key", inside_sandbox: false },
      { id: "g2", kind: "api_key", inside_sandbox: true },
    ],
    holds: Array.from({ length: 16 }, (_, i) => ({ id: `ap${i}`, kind: "egress", requested_at: new Date(BASE_MS - (i + 1) * 60_000).toISOString() })),
    doors: [{ kind: "ui_app", name: "console", port: 8080, inbound: true }],
    counters: counters(rng),
  };
}

const hostName = (i: number): string => `h${i}.scale.example`;

/** Above the wire cap of 8 a run: a vitest stress shape only. */
export function scaleUnitEdges(runId: string, hosts = HOSTS): WallsEdge[] {
  const rng = mulberry32(SCALE_SEED + 7);
  return Array.from({ length: hosts }, (_, i) => ({ run_id: runId, host: hostName(i % HOSTS), port: 443, counters: unitCounters(rng) }));
}

/** An org of 5000 runs across five pages of 1000; `first` is page 1 and `pages` are pages 2 to 5. */
export function scaleTopology(seed = SCALE_SEED): { first: WallsTopology; pages: WallsTopologyPage[] } {
  const rng = mulberry32(seed);
  const units: WallsUnit[] = Array.from({ length: UNITS }, (_, i) => ({
    id: uuid(rng),
    name: i === 0 ? "Org root" : `Unit ${i}`,
    depth: 0,
    egress_mode: "allowlist",
  }));
  for (let i = 1; i < UNITS; i++) {
    const parent = units[Math.floor((i - 1) / 4)];
    units[i] = { ...units[i], parent_id: parent.id, depth: parent.depth + 1 };
  }
  const items: WallsRunItem[] = Array.from({ length: RUNS }, (_, i) => ({
    id: uuid(rng),
    unit_id: units[(i + 7) % UNITS].id,
    state: pick(rng, ["RUNNING", "RUNNING", "STARTING", "COMPLETED", "WAITING_FOR_CONFIRMATION"] as const),
    confinement_class: pick(rng, ["CC1", "CC2", "CC3"] as const),
    placement: "remote",
    created_by: `dev${i % 300}@example.com`,
    created_at: new Date(BASE_MS - (i % 900) * 1000).toISOString(),
    counters: unitCounters(rng),
  }));
  const runEdges = (from: number, to: number): WallsEdge[] => {
    const out: WallsEdge[] = [];
    for (let i = from; i < to; i++) {
      for (let k = 0; k < RUN_HOST_EDGES; k++) out.push({ run_id: items[i].id, host: hostName((i * 7 + k * 61) % HOSTS), port: 443, counters: unitCounters(rng) });
    }
    return out;
  };
  const unitEdges: WallsEdge[] = units.flatMap((u, i) =>
    Array.from({ length: RUN_HOST_EDGES }, (_, k) => ({ unit_id: u.id, host: hostName((i * 9 + k * 61) % HOSTS), port: 443, counters: unitCounters(rng) })),
  );
  const runners: RunnerView[] = Array.from({ length: RUNNERS }, (_, i) => ({
    id: uuid(rng),
    name: `org-runner-${i}`,
    state: "claimed",
    online: i % 9 !== 0,
    key_fingerprint: hex(rng, 16),
    key_fingerprint_abbreviated: false,
    created_at: AT,
    kind: "self_hosted",
    limits: null,
    usage: {
      online: i % 9 !== 0,
      in_use: { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 },
      available: { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 },
      disk_capped: false,
    },
    pools: [],
    owner_kind: "org",
    trust_class: "org_cluster",
  }));
  const cursor = (page: number): string | undefined => (page < RUNS / RUNS_PER_PAGE ? `c${page + 1}` : undefined);
  const withCursor = <T extends object>(o: T, page: number): T => {
    const c = cursor(page);
    return c ? { ...o, next_cursor: c } : o;
  };
  const slice = (page: number) => {
    const from = (page - 1) * RUNS_PER_PAGE;
    return { runs: withCursor({ items: items.slice(from, from + RUNS_PER_PAGE) }, page), run_host: runEdges(from, from + RUNS_PER_PAGE) };
  };
  const p1 = slice(1);
  const first: WallsTopology = {
    as_of: AT,
    scope: "org",
    window_sec: 900,
    units,
    runs: p1.runs,
    hosts: Array.from({ length: HOSTS }, (_, i) => ({ host: hostName(i), port: 443, counters: unitCounters(rng) })),
    edges: withCursor({ unit_host: unitEdges, run_host: p1.run_host }, 1),
    boundary: { mode: "hard_limits" },
    runners,
    sites: [{ id: "site-1", name: "Main site" }],
    gates: [{ id: "site-direct", kind: "direct", ordinal: 0, source: "site" }],
  };
  const pages: WallsTopologyPage[] = [2, 3, 4, 5].map((page) => {
    const s = slice(page);
    return { as_of: AT, scope: "org", window_sec: 900, runs: s.runs, edges: withCursor({ run_host: s.run_host }, page) };
  });
  return { first, pages };
}

/** One beat for up to 500 runs, with a refused, held, fault or unclassified sample each and two hosts a run. */
export function scaleFrame(beat: number, runIds: string[]): WallsFrame {
  const rng = mulberry32(SCALE_SEED + 1000 + beat);
  const classes = ["refused", "held", "fault", "unclassified"] as const;
  return {
    t: new Date(BASE_MS + beat * 1000).toISOString(),
    window_ms: 1000,
    runs: runIds.slice(0, 500).map((run_id, i) => ({
      run_id,
      counters: unitCounters(rng),
      hosts: [0, 1].map((k) => ({ host: hostName((beat * 2 + i * 3 + k) % HOSTS), port: 443, count: 1 + Math.floor(rng() * 9) })),
      samples: [{ id: `b${beat}-r${i}`, class: classes[(beat + i) % classes.length], host: hostName((beat + i) % HOSTS), port: 443 }],
    })),
  };
}

/** The ids the tests read: the security body's run, and run 0 with the root of its unit chain as the admin unit. */
export function scaleIds(seed = SCALE_SEED): { runId: string; unitRunId: string; adminUnitIds: string[] } {
  const { first } = scaleTopology(seed);
  const run0 = first.runs.items[0];
  const byId = new Map(first.units.map((u) => [u.id, u]));
  let root = byId.get(run0.unit_id ?? "");
  while (root?.parent_id) root = byId.get(root.parent_id);
  return { runId: scaleRunWalls(seed).run.id, unitRunId: run0.id, adminUnitIds: root ? [root.id] : [] };
}
