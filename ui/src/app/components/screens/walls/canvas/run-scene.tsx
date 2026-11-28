/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene in 3D, loaded as its own lazy chunk by the walls screen's slot. It mounts the scene builders' groups,
// draws them with one priority-1 frame callback (so the canvas never renders by itself) and records that frame's draw
// calls on the wrapper as `data-walls-calls`. Labels are DOM elements over the canvas, moved each frame through refs.
// It draws the model and decides nothing: every tone, label and node comes from the RunScene.
import { Canvas, useFrame, useThree } from "@react-three/fiber";
import CameraControls from "camera-controls";
import * as React from "react";
import {
  Box3,
  type Group,
  type Intersection,
  Line,
  Matrix4,
  Mesh,
  type Object3D,
  Quaternion,
  Raycaster,
  Sphere,
  Spherical,
  Vector2,
  Vector3,
  Vector4,
} from "three";
import { WALLS_VIEW as C } from "../../../wardyn/copy/walls-view";
import type { RunScene } from "../walls-model";
import type { ImpactQueue } from "../walls-store";
import { buildBadge } from "./badge";
import { buildExitDoor } from "./exit-door";
import { buildHolds, updateHolds } from "./holds";
import { createImpactLayer, MAX_IMPACT_LABELS } from "./impacts";
import { buildInnerNodes } from "./inner-nodes";
import { materialFor } from "./materials";
import { applyFold, buildOrgGates } from "./org-gates";
import { buildPaths } from "./paths";
import { useComposer } from "./post";
import { buildRooms } from "./rooms";
import { buildStruck } from "./struck";
import { createTraffic } from "./traffic";
import { buildWallStrata } from "./wall-strata";

CameraControls.install({ THREE: { Vector2, Vector3, Vector4, Quaternion, Matrix4, Spherical, Box3, Sphere, Raycaster } });

export interface RunSceneCanvasProps {
  scene: RunScene;
  quality: "high" | "low";
  reducedMotion: boolean;
  /** The run stream is open. */
  live: boolean;
  /** The corporate proxy cluster is folded. */
  folded: boolean;
  /** Goes up by one each time the viewer asks for the home pose. */
  homeSignal: number;
  selectedId: string | null;
  /** The impacts waiting to be drawn, read by the impact layer. */
  impactsRef: React.RefObject<ImpactQueue>;
  onPick(id: string): void;
}

// The home pose: position, then target.
const HOME = { at: [0, 7, 11] as const, to: [0, 0.6, 3] as const };
const MAX_LABELS = 40;
const CLICK_SLOP_PX = 4;

interface SceneLabel {
  text: string;
  idn: boolean;
  nodeId?: string;
  object: Object3D;
}

