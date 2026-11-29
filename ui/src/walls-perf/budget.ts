/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls perf page's one budget table. The page evaluates it; the host command reads `pass` and never restates a limit.
import { QUALITY_WINDOW_MS, qualityAfterWindow } from "../app/components/screens/walls/canvas/quality";

export const BUDGET = {
  calls: 150,
  callsHighMin: 14,
  triangles: 1_500_000,
  dpr: 1.5,
  firstFrameMs: 2500,
  p50Ms: 17.5,
  p90Ms: 22.2,
  tierDrops: 0,
  contextLost: 0,
  layoutMs: 50,
} as const;

/** The value at the nearest rank: the smallest sample with at least p percent of the samples at or below it. */
export function percentile(ms: readonly number[], p: number): number {
  if (!ms.length) return 0;
  const sorted = [...ms].sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.max(0, Math.ceil((p / 100) * sorted.length) - 1))];
}

/** How many tier drops the frame monitor would make over these frame times (ms apart): its 2 s windows, the same
 *  fps floors, and qualityAfterWindow itself (QUALITY_SLOW_WINDOWS slow windows in a row drop a tier). A window
 *  stretched past two windows is not counted, as in the monitor's hook; after a drop the next tier starts a fresh run. */
export function tierDrops(frameMs: readonly number[], quality: "high" | "low"): number {
  let q: "high" | "low" = quality;
  let drops = 0;
  let slow = 0;
  let frames = 0;
  let start = 0;
  let now = 0;
  for (const ms of frameMs) {
    now += ms;
    frames++;
    const elapsed = now - start;
    if (elapsed < QUALITY_WINDOW_MS) continue;
    if (elapsed < QUALITY_WINDOW_MS * 2) {
      const v = qualityAfterWindow(q, (frames * 1000) / elapsed, slow);
      slow = v.slow;
      if (v.drop) {
        drops++;
        if (v.drop !== "low") return drops;
        q = "low";
        slow = 0;
      }
    }
    frames = 0;
    start = now;
  }
  return drops;
}

export type Segment = {
  id: string;
  scene: "run" | "citadel";
  projection: string;
  quality: "high" | "low";
  stop: "S1" | "S2" | "S3" | "S4";
  seconds: number;
  frames: number;
  p50Ms: number;
  p90Ms: number;
  p99Ms: number;
  tierDrops: number;
  callsMax: number;
  trianglesMax: number;
  dpr: number;
  firstFrameMs: number;
  contextLost: number;
};

export type Timings = { layoutMs?: number; tableMs?: number; load1Launch?: number; load1Result?: number };

export type Row = { segment: string; id: string; value: number; limit: number | null; op: "<=" | ">" | "report"; pass: boolean; gating: boolean };

/** Every row the budget reads. `pass` is the AND of the gating rows; the timing rows only report, except `layoutMs`,
 *  which is a trigger for a follow-up and so never gates. */
export function evaluate(segments: readonly Segment[], timings: Timings = {}): { rows: Row[]; pass: boolean } {
  const rows: Row[] = [];
  const le = (segment: string, id: string, value: number, limit: number) => rows.push({ segment, id, value, limit, op: "<=", pass: value <= limit, gating: true });
  for (const s of segments) {
    le(s.id, "calls", s.callsMax, BUDGET.calls);
    if (s.quality === "high") rows.push({ segment: s.id, id: "callsHighMin", value: s.callsMax, limit: BUDGET.callsHighMin, op: ">", pass: s.callsMax > BUDGET.callsHighMin, gating: true });
    le(s.id, "triangles", s.trianglesMax, BUDGET.triangles);
    le(s.id, "dpr", s.dpr, BUDGET.dpr);
    le(s.id, "firstFrameMs", s.firstFrameMs, BUDGET.firstFrameMs);
    le(s.id, "p50Ms", s.p50Ms, BUDGET.p50Ms);
    le(s.id, "p90Ms", s.p90Ms, BUDGET.p90Ms);
    le(s.id, "tierDrops", s.tierDrops, BUDGET.tierDrops);
    le(s.id, "contextLost", s.contextLost, BUDGET.contextLost);
  }
  const timing = (id: string, value: number | undefined, limit: number | null) => {
    if (value === undefined) return;
    rows.push({ segment: "-", id, value, limit, op: limit === null ? "report" : "<=", pass: limit === null || value <= limit, gating: false });
  };
  timing("layoutMs", timings.layoutMs, BUDGET.layoutMs);
  timing("tableMs", timings.tableMs, null);
  timing("load1Launch", timings.load1Launch, null);
  timing("load1Result", timings.load1Result, null);
  return { rows, pass: rows.filter((r) => r.gating).every((r) => r.pass) };
}
