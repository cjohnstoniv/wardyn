/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's post-processing: at High, the scene, a light bloom and the output pass; at Low, none, and the
// canvas renders the scene straight to the screen. The composer and every pass it holds are freed when the quality
// changes and on unmount: the composer's own dispose frees only its targets and copy pass, not the bloom's or the
// output pass's targets and materials.
import * as React from "react";
import { type Camera, type Scene, Vector2, type WebGLRenderer } from "three";
import { EffectComposer } from "three/addons/postprocessing/EffectComposer.js";
import { OutputPass } from "three/addons/postprocessing/OutputPass.js";
import { RenderPass } from "three/addons/postprocessing/RenderPass.js";
import { UnrealBloomPass } from "three/addons/postprocessing/UnrealBloomPass.js";

const BLOOM = { threshold: 0.85, strength: 0.6, radius: 0.4 };

export function makeComposer(gl: WebGLRenderer, scene: Scene, camera: Camera, quality: "high" | "low"): EffectComposer | null {
  if (quality !== "high") return null;
  const size = gl.getSize(new Vector2());
  const composer = new EffectComposer(gl);
  composer.addPass(new RenderPass(scene, camera));
  composer.addPass(new UnrealBloomPass(size, BLOOM.strength, BLOOM.radius, BLOOM.threshold));
  composer.addPass(new OutputPass());
  return composer;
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
  quality: "high" | "low",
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
