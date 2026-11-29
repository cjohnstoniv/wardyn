/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { parseFrozenTables } from "../../../lib/copy-doc-parity";
import { WALLS_VIEW } from "./walls-view";

// The run and list strings are canon: this suite parses docs/design/walls-view-canon.md's "## Frozen strings" table and
// checks every key against WALLS_VIEW, both ways. A function key is called with "{arg}" placeholders; the numeric
// branches are pinned at the end.
const DOC = resolve(process.cwd(), "../docs/design/walls-view-canon.md");
const doc = parseFrozenTables(DOC, /^## Frozen strings/);
// The shape words are New Run's, frozen with its copy. The broad-entry reasons and the candidate list are the egress
// console's strings, not this view's design.
const NOT_CANON = [
  "SHAPE.fence", "SHAPE.wall", "SHAPE.vault",
  "PATH_REASON", "PATH_NO_REASON",
  "CANDIDATE_LIST", "CANDIDATE_NONE", "CANDIDATE_CHECKED_LABEL", "CANDIDATE_CHECKED", "CANDIDATE_CHECKED_SUB",
  "CANDIDATE_BROKERED_LABEL", "CANDIDATE_BROKERED", "CANDIDATE_BROKERED_SUB", "CANDIDATE_NOTE",
];

const at = (path: string): unknown => path.split(".").reduce<unknown>((o, k) => (o as Record<string, unknown>)[k], WALLS_VIEW);
const leaves = (o: object, p = ""): string[] =>
  Object.entries(o).flatMap(([k, v]) => (typeof v === "object" && v !== null ? leaves(v as object, `${p}${k}.`) : [`${p}${k}`]));
function render(docKey: string): string {
  const m = /^([A-Za-z0-9_.]+)\((.*)\)$/.exec(docKey);
  const v = at(m ? m[1] : docKey);
  const args = m ? m[2].split(",").map((a) => `{${a.trim()}}`) : [];
  return typeof v === "function" ? (v as (...a: string[]) => string)(...args) : String(v);
}

describe("walls-view copy, docs/design/walls-view-canon.md", () => {
  it("finds all 158 frozen keys in the doc", () => {
    expect(doc.size).toBe(158);
  });

  it.each([...doc.keys()])("%s is byte-exact", (key) => {
    expect(render(key)).toBe(doc.get(key));
  });

  it("covers every key, and freezes no key the module lacks", () => {
    const keys = [...doc.keys()].map((k) => k.replace(/\(.*\)$/, "")).sort();
    expect(leaves(WALLS_VIEW).filter((k) => !NOT_CANON.includes(k)).sort()).toEqual(keys);
  });

  it("pins the numeric branches", () => {
    expect(WALLS_VIEW.HOLD_MARK("04:12", 0)).toBe("held · 04:12");
    expect(WALLS_VIEW.HOLD_MARK("04:12", 2)).toBe("held · 04:12 · +2");
    expect(WALLS_VIEW.PLINTH_VM("Linux VM")).toBe("VM plinth · Linux VM");
  });
});
