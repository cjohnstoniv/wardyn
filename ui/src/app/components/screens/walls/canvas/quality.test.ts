/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The frame-rate monitor's tiers: automatic changes only drop, Ultra drops to High under its own floor even after the
// viewer's pick, the High and Low floors are unchanged, and only windows drawn by an always-running loop count. The
// hook runs on a stubbed animation frame, driven a frame at a time.
import { cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { WallsPrefs, WallsQuality } from "../walls-store";
import { QUALITY_SLOW_WINDOWS, QUALITY_WINDOW_MS, ULTRA, qualityAfterWindow, useQualityMonitor } from "./quality";

const RANK: Record<WallsQuality, number> = { "2d": 0, low: 1, high: 2, ultra: 3 };

let pending: FrameRequestCallback | null = null;

beforeEach(() => {
  pending = null;
  vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
    pending = cb;
    return 1;
  });
  vi.stubGlobal("cancelAnimationFrame", () => {
    pending = null;
  });
  vi.spyOn(performance, "now").mockReturnValue(0);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

// Draws frames at `fps` for `windows` whole windows from `from` ms, until the monitor stops asking for frames.
function drive(fps: number, windows: number, from = 0): void {
  const step = 1000 / fps;
  for (let t = from + step; t <= from + windows * QUALITY_WINDOW_MS + 1e-6 && pending; t += step) {
    const cb = pending;
    pending = null;
    cb(t);
  }
}

type Props = { quality: WallsQuality; manualQuality: boolean; always: boolean };

function mount(initial: Props) {
  const setQuality = vi.fn();
  const view = renderHook(
    ({ quality, manualQuality, always }: Props) => {
      const prefs: WallsPrefs = { reducedMotion: false, quality, manualQuality, setReducedMotion: () => {}, setQuality };
      useQualityMonitor(prefs, always);
    },
    { initialProps: initial },
  );
  return { setQuality, rerender: view.rerender };
}

describe("the frame-rate monitor's tiers", () => {
  it("never raises the tier on its own", () => {
    for (const q of ["ultra", "high", "low"] as const) {
      for (const fps of [0, 10, 29, 30, 44, 45, 54, 55, 60, 120, 240]) {
        for (let slow = 0; slow < QUALITY_SLOW_WINDOWS; slow++) {
          const { drop } = qualityAfterWindow(q, fps, slow);
          if (drop) expect(RANK[drop]).toBeLessThan(RANK[q]);
        }
      }
    }
  });

  it("drops Ultra to High after three windows under 55, even after the viewer picked Ultra, then stops at High", () => {
    const { setQuality, rerender } = mount({ quality: "ultra", manualQuality: true, always: true });
    // 50 fps: under Ultra's floor, above High's.
    drive(50, 2);
    expect(setQuality).not.toHaveBeenCalled();
    drive(50, 1, 2 * QUALITY_WINDOW_MS);
    expect(setQuality).toHaveBeenCalledTimes(1);
    expect(setQuality).toHaveBeenCalledWith("high", "auto");
    // The drop leaves the viewer's pick in force: at High the monitor asks for no frames.
    rerender({ quality: "high", manualQuality: true, always: true });
    expect(pending).toBeNull();
    expect(setQuality).toHaveBeenCalledTimes(1);
  });

  it("keeps Ultra while it draws above 55", () => {
    const { setQuality } = mount({ quality: "ultra", manualQuality: true, always: true });
    drive(60, 4);
    expect(setQuality).not.toHaveBeenCalled();
  });

  it("keeps the High and Low floors at 45 and 30", () => {
    expect(qualityAfterWindow("ultra", 54, 2)).toEqual({ slow: 0, drop: "high" });
    expect(qualityAfterWindow("ultra", 55, 2)).toEqual({ slow: 0, drop: null });
    expect(qualityAfterWindow("high", 44, 2)).toEqual({ slow: 0, drop: "low" });
    expect(qualityAfterWindow("high", 45, 2)).toEqual({ slow: 0, drop: null });
    expect(qualityAfterWindow("high", 50, 2)).toEqual({ slow: 0, drop: null });
    expect(qualityAfterWindow("low", 29, 2)).toEqual({ slow: 0, drop: "2d" });
    expect(qualityAfterWindow("low", 30, 2)).toEqual({ slow: 0, drop: null });
  });

  it("counts only windows drawn by an always-running loop", () => {
    const off = mount({ quality: "high", manualQuality: false, always: false });
    expect(pending).toBeNull();
    drive(20, 4);
    expect(off.setQuality).not.toHaveBeenCalled();
    off.rerender({ quality: "high", manualQuality: false, always: true });
    drive(20, 3);
    expect(off.setQuality).toHaveBeenCalledWith("low", "auto");
  });

  it("exports the Ultra tier's figures", () => {
    expect(ULTRA).toEqual({ dprMax: 2, triangleFactor: 1.5, dropFps: 55 });
  });
});
