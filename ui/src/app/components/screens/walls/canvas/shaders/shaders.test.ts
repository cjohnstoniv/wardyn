/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// jsdom and node have no WebGL, so these tests check the shader sources, the onBeforeCompile output on three's own
// standard shader, and the material flags; they cannot prove that a driver compiles and links the program.
import {
  AdditiveBlending,
  Color,
  DoubleSide,
  type Material,
  MeshBasicMaterial,
  MeshStandardMaterial,
  ShaderLib,
  ShaderMaterial,
  type WebGLProgramParametersWithUniforms,
  type WebGLRenderer,
} from "three";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Tone } from "../../walls-model";
import { type MaterialUse, materialFor, setWallsMotion, tickWallsTime, WALLS_MOTION, WALLS_PALETTE, WALLS_SCENE, WALLS_TIME } from "../materials";
import { GLASS_FRAGMENT, GLASS_VERTEX } from "./fresnel";
import { GROUND_FRAGMENT, GROUND_VERTEX } from "./grid";
import { PLINTH_FRAGMENT, SLIT_FRAGMENT, SLIT_FRAGMENT_PARS, SLIT_VERTEX, SLIT_VERTEX_PARS, type SlitUniforms } from "./windows";

const TONES: Tone[] = ["primary", "cyan", "danger", "warning", "muted", "border", "violet", "info", "foreground"];
const USES: MaterialUse[] = ["solid", "line", "glow", "glass", "slits", "plinth", "ground"];
const SHADED = ["glass", "slits", "plinth", "ground"] as const;
const SOURCES: Record<string, string> = { GLASS_VERTEX, GLASS_FRAGMENT, GROUND_VERTEX, GROUND_FRAGMENT, SLIT_VERTEX_PARS, SLIT_VERTEX, SLIT_FRAGMENT_PARS, SLIT_FRAGMENT, PLINTH_FRAGMENT };

const count = (s: string, part: string): number => s.split(part).length - 1;
const slitOf = (m: Material): SlitUniforms => m.userData.slit as SlitUniforms;

function compiled(m: Material): WebGLProgramParametersWithUniforms {
  const shader = { vertexShader: ShaderLib.standard.vertexShader, fragmentShader: ShaderLib.standard.fragmentShader, uniforms: {} };
  m.onBeforeCompile(shader as unknown as WebGLProgramParametersWithUniforms, undefined as unknown as WebGLRenderer);
  return shader as unknown as WebGLProgramParametersWithUniforms;
}

/** Every argument of a `sin(` call, with nested parentheses kept. */
function sinArgs(src: string): string[] {
  const out: string[] = [];
  for (let i = src.indexOf("sin("); i >= 0; i = src.indexOf("sin(", i + 1)) {
    let depth = 0;
    let j = i + 3;
    for (; j < src.length; j++) {
      if (src[j] === "(") depth++;
      else if (src[j] === ")" && --depth === 0) break;
    }
    out.push(src.slice(i + 4, j));
  }
  return out;
}

afterEach(() => {
  vi.restoreAllMocks();
  setWallsMotion(true);
});

