/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's buildings: plates, lamps, floors, rooms, chips, queues, ticks and marks, each tone of each
// class its own InstancedMesh. Every mesh is built with room for its whole class, so moving an instance between tone
// meshes (a pool highlight) or filling the marks never changes the drawables count. `setInstances` is the only code
// that writes instances: it keeps the count, the bounding sphere (frustum culling and raycasting reuse it) and the
// node ids in step.
import { BoxGeometry, type BufferGeometry, Group, InstancedMesh, Matrix4, Quaternion, Vector3 } from "three";
import { type BuildingForm, type OrgBeat, type OrgModel, queueNodeId, tickTone } from "../org-model";
import type { Tone } from "../walls-model";
import type { CitadelLayout, Rect } from "./layout/citadel";
import { materialFor, type MaterialUse } from "./materials";

export const PLATE_H = 0.3;
export const FLOOR_H = 0.2;
export const ROOM_LIVE_H = 2.2;
export const ROOM_ENDED_H = 1.0;
/** The most marks one tone shows, and how long a mark stays: an older mark is dropped, so a quiet canvas rests. */
export const MARK_CAPACITY = 64;
export const MARK_LIFE_MS = 10_000;

const PLINTH_H = 0.3;
const PLINTH_GROW = 0.15;
const CHIP_H = 1.2;
const QUEUE_H = 0.4;
const TICK = 0.5;
const LAMP = 0.7;
const MARK = 0.8;
const MARK_Y = 3.1;
const FLOOR_TOP = PLATE_H + FLOOR_H;
// A room's footprint by shape, as a fraction of its cell's depth: a fence is a thin line of posts, a wall a slab.
const SHAPE_DEPTH: Record<string, number> = { vault: 1, wall: 0.5, fence: 0.25 };
const SHAPES = ["vault", "wall", "fence"] as const;
type Shape = (typeof SHAPES)[number];

export interface Instance {
  nodeId: string;
  matrix: Matrix4;
}

const identity = new Quaternion();

/** A box standing on the ground plane: the rectangle's footprint, from `y0` up by `h`. For the unit box of `unitBox`. */
export function boxMatrix(x1: number, z1: number, x2: number, z2: number, y0: number, h: number): Matrix4 {
  return new Matrix4().compose(new Vector3((x1 + x2) / 2, y0, (z1 + z2) / 2), identity, new Vector3(x2 - x1, h, z2 - z1));
}

export const rectMatrix = (r: Rect, y0: number, h: number): Matrix4 => boxMatrix(r.x1, r.z1, r.x2, r.z2, y0, h);

/** A 1x1x1 box whose base is at y = 0, for an InstancedMesh of boxes. */
export function unitBox(): BufferGeometry {
  return new BoxGeometry(1, 1, 1).translate(0, 0.5, 0);
}

/** An empty InstancedMesh with room for `capacity` instances. */
export function instancedOf(geometry: BufferGeometry, tone: Tone, use: MaterialUse, capacity: number, name: string): InstancedMesh {
  const mesh = new InstancedMesh(geometry, materialFor(tone, use), capacity);
  mesh.count = 0;
  mesh.name = name;
  mesh.userData.tone = tone;
  mesh.userData.instanceNodeIds = [];
  return mesh;
}

/** The one writer of instances: the first `count` items (all of them by default); items past the mesh's capacity are
 *  dropped. The node id list is rewritten in place, so a caller that reuses its items allocates nothing. */
export function setInstances(mesh: InstancedMesh, items: Instance[], count = items.length): void {
  const n = Math.min(count, items.length, mesh.instanceMatrix.count);
  const ids = mesh.userData.instanceNodeIds as string[];
  ids.length = n;
  for (let i = 0; i < n; i++) {
    mesh.setMatrixAt(i, items[i].matrix);
    ids[i] = items[i].nodeId;
  }
  mesh.count = n;
  mesh.instanceMatrix.needsUpdate = true;
  mesh.computeBoundingSphere();
}

interface FloorRec {
  nodeId: string;
  key: string;
  matrix: Matrix4;
}

interface RoomRec {
  nodeId: string;
  floorKey: string;
  shape: Shape;
  tone: Tone;
  matrix: Matrix4;
  plinth: Matrix4 | null;
}

interface BuildingsState {
  meshes: Record<string, InstancedMesh>;
  floors: FloorRec[];
  rooms: RoomRec[];
}

const stateOf = (group: Group): BuildingsState => group.userData.state as BuildingsState;

// A room's footprint: the cell for a vault, a centred band for a wall or a fence.
function footprint(r: Rect, shape: Shape): Rect {
  const mid = (r.z1 + r.z2) / 2;
  const half = ((r.z2 - r.z1) * SHAPE_DEPTH[shape]) / 2;
  return { x1: r.x1, x2: r.x2, z1: mid - half, z2: mid + half };
}

