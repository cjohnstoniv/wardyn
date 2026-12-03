/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation scene in 3D, loaded as its own lazy chunk by the walls screen's slot. It mounts the ground, building
// and road groups and the atmosphere (lights, fog and sky; the city has its own ground), draws them with one priority-1 frame callback (so the canvas never renders by itself) and records
// that frame's draw calls on the wrapper as `data-walls-calls`. Labels are DOM elements over the canvas, moved each
// frame through refs. It draws the model and decides nothing: every node, label and tone comes from the OrgModel, and
// the pick, the stop and the fly-in are the screen's.
import { Canvas, useFrame, useThree } from "@react-three/fiber";
import CameraControls from "camera-controls";
import * as React from "react";
import {
  Box3,
  type Group,
  InstancedMesh,
  type Intersection,
  Matrix4,
  Mesh,
  type Object3D,
  PerspectiveCamera,
  Quaternion,
  Raycaster,
  Sphere,
  Spherical,
  Vector2,
  Vector3,
  Vector4,
} from "three";
import { WALLS_CITADEL as C } from "../../../wardyn/copy/walls-citadel";
import { WALLS_VIEW as V } from "../../../wardyn/copy/walls-view";
import { KEEP_NODE_ID, type OrgBeat, type OrgModel, poolSpan } from "../org-model";
import { applyHighlight, buildBuildings, FLOOR_H, MARK_LIFE_MS, PLATE_H, ROOM_LIVE_H, setMarks } from "./buildings";
import { mountAtmosphere } from "./atmosphere";
import { buildGround } from "./citadel-ground";
import { createCallSampler } from "./draw-calls";
import { buildingPose, FADE_MS, FLY_MS, orgPose, type Pose, poolPose, poseAt, roomPose, scheduleArrive, type Vec3 } from "./layout/flyin";
import type { CitadelLayout, Rect } from "./layout/citadel";
import { setWallsMotion } from "./materials";
import { sizeComposer, useComposer } from "./post";
import { ULTRA } from "./quality";
import { buildRoads, dotsMesh, placeDots } from "./roads";

CameraControls.install({ THREE: { Vector2, Vector3, Vector4, Quaternion, Matrix4, Spherical, Box3, Sphere, Raycaster } });

export interface CitadelCanvasProps {
  model: OrgModel;
  layout: CitadelLayout;
  quality: "ultra" | "high" | "low";
  reducedMotion: boolean;
  /** The org stream is open. */
  live: boolean;
  /** Each building's live traffic in the last beat, written by the stream. */
  liveRef: React.RefObject<OrgBeat["live"]>;
  /** The marks the stream made; the canvas takes out a mark that is MARK_LIFE_MS old. */
  marksRef: React.RefObject<OrgBeat["marks"]>;
  /** The canvas sets this to its invalidate, so a beat that adds a mark starts a frame. */
  onBeatRef: React.RefObject<(() => void) | null>;
  stop: "org" | "building";
  buildingKey: string | null;
  poolKey: string | null;
  selectedId: string | null;
  /** Goes up by one each time the viewer asks for the current stop's pose. */
  homeSignal: number;
  /** The run to fly in to. */
  flyTo: string | null;
  onPick(id: string): void;
  onHover(id: string | null): void;
  /** Called once when the fly-in (or, under reduced motion, its crossfade) has run. */
  onArrive(runId: string): void;
}

const MAX_LABELS = 40;
const CLICK_SLOP_PX = 4;
const FLOOR_TOP = PLATE_H + FLOOR_H;
const LABEL_Y = 0.3;
const ROOM_LABEL_Y = FLOOR_TOP + ROOM_LIVE_H + 0.3;
const DEFAULT_FOV = 45;

// ---- the built groups

interface World {
  ground: Group;
  buildings: Group;
  roads: Group;
}

// Frees what the groups own: each InstancedMesh's instance buffers, and every geometry. Materials are shared by every
// caller (materialFor) and are never freed here.
function disposeWorld(w: World): void {
  for (const g of [w.ground, w.buildings, w.roads]) {
    g.traverse((o) => {
      if (o instanceof InstancedMesh) o.dispose();
      if (o instanceof Mesh) o.geometry.dispose();
    });
  }
}

function useWorld(model: OrgModel, layout: CitadelLayout): World {
  const world = React.useMemo<World>(() => ({ ground: buildGround(model, layout), buildings: buildBuildings(model, layout), roads: buildRoads(model, layout) }), [model, layout]);
  React.useEffect(() => () => disposeWorld(world), [world]);
  return world;
}

