/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Allowed traffic as comets running out along the egress paths, from the room through the door to the gate or inner
// node and on to the beacon. Their density follows the last beat's `live.allowedPerSec`; while `live` is unknown
// there are none. A comet is a transient effect with no end state, so when the scene is not animated (reduced
// motion, or no live stream) none is drawn. One InstancedMesh per tone; its instances change every frame, so it is
// never frustum-culled.
import { Group, InstancedMesh, Matrix4, SphereGeometry, Vector3 } from "three";
import type { RunScene, Tone } from "../walls-model";
import { materialFor } from "./materials";
import { type PathLine, sceneLayout } from "./paths";

export const COMETS_MAX = 64;
/** How long one comet takes over its whole path. */
export const COMET_TRAVEL_MS = 2000;
const R = 0.05;

/** The comets in flight for a beat's rate: one per allowed request still on its way, at most COMETS_MAX. */
export function cometCount(live: RunScene["live"]): number {
  if (!live || !(live.allowedPerSec > 0)) return 0;
  return Math.min(COMETS_MAX, Math.ceil((live.allowedPerSec * COMET_TRAVEL_MS) / 1000));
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
  /** The tone's comet mesh, made on first use. */
  meshFor(tone: Tone): InstancedMesh;
  /** One frame. Returns whether it wants another frame: only while animated with comets in flight. */
  update(scene: RunScene, nowMs: number, animate: boolean): boolean;
  dispose(): void;
}

export function createTraffic(mats: typeof materialFor = materialFor): TrafficLayer {
  const group = new Group();
  group.name = "traffic";
  const meshes = new Map<Tone, InstancedMesh>();
  const geometry = new SphereGeometry(R, 6, 4);
  const m = new Matrix4();
  const at = new Vector3();

  const meshFor = (tone: Tone): InstancedMesh => {
    let mesh = meshes.get(tone);
    if (!mesh) {
      mesh = new InstancedMesh(geometry, mats(tone, "glow"), COMETS_MAX);
      mesh.name = `comets:${tone}`;
      mesh.count = 0;
      mesh.frustumCulled = false;
      mesh.userData.tone = tone;
      meshes.set(tone, mesh);
      group.add(mesh);
    }
    return mesh;
  };

  return {
    group,
    meshFor,
    update(scene, nowMs, animate) {
      for (const mesh of meshes.values()) mesh.count = 0;
      const lines: PathLine[] = sceneLayout(scene).lines.filter((l) => l.comets);
      const n = animate && lines.length ? cometCount(scene.live) : 0;
      for (let i = 0; i < n; i++) {
        const line = lines[Math.floor((i * lines.length) / n) % lines.length];
        const mesh = meshFor(line.tone);
        const f = (nowMs / COMET_TRAVEL_MS + i / n) % 1;
        pointAlong(line.points, f, at);
        mesh.setMatrixAt(mesh.count++, m.makeTranslation(at.x, at.y, at.z));
      }
      for (const mesh of meshes.values()) mesh.instanceMatrix.needsUpdate = true;
      return n > 0;
    },
    dispose() {
      // Each mesh's own instance buffers, then the geometry they share. The materials are materialFor's.
      for (const mesh of meshes.values()) mesh.dispose();
      geometry.dispose();
    },
  };
}
