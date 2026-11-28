/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The strata: one pair of bands per wall layer (a unit in the unit view), either side of the exit door's corridor, in
// model order outward from the wall. A layer that locked knobs carries a padlock on its seam by the corridor. The
// "narrowed by policy" seam, when the model has one, is a line across the corridor past the last band.
import { BoxGeometry, BufferGeometry, Group, Line, Vector3 } from "three";
import type { RunScene, SceneNode, Tone } from "../walls-model";
import type { materialFor } from "./materials";
import { DOOR_GAP, labelAnchor, STRATA_START, tonedMesh } from "./rooms";

const BAND = { w: 1.6, h: 1, d: 0.08 };
const STEP = 0.45;
const LOCK = 0.18;

/** Where a stratum's bands stand along the corridor. */
export function stratumZ(index: number): number {
  return STRATA_START + index * STEP;
}

function bands(g: Group, node: SceneNode, z: number, mats: typeof materialFor) {
  const tone = node.tone;
  const x = DOOR_GAP / 2 + BAND.w / 2;
  for (const side of [-1, 1]) {
    const band = tonedMesh(new BoxGeometry(BAND.w, BAND.h, BAND.d), tone, mats(tone, "glass"));
    band.position.set(side * x, BAND.h / 2, z);
    band.userData.nodeId = node.id;
    g.add(band);
  }
  if (node.locked) {
    const lockTone: Tone = "foreground";
    const lock = tonedMesh(new BoxGeometry(LOCK, LOCK, LOCK), lockTone, mats(lockTone, "solid"));
    lock.position.set(-DOOR_GAP / 2, BAND.h / 2, z);
    lock.userData.nodeId = node.id;
    g.add(lock);
  }
  g.add(labelAnchor(node.label, node.idn, -(DOOR_GAP / 2 + BAND.w), BAND.h, z, node.id));
}

function seam(g: Group, node: SceneNode, z: number, mats: typeof materialFor) {
  const tone = node.tone;
  const x = DOOR_GAP / 2 + BAND.w;
  const line = new Line(new BufferGeometry().setFromPoints([new Vector3(-x, BAND.h, z), new Vector3(x, BAND.h, z)]), mats(tone, "line"));
  line.userData.tone = tone;
  line.userData.nodeId = node.id;
  g.add(line, labelAnchor(node.label, node.idn, x, BAND.h, z, node.id));
}

export function buildWallStrata(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "wall-strata";
  let i = 0;
  for (const node of scene.strata) if (node.kind === "stratum") bands(g, node, stratumZ(i++), mats);
  for (const node of scene.strata) if (node.kind === "seam") seam(g, node, stratumZ(i), mats);
  return g;
}
