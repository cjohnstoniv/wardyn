/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The draw-call sample: a tier or renderer change starts a fresh window, each sample names the tier that drew it,
// and the budget check holds only for a sample of the tier under test.
import { describe, expect, it } from "vitest";
import { type BudgetCheck, type CallSample, budgetStep, createCallSampler, sampleInBudget } from "./draw-calls";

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

// The browser check reads one sample per poll; this folds the samples it would read, in order.
function check(samples: (CallSample | null)[], quality: "high" | "low", above: number, atMost: number): BudgetCheck {
  return samples.reduce<BudgetCheck>((c, s) => budgetStep(c, s, quality, above, atMost), { verdict: "wait", sample: null });
}

describe("the budget check over successive samples", () => {
  it("Low then High: Low samples and a High one still drawing are waited out; the first High one above passes", () => {
    const pass = { calls: 40, quality: "high" } as const;
    expect(check([null, { calls: 6, quality: "low" }, { calls: 10, quality: "high" }, pass, { calls: 900, quality: "high" }], "high", 14, 150)).toEqual({
      verdict: "pass",
      sample: pass,
    });
    expect(check([{ calls: 6, quality: "low" }], "high", 14, 150).verdict).toBe("wait");
  });

  it("a first High sample over budget fails at once, and no later sample within budget replaces it", () => {
    const over = { calls: 200, quality: "high" } as const;
    expect(check([{ calls: 6, quality: "low" }, over, { calls: 40, quality: "high" }], "high", 14, 150)).toEqual({ verdict: "fail", sample: over });
    // The same holds at Low.
    expect(check([{ calls: 151, quality: "low" }, { calls: 6, quality: "low" }], "low", 0, 150).verdict).toBe("fail");
  });
});
