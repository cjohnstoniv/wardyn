/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composer's tone mapping and size, on three's real passes: Low leaves the renderer flat; High maps tones and
// sizes both targets and every pass from the renderer, at its pixel ratio.
import { HalfFloatType, PerspectiveCamera, Scene, type Vector2, type WebGLRenderer } from "three";
import type { UnrealBloomPass } from "three/addons/postprocessing/UnrealBloomPass.js";
import { describe, expect, it } from "vitest";
import { BLOOM, makeComposer, sizeComposer, toneMappingFor } from "./post";

const fakeGl = () => ({ toneMapping: 0, getPixelRatio: () => 1.5, getSize: (v: Vector2) => v.set(800, 600) });
const scene = new Scene();
const camera = new PerspectiveCamera();

describe("the composer's tone mapping and size", () => {
  it("maps tones with Neutral at High and none at Low", () => {
    expect(toneMappingFor("high")).toBe(7);
    expect(toneMappingFor("low")).toBe(0);
  });

  it("makes no composer at Low and leaves the renderer flat", () => {
    const fake = fakeGl();
    expect(makeComposer(fake as never, scene, camera, "low")).toBeNull();
    expect(fake.toneMapping).toBe(0);
  });

  it("at High sizes both targets from the renderer at its pixel ratio, with the bloom's figures", () => {
    const fake = fakeGl();
    const c = makeComposer(fake as never, scene, camera, "high");
    expect(c).not.toBeNull();
    if (!c) return;
    for (const t of [c.renderTarget1, c.renderTarget2]) {
      expect([t.width, t.height]).toEqual([1200, 900]);
      expect(t.samples).toBe(4);
      expect(t.texture.type).toBe(HalfFloatType);
    }
    expect(fake.toneMapping).toBe(7);
    expect(c.passes).toHaveLength(3);
    const bloom = c.passes[1] as UnrealBloomPass;
    expect({ strength: bloom.strength, radius: bloom.radius, threshold: bloom.threshold }).toEqual(BLOOM.high);
  });

  it("resizes both targets and the bloom's half-size target", () => {
    const c = makeComposer(fakeGl() as unknown as WebGLRenderer, scene, camera, "high");
    expect(c).not.toBeNull();
    if (!c) return;
    sizeComposer(c, 640, 480, 1);
    for (const t of [c.renderTarget1, c.renderTarget2]) expect([t.width, t.height]).toEqual([640, 480]);
    expect((c.passes[1] as UnrealBloomPass).renderTargetBright.width).toBe(320);
  });
});
