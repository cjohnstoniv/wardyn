/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { BUDGET, evaluate, percentile, type Segment, tierDrops } from "./budget";

const clean = (o: Partial<Segment> = {}): Segment => ({
  id: "run-high-S4",
  scene: "run",
  projection: "security",
  quality: "high",
  stop: "S4",
  seconds: 10,
  frames: 600,
  p50Ms: 8,
  p90Ms: 12,
  p99Ms: 16,
  tierDrops: 0,
  callsMax: 40,
  trianglesMax: 400_000,
  dpr: 1,
  firstFrameMs: 900,
  contextLost: 0,
  ...o,
});

// A 2 s window of frames: 40 ms apart is 25 fps (slow at High and at Low), 10 ms apart is 100 fps.
const windowOf = (ms: number): number[] => Array.from({ length: 2000 / ms }, () => ms);
const SLOW = windowOf(40);
const FAST = windowOf(10);

describe("the perf budget", () => {
  it("perf budget 1: a clean segment passes every row", () => {
    const r = evaluate([clean(), clean({ id: "run-low-S4", quality: "low", callsMax: 9 })]);
    expect(r.rows.filter((x) => !x.pass)).toEqual([]);
    expect(r.pass).toBe(true);
  });

  it("perf budget 2: each limit exceeded fails exactly that row", () => {
    const over: [string, Partial<Segment>][] = [
      ["calls", { callsMax: BUDGET.calls + 1 }],
      ["triangles", { trianglesMax: BUDGET.triangles + 1 }],
      ["dpr", { dpr: BUDGET.dpr + 0.1 }],
      ["firstFrameMs", { firstFrameMs: BUDGET.firstFrameMs + 1 }],
      ["p50Ms", { p50Ms: BUDGET.p50Ms + 0.1 }],
      ["p90Ms", { p90Ms: BUDGET.p90Ms + 0.1 }],
      ["tierDrops", { tierDrops: 1 }],
      ["contextLost", { contextLost: 1 }],
    ];
    for (const [id, o] of over) {
      const r = evaluate([clean(o)]);
      expect(r.rows.filter((x) => !x.pass).map((x) => x.id)).toEqual([id]);
      expect(r.pass).toBe(false);
    }
  });

  it("perf budget 3: High with 14 calls fails callsHighMin", () => {
    const r = evaluate([clean({ callsMax: BUDGET.callsHighMin })]);
    expect(r.rows.filter((x) => !x.pass).map((x) => x.id)).toEqual(["callsHighMin"]);
    expect(evaluate([clean({ quality: "low", callsMax: BUDGET.callsHighMin })]).pass).toBe(true);
  });

  it("perf budget 4: tierDrops reads three slow windows in a row", () => {
    expect(tierDrops([...SLOW, ...SLOW], "high")).toBe(0);
    expect(tierDrops([...SLOW, ...SLOW, ...SLOW], "high")).toBe(1);
    // qualityAfterWindow resets the run on a fast window, so slow, slow, fast, slow is no drop.
    expect(tierDrops([...SLOW, ...SLOW, ...FAST, ...SLOW], "high")).toBe(0);
  });

  it("perf budget 5: percentile by nearest rank", () => {
    const xs = Array.from({ length: 100 }, (_, i) => i + 1);
    expect([percentile(xs, 50), percentile(xs, 90), percentile(xs, 99)]).toEqual([50, 90, 99]);
  });

  it("perf budget 6: layoutMs reports and never gates", () => {
    const r = evaluate([clean()], { layoutMs: 900 });
    expect(r.rows.find((x) => x.id === "layoutMs")).toMatchObject({ pass: false, gating: false });
    expect(r.pass).toBe(true);
  });

  it("perf budget 7: the result names no device", () => {
    expect(JSON.stringify(evaluate([clean()], { layoutMs: 3, tableMs: 4, load1Launch: 1, load1Result: 2 }))).not.toMatch(/renderer|vendor|gpu|Mozilla/i);
  });
});