/** The model node a raycast hit belongs to: an instance by its id list, a road's quad by its face, else the nearest
 *  `userData.nodeId` on the object or its parents. */
function pickId(hit: Intersection): string | null {
  const instances = hit.object.userData.instanceNodeIds as string[] | undefined;
  if (instances && hit.instanceId !== undefined) return instances[hit.instanceId] ?? null;
  const quads = hit.object.userData.quadNodeIds as string[] | undefined;
  if (quads && hit.faceIndex !== undefined && hit.faceIndex !== null) return quads[Math.floor(hit.faceIndex / 2)] ?? null;
  for (let o: Object3D | null = hit.object; o; o = o.parent) if (typeof o.userData.nodeId === "string") return o.userData.nodeId;
  return null;
}

// ---- where the camera stands

interface PoseInput {
  model: OrgModel;
  layout: CitadelLayout;
  stop: "org" | "building";
  buildingKey: string | null;
  poolKey: string | null;
}

// How deep a stop sits: the city 0, a building 1, a pool 2. Esc climbs one level at a time.
function stopDepth(p: PoseInput): number {
  if (p.poolKey) return 2;
  return p.stop === "building" && p.buildingKey ? 1 : 0;
}

// The pose the stop asks for: the whole city, one building, or the buildings that hold the pool while one is set.
function desiredPose(p: PoseInput, aspect: number, fov: number): Pose {
  if (p.poolKey) {
    const keys = new Set(poolSpan(p.model, p.poolKey).buildings);
    const rects = p.layout.buildings.filter((b) => keys.has(b.key)).map((b) => b.rect);
    if (rects.length > 0) return poolPose(rects, aspect, fov);
  }
  const at = p.stop === "building" && p.buildingKey ? p.layout.buildings.find((b) => b.key === p.buildingKey) : undefined;
  return at ? buildingPose(at.rect, aspect, fov) : orgPose(p.layout.wall, aspect, fov);
}

// A run's cell: its room, or the chip of the floor it is folded into.
function roomRect(model: OrgModel, layout: CitadelLayout, runId: string): Rect | null {
  if (!Object.prototype.hasOwnProperty.call(model.runIndex, runId)) return null;
  const id = model.runIndex[runId].nodeId;
  for (const b of layout.buildings) {
    for (const f of b.floors) {
      const room = f.rooms.find((r) => r.id === id);
      if (room) return room.rect;
      if (f.chip && id === `chip:${b.key}/${f.key}`) return f.chip;
    }
  }
  return null;
}

const toVec = (v: Vector3): Vec3 => [v.x, v.y, v.z];

// ---- labels

interface SceneLabel {
  text: string;
  idn: boolean;
  nodeId: string;
  at: Vector3;
}

// At most MAX_LABELS, in the order they matter. At the org stop: the gates, the keep, then buildings by room count,
// largest first. At the Building stop: that building's floors and rooms come first.
function labelsFor(model: OrgModel, layout: CitadelLayout, stop: "org" | "building", buildingKey: string | null): SceneLabel[] {
  const out: SceneLabel[] = [];
  const seen = new Set<string>();
  const push = (text: string, idn: boolean, nodeId: string, x: number, y: number, z: number): void => {
    if (!text || out.length >= MAX_LABELS || seen.has(nodeId)) return;
    seen.add(nodeId);
    out.push({ text, idn, nodeId, at: new Vector3(x, y, z) });
  };
  const mid = (r: Rect): [number, number] => [(r.x1 + r.x2) / 2, (r.z1 + r.z2) / 2];
  const placed = new Map(layout.buildings.map((b) => [b.key, b]));
  const byKey = new Map(model.buildings.map((b) => [b.key, b]));
  const pushBuilding = (key: string): void => {
    const b = byKey.get(key);
    const lb = placed.get(key);
    if (!b || !lb) return;
    const [x, z] = mid(lb.label);
    push(b.label, b.idn, b.nodeId, x, LABEL_Y, z);
  };

  const here = stop === "building" && buildingKey ? byKey.get(buildingKey) : undefined;
  const lhere = here ? placed.get(here.key) : undefined;
  if (here && lhere) {
    pushBuilding(here.key);
    const floors = new Map(lhere.floors.map((f) => [f.key, f]));
    for (const f of here.floors) {
      const lf = floors.get(f.key);
      if (lf) push(f.label, f.idn, f.nodeId, (lf.rect.x1 + lf.rect.x2) / 2, FLOOR_TOP, lf.rect.z2);
    }
    for (const f of here.floors) {
      const cells = new Map((floors.get(f.key)?.rooms ?? []).map((r) => [r.id, r.rect]));
      for (const r of f.rooms) {
        const cell = cells.get(r.nodeId);
        if (cell) push(r.label, r.idn, r.nodeId, mid(cell)[0], ROOM_LABEL_Y, mid(cell)[1]);
      }
    }
  }
  const gateNode = new Map(model.gates.map((g) => [g.id, g]));
  for (const g of layout.gates) {
    if (out.length >= MAX_LABELS) break;
    const m = gateNode.get(g.id);
    if (m) push(m.label, false, m.nodeId, mid(g.label)[0], LABEL_Y, mid(g.label)[1]);
  }
  push(C.KEEP_NAME, false, KEEP_NODE_ID, mid(layout.keep.label)[0], LABEL_Y, mid(layout.keep.label)[1]);
  const size = (b: OrgModel["buildings"][number]): number => b.floors.reduce((n, f) => n + f.rooms.length + (f.folded?.count ?? 0), 0);
  for (const b of [...model.buildings].sort((a, z) => size(z) - size(a))) {
    if (out.length >= MAX_LABELS) break;
    pushBuilding(b.key);
  }
  return out;
}

