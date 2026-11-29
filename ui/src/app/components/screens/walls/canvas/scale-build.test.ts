/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The run scene's geometry budgets at the scale fixtures, with no renderer: drawables and triangles over the security
// scene at its caps, the wire unit scene (8 hosts a run) and the stress unit scene (500 hosts), each with the traffic
// and impact layers at full capacity. The timings are logged, never asserted.
import { InstancedMesh, Line, LineSegments, Mesh, type Group, type Object3D, Points } from "three";
import { describe, expect, it } from "vitest";
import { scaleFrame, scaleIds, scaleRunWalls, scaleTopology, scaleUnitEdges } from "../fixtures/scale";
import { applyFrame, buildRunModel, buildUnitRunModel, type RunScene } from "../walls-model";
import { createImpactLayer } from "./impacts";
import { sceneLayout } from "./paths";
import { buildGroups } from "./scene-groups";
import { createTraffic } from "./traffic";

const LIMIT_DRAWABLES = 130;
const LIMIT_TRIANGLES = 1_500_000;

const scenes = (): [string, RunScene][] => {
  const { first } = scaleTopology();
  const { unitRunId, adminUnitIds } = scaleIds();
  const run0 = first.runs.items.find((r) => r.id === unitRunId)!;
  const wire = (first.edges.run_host ?? []).filter((e) => e.run_id === unitRunId);
  return [
    ["security scale scene", buildRunModel(scaleRunWalls())],
    ["wire unit scene (8 hosts)", buildUnitRunModel(run0, first.units, wire, adminUnitIds)],
    ["stress unit scene (500 hosts)", buildUnitRunModel(run0, first.units, scaleUnitEdges(unitRunId), adminUnitIds)],
  ];
};

// A beat with one decision of every impact class, so every tone the projection's impacts can take is made.
const everyClass = (s: RunScene) => ({
  t: "2026-01-01T12:00:00.000Z",
  window_ms: 1000,
  runs: [
    {
      run_id: s.run.id,
      counters: { allowed: 3, refused: 2, guest: 0, held: 1, fault: 1, fidelity: 0, unclassified: 1 },
      hosts: [],
      samples: ["refused", "held", "fault", "unclassified"].map((c, i) => ({ id: `x${i}`, class: c })),
    },
  ],
});

/** The scene's groups plus the traffic and impact layers at full capacity: every per-tone mesh the scene's tones can
 *  create, as if all were visible at once. */
function fullCapacity(s: RunScene): Group[] {
  const traffic = createTraffic();
  for (const l of sceneLayout(s).lines) if (l.comets) traffic.meshFor(l.tone);
  const impacts = createImpactLayer({ width: 1280, height: 720 });
  for (const i of applyFrame(s, everyClass(s), 0).impacts) impacts.meshFor(i.tone);
  return [...buildGroups(s), traffic.group, impacts.group];
}

function objects(groups: Group[]): Object3D[] {
  const out: Object3D[] = [];
  for (const g of groups) g.traverse((o) => out.push(o));
  return out;
}

const isDrawable = (o: Object3D): boolean =>
  o instanceof Mesh || o instanceof Line || o instanceof LineSegments || o instanceof Points || o instanceof InstancedMesh;

/** Every Mesh, Line, LineSegments, Points and InstancedMesh in the groups; an InstancedMesh counts as one. */
const drawables = (groups: Group[]): number => objects(groups).filter(isDrawable).length;

/** The triangles the groups draw: an indexed mesh by its index count, else by its vertex count, times the instance count. */
function triangles(groups: Group[]): number {
  let n = 0;
  for (const o of objects(groups)) {
    if (!(o instanceof Mesh)) continue;
    const g = o.geometry;
    const per = (g.index ? g.index.count : g.getAttribute("position").count) / 3;
    n += o instanceof InstancedMesh ? per * o.count : per;
  }
  return n;
}

function measure(name: string, s: RunScene): { drawables: number; triangles: number } {
  const t0 = performance.now();
  const groups = fullCapacity(s);
  const ms = Math.round(performance.now() - t0);
  const m = { drawables: drawables(groups), triangles: triangles(groups) };
  console.log("perf", name, { ...m, ms });
  return m;
}

describe("the run scene at scale", () => {
  it("perf build 1: drawables at most 130", { timeout: 120_000 }, () => {
    for (const [name, s] of scenes()) {
      const { drawables: d } = measure(name, s);
      expect(d, `${name} draws ${d}`).toBeGreaterThan(0);
      expect(d, `${name} draws ${d}`).toBeLessThanOrEqual(LIMIT_DRAWABLES);
    }
  });

  it("perf build 2: triangles at most 1.5M", { timeout: 120_000 }, () => {
    for (const [name, s] of scenes()) {
      const { triangles: t } = measure(name, s);
      expect(t, `${name} draws ${t} triangles`).toBeGreaterThan(0);
      expect(t, `${name} draws ${t} triangles`).toBeLessThanOrEqual(LIMIT_TRIANGLES);
    }
  });

  it("perf build 3: frame applies", { timeout: 120_000 }, () => {
    for (const [name, start] of scenes()) {
      let scene = start;
      const runIds = [scene.run.id];
      for (let beat = 0; beat < 60; beat++) scene = applyFrame(scene, scaleFrame(beat, runIds), beat * 1000).scene;
      const { drawables: d, triangles: t } = measure(`${name} after 60 beats`, scene);
      expect(d, `${name} draws ${d}`).toBeLessThanOrEqual(LIMIT_DRAWABLES);
      expect(t, `${name} draws ${t} triangles`).toBeLessThanOrEqual(LIMIT_TRIANGLES);
    }
  });
});
