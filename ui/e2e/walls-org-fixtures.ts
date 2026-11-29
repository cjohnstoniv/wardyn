/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Fixtures for the Walls view's organisation stop: one city of runs, read in two topology pages, and the org stream.
// It builds on the run fixtures (walls-fixtures.ts, which this file never edits) and registers its own routes after
// theirs, so these win. Not a test file, so every walls spec may import it.
import type { Page } from "@playwright/test";
import type { RunState } from "../src/app/lib/types/runs";
import type { RunnerView } from "../src/app/lib/types/runners";
import type { WallsAnyCounters, WallsFrame, WallsRunItem, WallsTopology, WallsTopologyPage } from "../src/app/lib/api/walls-view";
import { WALLS_CITADEL as C } from "../src/app/components/wardyn/copy/walls-citadel";
import { WALLS_RUN_ID, WALLS_UNIT, mockWalls } from "./walls-fixtures";

/** The cursor page 1 hands out; the page it opens holds the rest of the runs. */
export const ORG_NEXT_CURSOR = "c2";
/** The topology route's path, for counting its requests. */
export const ORG_TOPOLOGY_PATH = "/api/v1/walls/topology";

const idOf = (prefix: string, n: number): string => `${prefix}${n.toString(16).padStart(8 - prefix.length, "0")}-0000-4000-8000-000000000000`;
const runId = (n: number): string => idOf("b", n);
/** The first eight characters of an id: what a house and a grey block are named by. */
const id8 = (id: string): string => id.slice(0, 8);

/** The runners the security tier lists. East and west hold runs, idle holds none; east has a gate of its own. */
export const ORG_RUNNERS = {
  east: { id: idOf("e", 1), name: "build-farm-east" },
  west: { id: idOf("e", 2), name: "build-farm-west" },
  idle: { id: idOf("e", 3), name: "gpu-lab-idle" },
};
/** Two people's computers and one runner no list names: a house each and a grey block. */
const DEVICES = [idOf("d", 1), idOf("d", 2)];
const UNLISTED = idOf("f", 1);
/** The pool two buildings hold a floor of, and the pool of the 14-run floor. */
export const ORG_POOLS = {
  shared: { id: "pool-shared", name: "shared-gpu-pool" },
  nightly: { id: "pool-nightly", name: "nightly-batch-pool" },
};

/** Every building label of the security city, in the order the table lists them. */
export const ORG_BUILDING_LABELS = [
  C.HOME_SECURITY,
  C.DEVICE(id8(DEVICES[0])),
  C.DEVICE(id8(DEVICES[1])),
  ORG_RUNNERS.east.name,
  ORG_RUNNERS.west.name,
  C.UNLISTED(id8(UNLISTED)),
];
/** The names only the security tier is sent: a unit admin's page must show none of them. */
export const ORG_SECURITY_ONLY_NAMES = [ORG_RUNNERS.east.name, ORG_RUNNERS.west.name, ORG_RUNNERS.idle.name, ORG_POOLS.shared.name, ORG_POOLS.nightly.name];
/** The run the fly-in test flies to: the run scene's own fixture serves it. */
export const ORG_FLY_RUN_ID = WALLS_RUN_ID;

interface RunSpec {
  id: string;
  state?: RunState;
  runner?: string;
  pool?: string;
  owner?: "org" | "person";
  refused?: number;
}

// Home: two runs with no runner. East: three on the shared pool, one waiting for it. West: one on the shared pool
// and 14 on its own pool, which folds. A queued run with no runner takes the first building with the shared floor.
const RUNS: RunSpec[] = [
  { id: WALLS_RUN_ID },
  { id: runId(1), state: "FAILED", refused: 3 },
  { id: runId(2), runner: ORG_RUNNERS.east.id, pool: ORG_POOLS.shared.id, owner: "org" },
  { id: runId(3), runner: ORG_RUNNERS.east.id, pool: ORG_POOLS.shared.id, owner: "org" },
  { id: runId(4), runner: ORG_RUNNERS.east.id, pool: ORG_POOLS.shared.id, owner: "org", state: "SUCCEEDED" },
  { id: runId(5), runner: ORG_RUNNERS.east.id, pool: ORG_POOLS.shared.id, owner: "org", state: "QUEUED" },
  { id: runId(6), runner: ORG_RUNNERS.west.id, pool: ORG_POOLS.shared.id, owner: "org" },
  { id: runId(7), pool: ORG_POOLS.shared.id, state: "QUEUED" },
  { id: runId(8), runner: DEVICES[0], owner: "person" },
  { id: runId(9), runner: DEVICES[1], owner: "person" },
  { id: runId(10), runner: UNLISTED, owner: "org" },
  ...Array.from({ length: 14 }, (_, i): RunSpec => ({ id: runId(100 + i), runner: ORG_RUNNERS.west.id, pool: ORG_POOLS.nightly.id, owner: "org", state: i < 6 ? "SUCCEEDED" : "RUNNING" })),
];
const PAGE_ONE = 10;