const shown = (v: Vector3): boolean => v.z >= -1 && v.z <= 1;

// Moves each label element to its anchor's projected position, through refs: no React state changes per frame.
function Labels({ labels, elsRef }: { labels: SceneLabel[]; elsRef: React.RefObject<(HTMLSpanElement | null)[]> }) {
  const v = React.useMemo(() => new Vector3(), []);
  useFrame((state) => {
    const { width, height } = state.size;
    state.camera.updateMatrixWorld();
    labels.forEach((l, i) => {
      const el = elsRef.current[i];
      if (!el) return;
      v.copy(l.at).project(state.camera);
      if (!shown(v)) {
        el.style.visibility = "hidden";
        return;
      }
      el.style.visibility = "visible";
      el.style.transform = `translate(${((v.x + 1) / 2) * width}px, ${((1 - v.y) / 2) * height}px) translate(-50%, -100%)`;
    });
  });
  return null;
}

// ---- the canvas

export default function CitadelCanvas(props: CitadelCanvasProps) {
  const { model, layout, quality, reducedMotion, live, stop, buildingKey, poolKey, selectedId, homeSignal, flyTo } = props;
  const wrapRef = React.useRef<HTMLDivElement>(null);
  const labelEls = React.useRef<(HTMLSpanElement | null)[]>([]);
  const world = useWorld(model, layout);
  const labels = React.useMemo(() => labelsFor(model, layout, stop, buildingKey), [model, layout, stop, buildingKey]);
  const always = live && !reducedMotion;
  React.useEffect(() => setWallsMotion(!reducedMotion), [reducedMotion]);

  return (
    <div ref={wrapRef} className="relative h-[60vh] min-h-80 w-full overflow-hidden">
      <Canvas
        frameloop={always ? "always" : "demand"}
        dpr={[1, quality === "ultra" ? ULTRA.dprMax : 1.5]}
        flat
        camera={{ fov: DEFAULT_FOV, near: 0.1, far: 2000 }}
        onCreated={({ gl }) => {
          gl.info.autoReset = false;
        }}
      >
        <primitive object={world.ground} />
        <primitive object={world.roads} />
        <primitive object={world.buildings} />
        <Rig
          model={model}
          layout={layout}
          stop={stop}
          buildingKey={buildingKey}
          poolKey={poolKey}
          homeSignal={homeSignal}
          flyTo={flyTo}
          reducedMotion={reducedMotion}
          wrapRef={wrapRef}
          onArrive={props.onArrive}
        />
        <Picker groups={[world.ground, world.roads, world.buildings]} onPick={props.onPick} onHover={props.onHover} />
        <Labels labels={labels} elsRef={labelEls} />
        <Motion
          model={model}
          layout={layout}
          world={world}
          poolKey={poolKey}
          live={live}
          reducedMotion={reducedMotion}
          liveRef={props.liveRef}
          marksRef={props.marksRef}
          onBeatRef={props.onBeatRef}
        />
        <Draw quality={quality} layout={layout} wrapRef={wrapRef} />
        <Redraw model={model} layout={layout} quality={quality} selectedId={selectedId} always={always} />
      </Canvas>
      <div data-walls-labels className="pointer-events-none absolute inset-0">
        {labels.map((l, i) => (
          <span
            key={`${i}:${l.nodeId}`}
            ref={(el) => {
              labelEls.current[i] = el;
            }}
            title={l.idn ? V.IDN_NOTE : undefined}
            style={{ visibility: "hidden" }}
            className={`absolute left-0 top-0 whitespace-nowrap text-meta ${l.idn ? "italic " : ""}${
              l.nodeId === selectedId ? "font-semibold text-foreground" : "text-muted-foreground"
            }`}
          >
            {l.text}
          </span>
        ))}
      </div>
    </div>
  );
}

