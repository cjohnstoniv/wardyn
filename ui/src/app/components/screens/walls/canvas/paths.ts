/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The ways out, and where everything past the door stands. sceneLayout places the door point, the corridor's end, the
// gates in the org wall, the inner terrace and each path's polyline: room → exit door → its gate or inner node (a
// hairpin runs out to its gate and back in), or → the org exit in the unit view, and on to a beacon beyond a gate.
// Every segment of one (class, tone) is one LineSegments whose `userData.segmentNodeIds` holds a node id per segment,
// so a raycast hit's `index` maps to `segmentNodeIds[Math.floor(index / 2)]`. Dashes are drawn as segments too.
import { BufferGeometry, CylinderGeometry, Float32BufferAttribute, Group, InstancedMesh, LineSegments, Matrix4, Quaternion, SphereGeometry, Vector3 } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import { DOOR_ID, type RunScene, type SceneNode, type Tone } from "../walls-model";
import type { materialFor } from "./materials";
import { DOOR_GAP, floorOf, labelAnchor, WALL_HALF } from "./rooms";
import { stratumZ } from "./wall-strata";

/** The exit door's `door` anchor height above the floor (exit-door.ts: half the door's height). */
export const DOOR_MID = 0.6;
const ROOM_FRONT = 1;
const PATH_Y = 0.5;
const ORG_WALL_GAP = 3;
const GATE_STEP = 1.1;
const INNER = { x: 3, step: 0.9, dz: 1.4 };
const BEACON = { beyond: 1.2, step: 0.3, r: 0.06 };
/** A cyan beacon is an open six-sided beam standing on the ground: its scale, and the height of its middle. */
const BEAM = { scale: new Vector3(0.08, 3.4, 0.08), y: 1.7 };

/** A line's class, which sets its dash: egress is solid, a "may go here" fan dashed, a struck stub dotted. */
export type PathClass = "egress" | "fan" | "struck";
export const DASH: Record<PathClass, { on: number; off: number } | null> = {
  egress: null,
  fan: { on: 0.12, off: 0.12 },
  struck: { on: 0.05, off: 0.07 },
};

export interface PathLine {
  nodeId: string;
  cls: PathClass;
  tone: Tone;
  points: Vector3[];
  /** Allowed traffic runs along it. */
  comets: boolean;
}

export interface SceneLayout {
  /** Where impacts land: the exit door's `door` anchor. */
  door: Vector3;
  corridorZ: number;
  orgZ: number;
  /** Gates, the folded cluster, inner nodes and the org exit. */
  nodes: Map<string, Vector3>;
  clusterWidth: number;
  lines: PathLine[];
  /** Each path's last point, where a failure's broken ring lands. */
  ends: Map<string, Vector3>;
  beacons: { nodeId: string; tone: Tone; at: Vector3 }[];
}

const layouts = new WeakMap<RunScene, SceneLayout>();

/** The exit door's `door` anchor, which every door impact lands on. */
export function doorPoint(scene: RunScene): Vector3 {
  return new Vector3(0, floorOf(scene) + DOOR_MID, WALL_HALF);
}

/** The scene's positions past the door, computed once per scene object. */
export function sceneLayout(scene: RunScene): SceneLayout {
  const cached = layouts.get(scene);
  if (cached) return cached;
  const door = doorPoint(scene);
  const corridorZ = stratumZ(scene.strata.length) + 0.5;
  const orgZ = corridorZ + ORG_WALL_GAP;
  const nodes = new Map<string, Vector3>();

  // The gates side by side in the org wall; the folded cluster spans its proxies' places.
  const slots = scene.gates.filter((g) => g.kind === "gate");
  slots.forEach((g, i) => nodes.set(g.id, new Vector3((i - (slots.length - 1) / 2) * GATE_STEP, PATH_Y, orgZ)));
  let clusterWidth = 0;
  for (const c of scene.gates.filter((g) => g.kind === "gate_cluster")) {
    const xs = slots.filter((g) => g.group === c.id).map((g) => nodes.get(g.id)!.x);
    if (!xs.length) continue;
    nodes.set(c.id, new Vector3((Math.min(...xs) + Math.max(...xs)) / 2, PATH_Y, orgZ));
    clusterWidth = Math.max(...xs) - Math.min(...xs) + GATE_STEP * 0.6;
  }
  for (const e of scene.exits) if (e.kind === "org_exit") nodes.set(e.id, new Vector3(0, PATH_Y, orgZ));
  scene.inner.forEach((n, i) => nodes.set(n.id, new Vector3(INNER.x + i * INNER.step, PATH_Y, corridorZ + INNER.dz)));

  // The drawn ways out: every path, and every exit with no path of its own (a host found while the run ran).
  const labels = new Set(scene.paths.map((p) => p.label));
  const ways: SceneNode[] = [...scene.paths, ...scene.exits.filter((e) => e.kind === "exit" && !labels.has(e.label))];
  const perTarget = new Map<string, number>();
  for (const w of ways) if (w.to && nodes.has(w.to)) perTarget.set(w.to, (perTarget.get(w.to) ?? 0) + 1);
  const seenAt = new Map<string, number>();

  const lines: PathLine[] = [];
  const ends = new Map<string, Vector3>();
  const beacons: SceneLayout["beacons"] = [];
  ways.forEach((w, i) => {
    const sx = ways.length > 1 ? (i / (ways.length - 1) - 0.5) * DOOR_GAP * 0.7 : 0;
    const room = new Vector3(sx * 0.5, door.y, ROOM_FRONT);
    const atDoor = new Vector3(sx, door.y, door.z);
    const out = new Vector3(sx, PATH_Y, corridorZ);
    const fan = !!w.tags?.some((t) => t === C.MAY_GO_HERE || t === C.MAY_GO_HERE_ALLOW_ALL);
    const target = w.to && w.to !== DOOR_ID ? nodes.get(w.to) : undefined;
    const via = w.via ? nodes.get(w.via) : undefined;
    let points: Vector3[];
    if (!target) points = fan ? [atDoor, out] : [room, atDoor];
    else points = [...(fan ? [] : [room]), atDoor, out, ...(via ? [via.clone()] : []), target.clone()];
    // A path that ends on a gate or the org exit goes on to its destination's beacon; an inner node is its own.
    const toGate = target && !scene.inner.some((n) => n.id === w.to);
    if (toGate && !fan && w.to) {
      const k = seenAt.get(w.to) ?? 0;
      seenAt.set(w.to, k + 1);
      const m = perTarget.get(w.to) ?? 1;
      const cols = Math.ceil(Math.sqrt(m));
      const at = new Vector3(target.x + ((k % cols) - (cols - 1) / 2) * BEACON.step, PATH_Y, orgZ + BEACON.beyond + Math.floor(k / cols) * BEACON.step);
      points.push(at);
      beacons.push({ nodeId: w.id, tone: w.tone, at });
    }
    lines.push({ nodeId: w.id, cls: fan ? "fan" : "egress", tone: w.tone, points, comets: !fan && !!target });
    ends.set(w.id, points[points.length - 1]);
  });

  // An exit drawn by its path ends where that path does, so a failure the model puts on the exit lands there too.
  for (const e of scene.exits) {
    const p = e.kind === "exit" && !ends.has(e.id) ? scene.paths.find((x) => x.label === e.label) : undefined;
    const end = p && ends.get(p.id);
    if (end) ends.set(e.id, end);
  }

  const layout: SceneLayout = { door, corridorZ, orgZ, nodes, clusterWidth, lines, ends, beacons };
  layouts.set(scene, layout);
  return layout;
}

