/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's layout rules, run over an empty, a small, a wide and a huge scene.

import { describe, expect, it } from "vitest";
import { CITADEL, layoutCitadel, shelfColumns, type CitadelInput, type CitadelLayout, type Rect } from "./citadel";

type Floor = CitadelInput["buildings"][number]["floors"][number];
type Building = CitadelInput["buildings"][number];

const floor = (key: string, rooms: number, chip = false, queue = false): Floor => ({
  key,
  rooms: Array.from({ length: rooms }, (_, i) => `${key}/run-${i}`),
  chip,
  queue,
});

const building = (key: string, home: boolean, gates: string[], floors: Floor[]): Building => ({ key, home, gates, floors });

function r13Like(): CitadelInput {
  return {
    keepQueue: true,
    gates: ["direct", "upstream-site", "upstream-runner-r1"],
    buildings: [
      building("m:home", true, ["upstream-site"], [floor("m:home/pool-a", 6, false, true), floor("m:home/pool-b", 12, true)]),
      building("m:r1", false, ["upstream-runner-r1"], [floor("m:r1/pool-a", 4), floor("m:r1/pool-b", 9, false, true), floor("m:r1/pool-c", 1)]),
      building("m:r2", false, ["unreported"], [floor("m:r2/pool-a", 5)]),
      building("m:r3", false, ["upstream-site", "direct"], [floor("m:r3/pool-a", 3), floor("m:r3/pool-b", 2)]),
      building("p:h1", false, ["direct"], [floor("p:h1/pool-a", 2)]),
      building("p:h2", false, ["direct"], [floor("p:h2/pool-a", 1, false, true)]),
      building("u:unlisted", false, ["direct"], [floor("u:unlisted/pool-a", 3)]),
    ],
  };
}

function many(n: number, gates: string[], floorCount: number, rooms: (i: number, f: number) => number, chip: boolean): CitadelInput {
  const buildings: Building[] = [];
  for (let i = 0; i < n; i++) {
    const key = `b${String(i).padStart(4, "0")}`;
    const own = [gates[i % gates.length]];
    if (i % 7 === 3) own.push(gates[(i + 1) % gates.length]);
    if (i % 11 === 5) own.push("unreported");
    const floors = Array.from({ length: floorCount }, (_, f) => floor(`${key}/p${f}`, rooms(i, f), chip && f === 0, (i + f) % 5 === 0));
    buildings.push(building(key, i === 0, own, floors));
  }
  return { keepQueue: true, gates, buildings };
}

const wide = (): CitadelInput => many(200, ["direct", "upstream-site", "upstream-runner-a", "upstream-runner-b"], 2, (i, f) => (i * 3 + f * 5) % 13, true);
const huge = (): CitadelInput =>
  many(2000, ["direct", "upstream-site", "g1", "g2", "g3", "g4", "g5", "g6", "g7"], 2, () => CITADEL.FOLD_K, true);

const FIXTURES: { name: string; make: () => CitadelInput }[] = [
  { name: "empty", make: () => ({ keepQueue: false, buildings: [], gates: [] }) },
  { name: "r13-like", make: r13Like },
  { name: "wide", make: wide },
  { name: "huge", make: huge },
];

const cache = new Map<string, { input: CitadelInput; layout: CitadelLayout }>();
function made(name: string): { input: CitadelInput; layout: CitadelLayout } {
  let m = cache.get(name);
  if (!m) {
    const input = FIXTURES.find((f) => f.name === name)!.make();
    const t0 = performance.now();
    m = { input, layout: layoutCitadel(input) };
    if (name === "huge") console.log("layout ms", Math.round(performance.now() - t0));
    cache.set(name, m);
  }
  return m;
}

const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

