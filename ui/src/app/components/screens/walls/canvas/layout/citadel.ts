/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's layout. Pure: it takes the shape of the scene (which buildings, floors, rooms and gates
// exist) and returns rectangles and road polylines on the ground plane, in world units. It decides positions only;
// what a building or a gate means is decided before this runs. Every box is sized for its capacity, never for its
// current contents, so a run that starts or ends on an existing floor moves nothing outside that floor.

export interface Rect {
  x1: number;
  z1: number;
  x2: number;
  z2: number;
}

export interface CitadelInput {
  keepQueue: boolean;
  buildings: {
    key: string;
    home: boolean;
    gates: string[];
    floors: { key: string; rooms: string[]; chip: boolean; queue: boolean }[];
  }[];
  // The wall's gate ids, in order. A building gate of "unreported" is never in this list.
  gates: string[];
}

export interface CitadelLayout {
  wall: Rect & { cut: number };
  keep: { rect: Rect; label: Rect; queue: Rect | null };
  buildings: {
    key: string;
    rect: Rect;
    label: Rect;
    floors: { key: string; rect: Rect; rooms: { id: string; rect: Rect }[]; chip: Rect | null; queue: Rect | null }[];
  }[];
  gates: { id: string; x: number; z: number; label: Rect }[];
  roads: { id: string; gate: string; from: string[]; points: [number, number][] }[];
}

export const CITADEL = {
  GRID: 3.8,
  ROW_MAX: 5,
  HOME_ROW_MAX: 6,
  FOLD_K: 12,
  PAD: 1.2,
  FLOOR_GAP: 0.6,
  BPAD: 1,
  GAP: 2,
  KEEP: 7,
  LABEL_D: 1.6,
  TRACK: 0.9,
  QUEUE_D: 1.2,
  MARGIN: 3.5,
  CUT: 6,
  MIN_W: 60,
  MIN_D: 46,
  GATE_PITCH: 4,
} as const;

// The gate id a building uses when its route is not reported: the last track, ending inside the wall.
const UNREPORTED = "unreported";
const ROOM_INSET = 0.4;
const LABEL_OFFSET = 0.2;
const LANE_SLACK = 0.5;
const GATE_LABEL_X = 0.6;
const GATE_LABEL_W = 8;
const GATE_LABEL_HALF = 0.8;
const GATE_EDGE = CITADEL.CUT + 2;
const SHELF_MIN_W = 52;

export function shelfColumns(items: number): number {
  return Math.ceil(Math.sqrt(items));
}

const r3 = (v: number): number => Math.round(v * 1000) / 1000;
const rect = (x1: number, z1: number, x2: number, z2: number): Rect => ({ x1: r3(x1), z1: r3(z1), x2: r3(x2), z2: r3(z2) });
const byKey = (a: string, b: string): number => (a < b ? -1 : a > b ? 1 : 0);

function floorWidth(home: boolean): number {
  return (home ? CITADEL.HOME_ROW_MAX : CITADEL.ROW_MAX) * CITADEL.GRID + 2 * CITADEL.PAD;
}

function floorDepth(home: boolean): number {
  const rm = home ? CITADEL.HOME_ROW_MAX : CITADEL.ROW_MAX;
  const rows = Math.ceil((CITADEL.FOLD_K + 1) / rm);
  return rows * CITADEL.GRID + 2 * CITADEL.PAD + CITADEL.QUEUE_D;
}

function buildingWidth(home: boolean): number {
  return floorWidth(home) + 2 * CITADEL.BPAD;
}

function buildingDepth(home: boolean, floors: number): number {
  const n = Math.max(1, floors);
  return n * floorDepth(home) + (n - 1) * CITADEL.FLOOR_GAP + 2 * CITADEL.BPAD;
}

interface Item {
  // Index into the sorted buildings, or -1 for the keep.
  b: number;
  w: number;
  d: number;
  x: number;
}

