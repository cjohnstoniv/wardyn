/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The organisation scene's builders, with no renderer: what each group draws from the model and the layout, which
// objects are pickable, the tones a unit admin may see, the instance bookkeeping behind a pool highlight and the
// marks, the roads, the drawables budget and the fly-in's pure maths.
import { type Group, InstancedMesh, Line, LineSegments, Matrix4, Mesh, type Object3D, PerspectiveCamera, Points, Vector3 } from "three";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { WallsCounters, WallsGate, WallsRunItem, WallsTopology } from "../../../../lib/api/walls-view";
import type { RunnerView } from "../../../../lib/types/runners";
import { applyHighlight, buildBuildings, MARK_CAPACITY, MARK_LIFE_MS, setMarks } from "./buildings";
import { buildGround } from "./citadel-ground";
import { type CitadelLayout, layoutCitadel, type Rect } from "./layout/citadel";
import { buildingPose, ease, FLY_MS, orgPose, type Pose, poolPose, poseAt, roomPose, scheduleArrive } from "./layout/flyin";
import { type MaterialUse, materialFor } from "./materials";
import { buildOrgModel, KEEP_NODE_ID, type OrgBeat, type OrgModel, ORG_NODE_ID, queueNodeId, toLayoutInput, UNPLACED_QUEUE_ID } from "../org-model";
import type { Tone } from "../walls-model";
import { buildRoads, DOT_CAPACITY, dotsMesh, placeDots } from "./roads";

const R_A = "aaaaaaaa-1111-0000-0000-000000000001"; // an org runner, online, with its own upstream
const R_B = "bbbbbbbb-1111-0000-0000-000000000002"; // an org runner, offline, no served gate
const D_1 = "dddddddd-2222-0000-0000-000000000001"; // a person's runner
const U_1 = "eeeeeeee-3333-0000-0000-000000000001"; // a runner not listed
const P_1 = "p1111111-0000-0000-0000-000000000001";
const P_2 = "p2222222-0000-0000-0000-000000000002";
const P_9 = "p9999999-0000-0000-0000-000000000009"; // on no building

