/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The scene's light and air: the three lights, the fog and its density rule, the sky and ground it adds, and what
// dispose puts back.
import {
  BackSide,
  Color,
  DirectionalLight,
  Fog,
  FogExp2,
  HemisphereLight,
  Line,
  Mesh,
  type Object3D,
  PerspectiveCamera,
  PlaneGeometry,
  Points,
  Scene,
  ShaderMaterial,
  SphereGeometry,
  Vector3,
} from "three";
import { describe, expect, it } from "vitest";
import { ATMOSPHERE_DRAWABLES, mountAtmosphere, SKY_FRAGMENT } from "./atmosphere";
import { materialFor, WALLS_PALETTE, WALLS_SCENE } from "./materials";

const hex = (c: Color) => `#${c.getHexString()}`;
const target = new Vector3(0, 0.6, 3);
const mount = (scene: Scene, ground = true) => mountAtmosphere(scene, { target, far: 200, ground });
const isDrawable = (o: Object3D) => o instanceof Mesh || o instanceof Line || o instanceof Points;
const skyOf = (scene: Scene) => scene.children.find((o): o is Mesh => o instanceof Mesh && o.geometry instanceof SphereGeometry);
const groundOf = (scene: Scene) => scene.children.find((o): o is Mesh => o instanceof Mesh && o.geometry instanceof PlaneGeometry);
const drawables = (scene: Scene) => {
  let n = 0;
  scene.traverse((o) => {
    if (isDrawable(o)) n++;
  });
  return n;
};

describe("the scene's atmosphere", () => {
  it("adds a hemisphere light, a sun and a rim in the scene tokens, at their places", () => {
    const scene = new Scene();
    mount(scene);
    const hemi = scene.children.filter((o): o is HemisphereLight => o instanceof HemisphereLight);
    const dirs = scene.children.filter((o): o is DirectionalLight => o instanceof DirectionalLight);
    expect(hemi).toHaveLength(1);
    expect(hex(hemi[0].color)).toBe(WALLS_SCENE.lightSky);
    expect(hex(hemi[0].groundColor)).toBe(WALLS_SCENE.lightGround);
    expect(hemi[0].intensity).toBe(3);
    expect(dirs).toHaveLength(2);
    const [sun, rim] = dirs;
    expect(hex(sun.color)).toBe(WALLS_SCENE.lightSun);
    expect(sun.intensity).toBe(3);
    expect(sun.position.toArray()).toEqual([-50, 90, 40]);
    expect(hex(rim.color)).toBe(WALLS_PALETTE.primary);
    expect(rim.intensity).toBe(1.2);
    expect(rim.position.toArray()).toEqual([40, 20, -70]);
  });

  it("sets exponential fog in the horizon colour, thinned with the camera's distance past 120", () => {
    const scene = new Scene();
    const a = mount(scene);
    expect(scene.fog).toBeInstanceOf(FogExp2);
    const fog = scene.fog as FogExp2;
    expect(hex(fog.color)).toBe(WALLS_SCENE.skyHorizon);
    const camera = new PerspectiveCamera();
    camera.position.copy(target).add(new Vector3(0, 0, 60));
    a.update(camera);
    expect(fog.density).toBeCloseTo(0.62 / 120, 10);
    expect(skyOf(scene)?.position.toArray()).toEqual(camera.position.toArray());
    camera.position.copy(target).add(new Vector3(0, 0, 310));
    a.update(camera);
    expect(fog.density).toBeCloseTo(0.62 / 310, 10);
    expect(skyOf(scene)?.position.toArray()).toEqual(camera.position.toArray());
  });

  it("adds the sky and the ground as its drawables, and the sky alone without the ground", () => {
    const withGround = new Scene();
    mount(withGround, true);
    expect(drawables(withGround)).toBe(ATMOSPHERE_DRAWABLES);
    const without = new Scene();
    mount(without, false);
    expect(drawables(without)).toBe(1);
  });

  it("draws the sky behind everything around the camera, and the ground flat in the shared ground material", () => {
    const scene = new Scene();
    mount(scene);
    const sky = skyOf(scene);
    const ground = groundOf(scene);
    if (!sky || !ground) throw new Error("no sky or ground");
    const m = sky.material as ShaderMaterial;
    expect(m).toBeInstanceOf(ShaderMaterial);
    expect(m.side).toBe(BackSide);
    expect(m.depthWrite).toBe(false);
    expect(m.fog).toBe(false);
    expect(sky.renderOrder).toBe(-10);
    expect(sky.frustumCulled).toBe(false);
    expect((sky.geometry as SphereGeometry).parameters.radius).toBeCloseTo(0.9 * 200, 10);
    expect(ground.rotation.x).toBeCloseTo(-Math.PI / 2, 10);
    expect(ground.rotation.y).toBe(0);
    expect(ground.rotation.z).toBe(0);
    expect(ground.material).toBe(materialFor("border", "ground"));
    expect(sky.userData.nodeId).toBeUndefined();
    expect(ground.userData.nodeId).toBeUndefined();
  });

  it("removes what it added and restores the prior fog on dispose", () => {
    const scene = new Scene();
    scene.add(new Mesh());
    const prior = new Fog(0x000000, 1, 10);
    scene.fog = prior;
    const before = scene.children.length;
    const a = mount(scene);
    expect(scene.children.length).toBeGreaterThan(before);
    const sky = skyOf(scene);
    const ground = groundOf(scene);
    if (!sky || !ground) throw new Error("no sky or ground");
    const freed = { skyGeometry: 0, groundGeometry: 0, skyMaterial: 0, groundMaterial: 0 };
    sky.geometry.addEventListener("dispose", () => freed.skyGeometry++);
    ground.geometry.addEventListener("dispose", () => freed.groundGeometry++);
    (sky.material as ShaderMaterial).addEventListener("dispose", () => freed.skyMaterial++);
    const shared = materialFor("border", "ground");
    const onShared = () => freed.groundMaterial++;
    shared.addEventListener("dispose", onShared);
    a.dispose();
    shared.removeEventListener("dispose", onShared);
    expect(scene.children.length).toBe(before);
    expect(scene.fog).toBe(prior);
    expect(freed).toEqual({ skyGeometry: 1, groundGeometry: 1, skyMaterial: 1, groundMaterial: 0 });
  });

  it("uses no state colour for any light or the fog", () => {
    const scene = new Scene();
    mount(scene);
    const colours: Color[] = [(scene.fog as FogExp2).color];
    for (const o of scene.children) {
      if (o instanceof HemisphereLight) colours.push(o.color, o.groundColor);
      else if (o instanceof DirectionalLight) colours.push(o.color);
    }
    const banned = [new Color(WALLS_PALETTE.danger).getHex(), new Color(WALLS_PALETTE.warning).getHex()];
    for (const c of colours) expect(banned).not.toContain(c.getHex());
  });

  it("writes the sky's fragment colour through the output colour space", () => {
    expect(SKY_FRAGMENT).toContain("colorspace_fragment");
  });
});
