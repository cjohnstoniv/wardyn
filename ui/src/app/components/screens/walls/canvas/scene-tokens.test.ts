/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { WALLS_SCENE } from "./materials";

// The scene's colours are near-black in both themes: theme.css `:root` holds them, WALLS_SCENE holds the same hex, and
// neither is typed anywhere else.

const css = readFileSync("src/styles/theme.css", "utf8");
const rootStart = css.indexOf(":root");
const root = css.slice(rootStart, css.indexOf("\n}", rootStart));
const darkStart = css.indexOf("\n.dark {");
const dark = css.slice(darkStart, css.indexOf("\n}", darkStart));

const kebab = (k: string) => k.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`);

describe("walls scene tokens", () => {
  it("keeps every WALLS_SCENE value equal to its --walls-* token in :root", () => {
    expect(Object.keys(WALLS_SCENE)).toHaveLength(11);
    for (const [key, value] of Object.entries(WALLS_SCENE)) {
      const m = root.match(new RegExp(`--walls-${kebab(key)}:\\s*(#[0-9a-fA-F]{6})\\s*;`));
      expect(m?.[1], key).toBe(value);
    }
  });

  it("sets no --walls- token in .dark", () => {
    expect(darkStart).toBeGreaterThan(-1);
    expect(dark).not.toMatch(/--walls-/);
  });

  it("keeps the scene colours in theme.css and materials.ts, nowhere else", () => {
    const values = Object.values(WALLS_SCENE);
    const found: string[] = [];
    const walk = (dir: string) => {
      for (const e of readdirSync(dir, { withFileTypes: true })) {
        const p = join(dir, e.name);
        if (e.isDirectory()) walk(p);
        else if (/\.(tsx?|css)$/.test(e.name) && !p.endsWith("styles/theme.css") && !p.endsWith("canvas/materials.ts") && !p.endsWith("canvas/scene-tokens.test.ts")) {
          const text = readFileSync(p, "utf8").toLowerCase();
          for (const v of values) if (text.includes(v)) found.push(`${p} ${v}`);
        }
      }
    };
    walk("src");
    expect(found).toEqual([]);
  });
});
