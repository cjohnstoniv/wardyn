/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The exit door in the run wall's front gap, by the run's `door`: none (a sealed run draws no door), a gate (an
// allowlist), an arch (open egress) or a closed panel (egress that cannot be said, and every unit view). Two anchors
// stay whatever the door: `door`, where impacts land, and `control-leg`, where the control leg pulses.
import { BoxGeometry, Group, Object3D, TorusGeometry } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { RunScene, Tone } from "../walls-model";
import type { materialFor } from "./materials";
import { DOOR_GAP, floorOf, labelAnchor, tonedMesh, WALL_HALF } from "./rooms";

const DOOR_H = 1.2;
const POST = 0.08;

function anchor(name: string, x: number, y: number, z: number): Object3D {
  const a = new Object3D();
  a.name = name;
  a.userData.anchor = name;
  a.position.set(x, y, z);
  return a;
}

export function buildExitDoor(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "exit-door";
  const y0 = floorOf(scene);
  const z = WALL_HALF;
  const frameTone: Tone = "foreground";
  const half = DOOR_GAP / 2;

  const posts = () => {
    for (const x of [-half, half]) {
      const p = tonedMesh(new BoxGeometry(POST, DOOR_H, POST), frameTone, mats(frameTone, "solid"));
      p.position.set(x, y0 + DOOR_H / 2, z);
      g.add(p);
    }
  };

  switch (scene.run.door) {
    case "gate": {
      posts();
      const bar = tonedMesh(new BoxGeometry(DOOR_GAP, POST, POST), frameTone, mats(frameTone, "solid"));
      bar.position.set(0, y0 + DOOR_H, z);
      g.add(bar);
      break;
    }
    case "arch": {
      posts();
      const arch = tonedMesh(new TorusGeometry(half, POST / 2, 6, 16, Math.PI), frameTone, mats(frameTone, "solid"));
      arch.position.set(0, y0 + DOOR_H, z);
      g.add(arch);
      break;
    }
    case "closed": {
      const panelTone: Tone = "muted";
      const panel = tonedMesh(new BoxGeometry(DOOR_GAP, DOOR_H, POST), panelTone, mats(panelTone, "solid"));
      panel.position.set(0, y0 + DOOR_H / 2, z);
      g.add(panel);
      break;
    }
    case "none":
      break;
  }

  g.add(anchor("door", 0, y0 + DOOR_H / 2, z), anchor("control-leg", 0, y0 + DOOR_H + 0.25, z));
  if (scene.run.door !== "none") g.add(labelAnchor(C.EXIT_DOOR, false, half + 0.3, y0 + DOOR_H, z));
  return g;
}
