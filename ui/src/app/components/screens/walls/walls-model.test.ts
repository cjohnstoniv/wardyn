/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's projection rules, one test per rule. The scene model is the only place these rules live.

import { describe, expect, it } from "vitest";
import type { RunWalls, WallsCounters, WallsEdge, WallsFrame, WallsRunItem, WallsTopology, WallsUnit, WallsUnitCounters } from "../../../lib/api/walls-view";
import { relativeTime } from "../../../lib/format";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import {
  applyFrame,
  buildRunModel,
  buildUnitRunModel,
  unitRunInScope,
  carryLive,
  DOOR_ID,
  GATE_CLUSTER_ID,
  LIST_COLUMNS,
  listRows,
  ORG_EXIT_ID,
  plinthLabels,
  projectionFor,
  safeLabel,
  SEAM_ID,
  withBase,
  type Impact,
  type RunScene,
  type SceneNode,
} from "./walls-model";
import { aheadByHours } from "../../../lib/test-clock";

const RUN = "11111111-2222-3333-4444-555555555555";
const UNIT_A = "aaaaaaaa-0000-0000-0000-000000000001"; // the caller's unit
const UNIT_B = "bbbbbbbb-0000-0000-0000-000000000002"; // a child of A, the run's unit
const UNIT_TOP = "cccccccc-0000-0000-0000-000000000003"; // A's parent, sent as a name only
const REASON = "PLANTED-REASON";
const CONTACT = "PLANTED-CONTACT";
const RULE = "PLANTED-RULE";

const fullCounters = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 0,
  refused: 0,
  guest: 0,
  held: 0,
  fault: 0,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 0,
  control: 0,
  config: 0,
  late: 0,
  ...o,
});
const unitCounters = (o: Partial<WallsUnitCounters> = {}): WallsUnitCounters => ({
  allowed: 0,
  refused: 0,
  guest: 0,
  held: 0,
  fault: 0,
  fidelity: 0,
  unclassified: 0,
  ...o,
});

const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: UNIT_B,
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-26),
  ...o,
});

const emptyBody = (o: Partial<RunWalls> = {}): RunWalls => ({
  run: item({ egress: "allowlist" }),
  projection: "security",
  layers: [],
  paths: [],
  struck: [],
  grants: [],
  holds: [],
  doors: [],
  counters: fullCounters(),
  ...o,
});

const fullBody = (): RunWalls =>
  emptyBody({
    layers: [
      { layer: "unit", name: "Payments", knobs: ["allowed_domains"] },
      { layer: "restriction", name: "Freeze", knobs: ["allow_all_egress"], locked: ["allow_all_egress"] },
      { layer: "future_layer", knobs: [] },
    ],
    paths: [
      { entry: "api.github.com", kind: "host" },
      { entry: "*.npmjs.org", kind: "wildcard" },
    ],
    struck: [
      { entry: "evil.example", field: "allowed_domains", cause: "denied by a wall", removed_by: { layer: "restriction", name: "Freeze", verified: true } },
      { entry: "other.example", field: "allowed_domains", cause: "narrowed", removed_by: { layer: "unit", verified: false } },
    ],
    exits: [
      { path: "api.github.com", route: "upstream", gate: "upstream-site", hairpin: false },
      { path: "*.npmjs.org", hairpin: false },
      { path: "git.corp.example", route: "internal", gate: "upstream-site", inner: "ih-1", hairpin: true },
      { path: "registry.example", route: "direct", gate: "direct", hairpin: false, discovered: "approval" },
    ],
    gates: [
      { id: "direct", kind: "direct", ordinal: 0, source: "site" },
      { id: "upstream-site", kind: "upstream", ordinal: 1, source: "site", ca_trusted: true, addr: "proxy.corp:3128" },
      { id: "upstream-runner-r1", kind: "upstream", ordinal: 2, source: "runner", runner_id: "r1" },
    ],
    inner: [
      { id: "ih-1", kind: "internal_host", label: "git.corp.example", suffix: ".corp.example" },
      { id: "cp", kind: "control_plane", label: "Wardyn" },
    ],
    grants: [
      { id: "g1", kind: "github_token", inside_sandbox: false },
      { id: "g2", kind: "env_secret", inside_sandbox: true },
      { id: "g3", kind: "api_key" },
    ],
    holds: [
      // Newest first, minutes against days apart, relative to the clock.
      { id: "h1", kind: "egress", requested_at: new Date(Date.now() - 5 * 60_000).toISOString() },
      { id: "h2", kind: "egress", requested_at: new Date(Date.now() - 3 * 86_400_000).toISOString() },
    ],
    doors: [
      { kind: "ui_app", name: "notebook", port: 8888, inbound: true },
      { kind: "terminal" as unknown as "ui_app" },
    ],
  });

