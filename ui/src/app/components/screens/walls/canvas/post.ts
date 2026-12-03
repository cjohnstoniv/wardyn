/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's post-processing: at High and Ultra, the scene, a bloom and the output pass, which applies the tone
// mapping (Ultra differs from High only in the canvas's pixel ratio); at Low, none, and the canvas renders the scene
// straight to the screen with no tone mapping. The composer and every pass it holds are freed when the quality changes
// and on unmount: the composer's own dispose frees only its targets and copy pass, not the bloom's or the output pass's
// targets and materials.
import * as React from "react";
import {
  type Camera,
  HalfFloatType,
  NeutralToneMapping,
  NoToneMapping,
  type Scene,
  type ToneMapping,
  Vector2,
  type WebGLRenderer,
  WebGLRenderTarget,
} from "three";
import { EffectComposer } from "three/addons/postprocessing/EffectComposer.js";
import { OutputPass } from "three/addons/postprocessing/OutputPass.js";
import { RenderPass } from "three/addons/postprocessing/RenderPass.js";
import { UnrealBloomPass } from "three/addons/postprocessing/UnrealBloomPass.js";

/** The bloom at each tier that has one. */
export const BLOOM = {
  high: { strength: 0.72, radius: 0.55, threshold: 0.82 },
  ultra: { strength: 0.72, radius: 0.55, threshold: 0.82 },
} as const;

/** The draw calls the passes add to a frame: the bloom's 13 (5 mips) and the output pass's 1. */
export const POST_CALLS = 14;

/** Low draws flat; every tier with a composer maps tones, applied once by the output pass. */
export function toneMappingFor(q: "low" | "high" | "ultra"): ToneMapping {
  return q === "low" ? NoToneMapping : NeutralToneMapping;
}

/** Sets the renderer's tone mapping for the quality, then returns the composer, or null at Low. */
export function makeComposer(gl: WebGLRenderer, scene: Scene, camera: Camera, quality: "ultra" | "high" | "low"): EffectComposer | null {
  gl.toneMapping = toneMappingFor(quality);
  if (quality === "low") return null;
  const b = BLOOM[quality];
  // A passed target fixes the composer's size at the target's, so it is sized from the renderer at once.
  const composer = new EffectComposer(gl, new WebGLRenderTarget(1, 1, { type: HalfFloatType, samples: 4 }));
  composer.addPass(new RenderPass(scene, camera));
  composer.addPass(new UnrealBloomPass(new Vector2(1, 1), b.strength, b.radius, b.threshold));
  composer.addPass(new OutputPass());
  const s = gl.getSize(new Vector2());
  sizeComposer(composer, s.x, s.y, gl.getPixelRatio());
  return composer;
}

/** Resizes both of the composer's targets and every pass to the canvas's size at its pixel ratio. */
export function sizeComposer(c: EffectComposer, width: number, height: number, dpr: number): void {
  c.setPixelRatio(dpr);
  c.setSize(width, height);
}

/** Frees every pass the composer holds, then the composer. */
export function disposeComposer(composer: EffectComposer): void {
  for (const pass of composer.passes) pass.dispose();
  composer.dispose();
}

/** The composer for the quality, made again when an input changes; the one it replaces is freed with its passes. */
export function useComposer(
  gl: WebGLRenderer,
  scene: Scene,
  camera: Camera,
  quality: "ultra" | "high" | "low",
  invalidate: () => void,
): React.RefObject<EffectComposer | null> {
  const composer = React.useRef<EffectComposer | null>(null);
  React.useEffect(() => {
    const c = makeComposer(gl, scene, camera, quality);
    composer.current = c;
    invalidate();
    return () => {
      if (c) disposeComposer(c);
      composer.current = null;
    };
  }, [gl, scene, camera, quality, invalidate]);
  return composer;
}
