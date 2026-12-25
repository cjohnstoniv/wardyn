/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The moving parts of the run scene, with fake timers and a 1280×720 viewport: the flash limits per screen region,
// the pulse rate, where each impact lands, and what the traffic, impact and hold updates draw when the scene is not
// animated; and the comets' budget, the arrows that stand in for them, and the beacons.
import { readFileSync } from "node:fs";
import { CylinderGeometry, InstancedMesh, Matrix4, type Object3D, Quaternion, Vector3 } from "three";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsFrame, WallsUnitCounters } from "../../../../lib/api/walls-view";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import { applyFrame, buildRunModel, buildUnitRunModel, type Impact, type RunScene } from "../walls-model";
import { createImpactQueue } from "../walls-store";
import { buildExitDoor } from "./exit-door";
import { createFlashScheduler, FLASHES_PER_SECOND, type Flash, PULSE_PERIOD_MS, pulseLevel } from "./flash-scheduler";
import { buildHolds, updateHolds } from "./holds";
import { createImpactLayer, impactAnchor } from "./impacts";
import { materialFor } from "./materials";
import { buildPaths, sceneLayout } from "./paths";
import { ARROW_DRAWS, COMET_BUDGET, COMET_CAPACITY, COMET_REFILL_PER_S, COMET_SIZES, COMET_TRAVEL_MS, createTraffic, refillBudget } from "./traffic";
import { aheadByHours } from "../../../../lib/test-clock";

const VIEWPORT = { width: 1280, height: 720 };
const RUN = "11111111-2222-3333-4444-555555555555";
const counters: WallsUnitCounters = { allowed: 0, refused: 0, guest: 0, held: 0, fault: 0, fidelity: 0, unclassified: 0 };

const body = (): RunWalls => ({
  run: { id: RUN, unit_id: "u", state: "RUNNING", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: aheadByHours(-2), egress: "allowlist" },
  projection: "security",
  layers: [{ layer: "unit", name: "Payments", knobs: [] }],
  paths: [{ entry: "api.github.com", kind: "host" }],
  struck: [],
  exits: [{ path: "api.github.com", route: "direct", gate: "direct", hairpin: false }],
  gates: [{ id: "direct", kind: "direct", ordinal: 0, source: "site" }],
  grants: [],
  holds: [{ id: "ap1", kind: "egress", requested_at: aheadByHours(-2) }],
  doors: [],
  counters: { ...counters, tool_rule: 0, control: 0, config: 0, late: 0 },
});

// A beat with allowed traffic samples it on `host`, as the stream does.
const beat = (samples: { id: string; class: string; host?: string }[], allowed = 0, host = "api.github.com"): WallsFrame => ({
  t: aheadByHours(-2),
  window_ms: 1000,
  runs: [{ run_id: RUN, counters: { ...counters, allowed }, hosts: [], samples: allowed ? [...samples, { id: "ok", class: "allowed", host }] : samples }],
});

const refused = (n: number): Impact => ({ id: `r${n}`, class: "refused", tone: "danger", anchor: "door", label: C.REFUSED, idn: false, at: Date.now() });

const START = Date.now();
beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(START);
});
afterEach(() => {
  vi.useRealTimers();
});

