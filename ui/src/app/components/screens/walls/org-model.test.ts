/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's organisation rules, one test per rule. The org model is the only place these rules live.

import { describe, expect, it } from "vitest";
import type { WallsCounters, WallsFrame, WallsGate, WallsRunItem, WallsTopology } from "../../../lib/api/walls-view";
import type { RunnerView } from "../../../lib/types/runners";
import { runStateLabel } from "../../wardyn/primitives";
import { shortRunId } from "../../wardyn/run-ref";
import { RUNNER_KIND } from "../../wardyn/copy/runner-pools";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { CITADEL, layoutCitadel, type CitadelLayout } from "./canvas/layout/citadel";
import { counterRows, ORG_EXIT_ID } from "./walls-model";
import {
  applyOrgFrame,
  buildOrgModel,
  describeNode,
  groupOf,
  HOME_KEY,
  inspectNode,
  KEEP_NODE_ID,
  MAX_MARKS,
  MORE_GATE_ID,
  ORG_NODE_ID,
  poolSpan,
  queueNodeId,
  searchOrg,
  tickTone,
  toLayoutInput,
  UNPLACED_QUEUE_ID,
  UNREPORTED_GATE,
  type OrgModel,
} from "./org-model";

const R_A = "aaaaaaaa-1111-0000-0000-000000000001"; // an org runner, online, with its own upstream
const R_B = "bbbbbbbb-1111-0000-0000-000000000002"; // an org runner, offline, no served gate
const R_IDLE = "cccccccc-1111-0000-0000-000000000003"; // an org runner with no runs
const R_IDLE0 = "c0000000-1111-0000-0000-000000000004"; // a second idle runner, sorting before R_IDLE
const R_Q = "f0000000-1111-0000-0000-000000000005"; // an org runner whose only run is queued
const D_1 = "dddddddd-2222-0000-0000-000000000001"; // a person's runner
const U_1 = "eeeeeeee-3333-0000-0000-000000000001"; // a runner not listed
const P_1 = "p1111111-0000-0000-0000-000000000001";
const P_2 = "p2222222-0000-0000-0000-000000000002";
const P_3 = "p3333333-0000-0000-0000-000000000003"; // not in pools[]
const P_PERSONAL = "p4444444-0000-0000-0000-000000000004"; // a person's pool, not in pools[]
const P_9 = "p9999999-0000-0000-0000-000000000009"; // on no building
const UNIT_A = "a0000000-0000-0000-0000-00000000000a";
const UNIT_B = "b0000000-0000-0000-0000-00000000000b";

// Every security-only value the fixture plants; none may reach the unit projection.
const PLANT = {
  runnerA: "PLANTED-RUNNER-A",
  runnerB: "PLANTED-RUNNER-B‮",
  runnerIdle: "PLANTED-RUNNER-IDLE",
  pool1: "PLANTED-POOL-ONE",
  pool2: "PLANTED-POOL-TWO",
  restriction: "PLANTED-RESTRICTION",
  subject: "planted-subject@example.com",
  unitError: "PLANTED-UNIT-ERROR",
  machineName: "planted-machine-name",
  owner: "planted-owner@example.com",
  minted: "planted-minted@example.com",
  addrSite: "planted-site-proxy.corp:3128",
  addrRunner: "planted-runner-proxy.corp:8080",
  reason: "PLANTED-REASON",
  contact: "PLANTED-CONTACT",
  rule: "PLANTED-RULE",
};

const full = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 0,
  refused: 0,
  guest: 0,
  held: 0,
  fault: 0,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 0,
  control: 0,
  config: 0,
  late: 0,
  ...o,
});

let seq = 0;
// Hour-aligned, so a derived instant below can carry its own sub-second part.
const BASE = Math.floor((Date.now() - 26 * 3_600_000) / 3_600_000) * 3_600_000;
const at = (min: number): string => new Date(BASE + min * 60_000).toISOString();
function run(o: Partial<WallsRunItem> = {}): WallsRunItem {
  seq++;
  return {
    id: `10000000-0000-0000-0000-${String(seq).padStart(12, "0")}`,
    unit_id: UNIT_A,
    state: "RUNNING",
    confinement_class: "CC2",
    placement: "remote",
    created_by: "dev@example.com",
    created_at: at(seq),
    counters: full({ allowed: 1 }),
    restriction_ids: ["r-1"],
    attention: { kind: "approval", by: "admin", pending: 2 },
    owner_kind: "org",
    egress: "allowlist",
    ...o,
  };
}

const runner = (id: string, name: string, online: boolean): RunnerView =>
  ({ id, name, online, machine_name: PLANT.machineName, owner: PLANT.owner, minted_by_email: PLANT.minted, owner_kind: "org", trust_class: "org_cluster", kind: "self_hosted" }) as unknown as RunnerView;

const GATES: WallsGate[] = [
  { id: "direct", kind: "direct", ordinal: 1, source: "site" },
  { id: "upstream-site", kind: "upstream", ordinal: 1, source: "site", ca_trusted: true, addr: PLANT.addrSite },
  { id: `upstream-runner-${R_A}`, kind: "upstream", ordinal: 2, source: "runner", runner_id: R_A, addr: PLANT.addrRunner },
];

interface Fixture {
  topo: WallsTopology;
  items: WallsRunItem[];
  ids: Record<string, string>;
}

function fixture(): Fixture {
  seq = 0;
  const named: [string, WallsRunItem][] = [
    ["h1", run({ runner_pool_id: P_1, counters: full({ allowed: 5, refused: 2 }) })],
    ["h2", run({ runner_pool_id: P_1, state: "COMPLETED", confinement_class: "CC1", egress: "sealed" })],
    ["h3", run({ confinement_class: "CC3", egress: "open", unit_id: UNIT_B })],
    ["a1", run({ runner_id: R_A, runner_pool_id: P_1, counters: full({ allowed: 7, held: 3 }), created_by: "Alice@Example.com" })],
    ["a2", run({ runner_id: R_A, runner_pool_id: P_1, state: "FAILED", machine_kind: "linux_vm" })],
    ["a3", run({ runner_id: R_A, runner_pool_id: P_1, machine_kind: "macos_vm" })],
    ["a4", run({ runner_id: R_A, runner_pool_id: P_2 })],
    ["b1", run({ runner_id: R_B, runner_pool_id: P_2, counters: full({ allowed: 2, refused: 1, held: 1 }) })],
    ["d1", run({ runner_id: D_1, runner_pool_id: P_PERSONAL, owner_kind: "person" })],
    ["u1", run({ runner_id: U_1, runner_pool_id: P_1, owner_kind: "org" })],
    ["q1", run({ runner_id: R_A, runner_pool_id: P_3, state: "QUEUED" })],
    ["q2", run({ runner_pool_id: P_2, state: "QUEUED" })],
    ["q3", run({ runner_pool_id: P_9, state: "QUEUED" })],
    ["q4", run({ state: "QUEUED" })],
  ];
  const items = named.map(([, it]) => it);
  const topo: WallsTopology = {
    as_of: at(30),
    scope: "org",
    window_sec: 900,
    partial: true,
    units: [
      { id: UNIT_A, name: "Payments", depth: 0, egress_mode: "allowlist", subjects: [{ subject_type: "user" as never, subject: PLANT.subject }], error: PLANT.unitError },
      { id: UNIT_B, name: "Research", depth: 0, egress_mode: "sealed" },
    ],
    runs: { items },
    hosts: Array.from({ length: 12 }, (_, i) => ({ host: i === 1 ? "xn--bcher-kva.example" : `h${i}.example`, port: 443, counters: full({ allowed: 100 - i }) })),
    edges: {},
    elsewhere: { runs: "<5", live: "<5", held: "<5", not_allowed: "<5", allowed: "<5" },
    boundary: { mode: "enforce" as never },
    restrictions: [{ id: "r-1", name: PLANT.restriction }],
    runners: [runner(R_A, PLANT.runnerA, true), runner(R_B, PLANT.runnerB, false), runner(R_IDLE, PLANT.runnerIdle, false)],
    devices: { count: 3, online: 1, runs: 1 },
    pools: [
      { id: P_1, name: PLANT.pool1, runner_ids: [R_A, R_B] },
      { id: P_2, name: PLANT.pool2, runner_ids: [R_A] },
    ],
    gates: GATES,
  };
  return { topo, items, ids: Object.fromEntries(named.map(([k, it]) => [k, it.id])) };
}