export function layoutCitadel(input: CitadelInput): CitadelLayout {
  const C = CITADEL;
  const gates = input.gates.slice();
  const trackOf = new Map<string, number>(gates.map((g, i) => [g, i]));
  trackOf.set(UNREPORTED, gates.length);
  const tracks = gates.length + 1;

  // 1. Order.
  const bs = input.buildings
    .map((b) => ({ ...b, floors: b.floors.slice().sort((p, q) => byKey(p.key, q.key)) }))
    .sort((p, q) => (p.home === q.home ? byKey(p.key, q.key) : p.home ? -1 : 1));

  // 4. Shelves: x only.
  const wHome = buildingWidth(true);
  const total = 1 + bs.length;
  const T = Math.max(SHELF_MIN_W, shelfColumns(total) * (wHome + C.GAP));
  const shelves: Item[][] = [[]];
  let cursor = 0;
  const place = (item: Item): void => {
    let shelf = shelves[shelves.length - 1];
    if (shelf.length > 0 && cursor + item.w > T) {
      shelf = [];
      shelves.push(shelf);
      cursor = 0;
    }
    item.x = cursor;
    shelf.push(item);
    cursor += item.w + C.GAP;
  };
  place({ b: -1, w: C.KEEP, d: C.KEEP + C.QUEUE_D, x: 0 });
  bs.forEach((b, i) => place({ b: i, w: buildingWidth(b.home), d: buildingDepth(b.home, b.floors.length), x: 0 }));

  // 5. Bands along z.
  const laneD = C.TRACK * tracks + LANE_SLACK;
  const shelfTop: number[] = [];
  const itemZ = new Map<Item, number>();
  let z = 0;
  let maxX2 = 0;
  for (const shelf of shelves) {
    shelfTop.push(z);
    const top = z + laneD;
    let deepest = 0;
    for (const it of shelf) {
      itemZ.set(it, top);
      deepest = Math.max(deepest, top + it.d + C.LABEL_D);
      maxX2 = Math.max(maxX2, it.x + it.w);
    }
    z = deepest + C.GAP;
  }
  const contentZ2 = z - C.GAP;

  // 6. Corridor.
  const xc = maxX2 + C.GAP;
  const corridorX = (k: number): number => xc + (k + 0.5) * C.TRACK;
  const contentX2 = xc + tracks * C.TRACK;

  // 7. Wall, anchored at the origin.
  const wx1 = -C.MARGIN;
  const wz1 = -C.MARGIN;
  const wx2 = Math.max(contentX2 + C.MARGIN, wx1 + C.MIN_W);
  const wz2 = Math.max(contentZ2 + C.MARGIN, wz1 + C.MIN_D, wz1 + gates.length * C.GATE_PITCH + 2 * GATE_EDGE);

  // 8. Gates.
  const span = wz2 - wz1 - 2 * GATE_EDGE;
  const gateZ = gates.map((_, i) => wz1 + GATE_EDGE + ((i + 0.5) * span) / gates.length);

  const labelOf = (it: Item): Rect => {
    const south = itemZ.get(it)! + it.d;
    return rect(it.x, south + LABEL_OFFSET, it.x + it.w, south + C.LABEL_D);
  };

  const keepItem = shelves[0][0];
  const keepZ = itemZ.get(keepItem)!;
  const keep = {
    rect: rect(0, keepZ, C.KEEP, keepZ + C.KEEP),
    label: labelOf(keepItem),
    queue: input.keepQueue ? rect(0, keepZ + C.KEEP, C.KEEP, keepZ + C.KEEP + C.QUEUE_D) : null,
  };

  const buildings: CitadelLayout["buildings"] = [];
  const spurX: number[] = [];
  const buildingTop: number[] = [];
  const shelfOf: number[] = [];
  shelves.forEach((shelf, s) => {
    for (const it of shelf) {
      if (it.b < 0) continue;
      const b = bs[it.b];
      const bz = itemZ.get(it)!;
      const rm = b.home ? C.HOME_ROW_MAX : C.ROW_MAX;
      const fw = floorWidth(b.home);
      const fd = floorDepth(b.home);
      const cell = (i: number): Rect => {
        const cx = C.PAD + (i % rm) * C.GRID;
        const cz = C.PAD + Math.floor(i / rm) * C.GRID;
        return { x1: cx + ROOM_INSET, z1: cz + ROOM_INSET, x2: cx + C.GRID - ROOM_INSET, z2: cz + C.GRID - ROOM_INSET };
      };
      const floors = b.floors.map((f, fi) => {
        const fx = it.x + C.BPAD;
        const fz = bz + C.BPAD + fi * (fd + C.FLOOR_GAP);
        const at = (c: Rect): Rect => rect(fx + c.x1, fz + c.z1, fx + c.x2, fz + c.z2);
        return {
          key: f.key,
          rect: rect(fx, fz, fx + fw, fz + fd),
          rooms: f.rooms.slice(0, C.FOLD_K).map((id, i) => ({ id, rect: at(cell(i)) })),
          chip: f.chip ? at(cell(C.FOLD_K)) : null,
          queue: f.queue ? rect(fx + C.PAD, fz + fd - C.QUEUE_D, fx + fw - C.PAD, fz + fd) : null,
        };
      });
      buildings.push({ key: b.key, rect: rect(it.x, bz, it.x + it.w, bz + it.d), label: labelOf(it), floors });
      spurX[it.b] = it.x + it.w / 2;
      buildingTop[it.b] = bz;
      shelfOf[it.b] = s;
    }
  });

  // 9. Roads: one spur per building and gate, one trunk per shelf and gate.
  const roads: CitadelLayout["roads"] = [];
  shelves.forEach((shelf, s) => {
    const used = new Map<string, number[]>();
    for (const it of shelf) {
      if (it.b < 0) continue;
      const b = bs[it.b];
      for (const g of new Set(b.gates)) {
        const k = trackOf.get(g);
        if (k === undefined) continue;
        const tz = shelfTop[s] + (k + 0.5) * C.TRACK;
        roads.push({
          id: `spur:${b.key}:${g}`,
          gate: g,
          from: [b.key],
          points: [
            [r3(spurX[it.b]), r3(buildingTop[it.b])],
            [r3(spurX[it.b]), r3(tz)],
          ],
        });
        const list = used.get(g);
        if (list) list.push(it.b);
        else used.set(g, [it.b]);
      }
    }
    for (const [g, members] of used) {
      const k = trackOf.get(g)!;
      const tz = shelfTop[s] + (k + 0.5) * C.TRACK;
      const cx = corridorX(k);
      const west = Math.min(...members.map((m) => spurX[m]));
      const points: [number, number][] = [
        [r3(west), r3(tz)],
        [r3(cx), r3(tz)],
      ];
      if (g !== UNREPORTED) points.push([r3(cx), r3(gateZ[k])], [r3(wx2), r3(gateZ[k])]);
      roads.push({ id: `trunk:${s}:${g}`, gate: g, from: members.map((m) => bs[m].key), points });
    }
  });

  return {
    wall: { ...rect(wx1, wz1, wx2, wz2), cut: C.CUT },
    keep,
    buildings,
    gates: gates.map((id, i) => ({
      id,
      x: r3(wx2),
      z: r3(gateZ[i]),
      label: rect(wx2 + GATE_LABEL_X, gateZ[i] - GATE_LABEL_HALF, wx2 + GATE_LABEL_X + GATE_LABEL_W, gateZ[i] + GATE_LABEL_HALF),
    })),
    roads,
  };
}
