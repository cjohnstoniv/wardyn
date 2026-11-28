/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The run scene's builders, with no renderer: what each group draws from the model, which objects are pickable, the
// tones the unit view may use, and the drawables budget.
import { InstancedMesh, Line, LineSegments, Mesh, type Object3D, Points, type Group } from "three";
import { describe, expect, it } from "vitest";
import type { RunWalls, WallsCounters, WallsRunItem, WallsUnit, WallsUnitCounters } from "../../../../lib/api/walls-view";
import { buildRunModel, buildUnitRunModel, type RunScene, type SceneNode, type Tone } from "../walls-model";
import { buildBadge } from "./badge";
import { buildExitDoor } from "./exit-door";
import { type MaterialUse, materialFor } from "./materials";
import { qualityAfterWindow } from "./quality";
import { buildRooms } from "./rooms";
import { buildWallStrata } from "./wall-strata";

const RUN = "11111111-2222-3333-4444-555555555555";
const UNIT_TOP = "cccccccc-0000-0000-0000-000000000003";
const UNIT_A = "aaaaaaaa-0000-0000-0000-000000000001";
const UNIT_B = "bbbbbbbb-0000-0000-0000-000000000002";

const counters = (): WallsCounters => ({
  allowed: 3,
  refused: 2,
  guest: 0,
  held: 1,
  fault: 1,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 1,
  control: 0,
  config: 0,
  late: 0,
});
const unitCounters = (): WallsUnitCounters => ({ allowed: 3, refused: 2, guest: 0, held: 1, fault: 1, fidelity: 0, unclassified: 1 });

const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: UNIT_B,
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: "2026-11-26T10:00:00Z",
  egress: "allowlist",
  ...o,
});

const LAYERS = ["member", "operator", "boundary", "deployment", "unit", "restriction", "personal", "wall_preset", "agent_rules"];

// Every layer, a locked one, and an unverified struck row, so the seam is drawn.
const securityBody = (o: Partial<WallsRunItem> = {}): RunWalls => ({
  run: item(o),
  projection: "security",
  layers: LAYERS.map((layer) => ({ layer, name: `L-${layer}`, knobs: ["allowed_domains"], ...(layer === "restriction" ? { locked: ["allow_all_egress"] } : {}) })),
  paths: [{ entry: "api.github.com", kind: "host" }],
  struck: [{ entry: "other.example", field: "allowed_domains", cause: "narrowed", removed_by: { layer: "unit", verified: false } }],
  exits: [{ path: "api.github.com", route: "direct", gate: "direct", hairpin: false }],
  gates: [{ id: "direct", kind: "direct", ordinal: 0, source: "site" }],
  grants: [],
  holds: [],
  doors: [],
  counters: counters(),
});

const units: WallsUnit[] = [
  { id: UNIT_TOP, name: "Org root", depth: 0, egress_mode: "unknown" },
  { id: UNIT_A, name: "Finance", parent_id: UNIT_TOP, depth: 1, egress_mode: "allowlist" },
  { id: UNIT_B, name: "Payments", parent_id: UNIT_A, depth: 2, egress_mode: "allowlist" },
];
const unitScene = (): RunScene =>
  buildUnitRunModel(
    item({ machine_kind: "linux_vm" }),
    units,
    ["a.example", "b.example"].map((host) => ({ run_id: RUN, host, port: 443, counters: unitCounters() })),
    [UNIT_A],
  );

const build = (s: RunScene): Group[] => [buildRooms(s, materialFor), buildExitDoor(s, materialFor), buildWallStrata(s, materialFor), buildBadge(s, materialFor)];

const allNodes = (s: RunScene): SceneNode[] => [...s.strata, ...s.paths, ...s.exits, ...s.gates, ...s.inner, ...s.struck, ...s.holds, ...s.grants, ...s.doors];

function objects(groups: Group[]): Object3D[] {
  const out: Object3D[] = [];
  for (const g of groups) g.traverse((o) => out.push(o));
  return out;
}

const isDrawable = (o: Object3D): boolean =>
  o instanceof Mesh || o instanceof Line || o instanceof LineSegments || o instanceof Points || o instanceof InstancedMesh;

/** Every Mesh, Line, LineSegments, Points and InstancedMesh in the groups; an InstancedMesh counts as one. */
function drawables(groups: Group[]): number {
  return objects(groups).filter(isDrawable).length;
}

const USES: MaterialUse[] = ["solid", "line", "glow", "glass", "slits", "plinth", "ground"];
const TONES: Tone[] = ["primary", "cyan", "danger", "warning", "muted", "border", "violet", "info", "foreground"];