const security = (f = fixture()): OrgModel => buildOrgModel(f.topo, f.items, "security", "machine");
const unit = (f = fixture()): OrgModel => buildOrgModel(f.topo, f.items, "unit", "machine");
const bld = (m: OrgModel, key: string) => m.buildings.find((b) => b.key === key)!;
const flr = (m: OrgModel, key: string, pool: string) => bld(m, key).floors.find((f) => f.key === pool)!;
const frame = (o: Partial<WallsFrame> = {}): WallsFrame => ({ t: at(31), window_ms: 1000, runs: [], ...o });

// Every string anywhere in a value, keys excluded.
function strings(v: unknown, out: string[] = []): string[] {
  if (typeof v === "string") out.push(v);
  else if (Array.isArray(v)) v.forEach((x) => strings(x, out));
  else if (v && typeof v === "object") Object.values(v).forEach((x) => strings(x, out));
  return out;
}

function allNodeIds(m: OrgModel, layout: CitadelLayout): string[] {
  const ids = [ORG_NODE_ID, KEEP_NODE_ID, UNPLACED_QUEUE_ID, ...m.gates.map((g) => g.nodeId), ...layout.roads.map((r) => r.id)];
  for (const b of m.buildings) {
    ids.push(b.nodeId);
    for (const f of b.floors) {
      ids.push(f.nodeId, queueNodeId(f), ...f.rooms.map((r) => r.nodeId));
      if (f.folded) ids.push(f.folded.nodeId);
    }
  }
  return ids;
}

