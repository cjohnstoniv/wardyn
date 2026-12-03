/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene's camera poses and the fly-in's easing. Pure: it returns where the camera sits and what it
// looks at, in world units, and the canvas drives a camera to them. The camera is always south of its target (the
// +z side, where the labels stand), looking north and down at the pitch each pose names.
import { CITADEL, type Rect } from "./citadel";

export type Vec3 = [number, number, number];
export type Pose = { target: Vec3; position: Vec3 };

/** How long a fly-in lasts, and how long the scene fades when motion is reduced. */
export const FLY_MS = 1200;
export const FADE_MS = 150;

/** The org wall's height, and the height of the tallest thing inside it (a live room on its floor and plate). */
export const WALL_HEIGHT = 6.4;
export const CITY_HEIGHT = 3;

const ORG_PITCH = 38;
const BUILDING_PITCH = 62;
const FIT_X = 0.92;
const FIT_Y = 0.88;
const ROOM_FOCUS_Y = 1.6;
const ROOM_UP = 9;
const ROOM_BACK = 13;
const MIN_DISTANCE = 1;
const DEFAULT_FOV = 45;

const rad = (deg: number): number => (deg * Math.PI) / 180;
const finiteOr = (v: number, d: number): number => (Number.isFinite(v) && v > 0 ? v : d);

export const ease = (t: number): number => {
  const c = Number.isFinite(t) ? Math.min(1, Math.max(0, t)) : 0;
  return c < 0.5 ? 4 * c * c * c : 1 - (-2 * c + 2) ** 3 / 2;
};

const mix = (a: Vec3, b: Vec3, e: number): Vec3 => [a[0] * (1 - e) + b[0] * e, a[1] * (1 - e) + b[1] * e, a[2] * (1 - e) + b[2] * e];

const bezier = (a: Vec3, c: Vec3, b: Vec3, e: number): Vec3 => {
  const u = 1 - e;
  return [u * u * a[0] + 2 * u * e * c[0] + e * e * b[0], u * u * a[1] + 2 * u * e * c[1] + e * e * b[1], u * u * a[2] + 2 * u * e * c[2] + e * e * b[2]];
};

/**
 * The pose `t` of the way from `from` to `to`, eased in and out; `t` is clamped to 0..1. The camera rides a quadratic
 * curve whose control point sits part of the way along the straight line, at the higher end's height times 0.78 for a
 * fly "in" (dipping under it) or 1.05 for a fly "out" (lifting over it). The target moves on the straight line.
 */
export function poseAt(from: Pose, to: Pose, t: number, dir: "in" | "out" = "in"): Pose {
  const e = ease(t);
  const ctrl = mix(from.position, to.position, dir === "in" ? 0.55 : 0.45);
  ctrl[1] = Math.max(from.position[1], to.position[1]) * (dir === "in" ? 0.78 : 1.05);
  return { target: mix(from.target, to.target, e), position: bezier(from.position, ctrl, to.position, e) };
}

// The nearest pose at the given pitch from which every corner of the box (y from 0 to `top`) lies inside `FIT_X` of
// the half-width and `FIT_Y` of the half-height. A corner's screen position scales with 1/depth, so each corner sets
// a lower bound on the distance and the largest bound is the answer.
function fit(box: Rect, top: number, pitch: number, aspect: number, fov: number): Pose {
  const cx = (box.x1 + box.x2) / 2;
  const cz = (box.z1 + box.z2) / 2;
  const s = Math.sin(rad(pitch));
  const c = Math.cos(rad(pitch));
  const half = Math.tan(rad(finiteOr(fov, DEFAULT_FOV)) / 2);
  const asp = finiteOr(aspect, 1);
  let d = MIN_DISTANCE;
  for (const x of [box.x1, box.x2]) {
    for (const z of [box.z1, box.z2]) {
      for (const y of [0, top]) {
        const wx = x - cx;
        const wz = z - cz;
        const depth = -s * y - c * wz;
        const sideways = Math.abs(wx);
        const upwards = Math.abs(c * y - s * wz);
        d = Math.max(d, sideways / (FIT_X * asp * half) - depth, upwards / (FIT_Y * half) - depth);
      }
    }
  }
  return { target: [cx, 0, cz], position: [cx, d * s, cz + d * c] };
}

/** The whole city: the wall's centre at pitch 38°. */
export function orgPose(wall: Rect, aspect: number, fov: number): Pose {
  return fit(wall, WALL_HEIGHT, ORG_PITCH, aspect, fov);
}

/** One building and its label, at pitch 62°. */
export function buildingPose(rect: Rect, aspect: number, fov: number): Pose {
  return fit({ ...rect, z2: rect.z2 + CITADEL.LABEL_D }, CITY_HEIGHT, BUILDING_PITCH, aspect, fov);
}

/** One room: 9 above and 13 south of it. */
export function roomPose(rect: Rect): Pose {
  const target: Vec3 = [(rect.x1 + rect.x2) / 2, ROOM_FOCUS_Y, (rect.z1 + rect.z2) / 2];
  return { target, position: [target[0], target[1] + ROOM_UP, target[2] + ROOM_BACK] };
}

/** Every building that holds a pool's floor: their bounding box, fitted as the wall is. */
export function poolPose(rects: Rect[], aspect: number, fov: number): Pose {
  if (rects.length === 0) return fit({ x1: 0, z1: 0, x2: 0, z2: 0 }, CITY_HEIGHT, ORG_PITCH, aspect, fov);
  const box = rects.reduce((a, r) => ({ x1: Math.min(a.x1, r.x1), z1: Math.min(a.z1, r.z1), x2: Math.max(a.x2, r.x2), z2: Math.max(a.z2, r.z2) }));
  return fit(box, CITY_HEIGHT, ORG_PITCH, aspect, fov);
}

/** Calls `onArrive` once after `ms`. The returned function cancels it. */
export function scheduleArrive(ms: number, onArrive: () => void): () => void {
  const id = setTimeout(onArrive, ms);
  return () => clearTimeout(id);
}
