/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The slits and plinth materials: three's standard material with an emissive pattern injected after its emissive map
// chunk. The GLSL is the same for every tone, and the tone's values live only in uniforms, so one fixed program cache
// key serves them all. The per-instance phase comes from gl_InstanceID, which exists only in the vertex stage, so it
// reaches the fragment as a varying; there is no per-instance attribute.
import { type Color, type IUniform, MeshStandardMaterial } from "three";

export const SLIT_VERTEX_PARS = "varying vec3 vSlitPos;\nvarying vec3 vSlitNormal;\nvarying float vSlitPhase;\n";
export const SLIT_VERTEX = "vSlitPos = position;\nvSlitNormal = normal;\n#ifdef USE_INSTANCING\nvSlitPhase = fract( sin( float( gl_InstanceID ) * 12.9898 ) * 43758.5453 ) * 6.2832;\n#else\nvSlitPhase = 0.0;\n#endif\n";
export const SLIT_FRAGMENT_PARS = "uniform vec3 uSlit;\nuniform float uRate;\nuniform float uAmp;\nuniform float uTime;\nuniform float uMotion;\nvarying vec3 vSlitPos;\nvarying vec3 vSlitNormal;\nvarying float vSlitPhase;\n";
export const SLIT_FRAGMENT = "{\n  float side = 1.0 - step( 0.5, abs( vSlitNormal.y ) );\n  float u = abs( vSlitNormal.x ) > abs( vSlitNormal.z ) ? vSlitPos.z : vSlitPos.x;\n  float s = step( 0.6, fract( vSlitPos.y * 2.5 ) ) * step( 0.35, fract( u * 1.25 ) ) * side;\n  totalEmissiveRadiance += uSlit * s * ( 1.0 + uMotion * uAmp * sin( uTime * uRate + vSlitPhase ) );\n}\n";
export const PLINTH_FRAGMENT = "{\n  float topF = step( 0.5, vSlitNormal.y );\n  vec2 q = vSlitPos.xz * 3.0;\n  vec2 g = abs( fract( q - 0.5 ) - 0.5 ) / fwidth( q );\n  totalEmissiveRadiance += uSlit * ( 1.0 - min( min( g.x, g.y ), 1.0 ) ) * topF * 3.0;\n}\n";

/** The uniforms the injected GLSL reads. `uTime` and `uMotion` are the shared scene clock's, by reference. */
export interface SlitUniforms {
  uSlit: IUniform<Color>;
  uRate: IUniform<number>;
  uAmp: IUniform<number>;
  uTime: IUniform<number>;
  uMotion: IUniform<number>;
}

function injected(color: string, roughness: number, metalness: number, key: string, fragment: string, slit: SlitUniforms): MeshStandardMaterial {
  const m = new MeshStandardMaterial({ color, roughness, metalness });
  m.customProgramCacheKey = () => key;
  m.userData.slit = slit;
  m.onBeforeCompile = (shader) => {
    Object.assign(shader.uniforms, m.userData.slit);
    shader.vertexShader = shader.vertexShader
      .replace("#include <common>", "#include <common>\n" + SLIT_VERTEX_PARS)
      .replace("#include <project_vertex>", "#include <project_vertex>\n" + SLIT_VERTEX);
    shader.fragmentShader = shader.fragmentShader
      .replace("#include <common>", "#include <common>\n" + SLIT_FRAGMENT_PARS)
      .replace("#include <emissivemap_fragment>", "#include <emissivemap_fragment>\n" + fragment);
  };
  return m;
}

/** A building body with lit window slits on its sides. */
export const makeSlits = (body: string, slit: SlitUniforms): MeshStandardMaterial => injected(body, 0.55, 0.15, "walls-slits", SLIT_FRAGMENT, slit);

/** A plinth with an emissive grid on its top face. */
export const makePlinth = (body: string, slit: SlitUniforms): MeshStandardMaterial => injected(body, 0.85, 0.1, "walls-plinth", PLINTH_FRAGMENT, slit);
