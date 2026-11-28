/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's built groups, one set per scene object. A new scene (each beat, each base read) builds a new set,
// and the set it replaces is freed: every geometry, and every InstancedMesh's own instance buffers. Materials are
// shared by every caller (materialFor) and are never freed here.
import * as React from "react";
import { type Group, InstancedMesh, Line, Mesh } from "three";
import type { RunScene } from "../walls-model";
import { buildBadge } from "./badge";
import { buildExitDoor } from "./exit-door";
import { buildHolds } from "./holds";
import { buildInnerNodes } from "./inner-nodes";
import { materialFor } from "./materials";
import { buildOrgGates } from "./org-gates";
import { buildPaths } from "./paths";
import { buildRooms } from "./rooms";
import { buildStruck } from "./struck";
import { buildWallStrata } from "./wall-strata";

export function buildGroups(scene: RunScene): Group[] {
  // The order sets which labels the overlay shows first: the building, then the gates and inner nodes, then the paths.
  return [
    buildRooms(scene, materialFor),
    buildExitDoor(scene, materialFor),
    buildWallStrata(scene, materialFor),
    buildBadge(scene, materialFor),
    buildOrgGates(scene, materialFor),
    buildInnerNodes(scene, materialFor),
    buildHolds(scene, materialFor),
    buildPaths(scene, materialFor),
    buildStruck(scene, materialFor),
  ];
}

/** Frees what the groups own: each InstancedMesh's instance buffers, and every geometry. */
export function disposeGroups(groups: readonly Group[]): void {
  for (const g of groups) {
    g.traverse((o) => {
      if (o instanceof InstancedMesh) o.dispose();
      if (o instanceof Mesh || o instanceof Line) o.geometry.dispose();
    });
  }
}

/** The groups for the scene; the set a new scene replaces, and the last set on unmount, is freed. */
export function useSceneGroups(scene: RunScene): Group[] {
  const groups = React.useMemo(() => buildGroups(scene), [scene]);
  React.useEffect(() => () => disposeGroups(groups), [groups]);
  return groups;
}
