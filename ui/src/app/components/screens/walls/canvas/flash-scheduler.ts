/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The flash limits: at most two flashes a second in each 341×256 region of the screen, and pulses at no more than
// 1 Hz. An impact over the limit adds its count to the newest flash of its class in that region, whose "×N" then
// shows it; with none to join it waits, with its count, for the region's next free slot. None is dropped.
import type { Impact } from "../walls-model";
import type { ImpactQueue, QueuedImpact } from "../walls-store";

export const REGION_W = 341;
export const REGION_H = 256;
export const FLASHES_PER_SECOND = 2;
/** One pulse a second at most: a held tick or a hold's lintel. */
export const PULSE_PERIOD_MS = 1000;

export interface FlashViewport {
  width: number;
  height: number;
}

/** One admitted flash. `count` grows as later impacts of its class in its region merge into it. */
export interface Flash {
  impact: QueuedImpact;
  count: number;
  at: number;
  region: number;
}

export interface FlashScheduler {
  setViewport(viewport: FlashViewport): void;
  regionOf(x: number, y: number): number;
  /** Takes every waiting impact from the queue and returns the flashes admitted now. `locate` gives an impact's
   *  point on the screen in CSS pixels, or null when it is not on it (it then counts in region 0). */
  drain(queue: ImpactQueue, nowMs: number, locate: (impact: Impact) => { x: number; y: number } | null): Flash[];
}

/** A pulse's level, 0 to 1, at a time: one full rise and fall per PULSE_PERIOD_MS. */
export function pulseLevel(nowMs: number): number {
  return 0.5 - 0.5 * Math.cos((2 * Math.PI * nowMs) / PULSE_PERIOD_MS);
}

export function createFlashScheduler(viewport: FlashViewport): FlashScheduler {
  let cols = 1;
  let rows = 1;
  const setViewport = (v: FlashViewport) => {
    cols = Math.max(1, Math.ceil(v.width / REGION_W));
    rows = Math.max(1, Math.ceil(v.height / REGION_H));
  };
  setViewport(viewport);
  const regionOf = (x: number, y: number): number => {
    const c = Math.min(cols - 1, Math.max(0, Math.floor(x / REGION_W)));
    const r = Math.min(rows - 1, Math.max(0, Math.floor(y / REGION_H)));
    return r * cols + c;
  };

  const recent = new Map<number, Flash[]>();
  // Impacts over the limit with no flash of their class to join, one per (region, class), oldest first.
  let waiting: { impact: QueuedImpact; region: number }[] = [];

  const admit = (impact: QueuedImpact, region: number, nowMs: number, out: Flash[]) => {
    const window = (recent.get(region) ?? []).filter((f) => nowMs - f.at < 1000);
    recent.set(region, window);
    if (window.length < FLASHES_PER_SECOND) {
      const f: Flash = { impact, count: impact.count, at: nowMs, region };
      window.push(f);
      out.push(f);
      return;
    }
    const join = [...window].reverse().find((f) => f.impact.class === impact.class);
    if (join) {
      join.count += impact.count;
      return;
    }
    const pending = waiting.find((w) => w.region === region && w.impact.class === impact.class);
    if (pending) pending.impact = { ...pending.impact, count: pending.impact.count + impact.count };
    else waiting.push({ impact, region });
  };

  return {
    setViewport,
    regionOf,
    drain(queue, nowMs, locate) {
      const out: Flash[] = [];
      const before = waiting;
      waiting = [];
      for (const w of before) admit(w.impact, w.region, nowMs, out);
      for (const impact of queue.drain()) {
        const p = locate(impact);
        admit(impact, p ? regionOf(p.x, p.y) : 0, nowMs, out);
      }
      return out;
    },
  };
}