function seeded(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function shuffled<T>(list: readonly T[], rnd: () => number): T[] {
  const out = list.slice();
  for (let i = out.length - 1; i > 0; i--) {
    const j = Math.floor(rnd() * (i + 1));
    [out[i], out[j]] = [out[j], out[i]];
  }
  return out;
}

// A floor of n runs on one org runner, for the fold.
function foldFixture(n: number): Fixture {
  seq = 0;
  const items = Array.from({ length: n }, (_, i) => run({ runner_id: R_A, runner_pool_id: P_1, counters: full({ allowed: 1, refused: i % 2, held: i % 3 === 0 ? 1 : 0 }) }));
  const f = fixture();
  return { topo: { ...f.topo, runs: { items } }, items, ids: {} };
}

describe("org model", () => {
  it("org rule 1: groupOf sends every queued run to the queue and every other run to its machine's building", () => {
    const ctx = { projection: "security" as const, grouping: "machine" as const, runnerIds: new Set([R_A]) };
    const unitCtx = { ...ctx, projection: "unit" as const, runnerIds: new Set<string>() };
    expect(groupOf(run(), ctx)).toEqual({ queued: false, building: HOME_KEY });
    expect(groupOf(run({ runner_id: R_A }), ctx)).toEqual({ queued: false, building: `runner:${R_A}` });
    expect(groupOf(run({ runner_id: D_1, owner_kind: "person" }), ctx)).toEqual({ queued: false, building: `device:${D_1}` });
    expect(groupOf(run({ runner_id: U_1, owner_kind: "org" }), ctx)).toEqual({ queued: false, building: `unlisted:${U_1}` });
    expect(groupOf(run({ runner_id: U_1, owner_kind: undefined }), ctx)).toEqual({ queued: false, building: `unlisted:${U_1}` });
    expect(groupOf(run({ runner_id: R_A, state: "QUEUED" }), ctx)).toEqual({ queued: true, building: `runner:${R_A}` });
    expect(groupOf(run({ state: "QUEUED" }), ctx)).toEqual({ queued: true, building: null });
    expect(groupOf(run(), unitCtx)).toEqual({ queued: false, building: HOME_KEY });
    expect(groupOf(run({ runner_id: D_1, owner_kind: "person" }), unitCtx)).toEqual({ queued: false, building: `machine:${D_1}` });
    const m = security();
    const rooms = m.buildings.flatMap((b) => b.floors.flatMap((f) => f.rooms));
    expect(rooms.some((r) => r.state.value === "QUEUED")).toBe(false);
    expect(m.buildings.map((b) => b.key)).toEqual([HOME_KEY, `device:${D_1}`, `runner:${R_A}`, `runner:${R_B}`, `unlisted:${U_1}`]);
  });

  it("org rule 2: building forms and labels come from the data only", () => {
    const m = security();
    expect(m.buildings.map((b) => [b.form, b.label])).toEqual([
      ["tower", RUNNER_KIND.REMOTE],
      ["house", C.DEVICE(D_1.slice(0, 8))],
      ["campus", PLANT.runnerA],
      ["campus", "PLANTED-RUNNER-B"],
      ["unlisted", C.UNLISTED(U_1.slice(0, 8))],
    ]);
    expect(bld(m, `runner:${R_B}`).idn).toBe(true);
    expect(bld(m, `runner:${R_A}`).runnerIds).toEqual([R_A]);
    expect(bld(m, HOME_KEY).runnerIds).toEqual([]);
    const u = unit();
    expect(u.buildings.map((b) => [b.key, b.form, b.label])).toEqual([
      [HOME_KEY, "tower", C.HOME_UNIT],
      [`machine:${R_A}`, "machine", C.MACHINE(1)],
      [`machine:${R_B}`, "machine", C.MACHINE(2)],
      [`machine:${D_1}`, "machine", C.MACHINE(3)],
      [`machine:${U_1}`, "machine", C.MACHINE(4)],
    ]);
  });

  it("org rule 3: only a campus has a lamp, info when online and muted when offline", () => {
    const m = security();
    expect(bld(m, `runner:${R_A}`).lamp).toEqual({ tone: "info", word: C.ONLINE });
    expect(bld(m, `runner:${R_B}`).lamp).toEqual({ tone: "muted", word: C.OFFLINE });
    for (const k of [HOME_KEY, `device:${D_1}`, `unlisted:${U_1}`]) expect(bld(m, k).lamp).toBeNull();
  });

  it("org rule 4: floors are pools, named from pools[] for the security tier and numbered for a unit admin", () => {
    const m = security();
    expect(flr(m, HOME_KEY, `pool:${P_1}`).label).toBe(PLANT.pool1);
    expect(flr(m, HOME_KEY, "pool:none")).toMatchObject({ label: C.POOL_NONE, poolId: null, runners: null });
    expect(flr(m, `device:${D_1}`, `pool:${P_PERSONAL}`).label).toBe(C.POOL_PERSONAL);
    expect(flr(m, `runner:${R_A}`, `pool:${P_3}`)).toMatchObject({ label: C.POOL_NOT_LISTED, runners: null });
    expect(flr(m, `runner:${R_A}`, `pool:${P_1}`)).toMatchObject({ poolId: P_1, runners: 2 });
    expect(bld(m, `runner:${R_A}`).floors.map((f) => f.key)).toEqual([`pool:${P_1}`, `pool:${P_2}`, `pool:${P_3}`]);
    const u = unit();
    // Pool ids in < order: P_1, P_2, P_3, P_PERSONAL.
    expect(flr(u, HOME_KEY, `pool:${P_1}`).label).toBe(C.POOL_N(1));
    expect(flr(u, `machine:${R_A}`, `pool:${P_1}`).label).toBe(C.POOL_N(1));
    expect(flr(u, `machine:${R_A}`, `pool:${P_3}`).label).toBe(C.POOL_N(3));
    expect(flr(u, `machine:${D_1}`, `pool:${P_PERSONAL}`).label).toBe(C.POOL_N(4));
    expect(flr(u, HOME_KEY, "pool:none").label).toBe(C.POOL_NONE);
    expect(u.buildings.flatMap((b) => b.floors).every((f) => f.runners === null)).toBe(true);
  });

  it("org rule 5: rooms take the run's shape, door, liveness and short id; their state is muted text", () => {
    const f = fixture();
    const m = security(f);
    const room = (id: string) => m.buildings.flatMap((b) => b.floors.flatMap((x) => x.rooms)).find((r) => r.runId === id)!;
    expect([room(f.ids.h1).shape, room(f.ids.h1).plinth, room(f.ids.h1).door]).toEqual(["wall", null, "gate"]);
    expect([room(f.ids.h2).shape, room(f.ids.h2).door]).toEqual(["fence", "none"]);
    expect([room(f.ids.h3).shape, room(f.ids.h3).door]).toEqual(["vault", "arch"]);
    expect([room(f.ids.a2).shape, room(f.ids.a2).plinth]).toEqual(["vault", "vm"]);
    expect([room(f.ids.a3).shape, room(f.ids.a3).plinth]).toEqual(["vault", "macos"]);
    expect([room(f.ids.h1).live, room(f.ids.h1).tone]).toEqual([true, "foreground"]);
    expect([room(f.ids.h2).live, room(f.ids.h2).tone]).toEqual([false, "muted"]);
    expect([room(f.ids.a2).live, room(f.ids.a2).tone]).toEqual([false, "muted"]);
    expect(room(f.ids.h1).label).toBe(shortRunId(f.ids.h1));
    expect(room(f.ids.h2).state).toEqual({ value: "COMPLETED", text: runStateLabel("COMPLETED"), tone: "muted" });
    expect(room(f.ids.h1).nodeId).toBe(`run:${f.ids.h1}`);
    const u = unit(f);
    expect(u.buildings.flatMap((b) => b.floors.flatMap((x) => x.rooms)).every((r) => r.door === "closed")).toBe(true);
  });

  it("org rule 5: a PAUSED run's room says Paused, as a live room, not the raw wire word", () => {
    const f = fixture();
    const paused = run({ state: "PAUSED", runner_pool_id: P_1 });
    const m = buildOrgModel(f.topo, [...f.items, paused], "security", "machine");
    const room = m.buildings.flatMap((b) => b.floors.flatMap((x) => x.rooms)).find((r) => r.runId === paused.id)!;
    expect(room.state).toEqual({ value: "PAUSED", text: "Paused", tone: "muted" });
    expect(room.live).toBe(true);
  });

  it("org rule 6: ticks come from the base counters, danger and warning for the security tier, muted for a unit admin", () => {
    const f = fixture();
    const m = security(f);
    const rooms = m.buildings.flatMap((b) => b.floors.flatMap((x) => x.rooms));
    expect(rooms.find((r) => r.runId === f.ids.h1)!.ticks).toEqual({ refused: 2, held: 0 });
    expect(rooms.find((r) => r.runId === f.ids.a1)!.ticks).toEqual({ refused: 0, held: 3 });
    expect([tickTone("security", "refused"), tickTone("security", "held")]).toEqual(["danger", "warning"]);
    expect([tickTone("unit", "refused"), tickTone("unit", "held")]).toEqual(["muted", "muted"]);
  });

  it("org rule 7: past FOLD_K the newest rooms are drawn and the oldest fold into one chip with their ticks", () => {
    expect(CITADEL.FOLD_K).toBe(12);
    const f = foldFixture(CITADEL.FOLD_K + 3);
    // Shuffled input, and two runs with the same time across the fold: order is created_at, then id, so the
    // smaller id folds.
    f.items[3].created_at = f.items[2].created_at;
    const m = buildOrgModel(f.topo, shuffled(f.items, seeded(7)), "security", "machine");
    const fl = flr(m, `runner:${R_A}`, `pool:${P_1}`);
    expect(fl.rooms.map((r) => r.runId)).toEqual(f.items.slice(3).map((i) => i.id));
    const folded = f.items.slice(0, 3);
    expect(fl.folded).toEqual({
      nodeId: `chip:runner:${R_A}/pool:${P_1}`,
      count: 3,
      live: 3,
      running: 3,
      refused: folded.reduce((s, i) => s + (i.counters!.refused ?? 0), 0),
      held: folded.reduce((s, i) => s + (i.counters!.held ?? 0), 0),
      unitIds: [UNIT_A],
      people: ["dev@example.com"],
    });
    for (const i of folded) expect(m.runIndex[i.id].nodeId).toBe(fl.folded!.nodeId);
    expect(describeNode(m, fl.folded!.nodeId)).toBe(C.DESCRIBE(C.KIND_CHIP, C.FOLDED(3)));
    expect(toLayoutInput(m).buildings[0].floors[0].chip).toBe(true);
    const twelve = foldFixture(CITADEL.FOLD_K);
    expect(flr(buildOrgModel(twelve.topo, twelve.items, "security", "machine"), `runner:${R_A}`, `pool:${P_1}`).folded).toBeNull();
  });

  it("org rule 8: a queued run queues on its runner's floor, else the first floor of its pool, else at the keep", () => {
    const m = security();
    const q1 = flr(m, `runner:${R_A}`, `pool:${P_3}`);
    expect([q1.rooms.length, q1.queued]).toEqual([0, 1]);
    expect(flr(m, `runner:${R_A}`, `pool:${P_2}`).queued).toBe(1);
    expect(flr(m, `runner:${R_B}`, `pool:${P_2}`).queued).toBe(0);
    expect(flr(m, HOME_KEY, "pool:none").queued).toBe(1);
    expect(m.unplacedQueue).toBe(1);
    expect(m.buildings.flatMap((b) => b.floors).reduce((s, x) => s + x.queued, 0)).toBe(3);
    const input = toLayoutInput(m);
    expect(input.keepQueue).toBe(true);
    expect(input.buildings.find((b) => b.key === `runner:${R_A}`)!.floors.map((x) => x.queue)).toEqual([false, true, true]);
    expect(describeNode(m, UNPLACED_QUEUE_ID)).toBe(C.DESCRIBE(C.KIND_QUEUE, C.QUEUE_UNPLACED(1)));
    expect(describeNode(m, queueNodeId(q1))).toBe(C.DESCRIBE(C.KIND_QUEUE, `${C.QUEUE(1)} · ${C.QUEUE_WAITING(q1.label)}`));
    const f = fixture();
    expect(buildOrgModel(f.topo, f.items.filter((i) => i.state !== "QUEUED" || !!i.runner_id), "security", "machine").unplacedQueue).toBe(0);

    // A runner whose only run is queued gets its building and floor, and is not idle.
    const g = fixture();
    g.topo.runners = [...g.topo.runners!, runner(R_Q, "queued-only", true)];
    const qm = buildOrgModel(g.topo, [...g.items, run({ runner_id: R_Q, runner_pool_id: P_2, state: "QUEUED" })], "security", "machine");
    expect(bld(qm, `runner:${R_Q}`).floors.map((x) => [x.key, x.rooms.length, x.queued])).toEqual([[`pool:${P_2}`, 0, 1]]);
    expect(qm.idle!.machines.map((x) => x.id)).toEqual([R_IDLE]);
  });

  it("org rule 9: idle machines and devices are listed for the security tier only", () => {
    expect(security().idle).toEqual({ machines: [{ id: R_IDLE, label: PLANT.runnerIdle }], devices: 2 });
    const f = fixture();
    f.topo.devices = { count: 0, online: 0, runs: 0 };
    expect(security(f).idle!.devices).toBe(0);
    f.topo.runners = [...f.topo.runners!, runner(R_IDLE0, "idle-zero", false)];
    expect(security(f).idle!.machines.map((x) => x.id)).toEqual([R_IDLE0, R_IDLE]);
    expect(unit().idle).toBeNull();
  });

  it("org rule 10: security gates are direct, then upstream by ordinal, folded past 7; a unit admin has one org exit", () => {
    const m = security();
    expect(m.gates).toEqual([
      { nodeId: "gate:direct", id: "direct", label: V.DIRECT },
      { nodeId: "gate:upstream-site", id: "upstream-site", label: V.CORPORATE_PROXY(1), addr: PLANT.addrSite, caTrusted: true },
      { nodeId: `gate:upstream-runner-${R_A}`, id: `upstream-runner-${R_A}`, label: V.CORPORATE_PROXY(2), addr: PLANT.addrRunner },
    ]);
    const f = fixture();
    const extra: WallsGate[] = Array.from({ length: 8 }, (_, i) => ({ id: `upstream-runner-x${i}`, kind: "upstream", ordinal: i + 3, source: "runner", runner_id: `x${i}` }));
    // The runner's own gate sorts last, past the fold.
    f.topo.gates = [GATES[0], GATES[1], ...extra, { ...GATES[2], ordinal: 20 }];
    const wide = security(f);
    expect(wide.gates.length).toBe(1 + 7 + 1);
    expect(wide.gates[8]).toEqual({ nodeId: `gate:${MORE_GATE_ID}`, id: MORE_GATE_ID, label: C.MORE_PROXIES(3) });
    expect(bld(wide, `runner:${R_A}`).gates).toEqual([MORE_GATE_ID]);
    // Exactly 8 upstream gates: one folds, and its label is singular.
    f.topo.gates = [GATES[0], GATES[1], ...extra.slice(0, 7)];
    expect(security(f).gates[8]).toEqual({ nodeId: `gate:${MORE_GATE_ID}`, id: MORE_GATE_ID, label: C.MORE_PROXIES(1) });
    expect(C.MORE_PROXIES(1)).not.toBe(C.MORE_PROXIES(2).replace("+2", "+1"));
    expect(unit().gates).toEqual([{ nodeId: ORG_EXIT_ID, id: ORG_EXIT_ID, label: V.ORG_EXIT }]);
  });

  it("org rule 11: roads take a served gate and never guess one; weight is the building's summed base allowed", () => {
    const m = security();
    expect(m.buildings.map((b) => [b.key, b.gates])).toEqual([
      [HOME_KEY, ["upstream-site"]],
      [`device:${D_1}`, [UNREPORTED_GATE]],
      [`runner:${R_A}`, [`upstream-runner-${R_A}`]],
      [`runner:${R_B}`, [UNREPORTED_GATE]],
      [`unlisted:${U_1}`, [UNREPORTED_GATE]],
    ]);
    const f = fixture();
    f.topo.gates = [GATES[0]];
    expect(bld(security(f), HOME_KEY).gates).toEqual(["direct"]);
    expect(bld(m, HOME_KEY).weight).toBe(5 + 1 + 1);
    expect(bld(m, `runner:${R_A}`).weight).toBe(7 + 1 + 1 + 1);
    expect(unit().buildings.every((b) => b.gates.length === 1 && b.gates[0] === ORG_EXIT_ID)).toBe(true);
    const fold = foldFixture(CITADEL.FOLD_K + 3);
    expect(bld(buildOrgModel(fold.topo, fold.items, "security", "machine"), `runner:${R_A}`).weight).toBe(CITADEL.FOLD_K + 3);
    expect(toLayoutInput(m).gates).toEqual(m.gates.map((g) => g.id));
  });

  it("org rule 12: counters are the items' summed base counters; partial as served; elsewhere for a unit admin only", () => {
    const f = fixture();
    const sum = full({ allowed: 5 + 7 + 2 + 11, refused: 3, held: 4 });
    expect(security(f).counters).toEqual(counterRows("security", sum));
    expect(unit(f).counters).toEqual(counterRows("unit", sum));
    expect(security(f).partial).toBe(true);
    expect(security(f).elsewhere).toBeUndefined();
    expect(unit(f).elsewhere).toEqual(f.topo.elsewhere);
    f.topo.partial = undefined;
    expect(security(f).partial).toBe(false);
  });

  it("org rule 7: runs within one millisecond fold by their full instants, whatever their ids", () => {
    const f = foldFixture(CITADEL.FOLD_K + 1);
    // The older run (.123001) has the larger id; the newer (.123999) the smaller. Date.parse sees one millisecond.
    const newer = f.items[0];
    const older = f.items[1];
    newer.created_at = new Date(BASE - 3_600_000).toISOString().replace(".000Z", ".123999Z");
    older.created_at = new Date(BASE - 3_600_000).toISOString().replace(".000Z", ".123001Z");
    expect(newer.id < older.id).toBe(true);
    const m = buildOrgModel(f.topo, shuffled(f.items, seeded(3)), "security", "machine");
    const fl = flr(m, `runner:${R_A}`, `pool:${P_1}`);
    expect(fl.folded!.count).toBe(1);
    expect(m.runIndex[older.id].nodeId).toBe(fl.folded!.nodeId);
    expect(fl.rooms.map((r) => r.runId)).toContain(newer.id);
    expect(fl.rooms.map((r) => r.runId)).not.toContain(older.id);
    // The same instants to the millisecond, and then only the id decides.
    older.created_at = newer.created_at;
    const tie = flr(buildOrgModel(f.topo, f.items, "security", "machine"), `runner:${R_A}`, `pool:${P_1}`);
    expect(tie.rooms.map((r) => r.runId)).not.toContain(newer.id);
  });

  it("org rule 7: a unit or person only a folded run has is still found, on its chip", () => {
    const f = foldFixture(30);
    f.items[0].unit_id = UNIT_B;
    f.items[0].created_by = "Folded.Person@Example.com";
    const m = buildOrgModel(f.topo, f.items, "security", "machine");
    const chip = flr(m, `runner:${R_A}`, `pool:${P_1}`).folded!;
    expect(m.runIndex[f.items[0].id].nodeId).toBe(chip.nodeId);
    expect(searchOrg(m, "person:folded.person")).toEqual([chip.nodeId]);
    expect(searchOrg(m, "unit:research")).toEqual([chip.nodeId]);
    expect(searchOrg(m, "person:nobody-here")).toEqual([]);
    // A visible room and the chip match one query: each once, rooms of the floor before its chip.
    const both = foldFixture(30);
    both.items[0].created_by = "pat@example.com";
    both.items[29].created_by = "pat@example.com";
    const got = searchOrg(buildOrgModel(both.topo, both.items, "security", "machine"), "person:pat@");
    expect(got).toEqual([`run:${both.items[29].id}`, `chip:runner:${R_A}/pool:${P_1}`]);
  });

  it("org rule 13: hosts are the first 10 served, in order, through safeLabel, with their base allowed", () => {
    const m = security();
    expect(m.hosts.length).toBe(10);
    expect(m.hosts[0]).toEqual({ label: "h0.example", idn: false, port: 443, allowed: 100 });
    expect(m.hosts[1]).toMatchObject({ label: "xn--bcher-kva.example", idn: true });
    expect(m.hosts.map((h) => h.allowed)).toEqual(Array.from({ length: 10 }, (_, i) => 100 - i));
  });

  it("org rule 13: every served name reaches the model through safeLabel", () => {
    const B = "\u202e";
    const f = fixture();
    f.topo.pools![0].name += B;
    f.topo.runners![2].name += B;
    f.topo.units[0].name += B;
    f.topo.hosts[0].host += B;
    f.topo.gates = [GATES[0], { ...GATES[1], addr: PLANT.addrSite + B }, GATES[2]];
    f.items[3].created_by += B;
    for (const m of [security(f), unit(f)]) expect(strings(m).filter((t) => t.includes(B))).toEqual([]);
  });

  it("org rule 14: poolSpan gives a pool's buildings in model order, its live and ended rooms, and its runners", () => {
    expect(poolSpan(security(), `pool:${P_1}`)).toEqual({ buildings: [HOME_KEY, `runner:${R_A}`, `unlisted:${U_1}`], live: 4, running: 4, ended: 2, runners: 2 });
    expect(poolSpan(unit(), `pool:${P_1}`)).toEqual({ buildings: [HOME_KEY, `machine:${R_A}`, `machine:${U_1}`], live: 4, running: 4, ended: 2, runners: null });
    expect(poolSpan(security(), `pool:${P_3}`)).toEqual({ buildings: [`runner:${R_A}`], live: 0, running: 0, ended: 0, runners: null });
    const fold = foldFixture(CITADEL.FOLD_K + 3);
    expect(poolSpan(buildOrgModel(fold.topo, fold.items, "security", "machine"), `pool:${P_1}`)).toMatchObject({ live: CITADEL.FOLD_K + 3, running: CITADEL.FOLD_K + 3, ended: 0 });
    // A starting or pending run is live but not running, in a room and in the folded chip alike.
    const mixed = foldFixture(CITADEL.FOLD_K + 3);
    mixed.items[0].state = "PENDING";
    mixed.items[CITADEL.FOLD_K + 2].state = "STARTING";
    mixed.items[1].state = "COMPLETED";
    expect(poolSpan(buildOrgModel(mixed.topo, mixed.items, "security", "machine"), `pool:${P_1}`)).toMatchObject({ live: CITADEL.FOLD_K + 2, running: CITADEL.FOLD_K, ended: 1 });
  });

  it("org rule 15: searchOrg matches by prefix, in model order, at most 20", () => {
    const f = fixture();
    const m = security(f);
    const u = unit(f);
    expect(searchOrg(m, "building:planted-runner")).toEqual([`building:runner:${R_A}`, `building:runner:${R_B}`]);
    expect(searchOrg(m, "pool:planted-pool-two")).toEqual([`floor:runner:${R_A}/pool:${P_2}`, `floor:runner:${R_B}/pool:${P_2}`]);
    expect(searchOrg(m, `run:${f.ids.a1.toUpperCase()}`)).toEqual([`run:${f.ids.a1}`]);
    expect(searchOrg(m, "runner:planted-runner-a")).toEqual([`building:runner:${R_A}`]);
    expect(searchOrg(m, `runner:${D_1.slice(0, 6)}`)).toEqual([`building:device:${D_1}`]);
    expect(searchOrg(u, `runner:${R_A.slice(0, 6)}`)).toEqual([]);
    expect(searchOrg(m, "unit:research")).toEqual([`run:${f.ids.h3}`]);
    expect(searchOrg(m, "person:alice@")).toEqual([`run:${f.ids.a1}`]);
    expect(searchOrg(m, "machine · machine")).toEqual([]);
    expect(searchOrg(u, "machine 2")).toEqual([`building:machine:${R_B}`]);
    expect(searchOrg(u, "pool 2")).toEqual([`floor:machine:${R_A}/pool:${P_2}`, `floor:machine:${R_B}/pool:${P_2}`]);
    expect(searchOrg(m, "")).toEqual([]);
    expect(searchOrg(m, "10000000").length).toBe(10);
    const fold = foldFixture(30);
    const big = buildOrgModel(fold.topo, fold.items, "security", "machine");
    expect(searchOrg(big, "10000000").length).toBe(13);
    expect(searchOrg(big, `run:${fold.items[0].id}`)).toEqual([`chip:runner:${R_A}/pool:${P_1}`]);
    const many = foldFixture(25);
    many.items.forEach((i, n) => (i.runner_id = `${R_A.slice(0, 30)}${String(n).padStart(6, "0")}`));
    expect(searchOrg(buildOrgModel(many.topo, many.items, "security", "machine"), "runner not listed").length).toBe(20);
  });

  it("org rule 16: describeNode says what each kind of node is", () => {
    const f = fixture();
    const m = security(f);
    const layout = layoutCitadel(toLayoutInput(m));
    expect(describeNode(m, `building:runner:${R_A}`)).toBe(C.DESCRIBE(C.KIND_BUILDING, PLANT.runnerA));
    expect(describeNode(m, `floor:runner:${R_A}/pool:${P_1}`)).toBe(C.DESCRIBE(C.KIND_FLOOR, PLANT.pool1));
    expect(describeNode(m, `run:${f.ids.a1}`)).toBe(C.DESCRIBE(C.KIND_ROOM, shortRunId(f.ids.a1)));
    expect(describeNode(m, "gate:direct")).toBe(C.DESCRIBE(C.KIND_GATE, V.DIRECT));
    expect(describeNode(unit(f), ORG_EXIT_ID)).toBe(C.DESCRIBE(C.KIND_ORG_EXIT, V.ORG_EXIT));
    expect(describeNode(m, KEEP_NODE_ID)).toBe(C.DESCRIBE(C.KIND_KEEP, C.KEEP_NAME));
    const spur = layout.roads.find((r) => r.id === `spur:runner:${R_B}:${UNREPORTED_GATE}`)!;
    expect(describeNode(m, spur.id)).toBe(C.DESCRIBE(C.KIND_ROAD, C.ROUTE_NOT_REPORTED));
    const trunk = layout.roads.find((r) => r.id.startsWith("trunk:") && r.gate === "upstream-site")!;
    expect(describeNode(m, trunk.id)).toBe(C.DESCRIBE(C.KIND_ROAD, V.CORPORATE_PROXY(1)));
    expect(describeNode(m, UNPLACED_QUEUE_ID)).toBe(C.DESCRIBE(C.KIND_QUEUE, C.QUEUE_UNPLACED(1)));
    expect(describeNode(m, "nothing:here")).toBe("");
  });

  it("org rule 17: inspectNode gives what, state and actions, by node and projection", () => {
    const f = fixture();
    const m = security(f);
    const u = unit(f);
    const org = inspectNode(m, ORG_NODE_ID);
    expect(org.what).toBe(C.WHAT_ORG);
    expect(org.facts).toEqual([
      { label: C.F_BUILDINGS, value: "5" },
      { label: C.F_RUNS, value: C.F_RUNS_LIVE(8) },
      { label: C.F_IDLE_MACHINES, value: "1" },
      { label: C.F_IDLE_DEVICES, value: "2" },
      { label: C.F_HOSTS, value: "h0.example · xn--bcher-kva.example · h2.example" },
    ]);
    expect(org.actions).toEqual([{ kind: "link", label: C.VIEW_AUDIT, href: "/admin/audit" }]);
    expect(inspectNode(u, ORG_NODE_ID).what).toBe(C.WHAT_ORG_UNIT);

    const campus = inspectNode(m, `building:runner:${R_A}`);
    expect(campus.facts.map((x) => x.label)).toEqual([C.F_KIND, C.F_FLOORS, C.F_RUNS, C.F_RUNNER, C.F_GATE]);
    expect(campus.facts[0].value).toBe(C.KEY_CAMPUS_WHAT);
    expect(campus.facts[4].value).toBe(V.CORPORATE_PROXY(2));
    expect(campus.actions).toEqual([{ kind: "link", label: C.VIEW_RUNNERS, href: "/admin/runners" }]);
    expect(inspectNode(m, `building:runner:${R_B}`).facts[4].value).toBe(C.ROUTE_NOT_REPORTED);
    expect(inspectNode(m, `building:${HOME_KEY}`).actions).toEqual([]);
    expect(inspectNode(u, `building:machine:${R_A}`).actions).toEqual([]);

    const pool = inspectNode(m, `floor:runner:${R_A}/pool:${P_1}`);
    expect(pool.facts).toEqual([
      { label: C.F_POOL, value: PLANT.pool1 },
      { label: C.F_SPANS, value: C.F_SPANS_VALUE(3, [RUNNER_KIND.REMOTE, PLANT.runnerA, C.UNLISTED(U_1.slice(0, 8))].join(" · ")) },
      { label: C.F_RUNS, value: C.F_RUNS_VALUE(4, 2) },
      { label: C.F_QUEUED, value: C.F_QUEUED_VALUE(0) },
      { label: C.F_RUNNERS, value: "2" },
    ]);
    expect(pool.actions).toEqual([
      { kind: "link", label: C.VIEW_POOL, href: `/admin/runners/pools/${P_1}/edit` },
      { kind: "pool", poolKey: `pool:${P_1}` },
    ]);
    expect(inspectNode(m, `floor:runner:${R_A}/pool:${P_3}`).actions).toEqual([{ kind: "pool", poolKey: `pool:${P_3}` }]);
    expect(inspectNode(u, `floor:machine:${R_A}/pool:${P_1}`).actions).toEqual([{ kind: "pool", poolKey: `pool:${P_1}` }]);
    const wide = foldFixture(1);
    wide.items = Array.from({ length: 7 }, (_, i) => run({ runner_id: `${U_1.slice(0, 30)}${String(i).padStart(6, "0")}`, runner_pool_id: P_1 }));
    const spans = inspectNode(buildOrgModel(wide.topo, wide.items, "security", "machine"), `floor:unlisted:${wide.items[0].runner_id}/pool:${P_1}`).facts[1].value;
    expect(spans.endsWith(` · ${C.MORE_NAMES(2)}`)).toBe(true);

    const room = inspectNode(m, `run:${f.ids.a1}`);
    expect(room.facts.map((x) => x.label)).toEqual([C.F_STATE, C.F_CONFINEMENT, C.F_MACHINE, C.F_POOL, C.F_UNIT, C.F_STARTED_BY, C.F_STARTED, C.F_LAST_15]);
    expect(room.facts.slice(0, 6).map((x) => x.value)).toEqual([runStateLabel("RUNNING"), C.F_CONFINEMENT_VALUE("CC2", V.SHAPE.wall, null), PLANT.runnerA, PLANT.pool1, "Payments", "Alice@Example.com"]);
    expect(room.actions).toEqual([
      { kind: "fly", runId: f.ids.a1 },
      { kind: "open_run", runId: f.ids.a1 },
    ]);
    expect(inspectNode(u, `run:${f.ids.a1}`).actions).toEqual([{ kind: "fly", runId: f.ids.a1 }]);

    const site = inspectNode(m, "gate:upstream-site");
    expect(site.facts).toEqual([
      { label: C.F_ROUTE, value: C.F_ROUTE_OUT(V.CORPORATE_PROXY(1)) },
      { label: C.F_ADDR, value: PLANT.addrSite },
      { label: C.F_CA, value: V.CA_TRUSTED },
      { label: C.F_USED_BY, value: C.F_USED_BY_ROAD(RUNNER_KIND.REMOTE, m.buildings.find((b) => b.key === HOME_KEY)!.weight) },
    ]);
    expect(inspectNode(m, KEEP_NODE_ID).actions).toEqual([{ kind: "link", label: C.VIEW_AUDIT, href: "/admin/audit" }]);
    for (const id of ["gate:direct", UNPLACED_QUEUE_ID, queueNodeId(flr(m, `runner:${R_A}`, `pool:${P_3}`)), `spur:runner:${R_B}:${UNREPORTED_GATE}`]) {
      const x = inspectNode(m, id);
      expect([x.what.length > 0, x.facts.length > 0, x.actions]).toEqual([true, true, []]);
    }
    expect(inspectNode(m, "nothing:here")).toEqual({ what: "", facts: [], actions: [] });
    expect(C.NOTHING_TO_DO.length).toBeGreaterThan(0);
  });

  it("org rule 17: a unit admin's home building is a machine, never the control plane's word; security keeps it", () => {
    const f = fixture();
    expect(inspectNode(unit(f), `building:${HOME_KEY}`).facts[0]).toEqual({ label: C.F_KIND, value: C.KEY_BUILDING_WHAT_UNIT });
    expect(inspectNode(security(f), `building:${HOME_KEY}`).facts[0]).toEqual({ label: C.F_KIND, value: C.KEY_TOWER_WHAT });
  });

  it("org rule 17: a folded chip inspects as a chip with no actions", () => {
    const fold = foldFixture(CITADEL.FOLD_K + 2);
    const m = buildOrgModel(fold.topo, fold.items, "security", "machine");
    const chip = inspectNode(m, `chip:runner:${R_A}/pool:${P_1}`);
    expect({ what: chip.what, actions: chip.actions }).toEqual({ what: C.WHAT_CHIP, actions: [] });
  });

  it("org rule 18: deep walk: the unit projection of a full security body and frame carries nothing security-only", () => {
    const f = fixture();
    const m = unit(f);
    const samples = (id: string) => [
      { id: `${id}-r`, class: "refused", host: "h0.example", refusal_reason: PLANT.reason, policy_contact: PLANT.contact, matched_rule: PLANT.rule },
      { id: `${id}-h`, class: "held", approval_id: "ap-1", policy_contact: PLANT.contact },
    ];
    const fullFrame = frame({ runs: f.items.map((i) => ({ run_id: i.id, counters: full({ allowed: 2, refused: 1, held: 1, control: 3 }), hosts: [{ host: "h0.example", count: 2 }], samples: samples(i.id) })) });
    const beat = applyOrgFrame(m, fullFrame, 5);
    expect(beat.marks.length).toBeGreaterThan(0);
    expect(m.idle).toBeNull();
    expect(m.buildings.every((b) => b.lamp === null)).toBe(true);
    expect(m.buildings.every((b) => b.form === "tower" || b.form === "machine")).toBe(true);

    const layout = layoutCitadel(toLayoutInput(m));
    const ids = allNodeIds(m, layout);
    const outs = ids.flatMap((id) => [describeNode(m, id), inspectNode(m, id)]);
    const walked = [...strings(m), ...strings(beat), ...strings(outs), ...Object.keys(beat.live), ...ids];
    expect(walked.filter((t) => /^(building:|floor:|chip:|queue:)?(runner|device|unlisted):|upstream-/.test(t))).toEqual([]);
    expect(walked.filter((t) => t === "danger" || t === "warning")).toEqual([]);
    const banned = [...Object.values(PLANT), "PLANTED-RUNNER-B"];
    expect(walked.filter((t) => banned.some((p) => t.includes(p)))).toEqual([]);
    const words = [C.DEVICE(""), C.UNLISTED(""), C.ONLINE, C.OFFLINE, V.CORPORATE_PROXY(0).replace(/\s*0$/, ""), C.F_IDLE_DEVICES, C.F_IDLE_MACHINES];
    expect(words.every((w) => w.trim().length > 0 && !/\d/.test(w))).toBe(true);
    expect(walked.filter((t) => words.some((w) => t.includes(w)))).toEqual([]);
    const actions = outs.flatMap((o) => (typeof o === "string" ? [] : o.actions));
    expect(actions.filter((a) => a.kind === "open_run")).toEqual([]);
    expect(actions.filter((a) => a.kind === "link" && /\/admin\/runners/.test(a.href))).toEqual([]);
    // The same walk on the security model finds the planted names: the walk reaches them.
    const s = security(f);
    expect(strings(s).some((t) => t.includes(PLANT.pool1))).toBe(true);
  });

  it("org rule 19: applyOrgFrame sets live per building and marks rooms; it never changes a count", () => {
    const f = fixture();
    const m = security(f);
    const before = JSON.stringify(m);
    const stale = applyOrgFrame(m, frame({ stale: true, runs: [{ run_id: f.ids.a1, counters: full({ allowed: 9 }), hosts: [], samples: [{ id: "s", class: "refused" }] }] }), 1);
    expect(stale.baseCurrent).toBe(false);
    expect(stale.marks).toEqual([]);
    expect(Object.values(stale.live).every((v) => v === null)).toBe(true);

    const entry = (id: string, allowed: number, samples: WallsFrame["runs"][number]["samples"] = []) => ({ run_id: id, counters: full({ allowed }), hosts: [], samples });
    const beat = applyOrgFrame(
      m,
      frame({
        runs: [
          entry(f.ids.a1, 3, [
            { id: "1", class: "refused", refusal_reason: PLANT.reason },
            { id: "2", class: "fault" },
          ]),
          entry(f.ids.a4, 4, [{ id: "3", class: "held" }]),
          entry(f.ids.h1, 2),
          entry("not-a-run", 50, [{ id: "4", class: "refused" }]),
          entry("constructor", 50, [{ id: "5", class: "refused" }]),
          entry("__proto__", 50, [{ id: "6", class: "held" }]),
        ],
      }),
      7,
    );
    expect(beat.baseCurrent).toBe(true);
    expect(beat.live).toEqual({ [HOME_KEY]: 2, [`device:${D_1}`]: 0, [`runner:${R_A}`]: 7, [`runner:${R_B}`]: 0, [`unlisted:${U_1}`]: 0 });
    expect(beat.marks).toEqual([
      { nodeId: `run:${f.ids.a1}`, class: "refused", tone: "danger", label: V.REFUSED, at: 7 },
      { nodeId: `run:${f.ids.a4}`, class: "held", tone: "warning", label: V.HELD, at: 7 },
    ]);
    const over = applyOrgFrame(m, frame({ runs: [entry(f.ids.h1, 1)], overflow: { runs: 3, counters: full() } }), 7);
    expect(over.live).toEqual({ [HOME_KEY]: 1, [`device:${D_1}`]: null, [`runner:${R_A}`]: null, [`runner:${R_B}`]: null, [`unlisted:${U_1}`]: null });

    expect(MAX_MARKS).toBe(64);
    const flood = (cls: string, n: number) => Array.from({ length: n }, (_, i) => ({ id: `${cls}${i}`, class: cls }));
    const capped = applyOrgFrame(m, frame({ runs: [entry(f.ids.a1, 0, [...flood("refused", MAX_MARKS + 6), ...flood("held", MAX_MARKS + 2)])] }), 9);
    const refused = capped.marks.filter((x) => x.tone === "danger");
    const held = capped.marks.filter((x) => x.tone === "warning");
    expect([refused.length, held.length]).toEqual([MAX_MARKS, MAX_MARKS]);
    expect(refused[MAX_MARKS - 1].label).toBe(C.MARK_MORE(7, V.REFUSED));
    expect(refused[MAX_MARKS - 2].label).toBe(V.REFUSED);
    expect(held[MAX_MARKS - 1].label).toBe(C.MARK_MORE(3, V.HELD));
    const u = unit(f);
    const unitCapped = applyOrgFrame(u, frame({ runs: [entry(f.ids.a1, 0, [...flood("refused", MAX_MARKS), ...flood("held", 5)])] }), 9);
    expect(unitCapped.marks.length).toBe(MAX_MARKS);
    expect(unitCapped.marks.every((x) => x.tone === "muted")).toBe(true);
    // One grey tone, two classes: a full tone of either class never hides the other. The oldest mark of the full
    // class gives way to the starved class's newest sample, carrying its dropped count; the evicted mark counts on
    // its class's newest mark.
    const word = { refused: V.REFUSED, held: V.HELD };
    const stands = (x: { class: "refused" | "held"; label: string }): number => {
      if (x.label === word[x.class]) return 1;
      for (let k = 2; k <= 1000; k++) if (x.label === C.MARK_MORE(k, word[x.class])) return k;
      return NaN;
    };
    expect(unitCapped.marks.filter((x) => x.class === "refused").length).toBe(MAX_MARKS - 1);
    expect(unitCapped.marks[0]).toEqual({ nodeId: `run:${f.ids.a1}`, class: "held", tone: "muted", label: C.MARK_MORE(5, V.HELD), at: 9 });
    expect(unitCapped.marks[MAX_MARKS - 1].label).toBe(C.MARK_MORE(2, V.REFUSED));
    expect(unitCapped.marks.slice(1, MAX_MARKS - 1).every((x) => x.label === V.REFUSED)).toBe(true);
    expect(unitCapped.marks.reduce((t, x) => t + stands(x), 0)).toBe(MAX_MARKS + 5);
    const mirror = applyOrgFrame(u, frame({ runs: [entry(f.ids.a1, 0, flood("held", MAX_MARKS)), entry(f.ids.a4, 0, flood("refused", 3))] }), 9).marks;
    expect(mirror.length).toBe(MAX_MARKS);
    expect(mirror.filter((x) => x.class === "held").length).toBe(MAX_MARKS - 1);
    expect(mirror[0]).toEqual({ nodeId: `run:${f.ids.a4}`, class: "refused", tone: "muted", label: C.MARK_MORE(3, V.REFUSED), at: 9 });
    expect(mirror[MAX_MARKS - 1].label).toBe(C.MARK_MORE(2, V.HELD));
    expect(mirror.reduce((t, x) => t + stands(x), 0)).toBe(MAX_MARKS + 3);
    expect(capped.marks.reduce((t, x) => t + stands(x), 0)).toBe(2 * MAX_MARKS + 8);
    const mixed = applyOrgFrame(u, frame({ runs: [entry(f.ids.a1, 0, [...flood("refused", MAX_MARKS - 4), ...flood("held", 10)])] }), 9).marks;
    expect(mixed.filter((x) => x.class === "refused").every((x) => x.label === V.REFUSED)).toBe(true);
    expect(mixed.filter((x) => x.class === "held").map((x) => x.label)).toEqual([V.HELD, V.HELD, V.HELD, C.MARK_MORE(7, V.HELD)]);
    expect(mixed.reduce((t, x) => t + stands(x), 0)).toBe(MAX_MARKS - 4 + 10);

    const fold = foldFixture(CITADEL.FOLD_K + 2);
    const fm = buildOrgModel(fold.topo, fold.items, "security", "machine");
    expect(applyOrgFrame(fm, frame({ runs: [entry(fold.items[0].id, 1, [{ id: "x", class: "refused" }])] }), 3).marks[0].nodeId).toBe(`chip:runner:${R_A}/pool:${P_1}`);
    expect(JSON.stringify(m)).toBe(before);
  });

  it("org rule 20: shuffling items, runners and pools gives the same model", () => {
    const f = fixture();
    f.topo.runners = [...f.topo.runners!, runner(R_IDLE0, "idle-zero", false)];
    const base = JSON.stringify(security(f));
    const baseUnit = JSON.stringify(unit(f));
    for (let s = 1; s <= 10; s++) {
      const rnd = seeded(s);
      const topo = { ...f.topo, runners: shuffled(f.topo.runners!, rnd), pools: shuffled(f.topo.pools!, rnd), gates: shuffled(f.topo.gates!, rnd) };
      const items = shuffled(f.items, rnd);
      expect(JSON.stringify(buildOrgModel(topo, items, "security", "machine"))).toBe(base);
      expect(JSON.stringify(buildOrgModel(topo, items, "unit", "machine"))).toBe(baseUnit);
    }
    const noGates = security({ ...f, topo: { ...f.topo, gates: undefined } });
    expect(noGates.gates.map((g) => g.id)).toContain("direct");
  });

  it("org rule 21: a run starting or ending on an existing floor moves nothing outside that floor", () => {
    const f = fixture();
    const lay = (items: WallsRunItem[]) => layoutCitadel(toLayoutInput(buildOrgModel(f.topo, items, "security", "machine")));
    const base = lay(f.items);
    const target = `pool:${P_2}`;
    const owner = `runner:${R_A}`;
    const rects = (l: CitadelLayout, skipRooms: boolean) =>
      l.buildings.map((b) => ({
        key: b.key,
        rect: b.rect,
        label: b.label,
        floors: b.floors.map((x) => ({ key: x.key, rect: x.rect, chip: x.chip, queue: x.queue, rooms: skipRooms && b.key === owner && x.key === target ? null : x.rooms })),
      }));
    const added = [...f.items, run({ runner_id: R_A, runner_pool_id: P_2 })];
    const grown = lay(added);
    expect(rects(grown, true)).toEqual(rects(base, true));
    expect(grown.buildings.find((b) => b.key === owner)!.floors.find((x) => x.key === target)!.rooms.length).toBe(2);
    expect([grown.wall, grown.keep, grown.gates, grown.roads]).toEqual([base.wall, base.keep, base.gates, base.roads]);
    expect(JSON.stringify(lay(added.slice(0, -1)))).toBe(JSON.stringify(base));

    // A queued run on a floor with no queue yet: only that floor's queue rect changes.
    const queuedFloor = `pool:${P_1}`;
    const withQueue = lay([...f.items, run({ runner_id: R_A, runner_pool_id: P_1, state: "QUEUED" })]);
    const q = (l: CitadelLayout) => l.buildings.find((b) => b.key === owner)!.floors.find((x) => x.key === queuedFloor)!;
    expect(q(base).queue).toBeNull();
    expect(q(withQueue).queue).not.toBeNull();
    const cleared = JSON.parse(JSON.stringify(withQueue)) as CitadelLayout;
    q(cleared).queue = null;
    expect(JSON.stringify(cleared)).toBe(JSON.stringify(base));
  });
});
