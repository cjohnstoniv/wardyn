/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Allowed traffic as comets running out along the egress paths a sample showed it on (`live.sampled`), from the room
// through the door to the gate or inner node and on to the beacon. New comets follow the last beat's `live.allowedPerSec`, spent from a budget of
// COMET_BUDGET that refills at COMET_REFILL_PER_S; while `live` is unknown none start. A comet is a head and three
// trailing particles, each COMET_TRAIL_MS behind the one before. A comet is a transient effect with no end state, so
// when the scene is not animated (reduced motion, or no live stream) none is drawn, and a static arrow at each path's
// middle shows the way out instead. One comet InstancedMesh per tone, whose instances change every frame, so it is
// never frustum-culled; one arrows InstancedMesh, written only when the layout changes.
import { ConeGeometry, Group, InstancedMesh, Matrix4, Quaternion, SphereGeometry, Vector3 } from "three";
import type { RunScene, Tone } from "../walls-model";
import { materialFor } from "./materials";
import { type PathLine, type SceneLayout, sceneLayout } from "./paths";

/** At most this many comets start in a burst; how many are in flight follows the budget's refill. */
export const COMET_BUDGET = 8;
/** The budget's refill, in comets a second. */
export const COMET_REFILL_PER_S = 7;
/** The instance scale of a comet's head and of each trailing particle. */
export const COMET_SIZES = [0.8, 0.45, 0.35, 0.25] as const;
/** How far each particle runs behind the one before it. */
export const COMET_TRAIL_MS = 40;
/** How long one comet takes over its whole path. */
export const COMET_TRAVEL_MS = 2000;
/** A comet's whole life: its path, then the last trailing particle's lag. */
const COMET_SPAN_MS = COMET_TRAVEL_MS + (COMET_SIZES.length - 1) * COMET_TRAIL_MS;
/** Each tone's comet mesh holds every particle of the most comets one tone can have in flight: the opening budget
 *  plus one life's refill, rounded up (23 comets, 92 instances). */
export const COMET_CAPACITY = COMET_SIZES.length * Math.ceil(COMET_BUDGET + (COMET_REFILL_PER_S * COMET_SPAN_MS) / 1000);
/** The arrows mesh is one draw call. */
export const ARROW_DRAWS = 1;
const R = 0.0625;
const ARROW_TONE: Tone = "muted";
const ARROWS_INITIAL = 64;
const UP = new Vector3(0, 1, 0);

/** The budget after `dtS` seconds of refill, never above COMET_BUDGET. */
export function refillBudget(budget: number, dtS: number): number {
  return Math.min(COMET_BUDGET, budget + Math.max(0, dtS) * COMET_REFILL_PER_S);
}

/** The point a fraction `f` (0 to 1) of the way along a polyline. */
export function pointAlong(points: readonly Vector3[], f: number, out = new Vector3()): Vector3 {
  const lens: number[] = [];
  let total = 0;
  for (let i = 0; i + 1 < points.length; i++) {
    const l = points[i].distanceTo(points[i + 1]);
    lens.push(l);
    total += l;
  }
  if (!lens.length) return out.copy(points[0] ?? out);
  let d = Math.min(1, Math.max(0, f)) * total;
  for (let i = 0; i < lens.length; i++) {
    if (d <= lens[i] || i === lens.length - 1) return out.copy(points[i]).lerp(points[i + 1], lens[i] ? Math.min(1, d / lens[i]) : 1);
    d -= lens[i];
  }
  return out.copy(points[0] ?? out);
}

export interface TrafficLayer {
  group: Group;
  /** The comets that may still start now. */
  readonly budget: number;
  /** The tone's comet mesh, made on first use. */
  meshFor(tone: Tone): InstancedMesh;
  /** The one arrows mesh, which shows while the scene is not animated. */
  arrows(): InstancedMesh;
  /** One frame. Returns whether it wants another frame: only while animated with comets in flight. */
  update(scene: RunScene, nowMs: number, animate: boolean): boolean;
  dispose(): void;
}

interface Comet {
  nodeId: string;
  born: number;
}

