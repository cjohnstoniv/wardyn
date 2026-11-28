/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's post-processing: at High, the scene, a light bloom and the output pass; at Low, none, and the
// canvas renders the scene straight to the screen.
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