const units: WallsUnit[] = [
  { id: UNIT_TOP, name: "Org root", depth: 0, egress_mode: "unknown" },
  { id: UNIT_A, name: "Finance", parent_id: UNIT_TOP, depth: 1, egress_mode: "allowlist" },
  { id: UNIT_B, name: "Payments", parent_id: UNIT_A, depth: 2, egress_mode: "allowlist" },
];
const edge = (host: string, port = 443, run = RUN): WallsEdge => ({ run_id: run, host, port, counters: unitCounters({ allowed: 1 }) });

const frame = (o: Partial<WallsFrame> = {}): WallsFrame => ({ t: aheadByHours(-26 + 10/60), window_ms: 1000, runs: [], ...o });
const runEntry = (counters: WallsCounters | WallsUnitCounters, samples: WallsFrame["runs"][number]["samples"] = [], hosts: WallsFrame["runs"][number]["hosts"] = []) => ({
  run_id: RUN,
  counters,
  hosts,
  samples,
});
const sample = (id: string, cls: string, o: Partial<WallsFrame["runs"][number]["samples"][number]> = {}) => ({ id, class: cls, ...o });

const allNodes = (s: RunScene): SceneNode[] => [...s.strata, ...s.paths, ...s.exits, ...s.gates, ...s.inner, ...s.struck, ...s.holds, ...s.grants, ...s.doors];

// Every string anywhere in a value, keys excluded.
function strings(v: unknown, out: string[] = []): string[] {
  if (typeof v === "string") out.push(v);
  else if (Array.isArray(v)) v.forEach((x) => strings(x, out));
  else if (v && typeof v === "object") Object.values(v).forEach((x) => strings(x, out));
  return out;
}

