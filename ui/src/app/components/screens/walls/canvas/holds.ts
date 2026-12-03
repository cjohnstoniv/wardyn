/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's pending approvals: one amber lintel standing at the exit door, labelled with the count. The wire has no
// expiry, so there is no countdown. While animated the lintel pulses at no more than 1 Hz; otherwise it stands still.
// The gate iris in the doorway closes while the hold stands and opens again when it resolves. Its tween lives here,
// keyed by projection and run, not on a mesh: a rebuilt scene continues it, and it can open after the hold is gone.
import { BoxGeometry, Group, InstancedMesh, Matrix4, type Object3D, RingGeometry } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { RunScene, Tone } from "../walls-model";
import { pulseLevel } from "./flash-scheduler";
import type { materialFor } from "./materials";
import { doorPoint } from "./paths";
import { DOOR_GAP, labelAnchor, tonedMesh } from "./rooms";

const LINTEL = { h: 0.1, d: 0.1, above: 0.75, out: 0.25 };
const PULSE = 0.25;

export const IRIS_DRAWS = 1;
export const IRIS_MS = 300;
export const IRIS_OPEN = 1;
export const IRIS_CLOSED = 0.2;
// Just outside the door's plane, so the ring is not inside the wall panels.
const IRIS_OUT = 0.05;

/** Cubic in-out on 0..1; `t` is clamped. */
export function easeInOut(t: number): number {
  const c = Number.isFinite(t) ? Math.min(1, Math.max(0, t)) : 0;
  return c < 0.5 ? 4 * c * c * c : 1 - (-2 * c + 2) ** 3 / 2;
}

interface IrisTween {
  held: boolean;
  start: number;
  /** The aperture when the tween started. */
  from: number;
  tone: Tone;
  /** Open with no hold: the next scene builds no iris. */
  rest: boolean;
}

// ponytail: one small entry per run seen this session, never pruned; prune by age if sessions grow long.
const irises = new Map<string, IrisTween>();
const irisKey = (scene: RunScene): string => `${scene.projection}:${scene.run.id}`;

function apertureOf(t: IrisTween, nowMs: number): number {
  const to = t.held ? IRIS_CLOSED : IRIS_OPEN;
  const u = (nowMs - t.start) / IRIS_MS;
  return u >= 1 ? to : t.from + (to - t.from) * easeInOut(u);
}

function buildIris(scene: RunScene, mats: typeof materialFor): InstancedMesh | null {
  const key = irisKey(scene);
  const hold = scene.holds[0];
  const known = irises.get(key);
  const tone = hold ? hold.tone : known && !known.rest ? known.tone : undefined;
  if (!tone) return null;
  const mesh = new InstancedMesh(new RingGeometry(0.35, 0.55, 6), mats(tone, "glow"), 1);
  mesh.name = "holds:iris";
  mesh.count = 0;
  mesh.visible = false;
  mesh.frustumCulled = false;
  mesh.userData.tone = tone;
  mesh.userData.kind = "iris";
  mesh.userData.irisKey = key;
  mesh.userData.held = !!hold;
  const door = doorPoint(scene);
  mesh.position.set(door.x, door.y, door.z + IRIS_OUT);
  return mesh;
}

const irisMatrix = new Matrix4();

// One frame of the iris. Returns whether its tween is still moving.
function updateIris(mesh: InstancedMesh, nowMs: number, animate: boolean): boolean {
  const key = mesh.userData.irisKey as string;
  const held = mesh.userData.held === true;
  let t = irises.get(key);
  // First sight: open, so a standing hold closes it.
  if (!t) {
    t = { held: false, start: nowMs, from: IRIS_OPEN, tone: mesh.userData.tone as Tone, rest: true };
    irises.set(key, t);
  }
  if (t.held !== held) {
    t.from = apertureOf(t, nowMs);
    t.held = held;
    t.start = nowMs;
  }
  if (held) t.tone = mesh.userData.tone as Tone;
  if (!animate) t.from = held ? IRIS_CLOSED : IRIS_OPEN;
  const a = apertureOf(t, nowMs);
  t.rest = !held && a === IRIS_OPEN;
  mesh.count = t.rest ? 0 : 1;
  mesh.visible = mesh.count > 0;
  if (mesh.count) {
    mesh.setMatrixAt(0, irisMatrix.makeScale(a, a, a));
    mesh.instanceMatrix.needsUpdate = true;
  }
  return animate && a !== (held ? IRIS_CLOSED : IRIS_OPEN);
}

export function buildHolds(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "holds";
  const door = doorPoint(scene);
  for (const n of scene.holds) {
    const tone = n.tone;
    const mesh = tonedMesh(new BoxGeometry(DOOR_GAP + 0.2, LINTEL.h, LINTEL.d), tone, mats(tone, "solid"));
    mesh.position.set(door.x, door.y + LINTEL.above, door.z + LINTEL.out);
    mesh.userData.nodeId = n.id;
    mesh.userData.pulse = true;
    mesh.add(labelAnchor(C.HOLD_MARK(n.wait ?? "", Math.max(0, (n.count ?? 1) - 1)), n.idn, 0, LINTEL.h + 0.15, 0, n.id));
    g.add(mesh);
  }
  const iris = buildIris(scene, mats);
  if (iris) g.add(iris);
  return g;
}

/** One frame of the holds. Animated, each lintel pulses and the iris tweens; not animated, both draw their end
 *  state, standing still. Returns whether it wants another frame. */
export function updateHolds(groups: readonly Group[], nowMs: number, animate: boolean): boolean {
  let any = false;
  const s = animate ? 1 + PULSE * pulseLevel(nowMs) : 1;
  for (const g of groups) {
    g.traverse((o: Object3D) => {
      if (o.userData.kind === "iris" && o instanceof InstancedMesh) {
        if (updateIris(o, nowMs, animate)) any = true;
        return;
      }
      if (o.userData.pulse !== true) return;
      any = true;
      o.scale.set(s, s, s);
    });
  }
  return animate && any;
}