function counters(unit: boolean, o: { allowed: number; refused: number }): WallsAnyCounters {
  const base = { allowed: o.allowed, refused: o.refused, guest: 0, held: 0, fault: 0, fidelity: 0, unclassified: 0 };
  return unit ? base : { ...base, tool_rule: 0, control: 0, config: 0, late: 0 };
}

function item(spec: RunSpec, n: number, unit: boolean): WallsRunItem {
  const out: WallsRunItem = {
    id: spec.id,
    unit_id: WALLS_UNIT.unit_id,
    state: spec.state ?? "RUNNING",
    confinement_class: "CC2",
    placement: "remote",
    created_by: "dev@example.com",
    created_at: new Date(Date.now() - (n + 1) * 20_000).toISOString(),
    counters: counters(unit, { allowed: 10 + n, refused: spec.refused ?? 0 }),
  };
  if (spec.runner) out.runner_id = spec.runner;
  if (spec.pool) out.runner_pool_id = spec.pool;
  // Fields only the security tier is sent. The unit body carries none of them.
  if (!unit && spec.owner) out.owner_kind = spec.owner;
  return out;
}

const runner = (r: { id: string; name: string }, online: boolean): RunnerView => {
  const tally = { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 };
  return {
    id: r.id,
    name: r.name,
    state: "claimed",
    online,
    key_fingerprint: "SHA256:fixture",
    key_fingerprint_abbreviated: false,
    created_at: new Date(Date.now() - 86_400_000).toISOString(),
    kind: "self_hosted",
    limits: null,
    usage: { online, in_use: tally, available: tally, disk_capped: false },
    pools: [],
    owner_kind: "org",
    trust_class: "org_cluster",
  };
};

function topology(unit: boolean): WallsTopology {
  const items = RUNS.slice(0, PAGE_ONE).map((s, i) => item(s, i, unit));
  const body: WallsTopology = {
    as_of: new Date().toISOString(),
    scope: unit ? "unit_subtree" : "org",
    window_sec: 900,
    partial: true,
    units: [{ id: WALLS_UNIT.unit_id, name: WALLS_UNIT.unit_name, depth: 0, egress_mode: "allowlist" }],
    runs: { items, next_cursor: ORG_NEXT_CURSOR },
    hosts: [],
    edges: {},
  };
  // The unit admin's body would never carry these. They are here so the page is held to ignoring them: if it read
  // one, a runner or pool name would show.
  body.runners = [runner(ORG_RUNNERS.east, true), runner(ORG_RUNNERS.west, true), runner(ORG_RUNNERS.idle, false)];
  body.pools = [
    { id: ORG_POOLS.shared.id, name: ORG_POOLS.shared.name, runner_ids: [ORG_RUNNERS.east.id, ORG_RUNNERS.west.id] },
    { id: ORG_POOLS.nightly.id, name: ORG_POOLS.nightly.name, runner_ids: [ORG_RUNNERS.west.id] },
  ];
  body.devices = { count: 3, online: 2, runs: 2 };
  body.gates = [
    { id: "direct", kind: "direct", ordinal: 0, source: "site" },
    { id: `upstream-runner-${ORG_RUNNERS.east.id}`, kind: "upstream", ordinal: 1, source: "runner", runner_id: ORG_RUNNERS.east.id },
  ];
  return body;
}

function topologyPage(unit: boolean): WallsTopologyPage {
  return {
    as_of: new Date().toISOString(),
    scope: unit ? "unit_subtree" : "org",
    window_sec: 900,
    runs: { items: RUNS.slice(PAGE_ONE).map((s, i) => item(s, PAGE_ONE + i, unit)) },
    edges: {},
  };
}

// One beat: a refused sample on the home building's run.
function frame(unit: boolean): WallsFrame {
  return {
    t: new Date().toISOString(),
    window_ms: 1000,
    runs: [{ run_id: WALLS_RUN_ID, counters: counters(unit, { allowed: 5, refused: 1 }), hosts: [], samples: [{ id: "s-1", class: "refused", host: "pastebin.example", port: 443 }] }],
  };
}

/**
 * Answers the org stop's reads on top of the run fixtures: the topology in two pages (page 1 names `ORG_NEXT_CURSOR`,
 * the page it opens holds the rest), and the org stream with a long retry and one frame, in the run stream's form.
 * The run fixtures mock only the run stream, so the org stream's route lives here. Routes registered later win.
 */
export async function mockWallsOrg(page: Page, { projection }: { projection: "security" | "unit" }): Promise<void> {
  await mockWalls(page, { projection });
  const unit = projection === "unit";
  await page.route(/\/api\/v1\/walls\/topology(\?|$)/, (route) => {
    const cursor = new URL(route.request().url()).searchParams.get("cursor");
    return route.fulfill({ json: cursor === ORG_NEXT_CURSOR ? topologyPage(unit) : topology(unit) });
  });
  await page.route(/\/api\/v1\/walls\/stream(\?|$)/, (route) =>
    route.fulfill({
      status: 200,
      headers: { "content-type": "text/event-stream", "cache-control": "no-cache" },
      body: `retry: 600000\n\nid: n.1\nevent: frame\ndata: ${JSON.stringify(frame(unit))}\n\n`,
    }),
  );
}
