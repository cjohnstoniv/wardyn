/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The badge above the run: the known and discovered host counts, drawn by the label overlay at the `badge` anchor.
// A scene with no badge (the unit view) has an empty group.
import { Group } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { RunScene } from "../walls-model";
import type { materialFor } from "./materials";
import { floorOf, labelAnchor } from "./rooms";

const ABOVE = 2.8;

// `mats` keeps the builders' one signature; the badge has no mesh yet.
export function buildBadge(scene: RunScene, _mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "badge";
  if (!scene.badge) return g;
  const a = labelAnchor(C.BADGE(scene.badge.known, scene.badge.discovered), false, 0, floorOf(scene) + ABOVE, 0);
  a.name = "badge";
  a.userData.anchor = "badge";
  g.add(a);
  return g;
}