function dashed(a: Vector3, b: Vector3, dash: { on: number; off: number } | null): [Vector3, Vector3][] {
  if (!dash) return [[a, b]];
  const len = a.distanceTo(b);
  const out: [Vector3, Vector3][] = [];
  for (let s = 0; s < len; s += dash.on + dash.off) out.push([a.clone().lerp(b, s / len), a.clone().lerp(b, Math.min(len, s + dash.on) / len)]);
  return out;
}

/** One LineSegments for lines of one class and tone, with one node id per segment. */
export function lineSegments(lines: { nodeId: string; points: Vector3[] }[], tone: Tone, cls: PathClass, mats: typeof materialFor): LineSegments {
  const pos: number[] = [];
  const ids: string[] = [];
  for (const l of lines) {
    for (let i = 0; i + 1 < l.points.length; i++) {
      for (const [a, b] of dashed(l.points[i], l.points[i + 1], DASH[cls])) {
        pos.push(a.x, a.y, a.z, b.x, b.y, b.z);
        ids.push(l.nodeId);
      }
    }
  }
  const geometry = new BufferGeometry();
  geometry.setAttribute("position", new Float32BufferAttribute(pos, 3));
  const seg = new LineSegments(geometry, mats(tone, "line"));
  seg.name = `paths:${cls}:${tone}`;
  seg.userData.tone = tone;
  seg.userData.segmentNodeIds = ids;
  return seg;
}

export function buildPaths(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "paths";
  const layout = sceneLayout(scene);
  const byKey = new Map<string, PathLine[]>();
  for (const l of layout.lines) {
    const key = `${l.cls}:${l.tone}`;
    byKey.set(key, [...(byKey.get(key) ?? []), l]);
  }
  for (const lines of byKey.values()) g.add(lineSegments(lines, lines[0].tone, lines[0].cls, mats));

  // The beacons: one InstancedMesh per tone; a cyan beacon is a beam, any other tone a small sphere at the path's end.
  // Its matrices are set before the first render and its bounding sphere computed from them, so it is neither culled
  // nor missed by a raycast.
  const byTone = new Map<Tone, SceneLayout["beacons"]>();
  for (const b of layout.beacons) byTone.set(b.tone, [...(byTone.get(b.tone) ?? []), b]);
  const m = new Matrix4();
  const q = new Quaternion();
  const p = new Vector3();
  for (const [tone, list] of byTone) {
    const beam = tone === "cyan";
    const geometry = beam ? new CylinderGeometry(1, 1, 1, 6, 1, true) : new SphereGeometry(BEACON.r, 8, 6);
    const mesh = new InstancedMesh(geometry, mats(tone, "glow"), list.length);
    mesh.name = `beacons:${tone}`;
    list.forEach((b, i) =>
      mesh.setMatrixAt(i, beam ? m.compose(p.set(b.at.x, BEAM.y, b.at.z), q, BEAM.scale) : m.makeTranslation(b.at.x, b.at.y, b.at.z)),
    );
    mesh.instanceMatrix.needsUpdate = true;
    mesh.computeBoundingSphere();
    mesh.userData.tone = tone;
    mesh.userData.instanceNodeIds = list.map((b) => b.nodeId);
    g.add(mesh);
  }

  // A label per drawn way out, at its end; the overlay shows the first ones and the inspector the rest.
  for (const w of [...scene.paths, ...scene.exits]) {
    const end = layout.ends.get(w.id);
    if (end) g.add(labelAnchor(w.label, w.idn, end.x, end.y + 0.15, end.z, w.id));
  }
  return g;
}