const grown = (r: Rect, g: number): Rect => ({ x1: r.x1 - g, z1: r.z1 - g, x2: r.x2 + g, z2: r.z2 + g });

function add<K>(m: Map<K, Instance[]>, k: K, it: Instance): void {
  const list = m.get(k);
  if (list) list.push(it);
  else m.set(k, [it]);
}

/** Every building, floor, room, chip, queue marker, tick and mark mesh of the organisation scene. */
export function buildBuildings(model: OrgModel, layout: CitadelLayout): Group {
  const group = new Group();
  group.name = "citadel-buildings";
  const geo = unitBox();
  const meshes: Record<string, InstancedMesh> = {};
  const make = (key: string, tone: Tone, use: MaterialUse, capacity: number): InstancedMesh => {
    const mesh = instancedOf(geo, tone, use, capacity, key);
    meshes[key] = mesh;
    group.add(mesh);
    return mesh;
  };

  const placed = new Map(layout.buildings.map((b) => [b.key, b]));
  const plates = new Map<BuildingForm, Instance[]>();
  const lamps = new Map<Tone, Instance[]>();
  const chips: Instance[] = [];
  const queues: Instance[] = [];
  const ticks = new Map<Tone, Instance[]>();
  const floors: FloorRec[] = [];
  const rooms: RoomRec[] = [];
  const tick = (nodeId: string, top: number, r: Rect, cls: "refused" | "held"): void => {
    const x = cls === "refused" ? r.x2 - TICK - 0.2 : r.x1 + 0.2;
    add(ticks, tickTone(model.projection, cls), { nodeId, matrix: boxMatrix(x, r.z1 + 0.1, x + TICK, r.z1 + 0.1 + TICK, top, TICK) });
  };

  for (const b of model.buildings) {
    const lb = placed.get(b.key);
    if (!lb) continue;
    add(plates, b.form, { nodeId: b.nodeId, matrix: rectMatrix(lb.rect, 0, PLATE_H) });
    if (b.lamp) add(lamps, b.lamp.tone, { nodeId: b.nodeId, matrix: boxMatrix(lb.rect.x1 + 0.3, lb.rect.z1 + 0.3, lb.rect.x1 + 0.3 + LAMP, lb.rect.z1 + 0.3 + LAMP, PLATE_H, LAMP) });
    const lfloors = new Map(lb.floors.map((f) => [f.key, f]));
    for (const f of b.floors) {
      const lf = lfloors.get(f.key);
      if (!lf) continue;
      floors.push({ nodeId: f.nodeId, key: f.key, matrix: rectMatrix(lf.rect, PLATE_H, FLOOR_H) });
      const cells = new Map(lf.rooms.map((r) => [r.id, r.rect]));
      for (const r of f.rooms) {
        const cell = cells.get(r.nodeId);
        if (!cell) continue;
        const shape = (SHAPES as readonly string[]).includes(r.shape) ? (r.shape as Shape) : "fence";
        const y0 = FLOOR_TOP + (r.plinth ? PLINTH_H : 0);
        const h = r.live ? ROOM_LIVE_H : ROOM_ENDED_H;
        const fp = footprint(cell, shape);
        rooms.push({
          nodeId: r.nodeId,
          floorKey: f.key,
          shape,
          tone: r.tone === "foreground" ? "foreground" : "muted",
          matrix: rectMatrix(fp, y0, h),
          plinth: r.plinth ? rectMatrix(grown(fp, PLINTH_GROW), FLOOR_TOP, PLINTH_H) : null,
        });
        if (r.ticks.refused > 0) tick(r.nodeId, y0 + h, cell, "refused");
        if (r.ticks.held > 0) tick(r.nodeId, y0 + h, cell, "held");
      }
      if (f.folded && lf.chip) {
        chips.push({ nodeId: f.folded.nodeId, matrix: rectMatrix(lf.chip, FLOOR_TOP, CHIP_H) });
        if (f.folded.refused > 0) tick(f.folded.nodeId, FLOOR_TOP + CHIP_H, lf.chip, "refused");
        if (f.folded.held > 0) tick(f.folded.nodeId, FLOOR_TOP + CHIP_H, lf.chip, "held");
      }
      if (f.queued > 0 && lf.queue) queues.push({ nodeId: queueNodeId(f), matrix: rectMatrix(lf.queue, FLOOR_TOP, QUEUE_H) });
    }
  }

  // Meshes that never move an instance hold exactly what they draw; a class that moves instances holds the class.
  for (const [form, list] of plates) setInstances(make(`plate:${form}`, form === "unlisted" ? "muted" : "foreground", "plinth", list.length), list);
  for (const [tone, list] of lamps) setInstances(make(`lamp:${tone}`, tone, "glow", list.length), list);
  if (chips.length) setInstances(make("chip", "muted", "solid", chips.length), chips);
  if (queues.length) setInstances(make("queue", "muted", "solid", queues.length), queues);
  for (const [tone, list] of ticks) setInstances(make(`tick:${tone}`, tone, "solid", list.length), list);
  if (floors.length) for (const tone of ["border", "info", "muted"] as const) make(`floor:${tone}`, tone, "solid", floors.length);
  for (const shape of SHAPES) {
    const n = rooms.filter((r) => r.shape === shape).length;
    if (n) for (const tone of ["foreground", "muted"] as const) make(`room:${shape}:${tone}`, tone, "slits", n);
  }
  const plinthed = rooms.filter((r) => r.plinth).length;
  if (plinthed) for (const tone of ["foreground", "muted"] as const) make(`plinth:${tone}`, tone, "plinth", plinthed);
  const markTones: Tone[] = model.projection === "unit" ? ["muted"] : ["danger", "warning"];
  for (const tone of markTones) make(`mark:${tone}`, tone, "glow", MARK_CAPACITY);

  for (const key of ["floor:info", "floor:muted", ...markTones.map((t) => `mark:${t}`)]) if (meshes[key]) meshes[key].frustumCulled = false;
  group.userData.state = { meshes, floors, rooms } satisfies BuildingsState;
  group.userData.meshes = meshes;
  applyHighlight(group, model, null);
  return group;
}