const fixtures: [string, RunScene][] = [
  ["security wall, gate door", buildRunModel(securityBody())],
  ["security macOS vault, arch door", buildRunModel(securityBody({ machine_kind: "macos_vm", egress: "open" }))],
  ["security fence, sealed", buildRunModel(securityBody({ confinement_class: "CC1", egress: "sealed" }))],
  ["security, egress not said", buildRunModel(securityBody({ egress: undefined }))],
  ["unit VM", unitScene()],
];

describe("the run scene's builders", () => {
  it.each(fixtures)("%s: every pickable object is a model node, and every drawable carries its tone's material", (_, s) => {
    const groups = build(s);
    const ids = new Set(allNodes(s).map((n) => n.id));
    const picked = objects(groups).flatMap((o) => (typeof o.userData.nodeId === "string" ? [o.userData.nodeId as string] : []));
    expect(picked.length).toBeGreaterThan(0);
    for (const id of picked) expect(ids.has(id), id).toBe(true);
    // Every stratum, and the seam when there is one, can be picked.
    for (const n of s.strata) expect(picked, n.id).toContain(n.id);
    for (const o of objects(groups).filter(isDrawable)) {
      const tone = o.userData.tone as Tone;
      expect(TONES, o.name || o.type).toContain(tone);
      const material = (o as Mesh).material;
      expect(USES.some((u) => materialFor(tone, u) === material), `${o.type} ${tone}`).toBe(true);
    }
  });

  it("draws the security fixture's seam and every layer, with a padlock on the locked one", () => {
    const s = buildRunModel(securityBody());
    expect(s.strata.filter((n) => n.kind === "seam")).toHaveLength(1);
    expect(s.strata.filter((n) => n.locked)).toHaveLength(1);
    const strata = build(s)[2];
    const lineIds = objects([strata]).flatMap((o) => (o instanceof Line ? [o.userData.nodeId] : []));
    expect(lineIds).toEqual(s.strata.filter((n) => n.kind === "seam").map((n) => n.id));
    const locked = s.strata.find((n) => n.locked)!;
    expect(objects([strata]).filter((o) => o instanceof Mesh && o.userData.nodeId === locked.id)).toHaveLength(3);
  });

  it("draws the exit door by the model's door, and keeps its two anchors", () => {
    const meshes = (s: RunScene) => objects([buildExitDoor(s, materialFor)]).filter(isDrawable).length;
    const anchors = (s: RunScene) => objects([buildExitDoor(s, materialFor)]).flatMap((o) => (o.userData.anchor ? [o.userData.anchor] : []));
    const byDoor = Object.fromEntries(fixtures.slice(0, 4).map(([, s]) => [s.run.door, s]));
    expect(Object.keys(byDoor).sort()).toEqual(["arch", "closed", "gate", "none"]);
    expect(meshes(byDoor.none)).toBe(0);
    expect(meshes(byDoor.gate)).toBe(3);
    expect(meshes(byDoor.arch)).toBe(3);
    expect(meshes(byDoor.closed)).toBe(1);
    for (const s of Object.values(byDoor)) expect(anchors(s)).toEqual(["door", "control-leg"]);
  });

  it("puts a plinth under a VM only", () => {
    const plinth = (s: RunScene) => objects([buildRooms(s, materialFor)]).filter((o) => o instanceof Mesh && o.userData.tone === "border").length;
    expect(plinth(fixtures[0][1])).toBe(0);
    expect(plinth(fixtures[1][1])).toBe(1);
    expect(plinth(unitScene())).toBe(1);
  });

  it("gives the unit view no danger or warning drawable", () => {
    const tones = objects(build(unitScene())).filter(isDrawable).map((o) => o.userData.tone);
    expect(tones.length).toBeGreaterThan(0);
    expect(tones.filter((t) => t === "danger" || t === "warning")).toEqual([]);
  });

  it("drawables at most 130", () => {
    const counts = fixtures.map(([, s]) => drawables(build(s)));
    const largest = Math.max(...counts);
    expect(largest).toBeGreaterThan(0);
    expect(largest, `largest fixture draws ${largest}`).toBeLessThanOrEqual(130);
  });
});

describe("the frame-rate monitor's windows", () => {
  it("drops only after three slow windows in a row, High to Low and Low to 2D", () => {
    let slow = 0;
    for (let i = 0; i < 2; i++) {
      const v = qualityAfterWindow("high", 44, slow);
      expect(v.drop).toBeNull();
      slow = v.slow;
    }
    expect(qualityAfterWindow("high", 45, slow)).toEqual({ slow: 0, drop: null });
    expect(qualityAfterWindow("high", 44, slow)).toEqual({ slow: 0, drop: "low" });
    expect(qualityAfterWindow("low", 29, 2)).toEqual({ slow: 0, drop: "2d" });
    expect(qualityAfterWindow("low", 30, 2)).toEqual({ slow: 0, drop: null });
  });
});
