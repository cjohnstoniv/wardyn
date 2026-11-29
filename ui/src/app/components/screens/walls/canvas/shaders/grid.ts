/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The ground material: a dark base with grid lines every 2 and 10 units and a faint glow at the centre, all computed
// in the shader from world position.
import { Color, ShaderMaterial, UniformsLib, UniformsUtils } from "three";

export const GROUND_VERTEX = `varying vec3 vW;
#include <fog_pars_vertex>
void main() {
  #include <begin_vertex>
  vec4 wp = vec4( transformed, 1.0 );
  #ifdef USE_INSTANCING
    wp = instanceMatrix * wp;
  #endif
  vW = ( modelMatrix * wp ).xyz;
  #include <project_vertex>
  #include <fog_vertex>
}
`;

export const GROUND_FRAGMENT = `uniform vec3 uBase; uniform vec3 uLine; uniform vec3 uGlow;
varying vec3 vW;
#include <fog_pars_fragment>
float gridL( vec2 p, float s, float w ) { vec2 q = p / s; vec2 g = abs( fract( q - 0.5 ) - 0.5 ) / ( fwidth( q ) * w ); return 1.0 - min( min( g.x, g.y ), 1.0 ); }
void main() {
  float r = length( vW.xz );
  vec3 c = uBase + uLine * ( gridL( vW.xz, 2.0, 1.0 ) * 0.5 + gridL( vW.xz, 10.0, 1.3 ) * 1.1 );
  c += uGlow * 0.045 * exp( - r * r / 3000.0 );
  gl_FragColor = vec4( c, 1.0 );
  #include <tonemapping_fragment>
  #include <colorspace_fragment>
  #include <fog_fragment>
}
`;

/** The ground in its base, line and glow colours. */
export function makeGround(base: string, line: string, glow: string): ShaderMaterial {
  return new ShaderMaterial({
    uniforms: UniformsUtils.merge([UniformsLib.fog, { uBase: { value: new Color(base) }, uLine: { value: new Color(line) }, uGlow: { value: new Color(glow) } }]),
    vertexShader: GROUND_VERTEX,
    fragmentShader: GROUND_FRAGMENT,
    fog: true,
  });
}
