/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The scene's light and air: the three lights, the fog and its density rule, the sky and ground it adds, and what
// dispose puts back.
import {
  Color,
  DirectionalLight,
  Fog,
  FogExp2,
  HemisphereLight,
  Line,
  Mesh,
  type Object3D,
  PerspectiveCamera,
  Points,
  Scene,
  Vector3,
} from "three";
import { describe, expect, it } from "vitest";
import { mountAtmosphere, SKY_FRAGMENT } from "./atmosphere";
import { WALLS_PALETTE, WALLS_SCENE } from "./materials";

const hex = (c: Color) => `#${c.getHexString()}`;
const target = new Vector3(0, 0.6, 3);
const mount = (scene: Scene, ground = true) => mountAtmosphere(scene, { target, far: 200, ground });
const isDrawable = (o: Object3D) => o instanceof Mesh || o instanceof Line || o instanceof Points;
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
    camera.position.copy(target).add(new Vector3(0, 0, 310));
    a.update(camera);
    expect(fog.density).toBeCloseTo(0.62 / 310, 10);
  });

  it("adds the sky and the ground as 2 drawables, and the sky alone without the ground", () => {
    const withGround = new Scene();
    mount(withGround, true);
    expect(drawables(withGround)).toBe(2);
    const without = new Scene();
    mount(without, false);
    expect(drawables(without)).toBe(1);
  });

  it("removes what it added and restores the prior fog on dispose", () => {
    const scene = new Scene();
    scene.add(new Mesh());
    const prior = new Fog(0x000000, 1, 10);
    scene.fog = prior;
    const before = scene.children.length;
    const a = mount(scene);
    expect(scene.children.length).toBeGreaterThan(before);
    a.dispose();
    expect(scene.children.length).toBe(before);
    expect(scene.fog).toBe(prior);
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
