/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view frame-time page: each segment mounts the run scene at one tier, feeds it a seeded frame every second,
// measures rAF deltas, draw calls and triangles after a warm-up, then POSTs the evaluated table to the loopback server
// that served the page. The picker after the POST re-mounts a segment for a look, unmeasured.
import * as React from "react";
import RunSceneCanvas from "../app/components/screens/walls/canvas/run-scene";
import { scaleFrame, scaleIds, scaleRunWalls, scaleTopology } from "../app/components/screens/walls/fixtures/scale";
import { applyFrame, buildRunModel, buildUnitRunModel, type RunScene } from "../app/components/screens/walls/walls-model";
import { createImpactQueue, type ImpactQueue } from "../app/components/screens/walls/walls-store";
import { evaluate, percentile, tierDrops, type Segment, type Timings } from "./budget";

type SegmentDef = { id: string; kind: "security" | "unit"; quality: "high" | "low"; seconds: number };

const SEGMENTS: readonly SegmentDef[] = [
  { id: "run-high", kind: "security", quality: "high", seconds: 20 },
  { id: "run-low", kind: "security", quality: "low", seconds: 20 },
  { id: "unit-high", kind: "unit", quality: "high", seconds: 20 },
];
const WARMUP_MS = 2000;
const BEAT_MS = 1000;
const GL_TRIANGLES = 0x0004;

// The GL instrument and the loss counter live at module level so they are in place before the first mount.
let frameTriangles = 0;
let contextLost = 0;

function instrumentGL(): void {
  if (typeof WebGL2RenderingContext === "undefined") return;
  const proto = WebGL2RenderingContext.prototype;
  const drawElements = proto.drawElements;
  const drawArrays = proto.drawArrays;
  const drawElementsInstanced = proto.drawElementsInstanced;
  const drawArraysInstanced = proto.drawArraysInstanced;
  proto.drawElements = function (this: WebGL2RenderingContext, mode: GLenum, count: GLsizei, type: GLenum, offset: GLintptr) {
    if (mode === GL_TRIANGLES) frameTriangles += count / 3;
    return drawElements.call(this, mode, count, type, offset);
  };
  proto.drawArrays = function (this: WebGL2RenderingContext, mode: GLenum, first: GLint, count: GLsizei) {
    if (mode === GL_TRIANGLES) frameTriangles += count / 3;
    return drawArrays.call(this, mode, first, count);
  };
  proto.drawElementsInstanced = function (this: WebGL2RenderingContext, mode: GLenum, count: GLsizei, type: GLenum, offset: GLintptr, instances: GLsizei) {
    if (mode === GL_TRIANGLES) frameTriangles += (count / 3) * instances;
    return drawElementsInstanced.call(this, mode, count, type, offset, instances);
  };
  proto.drawArraysInstanced = function (this: WebGL2RenderingContext, mode: GLenum, first: GLint, count: GLsizei, instances: GLsizei) {
    if (mode === GL_TRIANGLES) frameTriangles += (count / 3) * instances;
    return drawArraysInstanced.call(this, mode, first, count, instances);
  };
}

function post(body: unknown): Promise<Response> {
  return fetch("/result", { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(body) });
}

instrumentGL();
window.addEventListener("webglcontextlost", () => void (contextLost += 1), true);
const GPU_IDENTITY = /renderer|vendor|gpu|angle|0x[0-9a-f]{4}/i;
const safeError = (m: string): string => (GPU_IDENTITY.test(m) ? "error (redacted)" : m);
window.addEventListener("error", (e) => void post({ schema: 1, error: safeError(String(e.message)) }).catch(() => undefined));
window.addEventListener("unhandledrejection", (e) => void post({ schema: 1, error: safeError(String(e.reason)) }).catch(() => undefined));

type Fixtures = { security: { scene: RunScene; ids: string[] }; unit: { scene: RunScene; ids: string[] } };

function buildFixtures(): Fixtures {
  const walls = scaleRunWalls();
  const { first } = scaleTopology();
  const { unitRunId, adminUnitIds } = scaleIds();
  const item = first.runs.items.find((r) => r.id === unitRunId) ?? first.runs.items[0];
  const edges = (first.edges.run_host ?? []).filter((e) => e.run_id === item.id);
  const security = buildRunModel(walls);
  const unit = buildUnitRunModel(item, first.units, edges, adminUnitIds);
  return { security: { scene: security, ids: [security.run.id] }, unit: { scene: unit, ids: [unit.run.id] } };
}