// A demand canvas draws only when asked: every change to what it shows asks once.
function Redraw(props: { model: OrgModel; layout: CitadelLayout; quality: string; selectedId: string | null; always: boolean }) {
  const invalidate = useThree((s) => s.invalidate);
  const { model, layout, quality, selectedId, always } = props;
  React.useEffect(() => {
    invalidate();
  }, [invalidate, model, layout, quality, selectedId, always]);
  return null;
}

// The one render: the composer at High and Ultra, the scene straight to the screen at Low. The renderer's counters are
// reset here, not per render call, so a frame's draw calls are the sum over every pass. The atmosphere's fog thins with
// the camera's distance to the city's centre.
function Draw({ quality, layout, wrapRef }: { quality: "ultra" | "high" | "low"; layout: CitadelLayout; wrapRef: React.RefObject<HTMLDivElement | null> }) {
  const gl = useThree((s) => s.gl);
  const scene = useThree((s) => s.scene);
  const camera = useThree((s) => s.camera);
  const size = useThree((s) => s.size);
  const dpr = useThree((s) => s.viewport.dpr);
  const invalidate = useThree((s) => s.invalidate);
  const composer = useComposer(gl, scene, camera, quality, invalidate);
  const atmo = React.useRef<ReturnType<typeof mountAtmosphere> | null>(null);
  // The org pose's target is the wall's centre, whatever the aspect and field of view.
  const [tx, ty, tz] = orgPose(layout.wall, 1, DEFAULT_FOV).target;
  const sampler = React.useMemo(
    () =>
      createCallSampler((s) => {
        wrapRef.current?.setAttribute("data-walls-calls", String(s.calls));
        wrapRef.current?.setAttribute("data-walls-calls-quality", s.quality);
      }),
    [wrapRef],
  );

  React.useEffect(() => {
    const a = mountAtmosphere(scene, { target: new Vector3(tx, ty, tz), far: camera.far, ground: false });
    atmo.current = a;
    invalidate();
    return () => {
      a.dispose();
      atmo.current = null;
    };
  }, [scene, camera, tx, ty, tz, invalidate]);

  React.useEffect(() => {
    if (composer.current) sizeComposer(composer.current, size.width, size.height, dpr);
    invalidate();
  }, [composer, quality, dpr, size, invalidate]);

  useFrame((state) => {
    atmo.current?.update(state.camera);
    state.gl.info.reset();
    // The tier is what this frame drew: the composer exists only at High and Ultra, and both report as High.
    const c = composer.current;
    if (c) c.render();
    else state.gl.render(state.scene, state.camera);
    sampler.frame(c ? "high" : "low", state.gl, state.gl.info.render.calls, performance.now());
  }, 1);
  return null;
}

// ---- the camera

interface RigProps extends PoseInput {
  homeSignal: number;
  flyTo: string | null;
  reducedMotion: boolean;
  wrapRef: React.RefObject<HTMLDivElement | null>;
  onArrive(runId: string): void;
}

