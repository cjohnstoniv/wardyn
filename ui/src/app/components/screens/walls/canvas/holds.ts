/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's pending approvals: one amber lintel standing at the exit door, labelled with the count. The wire has no
// expiry, so there is no countdown. While animated the lintel pulses at no more than 1 Hz; otherwise it stands still.
import { BoxGeometry, Group } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { RunScene } from "../walls-model";
import { pulseLevel } from "./flash-scheduler";
import type { materialFor } from "./materials";
import { doorPoint } from "./paths";
import { DOOR_GAP, labelAnchor, tonedMesh } from "./rooms";

const LINTEL = { h: 0.1, d: 0.1, above: 0.75, out: 0.25 };
const PULSE = 0.25;

export function buildHolds(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "holds";
  const door = doorPoint(scene);
  for (const n of scene.holds) {
    const tone = n.tone;
    const mesh = tonedMesh(new BoxGeometry(DOOR_GAP + 0.2, LINTEL.h, LINTEL.d), tone, mats(tone, "solid"));
    mesh.position.set(door.x, door.y + LINTEL.above, door.z + LINTEL.out);
    mesh.userData.nodeId = n.id;
    mesh.userData.pulse = true;
    mesh.add(labelAnchor(C.HOLD_MARK(n.wait ?? "", Math.max(0, (n.count ?? 1) - 1)), n.idn, 0, LINTEL.h + 0.15, 0, n.id));
    g.add(mesh);
  }
  return g;
}

/** One frame of the holds. Animated, each lintel pulses; not animated, it draws its end state, standing still.
 *  Returns whether it wants another frame. */
export function updateHolds(groups: readonly Group[], nowMs: number, animate: boolean): boolean {
  let any = false;
  const s = animate ? 1 + PULSE * pulseLevel(nowMs) : 1;
  for (const g of groups) {
    g.traverse((o) => {
      if (o.userData.pulse !== true) return;
      any = true;
      o.scale.set(s, s, s);
    });
  }
  return animate && any;
}
