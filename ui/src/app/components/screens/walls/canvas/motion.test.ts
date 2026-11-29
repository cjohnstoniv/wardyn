/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The run scene's transient motion, with explicit clocks: the refused burst's sparks and ring, the gate iris over the
// door while a hold stands, and the corporate proxies sliding out of their cluster. Each ends by scale, draws its end
// state at once when not animated, and keeps its tween across a scene rebuild.
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { type InstancedMesh, Matrix4, type Object3D, Vector3 } from "three";
import { describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsFrame, WallsRunItem, WallsUnit, WallsUnitCounters } from "../../../../lib/api/walls-view";
import { aheadByHours } from "../../../../lib/test-clock";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import { applyFrame, buildRunModel, buildUnitRunModel, type Impact, type RunScene, type Tone } from "../walls-model";
import { createImpactQueue } from "../walls-store";
import { REGION_W } from "./flash-scheduler";
import { buildHolds, easeInOut, IRIS_CLOSED, IRIS_MS, IRIS_OPEN, updateHolds } from "./holds";
import { BURST_CAPACITY, createImpactLayer, RING_MS, SPARK_MS, SPARKS_PER_BURST } from "./impacts";
import { materialFor } from "./materials";
import { buildOrgGates, FOLD_MS, updateFold } from "./org-gates";
import { buildGroups } from "./scene-groups";

const VIEWPORT = { width: 1280, height: 720 };
const counters: WallsUnitCounters = { allowed: 0, refused: 0, guest: 0, held: 0, fault: 0, fidelity: 0, unclassified: 0 };

const item = (id: string): WallsRunItem => ({
  id,
  unit_id: "u",
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-2),
  egress: "allowlist",
});

// A direct gate and two corporate proxies, folded into one cluster; `held` adds one pending approval.
const body = (id: string, held: boolean): RunWalls => ({
  run: item(id),
  projection: "security",
  layers: [{ layer: "unit", name: "Payments", knobs: [] }],
  paths: [{ entry: "api.github.com", kind: "host" }],
  struck: [],
  exits: [{ path: "api.github.com", route: "upstream", gate: "up1", hairpin: false }],
  gates: [
    { id: "direct", kind: "direct", ordinal: 0, source: "site" },
    { id: "up1", kind: "upstream", ordinal: 1, source: "site" },
    { id: "up2", kind: "upstream", ordinal: 2, source: "runner" },
  ],
  grants: [],
  holds: held ? [{ id: "ap1", kind: "egress", requested_at: aheadByHours(-1) }] : [],
  doors: [],
  counters: { ...counters, tool_rule: 0, control: 0, config: 0, late: 0 },
});
const scene = (id: string, held = false): RunScene => buildRunModel(body(id, held));

const UNIT_TOP = "cccccccc-0000-0000-0000-000000000003";
const UNIT_A = "aaaaaaaa-0000-0000-0000-000000000001";
const units: WallsUnit[] = [
  { id: UNIT_TOP, name: "Org root", depth: 0, egress_mode: "unknown" },
  { id: UNIT_A, name: "Finance", parent_id: UNIT_TOP, depth: 1, egress_mode: "allowlist" },
];
const unitScene = (id: string): RunScene =>
  buildUnitRunModel(
    { ...item(id), unit_id: UNIT_A },
    units,
    ["a.example", "b.example"].map((host) => ({ run_id: id, host, port: 443, counters })),
    [UNIT_A],
  );

const refused = (n: number): Impact => ({ id: `r${n}`, class: "refused", tone: "danger", anchor: "door", label: C.REFUSED, idn: false, at: 0 });

function objects(roots: readonly Object3D[]): Object3D[] {
  const out: Object3D[] = [];
  for (const r of roots) r.traverse((o) => out.push(o));
  return out;
}
const byKind = (root: Object3D, kind: string): InstancedMesh => objects([root]).find((o) => o.userData.kind === kind) as InstancedMesh;

function scales(mesh: InstancedMesh): number[] {
  const read = new Matrix4();
  const s = new Vector3();
  return Array.from({ length: mesh.count }, (_, i) => {
    mesh.getMatrixAt(i, read);
    // The column length: decompose reads a singular matrix as scale 1.
    return s.setFromMatrixScale(read).x;
  });
}

