/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { parseFrozenTables } from "../../../lib/copy-doc-parity";
import { WALLS_CITADEL } from "./walls-citadel";

// The organisation strings are canon: this suite parses docs/design/walls-citadel-canon.md's "## Frozen strings" table and
// checks every key against WALLS_CITADEL, both ways. A function key is called with "{arg}" placeholders; the numeric
// branches are pinned at the end.
const DOC = resolve(process.cwd(), "../docs/design/walls-citadel-canon.md");
const doc = parseFrozenTables(DOC, /^## Frozen strings/);
// References to the Runners screens' and the run scene's words, frozen with those, and the keys hint for views with no
// canvas (KEYS_HINT without the mouse part and without H), which is derived from the frozen KEYS_HINT.
const NOT_CANON = ["KEY_CAMPUS_WHAT", "HOME_SECURITY", "DIRECT", "CORPORATE_PROXY", "ORG_EXIT", "ROUTE_NOT_REPORTED", "KEYS_HINT_FLAT"];

const at = (path: string): unknown => path.split(".").reduce<unknown>((o, k) => (o as Record<string, unknown>)[k], WALLS_CITADEL);
const leaves = (o: object, p = ""): string[] =>
  Object.entries(o).flatMap(([k, v]) => (typeof v === "object" && v !== null ? leaves(v as object, `${p}${k}.`) : [`${p}${k}`]));
function render(docKey: string): string {
  const m = /^([A-Za-z0-9_.]+)\((.*)\)$/.exec(docKey);
  const v = at(m ? m[1] : docKey);
  const args = m ? m[2].split(",").map((a) => `{${a.trim()}}`) : [];
  return typeof v === "function" ? (v as (...a: string[]) => string)(...args) : String(v);
}

describe("walls-citadel copy, docs/design/walls-citadel-canon.md", () => {
  it("finds all 131 frozen keys in the doc", () => {
    expect(doc.size).toBe(131);
  });

  it.each([...doc.keys()])("%s is byte-exact", (key) => {
    expect(render(key)).toBe(doc.get(key));
  });

  it("covers every key, and freezes no key the module lacks", () => {
    const keys = [...doc.keys()].map((k) => k.replace(/\(.*\)$/, "")).sort();
    expect(leaves(WALLS_CITADEL).filter((k) => !NOT_CANON.includes(k)).sort()).toEqual(keys);
  });

  it("pins the numeric branches", () => {
    expect(WALLS_CITADEL.F_SPANS_VALUE(1, "a")).toBe("1 machine: a");
    expect(WALLS_CITADEL.MORE_PROXIES(1)).toBe("+1 corporate proxy");
    expect(WALLS_CITADEL.F_QUEUED_VALUE(0)).toBe("none waiting");
    expect(WALLS_CITADEL.F_QUEUED_VALUE(3)).toBe("3 waiting");
    expect(WALLS_CITADEL.F_CONFINEMENT_VALUE("CC3", "Vault", null)).toBe("CC3 · Vault");
    expect(WALLS_CITADEL.MARK_MORE(3, "Refused")).toBe("×3 Refused");
    // #4455: the number is allowed traffic, never a number of roads.
    expect(WALLS_CITADEL.F_USED_BY_ROAD("Machine", 7)).toBe("Machine (7 allowed)");
  });
});
