/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The gates in the org wall: the direct gate, the corporate proxies side by side, and the folded cluster that spans
// their places; in the unit view, the one org exit. Folding shows the cluster and hides its proxies (applyFold); the
// paths end on each proxy's place either way, inside the cluster's span. Animated, G slides the proxies out of the
// cluster's middle and back (updateFold). The tween lives here, keyed by projection and run, so a rebuilt scene
// continues it rather than restarting it.
import { BoxGeometry, Group, type Object3D } from "three";
import type { RunScene, SceneNode } from "../walls-model";
import { easeInOut } from "./holds";
import type { materialFor } from "./materials";
import { sceneLayout } from "./paths";
import { labelAnchor, tonedMesh } from "./rooms";

const GATE = { w: 0.5, h: 0.9, d: 0.2 };
const ORG_EXIT_W = 1.4;
export const FOLD_MS = 400;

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
  g.userData.foldKey = `${scene.projection}:${scene.run.id}`;
  const layout = sceneLayout(scene);
  for (const n of scene.gates) {
    const at = layout.nodes.get(n.id);
    if (!at) continue;
    const mesh = gateMesh(n, n.kind === "gate_cluster" ? layout.clusterWidth : GATE.w, mats, at);
    if (n.kind === "gate_cluster") mesh.userData.fold = "cluster";
    else if (n.group) {
      mesh.userData.fold = "member";
      // Folded, a proxy sits at its cluster's middle; unfolded, at its own place.
      const mid = layout.nodes.get(n.group) ?? at;
      mesh.userData.foldFrom = [mid.x, mid.z];
      mesh.userData.foldTo = [at.x, at.z];
    }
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

interface FoldTween {
  folded: boolean;
  start: number;
  /** How far unfolded the proxies were when the tween started: 0 folded, 1 unfolded. */
  from: number;
}

// ponytail: one small entry per run seen this session, never pruned; prune by age if sessions grow long.
const folds = new Map<string, FoldTween>();

function unfoldedAt(t: FoldTween, nowMs: number): number {
  const to = t.folded ? 0 : 1;
  const u = (nowMs - t.start) / FOLD_MS;
  return u >= 1 ? to : t.from + (to - t.from) * easeInOut(u);
}

/** One frame of the fold. Animated, a change of `folded` slides the proxies over FOLD_MS; not animated, they take
 *  their end places at once. The cluster shows only when fully folded, the proxies otherwise, never both. Returns
 *  whether it wants another frame. */
export function updateFold(groups: readonly Object3D[], folded: boolean, nowMs: number, animate: boolean): boolean {
  let moving = false;
  for (const g of groups) {
    const key = g.userData.foldKey;
    if (typeof key !== "string") continue;
    let t = folds.get(key);
    // First sight: the end state, with no tween.
    if (!t) {
      t = { folded, start: nowMs, from: folded ? 0 : 1 };
      folds.set(key, t);
    } else if (t.folded !== folded) {
      t.from = unfoldedAt(t, nowMs);
      t.folded = folded;
      t.start = nowMs;
    }
    if (!animate) t.from = folded ? 0 : 1;
    const p = unfoldedAt(t, nowMs);
    g.traverse((o) => {
      if (o.userData.fold === "cluster") o.visible = p === 0;
      else if (o.userData.fold === "member") {
        o.visible = p > 0;
        const [fx, fz] = o.userData.foldFrom as [number, number];
        const [tx, tz] = o.userData.foldTo as [number, number];
        o.position.x = p === 1 ? tx : fx + (tx - fx) * p;
        o.position.z = p === 1 ? tz : fz + (tz - fz) * p;
      }
    });
    if (animate && p !== (folded ? 0 : 1)) moving = true;
  }
  return moving;
}