function seeded(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function shuffle<T>(list: T[], rnd: () => number): void {
  for (let i = list.length - 1; i > 0; i--) {
    const j = Math.floor(rnd() * (i + 1));
    [list[i], list[j]] = [list[j], list[i]];
  }
}

const hit = (a: Rect, b: Rect, m = 0): boolean => a.x1 < b.x2 - m && b.x1 < a.x2 - m && a.z1 < b.z2 - m && b.z1 < a.z2 - m;
const inside = (a: Rect, b: Rect, eps = 1e-6): boolean => a.x1 >= b.x1 - eps && a.x2 <= b.x2 + eps && a.z1 >= b.z1 - eps && a.z2 <= b.z2 + eps;

function inWall(a: Rect, w: CitadelLayout["wall"]): boolean {
  if (!inside(a, w)) return false;
  for (const cx of [w.x1, w.x2]) {
    for (const cz of [w.z1, w.z2]) {
      for (const x of [a.x1, a.x2]) {
        for (const z of [a.z1, a.z2]) {
          if (Math.abs(x - cx) + Math.abs(z - cz) < w.cut - 1e-6) return false;
        }
      }
    }
  }
  return true;
}

function segments(l: CitadelLayout): { road: CitadelLayout["roads"][number]; rect: Rect }[] {
  const out: { road: CitadelLayout["roads"][number]; rect: Rect }[] = [];
  for (const road of l.roads) {
    for (let i = 1; i < road.points.length; i++) {
      const [ax, az] = road.points[i - 1];
      const [bx, bz] = road.points[i];
      out.push({ road, rect: { x1: Math.min(ax, bx) - 0.4, x2: Math.max(ax, bx) + 0.4, z1: Math.min(az, bz) - 0.4, z2: Math.max(az, bz) + 0.4 } });
    }
  }
  return out;
}

function labels(l: CitadelLayout): { owner: string; rect: Rect }[] {
  return [{ owner: "keep", rect: l.keep.label }, ...l.buildings.map((b) => ({ owner: b.key, rect: b.label }))];
}

function rule(n: number, check: (name: string, input: CitadelInput, layout: CitadelLayout) => void): void {
  it.each(FIXTURES.map((f) => f.name))(
    `layout rule ${n}: %s`,
    (name) => {
      const { input, layout } = made(name);
      check(name, input, layout);
    },
    60_000,
  );
}

describe("layoutCitadel", () => {
  rule(1, (_n, _i, l) => {
    const boxes: Rect[] = [l.keep.rect, l.keep.label, ...(l.keep.queue ? [l.keep.queue] : [])];
    for (const b of l.buildings) {
      boxes.push(b.rect, b.label);
      for (const f of b.floors) {
        boxes.push(f.rect, ...f.rooms.map((r) => r.rect));
        if (f.chip) boxes.push(f.chip);
        if (f.queue) boxes.push(f.queue);
      }
    }
    expect(boxes.filter((r) => !inWall(r, l.wall)).length).toBe(0);
  });

  rule(2, (_n, _i, l) => {
    let bad = 0;
    for (const b of l.buildings) {
      for (const f of b.floors) {
        if (!inside(f.rect, b.rect)) bad++;
        for (const r of f.rooms) if (!inside(r.rect, f.rect)) bad++;
        if (f.chip && !inside(f.chip, f.rect)) bad++;
        if (f.queue && !inside(f.queue, f.rect)) bad++;
      }
    }
    expect(bad).toBe(0);
  });

  rule(3, (_n, _i, l) => {
    const boxes = [l.keep.rect, ...l.buildings.map((b) => b.rect)];
    let bad = 0;
    for (let i = 0; i < boxes.length; i++) for (let j = i + 1; j < boxes.length; j++) if (hit(boxes[i], boxes[j])) bad++;
    for (const b of l.buildings) {
      for (let i = 0; i < b.floors.length; i++) for (let j = i + 1; j < b.floors.length; j++) if (hit(b.floors[i].rect, b.floors[j].rect, 0.01)) bad++;
    }
    expect(bad).toBe(0);
  });

  rule(4, (_n, _i, l) => {
    let bad = 0;
    for (const s of segments(l)) {
      const own = s.road.id.startsWith("spur:") ? s.road.from[0] : "";
      if (hit(s.rect, l.keep.rect, 0.01)) bad++;
      for (const b of l.buildings) if (b.key !== own && hit(s.rect, b.rect, 0.01)) bad++;
    }
    expect(bad).toBe(0);
  });

  rule(5, (_n, _i, l) => {
    const ls = labels(l);
    const segs = segments(l);
    let bad = 0;
    for (let i = 0; i < ls.length; i++) {
      for (let j = i + 1; j < ls.length; j++) if (hit(ls[i].rect, ls[j].rect)) bad++;
      if (ls[i].owner !== "keep" && hit(ls[i].rect, l.keep.rect)) bad++;
      for (const b of l.buildings) if (b.key !== ls[i].owner && hit(ls[i].rect, b.rect)) bad++;
      for (const s of segs) if (hit(ls[i].rect, s.rect)) bad++;
    }
    for (let i = 0; i < l.gates.length; i++) for (let j = i + 1; j < l.gates.length; j++) if (hit(l.gates[i].label, l.gates[j].label)) bad++;
    expect(bad).toBe(0);
  });

  rule(6, (name, input, layout) => {
    const want = JSON.stringify(layout);
    const rnd = seeded(20261126);
    const rounds = name === "huge" ? 3 : 20;
    for (let i = 0; i < rounds; i++) {
      const copy = clone(input);
      shuffle(copy.buildings, rnd);
      for (const b of copy.buildings) shuffle(b.floors, rnd);
      expect(JSON.stringify(layoutCitadel(copy)) === want).toBe(true);
    }
  });

  rule(7, (_n, input, l) => {
    const keys = input.buildings.filter((b) => !b.home).map((b) => b.key).sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
    const home = input.buildings.filter((b) => b.home).map((b) => b.key);
    expect(l.buildings.map((b) => b.key)).toEqual([...home, ...keys]);
    for (const b of l.buildings) {
      const fk = b.floors.map((f) => f.key);
      expect(fk).toEqual(fk.slice().sort((a, c) => (a < c ? -1 : a > c ? 1 : 0)));
    }
  });

  rule(8, (_n, input, l) => {
    expect(l.gates.map((g) => g.id)).toEqual(input.gates);
    let prev = -Infinity;
    for (const g of l.gates) {
      expect(g.x).toBe(l.wall.x2);
      expect(g.z).toBeGreaterThan(prev);
      expect(g.z).toBeGreaterThanOrEqual(l.wall.z1 + l.wall.cut + 2);
      expect(g.z).toBeLessThanOrEqual(l.wall.z2 - l.wall.cut - 2);
      expect(g.label.x1).toBeGreaterThan(l.wall.x2);
      prev = g.z;
    }
  });

  rule(9, (_n, input, l) => {
    let bad = 0;
    const spurs = new Set(l.roads.filter((r) => r.id.startsWith("spur:")).map((r) => r.id));
    const trunks = l.roads.filter((r) => r.id.startsWith("trunk:"));
    let want = 0;
    for (const b of input.buildings) {
      for (const g of new Set(b.gates)) {
        want++;
        if (!spurs.has(`spur:${b.key}:${g}`)) bad++;
        if (!trunks.some((t) => t.gate === g && t.from.includes(b.key))) bad++;
      }
    }
    expect(spurs.size).toBe(want);
    for (const t of trunks) {
      const end = t.points[t.points.length - 1];
      if (t.gate === "unreported" ? !(end[0] < l.wall.x2) : end[0] !== l.wall.x2) bad++;
    }
    expect(bad).toBe(0);
  });

  it("layout rule 10: an empty scene is the keep in a 60 by 46 wall", () => {
    const l = layoutCitadel({ keepQueue: false, buildings: [], gates: [] });
    expect(l.wall.x2 - l.wall.x1).toBe(60);
    expect(l.wall.z2 - l.wall.z1).toBe(46);
    expect(l.keep.rect.x2 - l.keep.rect.x1).toBe(CITADEL.KEEP);
    expect(l.keep.queue).toBeNull();
    expect(l.buildings.length).toBe(0);
    expect(l.roads.length).toBe(0);
    expect(l.gates.length).toBe(0);
  });

  it("layout rule 11: one more room changes only that floor's rooms", () => {
    for (const name of ["r13-like", "wide"]) {
      const { input, layout } = made(name);
      const base = JSON.stringify(layout);
      const grown = clone(input);
      let target: { b: string; f: string } | null = null;
      for (const b of grown.buildings) {
        const f = b.floors.find((x) => x.rooms.length < CITADEL.FOLD_K);
        if (f) {
          f.rooms.push("extra-run");
          target = { b: b.key, f: f.key };
          break;
        }
      }
      expect(target).not.toBeNull();
      const after = layoutCitadel(grown);
      const rest = clone(layout);
      const fa = after.buildings.find((b) => b.key === target!.b)!.floors.find((f) => f.key === target!.f)!;
      const fr = rest.buildings.find((b) => b.key === target!.b)!.floors.find((f) => f.key === target!.f)!;
      expect(fa.rooms.length).toBe(fr.rooms.length + 1);
      fr.rooms = fa.rooms;
      expect(JSON.stringify(after) === JSON.stringify(rest)).toBe(true);
      const shrunk = clone(grown);
      for (const b of shrunk.buildings) for (const f of b.floors) f.rooms = f.rooms.filter((r) => r !== "extra-run");
      expect(JSON.stringify(layoutCitadel(shrunk)) === base).toBe(true);
    }
  });

  it("layout rule 12: one more building moves only what follows it", () => {
    for (const name of ["r13-like", "wide"]) {
      const { input, layout } = made(name);
      const items = input.buildings.length + 1;
      expect(shelfColumns(items + 1)).toBe(shelfColumns(items));
      const keys = input.buildings.filter((b) => !b.home).map((b) => b.key).sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
      const mid = keys[Math.floor(keys.length / 2)];
      const key = `${mid}0`;
      const grown = clone(input);
      grown.buildings.push(building(key, false, [input.gates[0]], [floor(`${key}/pool`, 3)]));
      const after = layoutCitadel(grown);
      const before = after.buildings.filter((b) => b.key === input.buildings.find((x) => x.home)?.key || b.key < key);
      expect(before.length).toBeGreaterThan(0);
      for (const b of before) expect(JSON.stringify(b)).toBe(JSON.stringify(layout.buildings.find((x) => x.key === b.key)));
      expect(JSON.stringify(after.keep)).toBe(JSON.stringify(layout.keep));
      const shrunk = clone(grown);
      shrunk.buildings = shrunk.buildings.filter((b) => b.key !== key);
      expect(JSON.stringify(layoutCitadel(shrunk)) === JSON.stringify(layout)).toBe(true);
    }
  });
});