describe("walls shaders", () => {
  it("walls shaders 1: glass is additive, double-sided, single-pass, fogged and writes no depth, for every tone", () => {
    for (const tone of TONES) {
      const m = materialFor(tone, "glass");
      expect(m, tone).toBeInstanceOf(ShaderMaterial);
      expect(m.transparent, tone).toBe(true);
      expect(m.depthWrite, tone).toBe(false);
      expect(m.blending, tone).toBe(AdditiveBlending);
      expect(m.side, tone).toBe(DoubleSide);
      expect(m.forceSinglePass, tone).toBe(true);
      expect((m as ShaderMaterial).fog, tone).toBe(true);
    }
  });

  it("walls shaders 2: every transparent double-sided material draws in one pass", () => {
    let seen = 0;
    for (const tone of TONES) {
      for (const use of USES) {
        const m = materialFor(tone, use);
        if (m.transparent && m.side === DoubleSide) {
          seen++;
          expect(m.forceSinglePass, `${tone} ${use}`).toBe(true);
        }
      }
    }
    expect(seen).toBeGreaterThan(0);
  });

  it("walls shaders 3: the sources carry fog, projection, tone mapping and colour space, and no texture or version", () => {
    for (const src of [GLASS_VERTEX, GROUND_VERTEX]) {
      for (const inc of ["#include <fog_pars_vertex>", "#include <project_vertex>", "#include <fog_vertex>"]) expect(src).toContain(inc);
    }
    for (const src of [GLASS_FRAGMENT, GROUND_FRAGMENT]) {
      for (const inc of ["#include <tonemapping_fragment>", "#include <colorspace_fragment>"]) expect(src).toContain(inc);
    }
    for (const [name, src] of Object.entries(SOURCES)) {
      for (const banned of ["texture2D(", "texture(", "sampler2D", "#version"]) expect(src, `${name} ${banned}`).not.toContain(banned);
    }
    for (const [name, src] of Object.entries({ GLASS_FRAGMENT, GROUND_FRAGMENT, SLIT_FRAGMENT_PARS, SLIT_FRAGMENT, PLINTH_FRAGMENT })) {
      expect(src, name).not.toContain("gl_InstanceID");
    }
  });

  it("walls shaders 4: onBeforeCompile injects each constant once into three's standard shader", () => {
    const fg = materialFor("foreground", "slits");
    const warn = materialFor("warning", "slits");
    const plinth = materialFor("muted", "plinth");
    for (const m of [fg, warn, plinth]) expect(m).toBeInstanceOf(MeshStandardMaterial);
    const [a, b, p] = [fg, warn, plinth].map(compiled);
    for (const [out, frag] of [[a, SLIT_FRAGMENT], [b, SLIT_FRAGMENT], [p, PLINTH_FRAGMENT]] as const) {
      expect(count(out.vertexShader, SLIT_VERTEX_PARS)).toBe(1);
      expect(count(out.vertexShader, SLIT_VERTEX)).toBe(1);
      expect(count(out.fragmentShader, SLIT_FRAGMENT_PARS)).toBe(1);
      expect(count(out.fragmentShader, frag)).toBe(1);
      expect(out.vertexShader).toContain("varying float vSlitPhase;");
      expect(out.fragmentShader).toContain("varying float vSlitPhase;");
    }
    expect(a.vertexShader).toBe(b.vertexShader);
    expect(a.fragmentShader).toBe(b.fragmentShader);
    expect(a.uniforms.uRate.value).toBe(2.3);
    expect(b.uniforms.uRate.value).toBe(1.2);
    expect(fg.customProgramCacheKey()).toBe("walls-slits");
    expect(warn.customProgramCacheKey()).toBe("walls-slits");
    expect(plinth.customProgramCacheKey()).toBe("walls-plinth");
  });

  it("walls shaders 5: the materials share one clock that ticks once per instant and stands still with motion off", () => {
    let now = 50_000;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    const glass = materialFor("primary", "glass") as ShaderMaterial;
    const slits = materialFor("foreground", "slits");
    for (const tone of TONES) for (const use of SHADED) expect(materialFor(tone, use).onBeforeRender, `${tone} ${use}`).toBe(tickWallsTime);
    const tick = (m: Material) => (m.onBeforeRender as () => void)();
    tick(glass);
    let before = WALLS_TIME.value;
    tick(glass);
    tick(slits);
    expect(WALLS_TIME.value - before).toBe(0);
    now += 10_000;
    before = WALLS_TIME.value;
    tick(slits);
    tick(glass);
    expect(WALLS_TIME.value - before).toBeCloseTo(0.05, 10);
    setWallsMotion(false);
    now += 10_000;
    before = WALLS_TIME.value;
    tick(glass);
    tick(slits);
    expect(WALLS_TIME.value - before).toBe(0);
    expect(glass.uniforms.uTime).toBe(WALLS_TIME);
    expect(glass.uniforms.uMotion).toBe(WALLS_MOTION);
    expect(slitOf(slits).uTime).toBe(WALLS_TIME);
    expect(slitOf(slits).uMotion).toBe(WALLS_MOTION);
  });

  it("walls shaders 6: the slit glow comes from the tone", () => {
    const glow = (tone: Tone) => slitOf(materialFor(tone, "slits")).uSlit.value;
    expect(glow("foreground").equals(new Color(WALLS_SCENE.windowRun))).toBe(true);
    expect(glow("muted").equals(new Color(WALLS_SCENE.windowDim))).toBe(true);
    expect(glow("warning").equals(new Color(WALLS_PALETTE.warning))).toBe(true);
    expect(glow("cyan").equals(new Color(WALLS_SCENE.windowRun).multiplyScalar(0.2))).toBe(true);
  });

  it("walls shaders 7: no pulse is faster than 1 Hz", () => {
    const TWO_PI = 6.2832;
    let hits = 0;
    for (const [name, src] of Object.entries(SOURCES)) {
      for (const arg of sinArgs(src).filter((a) => a.includes("uTime"))) {
        const k = /^\s*uTime \* (uRate|[0-9.]+) \+ \w+\s*$/.exec(arg)?.[1];
        expect(k, `${name} sin(${arg})`).toBeDefined();
        hits++;
        if (k !== "uRate") expect(Number(k), `${name} ${arg}`).toBeLessThanOrEqual(TWO_PI);
      }
    }
    expect(hits).toBeGreaterThan(0);
    for (const tone of TONES) {
      for (const use of ["slits", "plinth"] as const) expect(slitOf(materialFor(tone, use)).uRate.value, `${tone} ${use}`).toBeLessThanOrEqual(TWO_PI);
    }
  });

  it("walls shaders 8: the solid material is unchanged", () => {
    const m = materialFor("cyan", "solid");
    expect(m).toBeInstanceOf(MeshBasicMaterial);
    expect((m as MeshBasicMaterial).color.equals(new Color(WALLS_PALETTE.cyan))).toBe(true);
  });

  it("walls shaders 9: the uniforms and parameters are the look recipe's", () => {
    for (const tone of TONES) {
      const u = (materialFor(tone, "glass") as ShaderMaterial).uniforms;
      expect(u.uColor.value.equals(new Color(WALLS_PALETTE[tone]).multiplyScalar(1.6)), tone).toBe(true);
      expect(u.uBase.value, tone).toBe(0.05);
      expect(u.uPatAmt.value, tone).toBe(0.16);
      expect([u.uRepeat.value.x, u.uRepeat.value.y], tone).toEqual([90, 2]);
      const amp = tone === "foreground" ? 0.22 : tone === "warning" ? 0.25 : 0;
      expect(slitOf(materialFor(tone, "slits")).uAmp.value, tone).toBe(amp);
      const plinth = materialFor(tone, "plinth") as MeshStandardMaterial;
      expect(slitOf(plinth).uSlit.value.equals(new Color(WALLS_SCENE.grid)), tone).toBe(true);
      expect(slitOf(plinth).uAmp.value, tone).toBe(0);
      expect(plinth.color.equals(new Color(WALLS_SCENE.plinth)), tone).toBe(true);
      expect(plinth.roughness, tone).toBe(0.85);
      expect(plinth.metalness, tone).toBe(0.1);
      const ground = materialFor(tone, "ground") as ShaderMaterial;
      expect(ground.fog, tone).toBe(true);
      expect(ground.uniforms.uBase.value.equals(new Color(WALLS_SCENE.ground)), tone).toBe(true);
      expect(ground.uniforms.uLine.value.equals(new Color(WALLS_SCENE.grid)), tone).toBe(true);
      expect(ground.uniforms.uGlow.value.equals(new Color(WALLS_PALETTE.primary)), tone).toBe(true);
    }
  });
});
