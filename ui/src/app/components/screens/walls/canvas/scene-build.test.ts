/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// @vitest-environment node

// The run scene's builders, with no renderer: what each group draws from the model, which objects are pickable, the
// tones the unit view may use, the paths' segment ids, the proxy fold, and the drawables budget with the impact,
// traffic and beacon layers at full capacity.
import { InstancedMesh, Line, LineSegments, Mesh, type Object3D, Points, type Group } from "three";
import { describe, expect, it } from "vitest";
import type { RunWalls, WallsCounters, WallsFrame, WallsRunItem, WallsUnit, WallsUnitCounters } from "../../../../lib/api/walls-view";
import { applyFrame, buildRunModel, buildUnitRunModel, type RunScene, type SceneNode, type Tone } from "../walls-model";
import { buildBadge } from "./badge";
import { buildExitDoor } from "./exit-door";
import { buildHolds } from "./holds";
import { createImpactLayer } from "./impacts";
import { buildInnerNodes } from "./inner-nodes";
import { type MaterialUse, materialFor } from "./materials";
import { applyFold, buildOrgGates } from "./org-gates";
import { buildPaths, sceneLayout } from "./paths";
import { qualityAfterWindow } from "./quality";
import { buildRooms } from "./rooms";
import { buildStruck } from "./struck";
import { createTraffic } from "./traffic";
import { buildWallStrata } from "./wall-strata";
import { aheadByHours } from "../../../../lib/test-clock";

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
  created_at: aheadByHours(-26),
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

// 62 hosts and 2 wildcards; a direct gate and two corporate proxies; two internal hosts, the control plane and the
// secret store; a hairpin through each proxy; two holds and three struck rows.
const HOSTS = Array.from({ length: 62 }, (_, i) => `h${i}.example`);
const INNER = ["git", "mirror", "cp", "store"];
const bigSecurityBody = (): RunWalls => ({
  ...securityBody(),
  paths: [...HOSTS.map((entry) => ({ entry, kind: "host" as const })), { entry: "*.cdn.example", kind: "wildcard" }, { entry: "*", kind: "allow_all" }],
  exits: HOSTS.map((path, i) => {
    if (i < 2) return { path, route: "internal" as const, gate: i ? "up2" : "up1", inner: INNER[i], hairpin: true };
    if (i % 3 === 0) return { path, route: "internal" as const, inner: INNER[i % 4], hairpin: false };
    return { path, route: i % 3 === 1 ? ("direct" as const) : ("upstream" as const), gate: i % 3 === 1 ? "direct" : i % 2 ? "up1" : "up2", hairpin: false };
  }),
  gates: [
    { id: "direct", kind: "direct", ordinal: 0, source: "site" },
    { id: "up1", kind: "upstream", ordinal: 1, source: "site", ca_trusted: true },
    { id: "up2", kind: "upstream", ordinal: 2, source: "runner" },
  ],
  inner: [
    { id: "git", kind: "internal_host", label: "git.corp" },
    { id: "mirror", kind: "redirect", label: "npm mirror" },
    { id: "cp", kind: "control_plane", label: "Control plane" },
    { id: "store", kind: "secret_store", label: "Secret store" },
  ],
  struck: [
    { entry: "a.example", field: "allowed_domains", cause: "narrowed", removed_by: { layer: "unit", name: "L-unit", verified: true } },
    { entry: "b.example", field: "allowed_domains", cause: "narrowed", removed_by: { layer: "unit", verified: false } },
    { entry: "c.example", field: "denied_domains", cause: "narrowed" },
  ],
  holds: [
    { id: "ap1", kind: "egress", requested_at: aheadByHours(-26) },
    { id: "ap2", kind: "egress", requested_at: aheadByHours(-26 + 1/60) },
  ],
});
const bigUnitScene = (): RunScene =>
  buildUnitRunModel(
    item(),
    units,
    Array.from({ length: 500 }, (_, i) => ({ run_id: RUN, host: `u${i}.example`, port: 443, counters: unitCounters() })),
    [UNIT_A],
  );

const build = (s: RunScene): Group[] => [
  buildRooms(s, materialFor),
  buildExitDoor(s, materialFor),
  buildWallStrata(s, materialFor),
  buildBadge(s, materialFor),
  buildOrgGates(s, materialFor),
  buildInnerNodes(s, materialFor),
  buildHolds(s, materialFor),
  buildPaths(s, materialFor),
  buildStruck(s, materialFor),
];

// A beat with one decision of every impact class, so every tone the projection's impacts can take is made.
const everyClass = (s: RunScene): WallsFrame => ({
  t: aheadByHours(-26),
  window_ms: 1000,
  runs: [{ run_id: s.run.id, counters: unitCounters(), hosts: [], samples: ["refused", "held", "fault", "unclassified"].map((c, i) => ({ id: `x${i}`, class: c })) }],
});

/** The scene's groups plus the impact, comet and beacon layers at full capacity: every per-tone mesh the fixture's
 *  tones can create, as if all were visible at once. */
function fullCapacity(s: RunScene): Group[] {
  const traffic = createTraffic();
  for (const l of sceneLayout(s).lines) if (l.comets) traffic.meshFor(l.tone);
  const impacts = createImpactLayer({ width: 1280, height: 720 });
  for (const i of applyFrame(s, everyClass(s), 0).impacts) impacts.meshFor(i.tone);
  return [...build(s), traffic.group, impacts.group];
}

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
  ["security, 64 paths, 3 gates and 4 inner nodes", buildRunModel(bigSecurityBody())],
  ["unit, 500 hosts", bigUnitScene()],
];

