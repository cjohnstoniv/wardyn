/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's materials: one per (tone, use). The solid, line and glow uses are plain colours from the `.dark`
// tokens of theme.css; glass, slits, plinth and ground are the shaders in ./shaders, whose motion reads the shared
// clock below. The scene builders take materials by use name, so a later material change edits this file only. An
// InstancedMesh may use these materials (one mesh per tone), but none sets instance colours: those multiply the
// material colour, so every instance would be tinted by the tone. A cached material is never changed after it is made.
import { AdditiveBlending, Color, LineBasicMaterial, type Material, MeshBasicMaterial } from "three";
import type { Tone } from "../walls-model";
import { makeGlass } from "./shaders/fresnel";
import { makeGround } from "./shaders/grid";
import { makePlinth, makeSlits, type SlitUniforms } from "./shaders/windows";

/** Each tone's `.dark` token value; materials.test.ts holds them equal to theme.css. */
export const WALLS_PALETTE: Record<Tone, string> = {
  primary: "#14b8a6",
  cyan: "#06b6d4",
  danger: "#f87171",
  warning: "#f59e0b",
  muted: "#a3a3a3", // --muted-foreground; --muted is a fill, too dark to draw with
  border: "#262626",
  violet: "#b9a2ff",
  info: "#60a5fa",
  foreground: "#ededed",
};

/** The scene's fixed colours; scene-tokens.test.ts holds them equal to the `--walls-*` tokens in theme.css `:root`. */
export const WALLS_SCENE = { skyTop: "#040506", skyHorizon: "#0b1315", ground: "#060708", grid: "#1d2c2e", building: "#1a262b", plinth: "#12191c", windowDim: "#0c1316", windowRun: "#c9fbf3", lightSky: "#2c5258", lightGround: "#0b1012", lightSun: "#d5efeb" } as const;

/** The shared scene clock: advances once per frame by the capped frame time, and stands still while motion is off. */
export const WALLS_TIME = { value: 0 };
export const WALLS_MOTION = { value: 1 };
let lastTick = -1;
export function setWallsMotion(on: boolean): void { WALLS_MOTION.value = on ? 1 : 0; }
export function tickWallsTime(): void {
  const t = performance.now() / 1000;
  if (lastTick >= 0 && WALLS_MOTION.value === 1) WALLS_TIME.value += Math.min(0.05, t - lastTick);
  lastTick = t;
}

export type MaterialUse = "solid" | "line" | "glow" | "glass" | "slits" | "plinth" | "ground";

const cache = new Map<string, Material>();

/** The slit glow and its pulse come from the mesh's tone: live runs pulse, held runs pulse amber, ended runs are dim
 *  and every other tone glows faintly without a pulse. */
function slitUniforms(tone: Tone): SlitUniforms {
  const [color, rate, amp] =
    tone === "foreground" ? [new Color(WALLS_SCENE.windowRun), 2.3, 0.22]
    : tone === "warning" ? [new Color(WALLS_PALETTE.warning), 1.2, 0.25]
    : tone === "muted" ? [new Color(WALLS_SCENE.windowDim), 0, 0]
    : [new Color(WALLS_SCENE.windowRun).multiplyScalar(0.2), 0, 0];
  return { uSlit: { value: color }, uRate: { value: rate }, uAmp: { value: amp }, uTime: WALLS_TIME, uMotion: WALLS_MOTION };
}

function plinthUniforms(): SlitUniforms {
  return { uSlit: { value: new Color(WALLS_SCENE.grid) }, uRate: { value: 0 }, uAmp: { value: 0 }, uTime: WALLS_TIME, uMotion: WALLS_MOTION };
}

function shaded(tone: Tone, use: "glass" | "slits" | "plinth" | "ground"): Material {
  const m =
    use === "glass" ? makeGlass(WALLS_PALETTE[tone], WALLS_TIME, WALLS_MOTION)
    : use === "slits" ? makeSlits(WALLS_SCENE.building, slitUniforms(tone))
    : use === "plinth" ? makePlinth(WALLS_SCENE.plinth, plinthUniforms())
    : makeGround(WALLS_SCENE.ground, WALLS_SCENE.grid, WALLS_PALETTE.primary);
  m.onBeforeRender = tickWallsTime;
  return m;
}

function make(tone: Tone, use: MaterialUse): Material {
  if (use !== "solid" && use !== "line" && use !== "glow") return shaded(tone, use);
  const color = new Color(WALLS_PALETTE[tone]);
  if (use === "line") return new LineBasicMaterial({ color });
  if (use === "glow") return new MeshBasicMaterial({ color, transparent: true, opacity: 0.9, blending: AdditiveBlending, depthWrite: false });
  return new MeshBasicMaterial({ color });
}

/** The material for a tone and a use, shared by every caller. */
export function materialFor(tone: Tone, use: MaterialUse): Material {
  const key = `${tone}:${use}`;
  let m = cache.get(key);
  if (!m) {
    m = make(tone, use);
    cache.set(key, m);
  }
  return m;
}
