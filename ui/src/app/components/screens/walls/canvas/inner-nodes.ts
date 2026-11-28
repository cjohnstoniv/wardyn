/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The inner terrace inside the org wall: one marker per inner node (a declared internal host, a redirect target, the
// control plane or the secret store), where internal paths land without reaching the outer wall.
import { Group, OctahedronGeometry } from "three";
import type { RunScene } from "../walls-model";
import type { materialFor } from "./materials";
import { sceneLayout } from "./paths";
import { labelAnchor, tonedMesh } from "./rooms";

const R = 0.22;

export function buildInnerNodes(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "inner-nodes";
  const layout = sceneLayout(scene);
  for (const n of scene.inner) {
    const at = layout.nodes.get(n.id);
    if (!at) continue;
    const tone = n.tone;
    const mesh = tonedMesh(new OctahedronGeometry(R), tone, mats(tone, "solid"));
    mesh.position.copy(at);
    mesh.userData.nodeId = n.id;
    mesh.add(labelAnchor(n.label, n.idn, 0, R + 0.2, 0, n.id));
    g.add(mesh);
  }
  return g;
}
