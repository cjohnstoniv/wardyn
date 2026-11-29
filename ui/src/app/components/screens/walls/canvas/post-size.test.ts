/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composer's tone mapping and size, on three's real passes: Low leaves the renderer flat; High and Ultra map tones
// and size both targets and every pass from the renderer, at its pixel ratio.
import { HalfFloatType, PerspectiveCamera, Scene, type Vector2, type WebGLRenderer } from "three";
import { OutputPass } from "three/addons/postprocessing/OutputPass.js";
import { RenderPass } from "three/addons/postprocessing/RenderPass.js";
import { UnrealBloomPass } from "three/addons/postprocessing/UnrealBloomPass.js";
import { describe, expect, it } from "vitest";
import { BLOOM, disposeComposer, makeComposer, POST_CALLS, sizeComposer, toneMappingFor } from "./post";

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
    fake.toneMapping = 7;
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
    expect(c.passes[0]).toBeInstanceOf(RenderPass);
    expect(c.passes[1]).toBeInstanceOf(UnrealBloomPass);
    expect(c.passes[2]).toBeInstanceOf(OutputPass);
    const bloom = c.passes[1] as UnrealBloomPass;
    expect({ strength: bloom.strength, radius: bloom.radius, threshold: bloom.threshold }).toEqual(BLOOM.high);
    // Two blurs per mip, the bright pass, the composite and the blend back, then the output pass.
    expect(POST_CALLS).toBe(2 * bloom.nMips + 3 + 1);
  });

  it("at Ultra sizes both targets as High does, with Ultra's bloom and Neutral tone mapping", () => {
    const fake = fakeGl();
    const c = makeComposer(fake as never, scene, camera, "ultra");
    expect(c).not.toBeNull();
    if (!c) return;
    for (const t of [c.renderTarget1, c.renderTarget2]) {
      expect([t.width, t.height]).toEqual([1200, 900]);
      expect(t.samples).toBe(4);
    }
    const bloom = c.passes[1] as UnrealBloomPass;
    expect({ strength: bloom.strength, radius: bloom.radius, threshold: bloom.threshold }).toEqual(BLOOM.ultra);
    expect(fake.toneMapping).toBe(7);
    disposeComposer(c);
  });

  it("frees both composer targets and the bloom's bright target once", () => {
    const c = makeComposer(fakeGl() as never, scene, camera, "high");
    if (!c) throw new Error("no composer");
    const bloom = c.passes[1] as UnrealBloomPass;
    const freed = [0, 0, 0];
    [c.renderTarget1, c.renderTarget2, bloom.renderTargetBright].forEach((t, i) => t.addEventListener("dispose", () => freed[i]++));
    disposeComposer(c);
    expect(freed).toEqual([1, 1, 1]);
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
