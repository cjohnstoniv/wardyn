/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import type { Tone } from "../walls-model";
import { MeshStandardMaterial, ShaderMaterial } from "three";
import { type MaterialUse, materialFor, WALLS_PALETTE } from "./materials";

// The scene's palette is the dark theme's: each tone's hex equals its `.dark` token in theme.css.
const css = readFileSync("src/styles/theme.css", "utf8");
const darkStart = css.indexOf("\n.dark {");
const dark = css.slice(darkStart, css.indexOf("\n}", darkStart));

function token(name: string): string | undefined {
  return dark.match(new RegExp(`(?:^|\\s)--${name}:\\s*(#[0-9a-fA-F]{6})\\s*;`))?.[1];
}

const TOKEN: Record<Tone, string> = {
  primary: "primary",
  cyan: "cyan",
  danger: "danger",
  warning: "warning",
  muted: "muted-foreground",
  border: "border",
  violet: "violet",
  info: "info",
  foreground: "foreground",
};
const TONES = Object.keys(TOKEN) as Tone[];
const SHADED: MaterialUse[] = ["glass", "slits", "plinth", "ground"];

describe("the run scene's materials", () => {
  it("maps every tone to its .dark token", () => {
    expect(darkStart).toBeGreaterThan(-1);
    expect(Object.keys(WALLS_PALETTE).sort()).toEqual([...TONES].sort());
    for (const tone of TONES) {
      const want = token(TOKEN[tone]);
      expect(want, `--${TOKEN[tone]} in .dark`).toBeDefined();
      expect(WALLS_PALETTE[tone].toLowerCase(), tone).toBe(want?.toLowerCase());
    }
  });

  it("draws muted as --muted-foreground, not the --muted fill", () => {
    expect(token("muted")).toBeDefined();
    expect(WALLS_PALETTE.muted.toLowerCase()).not.toBe(token("muted")?.toLowerCase());
  });

  it("draws glass and ground as shader materials, and slits and plinth as standard ones, one per tone and use", () => {
    for (const tone of TONES) {
      for (const use of SHADED) {
        expect(materialFor(tone, use), `${tone} ${use}`).toBe(materialFor(tone, use));
        expect(materialFor(tone, use), `${tone} ${use}`).not.toBe(materialFor(tone, "solid"));
      }
      expect(materialFor(tone, "glass")).toBeInstanceOf(ShaderMaterial);
      expect(materialFor(tone, "ground")).toBeInstanceOf(ShaderMaterial);
      expect(materialFor(tone, "slits")).toBeInstanceOf(MeshStandardMaterial);
      expect(materialFor(tone, "plinth")).toBeInstanceOf(MeshStandardMaterial);
    }
    for (const use of SHADED) expect(new Set(TONES.map((t) => materialFor(t, use))).size, use).toBe(TONES.length);
  });

  it("keeps one material per tone and use", () => {
    for (const tone of TONES) {
      for (const use of ["solid", "line", "glow"] as const) expect(materialFor(tone, use)).toBe(materialFor(tone, use));
      expect(materialFor(tone, "line")).not.toBe(materialFor(tone, "solid"));
      expect(materialFor(tone, "glow")).not.toBe(materialFor(tone, "solid"));
    }
    expect(new Set(TONES.map((t) => materialFor(t, "solid"))).size).toBe(TONES.length);
  });
});
