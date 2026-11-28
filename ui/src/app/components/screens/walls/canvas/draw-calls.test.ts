/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The draw-call sample: a tier or renderer change starts a fresh window, each sample names the tier that drew it,
// and the budget check holds only for a sample of the tier under test.
import { describe, expect, it } from "vitest";
import { type CallSample, createCallSampler, sampleInBudget } from "./draw-calls";

function run(frames: [quality: "high" | "low", renderer: object, calls: number, at: number][]): CallSample[] {
  const out: CallSample[] = [];
  const sampler = createCallSampler((s) => out.push(s));
  for (const f of frames) sampler.frame(...f);
  return out;
}

describe("the draw-call sample", () => {
  const gl = {};

  it("a Low sample within budget, then a High sample over budget, fails the High check", () => {
    const out = run([
      ["low", gl, 6, 0],
      ["low", gl, 6, 100],
      ["high", gl, 200, 200],
    ]);
    expect(out).toEqual([
      { calls: 6, quality: "low" },
      { calls: 200, quality: "high" },
    ]);
    expect(sampleInBudget(out[0], "low", 0, 150)).toBe(true);
    expect(sampleInBudget(out.at(-1)!, "high", 14, 150)).toBe(false);
  });

  it("a tier change publishes on its first frame and never carries the last tier's maximum", () => {
    const out = run([
      ["high", gl, 120, 0],
      ["high", gl, 140, 300],
      ["low", gl, 8, 400],
      ["low", gl, 9, 1400],
    ]);
    expect(out).toEqual([
      { calls: 120, quality: "high" },
      { calls: 8, quality: "low" },
      { calls: 9, quality: "low" },
    ]);
    expect(sampleInBudget(out.at(-1)!, "high", 14, 150)).toBe(false);
  });

  it("a new renderer starts a fresh window; within one, the second's highest frame is published", () => {
    const out = run([
      ["high", gl, 30, 0],
      ["high", gl, 40, 200],
      ["high", gl, 35, 1000],
      ["high", {}, 20, 1100],
    ]);
    expect(out).toEqual([
      { calls: 30, quality: "high" },
      { calls: 40, quality: "high" },
      { calls: 20, quality: "high" },
    ]);
    expect(sampleInBudget(out[1], "high", 14, 150)).toBe(true);
    expect(sampleInBudget(null, "high", 14, 150)).toBe(false);
  });
});