/** Every node id an object names: its own, one per LineSegments segment, or one per InstancedMesh instance. */
const idsOf = (o: Object3D): string[] => [
  ...(typeof o.userData.nodeId === "string" ? [o.userData.nodeId as string] : []),
  ...((o.userData.segmentNodeIds as string[] | undefined) ?? []),
  ...((o.userData.instanceNodeIds as string[] | undefined) ?? []),
];

describe("the run scene's builders", () => {
  it.each(fixtures)("%s: every pickable object is a model node, and every drawable carries its tone's material", (_, s) => {
    const groups = build(s);
    const ids = new Set(allNodes(s).map((n) => n.id));
    const picked = objects(groups).flatMap(idsOf);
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

  it("labels a sealed run's door, and a lintel with its oldest wait and the holds past it", () => {
    const labels = (g: Group) => objects([g]).flatMap((o) => (typeof o.userData.label === "string" ? [o.userData.label] : []));
    expect(labels(buildExitDoor(fixtures.find(([n]) => n === "security fence, sealed")![1], materialFor))).toEqual(["No door · sealed"]);
    const big = fixtures.find(([n]) => n.startsWith("security, 64 paths"))![1];
    expect([undefined, 1, 2].map((count) => labels(buildHolds({ ...big, holds: big.holds.map((n) => ({ ...n, count, wait: "04:12" })) }, materialFor)))).toEqual([["held · 04:12"], ["held · 04:12"], ["held · 04:12 · +1"]]);
  });

  it("puts a plinth under a VM only", () => {
    const plinth = (s: RunScene) => objects([buildRooms(s, materialFor)]).filter((o) => o instanceof Mesh && o.userData.tone === "border").length;
    expect(plinth(fixtures[0][1])).toBe(0);
    expect(plinth(fixtures[1][1])).toBe(1);
    expect(plinth(unitScene())).toBe(1);
  });

  it("gives the unit view no danger or warning drawable", () => {
    const tones = [unitScene(), bigUnitScene()].flatMap((s) => objects(fullCapacity(s)).filter(isDrawable).map((o) => o.userData.tone));
    expect(tones.length).toBeGreaterThan(0);
    expect(tones.filter((t) => t === "danger" || t === "warning")).toEqual([]);
  });

  it("draws each (class, tone) of path as one LineSegments with one node id per segment", () => {
    for (const s of [buildRunModel(bigSecurityBody()), bigUnitScene()]) {
      const segs = objects([buildPaths(s, materialFor), buildStruck(s, materialFor)]).filter((o): o is LineSegments => o instanceof LineSegments);
      const keys = segs.map((o) => o.name);
      expect(new Set(keys).size, keys.join(" ")).toBe(keys.length);
      for (const o of segs) expect((o.userData.segmentNodeIds as string[]).length, o.name).toBe(o.geometry.getAttribute("position").count / 2);
      const drawn = new Set(segs.flatMap(idsOf));
      for (const p of s.paths) expect(drawn.has(p.id), p.id).toBe(true);
      for (const n of s.struck) expect(drawn.has(n.id), n.id).toBe(true);
    }
    // The unit view draws one egress line and one beacon mesh, and every path ends past the org exit.
    const unit = bigUnitScene();
    expect(objects([buildPaths(unit, materialFor)]).filter((o) => o instanceof LineSegments).map((o) => o.name)).toEqual(["paths:egress:cyan"]);
    const exitZ = sceneLayout(unit).orgZ;
    for (const p of unit.paths) expect(sceneLayout(unit).ends.get(p.id)!.z, p.id).toBeGreaterThan(exitZ);
  });

  it("runs a hairpin out to its proxy and back in to its inner node, and lands an internal path on the terrace", () => {
    const s = buildRunModel(bigSecurityBody());
    const L = sceneLayout(s);
    const hair = L.lines.find((l) => l.nodeId === "path:h0.example")!;
    expect(hair.points.at(-2)!.equals(L.nodes.get("gate:up1")!)).toBe(true);
    expect(hair.points.at(-1)!.equals(L.nodes.get("inner:git")!)).toBe(true);
    const internal = L.lines.find((l) => l.nodeId === "path:h3.example")!;
    expect(internal.points.at(-1)!.equals(L.nodes.get("inner:store")!)).toBe(true);
    expect(internal.points.some((p) => p.z >= L.orgZ)).toBe(false);
    // A wildcard is a fan from the door: no room segment and no comets.
    const fan = L.lines.find((l) => l.nodeId === "path:*.cdn.example")!;
    expect([fan.cls, fan.comets]).toEqual(["fan", false]);
  });

  it("folding shows the cluster and hides its proxies, and unfolding the reverse", () => {
    const g = buildOrgGates(buildRunModel(bigSecurityBody()), materialFor);
    const vis = () => Object.fromEntries(g.children.map((o) => [o.userData.nodeId, o.visible]));
    expect(vis()).toEqual({ "gate:direct": true, "gate:cluster": true, "gate:up1": false, "gate:up2": false });
    applyFold(g, false);
    expect(vis()).toEqual({ "gate:direct": true, "gate:cluster": false, "gate:up1": true, "gate:up2": true });
  });

  it("drawables at most 130", () => {
    const counts = fixtures.map(([, s]) => drawables(fullCapacity(s)));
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
