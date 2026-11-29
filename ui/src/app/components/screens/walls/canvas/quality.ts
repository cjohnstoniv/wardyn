/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The frame-rate monitor. It counts frames over 2 s windows while the canvas renders every frame (an always-running
// frame loop; a demand loop draws only on change, so its rate says nothing). Three slow windows in a row drop Ultra
// to High, High to Low, or Low to 2D. It only ever drops. Ultra is only ever the viewer's pick, so it is watched even
// after that pick; every other tier stops being watched once the viewer picks a quality. It imports no 3D code, so
// the walls route can run it without loading the 3D stack.
import * as React from "react";
import type { WallsPrefs, WallsQuality } from "../walls-store";

export const QUALITY_WINDOW_MS = 2000;
export const QUALITY_SLOW_WINDOWS = 3;

/** The Ultra tier: its pixel ratio cap, its triangle allowance over High, and the frame rate it drops to High under. */
export const ULTRA = { dprMax: 2, triangleFactor: 1.5, dropFps: 55 } as const;

type Watched = "ultra" | "high" | "low";
const FLOOR_FPS: Record<Watched, number> = { ultra: ULTRA.dropFps, high: 45, low: 30 };
const NEXT: Record<Watched, WallsQuality> = { ultra: "high", high: "low", low: "2d" };

/** One window's verdict: the quality to drop to after it, or null to stay. `slow` is the run of slow windows so far. */
export function qualityAfterWindow(quality: Watched, fps: number, slow: number): { slow: number; drop: WallsQuality | null } {
  const next = fps < FLOOR_FPS[quality] ? slow + 1 : 0;
  return next >= QUALITY_SLOW_WINDOWS ? { slow: 0, drop: NEXT[quality] } : { slow: next, drop: null };
}

/** Runs while `always` (the canvas's frame loop is "always") and the viewer has not picked a quality, or picked Ultra. */
export function useQualityMonitor(prefs: WallsPrefs, always: boolean): void {
  const { quality, manualQuality, setQuality } = prefs;
  React.useEffect(() => {
    // A drop from Ultra leaves the viewer's pick in force, so the monitor stops again at High.
    if (!always || (manualQuality && quality !== "ultra") || quality === "2d" || typeof requestAnimationFrame !== "function") return;
    let frames = 0;
    let slow = 0;
    let start = performance.now();
    let raf = requestAnimationFrame(function tick(now: number) {
      frames++;
      const elapsed = now - start;
      if (elapsed >= QUALITY_WINDOW_MS) {
        // A hidden tab stops frames; a window it stretched says nothing about the scene, so it is not counted.
        if (elapsed < QUALITY_WINDOW_MS * 2 && document.visibilityState !== "hidden") {
          const v = qualityAfterWindow(quality, (frames * 1000) / elapsed, slow);
          slow = v.slow;
          if (v.drop) {
            setQuality(v.drop, "auto");
            return;
          }
        }
        frames = 0;
        start = now;
      }
      raf = requestAnimationFrame(tick);
    });
    return () => cancelAnimationFrame(raf);
  }, [always, manualQuality, quality, setQuality]);
}