describe("the flash limits", () => {
  it("50 refused impacts in one region within 1 s give at most 2 flashes and a ×N total of 50", () => {
    const scheduler = createFlashScheduler(VIEWPORT);
    const queue = createImpactQueue();
    const flashes: Flash[] = [];
    for (let i = 0; i < 50; i++) {
      queue.push([refused(i)]);
      flashes.push(...scheduler.drain(queue, Date.now(), () => ({ x: 100, y: 100 })));
      vi.advanceTimersByTime(19);
    }
    expect(flashes.length).toBeGreaterThan(0);
    expect(flashes.length).toBeLessThanOrEqual(FLASHES_PER_SECOND);
    expect(flashes.reduce((n, f) => n + f.count, 0)).toBe(50);
    expect(new Set(flashes.map((f) => f.region))).toEqual(new Set([scheduler.regionOf(100, 100)]));
  });

  it("the impact layer shows that total as ×50 at the door", () => {
    const scene = buildRunModel(body());
    const layer = createImpactLayer(VIEWPORT);
    const queue = createImpactQueue();
    for (let i = 0; i < 50; i++) {
      queue.push([refused(i)]);
      layer.update({ scene, queue, nowMs: Date.now(), animate: true, viewport: VIEWPORT, project: () => ({ x: 640, y: 360 }) });
      vi.advanceTimersByTime(19);
    }
    expect(layer.labels.filter((l) => l.shown).map((l) => l.text)).toEqual([C.IMPACT_TIMES(50)]);
    expect(layer.meshFor("danger").count).toBeLessThanOrEqual(FLASHES_PER_SECOND);
  });

  it("over 5 s each region admits at most 2 flashes a second, and other regions keep their own", () => {
    const scheduler = createFlashScheduler(VIEWPORT);
    const queue = createImpactQueue();
    const flashes: Flash[] = [];
    const start = Date.now();
    while (Date.now() - start < 5000) {
      queue.push([refused(0), refused(1)]);
      let k = 0;
      flashes.push(...scheduler.drain(queue, Date.now(), () => (k++ % 2 ? { x: 1200, y: 700 } : { x: 10, y: 10 })));
      vi.advanceTimersByTime(50);
    }
    const regions = new Set(flashes.map((f) => f.region));
    expect(regions.size).toBe(2);
    for (const r of regions) {
      const at = flashes.filter((f) => f.region === r).map((f) => f.at);
      expect(at.length).toBeLessThanOrEqual(FLASHES_PER_SECOND * 5);
      for (let i = FLASHES_PER_SECOND; i < at.length; i++) expect(at[i] - at[i - FLASHES_PER_SECOND]).toBeGreaterThanOrEqual(1000);
    }
    expect(flashes.reduce((n, f) => n + f.count, 0)).toBe(200);
  });
});

describe("the pulse rate", () => {
  it("pulses are at most 1 Hz, and a hold's lintel follows them", () => {
    expect(PULSE_PERIOD_MS).toBeGreaterThanOrEqual(1000);
    const holds = [buildHolds(buildRunModel(body()), materialFor)];
    const lintel = holds[0].children[0];
    let rises = 0;
    let prev = pulseLevel(Date.now());
    let lowest = Infinity;
    let highest = -Infinity;
    for (let t = 0; t < 5000; t += 10) {
      vi.advanceTimersByTime(10);
      const now = Date.now();
      const level = pulseLevel(now);
      if (prev < 0.5 && level >= 0.5) rises++;
      prev = level;
      expect(updateHolds(holds, now, true)).toBe(true);
      lowest = Math.min(lowest, lintel.scale.x);
      highest = Math.max(highest, lintel.scale.x);
    }
    expect(rises).toBeLessThanOrEqual(5);
    expect(highest).toBeGreaterThan(lowest);
  });
});

describe("where impacts land", () => {
  it("every impact anchor for refused, held and unclassified is the door's position; a failure lands at its path's end", () => {
    const scene = buildRunModel(body());
    const { impacts } = applyFrame(
      scene,
      beat(["refused", "held", "unclassified", "fault"].map((c, i) => ({ id: `s${i}`, class: c, host: "api.github.com" }))),
      Date.now(),
    );
    const door = buildExitDoor(scene, materialFor).getObjectByName("door")!.position;
    const layout = sceneLayout(scene);
    const byClass = Object.fromEntries(impacts.map((i) => [i.class, impactAnchor(layout, i)]));
    expect(Object.keys(byClass).sort()).toEqual(["fault", "held", "refused", "unclassified"]);
    for (const c of ["refused", "held", "unclassified"]) expect(byClass[c].equals(door), c).toBe(true);
    const fault = impacts.find((i) => i.class === "fault")!;
    expect([fault.anchor, fault.pathId]).toEqual(["path_end", "exit:api.github.com"]);
    expect(byClass.fault.equals(layout.ends.get("path:api.github.com")!)).toBe(true);
    expect(byClass.fault.equals(door)).toBe(false);
  });
});