const counters = (o: Partial<WallsCounters> = {}): WallsCounters => ({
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
function run(o: Partial<WallsRunItem> = {}): WallsRunItem {
  seq++;
  return {
    id: `10000000-0000-0000-0000-${String(seq).padStart(12, "0")}`,
    unit_id: "a0000000-0000-0000-0000-00000000000a",
    state: "RUNNING",
    confinement_class: "CC2",
    placement: "remote",
    created_by: "dev@example.com",
    created_at: new Date(Date.UTC(2026, 10, 26, 10, 0, 0, seq)).toISOString(),
    counters: counters({ allowed: 1 }),
    owner_kind: "org",
    egress: "allowlist",
    ...o,
  };
}

const runner = (id: string, name: string, online: boolean): RunnerView =>
  ({ id, name, online, owner_kind: "org", trust_class: "org_cluster", kind: "self_hosted" }) as unknown as RunnerView;

const GATES: WallsGate[] = [
  { id: "direct", kind: "direct", ordinal: 1, source: "site" },
  { id: "upstream-site", kind: "upstream", ordinal: 1, source: "site" },
  { id: `upstream-runner-${R_A}`, kind: "upstream", ordinal: 2, source: "runner", runner_id: R_A },
];

function topology(items: WallsRunItem[], runners: RunnerView[], pools: { id: string; name: string; runner_ids: string[] }[]): WallsTopology {
  return {
    as_of: "2026-11-26T10:30:00Z",
    scope: "org",
    window_sec: 900,
    units: [{ id: "a0000000-0000-0000-0000-00000000000a", name: "Payments", depth: 0, egress_mode: "allowlist" }],
    runs: { items },
    hosts: [],
    edges: {},
    runners,
    devices: { count: 2, online: 1, runs: 1 },
    pools,
    gates: GATES,
  };
}

// Every kind of building, every shape and plinth, ended and live rooms, ticks, a folded chip, queues (one unplaced)
// and a route that is not reported.
function small(allowed = 5): { topo: WallsTopology; items: WallsRunItem[] } {
  seq = 0;
  const c = (o: Partial<WallsCounters> = {}) => counters({ allowed, ...o });
  const items = [
    run({ runner_pool_id: P_1, counters: c({ refused: 2 }) }),
    run({ runner_pool_id: P_1, state: "COMPLETED", confinement_class: "CC1", egress: "sealed", counters: c() }),
    run({ confinement_class: "CC3", egress: "open", counters: c({ held: 1 }) }),
    run({ runner_id: R_A, runner_pool_id: P_1, counters: c({ held: 3 }) }),
    run({ runner_id: R_A, runner_pool_id: P_1, state: "FAILED", machine_kind: "linux_vm", counters: c() }),
    run({ runner_id: R_A, runner_pool_id: P_1, machine_kind: "macos_vm", counters: c() }),
    run({ runner_id: R_A, runner_pool_id: P_2, counters: c() }),
    run({ runner_id: R_B, runner_pool_id: P_2, counters: c({ refused: 1, held: 1 }) }),
    run({ runner_id: D_1, runner_pool_id: "p4444444-0000-0000-0000-000000000004", owner_kind: "person", counters: c() }),
    run({ runner_id: U_1, runner_pool_id: P_1, counters: c() }),
    run({ runner_id: R_A, runner_pool_id: P_2, state: "QUEUED", counters: c() }),
    run({ runner_pool_id: P_9, state: "QUEUED", counters: c() }),
    ...Array.from({ length: 16 }, () => run({ runner_id: R_B, runner_pool_id: P_2, counters: c({ refused: 1 }) })),
  ];
  const topo = topology(items, [runner(R_A, "Runner A", true), runner(R_B, "Runner B", false)], [
    { id: P_1, name: "Pool one", runner_ids: [R_A, R_B] },
    { id: P_2, name: "Pool two", runner_ids: [R_A] },
  ]);
  return { topo, items };
}

// 2000 org runners and 5000 runs over five pools, one building with a folded floor.
function huge(): { topo: WallsTopology; items: WallsRunItem[] } {
  seq = 0;
  const ids = Array.from({ length: 2000 }, (_, i) => `00000000-0000-0000-0000-${String(i).padStart(12, "0")}`);
  const pools = Array.from({ length: 5 }, (_, i) => ({ id: `pool-${i}`, name: `Pool ${i}`, runner_ids: ids.slice(0, 50) }));
  const items = Array.from({ length: 5000 }, (_, i) =>
    run({
      runner_id: i % 97 === 0 ? undefined : ids[i < 40 ? 0 : i % 2000],
      runner_pool_id: pools[i < 40 ? 0 : i % 5].id,
      machine_kind: i % 7 === 0 ? "linux_vm" : undefined,
      confinement_class: (["CC1", "CC2", "CC3"] as const)[i % 3],
      counters: counters({ allowed: i % 11, refused: i % 13 === 0 ? 1 : 0 }),
    }),
  );
  return { topo: topology(items, ids.map((id, i) => runner(id, `Runner ${i}`, i % 2 === 0)), pools), items };
}

interface Built {
  model: OrgModel;
  layout: CitadelLayout;
}
const built = (fx: { topo: WallsTopology; items: WallsRunItem[] }, projection: "security" | "unit"): Built => {
  const model = buildOrgModel(fx.topo, fx.items, projection, "machine");
  return { model, layout: layoutCitadel(toLayoutInput(model)) };
};

const cache = new Map<string, Built>();
function fixture(name: "small" | "huge", projection: "security" | "unit"): Built {
  const key = `${name}/${projection}`;
  let b = cache.get(key);
  if (!b) cache.set(key, (b = built(name === "small" ? small() : huge(), projection)));
  return b;
}

interface Groups {
  ground: Group;
  buildings: Group;
  roads: Group;
}
const groupsOf = (b: Built): Groups => ({ ground: buildGround(b.model, b.layout), buildings: buildBuildings(b.model, b.layout), roads: buildRoads(b.model, b.layout) });
const list = (g: Groups): Group[] => [g.ground, g.buildings, g.roads];

const objects = (groups: Group[]): Object3D[] => {
  const out: Object3D[] = [];
  for (const g of groups) g.traverse((o) => out.push(o));
  return out;
};
const isDrawable = (o: Object3D): boolean => o instanceof Mesh || o instanceof Line || o instanceof LineSegments || o instanceof Points || o instanceof InstancedMesh;
/** Every Mesh, Line, LineSegments, Points and InstancedMesh in the groups; an InstancedMesh counts as one. */
const drawables = (groups: Group[]): number => objects(groups).filter(isDrawable).length;
const instanced = (groups: Group[]): InstancedMesh[] => objects(groups).filter((o): o is InstancedMesh => o instanceof InstancedMesh);

/** Fills every mark mesh to capacity and puts dots on every building. */
function fill(g: Groups, b: Built): OrgBeat["marks"] {
  const room = b.model.buildings.flatMap((x) => x.floors.flatMap((f) => f.rooms))[0];
  const tones = Object.keys(g.buildings.userData.meshes as Record<string, InstancedMesh>)
    .filter((k) => k.startsWith("mark:"))
    .map((k) => k.slice("mark:".length) as Tone);
  const marks: OrgBeat["marks"] = tones.flatMap((tone) =>
    Array.from({ length: MARK_CAPACITY + 5 }, () => ({ nodeId: room.nodeId, class: tone === "warning" ? ("held" as const) : ("refused" as const), tone, label: "x", at: 0 })),
  );
  setMarks(g.buildings, marks, b.layout);
  const live = Object.fromEntries(b.model.buildings.map((x) => [x.key, 1000]));
  placeDots(dotsMesh(g.roads), b.layout, b.model, live, 1234);
  return marks;
}

const idsOf = (o: Object3D): string[] => [
  ...(typeof o.userData.nodeId === "string" ? [o.userData.nodeId as string] : []),
  ...((o.userData.instanceNodeIds as string[] | undefined) ?? []),
  ...((o.userData.quadNodeIds as string[] | undefined) ?? []),
];

function modelIds(m: OrgModel, layout: CitadelLayout): Set<string> {
  const ids = ["ground", ORG_NODE_ID, KEEP_NODE_ID, UNPLACED_QUEUE_ID, ...m.gates.map((g) => g.nodeId), ...layout.roads.map((r) => r.id)];
  for (const b of m.buildings) {
    ids.push(b.nodeId);
    for (const f of b.floors) {
      ids.push(f.nodeId, queueNodeId(f), ...f.rooms.map((r) => r.nodeId));
      if (f.folded) ids.push(f.folded.nodeId);
    }
  }
  return new Set(ids);
}

const USES: MaterialUse[] = ["solid", "line", "glow", "glass", "slits", "plinth", "ground"];
const TONES: Tone[] = ["primary", "cyan", "danger", "warning", "muted", "border", "violet", "info", "foreground"];
const SLOW = 30_000;

// The instance bookkeeping every mesh keeps, however its instances were last written.
function checkInstances(groups: Group[], m: OrgModel): void {
  const mat = new Matrix4();
  const p = new Vector3();
  // The dots move every frame and the bounding sphere is computed once, so culling must stay off.
  for (const g of groups) if (g.userData.dots) expect((g.userData.dots as InstancedMesh).frustumCulled, "roads:dots").toBe(false);
  for (const mesh of instanced(groups)) {
    expect(mesh.count, mesh.name).toBeLessThanOrEqual(mesh.instanceMatrix.count);
    expect((mesh.userData.instanceNodeIds as string[]).length, mesh.name).toBe(mesh.count);
    expect(mesh.instanceColor, mesh.name).toBeNull();
    if (mesh.count === 0) continue;
    const sphere = mesh.boundingSphere;
    expect(sphere, mesh.name).not.toBeNull();
    let outside = -1;
    for (let i = 0; i < mesh.count && outside < 0; i++) {
      mesh.getMatrixAt(i, mat);
      p.setFromMatrixPosition(mat);
      if (sphere!.center.distanceTo(p) > sphere!.radius + 1e-6) outside = i;
    }
    expect(outside, `${mesh.name}: first instance outside its bounding sphere`).toBe(-1);
  }
  // Each class holds all of its instances in every tone mesh.
  const meshes = groups.flatMap((g) => Object.entries((g.userData.meshes ?? {}) as Record<string, InstancedMesh>));
  const floors = m.buildings.reduce((n, b) => n + b.floors.length, 0);
  const rooms = m.buildings.flatMap((b) => b.floors.flatMap((f) => f.rooms));
  for (const [key, mesh] of meshes) {
    if (key.startsWith("floor:")) expect(mesh.instanceMatrix.count, key).toBe(floors);
    if (key.startsWith("room:")) expect(mesh.instanceMatrix.count, key).toBe(rooms.filter((r) => r.shape === key.split(":")[1]).length);
    if (key.startsWith("plinth:")) expect(mesh.instanceMatrix.count, key).toBe(rooms.filter((r) => r.plinth).length);
    if (key.startsWith("mark:")) expect(mesh.instanceMatrix.count, key).toBe(MARK_CAPACITY);
    if (key === "floor:info" || key === "floor:muted" || key.startsWith("mark:")) expect(mesh.frustumCulled, key).toBe(false);
  }
}

afterEach(() => {
  vi.useRealTimers();
});

describe("the organisation scene's builders", () => {
  it(
    "citadel build 1: drawables at most 130",
    () => {
      const counts = (["security", "unit"] as const).flatMap((p) =>
        (["small", "huge"] as const).map((name) => {
          const b = fixture(name, p);
          const g = groupsOf(b);
          fill(g, b);
          const marks = instanced(list(g)).filter((m) => m.name.startsWith("mark:"));
          expect(marks.length).toBeGreaterThan(0);
          for (const m of marks) expect(m.count, m.name).toBe(MARK_CAPACITY);
          return drawables(list(g));
        }),
      );
      const largest = Math.max(...counts);
      expect(Math.min(...counts)).toBeGreaterThan(0);
      expect(largest, `largest fixture draws ${largest} (${counts.join(", ")})`).toBeLessThanOrEqual(130);
    },
    SLOW,
  );

  it(
    "citadel build 2: every pickable id is a model node id, or ground",
    () => {
      for (const name of ["small", "huge"] as const) {
        for (const p of ["security", "unit"] as const) {
          const b = fixture(name, p);
          const g = groupsOf(b);
          fill(g, b);
          const known = modelIds(b.model, b.layout);
          const picked = objects(list(g)).flatMap(idsOf);
          expect(picked.length).toBeGreaterThan(0);
          for (const id of picked) expect(known.has(id), `${name}/${p}: ${id}`).toBe(true);
          // The ground, the wall and the keep are each one pickable Mesh.
          expect(picked).toEqual(expect.arrayContaining(["ground", ORG_NODE_ID, KEEP_NODE_ID]));
        }
      }
    },
    SLOW,
  );

  it(
    "citadel build 3: the unit fixture draws no danger or warning mesh",
    () => {
      const b = fixture("small", "unit");
      const g = groupsOf(b);
      fill(g, b);
      const tones = objects(list(g)).filter(isDrawable).map((o) => o.userData.tone);
      expect(tones.length).toBeGreaterThan(0);
      expect(tones.filter((t) => t === "danger" || t === "warning")).toEqual([]);
      // The security fixture does use them, so the check above is not vacuous.
      const s = fixture("small", "security");
      const sg = groupsOf(s);
      fill(sg, s);
      const st = objects(list(sg)).filter(isDrawable).map((o) => o.userData.tone);
      expect(st).toEqual(expect.arrayContaining(["danger", "warning"]));
    },
    SLOW,
  );

  it(
    "citadel build 4: every mesh's material is its tone's and none has instanceColor",
    () => {
      for (const p of ["security", "unit"] as const) {
        const b = fixture("small", p);
        const g = groupsOf(b);
        fill(g, b);
        for (const o of objects(list(g)).filter(isDrawable)) {
          const tone = o.userData.tone as Tone;
          expect(TONES, o.name || o.type).toContain(tone);
          expect(USES.some((u) => materialFor(tone, u) === (o as Mesh).material), `${o.name} ${tone}`).toBe(true);
          if (o instanceof InstancedMesh) expect(o.instanceColor, o.name).toBeNull();
        }
      }
    },
    SLOW,
  );

  it(
    "citadel build 5: a pool highlight and the marks move instances without changing the draw count or the bookkeeping",
    () => {
      for (const name of ["small", "huge"] as const) {
        const b = fixture(name, "security");
        const g = groupsOf(b);
        const before = drawables(list(g));
        const meshes = g.buildings.userData.meshes as Record<string, InstancedMesh>;
        const poolKey = b.model.buildings.flatMap((x) => x.floors.map((f) => f.key)).find((k) => k !== "pool:none")!;
        const poolFloors = b.model.buildings.flatMap((x) => x.floors.filter((f) => f.key === poolKey).map((f) => f.nodeId));
        const allFloors = b.model.buildings.reduce((n, x) => n + x.floors.length, 0);
        expect(meshes["floor:border"].count).toBe(allFloors);
        expect(meshes["floor:info"].count).toBe(0);

        applyHighlight(g.buildings, b.model, poolKey);
        expect(drawables(list(g))).toBe(before);
        expect([...(meshes["floor:info"].userData.instanceNodeIds as string[])].sort()).toEqual([...poolFloors].sort());
        expect(meshes["floor:info"].count + meshes["floor:muted"].count + meshes["floor:border"].count).toBe(allFloors);
        expect(meshes["floor:border"].count).toBe(0);
        const inPool = new Set(b.model.buildings.flatMap((x) => x.floors.filter((f) => f.key === poolKey).flatMap((f) => f.rooms.map((r) => r.nodeId))));
        const mutedRooms = Object.entries(meshes)
          .filter(([k]) => k.startsWith("room:") && k.endsWith(":muted"))
          .flatMap(([, m]) => m.userData.instanceNodeIds as string[]);
        const everyRoom = b.model.buildings.flatMap((x) => x.floors.flatMap((f) => f.rooms));
        for (const r of everyRoom) if (!inPool.has(r.nodeId)) expect(mutedRooms, r.nodeId).toContain(r.nodeId);
        checkInstances(list(g), b.model);

        fill(g, b);
        expect(drawables(list(g))).toBe(before);
        checkInstances(list(g), b.model);
        expect(dotsMesh(g.roads).count).toBeGreaterThan(0);
        expect(dotsMesh(g.roads).count).toBeLessThanOrEqual(DOT_CAPACITY);

        applyHighlight(g.buildings, b.model, null);
        expect(drawables(list(g))).toBe(before);
        expect(meshes["floor:info"].count).toBe(0);
        expect(meshes["floor:border"].count).toBe(allFloors);
        checkInstances(list(g), b.model);

        // A stale or absent beat shows no dots; a mark that is MARK_LIFE_MS old is dropped.
        placeDots(dotsMesh(g.roads), b.layout, b.model, null, 0);
        expect(dotsMesh(g.roads).count).toBe(0);
        const room = everyRoom[0];
        const mark = { nodeId: room.nodeId, class: "refused" as const, tone: "danger" as Tone, label: "x", at: 1000 };
        setMarks(g.buildings, [mark], b.layout, 1000 + MARK_LIFE_MS - 1);
        expect(meshes["mark:danger"].count).toBe(1);
        setMarks(g.buildings, [mark], b.layout, 1000 + MARK_LIFE_MS);
        expect(meshes["mark:danger"].count).toBe(0);
      }
    },
    SLOW,
  );

  it("citadel build 6: poseAt is eased, clamped, and closes on its target", () => {
    const f: Pose = { target: [0.1, 0, 7.3], position: [3.3, 40.1, 90.7] };
    const t: Pose = { target: [30.7, 1.6, 9.1], position: [30.7, 10.6, 22.1] };
    expect(poseAt(f, t, 0)).toEqual(f);
    expect(poseAt(f, t, 1)).toEqual(t);
    expect(poseAt(f, t, -3)).toEqual(f);
    expect(poseAt(f, t, 9)).toEqual(t);
    const dist = (a: Pose): number => Math.hypot(a.position[0] - t.position[0], a.position[1] - t.position[1], a.position[2] - t.position[2]);
    const d = Array.from({ length: 11 }, (_, i) => dist(poseAt(f, t, i / 10)));
    for (let i = 1; i < d.length; i++) expect(d[i], `step ${i}`).toBeLessThan(d[i - 1]);
    expect(d[10]).toBe(0);
    // Ease in and out: slower than linear at the start, faster in the middle.
    expect(dist(poseAt(f, t, 0.1))).toBeGreaterThan(d[0] * 0.9);
    for (const i of [0, 1, 2]) expect(poseAt(f, t, 0.5).target[i]).toBeCloseTo((f.target[i] + t.target[i]) / 2, 6);
  });

  it("citadel build 7: poolPose's target is the centre of the pool buildings' bounding box, and every pose fits its box", () => {
    const rects: Rect[] = [
      { x1: 4, z1: 10, x2: 40, z2: 60 },
      { x1: 60, z1: 2, x2: 100, z2: 30 },
    ];
    const pose = poolPose(rects, 16 / 9, 45);
    expect(pose.target[0]).toBeCloseTo(52);
    expect(pose.target[2]).toBeCloseTo(31);
    // The camera stands south of the target and above it.
    expect(pose.position[2]).toBeGreaterThan(pose.target[2]);
    expect(pose.position[1]).toBeGreaterThan(pose.target[1]);

    const cam = (p: Pose, aspect: number): PerspectiveCamera => {
      const c = new PerspectiveCamera(45, aspect, 0.1, 2000);
      c.position.set(...p.position);
      c.lookAt(...p.target);
      c.updateMatrixWorld();
      c.updateProjectionMatrix();
      return c;
    };
    const widest = (p: Pose, aspect: number, box: Rect, top: number): [number, number] => {
      const c = cam(p, aspect);
      let nx = 0;
      let ny = 0;
      for (const x of [box.x1, box.x2]) {
        for (const z of [box.z1, box.z2]) {
          for (const y of [0, top]) {
            const v = new Vector3(x, y, z).project(c);
            nx = Math.max(nx, Math.abs(v.x));
            ny = Math.max(ny, Math.abs(v.y));
          }
        }
      }
      return [nx, ny];
    };
    const { layout } = fixture("small", "security");
    for (const aspect of [16 / 9, 1, 0.5]) {
      const [nx, ny] = widest(orgPose(layout.wall, aspect, 45), aspect, layout.wall, 6.4);
      expect(nx).toBeLessThanOrEqual(0.92 + 1e-9);
      expect(ny).toBeLessThanOrEqual(0.88 + 1e-9);
      // The nearest pose: one side sits on its limit.
      expect(Math.max(nx / 0.92, ny / 0.88)).toBeCloseTo(1, 6);
      const b = layout.buildings[0];
      const [bx, by] = widest(buildingPose(b.rect, aspect, 45), aspect, b.rect, 3);
      expect(bx).toBeLessThanOrEqual(0.92 + 1e-9);
      expect(by).toBeLessThanOrEqual(0.88 + 1e-9);
    }
    const room = layout.buildings[0].floors[0].rooms[0].rect;
    const rp = roomPose(room);
    expect(rp.position[1] - rp.target[1]).toBe(9);
    expect(rp.position[2] - rp.target[2]).toBe(13);
    expect(rp.target[0]).toBeCloseTo((room.x1 + room.x2) / 2);
  });

  it("citadel build 8: scheduleArrive calls once at FLY_MS and a cancel stops it", () => {
    vi.useFakeTimers();
    const fn = vi.fn();
    scheduleArrive(FLY_MS, fn);
    vi.advanceTimersByTime(FLY_MS - 1);
    expect(fn).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(fn).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(FLY_MS * 5);
    expect(fn).toHaveBeenCalledTimes(1);

    const late = vi.fn();
    const cancel = scheduleArrive(FLY_MS, late);
    vi.advanceTimersByTime(FLY_MS - 1);
    cancel();
    vi.advanceTimersByTime(FLY_MS * 5);
    expect(late).not.toHaveBeenCalled();
  });

  it("citadel build 9: with every weight 0 every road vertex is finite, and every ribbon faces up", () => {
    const zero = built(small(0), "security");
    expect(zero.model.buildings.every((b) => b.weight === 0)).toBe(true);
    for (const b of [zero, fixture("small", "security"), fixture("huge", "security")]) {
      const roads = buildRoads(b.model, b.layout);
      const ribbons = roads.children.filter((o): o is Mesh => o instanceof Mesh && !(o instanceof InstancedMesh));
      expect(ribbons.map((r) => r.userData.tone).sort()).toEqual(["cyan", "muted"]);
      for (const r of ribbons) {
        const pos = r.geometry.getAttribute("position");
        const index = r.geometry.getIndex()!;
        for (let i = 0; i < pos.array.length; i++) expect(Number.isFinite(pos.array[i]), `${r.name} ${i}`).toBe(true);
        // One node id per quad, two triangles a quad, and a hit's faceIndex names its quad's road.
        const ids = r.userData.quadNodeIds as string[];
        expect(index.count / 6).toBe(ids.length);
        for (let t = 0; t < index.count; t += 3) {
          const [a, c, d] = [0, 1, 2].map((k) => index.getX(t + k));
          const ux = pos.getX(c) - pos.getX(a);
          const uz = pos.getZ(c) - pos.getZ(a);
          const vx = pos.getX(d) - pos.getX(a);
          const vz = pos.getZ(d) - pos.getZ(a);
          expect(uz * vx - ux * vz, `${r.name} triangle ${t / 3}`).toBeGreaterThan(0);
        }
      }
    }
  }, SLOW);

  describe("the fly curve", () => {
    const room: Pose = { target: [0, 0, 0], position: [0, 9, 13] };
    const org: Pose = { target: [0, 1, 0], position: [0, 111.82, 141.84] };

    it("citadel build 10: poseAt starts on its from pose and ends on its to pose", () => {
      expect(poseAt(org, room, 0)).toEqual(org);
      expect(poseAt(org, room, 1)).toEqual(room);
    });

    it("citadel build 11: both ways the curve's midpoint is no lower than the straight line's", () => {
      const linear = (org.position[1] + room.position[1]) / 2;
      expect(linear).toBeCloseTo(60.41, 6);
      expect(poseAt(org, room, 0.5).position[1]).toBeGreaterThanOrEqual(60.4);
      expect(poseAt(room, org, 0.5, "out").position[1]).toBeGreaterThanOrEqual(60.4);
    });

    it("citadel build 12: a fly out lifts over the higher end, and a fly in dips under it", () => {
      // At e = .5 the height is a quarter of each end plus half the control point's.
      expect(poseAt(org, room, 0.5).position[1]).toBeCloseTo(0.25 * 111.82 + 0.5 * 111.82 * 0.78 + 0.25 * 9, 6);
      expect(poseAt(room, org, 0.5, "out").position[1]).toBeCloseTo(0.25 * 9 + 0.5 * 111.82 * 1.05 + 0.25 * 111.82, 6);
      expect(poseAt(room, org, 0.5, "out").position[1]).toBeGreaterThan(poseAt(room, org, 0.5).position[1]);
      expect(poseAt(room, org, 0.5, "in").position[1]).toBe(poseAt(room, org, 0.5).position[1]);
      // The control point sits .55 of the way from the start on a fly in, and .45 on a fly out.
      expect(poseAt(org, room, 0.5).position[2]).toBeCloseTo(0.25 * 141.84 + 0.5 * (141.84 * 0.45 + 13 * 0.55) + 0.25 * 13, 6);
      expect(poseAt(room, org, 0.5, "out").position[2]).toBeCloseTo(0.25 * 13 + 0.5 * (13 * 0.55 + 141.84 * 0.45) + 0.25 * 141.84, 6);
    });

    it("citadel build 13: ease is cubic in and out", () => {
      expect(ease(0.5)).toBe(0.5);
      expect(ease(0.25)).toBe(0.0625);
    });
  });
});