function SegmentScene({ def, fixtures, measure, onDone }: { def: SegmentDef; fixtures: Fixtures; measure: boolean; onDone?: (s: Segment) => void }) {
  const fx = fixtures[def.kind];
  const [scene, setScene] = React.useState<RunScene>(fx.scene);
  const sceneRef = React.useRef<RunScene>(fx.scene);
  const [queue] = React.useState<ImpactQueue>(createImpactQueue);
  const impactsRef = React.useRef<ImpactQueue>(queue);
  const mountAt = React.useRef(performance.now());
  const boxRef = React.useRef<HTMLDivElement>(null);
  const doneRef = React.useRef(onDone);
  doneRef.current = onDone;

  React.useEffect(() => {
    let beat = 0;
    const timer = window.setInterval(() => {
      beat += 1;
      const applied = applyFrame(sceneRef.current, scaleFrame(beat, fx.ids), performance.now());
      sceneRef.current = applied.scene;
      impactsRef.current.push(applied.impacts);
      setScene(applied.scene);
    }, BEAT_MS);
    return () => window.clearInterval(timer);
  }, [fx]);

  React.useEffect(() => {
    if (!measure) return;
    const t0 = performance.now();
    const lostAtStart = contextLost;
    const deltas: number[] = [];
    let last = t0;
    let firstFrameMs = -1;
    let callsMax = 0;
    let trianglesMax = 0;
    let lastRead = t0;
    let raf = 0;
    const readCalls = (): number | null => {
      const v = boxRef.current?.querySelector("[data-walls-calls]")?.getAttribute("data-walls-calls");
      return v === null || v === undefined ? null : Number(v);
    };
    const tick = (now: number) => {
      const warm = now - t0 >= WARMUP_MS;
      if (firstFrameMs < 0 && readCalls() !== null) firstFrameMs = now - mountAt.current;
      if (warm) {
        deltas.push(now - last);
        trianglesMax = Math.max(trianglesMax, frameTriangles);
        if (now - lastRead >= 1000) {
          lastRead = now;
          callsMax = Math.max(callsMax, readCalls() ?? 0);
        }
      }
      frameTriangles = 0;
      last = now;
      if (now - t0 >= WARMUP_MS + def.seconds * 1000) {
        const canvas = boxRef.current?.querySelector("canvas");
        doneRef.current?.({
          id: def.id,
          scene: "run",
          projection: def.kind,
          quality: def.quality,
          stop: "S4",
          seconds: def.seconds,
          frames: deltas.length,
          p50Ms: percentile(deltas, 50),
          p90Ms: percentile(deltas, 90),
          p99Ms: percentile(deltas, 99),
          tierDrops: tierDrops(deltas, def.quality),
          callsMax,
          trianglesMax,
          dpr: canvas && canvas.clientWidth > 0 ? canvas.width / canvas.clientWidth : 0,
          firstFrameMs: firstFrameMs < 0 ? Number.POSITIVE_INFINITY : firstFrameMs,
          contextLost: contextLost - lostAtStart,
        });
        return;
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [def, measure]);

  return (
    <div ref={boxRef} className="dark bg-background" style={{ width: "100vw", height: "100vh" }}>
      <RunSceneCanvas
        scene={scene}
        quality={def.quality}
        reducedMotion={false}
        live
        folded={false}
        homeSignal={0}
        selectedId={null}
        onPick={() => undefined}
        impactsRef={impactsRef}
      />
    </div>
  );
}

export function Harness() {
  const fixtures = React.useMemo(buildFixtures, []);
  const [step, setStep] = React.useState(0);
  const [look, setLook] = React.useState<string | null>(null);
  const [status, setStatus] = React.useState("running");
  const results = React.useRef<Segment[]>([]);

  const onDone = React.useCallback((s: Segment) => {
    results.current.push(s);
    setStep((n) => n + 1);
  }, []);

  React.useEffect(() => {
    if (step < SEGMENTS.length) return;
    const params = new URLSearchParams(window.location.search);
    const load1 = Number(params.get("load1launch"));
    const timings: Timings = Number.isFinite(load1) && params.has("load1launch") ? { load1Launch: load1 } : {};
    const segments = results.current;
    void post({ schema: 1, ref: params.get("ref") ?? "", segments, timings, ...evaluate(segments, timings) }).then(
      (r) => setStatus(r.ok ? "posted" : `post failed: ${r.status}`),
      (e: unknown) => setStatus(`post failed: ${String(e)}`),
    );
  }, [step]);

  const done = step >= SEGMENTS.length;
  const shown = done ? SEGMENTS.find((d) => d.id === look) : SEGMENTS[step];
  return (
    <div>
      {shown ? <SegmentScene key={`${shown.id}-${done ? "look" : "run"}`} def={shown} fixtures={fixtures} measure={!done} onDone={onDone} /> : null}
      <div style={{ position: "fixed", top: 8, left: 8, zIndex: 10, display: "flex", gap: 8, alignItems: "center", color: "#ddd", font: "12px sans-serif" }}>
        <span>{done ? status : `${SEGMENTS[step].id} (${step + 1}/${SEGMENTS.length})`}</span>
        {done ? SEGMENTS.map((d) => (
          <button key={d.id} type="button" onClick={() => setLook(d.id)}>
            {d.id}
          </button>
        )) : null}
      </div>
    </div>
  );
}
