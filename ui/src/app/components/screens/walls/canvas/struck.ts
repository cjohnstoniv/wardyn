/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The struck stubs: a dotted grey line from the exit door to the wall stratum that removed the entry, or to the
// "narrowed by policy" seam when its remover is not verified. All stubs of one tone are one LineSegments.
import { Group, Vector3 } from "three";
import type { RunScene, SceneNode } from "../walls-model";
import type { materialFor } from "./materials";
import { lineSegments, sceneLayout } from "./paths";
import { DOOR_GAP } from "./rooms";
import { stratumZ } from "./wall-strata";

const ROWS = 6;
const ROW_STEP = 0.12;

export function buildStruck(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "struck";
  if (!scene.struck.length) return g;
  // A band's place along the corridor, in wall-strata.ts's order: the bands first, then the seam.
  const z = new Map<string, number>();
  let i = 0;
  for (const n of scene.strata) if (n.kind === "stratum") z.set(n.id, stratumZ(i++));
  for (const n of scene.strata) if (n.kind === "seam") z.set(n.id, stratumZ(i));
  const door = sceneLayout(scene).door;

  const byTone = new Map<string, { node: SceneNode; points: Vector3[] }[]>();
  scene.struck.forEach((n, k) => {
    const at = n.to ? z.get(n.to) : undefined;
    if (at === undefined) return;
    const y = 0.15 + (k % ROWS) * ROW_STEP;
    const points = [new Vector3(-0.15, Math.min(y, door.y), door.z), new Vector3(-DOOR_GAP / 2, y, at)];
    byTone.set(n.tone, [...(byTone.get(n.tone) ?? []), { node: n, points }]);
  });
  for (const list of byTone.values()) {
    g.add(lineSegments(list.map((s) => ({ nodeId: s.node.id, points: s.points })), list[0].node.tone, "struck", mats));
  }
  return g;
}