describe("the animate flag", () => {
  const live = (scene: RunScene, allowed: number) => applyFrame(scene, beat([], allowed), Date.now()).scene;

  it("traffic starts comets from the beat's rate within the budget, only while animated and live", () => {
    const traffic = createTraffic();
    const scene = buildRunModel(body());
    const particles = () => comets(traffic.group).reduce((n, o) => n + o.count, 0);
    const t0 = Date.now();
    expect(traffic.update(scene, t0, true)).toBe(false);
    expect(particles()).toBe(0);
    // 10 a second for 1 s asks for 10; the full budget of 8 takes 8 of them and the rest are dropped.
    const busy = live(scene, 10);
    expect(traffic.update(busy, t0, true)).toBe(false);
    expect(traffic.update(busy, t0 + 1000, true)).toBe(true);
    expect(traffic.budget).toBe(0);
    expect(particles()).toBe(COMET_BUDGET);
    expect(traffic.update(busy, t0 + 1000, false)).toBe(false);
    expect(particles()).toBe(0);
  });

  it("impacts and holds draw their end state and ask for no further frame when not animated", () => {
    const scene = buildRunModel(body());
    const layer = createImpactLayer(VIEWPORT);
    const queue = createImpactQueue();
    queue.push([refused(0)]);
    const args = { scene, queue, viewport: VIEWPORT, project: () => ({ x: 640, y: 360 }) };
    expect(layer.update({ ...args, nowMs: Date.now(), animate: false })).toBe(false);
    // The refused burst is transient: its still form is the scorch, drawn at once.
    const m = layer.meshFor("danger");
    expect(m.count).toBe(1);
    const read = new Matrix4();
    m.getMatrixAt(0, read);
    const scorch = new Vector3();
    read.decompose(new Vector3(), new Quaternion(), scorch);
    expect(scorch.x).toBeCloseTo(0.25);
    // Animated, the same impact bursts first.
    const animated = createImpactLayer(VIEWPORT);
    queue.push([refused(1)]);
    expect(animated.update({ ...args, nowMs: Date.now(), animate: true })).toBe(true);

    const holds = [buildHolds(scene, materialFor)];
    expect(updateHolds(holds, Date.now() + PULSE_PERIOD_MS / 2, false)).toBe(false);
    expect(holds[0].children[0].scale.x).toBe(1);
  });
});

const comets = (g: Object3D): InstancedMesh[] => g.children.filter((o): o is InstancedMesh => o instanceof InstancedMesh && o.name.startsWith("comets:"));
const arrowsOf = (g: Object3D): InstancedMesh[] => g.children.filter((o): o is InstancedMesh => o instanceof InstancedMesh && o.userData.kind === "arrows");
const livePaths = (n: number) => {
  const many = { ...body(), paths: Array.from({ length: n }, (_, i) => ({ entry: `h${i}.example`, kind: "host" as const })) };
  return applyFrame(buildRunModel(many), beat([], 1, "h0.example"), Date.now()).scene;
};
const unitScene = (): RunScene =>
  buildUnitRunModel(
    { id: RUN, unit_id: "bbbbbbbb-0000-0000-0000-000000000002", state: "RUNNING", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: aheadByHours(-2), egress: "allowlist", machine_kind: "linux_vm" },
    [
      { id: "cccccccc-0000-0000-0000-000000000003", name: "Org root", depth: 0, egress_mode: "unknown" },
      { id: "aaaaaaaa-0000-0000-0000-000000000001", name: "Finance", parent_id: "cccccccc-0000-0000-0000-000000000003", depth: 1, egress_mode: "allowlist" },
      { id: "bbbbbbbb-0000-0000-0000-000000000002", name: "Payments", parent_id: "aaaaaaaa-0000-0000-0000-000000000001", depth: 2, egress_mode: "allowlist" },
    ],
    ["a.example", "b.example"].map((host) => ({ run_id: RUN, host, port: 443, counters })),
    ["aaaaaaaa-0000-0000-0000-000000000001"],
  );

