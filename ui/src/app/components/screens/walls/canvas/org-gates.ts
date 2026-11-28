/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The gates in the org wall: the direct gate, the corporate proxies side by side, and the folded cluster that spans
// their places; in the unit view, the one org exit. Folding shows the cluster and hides its proxies (applyFold); the
// paths end on each proxy's place either way, inside the cluster's span.
import { BoxGeometry, Group, type Object3D } from "three";
import type { RunScene, SceneNode } from "../walls-model";
import type { materialFor } from "./materials";
import { sceneLayout } from "./paths";
import { labelAnchor, tonedMesh } from "./rooms";

const GATE = { w: 0.5, h: 0.9, d: 0.2 };
const ORG_EXIT_W = 1.4;

function gateMesh(node: SceneNode, w: number, mats: typeof materialFor, at: { x: number; y: number; z: number }) {
  const tone = node.tone;
  const mesh = tonedMesh(new BoxGeometry(w, GATE.h, GATE.d), tone, mats(tone, "solid"));
  mesh.position.set(at.x, GATE.h / 2, at.z);
  mesh.userData.nodeId = node.id;
  // The label rides on the gate, so a hidden gate hides its label too.
  mesh.add(labelAnchor(node.label, node.idn, 0, GATE.h / 2 + 0.2, 0, node.id));
  return mesh;
}

export function buildOrgGates(scene: RunScene, mats: typeof materialFor): Group {
  const g = new Group();
  g.name = "org-gates";
  const layout = sceneLayout(scene);
  for (const n of scene.gates) {
    const at = layout.nodes.get(n.id);
    if (!at) continue;
    const mesh = gateMesh(n, n.kind === "gate_cluster" ? layout.clusterWidth : GATE.w, mats, at);
    if (n.kind === "gate_cluster") mesh.userData.fold = "cluster";
    else if (n.group) mesh.userData.fold = "member";
    g.add(mesh);
  }
  for (const n of scene.exits) {
    const at = n.kind === "org_exit" ? layout.nodes.get(n.id) : undefined;
    if (at) g.add(gateMesh(n, ORG_EXIT_W, mats, at));
  }
  applyFold(g, true);
  return g;
}

/** Shows the folded cluster or its proxies, never both. */
export function applyFold(root: Object3D, folded: boolean): void {
  root.traverse((o) => {
    if (o.userData.fold === "cluster") o.visible = folded;
    else if (o.userData.fold === "member") o.visible = !folded;
  });
}