// The orbit rig, in the form of the run scene's. Its pointer input wakes a demand canvas, and the frame callback asks
// for frames while the camera is still moving, so a move is drawn to its end and the canvas then rests. A new stop, a
// pool, or the home signal sends the camera to the stop's pose; a move up to a higher stop flies out on the curve over
// FLY_MS, and a fly-in tweens it to the run's room. Under reduced motion both jump.
function Rig(props: RigProps) {
  const camera = useThree((s) => s.camera);
  const el = useThree((s) => s.gl.domElement);
  const invalidate = useThree((s) => s.invalidate);
  const get = useThree((s) => s.get);
  const controls = React.useRef<CameraControls | null>(null);
  const tween = React.useRef<{ from: Pose; to: Pose; start: number; dir: "in" | "out" } | null>(null);
  const posed = React.useRef(false);
  const depth = React.useRef(0);
  const latest = React.useRef(props);
  latest.current = props;
  const { stop, buildingKey, poolKey, homeSignal, flyTo, reducedMotion, wrapRef } = props;

  React.useEffect(() => {
    const c = new CameraControls(camera, el);
    const wake = () => invalidate();
    for (const t of ["controlstart", "control", "wake", "transitionstart"] as const) c.addEventListener(t, wake);
    controls.current = c;
    posed.current = false;
    invalidate();
    return () => {
      c.dispose();
      controls.current = null;
    };
  }, [camera, el, invalidate]);

  React.useEffect(() => {
    const c = controls.current;
    if (!c || latest.current.flyTo) return;
    const { size } = get();
    const fov = camera instanceof PerspectiveCamera ? camera.fov : DEFAULT_FOV;
    const p = desiredPose(latest.current, size.width / Math.max(1, size.height), fov);
    const d = stopDepth(latest.current);
    const out = posed.current && d < depth.current && !latest.current.reducedMotion;
    depth.current = d;
    if (out) {
      // From where the camera is now, mid-move included, not where a running move would end.
      const at = new Vector3();
      const to = new Vector3();
      tween.current = { from: { position: toVec(c.getPosition(at, false)), target: toVec(c.getTarget(to, false)) }, to: p, start: performance.now(), dir: "out" };
      c.enabled = false;
    } else {
      if (tween.current?.dir === "out") {
        tween.current = null;
        c.enabled = true;
      }
      void c.setLookAt(...p.position, ...p.target, posed.current && !latest.current.reducedMotion);
    }
    posed.current = true;
    invalidate();
  }, [stop, buildingKey, poolKey, homeSignal, camera, get, invalidate]);

  React.useEffect(() => {
    if (!flyTo) return;
    const c = controls.current;
    const wrap = wrapRef.current;
    const { model, layout } = latest.current;
    const rect = roomRect(model, layout, flyTo);
    const arrive = () => latest.current.onArrive(flyTo);
    if (reducedMotion || !c || !rect) {
      // The crossfade is on the wrapper's CSS opacity: the materials are shared with the run scene and never change.
      if (wrap) {
        wrap.style.transition = `opacity ${FADE_MS}ms`;
        wrap.style.opacity = "0";
      }
      const cancel = scheduleArrive(FADE_MS, arrive);
      return () => {
        cancel();
        if (wrap) {
          wrap.style.opacity = "";
          wrap.style.transition = "";
        }
      };
    }
    const at = new Vector3();
    const to = new Vector3();
    const from: Pose = { position: toVec(c.getPosition(at)), target: toVec(c.getTarget(to)) };
    tween.current = { from, to: roomPose(rect), start: performance.now(), dir: "in" };
    c.enabled = false;
    invalidate();
    const cancel = scheduleArrive(FLY_MS, arrive);
    return () => {
      cancel();
      tween.current = null;
      c.enabled = true;
    };
  }, [flyTo, reducedMotion, wrapRef, invalidate]);

  useFrame((_, delta) => {
    const c = controls.current;
    const t = tween.current;
    if (t && c) {
      // Reduced motion turned on mid-way through a fly-out ends it at once.
      const k = t.dir === "out" && latest.current.reducedMotion ? 1 : (performance.now() - t.start) / FLY_MS;
      const p = poseAt(t.from, t.to, k, t.dir);
      void c.setLookAt(...p.position, ...p.target, false);
      if (k < 1) invalidate();
      else {
        tween.current = null;
        if (t.dir === "out") c.enabled = true;
      }
    }
    if (c?.update(delta)) invalidate();
  });
  return null;
}

// ---- picking

