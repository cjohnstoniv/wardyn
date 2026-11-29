/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The scene's light and air: a hemisphere light, a sun and a rim light; exponential fog in the sky's horizon colour,
// thinned as the camera pulls back; a sky sphere drawn behind everything; and, when asked, a ground plane. Nothing
// here carries a model node id, so it is never picked or labelled.
import {
  BackSide,
  type Camera,
  Color,
  DirectionalLight,
  type Fog,
  FogExp2,
  HemisphereLight,
  type Light,
  Mesh,
  PlaneGeometry,
  type Scene,
  ShaderMaterial,
  SphereGeometry,
  type Vector3,
} from "three";
import { materialFor, WALLS_PALETTE, WALLS_SCENE } from "./materials";

/** The sky sphere and the ground plane. */
export const ATMOSPHERE_DRAWABLES = 2;

export const SKY_VERTEX =
  "varying vec3 vP;\nvoid main() { vP = normalize( position ); gl_Position = projectionMatrix * modelViewMatrix * vec4( position, 1.0 ); }\n";

export const SKY_FRAGMENT =
  "uniform vec3 uTop; uniform vec3 uHor; varying vec3 vP;\nvoid main() {\n  float h = clamp( vP.y, 0.0, 1.0 );\n  gl_FragColor = vec4( mix( uHor, uTop, pow( h, 0.45 ) ), 1.0 );\n  #include <tonemapping_fragment>\n  #include <colorspace_fragment>\n}\n";

const FOG_DENSITY = 0.0055;
const FOG_SPAN = 0.62;
const FOG_MIN_DISTANCE = 120;

export interface Atmosphere {
  /** Centres the sky on the camera and sets the fog density from the camera's distance to the target. */
  update(camera: Camera): void;
  /** Removes what it added and restores the scene's prior fog. The ground's material is shared and is kept. */
  dispose(): void;
}

export function mountAtmosphere(scene: Scene, opts: { target: Vector3; far: number; ground: boolean }): Atmosphere {
  const hemi = new HemisphereLight(WALLS_SCENE.lightSky, WALLS_SCENE.lightGround, 3);
  const sun = new DirectionalLight(WALLS_SCENE.lightSun, 3);
  sun.position.set(-50, 90, 40);
  const rim = new DirectionalLight(WALLS_PALETTE.primary, 1.2);
  rim.position.set(40, 20, -70);
  const lights: Light[] = [hemi, sun, rim];

  const priorFog: Fog | FogExp2 | null = scene.fog;
  const fog = new FogExp2(WALLS_SCENE.skyHorizon, FOG_DENSITY);
  scene.fog = fog;

  const skyMaterial = new ShaderMaterial({
    uniforms: { uTop: { value: new Color(WALLS_SCENE.skyTop) }, uHor: { value: new Color(WALLS_SCENE.skyHorizon) } },
    vertexShader: SKY_VERTEX,
    fragmentShader: SKY_FRAGMENT,
    side: BackSide,
    depthWrite: false,
    fog: false,
  });
  const sky = new Mesh(new SphereGeometry(0.9 * opts.far, 32, 16), skyMaterial);
  sky.renderOrder = -10;
  sky.frustumCulled = false;
  const meshes: Mesh[] = [sky];

  if (opts.ground) {
    const ground = new Mesh(new PlaneGeometry(1600, 1600), materialFor("border", "ground"));
    ground.rotation.x = -Math.PI / 2;
    meshes.push(ground);
  }

  scene.add(...lights, ...meshes);

  return {
    update(camera) {
      // The sky follows the camera, so no pull-back reaches its shell; its gradient reads the object-space direction.
      sky.position.copy(camera.position);
      fog.density = FOG_SPAN / Math.max(FOG_MIN_DISTANCE, camera.position.distanceTo(opts.target));
    },
    dispose() {
      scene.remove(...lights, ...meshes);
      if (scene.fog === fog) scene.fog = priorFog;
      for (const l of lights) l.dispose();
      for (const m of meshes) m.geometry.dispose();
      skyMaterial.dispose();
    },
  };
}
