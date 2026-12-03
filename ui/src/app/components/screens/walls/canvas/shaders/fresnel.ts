/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The glass material: an additive fresnel shell with a procedural panel pattern, a slow vertical sweep and edge lines.
// It is additive, so it fades to black with fog distance instead of mixing toward the fog colour (no fog_fragment).
import { AdditiveBlending, Color, DoubleSide, type IUniform, ShaderMaterial, UniformsLib, UniformsUtils, Vector2 } from "three";

export const GLASS_VERTEX = `varying vec2 vUv; varying vec3 vN; varying vec3 vV;
#include <fog_pars_vertex>
void main() {
  vUv = uv;
  #include <begin_vertex>
  vec4 wp = vec4( transformed, 1.0 );
  vec3 n = normal;
  #ifdef USE_INSTANCING
    wp = instanceMatrix * wp;
    n = mat3( instanceMatrix ) * n;
  #endif
  wp = modelMatrix * wp;
  vN = normalize( mat3( modelMatrix ) * n );
  vV = cameraPosition - wp.xyz;
  #include <project_vertex>
  #include <fog_vertex>
}
`;

export const GLASS_FRAGMENT = `uniform vec3 uColor; uniform float uBase; uniform float uPatAmt; uniform vec2 uRepeat; uniform float uTime; uniform float uMotion;
varying vec2 vUv; varying vec3 vN; varying vec3 vV;
#include <fog_pars_fragment>
float panel( vec2 p ) {
  vec2 f = fract( p ); vec2 w = fwidth( p );
  vec2 e = 1.0 - smoothstep( vec2( 0.0 ), w * 2.0, min( f, 1.0 - f ) );
  vec2 m = 1.0 - smoothstep( vec2( 0.0 ), w, abs( f - 0.5 ) );
  float ctr = step( max( abs( f.x - 0.5 ), abs( f.y - 0.5 ) ), 0.025 );
  return max( max( e.x, e.y ) * 0.9, max( max( m.x, m.y ) * 0.35, ctr ) );
}
void main() {
  float f6 = fract( vUv.x * 6.0 ); float w6 = fwidth( vUv.x * 6.0 );
  float ve = 1.0 - smoothstep( 0.0, w6 * 1.5, min( f6, 1.0 - f6 ) );
  float fr = pow( 1.0 - abs( dot( normalize( vN ), normalize( vV ) ) ), 2.0 );
  float grad = mix( 0.3, 1.0, vUv.y );
  float sw = ( fract( vUv.y * 0.6 - uTime * 0.06 ) - 0.5 ) * 9.0;
  float sweep = uMotion * exp( - sw * sw );
  float fy = fwidth( vUv.y );
  float top = 1.0 - smoothstep( 0.0, fy * 2.0, 1.0 - vUv.y );
  float bot = 1.0 - smoothstep( 0.0, fy * 2.0, vUv.y );
  float a = ( uBase + 0.3 * fr ) * grad + 0.1 * smoothstep( 0.62, 1.0, vUv.y ) + 0.05 * sweep + panel( vUv * uRepeat ) * uPatAmt * grad;
  float fogF = 1.0;
  #ifdef USE_FOG
    #ifdef FOG_EXP2
      fogF = exp( - fogDensity * fogDensity * vFogDepth * vFogDepth );
    #else
      fogF = 1.0 - smoothstep( fogNear, fogFar, vFogDepth );
    #endif
  #endif
  gl_FragColor = vec4( uColor * ( a + ve * 0.55 + top * 1.4 + bot * 0.45 ) * fogF, 1.0 );
  #include <tonemapping_fragment>
  #include <colorspace_fragment>
}
`;

/** Glass in one colour. `time` and `motion` are the shared scene clock's uniforms, passed by reference so every glass
 *  material reads one value. forceSinglePass keeps three from drawing a transparent double-sided material twice. */
export function makeGlass(color: string, time: IUniform<number>, motion: IUniform<number>): ShaderMaterial {
  const uniforms = UniformsUtils.merge([
    UniformsLib.fog,
    { uColor: { value: new Color(color).multiplyScalar(1.6) }, uBase: { value: 0.05 }, uPatAmt: { value: 0.16 }, uRepeat: { value: new Vector2(90, 2) } },
  ]);
  return new ShaderMaterial({
    uniforms: { ...uniforms, uTime: time, uMotion: motion },
    vertexShader: GLASS_VERTEX,
    fragmentShader: GLASS_FRAGMENT,
    transparent: true,
    depthWrite: false,
    blending: AdditiveBlending,
    side: DoubleSide,
    forceSinglePass: true,
    fog: true,
  });
}