// A press and release in place picks the nearest drawn object that carries a model node id; a drag is the orbit rig's
// and picks nothing. Hover looks once a frame at most and tells the screen only when the node under the pointer
// changes.
function Picker({ groups, onPick, onHover }: { groups: Group[]; onPick(id: string): void; onHover(id: string | null): void }) {
  const el = useThree((s) => s.gl.domElement);
  const camera = useThree((s) => s.camera);
  const latest = React.useRef({ groups, onPick, onHover });
  latest.current = { groups, onPick, onHover };

  React.useEffect(() => {
    const ray = new Raycaster();
    const ndc = new Vector2();
    const hitAt = (e: PointerEvent): string | null => {
      const r = el.getBoundingClientRect();
      ndc.set(((e.clientX - r.left) / r.width) * 2 - 1, -((e.clientY - r.top) / r.height) * 2 + 1);
      ray.setFromCamera(ndc, camera);
      for (const hit of ray.intersectObjects(latest.current.groups, true)) {
        const id = pickId(hit);
        if (id) return id;
      }
      return null;
    };
    let down: { x: number; y: number } | null = null;
    const onDown = (e: PointerEvent) => {
      down = { x: e.clientX, y: e.clientY };
    };
    const onUp = (e: PointerEvent) => {
      const from = down;
      down = null;
      if (!from || Math.hypot(e.clientX - from.x, e.clientY - from.y) > CLICK_SLOP_PX) return;
      const id = hitAt(e);
      if (id) latest.current.onPick(id);
    };
    let hover: string | null = null;
    let pending: PointerEvent | null = null;
    let raf = 0;
    const setHover = (id: string | null) => {
      if (id === hover) return;
      hover = id;
      latest.current.onHover(id);
    };
    const onMove = (e: PointerEvent) => {
      if (e.buttons !== 0) return;
      pending = e;
      if (raf) return;
      raf = requestAnimationFrame(() => {
        raf = 0;
        const p = pending;
        pending = null;
        if (!p) return;
        const id = hitAt(p);
        setHover(id === "ground" ? null : id);
      });
    };
    const onLeave = () => {
      pending = null;
      setHover(null);
    };
    el.addEventListener("pointerdown", onDown);
    el.addEventListener("pointerup", onUp);
    el.addEventListener("pointermove", onMove);
    el.addEventListener("pointerleave", onLeave);
    return () => {
      el.removeEventListener("pointerdown", onDown);
      el.removeEventListener("pointerup", onUp);
      el.removeEventListener("pointermove", onMove);
      el.removeEventListener("pointerleave", onLeave);
      if (raf) cancelAnimationFrame(raf);
    };
  }, [el, camera]);
  return null;
}

// ---- what moves

interface MotionProps {
  model: OrgModel;
  layout: CitadelLayout;
  world: World;
  poolKey: string | null;
  live: boolean;
  reducedMotion: boolean;
  liveRef: React.RefObject<OrgBeat["live"]>;
  marksRef: React.RefObject<OrgBeat["marks"]>;
  onBeatRef: React.RefObject<(() => void) | null>;
}

// The marks, the dots and the pool highlight, written into the built meshes before the render. A mark stands on its
// node for MARK_LIFE_MS and never blinks; each frame takes the expired ones out of `marksRef` itself, and a canvas that
// holds a mark keeps asking for frames, so it draws the last mark's end and then rests. Dots run only while the stream
// is open and motion is not reduced.
function Motion(props: MotionProps) {
  const invalidate = useThree((s) => s.invalidate);
  const { model, world, poolKey, onBeatRef } = props;
  const latest = React.useRef(props);
  latest.current = props;
  const drawn = React.useRef<{ marks: OrgBeat["marks"] | null; world: World | null }>({ marks: null, world: null });

  // A beat that adds a mark starts a frame.
  React.useEffect(() => {
    onBeatRef.current = invalidate;
    invalidate();
    return () => {
      onBeatRef.current = null;
    };
  }, [onBeatRef, invalidate]);

  React.useEffect(() => {
    applyHighlight(world.buildings, model, poolKey);
    invalidate();
  }, [world, model, poolKey, invalidate]);

  useFrame(() => {
    const { layout, world: w, model: m, live, reducedMotion, liveRef, marksRef } = latest.current;
    const now = Date.now();
    let marks = marksRef.current;
    if (marks.some((x) => now - x.at >= MARK_LIFE_MS)) {
      marks = marks.filter((x) => now - x.at < MARK_LIFE_MS);
      marksRef.current = marks;
    }
    if (drawn.current.marks !== marks || drawn.current.world !== w) {
      setMarks(w.buildings, marks, layout, now);
      drawn.current = { marks, world: w };
    }
    const dots = dotsMesh(w.roads);
    if (live && !reducedMotion) placeDots(dots, layout, m, liveRef.current, performance.now());
    else if (dots.count > 0) placeDots(dots, layout, m, null, 0);
    if (marks.length > 0) invalidate();
  });
  return null;
}
