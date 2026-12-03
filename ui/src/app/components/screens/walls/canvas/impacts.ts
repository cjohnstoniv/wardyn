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
// An admitted refused flash in the danger tone also throws sparks and a widening ring, each in one mesh of its own
// beside the marks; both end by shrinking to nothing, never by fading, and neither is drawn when not animated.
import { Group, InstancedMesh, Matrix4, Object3D, OctahedronGeometry, Quaternion, RingGeometry, TorusGeometry, Vector3 } from "three";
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
export const SPARK_DRAWS = 1;
export const RING_DRAWS = 1;
export const SPARKS_PER_BURST = 9;
export const SPARK_MS = 500;
export const RING_MS = 400;
/** Each burst mesh's capacity; past it the oldest instance is reused. */
export const BURST_CAPACITY = 64;
// The run view's burst size, and the sparks' fall in units per second squared.
const BURST_SIZE = 0.34;
const GRAVITY = 3;
const TAU = Math.PI * 2;
const GOLDEN = 0.618034;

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

/** One spark or one ring: where it started, and for a spark its velocity in units per second; a spark falls. */
interface Particle {
  at: Vector3;
  v: Vector3;
  fall: boolean;
  start: number;
}

/** A spark's scale at `t` of its life, and 0 at its end. */
export function sparkScale(t: number): number {
  return t >= 1 ? 0 : BURST_SIZE * (1.1 - 0.7 * t);
}

/** A ring's scale at `t` of its life, and 0 at its end. */
export function ringScale(t: number): number {
  return t >= 1 ? 0 : BURST_SIZE * (1 + 5 * t);
}

// The nine sparks fan out around the vertical, at fixed spreads so a burst draws the same way every time.
function sparkVelocity(k: number): Vector3 {
  const th = (k * TAU) / SPARKS_PER_BURST;
  const up = 0.3 + 0.9 * ((k * GOLDEN) % 1);
  const speed = BURST_SIZE * (1.4 + 2 * ((k * GOLDEN * GOLDEN) % 1));
  return new Vector3(Math.cos(th), up, Math.sin(th)).multiplyScalar(speed);
}
const SPARK_V = Array.from({ length: SPARKS_PER_BURST }, (_, k) => sparkVelocity(k));
const STILL = new Vector3();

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
  let sparks: Particle[] = [];
  let rings: Particle[] = [];
  const m = new Matrix4();
  const q = new Quaternion();
  const s = new Vector3();
  const p = new Vector3();
  const sparkGeometry = new OctahedronGeometry(0.5, 0);
  const ringGeometry = new RingGeometry(0.4, 0.5, 24);
  let bursts: { sparks: InstancedMesh; ring: InstancedMesh } | null = null;

  // Made on the first danger refused flash, so a view with none (the unit view) has no danger mesh.
  const burstMeshes = () => {
    if (!bursts) {
      const make = (geo: OctahedronGeometry | RingGeometry, kind: "sparks" | "ring") => {
        const mesh = new InstancedMesh(geo, mats("danger", "glow"), BURST_CAPACITY);
        mesh.name = `impacts:${kind}`;
        mesh.count = 0;
        mesh.frustumCulled = false;
        mesh.userData.tone = "danger";
        mesh.userData.kind = kind;
        group.add(mesh);
        return mesh;
      };
      bursts = { sparks: make(sparkGeometry, "sparks"), ring: make(ringGeometry, "ring") };
    }
  };

  // Keeps the newest BURST_CAPACITY live particles and writes them, scaled by `scale` at their age.
  const drawParticles = (mesh: InstancedMesh, list: Particle[], lifeMs: number, scale: (t: number) => number, nowMs: number): Particle[] => {
    const live = list.filter((k) => nowMs - k.start <= lifeMs).slice(-BURST_CAPACITY);
    mesh.count = 0;
    for (const k of live) {
      const sec = (nowMs - k.start) / 1000;
      p.copy(k.at).addScaledVector(k.v, sec);
      if (k.fall) p.y -= GRAVITY * sec * sec;
      const r = scale((nowMs - k.start) / lifeMs);
      mesh.setMatrixAt(mesh.count++, m.compose(p, q, s.set(r, r, r)));
    }
    mesh.instanceMatrix.needsUpdate = true;
    return live;
  };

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
        const at = impactAnchor(layout, flash.impact);
        marks.push({ flash, at, start: nowMs });
        if (flash.impact.class !== "refused" || flash.impact.tone !== "danger") continue;
        burstMeshes();
        if (!animate) continue;
        for (const v of SPARK_V) sparks.push({ at, v, fall: true, start: nowMs });
        rings.push({ at, v: STILL, fall: false, start: nowMs });
      }
      marks = marks.filter((k) => nowMs - k.start < MARK_MS);

      // The bursts: none at all when not animated, since no frame would come to end them.
      if (!animate) {
        sparks = [];
        rings = [];
      }
      if (bursts) {
        sparks = drawParticles(bursts.sparks, sparks, SPARK_MS, sparkScale, nowMs);
        rings = drawParticles(bursts.ring, rings, RING_MS, ringScale, nowMs);
      }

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

      const moving = sparks.length > 0 || rings.length > 0;
      return animate && (moving || marks.some((k) => k.flash.impact.class === "held" || (k.flash.impact.class === "refused" && nowMs - k.start < BURST_MS)));
    },
    dispose() {
      // Each mesh's own instance buffers, then the geometry they share. The materials are materialFor's.
      for (const mesh of meshes.values()) mesh.dispose();
      if (bursts) {
        bursts.sparks.dispose();
        bursts.ring.dispose();
      }
      geometry.dispose();
      sparkGeometry.dispose();
      ringGeometry.dispose();
    },
  };
}