/** Every `sin(` argument's rate in rad/s. The only form allowed is `<rate> * <seconds>`, with an optional `+ phase`;
 *  any other form reads as Infinity, so the check fails on it. */
const sinRates = (src: string): number[] =>
  [...src.matchAll(/sin\(([^)]*)\)/g)].map(([, arg]) => {
    const m = /^\s*(\d*\.?\d+)\s*\*\s*[A-Za-z_][\w.]*\s*(\+[^)]*)?$/.exec(arg);
    return m ? Number(m[1]) : Infinity;
  });

describe("walls comets", () => {
  const COMET_SRC = ["src/app/components/screens/walls/canvas/traffic.ts", "src/app/components/screens/walls/canvas/paths.ts"];

  it("walls comets 1: from 0, 1 s of updates gives a budget of 7; it never exceeds 8; a spawn costs 1", () => {
    let budget = 0;
    for (let i = 0; i < 60; i++) budget = refillBudget(budget, 1 / 60);
    expect(budget).toBeCloseTo(COMET_REFILL_PER_S, 9);
    for (let i = 0; i < 600; i++) {
      budget = refillBudget(budget, 1 / 60);
      expect(budget).toBeLessThanOrEqual(COMET_BUDGET);
    }
    expect(budget).toBe(COMET_BUDGET);
    expect(refillBudget(COMET_BUDGET, 3600)).toBe(COMET_BUDGET);
    // Through the layer: it starts full, and one comet a second for 1 s spends one.
    const traffic = createTraffic();
    const scene = applyFrame(buildRunModel(body()), beat([], 1), Date.now()).scene;
    const t0 = Date.now();
    traffic.update(scene, t0, true);
    expect(traffic.budget).toBe(COMET_BUDGET);
    traffic.update(scene, t0 + 1000, true);
    expect(traffic.budget).toBe(COMET_BUDGET - 1);
    // Drained by a flood, half a second with no traffic refills 3.5, half of the 7 a second.
    const drained = createTraffic();
    const quiet = buildRunModel(body());
    const flood = applyFrame(quiet, beat([], 1000), t0).scene;
    drained.update(flood, t0, true);
    drained.update(flood, t0 + 100, true);
    expect(drained.budget).toBe(0);
    drained.update(quiet, t0 + 600, true);
    expect(drained.budget).toBeCloseTo(3.5, 9);
  });

  it("walls comets 2: one comet mesh per tone present, the same meshes at 0, 1 and 8 comets", () => {
    const traffic = createTraffic();
    const quiet = buildRunModel(body());
    const tones = new Set(sceneLayout(quiet).lines.filter((l) => l.comets).map((l) => l.tone));
    expect(tones.size).toBeGreaterThan(0);
    const t0 = Date.now();
    traffic.update(quiet, t0, true);
    const at0 = comets(traffic.group);
    expect(at0.map((m) => m.userData.tone).sort()).toEqual([...tones].sort());
    expect(at0.reduce((n, m) => n + m.count, 0)).toBe(0);
    const one = applyFrame(quiet, beat([], 1), t0).scene;
    traffic.update(one, t0, true);
    traffic.update(one, t0 + 1000, true);
    const at1 = comets(traffic.group);
    expect(at1.reduce((n, m) => n + m.count, 0)).toBe(1);
    // A flood spends the budget at once; 200 ms on, every particle of the eight out is drawn, and the 1.4 comets the
    // refill bought since start one more, by its head alone.
    const flood = applyFrame(quiet, beat([], 1000), t0).scene;
    traffic.update(flood, t0 + 1050, true);
    traffic.update(flood, t0 + 1250, true);
    const at8 = comets(traffic.group);
    expect(at8.reduce((n, m) => n + m.count, 0)).toBe(8 * COMET_SIZES.length + 1);
    expect(COMET_CAPACITY).toBe(92);
    expect(at1).toEqual(at0);
    expect(at8).toEqual(at0);
    for (let i = 0; i < at0.length; i++) {
      expect(at1[i]).toBe(at0[i]);
      expect(at8[i]).toBe(at0[i]);
    }
    // A comet ends with its last particle: still out at the end of its path, gone a millisecond later.
    const span = COMET_TRAVEL_MS + 3 * 40;
    expect(traffic.update(quiet, t0 + 1050 + span, true)).toBe(true);
    expect(comets(traffic.group).reduce((n, m) => n + m.count, 0)).toBe(7 + COMET_SIZES.length);
    expect(traffic.update(quiet, t0 + 1050 + span + 1, true)).toBe(true);
    expect(comets(traffic.group).reduce((n, m) => n + m.count, 0)).toBe(COMET_SIZES.length);
    expect(traffic.update(quiet, t0 + 1250 + span + 1, true)).toBe(false);
    expect(comets(traffic.group).reduce((n, m) => n + m.count, 0)).toBe(0);
  });

  it("walls comets 3: not animated, no comet is drawn and an arrow stands on every path; animated, the arrows hide", () => {
    const traffic = createTraffic();
    const scene = applyFrame(buildRunModel(body()), beat([], 1000), Date.now()).scene;
    const t0 = Date.now();
    traffic.update(scene, t0, true);
    expect(traffic.update(scene, t0 + 500, true)).toBe(true);
    expect(comets(traffic.group).some((m) => m.count > 0)).toBe(true);
    expect(traffic.arrows().visible).toBe(false);
    expect(traffic.update(scene, t0 + 516, false)).toBe(false);
    for (const m of comets(traffic.group)) expect([m.count, m.visible], m.name).toEqual([0, false]);
    expect(traffic.arrows().count).toBe(sceneLayout(scene).lines.length);
    expect(traffic.arrows().count).toBe(scene.paths.length);
    expect(traffic.arrows().visible).toBe(true);
    // Each arrow stands at its path's middle, its tip along the way out.
    const read = new Matrix4();
    const pos = new Vector3();
    const rot = new Quaternion();
    traffic.arrows().getMatrixAt(0, read);
    read.decompose(pos, rot, new Vector3());
    const line = sceneLayout(scene).lines[0];
    const ends = line.points[line.points.length - 1].clone().sub(line.points[0]);
    expect(new Vector3(0, 1, 0).applyQuaternion(rot).dot(ends)).toBeGreaterThan(0);
    expect(traffic.arrows().boundingSphere).not.toBeNull();
    expect(traffic.update(scene, t0 + 532, true)).toBe(false);
    expect(traffic.arrows().visible).toBe(false);
  });

  it("walls comets 4: every comet mesh holds a full budget, is never culled, and draws with its tone's glow", () => {
    const traffic = createTraffic();
    traffic.update(livePaths(3), Date.now(), true);
    traffic.meshFor("danger");
    const all = comets(traffic.group);
    expect(all.length).toBeGreaterThan(1);
    for (const m of all) {
      expect(m.instanceMatrix.count, m.name).toBeGreaterThanOrEqual(32);
      expect(m.frustumCulled, m.name).toBe(false);
      expect(m.material, m.name).toBe(materialFor(m.userData.tone, "glow"));
    }
  });

  it("#4452: a comet runs only on a path a sample showed allowed traffic on, and a refusals-only beat keeps them", () => {
    const quietExit = { path: "quiet.example", route: "direct" as const, gate: "direct", hairpin: false };
    const two = { ...body(), paths: [...body().paths, { entry: "quiet.example", kind: "host" as const }], exits: [...body().exits!, quietExit] };
    const t0 = Date.now();
    const busy = applyFrame(buildRunModel(two), beat([], 1000), t0).scene;
    expect(sceneLayout(busy).lines.filter((l) => l.comets)).toHaveLength(2);
    expect(busy.live!.sampled).toContain("path:api.github.com");
    expect(busy.live!.sampled).not.toContain("path:quiet.example");
    const flooded = applyFrame(busy, beat([{ id: "r", class: "refused", host: "quiet.example" }], 0), t0).scene;
    expect(flooded.live!.sampled).toEqual(busy.live!.sampled);
    // Traffic with no allowed sample yet moves nothing.
    const none = { ...busy, live: { ...busy.live!, sampled: [] } };
    const traffic = createTraffic();
    traffic.update(none, t0, true);
    expect(traffic.update(none, t0 + 1000, true)).toBe(false);
    expect(traffic.budget).toBe(COMET_BUDGET);
  });

  it("a sample finds its line by host and port, however the entry is spelled, and an allowed host with no line moves nothing", () => {
    const entries = ["Files.Example.org:443", "web.example:80", "api.example.:8443", `${"long-label.".repeat(8)}example`, "[2001:db8::1]:8443", "2001:db8::1:8443", "[2001:DB8:0:0::2]:8443", "[::ffff:192.0.2.7]:8443"];
    const spelled = {
      ...body(),
      paths: [...body().paths, ...entries.map((entry) => ({ entry, kind: "host" as const }))],
      exits: [...body().exits!, ...entries.map((path) => ({ path, route: "direct" as const, gate: "direct", hairpin: false }))],
    };
    const t0 = Date.now();
    const on = (host: string, port: number, from = buildRunModel(spelled)) => {
      const frame = beat([]);
      frame.runs[0].samples = [{ id: `${host}:${port}`, class: "allowed", host, port }];
      return applyFrame(from, frame, t0).scene;
    };
    const first = on("api.github.com", 443);
    expect(first.live!.sampled).toContain("path:api.github.com");
    expect(on("files.example.org", 443, first).live!.sampled).toEqual(["exit:Files.Example.org:443", "path:Files.Example.org:443"]);
    expect(on("web.example", 80, first).live!.sampled).toEqual(["exit:web.example:80", "path:web.example:80"]);
    expect(on("api.example", 8443, first).live!.sampled).toEqual(["exit:api.example.:8443", "path:api.example.:8443"]);
    expect(on("api.example", 443, first).live!.sampled).toEqual([]);
    expect(on(entries[3], 443, first).live!.sampled).toHaveLength(2);
    expect(on("new.example", 443, first).live!.sampled).toEqual([]);
    // Port 8443 of one address, and another address that ends in 8443, on the default port.
    expect(on("2001:db8::1", 8443, first).live!.sampled).toEqual(["exit:[2001:db8::1]:8443", "path:[2001:db8::1]:8443"]);
    expect(on("2001:db8::1:8443", 443, first).live!.sampled).toEqual(["exit:2001:db8::1:8443", "path:2001:db8::1:8443"]);
    expect(on("2001:db8::2", 8443, first).live!.sampled).toHaveLength(2);
    expect(on("192.0.2.7", 8443, first).live!.sampled).toHaveLength(2);
  });

  it("walls comets 5: the unit view has no danger or warning mesh, in the traffic or the paths", () => {
    const scene = unitScene();
    expect(sceneLayout(scene).lines.length).toBeGreaterThan(0);
    const traffic = createTraffic();
    const t0 = Date.now();
    traffic.update(scene, t0, true);
    traffic.update(scene, t0 + 1000, false);
    const tones: unknown[] = [];
    for (const g of [traffic.group, buildPaths(scene, materialFor)]) g.traverse((o) => tones.push(o.userData.tone));
    expect(tones.filter((t) => t === "danger" || t === "warning")).toEqual([]);
    // The unit view's beacons are cyan beams.
    const beacons = buildPaths(scene, materialFor).children.filter((o): o is InstancedMesh => o instanceof InstancedMesh);
    expect(beacons.map((b) => b.name)).toEqual(["beacons:cyan"]);
    expect(beacons[0].geometry).toBeInstanceOf(CylinderGeometry);
    const read = new Matrix4();
    const pos = new Vector3();
    const scale = new Vector3();
    beacons[0].getMatrixAt(0, read);
    read.decompose(pos, new Quaternion(), scale);
    expect([pos.y, scale.x, scale.y, scale.z].map((v) => +v.toFixed(4))).toEqual([1.7, 0.08, 3.4, 0.08]);
  });

  it("walls comets 6: every sin( rate in the two files is at most 6.2832 rad/s", () => {
    for (const f of COMET_SRC) for (const r of sinRates(readFileSync(f, "utf8"))) expect(r, f).toBeLessThanOrEqual(6.2832);
    // The check sees a rate, and refuses a form it cannot read.
    expect(sinRates("Math.sin(2.3 * t + phase)")).toEqual([2.3]);
    expect(sinRates("Math.sin(7 * t)")[0]).toBeGreaterThan(6.2832);
    expect(sinRates("Math.sin(now * 0.002)")).toEqual([Infinity]);
  });

  it("walls comets 7: the traffic layer has exactly ARROW_DRAWS arrows meshes, as the paths grow too", () => {
    const traffic = createTraffic();
    expect(arrowsOf(traffic.group)).toHaveLength(ARROW_DRAWS);
    const old = traffic.arrows();
    const oldDispose = vi.spyOn(old, "dispose");
    const many = livePaths(200);
    traffic.update(many, Date.now(), false);
    expect(arrowsOf(traffic.group)).toHaveLength(ARROW_DRAWS);
    expect(traffic.arrows().count).toBe(sceneLayout(many).lines.length);
    expect(traffic.arrows().count).toBeGreaterThan(64);
    expect(arrowsOf(traffic.group)[0]).toBe(traffic.arrows());
    // The arrows mesh that 200 paths outgrew was disposed once; the current one is, once, with the layer.
    expect(oldDispose).toHaveBeenCalledTimes(1);
    expect(traffic.arrows()).not.toBe(old);
    const currentDispose = vi.spyOn(traffic.arrows(), "dispose");
    traffic.dispose();
    expect(currentDispose).toHaveBeenCalledTimes(1);
    expect(oldDispose).toHaveBeenCalledTimes(1);
  });

  it("walls comets 8: 20 allowed a second for 3 s starts 8 + 7 a second, as a steady stream", () => {
    const traffic = createTraffic();
    const scene = applyFrame(buildRunModel(body()), beat([], 20), Date.now()).scene;
    const start = sceneLayout(scene).lines.find((l) => l.comets)!.points[0];
    const read = new Matrix4();
    const pos = new Vector3();
    const t0 = Date.now();
    const born: number[] = [];
    for (let ms = 0; ms <= 3000; ms += 1000 / 60) {
      traffic.update(scene, t0 + ms, true);
      // A comet's head is at the path's start only on the frame it starts (the matrices are float32).
      for (const mesh of comets(traffic.group)) {
        expect(mesh.count).toBeLessThanOrEqual(COMET_CAPACITY);
        for (let i = 0; i < mesh.count; i++) {
          mesh.getMatrixAt(i, read);
          if (pos.setFromMatrixPosition(read).distanceTo(start) < 1e-4) born.push(ms);
        }
      }
    }
    // The 8 of the opening budget and 7 a second after it.
    expect(Math.abs(born.length - (8 + 7 * 3))).toBeLessThanOrEqual(1);
    for (const from of [1000, 2000]) {
      const n = born.filter((ms) => ms >= from && ms < from + 1000).length;
      expect(n, `${from} ms`).toBeGreaterThanOrEqual(6);
      expect(n, `${from} ms`).toBeLessThanOrEqual(8);
    }
  });

  it("walls comets 9: one arrow stands on every drawn line, fans and a path-less exit included", () => {
    const fixture: RunWalls = {
      ...body(),
      paths: [
        { entry: "api.github.com", kind: "host" },
        { entry: "*.cdn.example", kind: "wildcard" },
      ],
      exits: [
        { path: "api.github.com", route: "direct", gate: "direct", hairpin: false },
        { path: "found.example", route: "direct", gate: "direct", hairpin: false },
      ],
    };
    const scene = buildRunModel(fixture);
    const lines = sceneLayout(scene).lines;
    expect(lines.some((l) => l.cls === "fan")).toBe(true);
    expect(lines.length).toBeGreaterThan(scene.paths.length);
    const traffic = createTraffic();
    traffic.update(scene, Date.now(), false);
    expect(traffic.arrows().count).toBe(lines.length);
  });
});
