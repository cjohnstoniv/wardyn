/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Owns resources.cpu_millis and resources.memory_mib (Review's Limits group), and a macOS VM's pre-fill of them.

import type { GuidedFacts, RunIntent } from "../draft/run-intent";
import { withKeys } from "./lens-keys";

export const setCpu = (intent: RunIntent, cpuMillis: number): RunIntent =>
  withKeys(intent, { resources: { ...intent.resources, cpu_millis: cpuMillis } });

export const setMemory = (intent: RunIntent, memoryMib: number): RunIntent =>
  withKeys(intent, { resources: { ...intent.resources, memory_mib: memoryMib } });

/** The smallest run a macOS VM takes: the base's own minimum. */
export interface MacOSMinimum { cpuMillis: number; memoryMib: number }

/** A macOS VM starts the CPU and memory ask at the base's minimum, visibly; an ask already above it stays. */
export const startAtMinimum = (intent: RunIntent, min: MacOSMinimum): RunIntent =>
  withKeys(intent, {
    resources: {
      ...intent.resources,
      cpu_millis: Math.max(intent.resources?.cpu_millis ?? 0, min.cpuMillis),
      memory_mib: Math.max(intent.resources?.memory_mib ?? 0, min.memoryMib),
    },
  });

/** True when the ask is exactly the macOS minimum: the test for Review's "Mac minimum" chip, not a record of how it got there. */
export const atMinimum = (intent: RunIntent, min: MacOSMinimum): boolean =>
  intent.resources?.cpu_millis === min.cpuMillis && intent.resources?.memory_mib === min.memoryMib;

type MacOSFill = NonNullable<GuidedFacts["macosFill"]>;
const FIGURES = ["cpu_millis", "memory_mib"] as const;

/** The figures choosing macOS filled in, with the numbers it set and what each held before: one the ask already held at or above the minimum is the person's. */
export const minimumFill = (intent: RunIntent, min: MacOSMinimum): MacOSFill => {
  const fill: MacOSFill = {};
  for (const key of FIGURES) {
    const floor = key === "cpu_millis" ? min.cpuMillis : min.memoryMib;
    const held = intent.resources?.[key];
    if ((held ?? 0) >= floor) continue;
    fill[key] = floor;
    if (held !== undefined) fill.was = { ...fill.was, [key]: held };
  }
  return fill;
};

/** On a draft already on macOS, a new minimum (another pool's) raises the figures under it: the fill now names those figures at their new numbers, keeps what each held before the first fill, and keeps every other recorded one. */
export const refillMinimum = (intent: RunIntent, fill: GuidedFacts["macosFill"], min: MacOSMinimum): GuidedFacts["macosFill"] => {
  const raised = minimumFill(intent, min);
  if (!Object.keys(raised).length) return fill;
  const was = { ...fill?.was };
  for (const key of FIGURES) if (fill?.[key] === undefined && raised.was?.[key] !== undefined) was[key] = raised.was[key];
  return { ...fill, ...raised, was: Object.keys(was).length ? was : undefined };
};

/** The fill without one figure: a figure the person sets is theirs, even when they set it back to the number filled in. */
export function disownFill(fill: GuidedFacts["macosFill"], key: (typeof FIGURES)[number]): GuidedFacts["macosFill"] {
  if (fill?.[key] === undefined) return fill;
  const { [key]: _owned, was, ...rest } = fill;
  const { [key]: _was, ...others } = was ?? {};
  return Object.keys(rest).length ? { ...rest, ...(Object.keys(others).length && { was: others }) } : undefined;
}

/** Leaving macOS puts back what the pre-fill replaced, none included, and only while each figure is still the number it filled in. */
export function dropMinimum(intent: RunIntent, fill: GuidedFacts["macosFill"]): RunIntent {
  const owned = FIGURES.filter((key) => fill?.[key] !== undefined && intent.resources?.[key] === fill[key]);
  if (!owned.length) return intent;
  const resources = { ...intent.resources };
  for (const key of owned) {
    const was = fill?.was?.[key];
    if (was === undefined) delete resources[key];
    else resources[key] = was;
  }
  return withKeys(intent, { resources: Object.keys(resources).length ? resources : undefined });
}

/** True when either figure of the ask is under the macOS minimum. */
export const belowMinimum = (intent: RunIntent, min: MacOSMinimum): boolean =>
  (intent.resources?.cpu_millis ?? min.cpuMillis) < min.cpuMillis || (intent.resources?.memory_mib ?? min.memoryMib) < min.memoryMib;

/** A CPU count as typed ("2", "0.5") in milli-CPU, or undefined when it is not a positive number. */
export function parseCpuMillis(text: string): number | undefined {
  const n = Number(text);
  return text.trim() !== "" && Number.isFinite(n) && Math.round(n * 1000) > 0 ? Math.round(n * 1000) : undefined;
}

/** A memory size as typed, in whole MiB, or undefined when it is not a positive whole number. Takes "8,192", as Review prints it. */
export function parseMemoryMib(text: string): number | undefined {
  const n = Number(/^\s*\d{1,3}(,\d{3})+\s*$/.test(text) ? text.replace(/,/g, "") : text);
  return text.trim() !== "" && Number.isInteger(n) && n > 0 ? n : undefined;
}
