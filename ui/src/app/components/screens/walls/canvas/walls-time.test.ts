/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { setWallsMotion, tickWallsTime, WALLS_MOTION, WALLS_TIME } from "./materials";

// The clock is module state, so the cases run in order on one instant that the test moves.

let now = 1000;
beforeEach(() => {
  vi.spyOn(performance, "now").mockImplementation(() => now);
});
afterEach(() => vi.restoreAllMocks());

describe("walls shared clock", () => {
  it("adds nothing on the first tick, nothing at the same instant, and at most 0.05 per tick", () => {
    tickWallsTime();
    expect(WALLS_TIME.value).toBe(0);
    tickWallsTime();
    expect(WALLS_TIME.value).toBe(0);
    now += 10_000;
    tickWallsTime();
    expect(WALLS_TIME.value).toBeCloseTo(0.05, 10);
  });

  it("stands still while motion is off, and resumes when it is on", () => {
    setWallsMotion(false);
    expect(WALLS_MOTION.value).toBe(0);
    const before = WALLS_TIME.value;
    now += 10_000;
    tickWallsTime();
    expect(WALLS_TIME.value).toBe(before);
    setWallsMotion(true);
    expect(WALLS_MOTION.value).toBe(1);
    now += 1_000;
    tickWallsTime();
    expect(WALLS_TIME.value).toBeCloseTo(before + 0.05, 10);
  });
});
