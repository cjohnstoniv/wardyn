/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What a replaced scene frees while the canvas stays mounted: every InstancedMesh the old groups held, and the
// persistent comet and impact layers' meshes when they go; and how a raycast hit maps back to its model node.
import { renderHook } from "@testing-library/react";
import { BoxGeometry, BufferGeometry, Float32BufferAttribute, type Group, InstancedMesh, LineSegments, Matrix4, Mesh, Raycaster, Vector3 } from "three";
import { describe, expect, it, vi } from "vitest";
import type { RunWalls } from "../../../../lib/api/walls-view";
import { buildRunModel, type RunScene } from "../walls-model";
import { createImpactLayer } from "./impacts";
import { materialFor } from "./materials";
import { nodeIdOf, useSceneGroups } from "./scene-groups";
import { createTraffic } from "./traffic";
import { aheadByHours } from "../../../../lib/test-clock";

const body = (hosts: string[]): RunWalls => ({
  run: { id: "r1", unit_id: "u", state: "RUNNING", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: aheadByHours(-26), egress: "allowlist" },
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

describe("mapping a raycast hit to its model node", () => {
  // A ray straight down the z axis at x, from in front of everything.
  const hitsAt = (x: number, object: Parameters<Raycaster["intersectObject"]>[0]) => {
    const ray = new Raycaster(new Vector3(x, 0, 10), new Vector3(0, 0, -1));
    ray.params.Line = { threshold: 0.1 };
    object.updateMatrixWorld(true);
    return ray.intersectObject(object, true);
  };

  it("a LineSegments hit maps by its segment: index / 2", () => {
    // Two vertical segments, at x = 0 and x = 2: the second starts at vertex 2.
    const geometry = new BufferGeometry();
    geometry.setAttribute("position", new Float32BufferAttribute([0, -1, 0, 0, 1, 0, 2, -1, 0, 2, 1, 0], 3));
    const seg = new LineSegments(geometry, materialFor("cyan", "line"));
    seg.userData.segmentNodeIds = ["path:a", "path:b"];
    const [first] = hitsAt(0, seg);
    const [second] = hitsAt(2, seg);
    expect([first.index, second.index]).toEqual([0, 2]);
    expect([nodeIdOf(first), nodeIdOf(second)]).toEqual(["path:a", "path:b"]);
  });

  it("an InstancedMesh hit maps by its instanceId", () => {
    const mesh = new InstancedMesh(new BoxGeometry(0.5, 0.5, 0.5), materialFor("cyan", "glow"), 2);
    mesh.setMatrixAt(0, new Matrix4().makeTranslation(0, 0, 0));
    mesh.setMatrixAt(1, new Matrix4().makeTranslation(3, 0, 0));
    mesh.computeBoundingSphere();
    mesh.userData.instanceNodeIds = ["path:a", "path:b"];
    const [hit] = hitsAt(3, mesh);
    expect(hit.instanceId).toBe(1);
    expect(nodeIdOf(hit)).toBe("path:b");
  });

  it("any other hit takes the nearest userData.nodeId on the object or its parents, else none", () => {
    const parent = new Mesh(new BoxGeometry(1, 1, 1), materialFor("foreground", "solid"));
    parent.userData.nodeId = "gate:direct";
    const child = new Mesh(new BoxGeometry(0.2, 0.2, 0.2), materialFor("foreground", "solid"));
    child.position.set(0, 0, 1);
    parent.add(child);
    const hits = hitsAt(0, parent);
    expect(hits[0].object).toBe(child);
    expect(nodeIdOf(hits[0])).toBe("gate:direct");
    const bare = new Mesh(new BoxGeometry(1, 1, 1), materialFor("muted", "solid"));
    expect(nodeIdOf(hitsAt(0, bare)[0])).toBeNull();
  });
});