describe("the refused burst", () => {
  it("walls motion 1: one refused impact gives 9 sparks and 1 ring; the ring ends by scale at .4 s, the sparks at .5 s", () => {
    const s = scene("10000000-0000-0000-0000-000000000001");
    const layer = createImpactLayer(VIEWPORT);
    const queue = createImpactQueue();
    const args = { scene: s, queue, animate: true, viewport: VIEWPORT, project: () => ({ x: 640, y: 360 }) };
    queue.push([refused(0)]);
    expect(layer.update({ ...args, nowMs: 0 })).toBe(true);
    const sparks = byKind(layer.group, "sparks");
    const ring = byKind(layer.group, "ring");
    expect(sparks.count).toBe(SPARKS_PER_BURST);
    expect(ring.count).toBe(1);
    expect(sparks.userData.tone).toBe("danger");
    expect(sparks.material).toBe(materialFor("danger", "glow"));
    expect(ring.material).toBe(materialFor("danger", "glow"));
    expect(scales(ring)[0]).toBeGreaterThan(0);
    layer.update({ ...args, nowMs: RING_MS });
    expect(scales(ring)).toEqual([0]);
    expect(scales(sparks).every((x) => x > 0)).toBe(true);
    layer.update({ ...args, nowMs: SPARK_MS });
    expect(sparks.count).toBe(SPARKS_PER_BURST);
    expect(scales(sparks)).toEqual(Array(SPARKS_PER_BURST).fill(0));
    // Past their lives both are gone, and the layer asks for no frame on their account.
    layer.update({ ...args, nowMs: SPARK_MS + 1 });
    expect([sparks.count, ring.count]).toEqual([0, 0]);
    // The layer disposes each burst mesh once.
    const sparksDispose = vi.spyOn(sparks, "dispose");
    const ringDispose = vi.spyOn(ring, "dispose");
    layer.dispose();
    expect(sparksDispose).toHaveBeenCalledTimes(1);
    expect(ringDispose).toHaveBeenCalledTimes(1);
  });

  it("walls motion 2: the flash limits gate the bursts, each burst mesh stays within capacity, and sparks take no mark's slot", () => {
    const s = scene("10000000-0000-0000-0000-000000000002");
    // One region: 10 impacts within 1 s admit at most 2 flashes, so at most 2 bursts.
    const one = createImpactLayer(VIEWPORT);
    const q1 = createImpactQueue();
    for (let i = 0; i < 10; i++) {
      q1.push([refused(i)]);
      one.update({ scene: s, queue: q1, nowMs: i * 90, animate: true, viewport: VIEWPORT, project: () => ({ x: 100, y: 100 }) });
    }
    expect(byKind(one.group, "ring").count).toBeLessThanOrEqual(2);
    expect(byKind(one.group, "sparks").count).toBeLessThanOrEqual(2 * SPARKS_PER_BURST);

    // Ten regions within .4 s: 10 bursts, 90 sparks, capped at the mesh's capacity.
    const wide = { width: REGION_W * 10, height: 256 };
    const run = (animate: boolean) => {
      const layer = createImpactLayer(wide);
      const queue = createImpactQueue();
      for (let i = 0; i < 10; i++) {
        queue.push([refused(i)]);
        layer.update({ scene: s, queue, nowMs: i * 40, animate, viewport: wide, project: () => ({ x: i * REGION_W + 10, y: 10 }) });
      }
      return layer;
    };
    const animated = run(true);
    expect(byKind(animated.group, "ring").count).toBe(10);
    expect(byKind(animated.group, "sparks").count).toBe(BURST_CAPACITY);
    expect(byKind(animated.group, "sparks").instanceMatrix.count).toBe(BURST_CAPACITY);
    expect(byKind(animated.group, "ring").count).toBeLessThanOrEqual(BURST_CAPACITY);
    const still = run(false);
    expect(animated.meshFor("danger").count).toBe(10);
    expect(animated.meshFor("danger").count).toBe(still.meshFor("danger").count);
  });

  it("walls motion 3: not animated, a refused impact gives no ring and no sparks and asks for no frame", () => {
    const layer = createImpactLayer(VIEWPORT);
    const queue = createImpactQueue();
    queue.push([refused(0)]);
    const again = layer.update({ scene: scene("10000000-0000-0000-0000-000000000003"), queue, nowMs: 0, animate: false, viewport: VIEWPORT, project: () => ({ x: 640, y: 360 }) });
    expect(again).toBe(false);
    expect(byKind(layer.group, "ring").count).toBe(0);
    expect(byKind(layer.group, "sparks").count).toBe(0);
    // The scorch, RUN's still form, stands alone.
    expect(layer.meshFor("danger").count).toBe(1);
  });
});

describe("the gate iris", () => {
  it("walls motion 4: the iris closes from 1 to .2 over 300 ms on held, opens on resolve, and not animated takes its end at once", () => {
    const id = "20000000-0000-0000-0000-000000000004";
    const iris = (g: Object3D) => byKind(g, "iris");
    expect(buildHolds(scene(id), materialFor).children.length).toBe(0);
    const held = buildHolds(scene(id, true), materialFor);
    expect(iris(held).userData.tone).toBe("warning");
    expect(iris(held).material).toBe(materialFor("warning", "glow"));
    updateHolds([held], 0, true);
    expect(iris(held).count).toBe(1);
    expect(scales(iris(held))[0]).toBeCloseTo(IRIS_OPEN);
    updateHolds([held], 150, true);
    expect(scales(iris(held))[0]).toBeCloseTo(1 - 0.8 * easeInOut(0.5));
    updateHolds([held], IRIS_MS, true);
    expect(scales(iris(held))[0]).toBeCloseTo(IRIS_CLOSED);

    // Resolved: the hold mesh is gone, and the iris still opens, then is no longer drawn.
    const resolved = buildHolds(scene(id), materialFor);
    expect(resolved.children.map((o) => o.userData.kind)).toEqual(["iris"]);
    updateHolds([resolved], 1000, true);
    updateHolds([resolved], 1150, true);
    expect(scales(iris(resolved))[0]).toBeCloseTo(IRIS_CLOSED + 0.8 * easeInOut(0.5));
    expect(updateHolds([resolved], 1000 + IRIS_MS, true)).toBe(false);
    expect([iris(resolved).count, iris(resolved).visible]).toEqual([0, false]);
    expect(buildHolds(scene(id), materialFor).children.length).toBe(0);

    // Not animated: closed at once.
    const still = buildHolds(scene("20000000-0000-0000-0000-000000000005", true), materialFor);
    expect(updateHolds([still], 0, false)).toBe(false);
    expect(scales(iris(still))[0]).toBeCloseTo(IRIS_CLOSED);
  });
});

