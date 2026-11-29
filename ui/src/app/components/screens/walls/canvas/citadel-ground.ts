/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's ground, the chamfered org wall, the keep, the unplaced queue's marker, the wall's gates and
// the stubs of the roads whose route is not reported.
import { BoxGeometry, ExtrudeGeometry, Group, Mesh, PlaneGeometry, Shape, Vector2, type BufferGeometry } from "three";
import { KEEP_NODE_ID, type OrgModel, ORG_NODE_ID, UNPLACED_QUEUE_ID, UNREPORTED_GATE } from "../org-model";
import type { Tone } from "../walls-model";
import { boxMatrix, type Instance, instancedOf, setInstances, unitBox } from "./buildings";
import { WALL_HEIGHT } from "./layout/flyin";
import type { CitadelLayout, Rect } from "./layout/citadel";
import { materialFor, type MaterialUse } from "./materials";

const GROUND_PAD = 24;
const GROUND_Y = -0.02;
const WALL_THICK = 0.6;
const KEEP_H = 3;
const KEEP_QUEUE_H = 0.4;
const GATE_W = 1;
const GATE_SPAN = 2.4;
const GATE_H = 3.2;
const STUB = 1.2;
const STUB_H = 1.4;

function mesh(geometry: BufferGeometry, tone: Tone, use: MaterialUse, nodeId: string, name: string): Mesh {
  const m = new Mesh(geometry, materialFor(tone, use));
  m.name = name;
  m.userData.tone = tone;
  m.userData.nodeId = nodeId;
  return m;
}

// The wall's outline, its four corners cut by `cut`. The shape's y is the world's -z, so that turning the extrusion
// upright puts the shape where the layout says.
function outline(r: Rect, cut: number): [number, number][] {
  const c = Math.max(0, Math.min(cut, (r.x2 - r.x1) / 4, (r.z2 - r.z1) / 4));
  return [
    [r.x1 + c, r.z1],
    [r.x2 - c, r.z1],
    [r.x2, r.z1 + c],
    [r.x2, r.z2 - c],
    [r.x2 - c, r.z2],
    [r.x1 + c, r.z2],
    [r.x1, r.z2 - c],
    [r.x1, r.z1 + c],
  ];
}

const shapeOf = (points: [number, number][]): Shape => new Shape(points.map(([x, z]) => new Vector2(x, -z)));

function wallGeometry(wall: CitadelLayout["wall"]): BufferGeometry {
  const t = WALL_THICK;
  const inner = { x1: wall.x1 + t, z1: wall.z1 + t, x2: wall.x2 - t, z2: wall.z2 - t };
  const outer = shapeOf(outline(wall, wall.cut));
  outer.holes.push(shapeOf(outline(inner, Math.max(0, wall.cut - t * 0.4))));
  const geometry = new ExtrudeGeometry(outer, { depth: WALL_HEIGHT, bevelEnabled: false });
  geometry.rotateX(-Math.PI / 2);
  return geometry;
}

/** The ground, the wall, the keep and its queue marker, the gates and the unreported-route stubs. */
export function buildGround(model: OrgModel, layout: CitadelLayout): Group {
  const group = new Group();
  group.name = "citadel-ground";
  const w = layout.wall;
  const plane = new PlaneGeometry(w.x2 - w.x1 + 2 * GROUND_PAD, w.z2 - w.z1 + 2 * GROUND_PAD);
  plane.rotateX(-Math.PI / 2);
  plane.translate((w.x1 + w.x2) / 2, GROUND_Y, (w.z1 + w.z2) / 2);
  group.add(mesh(plane, "border", "ground", "ground", "ground"));
  group.add(mesh(wallGeometry(w), "border", "solid", ORG_NODE_ID, "wall"));

  const k = layout.keep.rect;
  group.add(mesh(new BoxGeometry(k.x2 - k.x1, KEEP_H, k.z2 - k.z1).translate((k.x1 + k.x2) / 2, KEEP_H / 2, (k.z1 + k.z2) / 2), "foreground", "glass", KEEP_NODE_ID, "keep"));
  const q = layout.keep.queue;
  if (q) group.add(mesh(new BoxGeometry(q.x2 - q.x1, KEEP_QUEUE_H, q.z2 - q.z1).translate((q.x1 + q.x2) / 2, KEEP_QUEUE_H / 2, (q.z1 + q.z2) / 2), "muted", "solid", UNPLACED_QUEUE_ID, "queue:unplaced"));

  const geo = unitBox();
  const nodeOf = new Map(model.gates.map((g) => [g.id, g.nodeId]));
  const gates: Instance[] = [];
  for (const g of layout.gates) {
    const nodeId = nodeOf.get(g.id);
    if (nodeId) gates.push({ nodeId, matrix: boxMatrix(g.x - GATE_W / 2, g.z - GATE_SPAN / 2, g.x + GATE_W / 2, g.z + GATE_SPAN / 2, 0, GATE_H) });
  }
  if (gates.length) {
    const m = instancedOf(geo, "foreground", "solid", gates.length, "gates");
    setInstances(m, gates);
    group.add(m);
  }

  // A route that is not reported ends inside the wall: its trunk's last point gets a stub.
  const stubs: Instance[] = layout.roads
    .filter((r) => r.id.startsWith("trunk:") && r.gate === UNREPORTED_GATE)
    .map((r) => {
      const [x, z] = r.points[r.points.length - 1];
      return { nodeId: r.id, matrix: boxMatrix(x - STUB / 2, z - STUB / 2, x + STUB / 2, z + STUB / 2, 0, STUB_H) };
    });
  if (stubs.length) {
    const m = instancedOf(geo, "muted", "solid", stubs.length, "stubs");
    setInstances(m, stubs);
    group.add(m);
  }
  return group;
}
