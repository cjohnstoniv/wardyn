/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The moving parts of the run scene, with fake timers and a 1280×720 viewport: the flash limits per screen region,
// the pulse rate, where each impact lands, and what the traffic, impact and hold updates draw when the scene is not
// animated.
import { Matrix4, Quaternion, Vector3 } from "three";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsFrame, WallsUnitCounters } from "../../../../lib/api/walls-view";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import { applyFrame, buildRunModel, type Impact, type RunScene } from "../walls-model";
import { createImpactQueue } from "../walls-store";
import { buildExitDoor } from "./exit-door";
import { createFlashScheduler, FLASHES_PER_SECOND, type Flash, PULSE_PERIOD_MS, pulseLevel } from "./flash-scheduler";
import { buildHolds, updateHolds } from "./holds";
import { createImpactLayer, impactAnchor } from "./impacts";
import { materialFor } from "./materials";
import { sceneLayout } from "./paths";
import { COMETS_MAX, cometCount, createTraffic } from "./traffic";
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

const beat = (samples: { id: string; class: string; host?: string }[], allowed = 0): WallsFrame => ({
  t: aheadByHours(-2),
  window_ms: 1000,
  runs: [{ run_id: RUN, counters: { ...counters, allowed }, hosts: [], samples }],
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

  it("traffic draws comets at the beat's density only while animated and live", () => {
    const traffic = createTraffic();
    const scene = buildRunModel(body());
    const mesh = () => traffic.group.children.reduce((n, o) => n + ((o as unknown as { count: number }).count ?? 0), 0);
    expect(traffic.update(scene, Date.now(), true)).toBe(false);
    expect(mesh()).toBe(0);
    const busy = live(scene, 10);
    expect(cometCount(busy.live)).toBe(20);
    expect(traffic.update(busy, Date.now(), true)).toBe(true);
    expect(mesh()).toBe(20);
    expect(traffic.update(busy, Date.now(), false)).toBe(false);
    expect(mesh()).toBe(0);
    expect(cometCount(live(scene, 10_000).live)).toBe(COMETS_MAX);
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
