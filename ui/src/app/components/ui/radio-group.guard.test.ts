/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// Every single-choice list in the console is a Radix radiogroup built from ui/radio-group.tsx (directly, or through
// wardyn/radio-card.tsx). A hand-built role="radio", or the OptionCard toggle-button card it replaced, would
// bring back a list with no arrow keys and one tab stop per card.
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const APP = path.resolve(__dirname, "../..");
const OWN = path.join(APP, "components/ui/radio-group.tsx");

function sources(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) => {
    const p = path.join(dir, e.name);
    if (e.isDirectory()) return sources(p);
    return p.endsWith(".tsx") && !/\.test\.tsx$/.test(p) && p !== OWN ? [p] : [];
  });
}

// role="radio", role={"radio"}, role: "radio", and the selector [role="radio"].
const HAND_BUILT_RADIO = /role\s*[=:]\s*\{?\s*["'`]radio["'`]|\[role=["']radio["']\]/;
const OPTION_CARD_IMPORT = /import[^;]*\bOptionCard\b/;

describe("radio groups", () => {
  it("finds the source files it is meant to scan", () => {
    expect(sources(APP).length).toBeGreaterThan(100);
  });

  it("no .tsx outside ui/radio-group.tsx hand-builds role=radio or imports OptionCard", () => {
    const offenders = sources(APP).flatMap((p) => {
      const text = readFileSync(p, "utf8");
      return [HAND_BUILT_RADIO.test(text) && "role=radio", OPTION_CARD_IMPORT.test(text) && "OptionCard"]
        .filter(Boolean)
        .map((why) => `${path.relative(APP, p)}: ${why}`);
    });
    expect(offenders).toEqual([]);
  });

  it("its patterns match what they are meant to catch", () => {
    for (const bad of ['<div role="radio" />', "<div role={'radio'} />", '{ role: "radio" }', "q('[role=\"radio\"]')"]) {
      expect(HAND_BUILT_RADIO.test(bad), bad).toBe(true);
    }
    expect(HAND_BUILT_RADIO.test('<div role="radiogroup" />')).toBe(false);
    expect(OPTION_CARD_IMPORT.test('import { Field, OptionCard } from "../form-primitives";')).toBe(true);
    expect(OPTION_CARD_IMPORT.test('import { Field } from "../form-primitives";')).toBe(false);
  });
});