/** Highlights one pool, by its floor key: its floors turn `info`, the other floors and the rooms outside the pool turn
 *  `muted`. `null`, or a pool no floor has, clears it. The drawables count never changes. */
export function applyHighlight(group: Group, model: OrgModel, poolKey: string | null): void {
  const { meshes, floors, rooms } = stateOf(group);
  const on = poolKey !== null && model.buildings.some((b) => b.floors.some((f) => f.key === poolKey));
  const floorLists = new Map<Tone, Instance[]>();
  for (const f of floors) add(floorLists, !on ? "border" : f.key === poolKey ? "info" : "muted", { nodeId: f.nodeId, matrix: f.matrix });
  for (const tone of ["border", "info", "muted"] as const) if (meshes[`floor:${tone}`]) setInstances(meshes[`floor:${tone}`], floorLists.get(tone) ?? []);

  const roomLists = new Map<string, Instance[]>();
  const plinthLists = new Map<Tone, Instance[]>();
  for (const r of rooms) {
    const tone: Tone = !on || r.floorKey === poolKey ? r.tone : "muted";
    add(roomLists, `${r.shape}:${tone}`, { nodeId: r.nodeId, matrix: r.matrix });
    if (r.plinth) add(plinthLists, tone, { nodeId: r.nodeId, matrix: r.plinth });
  }
  for (const shape of SHAPES) {
    for (const tone of ["foreground", "muted"] as const) {
      const mesh = meshes[`room:${shape}:${tone}`];
      if (mesh) setInstances(mesh, roomLists.get(`${shape}:${tone}`) ?? []);
    }
  }
  for (const tone of ["foreground", "muted"] as const) if (meshes[`plinth:${tone}`]) setInstances(meshes[`plinth:${tone}`], plinthLists.get(tone) ?? []);
}

// Where a mark stands: the centre of its room's cell, or of its floor's chip. Built once per layout.
const centres = new WeakMap<CitadelLayout, Map<string, [number, number]>>();

function centresOf(layout: CitadelLayout): Map<string, [number, number]> {
  let map = centres.get(layout);
  if (map) return map;
  map = new Map();
  const mid = (r: Rect): [number, number] => [(r.x1 + r.x2) / 2, (r.z1 + r.z2) / 2];
  for (const b of layout.buildings) {
    for (const f of b.floors) {
      for (const r of f.rooms) map.set(r.id, mid(r.rect));
      if (f.chip) map.set(`chip:${b.key}/${f.key}`, mid(f.chip));
    }
  }
  centres.set(layout, map);
  return map;
}

/** Shows the beat's marks, one instance each, at most MARK_CAPACITY a tone. With `nowMs`, a mark that is
 *  MARK_LIFE_MS old or older is dropped; the caller invalidates its canvas once more when the oldest mark expires. */
export function setMarks(group: Group, marks: OrgBeat["marks"], layout: CitadelLayout, nowMs?: number): void {
  const { meshes } = stateOf(group);
  const at = centresOf(layout);
  const lists = new Map<Tone, Instance[]>();
  for (const m of marks) {
    if (nowMs !== undefined && nowMs - m.at >= MARK_LIFE_MS) continue;
    const c = at.get(m.nodeId);
    if (!c) continue;
    add(lists, m.tone, { nodeId: m.nodeId, matrix: boxMatrix(c[0] - MARK / 2, c[1] - MARK / 2, c[0] + MARK / 2, c[1] + MARK / 2, MARK_Y, MARK) });
  }
  for (const [key, mesh] of Object.entries(meshes)) {
    if (key.startsWith("mark:")) setInstances(mesh, lists.get(mesh.userData.tone as Tone) ?? []);
  }
}