export function createTraffic(mats: typeof materialFor = materialFor): TrafficLayer {
  const group = new Group();
  group.name = "traffic";
  const meshes = new Map<Tone, InstancedMesh>();
  const geometry = new SphereGeometry(R, 6, 4);
  const arrowGeometry = new ConeGeometry(0.2, 0.55, 10);
  const m = new Matrix4();
  const q = new Quaternion();
  const s = new Vector3();
  const at = new Vector3();
  const a = new Vector3();
  const b = new Vector3();

  const makeArrows = (capacity: number): InstancedMesh => {
    const mesh = new InstancedMesh(arrowGeometry, mats(ARROW_TONE, "solid"), capacity);
    mesh.name = "arrows";
    mesh.count = 0;
    mesh.visible = false;
    mesh.userData.tone = ARROW_TONE;
    mesh.userData.kind = "arrows";
    group.add(mesh);
    return mesh;
  };
  let arrows = makeArrows(ARROWS_INITIAL);
  let arrowsFor: SceneLayout | null = null;
  let cometLines: PathLine[] = [];
  let byId = new Map<string, PathLine>();

  let budget = COMET_BUDGET;
  let due = 0;
  let next = 0;
  let last: number | null = null;
  const comets: Comet[] = [];

  const meshFor = (tone: Tone): InstancedMesh => {
    let mesh = meshes.get(tone);
    if (!mesh) {
      mesh = new InstancedMesh(geometry, mats(tone, "glow"), COMET_CAPACITY);
      mesh.name = `comets:${tone}`;
      mesh.count = 0;
      mesh.frustumCulled = false;
      mesh.userData.tone = tone;
      meshes.set(tone, mesh);
      group.add(mesh);
    }
    return mesh;
  };

  // One arrow per drawn path, at its middle, its tip along the path's way out. A static mesh: its bounding sphere is
  // computed after every write.
  const writeArrows = (layout: SceneLayout) => {
    const lines = layout.lines;
    if (lines.length > arrows.instanceMatrix.count) {
      group.remove(arrows);
      arrows.dispose();
      const visible = arrows.visible;
      arrows = makeArrows(lines.length);
      arrows.visible = visible;
    }
    s.set(1, 1, 1);
    lines.forEach((l, i) => {
      pointAlong(l.points, 0.5, at);
      pointAlong(l.points, 0.501, b).sub(pointAlong(l.points, 0.499, a));
      if (b.lengthSq() === 0 && l.points.length > 1) b.subVectors(l.points[l.points.length - 1], l.points[0]);
      q.setFromUnitVectors(UP, b.lengthSq() ? b.normalize() : UP);
      arrows.setMatrixAt(i, m.compose(at, q, s));
    });
    arrows.count = lines.length;
    arrows.instanceMatrix.needsUpdate = true;
    arrows.computeBoundingSphere();
  };

  return {
    group,
    get budget() {
      return budget;
    },
    meshFor,
    arrows: () => arrows,
    update(scene, nowMs, animate) {
      const dtS = last === null ? 0 : Math.max(0, nowMs - last) / 1000;
      last = nowMs;
      budget = refillBudget(budget, dtS);

      const layout = sceneLayout(scene);
      if (layout !== arrowsFor) {
        arrowsFor = layout;
        writeArrows(layout);
        cometLines = layout.lines.filter((l) => l.comets);
        byId = new Map(cometLines.map((l) => [l.nodeId, l]));
      }
      for (const l of cometLines) meshFor(l.tone);

      if (!animate) {
        comets.length = 0;
        due = 0;
        for (const mesh of meshes.values()) {
          mesh.count = 0;
          mesh.visible = false;
        }
        arrows.visible = true;
        return false;
      }
      arrows.visible = false;

      // Start the comets this frame's traffic asks for, each one spending one from the budget; a request the budget
      // cannot take is dropped.
      const rate = scene.live && Number.isFinite(scene.live.allowedPerSec) && scene.live.allowedPerSec > 0 ? scene.live.allowedPerSec : 0;
      const ways = cometLines.filter((l) => scene.live?.sampled.includes(l.nodeId));
      due = ways.length ? Math.min(COMET_BUDGET, due + dtS * rate) : 0;
      while (due >= 1) {
        due -= 1;
        if (budget < 1) continue;
        budget -= 1;
        comets.push({ nodeId: ways[next++ % ways.length].nodeId, born: nowMs });
      }

      for (const mesh of meshes.values()) {
        mesh.count = 0;
        mesh.visible = true;
      }
      for (let i = comets.length - 1; i >= 0; i--) {
        const line = byId.get(comets[i].nodeId);
        if (!line || nowMs - comets[i].born > COMET_SPAN_MS) comets.splice(i, 1);
      }
      for (const c of comets) {
        const line = byId.get(c.nodeId)!;
        const mesh = meshFor(line.tone);
        COMET_SIZES.forEach((size, k) => {
          const f = (nowMs - c.born - k * COMET_TRAIL_MS) / COMET_TRAVEL_MS;
          if (f < 0 || f > 1) return;
          pointAlong(line.points, f, at);
          mesh.setMatrixAt(mesh.count++, m.compose(at, q.identity(), s.setScalar(size)));
        });
      }
      for (const mesh of meshes.values()) mesh.instanceMatrix.needsUpdate = true;
      return comets.length > 0;
    },
    dispose() {
      // Each mesh's own instance buffers, then the geometries they share. The materials are materialFor's.
      for (const mesh of meshes.values()) mesh.dispose();
      arrows.dispose();
      geometry.dispose();
      arrowGeometry.dispose();
    },
  };
}