describe("the cluster unfold", () => {
  const xs = (g: Object3D) => g.children.filter((o) => o.userData.fold === "member").map((o) => o.position.x);
  const ends = (g: Object3D) => g.children.filter((o) => o.userData.fold === "member").map((o) => (o.userData.foldTo as number[])[0]);
  const middle = (g: Object3D) => g.children.find((o) => o.userData.fold === "cluster")!.position.x;

  it("walls motion 5: not animated the proxies take their end places at once; animated they slide, and a rebuild continues the tween", () => {
    const still = buildOrgGates(scene("30000000-0000-0000-0000-000000000005"), materialFor);
    updateFold([still], true, 0, false);
    expect(xs(still)).toEqual([middle(still), middle(still)]);
    expect(updateFold([still], false, 1, false)).toBe(false);
    expect(xs(still)).toEqual(ends(still));
    expect(still.children.filter((o) => o.userData.fold).map((o) => [o.userData.fold, o.visible])).toEqual([
      ["cluster", false],
      ["member", true],
      ["member", true],
    ]);

    const id = "30000000-0000-0000-0000-000000000006";
    const a = buildOrgGates(scene(id), materialFor);
    const mid = middle(a);
    const to = ends(a);
    expect(to[0]).not.toBe(mid);
    updateFold([a], true, 0, true);
    expect(updateFold([a], false, 0, true)).toBe(true);
    updateFold([a], false, 150, true);
    // A new scene object at 150 ms: its groups continue the same tween.
    const b = buildOrgGates(scene(id), materialFor);
    updateFold([b], false, 200, true);
    updateFold([a], false, 200, true);
    xs(b).forEach((x, i) => {
      expect(Math.min(mid, to[i]) < x && x < Math.max(mid, to[i]), `${x}`).toBe(true);
      expect(x).toBeCloseTo(mid + (to[i] - mid) * easeInOut(200 / FOLD_MS));
    });
    expect(xs(b)).toEqual(xs(a));
    expect(updateFold([b], false, FOLD_MS, true)).toBe(false);
    expect(xs(b)).toEqual(to);
  });
});

describe("the unit view and the rates", () => {
  it("walls motion 6: the unit fixture has no danger or warning mesh, with every motion layer run", () => {
    const s = unitScene("40000000-0000-0000-0000-000000000006");
    const groups = buildGroups(s);
    const layer = createImpactLayer(VIEWPORT);
    const queue = createImpactQueue();
    const frame: WallsFrame = {
      t: aheadByHours(-1),
      window_ms: 1000,
      runs: [{ run_id: s.run.id, counters, hosts: [], samples: ["refused", "held", "fault", "unclassified"].map((c, i) => ({ id: `x${i}`, class: c })) }],
    };
    queue.push(applyFrame(s, frame, 0).impacts);
    for (const now of [0, 100, 200]) {
      layer.update({ scene: s, queue, nowMs: now, animate: true, viewport: VIEWPORT, project: () => ({ x: 640, y: 360 }) });
      updateHolds(groups, now, true);
      updateFold(groups, false, now, true);
    }
    const tones = objects([...groups, layer.group])
      .map((o) => o.userData.tone as Tone | undefined)
      .filter((t): t is Tone => !!t);
    expect(tones.length).toBeGreaterThan(0);
    expect(layer.meshFor("muted").count).toBeGreaterThan(0);
    expect(tones.filter((t) => t === "danger" || t === "warning")).toEqual([]);
  });

  it("walls motion 7: every sin( rate in the motion builders is at most 6.2832 rad/s", () => {
    for (const f of ["impacts.ts", "holds.ts", "org-gates.ts"]) {
      const src = readFileSync(fileURLToPath(new URL(`./${f}`, import.meta.url)), "utf8");
      expect(src.length, f).toBeGreaterThan(0);
      for (const [, arg] of src.matchAll(/sin\(([^)]*)\)/g)) {
        // A rate is a number times a time; an argument with no time in it is an angle, not a rate.
        const rate = /^\s*([\d.]+)\s*\*\s*(?:t|sec|nowMs|now|age)\b/.exec(arg);
        if (rate) expect(Number(rate[1]), `${f}: sin(${arg})`).toBeLessThanOrEqual(6.2832);
        else expect(/\b(t|sec|nowMs|now|age|ms)\b/.test(arg), `${f}: sin(${arg})`).toBe(false);
      }
    }
  });
});
