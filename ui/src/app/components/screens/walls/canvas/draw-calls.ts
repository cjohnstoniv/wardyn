/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The draw-call sample the run scene publishes on its wrapper: the highest frame's calls over at most one second,
// tagged with the tier that drew them. A change of tier or renderer starts a fresh window and publishes on its first
// frame, so a sample never mixes two tiers' frames, and a check can wait for one tagged with the tier it tests.

export type DrawTier = "high" | "low";

export interface CallSample {
  calls: number;
  quality: DrawTier;
}

export interface CallSampler {
  /** One rendered frame: the tier that drew it, the renderer, its draw calls and the time. */
  frame(quality: DrawTier, renderer: object, calls: number, nowMs: number): void;
}

export function createCallSampler(publish: (s: CallSample) => void): CallSampler {
  let tier: DrawTier | null = null;
  let renderer: object | null = null;
  let first = true;
  let at = 0;
  let max = 0;
  return {
    frame(quality, gl, calls, nowMs) {
      if (quality !== tier || gl !== renderer) {
        tier = quality;
        renderer = gl;
        first = true;
        max = 0;
      }
      max = Math.max(max, calls);
      if (first || nowMs - at >= 1000) {
        publish({ calls: max, quality });
        first = false;
        at = nowMs;
        max = 0;
      }
    },
  };
}

/** The budget check: a sample tagged with the tier under test, with more than `above` and at most `atMost` calls. */
export function sampleInBudget(s: CallSample | null, quality: DrawTier, above: number, atMost: number): boolean {
  return !!s && s.quality === quality && s.calls > above && s.calls <= atMost;
}

/** A budget check over samples read one at a time: it waits until one is tagged with the tier under test and has
 *  more than `above` calls, and that same sample passes or fails it. Over `atMost` fails at once, whatever follows. */
export interface BudgetCheck {
  verdict: "wait" | "pass" | "fail";
  sample: CallSample | null;
}

export function budgetStep(prev: BudgetCheck, s: CallSample | null, quality: DrawTier, above: number, atMost: number): BudgetCheck {
  if (prev.verdict !== "wait") return prev;
  if (!s || s.quality !== quality) return { verdict: "wait", sample: s };
  if (s.calls > atMost) return { verdict: "fail", sample: s };
  return { verdict: s.calls > above ? "pass" : "wait", sample: s };
}
