/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's roads: one merged ribbon mesh for the served roads and one, dashed, for the roads whose
// route is not reported, and the dots that run along a building's road while it has live traffic. A ribbon's width
// follows the traffic the road carries; a hit on a ribbon names its road through the quad it landed on.
import { BufferAttribute, BufferGeometry, Group, type InstancedMesh, Matrix4, Mesh, Quaternion, Vector3 } from "three";
import { type OrgBeat, type OrgModel, UNREPORTED_GATE } from "../org-model";
import type { Tone } from "../walls-model";
import { type Instance, instancedOf, setInstances, unitBox } from "./buildings";
import type { CitadelLayout } from "./layout/citadel";
import { materialFor } from "./materials";

export const DOT_CAPACITY = 400;

const RIBBON_Y = 0.06;
const DOT_Y = 0.2;
const DOT = 0.5;
const MIN_WIDTH = 0.25;
const WIDTH_SPAN = 0.75;
// A dashed road draws every other piece of this length.
const PIECE = 1;
const MAX_DOTS_PER_BUILDING = 6;
const DOT_SPEED = 6;

type Point = [number, number];

interface Ribbon {
  position: number[];
  index: number[];
  ids: string[];
}

// One quad along a -> b, `w` wide, wound so its face looks up.
function quad(r: Ribbon, id: string, a: Point, b: Point, w: number): void {
  const dx = b[0] - a[0];
  const dz = b[1] - a[1];
  const len = Math.hypot(dx, dz);
  if (!(len > 0) || !Number.isFinite(len)) return;
  const nx = (-dz / len) * (w / 2);
  const nz = (dx / len) * (w / 2);
  const at = r.position.length / 3;
  r.position.push(a[0] + nx, RIBBON_Y, a[1] + nz, a[0] - nx, RIBBON_Y, a[1] - nz, b[0] - nx, RIBBON_Y, b[1] - nz, b[0] + nx, RIBBON_Y, b[1] + nz);
  r.index.push(at, at + 2, at + 1, at, at + 3, at + 2);
  r.ids.push(id);
}

function along(r: Ribbon, id: string, points: Point[], w: number, dashed: boolean): void {
  for (let i = 0; i + 1 < points.length; i++) {
    const a = points[i];
    const b = points[i + 1];
    if (!dashed) {
      quad(r, id, a, b, w);
      continue;
    }
    const len = Math.hypot(b[0] - a[0], b[1] - a[1]);
    for (let s = 0; s < len; s += 2 * PIECE) {
      const e = Math.min(s + PIECE, len);
      const at = (d: number): Point => [a[0] + ((b[0] - a[0]) * d) / len, a[1] + ((b[1] - a[1]) * d) / len];
      quad(r, id, at(s), at(e), w);
    }
  }
}

function ribbonMesh(r: Ribbon, tone: Tone, dashed: boolean): Mesh {
  const geometry = new BufferGeometry();
  geometry.setAttribute("position", new BufferAttribute(new Float32Array(r.position), 3));
  geometry.setIndex(new BufferAttribute(new Uint32Array(r.index), 1));
  const mesh = new Mesh(geometry, materialFor(tone, "solid"));
  mesh.name = dashed ? `roads:${tone}:dashed` : `roads:${tone}`;
  mesh.userData.tone = tone;
  mesh.userData.quadNodeIds = r.ids;
  return mesh;
}

/** The roads group: the ribbons, and the dots mesh, empty (`dotsMesh`). */
export function buildRoads(model: OrgModel, layout: CitadelLayout): Group {
  const group = new Group();
  group.name = "citadel-roads";
  const weightOf = new Map(model.buildings.map((b) => [b.key, b.weight]));
  const weight = (road: CitadelLayout["roads"][number]): number => road.from.reduce((sum, k) => sum + (weightOf.get(k) ?? 0), 0);
  const widest = Math.max(1, ...layout.roads.map(weight));
  const served: Ribbon = { position: [], index: [], ids: [] };
  const unreported: Ribbon = { position: [], index: [], ids: [] };
  for (const road of layout.roads) {
    const w = MIN_WIDTH + (WIDTH_SPAN * weight(road)) / widest;
    if (road.gate === UNREPORTED_GATE) along(unreported, road.id, road.points, w, true);
    else along(served, road.id, road.points, w, false);
  }
  if (served.ids.length) group.add(ribbonMesh(served, "cyan", false));
  if (unreported.ids.length) group.add(ribbonMesh(unreported, "muted", true));
  const dots = instancedOf(unitBox(), "cyan", "glow", DOT_CAPACITY, "roads:dots");
  dots.frustumCulled = false;
  // One record per dot the mesh can show, matrices included: `placeDots` rewrites them in place every frame.
  dots.userData.dotPool = Array.from({ length: DOT_CAPACITY }, (): Instance => ({ nodeId: "", matrix: new Matrix4() }));
  group.add(dots);
  group.userData.dots = dots;
  return group;
}