describe("walls model", () => {
  it("rule 1: projectionFor gives security only to a security operator outside unit_subtree", () => {
    const got = [true, false].flatMap((op) => ([undefined, "org", "unit_subtree"] as const).map((scope) => [op, scope, projectionFor(op, scope)]));
    expect(got).toEqual([
      [true, undefined, "security"],
      [true, "org", "security"],
      [true, "unit_subtree", "unit"],
      [false, undefined, "unit"],
      [false, "org", "unit"],
      [false, "unit_subtree", "unit"],
    ]);
    expect(projectionFor(true, "site" as never)).toBe("unit");
  });

  it("rule 2: shape by class, and a VM is a vault on a plinth whatever its class", () => {
    const shape = (o: Partial<WallsRunItem>) => buildRunModel(emptyBody({ run: item(o) })).run;
    expect(shape({ confinement_class: "CC1" })).toMatchObject({ shape: "fence", plinth: null });
    expect(shape({ confinement_class: "CC2" })).toMatchObject({ shape: "wall", plinth: null });
    expect(shape({ confinement_class: "CC3" })).toMatchObject({ shape: "vault", plinth: null });
    expect(shape({ confinement_class: "CC1", machine_kind: "linux_vm" })).toMatchObject({ shape: "vault", plinth: "vm" });
    expect(shape({ confinement_class: "CC1", machine_kind: "macos_vm" })).toMatchObject({ shape: "vault", plinth: "macos" });
    expect(shape({ confinement_class: "CC3", machine_kind: "container" })).toMatchObject({ shape: "vault", plinth: null });
    expect(buildUnitRunModel(item({ confinement_class: "CC1", machine_kind: "macos_vm" }), units, [], [UNIT_A]).run).toMatchObject({ shape: "vault", plinth: "macos" });
    expect(plinthLabels("macos")).toEqual([C.PLINTH_VM(C.PLINTH_MACOS)]);
    expect(plinthLabels("vm")).toEqual([C.PLINTH_VM("Linux VM")]);
    expect(plinthLabels(null)).toEqual([]);
  });

  it("rule 3: the door is the run's egress rule, and always closed for a unit admin", () => {
    const door = (egress?: WallsRunItem["egress"]) => buildRunModel(emptyBody({ run: item({ egress }) })).run.door;
    expect([door("sealed"), door("allowlist"), door("open"), door(undefined)]).toEqual(["none", "gate", "arch", "closed"]);
    for (const egress of ["sealed", "allowlist", "open", undefined] as const) {
      expect(buildUnitRunModel(item({ egress }), units, [], [UNIT_A]).run.door).toBe("closed");
    }
  });

  it("rule 4: danger only on refused, warning only on held; control, config, tool_rule and fidelity make no impact or path", () => {
    const base = withBase(buildRunModel(fullBody()), fullCounters({ allowed: 5, refused: 2, held: 1, fault: 1, tool_rule: 3, fidelity: 1, unclassified: 1, control: 9, config: 1 }), false);
    const classes = ["refused", "held", "fault", "unclassified", "allowed", "control", "config", "tool_rule", "fidelity"];
    const { scene, impacts } = applyFrame(
      base,
      frame({ runs: [runEntry(fullCounters({ allowed: 1 }), classes.map((c, i) => sample(`s${i}`, c, { host: `h${i}.example` })))] }),
      1000,
    );
    expect(impacts.map((i) => i.class).sort()).toEqual(["fault", "held", "refused", "unclassified"]);
    expect(scene.paths).toEqual(base.paths);
    for (const i of impacts) {
      if (i.tone === "danger") expect(i.class).toBe("refused");
      if (i.tone === "warning") expect(i.class).toBe("held");
      if (i.class === "fault" || i.class === "unclassified") expect(i.tone).toBe("muted");
    }
    for (const row of scene.counters) {
      if (row.tone === "danger") expect(row.key).toBe("refused");
      if (row.tone === "warning") expect(row.key).toBe("held");
    }
    expect(scene.counters.find((r) => r.key === "tool_rule")).toMatchObject({ tone: "muted", value: 3 });
    expect(scene.counters.filter((r) => r.key === "fault" || r.key === "unclassified").map((r) => r.tone)).toEqual(["muted", "muted"]);
    for (const n of allNodes(scene)) {
      expect(n.tone).not.toBe("danger");
      if (n.tone === "warning") expect(n.kind).toBe("hold");
    }
  });

  it("rule 5: every impact lands on the exit door, except a failure, at its path's end", () => {
    const base = buildRunModel(fullBody());
    const { impacts } = applyFrame(
      base,
      frame({
        runs: [
          runEntry(fullCounters(), [
            sample("r", "refused", { host: "api.github.com" }),
            sample("h", "held", { host: "api.github.com" }),
            sample("u", "unclassified", { host: "api.github.com" }),
            sample("f", "fault", { host: "api.github.com" }),
          ]),
        ],
      }),
      1,
    );
    const byId = Object.fromEntries(impacts.map((i) => [i.id, i]));
    expect([byId.r.anchor, byId.h.anchor, byId.u.anchor]).toEqual(["door", "door", "door"]);
    expect(byId.f.anchor).toBe("path_end");
    expect(byId.f.pathId).toBe(base.exits.find((e) => e.label === "api.github.com")!.id);
  });

  it("rule 6: strata are grey bands, violet for a restriction, padlocked when locked; the owner sees policy with no restriction name", () => {
    const s = buildRunModel(fullBody()).strata;
    expect(s.find((n) => n.label === `${C.LAYER.UNIT} · Payments`)).toMatchObject({ tone: "border", locked: false });
    expect(s.find((n) => n.label === `${C.LAYER.RESTRICTION} · Freeze`)).toMatchObject({ tone: "violet", locked: true });
    expect(s.find((n) => n.label === "future_layer")).toMatchObject({ tone: "border", kind: "stratum" });
    const owner = buildRunModel(
      emptyBody({
        projection: "owner",
        layers: [
          { layer: "policy", knobs: ["allowed_domains"] },
          { layer: "restriction", name: "Hidden-Name", knobs: ["x"] },
        ],
      }),
    );
    expect(owner.projection).toBe("owner");
    expect(owner.strata.map((n) => [n.label, n.tone])).toEqual([
      [C.LAYER.POLICY, "border"],
      [C.LAYER.POLICY, "border"],
    ]);
    expect(strings(owner).some((t) => t.includes("Hidden-Name"))).toBe(false);
  });

  it("rule 7: a verified struck row stubs to its layer's stratum, an unverified one to the narrowed-by-policy seam", () => {
    const s = buildRunModel(fullBody());
    const freeze = s.strata.find((n) => n.label === `${C.LAYER.RESTRICTION} · Freeze`)!;
    expect(s.struck.find((n) => n.label === "evil.example")!.to).toBe(freeze.id);
    expect(s.struck.find((n) => n.label === "other.example")!.to).toBe(SEAM_ID);
    expect(s.struck.find((n) => n.label === "other.example")!.detail).toEqual(["allowed_domains", "narrowed", C.NARROWED_BY_POLICY]);
    expect(s.strata.find((n) => n.id === SEAM_ID)).toMatchObject({ kind: "seam", label: C.NARROWED_BY_POLICY });
    expect(s.moreStruck).toBe(false);
    expect(buildRunModel(emptyBody({ next_cursor: "256" })).moreStruck).toBe(true);
    expect(buildRunModel(emptyBody()).strata.some((n) => n.id === SEAM_ID)).toBe(false);
    // A named remover with no band of its own goes to the seam, never into another unit's band.
    const parent = buildRunModel(
      emptyBody({
        layers: [{ layer: "unit", name: "Payments", knobs: ["allowed_domains"] }],
        struck: [{ entry: "evil.example", field: "allowed_domains", cause: "c", removed_by: { layer: "unit", name: "Finance", verified: true } }],
      }),
    );
    expect(parent.struck[0].to).toBe(SEAM_ID);
    expect(parent.struck[0].detail).toContain(C.REMOVED_BY(`${C.LAYER.UNIT} · Finance`));
    // A nameless kind matches its band by kind alone.
    const nameless = buildRunModel(
      emptyBody({
        layers: [{ layer: "deployment", knobs: ["allowed_domains"] }],
        struck: [{ entry: "x.example", field: "allowed_domains", cause: "c", removed_by: { layer: "deployment", name: "deployment", verified: true } }],
      }),
    );
    expect(nameless.struck[0].to).toBe(nameless.strata[0].id);
  });

  it("rule 8: exits land on their gate or inner node; no route draws to the door; a hairpin goes out and back; discovered is tagged", () => {
    const s = buildRunModel(fullBody());
    const ex = (p: string) => s.exits.find((e) => e.label === p)!;
    expect(ex("api.github.com")).toMatchObject({ to: "gate:upstream-site" });
    expect(ex("*.npmjs.org")).toMatchObject({ to: DOOR_ID });
    expect(ex("*.npmjs.org").tags).toContain(C.ROUTE_NOT_REPORTED);
    expect(ex("git.corp.example")).toMatchObject({ via: "gate:upstream-site", to: "inner:ih-1" });
    expect(ex("git.corp.example").tags).toContain(C.HAIRPIN);
    expect(ex("registry.example")).toMatchObject({ to: "gate:direct" });
    expect(ex("registry.example").tags).toContain(C.DISCOVERED(C.DISCOVERED_BY.APPROVAL));
    expect(s.paths.find((p) => p.label === "api.github.com")!.to).toBe("gate:upstream-site");
    expect(s.paths.find((p) => p.label === "*.npmjs.org")!.tags).toEqual([C.MAY_GO_HERE]);
    expect(buildRunModel(emptyBody({ paths: [{ entry: "*", kind: "allow_all" }] })).paths[0].tags).toEqual([C.MAY_GO_HERE_ALLOW_ALL]);
  });

  it("rule 9: corporate proxies fold into one cluster with a count; addr and suffix only when the body has them", () => {
    const s = buildRunModel(fullBody());
    expect(s.gates.find((g) => g.id === GATE_CLUSTER_ID)).toMatchObject({ kind: "gate_cluster", count: 2, label: C.CORPORATE_PROXIES(2) });
    const site = s.gates.find((g) => g.id === "gate:upstream-site")!;
    expect(site).toMatchObject({ group: GATE_CLUSTER_ID, label: C.CORPORATE_PROXY(1) });
    expect(site.detail).toEqual([C.CA_TRUSTED, "proxy.corp:3128"]);
    expect(s.gates.find((g) => g.id === "gate:upstream-runner-r1")!.detail).toEqual([]);
    expect(s.gates.find((g) => g.id === "gate:direct")).toMatchObject({ label: C.DIRECT, detail: [] });
    expect(s.inner.find((n) => n.id === "inner:ih-1")!.detail).toContain(".corp.example");
    expect(s.inner.find((n) => n.id === "inner:cp")!.detail).toEqual(["control_plane"]);
    expect(buildRunModel(emptyBody()).gates).toEqual([]);
  });

  it("rule 10: a grant outside the sandbox is a credential at the door; inside is copied in; absent cannot be said", () => {
    const g = buildRunModel(fullBody()).grants;
    expect(g.map((n) => [n.kind, n.tone, n.detail])).toEqual([
      ["credential", "primary", [C.ADDED_AT_DOOR]],
      ["copied_in", "muted", [C.COPIED_IN]],
      ["grant_unknown", "muted", [C.CANNOT_BE_SAID]],
    ]);
    expect(g[0].to).toBe(DOOR_ID);
  });

  it("rule 11: holds are one door node with a count, held since the oldest, linked to the run's approvals, with no countdown", () => {
    const h = buildRunModel(fullBody()).holds;
    expect(h).toHaveLength(1);
    expect(h[0]).toMatchObject({ kind: "hold", tone: "warning", count: 2, to: DOOR_ID, href: `/admin/runs/${RUN}?tab=approvals` });
    expect(h[0].detail).toEqual([C.HELD_SINCE("3d ago")]);
    expect(h[0].wait).toMatch(/^4320:0\d$/);
    expect(strings(h).some((t) => /\bin \d/.test(t))).toBe(false);
    expect(buildRunModel(emptyBody()).holds).toEqual([]);
    const ahead = buildRunModel(emptyBody({ holds: [{ id: "h3", kind: "egress", requested_at: new Date(Date.now() + 10 * 60_000).toISOString() }] })).holds;
    expect(ahead[0].detail).toEqual([C.HELD_SINCE(relativeTime(new Date().toISOString()))]);
    expect(ahead[0].wait).toBe("00:00");
  });

  it("rule 12: doors in are only ui_app, through the floor in info", () => {
    const d = buildRunModel(fullBody()).doors;
    expect(d).toHaveLength(1);
    expect(d[0]).toMatchObject({ kind: "door_in", tone: "info", label: "notebook", detail: [C.PORT(8888), C.INBOUND] });
  });

  it("rule 13: the badge counts known host paths and discovered exits, null for a unit admin, and never says static or dynamic", () => {
    const s = buildRunModel(fullBody());
    expect(s.badge).toEqual({ known: 1, discovered: 1 });
    expect(buildUnitRunModel(item(), units, [edge("a.example")], [UNIT_A]).badge).toBeNull();
    expect(strings(s).some((t) => /\b(static|dynamic)\b/i.test(t))).toBe(false);
    expect(strings(C).some((t) => /\b(static|dynamic)\b/i.test(t))).toBe(false);
  });

  it("rule 14: unit projection: own strata, one org exit, nothing else, and a deep walk finds no danger, warning, reason, contact or rule", () => {
    const edges = [edge("a.example"), edge("b.example", 8443), edge("other-run.example", 443, "99999999-0000-0000-0000-000000000000")];
    const scene = withBase(buildUnitRunModel(item({ egress: "open" }), units, edges, [UNIT_A]), unitCounters({ allowed: 4, refused: 2, held: 1 }), false);
    expect(scene.projection).toBe("unit");
    expect(scene.strata.map((s) => s.label)).toEqual(["Payments", "Finance"]);
    expect(scene.strata.every((s) => s.tone === "border")).toBe(true);
    const outside = buildUnitRunModel(item(), units, edges, ["not-in-chain"]);
    expect([outside.strata, outside.paths, outside.exits]).toEqual([[], [], []]);
    expect([unitRunInScope(item(), units, [UNIT_A]), unitRunInScope(item(), units, ["not-in-chain"]), unitRunInScope(item(), [], [UNIT_A])]).toEqual([true, false, false]);
    expect(scene.paths.map((p) => [p.label, p.to])).toEqual([
      ["a.example", ORG_EXIT_ID],
      ["b.example:8443", ORG_EXIT_ID],
    ]);
    expect(scene.exits.map((e) => e.kind)).toEqual(["org_exit"]);
    expect([scene.gates, scene.inner, scene.grants, scene.doors, scene.struck, scene.holds]).toEqual([[], [], [], [], [], []]);

    const impacts: Impact[] = [];
    let s = scene;
    const unitFrame = frame({ runs: [runEntry(unitCounters({ allowed: 1 }), [sample("u1", "refused", { host: "a.example" }), sample("u2", "held"), sample("u3", "fault")])] });
    const fullShaped = frame({
      runs: [
        runEntry(fullCounters({ allowed: 3, refused: 2, held: 1, control: 4 }), [
          sample("f1", "refused", { host: "a.example", refusal_reason: REASON, policy_contact: CONTACT, matched_rule: RULE }),
          sample("f2", "held", { approval_id: "ap1", policy_contact: CONTACT }),
        ]),
      ],
    });
    for (const f of [unitFrame, fullShaped]) {
      const r = applyFrame(s, f, 5);
      s = r.scene;
      impacts.push(...r.impacts);
    }
    expect(impacts.map((i) => i.class).sort()).toEqual(["fault", "held", "held", "refused", "refused"]);
    expect(impacts.every((i) => i.tone === "muted")).toBe(true);
    const walked = [...strings(s), ...strings(impacts)];
    expect(walked).not.toContain("danger");
    expect(walked).not.toContain("warning");
    expect(walked.filter((t) => t.includes(REASON) || t.includes(CONTACT) || t.includes(RULE))).toEqual([]);
  });

  it("rule 15: counter rows, one per class, in the security, owner and unit forms", () => {
    const sec = withBase(buildRunModel(emptyBody()), fullCounters({ allowed: 1, refused: 2, guest: 1, fault: 3, held: 4, tool_rule: 5, fidelity: 6, unclassified: 7 }), false);
    expect(sec.counters.map((r) => [r.label, r.tone, r.value])).toEqual([
      [C.ALLOWED, "cyan", 1],
      [C.REFUSED, "danger", 2],
      [C.FAILED, "muted", 3],
      [C.HELD, "warning", 4],
      [C.TOOL, "muted", 5],
      [C.NOT_RECORDED, "muted", 6],
      [C.UNCLASSIFIED, "muted", 7],
    ]);
    expect(sec.counters[1].sub).toBe(C.GUEST_OS(1));
    const owner = withBase(buildRunModel(emptyBody({ projection: "owner" })), fullCounters({ refused: 1 }), false);
    expect(owner.counters.map((r) => r.key)).toEqual(sec.counters.map((r) => r.key));
    expect(owner.counters[1].sub).toBeUndefined();
    const unit = withBase(buildUnitRunModel(item(), units, [], [UNIT_A]), unitCounters({ allowed: 1, refused: 2, guest: 2, fault: 3, unclassified: 4, held: 5, fidelity: 6 }), false);
    expect(unit.counters.map((r) => [r.label, r.tone, r.value])).toEqual([
      [C.ALLOWED, "cyan", 1],
      [C.REFUSED, "muted", 2],
      [C.FAILED, "muted", 3],
      [C.UNCLASSIFIED, "muted", 4],
      [C.HELD, "muted", 5],
      [C.NOT_RECORDED, "muted", 6],
    ]);
    expect(unit.counters[1].sub).toBe(C.GUEST_OS(2));
  });

  it("rule 16: counts come from the base read; a frame sets only live; a stale frame unknowns it; carryLive keeps live and frame hosts", () => {
    const allowed = (s: RunScene) => s.counters.find((r) => r.key === "allowed")!.value;
    const base = withBase(buildRunModel(emptyBody()), fullCounters({ allowed: 400 }), false);
    expect(buildRunModel(emptyBody()).live).toBeNull();
    expect(base.baseCurrent).toBe(true);
    const one = applyFrame(base, frame({ runs: [runEntry(fullCounters({ allowed: 1 }))] }), 10).scene;
    expect([allowed(one), one.live]).toEqual([400, { allowedPerSec: 1, at: 10, sampled: [] }]);
    const empty = applyFrame(base, frame(), 11).scene;
    expect([allowed(empty), empty.live]).toEqual([400, { allowedPerSec: 0, at: 11, sampled: [] }]);
    const stale = applyFrame(one, frame({ stale: true }), 12).scene;
    expect([allowed(stale), stale.live, stale.baseCurrent]).toEqual([400, null, false]);
    expect(withBase(stale, fullCounters({ allowed: 401 }), false).baseCurrent).toBe(true);

    const unit = withBase(buildUnitRunModel(item(), units, [edge("a.example")], [UNIT_A]), unitCounters({ allowed: 400 }), false);
    const framed = applyFrame(unit, frame({ runs: [runEntry(unitCounters({ allowed: 2 }), [], [{ host: "x.example", count: 2 }, { host: "a.example", port: 443, count: 1 }])] }), 20).scene;
    expect(framed.paths.map((p) => p.label)).toEqual(["a.example", "x.example"]);
    const rebuilt = carryLive(framed, withBase(buildUnitRunModel(item(), units, [edge("a.example")], [UNIT_A]), unitCounters({ allowed: 410 }), false));
    expect(rebuilt.paths.map((p) => p.label)).toEqual(["a.example", "x.example"]);
    expect(rebuilt.live).toEqual({ allowedPerSec: 2, at: 20, sampled: [] });
    expect(allowed(rebuilt)).toBe(410);
    expect(carryLive(null, unit)).toBe(unit);
    // The security tier keeps live and its own paths.
    const secRebuilt = carryLive(one, base);
    expect([secRebuilt.live, secRebuilt.paths]).toEqual([one.live, base.paths]);
    // Another projection of the same run carries nothing.
    const secOfSameRun = buildRunModel(emptyBody({ run: item({ id: RUN }) }));
    expect(carryLive(framed, secOfSameRun)).toBe(secOfSameRun);
    // Only frame-added hosts carry: a topology path the next read no longer has is gone.
    const before = buildUnitRunModel(item(), units, [edge("a.example"), edge("gone.example")], [UNIT_A]);
    expect(carryLive(before, buildUnitRunModel(item(), units, [edge("a.example")], [UNIT_A])).paths.map((p) => p.label)).toEqual(["a.example"]);
  });

  it("rule 17: applyFrame reads only this run's entry; samples become impacts, refused first; the reason labels them outside the unit projection", () => {
    const base = buildRunModel(emptyBody());
    const other = { ...runEntry(fullCounters({ allowed: 9 }), [sample("o1", "refused")]), run_id: "someone-else" };
    const mine = runEntry(fullCounters({ allowed: 1 }), [sample("a", "held"), sample("b", "unclassified"), sample("c", "refused", { refusal_reason: "push rule" }), sample("d", "refused")]);
    const { scene, impacts } = applyFrame(base, frame({ runs: [other, mine] }), 3);
    expect(scene.live).toEqual({ allowedPerSec: 1, at: 3, sampled: [] });
    expect(impacts.map((i) => i.id)).toEqual(["c", "d", "a", "b"]);
    expect(impacts.map((i) => i.label)).toEqual(["push rule", C.REFUSED, C.HELD, C.UNCLASSIFIED]);
    const owner = applyFrame(buildRunModel(emptyBody({ projection: "owner" })), frame({ runs: [mine] }), 3).impacts;
    expect(owner[0].label).toBe("push rule");
    expect(applyFrame(base, frame({ runs: [other] }), 4).impacts).toEqual([]);
  });

  it("rule 18: safeLabel strips control and bidi characters, caps at 64, and marks IDN-looking text", () => {
    const rlo = safeLabel("evil‮txt.example");
    expect(rlo).toEqual({ text: "eviltxt.example", idn: true });
    expect(safeLabel("a\u0000b\u001Fc\u007Fd\u009Fe‎f‏g⁦h⁩i")).toEqual({ text: "abcdefghi", idn: true });
    expect(safeLabel("xn--bcher-kva.example")).toEqual({ text: "xn--bcher-kva.example", idn: true });
    expect(safeLabel("XN--BCHER-KVA.EXAMPLE").idn).toBe(true);
    expect(safeLabel("a\u0001b")).toEqual({ text: "ab", idn: true });
    expect(safeLabel("bücher.example").idn).toBe(true);
    expect(safeLabel("api.github.com")).toEqual({ text: "api.github.com", idn: false });
    const long = safeLabel("a".repeat(80));
    expect(Array.from(long.text)).toHaveLength(64);
    expect(long.text.endsWith("…")).toBe(true);
    expect(safeLabel("a".repeat(64)).text).toBe("a".repeat(64));
    expect(buildRunModel(emptyBody({ paths: [{ entry: "evil‮txt.example", kind: "host" }] })).paths[0]).toMatchObject({ label: "eviltxt.example", idn: true });
  });

  it("a broad entry's recorded reasons show in its detail, each with its layer; none recorded says so", () => {
    const paths = buildRunModel(
      emptyBody({
        paths: [
          { entry: "*.files.example.com", kind: "wildcard", reason_required: true, reasons: [{ layer: "unit", unit_id: "u1", reason: "Release assets\u202e." }, { layer: "boundary", reason: "Mirrors." }] },
          { entry: "s3.amazonaws.com", kind: "host", reason_required: true },
          { entry: "api.example.com", kind: "host" },
        ],
      }),
    ).paths;
    expect(paths[0].detail).toEqual(["wildcard", C.PATH_REASON(C.LAYER.UNIT, "Release assets."), C.PATH_REASON(C.LAYER.BOUNDARY, "Mirrors.")]);
    expect(paths[1].detail).toEqual(["host", C.PATH_NO_REASON]);
    expect(paths[2].detail).toEqual(["host"]);
  });

  it("rule 19: partial on route B or on topology sets partial", () => {
    const body = emptyBody({ partial: true });
    expect(buildRunModel(body).partial).toBe(true);
    expect(withBase(buildRunModel(body), body.counters, !!body.partial).partial).toBe(true);
    expect(withBase(buildRunModel(emptyBody()), fullCounters(), false).partial).toBe(false);
    const topoPartial = true;
    expect(withBase(buildUnitRunModel(item(), units, [], [UNIT_A]), unitCounters(), topoPartial).partial).toBe(true);
  });

  it("rule 20: listRows gives the security columns, or the unit columns and one elsewhere row", () => {
    const topo: WallsTopology = {
      as_of: aheadByHours(-26),
      scope: "org",
      window_sec: 900,
      units,
      runs: {
        items: [
          item({ state: "FAILED", runner_id: "abcdef12-0000-0000-0000-000000000000", counters: fullCounters({ allowed: 1, refused: 2, fault: 3, held: 4, tool_rule: 5, fidelity: 6, unclassified: 7 }) }),
          item({ id: "22222222-0000-0000-0000-000000000000", unit_id: undefined }),
        ],
      },
      hosts: [],
      edges: {},
    };
    const sec = listRows(topo, "security");
    expect(sec).toHaveLength(2);
    expect(sec[0].cells.map((c) => c.key)).toEqual([...LIST_COLUMNS.security]);
    expect(sec[0].cells.map((c) => c.text)).toEqual(["11111111", "Payments", "abcdef12", "Failed", "1", "2", "3", "4", "5", "6", "7"]);
    expect(sec[0].href).toBe(`/admin/walls/runs/${RUN}`);
    expect(sec[1].cells.find((c) => c.key === "runner")!.text).toBe(C.REMOTE_HOSTED);
    expect(sec[1].cells.find((c) => c.key === "unit")!.text).toBe(C.NO_VALUE);
    expect(sec[1].cells.find((c) => c.key === "allowed")!.text).toBe(C.NO_VALUE);

    const unitTopo: WallsTopology = {
      ...topo,
      scope: "unit_subtree",
      runs: { items: [item({ counters: unitCounters({ allowed: 1, refused: 2, fault: 3, unclassified: 4, held: 5 }) })] },
      elsewhere: { runs: "<5", live: "<5", held: "<5", not_allowed: "<5", allowed: "<5" },
    };
    const u = listRows(unitTopo, "unit");
    expect(u[0].cells.map((c) => c.key)).toEqual([...LIST_COLUMNS.unit]);
    expect(u[0].cells.map((c) => c.text)).toEqual(["11111111", "Payments", "Running", "1", "2", "3", "4", "5"]);
    expect(u[0].cells.filter((c) => c.tone).map((c) => c.tone)).toEqual(["cyan", "muted", "muted", "muted", "muted"]);
    expect(u[1]).toMatchObject({ kind: "elsewhere", href: null, note: "<5 denied, kinds not told apart · <5 allowed, not comparable with your runs" });
    expect(u[1].cells.map((c) => c.key)).toEqual([...LIST_COLUMNS.unit]);
    expect(u[1].cells.find((c) => c.key === "allowed")!.text).toBe(C.NO_VALUE);
    expect(u[1].cells.find((c) => c.key === "held")!.text).toBe(C.ELSEWHERE_HELD_RUNS("<5"));
    expect(listRows(topo, "unit")[0].cells.map((c) => c.key)).toEqual([...LIST_COLUMNS.unit]);
    expect(listRows(unitTopo, "security").every((r) => !r.cells.some((c) => c.key === "runner"))).toBe(true);
    expect(strings(u)).not.toContain("danger");
  });
});
