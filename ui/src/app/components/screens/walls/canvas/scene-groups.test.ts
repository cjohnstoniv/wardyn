/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What a replaced scene frees while the canvas stays mounted: every InstancedMesh the old groups held, and the
// persistent comet and impact layers' meshes when they go.
import { renderHook } from "@testing-library/react";
import { type Group, InstancedMesh } from "three";
import { describe, expect, it, vi } from "vitest";
import type { RunWalls } from "../../../../lib/api/walls-view";
import { buildRunModel, type RunScene } from "../walls-model";
import { createImpactLayer } from "./impacts";
import { useSceneGroups } from "./scene-groups";
import { createTraffic } from "./traffic";

const body = (hosts: string[]): RunWalls => ({
  run: { id: "r1", unit_id: "u", state: "RUNNING", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: "2026-11-26T10:00:00Z", egress: "allowlist" },
  projection: "security",
  layers: [],
  paths: hosts.map((entry) => ({ entry, kind: "host" as const })),
  struck: [],
  exits: hosts.map((path) => ({ path, route: "direct" as const, gate: "direct", hairpin: false })),
  gates: [{ id: "direct", kind: "direct", ordinal: 0, source: "site" }],
  grants: [],
  holds: [],
  doors: [],
  counters: { allowed: 0, refused: 0, guest: 0, held: 0, fault: 0, fidelity: 0, tool_rule: 0, unclassified: 0, control: 0, config: 0, late: 0 },
});

const instanced = (groups: readonly Group[]): InstancedMesh[] => {
  const out: InstancedMesh[] = [];
  for (const g of groups) g.traverse((o) => o instanceof InstancedMesh && out.push(o));
  return out;
};

describe("freeing the run scene's instanced buffers", () => {
  it("a replaced scene frees each InstancedMesh it held, once, while the canvas stays mounted", () => {
    const a = buildRunModel(body(["a.example", "b.example"]));
    const b = buildRunModel(body(["c.example"]));
    const { result, rerender, unmount } = renderHook(({ scene }: { scene: RunScene }) => useSceneGroups(scene), { initialProps: { scene: a } });
    const first = instanced(result.current);
    expect(first.length).toBeGreaterThan(0);
    const spies = first.map((m) => vi.spyOn(m, "dispose"));
    const geometry = first.map((m) => vi.spyOn(m.geometry, "dispose"));

    rerender({ scene: b });
    for (const s of [...spies, ...geometry]) expect(s).toHaveBeenCalledTimes(1);
    const second = instanced(result.current);
    expect(second.some((m) => first.includes(m))).toBe(false);
    const later = second.map((m) => vi.spyOn(m, "dispose"));
    for (const s of later) expect(s).not.toHaveBeenCalled();

    unmount();
    for (const s of later) expect(s).toHaveBeenCalledTimes(1);
    for (const s of spies) expect(s).toHaveBeenCalledTimes(1);
  });

  it("the comet and impact layers free every mesh they made", () => {
    const traffic = createTraffic();
    const impacts = createImpactLayer({ width: 1280, height: 720 });
    const meshes = [traffic.meshFor("cyan"), impacts.meshFor("danger"), impacts.meshFor("warning"), impacts.meshFor("muted")];
    const spies = meshes.map((m) => vi.spyOn(m, "dispose"));
    traffic.dispose();
    impacts.dispose();
    for (const s of spies) expect(s).toHaveBeenCalledTimes(1);
  });
});