function buildGroups(scene: RunScene): Group[] {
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

function labelsOf(groups: Group[]): SceneLabel[] {
  const out: SceneLabel[] = [];
  for (const g of groups) {
    g.traverse((o) => {
      if (out.length < MAX_LABELS && typeof o.userData.label === "string") {
        out.push({ text: o.userData.label, idn: o.userData.labelIdn === true, nodeId: o.userData.labelNodeId, object: o });
      }
    });
  }
  return out;
}

function disposeGeometries(groups: Group[]) {
  for (const g of groups) g.traverse((o) => (o instanceof Mesh || o instanceof Line) && o.geometry.dispose());
}

/** The model node a raycast hit belongs to: a LineSegments' segment (two vertices each) or an InstancedMesh's
 *  instance by its id list, else the nearest `userData.nodeId` on the object or its parents. */
export function nodeIdOf(hit: Intersection): string | null {
  const segments = hit.object.userData.segmentNodeIds as string[] | undefined;
  if (segments && hit.index !== undefined) return segments[Math.floor(hit.index / 2)] ?? null;
  const instances = hit.object.userData.instanceNodeIds as string[] | undefined;
  if (instances && hit.instanceId !== undefined) return instances[hit.instanceId] ?? null;
  for (let o: Object3D | null = hit.object; o; o = o.parent) if (typeof o.userData.nodeId === "string") return o.userData.nodeId;
  return null;
}

/** Whether an object and every parent are visible: a folded cluster's hidden proxies are neither drawn nor picked. */
function shown(o: Object3D): boolean {
  for (let p: Object3D | null = o; p; p = p.parent) if (!p.visible) return false;
  return true;
}

export default function RunSceneCanvas({ scene, quality, reducedMotion, live, folded, homeSignal, selectedId, impactsRef, onPick }: RunSceneCanvasProps) {
  const wrapRef = React.useRef<HTMLDivElement>(null);
  const labelEls = React.useRef<(HTMLSpanElement | null)[]>([]);
  const groups = React.useMemo(() => buildGroups(scene), [scene]);
  React.useEffect(() => () => disposeGeometries(groups), [groups]);
  const labels = React.useMemo(() => labelsOf(groups), [groups]);
  const always = live && !reducedMotion;
  const impactEls = React.useRef<(HTMLSpanElement | null)[]>([]);
  React.useLayoutEffect(() => {
    for (const g of groups) applyFold(g, folded);
  }, [groups, folded]);

  return (
    <div ref={wrapRef} className="relative h-[60vh] min-h-80 w-full overflow-hidden">
      <Canvas
        frameloop={always ? "always" : "demand"}
        dpr={[1, 1.5]}
        flat
        camera={{ fov: 45, near: 0.1, far: 200, position: [...HOME.at] }}
        onCreated={({ gl }) => {
          gl.info.autoReset = false;
        }}
      >
        {groups.map((g) => (
          <primitive key={g.uuid} object={g} />
        ))}
        <Controls homeSignal={homeSignal} reducedMotion={reducedMotion} />
        <Picker groups={groups} onPick={onPick} />
        <Labels labels={labels} elsRef={labelEls} />
        <Motion scene={scene} groups={groups} animate={always} impactsRef={impactsRef} elsRef={impactEls} />
        <Draw quality={quality} wrapRef={wrapRef} />
        <Redraw scene={scene} quality={quality} folded={folded} selectedId={selectedId} always={always} />
      </Canvas>
      <div data-walls-labels className="pointer-events-none absolute inset-0">
        {labels.map((l, i) => (
          <span
            key={`${i}:${l.nodeId ?? ""}:${l.text}`}
            ref={(el) => {
              labelEls.current[i] = el;
            }}
            title={l.idn ? C.IDN_NOTE : undefined}
            style={{ visibility: "hidden" }}
            className={`absolute left-0 top-0 whitespace-nowrap text-meta ${l.idn ? "italic " : ""}${
              l.nodeId && l.nodeId === selectedId ? "font-semibold text-foreground" : "text-muted-foreground"
            }`}
          >
            {l.text}
          </span>
        ))}
        {Array.from({ length: MAX_IMPACT_LABELS }, (_, i) => (
          <span
            key={`impact:${i}`}
            ref={(el) => {
              impactEls.current[i] = el;
            }}
            style={{ visibility: "hidden" }}
            className="absolute left-0 top-0 whitespace-nowrap text-meta text-muted-foreground"
          />
        ))}
      </div>
    </div>
  );
}

// A demand canvas draws only when asked: every change to what it shows asks once.
function Redraw(props: { scene: RunScene; quality: string; folded: boolean; selectedId: string | null; always: boolean }) {
  const invalidate = useThree((s) => s.invalidate);
  const { scene, quality, folded, selectedId, always } = props;
  React.useEffect(() => {
    invalidate();
  }, [invalidate, scene, quality, folded, selectedId, always]);
  return null;
}

// The one render: the composer at High, the scene straight to the screen at Low. The renderer's counters are reset
// here, not per render call, so a frame's draw calls are the sum over every pass.
function Draw({ quality, wrapRef }: { quality: "high" | "low"; wrapRef: React.RefObject<HTMLDivElement | null> }) {
  const gl = useThree((s) => s.gl);
  const scene = useThree((s) => s.scene);
  const camera = useThree((s) => s.camera);
  const size = useThree((s) => s.size);
  const dpr = useThree((s) => s.viewport.dpr);
  const invalidate = useThree((s) => s.invalidate);
  const composer = useComposer(gl, scene, camera, quality, invalidate);
  const calls = React.useRef({ first: true, at: 0, max: 0 });

  React.useEffect(() => {
    composer.current?.setPixelRatio(dpr);
    composer.current?.setSize(size.width, size.height);
    invalidate();
  }, [composer, quality, dpr, size, invalidate]);

  useFrame((state) => {
    state.gl.info.reset();
    if (composer.current) composer.current.render();
    else state.gl.render(state.scene, state.camera);
    const c = calls.current;
    c.max = Math.max(c.max, state.gl.info.render.calls);
    const now = performance.now();
    if (c.first || now - c.at >= 1000) {
      wrapRef.current?.setAttribute("data-walls-calls", String(c.max));
      c.first = false;
      c.at = now;
      c.max = 0;
    }
  }, 1);
  return null;
}

// The orbit rig. Its pointer input wakes a demand canvas; H (homeSignal) flies back to the home pose.
function Controls({ homeSignal, reducedMotion }: { homeSignal: number; reducedMotion: boolean }) {
  const camera = useThree((s) => s.camera);
  const el = useThree((s) => s.gl.domElement);
  const invalidate = useThree((s) => s.invalidate);
  const controls = React.useRef<CameraControls | null>(null);
  const seen = React.useRef(homeSignal);

  React.useEffect(() => {
    const c = new CameraControls(camera, el);
    void c.setLookAt(...HOME.at, ...HOME.to, false);
    const wake = () => invalidate();
    for (const t of ["controlstart", "control", "wake", "transitionstart"] as const) c.addEventListener(t, wake);
    controls.current = c;
    invalidate();
    return () => {
      c.dispose();
      controls.current = null;
    };
  }, [camera, el, invalidate]);

  React.useEffect(() => {
    if (seen.current === homeSignal) return;
    seen.current = homeSignal;
    void controls.current?.setLookAt(...HOME.at, ...HOME.to, !reducedMotion);
    invalidate();
  }, [homeSignal, reducedMotion, invalidate]);

  useFrame((_, delta) => {
    if (controls.current?.update(delta)) invalidate();
  });
  return null;
}

// Picking by raycast: a press and release in place picks the nearest drawn object that carries a model node id. A
// drag is the orbit rig's and picks nothing.
function Picker({ groups, onPick }: { groups: Group[]; onPick(id: string): void }) {
  const el = useThree((s) => s.gl.domElement);
  const camera = useThree((s) => s.camera);
  const latest = React.useRef({ groups, onPick });
  latest.current = { groups, onPick };

  React.useEffect(() => {
    const ray = new Raycaster();
    ray.params.Line = { threshold: 0.1 };
    let down: { x: number; y: number } | null = null;
    const onDown = (e: PointerEvent) => {
      down = { x: e.clientX, y: e.clientY };
    };
    const onUp = (e: PointerEvent) => {
      const from = down;
      down = null;
      if (!from || Math.hypot(e.clientX - from.x, e.clientY - from.y) > CLICK_SLOP_PX) return;
      const r = el.getBoundingClientRect();
      ray.setFromCamera(new Vector2(((e.clientX - r.left) / r.width) * 2 - 1, -((e.clientY - r.top) / r.height) * 2 + 1), camera);
      for (const hit of ray.intersectObjects(latest.current.groups, true)) {
        if (!shown(hit.object)) continue;
        const id = nodeIdOf(hit);
        if (id) {
          latest.current.onPick(id);
          return;
        }
      }
    };
    el.addEventListener("pointerdown", onDown);
    el.addEventListener("pointerup", onUp);
    return () => {
      el.removeEventListener("pointerdown", onDown);
      el.removeEventListener("pointerup", onUp);
    };
  }, [el, camera]);
  return null;
}

// Moves each label element to its anchor's projected position, through refs: no React state changes per frame.
function Labels({ labels, elsRef }: { labels: SceneLabel[]; elsRef: React.RefObject<(HTMLSpanElement | null)[]> }) {
  const v = React.useMemo(() => new Vector3(), []);
  useFrame((state) => {
    const { width, height } = state.size;
    state.camera.updateMatrixWorld();
    labels.forEach((l, i) => {
      const el = elsRef.current[i];
      if (!el) return;
      if (!shown(l.object)) {
        el.style.visibility = "hidden";
        return;
      }
      l.object.updateWorldMatrix(true, false);
      v.setFromMatrixPosition(l.object.matrixWorld).project(state.camera);
      if (v.z < -1 || v.z > 1) {
        el.style.visibility = "hidden";
        return;
      }
      el.style.visibility = "visible";
      el.style.transform = `translate(${((v.x + 1) / 2) * width}px, ${((1 - v.y) / 2) * height}px) translate(-50%, -100%)`;
    });
  });
  return null;
}

// What moves: the comets, the impact marks and the hold's pulse, in one frame callback before the render. The two
// layers live for the canvas's life, across scene rebuilds. `animate` is the frameloop rule (live and no reduced
// motion), which is also what keeps the canvas drawing every frame: when it is false each layer draws its end state
// on the frame a change asked for (a beat, a pick, a fold) and asks for no further frame. The impact labels are
// written straight to their elements.
function Motion(props: {
  scene: RunScene;
  groups: Group[];
  animate: boolean;
  impactsRef: React.RefObject<ImpactQueue>;
  elsRef: React.RefObject<(HTMLSpanElement | null)[]>;
}) {
  const traffic = React.useMemo(() => createTraffic(), []);
  // The viewport is set again on every frame, from the canvas's size.
  const impacts = React.useMemo(() => createImpactLayer({ width: 1, height: 1 }), []);
  React.useEffect(
    () => () => {
      traffic.dispose();
      impacts.dispose();
    },
    [traffic, impacts],
  );
  const latest = React.useRef(props);
  latest.current = props;
  const v = React.useMemo(() => new Vector3(), []);

  useFrame((state) => {
    const { scene, groups, animate, impactsRef, elsRef } = latest.current;
    const now = performance.now();
    const { width, height } = state.size;
    const project = (p: Vector3) => {
      v.copy(p).project(state.camera);
      return v.z < -1 || v.z > 1 ? null : { x: ((v.x + 1) / 2) * width, y: ((1 - v.y) / 2) * height };
    };
    traffic.update(scene, now, animate);
    impacts.update({ scene, queue: impactsRef.current, nowMs: now, animate, viewport: { width, height }, project });
    updateHolds(groups, now, animate);
    impacts.labels.forEach((slot, i) => {
      const el = elsRef.current[i];
      if (!el) return;
      const at = slot.shown ? project(slot.object.position) : null;
      el.style.visibility = at ? "visible" : "hidden";
      if (!at) return;
      el.textContent = slot.text;
      el.style.transform = `translate(${at.x}px, ${at.y}px) translate(-50%, -100%)`;
    });
  });
  return (
    <>
      <primitive object={traffic.group} />
      <primitive object={impacts.group} />
    </>
  );
}
