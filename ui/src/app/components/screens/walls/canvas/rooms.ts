/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The agent room, the run wall around it by the run's shape, and the VM plinth under both. The wall's front (+z)
// leaves a gap for the exit door; the strata stand outside it. Nothing here is a model node, so nothing is pickable.
import { BoxGeometry, type BufferGeometry, Group, type Material, Mesh, Object3D } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import { plinthLabels, type RunScene, type Tone } from "../walls-model";
import type { materialFor } from "./materials";

/** Half the run wall's side, in world units. */
export const WALL_HALF = 2;
/** The door gap's width in the wall's front. */
export const DOOR_GAP = 0.9;
/** Where the first stratum stands, outside the wall and the plinth's edge. */
export const STRATA_START = WALL_HALF + 0.8;

const ROOM = { w: 2, h: 1.4, d: 2 };
// Height and thickness by shape: a fence is low and thin, a vault tall and thick.
const SHAPE = {
  fence: { h: 0.6, t: 0.05 },
  wall: { h: 1.6, t: 0.2 },
  vault: { h: 2.2, t: 0.4 },
} as const;
const PLINTH = { h: 0.3, pad: 0.4 };

/** The floor's height: a VM's plinth lifts the room, the wall and the exit door. */
export function floorOf(scene: RunScene): number {
  return scene.run.plinth ? PLINTH.h : 0;
}

/** A mesh that carries its tone, so a check reads `userData.tone` and never a material property. */
export function tonedMesh(geometry: BufferGeometry, tone: Tone, material: Material): Mesh {
  const m = new Mesh(geometry, material);
  m.userData.tone = tone;
  return m;
}

/** A point the label overlay draws a label at. `nodeId` ties the label to a model node. */
export function labelAnchor(text: string, idn: boolean, x: number, y: number, z: number, nodeId?: string): Object3D {
  const a = new Object3D();
  a.position.set(x, y, z);
  a.userData.label = text;
  a.userData.labelIdn = idn;
  if (nodeId) a.userData.labelNodeId = nodeId;
  return a;
}

export function buildRooms(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "rooms";
  const lift = floorOf(scene);

  const roomTone: Tone = "primary";
  const room = tonedMesh(new BoxGeometry(ROOM.w, ROOM.h, ROOM.d), roomTone, mats(roomTone, "slits"));
  room.position.set(0, lift + ROOM.h / 2, 0);
  g.add(room, labelAnchor(C.MAP_ROOM, false, 0, lift + ROOM.h + 0.2, 0));

  // The run wall: back, left and right panels, and the front in two halves either side of the door gap.
  const wallTone: Tone = "muted";
  const { h, t } = SHAPE[scene.run.shape];
  const side = WALL_HALF * 2 + t;
  const front = WALL_HALF - DOOR_GAP / 2;
  // Each panel: width, depth, x, z.
  const panels: [number, number, number, number][] = [
    [side, t, 0, -WALL_HALF],
    [t, side, -WALL_HALF, 0],
    [t, side, WALL_HALF, 0],
    [front, t, -(DOOR_GAP / 2 + front / 2), WALL_HALF],
    [front, t, DOOR_GAP / 2 + front / 2, WALL_HALF],
  ];
  for (const [w, d, x, z] of panels) {
    const p = tonedMesh(new BoxGeometry(w, h, d), wallTone, mats(wallTone, "glass"));
    p.position.set(x, lift + h / 2, z);
    g.add(p);
  }
  g.add(labelAnchor(C.SHAPE[scene.run.shape], false, -WALL_HALF, lift + h + 0.2, WALL_HALF));

  const words = plinthLabels(scene.run.plinth);
  if (words.length > 0) {
    const plinthTone: Tone = "border";
    const span = WALL_HALF * 2 + PLINTH.pad * 2;
    const plinth = tonedMesh(new BoxGeometry(span, PLINTH.h, span), plinthTone, mats(plinthTone, "plinth"));
    plinth.position.set(0, PLINTH.h / 2, 0);
    g.add(plinth, labelAnchor(words.join(" · "), false, WALL_HALF, PLINTH.h, WALL_HALF + PLINTH.pad));
  }
  return g;
}