/** The roads group's dots mesh. */
export const dotsMesh = (group: Group): InstancedMesh => group.userData.dots as InstancedMesh;

interface Route {
  points: Point[];
  length: number;
}

// Each building's route to its gate: its spur, then its trunk from where the spur joins. Built once per layout.
const routes = new WeakMap<CitadelLayout, Map<string, Route>>();

function routesOf(layout: CitadelLayout): Map<string, Route> {
  let map = routes.get(layout);
  if (map) return map;
  map = new Map();
  const trunkOf = new Map<string, Point[]>();
  for (const r of layout.roads) if (r.id.startsWith("trunk:")) for (const k of r.from) trunkOf.set(`${k}|${r.gate}`, r.points);
  for (const r of layout.roads) {
    if (!r.id.startsWith("spur:")) continue;
    const trunk = trunkOf.get(`${r.from[0]}|${r.gate}`);
    const points = trunk ? [...r.points, ...trunk.slice(1)] : r.points;
    let length = 0;
    for (let i = 0; i + 1 < points.length; i++) length += Math.hypot(points[i + 1][0] - points[i][0], points[i + 1][1] - points[i][1]);
    map.set(r.from[0], { points, length });
  }
  routes.set(layout, map);
  return map;
}

const at: Point = [0, 0];
const dotAt = new Vector3();
const dotScale = new Vector3(DOT, DOT, DOT);
const noTurn = new Quaternion();

// The point `d` along the route, written into `out`.
function pointAt(route: Route, d: number, out: Point): void {
  let left = d;
  for (let i = 0; i + 1 < route.points.length; i++) {
    const a = route.points[i];
    const b = route.points[i + 1];
    const len = Math.hypot(b[0] - a[0], b[1] - a[1]);
    if (left <= len && len > 0) {
      out[0] = a[0] + ((b[0] - a[0]) * left) / len;
      out[1] = a[1] + ((b[1] - a[1]) * left) / len;
      return;
    }
    left -= len;
  }
  const end = route.points[route.points.length - 1];
  out[0] = end[0];
  out[1] = end[1];
}

/** Puts a building's dots on its road: a busier building gets more, up to MAX_DOTS_PER_BUILDING, spread along the
 *  route and moving with `tMs`. A null `live` (no beat, or a stale one) shows none. */
export function placeDots(mesh: InstancedMesh, layout: CitadelLayout, model: OrgModel, live: OrgBeat["live"] | null, tMs: number): void {
  const pool = mesh.userData.dotPool as Instance[];
  let count = 0;
  if (live) {
    const byKey = routesOf(layout);
    const buildings = model.buildings;
    for (let bi = 0; bi < buildings.length; bi++) {
      const b = buildings[bi];
      const v = live[b.key];
      const route = byKey.get(b.key);
      if (!route || !(route.length > 0) || typeof v !== "number" || !(v > 0)) continue;
      const n = Math.min(MAX_DOTS_PER_BUILDING, 1 + Math.floor(Math.log2(1 + v)));
      const shift = (bi % 7) / 7;
      for (let i = 0; i < n && count < DOT_CAPACITY; i++) {
        const phase = (((tMs * DOT_SPEED) / 1000 / route.length + i / n + shift) % 1 + 1) % 1;
        pointAt(route, phase * route.length, at);
        const dot = pool[count++];
        dot.nodeId = b.nodeId;
        dot.matrix.compose(dotAt.set(at[0], DOT_Y, at[1]), noTurn, dotScale);
      }
    }
  }
  setInstances(mesh, pool, count);
}
