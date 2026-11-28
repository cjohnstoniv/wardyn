/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's materials: one per (tone, use), plain colours from the `.dark` tokens of theme.css. The canvas is
// `flat` (no tone mapping), so a drawn colour is its token. The scene builders take materials by use name, so a later
// material change edits this file only. An InstancedMesh may use these materials (one mesh per tone), but none sets
// instance colours: those multiply the material colour, so every instance would be tinted by the tone.
import { AdditiveBlending, Color, LineBasicMaterial, type Material, MeshBasicMaterial } from "three";
import type { Tone } from "../walls-model";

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

export type MaterialUse = "solid" | "line" | "glow" | "glass" | "slits" | "plinth" | "ground";

const cache = new Map<string, Material>();

function make(tone: Tone, use: "solid" | "line" | "glow"): Material {
  const color = new Color(WALLS_PALETTE[tone]);
  if (use === "line") return new LineBasicMaterial({ color });
  if (use === "glow") return new MeshBasicMaterial({ color, transparent: true, opacity: 0.9, blending: AdditiveBlending, depthWrite: false });
  return new MeshBasicMaterial({ color });
}

/** The material for a tone and a use, shared by every caller. The glass, slits, plinth and ground uses draw as the
 *  solid material for now. */
export function materialFor(tone: Tone, use: MaterialUse): Material {
  const base = use === "line" || use === "glow" ? use : "solid";
  const key = `${tone}:${base}`;
  let m = cache.get(key);
  if (!m) {
    m = make(tone, base);
    cache.set(key, m);
  }
  return m;
}
