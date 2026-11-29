/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Decisions drawn where they happened: refused, held and unclassified on the exit door, a failure at its path's end.
// A refused impact bursts (at most 400 ms) and leaves a scorch for 10 s with "×N" in the label overlay; a held one
// leaves a tick that pulses at no more than 1 Hz; an unclassified one a grey mark with "?"; a failure a broken ring.
// The flash scheduler admits them under the flash limits and merges the rest into "×N", so none is lost. When the
// scene is not animated each mark draws its end state, still: the burst is transient, so a refused impact shows only
// its scorch. One InstancedMesh per tone; its instances change from frame to frame, so it is never frustum-culled.
import { Group, InstancedMesh, Matrix4, Object3D, Quaternion, TorusGeometry, Vector3 } from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { Impact, RunScene, Tone } from "../walls-model";
import type { ImpactQueue } from "../walls-store";
import { createFlashScheduler, type Flash, type FlashViewport, pulseLevel } from "./flash-scheduler";
import { materialFor } from "./materials";
import { type SceneLayout, sceneLayout } from "./paths";

export const BURST_MS = 400;
export const MARK_MS = 10_000;
export const MARKS_PER_TONE = 32;
export const MAX_IMPACT_LABELS = 8;

/** Where an impact lands: its path's end for a failure whose host is drawn, else the exit door. */
export function impactAnchor(layout: SceneLayout, impact: Impact): Vector3 {
  const end = impact.anchor === "path_end" && impact.pathId ? layout.ends.get(impact.pathId) : undefined;
  return (end ?? layout.door).clone();
}

interface Mark {
  flash: Flash;
  at: Vector3;
  start: number;
}

/** A label the overlay draws for the marks of one class at one place: "×N", or "?" for unclassified. */
export interface ImpactLabelSlot {
  object: Object3D;
  text: string;
  shown: boolean;
}

export interface ImpactUpdate {
  scene: RunScene;
  queue: ImpactQueue;
  nowMs: number;
  animate: boolean;
  viewport: FlashViewport;
  /** A world point on the screen, in CSS pixels; null when it is behind the camera. */
  project(p: Vector3): { x: number; y: number } | null;
}

export interface ImpactLayer {
  group: Group;
  labels: readonly ImpactLabelSlot[];
  /** The tone's mark mesh, made on first use. */
  meshFor(tone: Tone): InstancedMesh;
  /** Drains the queue and draws one frame. Returns whether it wants another frame: only while animated and a burst
   *  or a held tick is moving. */
  update(u: ImpactUpdate): boolean;
  dispose(): void;
}

// A mark's size: a growing burst, then the scorch; the held tick; the grey mark; the broken ring.
function scaleOf(m: Mark, nowMs: number, animate: boolean): number {
  const age = nowMs - m.start;
  switch (m.flash.impact.class) {
    case "refused":
      return animate && age < BURST_MS ? 0.2 + (0.5 * age) / BURST_MS : 0.25;
    case "held":
      return 0.3 * (animate ? 1 + 0.2 * pulseLevel(nowMs) : 1);
    case "unclassified":
      return 0.22;
    case "fault":
      return 0.3;
  }
}

// Where the overlay puts a class's label above its anchor, so the classes at the door do not overlap.
const LABEL_LIFT: Record<Impact["class"], number> = { unclassified: 0.15, refused: 0.35, held: 0.55, fault: 0.3 };

export function createImpactLayer(viewport: FlashViewport, mats: typeof materialFor = materialFor): ImpactLayer {
  const group = new Group();
  group.name = "impacts";
  // A ring with a gap: the broken ring, and the burst, scorch and tick at their own sizes.
  const geometry = new TorusGeometry(0.5, 0.06, 4, 18, Math.PI * 1.7);
  const meshes = new Map<Tone, InstancedMesh>();
  const scheduler = createFlashScheduler(viewport);
  const labels: ImpactLabelSlot[] = Array.from({ length: MAX_IMPACT_LABELS }, () => ({ object: new Object3D(), text: "", shown: false }));
  let marks: Mark[] = [];
  const m = new Matrix4();
  const q = new Quaternion();
  const s = new Vector3();

  const meshFor = (tone: Tone): InstancedMesh => {
    let mesh = meshes.get(tone);
    if (!mesh) {
      mesh = new InstancedMesh(geometry, mats(tone, "glow"), MARKS_PER_TONE);
      mesh.name = `impacts:${tone}`;
      mesh.count = 0;
      mesh.frustumCulled = false;
      mesh.userData.tone = tone;
      meshes.set(tone, mesh);
      group.add(mesh);
    }
    return mesh;
  };

  return {
    group,
    labels,
    meshFor,
    update({ scene, queue, nowMs, animate, viewport: v, project }) {
      scheduler.setViewport(v);
      const layout = sceneLayout(scene);
      for (const flash of scheduler.drain(queue, nowMs, (i) => project(impactAnchor(layout, i)))) {
        marks.push({ flash, at: impactAnchor(layout, flash.impact), start: nowMs });
      }
      marks = marks.filter((k) => nowMs - k.start < MARK_MS);

      // The newest marks of each tone, up to its mesh's capacity.
      for (const mesh of meshes.values()) mesh.count = 0;
      const byTone = new Map<Tone, Mark[]>();
      for (const k of marks) byTone.set(k.flash.impact.tone, [...(byTone.get(k.flash.impact.tone) ?? []), k]);
      for (const [tone, list] of byTone) {
        const mesh = meshFor(tone);
        for (const k of list.slice(-MARKS_PER_TONE)) {
          const r = scaleOf(k, nowMs, animate);
          mesh.setMatrixAt(mesh.count++, m.compose(k.at, q, s.set(r, r, r)));
        }
        mesh.instanceMatrix.needsUpdate = true;
      }

      // One label per class and place: the count of every live mark there, newest places first.
      const sums = new Map<string, { cls: Impact["class"]; at: Vector3; n: number; last: number }>();
      for (const k of marks) {
        const key = `${k.flash.impact.class}:${k.at.x},${k.at.y},${k.at.z}`;
        const e = sums.get(key) ?? { cls: k.flash.impact.class, at: k.at, n: 0, last: 0 };
        e.n += k.flash.count;
        e.last = Math.max(e.last, k.start);
        sums.set(key, e);
      }
      const shown = [...sums.values()].filter((e) => e.n > 1 || e.cls === "unclassified").sort((a, b) => b.last - a.last);
      labels.forEach((slot, i) => {
        const e = shown[i];
        slot.shown = !!e;
        if (!e) return;
        slot.text = e.cls === "unclassified" ? (e.n > 1 ? `${C.IMPACT_UNKNOWN} ${C.IMPACT_TIMES(e.n)}` : C.IMPACT_UNKNOWN) : C.IMPACT_TIMES(e.n);
        slot.object.position.set(e.at.x, e.at.y + LABEL_LIFT[e.cls], e.at.z);
      });

      return animate && marks.some((k) => k.flash.impact.class === "held" || (k.flash.impact.class === "refused" && nowMs - k.start < BURST_MS));
    },
    dispose() {
      // Each mesh's own instance buffers, then the geometry they share. The materials are materialFor's.
      for (const mesh of meshes.values()) mesh.dispose();
      geometry.dispose();
    },
  };
}
