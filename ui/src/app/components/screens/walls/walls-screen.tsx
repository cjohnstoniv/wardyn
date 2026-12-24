/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's screen: /admin/walls (the organisation stop, with the list one click away) and
// /admin/walls/runs/:id (one run). The scene is dark in both themes, so the root carries the `dark` class and its
// subtree resolves the dark tokens. Before the data is read it shows the data states; then the slot holds the org
// stop's 2D tables or the list's Runs table, or the run's scene under its HUD: in 3D where the browser has WebGL 2
// and the quality is not 2D, else the run's 2D tables.

import * as React from "react";
import { useNavigate, useParams } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { CitadelHud, orgStreamOn, type OrgNav, useOrgNav } from "./citadel-hud";
import { CitadelTable } from "./citadel-table";
import { CountersPanel, HudBar, Inspector, useHudKeys } from "./hud";
import { Legend, sceneNodes } from "./legend";
import { Minimap } from "./minimap";
import { toLayoutInput } from "./org-model";
import { layoutCitadel } from "./canvas/layout/citadel";
import { candidateCards, listRows, type RunScene } from "./walls-model";
import { useQualityMonitor } from "./canvas/quality";
import { type ImpactQueue, RUN_LIST_CUT, useWallsList, useWallsOrg, useWallsOrgStream, useWallsPrefs, useWallsRun, useWallsScope, type WallsLive, type WallsStatus } from "./walls-store";
import { CandidateLists, RunTables, RunsTable } from "./walls-table";

// The 3D scene is its own lazy chunk: the route loads it only when the run draws in 3D.
const RunSceneCanvas = React.lazy(() => import("./canvas/run-scene"));
// The org city is its own lazy chunk too, loaded only when the org stop draws in 3D.
const CitadelCanvas = React.lazy(() => import("./canvas/citadel-scene"));

// Whether this browser gives a WebGL 2 context, asked once.
let webgl2: boolean | undefined;
function hasWebGL2(): boolean {
  if (webgl2 === undefined) {
    try {
      webgl2 = !!document.createElement("canvas").getContext("webgl2");
    } catch {
      webgl2 = false;
    }
  }
  return webgl2;
}

export function WallsScreen() {
  const { id } = useParams();
  const { scope } = useWallsScope();
  // Keyed on the run and the viewer's scope: a run's read stops for good on a not-found or an error, so another
  // run, or the same run for another scope, mounts its own read rather than inheriting that stop.
  // The org stop is keyed on the scope as well, so a scope change mounts a fresh stop, HUD and stream.
  const run = id ? <RunStop key={`${scope}\n${id}`} id={id} /> : <OrgStop key={scope} />;
  return <div className="dark min-h-full bg-background text-foreground">{run}</div>;
}

// The default stop: the org city's HUD over its canvas (or, where the browser has no WebGL 2, the quality is 2D or the
// list view is on, its 2D tables), or RUN's list under the same HUD.
function OrgStop() {
  const { model, status, stale } = useWallsOrg();
  const navigate = useNavigate();
  // The one prefs value: the HUD, the stream and the canvas read this, never the hook again.
  const prefs = useWallsPrefs();
  const webgl = hasWebGL2();
  const wanted = prefs.quality !== "2d" && webgl;
  const base = useOrgNav(model, wanted);
  const canvasOn = wanted && !base.listView;
  // The canvas is off in the list view, where a fly-in has nowhere to draw: that Fly in goes straight to the run.
  const nav: OrgNav = { ...base, canvasOn, fly: canvasOn ? base.fly : (runId) => void navigate(`/admin/walls/runs/${encodeURIComponent(runId)}`) };
  const stream = useWallsOrgStream(orgStreamOn(nav.listView, prefs.quality, webgl) && status.kind === "ready", model);
  useQualityMonitor(prefs, canvasOn && stream.live === "open" && !prefs.reducedMotion);
  const layout = React.useMemo(() => (model ? layoutCitadel(toLayoutInput(model)) : null), [model]);
  const { flyTo, setFlyTo } = base;
  React.useEffect(() => {
    if (!canvasOn && flyTo) setFlyTo(null);
  }, [canvasOn, flyTo, setFlyTo]);
  const arrive = React.useCallback(
    (runId: string) => {
      setFlyTo(null);
      void navigate(`/admin/walls/runs/${encodeURIComponent(runId)}`);
    },
    [navigate, setFlyTo],
  );
  if (status.kind !== "ready" || !model || !layout) return <States status={status} />;
  return (
    <CitadelHud model={model} nav={nav} prefs={prefs} live={stream.live} baseCurrent={stream.baseCurrent && !stale}>
      {nav.listView ? (
        <ListStop />
      ) : (
        <div data-testid="walls-slot" role={canvasOn ? "region" : undefined} aria-label={canvasOn ? C.SCENE_REGION_ORG : undefined} className="min-w-0">
          {canvasOn && (
            <React.Suspense fallback={null}>
              <CitadelCanvas
                model={model}
                layout={layout}
                quality={prefs.quality === "2d" ? "high" : prefs.quality}
                reducedMotion={prefs.reducedMotion}
                live={stream.live === "open"}
                liveRef={stream.liveRef}
                marksRef={stream.marksRef}
                onBeatRef={stream.onBeatRef}
                stop={nav.stop}
                buildingKey={nav.buildingKey}
                poolKey={nav.poolKey}
                selectedId={nav.selectedId}
                homeSignal={nav.homeSignal}
                flyTo={nav.flyTo}
                onPick={nav.onPick}
                onHover={nav.setHoverId}
                onArrive={arrive}
              />
            </React.Suspense>
          )}
          <CitadelTable model={model} selectedId={nav.selectedId} onSelect={nav.onPick} onHover={nav.setHoverId} visible={!canvasOn} />
        </div>
      )}
    </CitadelHud>
  );
}

function ListStop() {
  const { status, projection, topology } = useWallsList();
  if (status.kind !== "ready" || !topology) return <States status={status} />;
  const rows = listRows(topology, projection);
  const elsewhere = rows.some((r) => r.kind === "elsewhere") ? topology.elsewhere?.runs : undefined;
  return (
    <div className="space-y-3 px-4 py-3">
      {topology.partial && <p className="text-body text-info">{C.PARTIAL}</p>}
      <div data-testid="walls-slot" className="min-w-0">
        <RunsTable rows={rows} projection={projection} elsewhereRuns={elsewhere} />
      </div>
      <CandidateLists cards={candidateCards(topology)} />
    </div>
  );
}

function RunStop({ id }: { id: string }) {
  const { status, scene, live, impactsRef, sceneKey } = useWallsRun(id);
  if (status.kind !== "ready" || !scene) return <States status={status} />;
  // Keyed on who the scene is for: a change of viewer mounts a fresh canvas, HUD and inspector.
  return <RunView key={sceneKey} scene={scene} live={live} impactsRef={impactsRef} />;
}

function RunView({ scene, live, impactsRef }: { scene: RunScene; live: WallsLive; impactsRef: React.RefObject<ImpactQueue> }) {
  const prefs = useWallsPrefs();
  const [selectedId, setSelectedId] = React.useState<string | null>(null);
  const [folded, setFolded] = React.useState(true);
  const [homeSignal, setHomeSignal] = React.useState(0);
  const [listView, setListView] = React.useState(false);
  const sceneRef = React.useRef<HTMLDivElement>(null);
  const linkRef = React.useRef<HTMLAnchorElement>(null);
  const toggleFold = React.useCallback(() => setFolded((f) => !f), []);
  const home = React.useCallback(() => setHomeSignal((n) => n + 1), []);
  useHudKeys({ scene, folded, selectedId, setSelectedId, toggleFold, home, sceneRef, linkRef });
  const selected = selectedId ? (sceneNodes(scene).find((n) => n.id === selectedId) ?? null) : null;
  const webgl = hasWebGL2();
  const show3d = webgl && prefs.quality !== "2d" && !listView;
  useQualityMonitor(prefs, show3d && live === "open" && !prefs.reducedMotion);
  const tables = <RunTables scene={scene} selectedId={selectedId} onSelect={setSelectedId} />;

  return (
    <>
      <LiveBanner live={live} />
      <HudBar scene={scene} prefs={prefs} listView={listView} setListView={setListView} />
      <div className="grid gap-4 px-4 py-3 lg:grid-cols-[minmax(0,1fr)_18rem]">
        <div
          ref={sceneRef}
          data-testid="walls-slot"
          role="region"
          aria-label={C.SCENE_REGION}
          tabIndex={0}
          data-home={homeSignal}
          data-folded={folded}
          data-list-view={listView}
          className="min-w-0 bg-background focus-visible:outline-2 focus-visible:outline-primary"
        >
          {!webgl && <p className="pb-2 text-meta text-muted-foreground">{C.NEEDS_WEBGL2}</p>}
          {show3d ? (
            <React.Suspense fallback={tables}>
              <RunSceneCanvas
                scene={scene}
                quality={prefs.quality === "2d" ? "high" : prefs.quality}
                reducedMotion={prefs.reducedMotion}
                live={live === "open"}
                folded={folded}
                homeSignal={homeSignal}
                selectedId={selectedId}
                impactsRef={impactsRef}
                onPick={setSelectedId}
              />
            </React.Suspense>
          ) : (
            tables
          )}
        </div>
        <aside className="min-w-0 space-y-4">
          <CountersPanel scene={scene} />
          <Inspector node={selected} linkRef={linkRef} />
          <Minimap scene={scene} folded={folded} selectedId={selectedId} onSelect={setSelectedId} />
          <Legend scene={scene} />
        </aside>
      </div>
    </>
  );
}

// A route error by its reason. A snapshot that expired is read again by the store, from page 1.
function errorText(reason: string): string {
  if (reason === "walls_view_unavailable") return C.VIEW_UNAVAILABLE;
  if (reason === "walls_snapshot_gone") return C.SNAPSHOT_GONE;
  if (reason === "walls_query_invalid") return C.QUERY_INVALID;
  if (reason === RUN_LIST_CUT) return C.RUN_LIST_CUT;
  return C.READ_FAILED;
}

function States({ status }: { status: WallsStatus }) {
  if (status.kind === "notFound") return <p className="p-4 text-body text-muted-foreground">{C.NOT_FOUND}</p>;
  if (status.kind === "error") return <p className="p-4 text-body text-info">{errorText(status.reason)}</p>;
  return <p className="p-4 text-body text-muted-foreground">{C.LOADING}</p>;
}

function LiveBanner({ live }: { live: WallsLive }) {
  if (live === "unavailable") return <p className="px-4 pt-3 text-body text-muted-foreground">{C.LIVE_UNAVAILABLE}</p>;
  if (live === "reconnecting") return <p className="px-4 pt-3 text-body text-muted-foreground">{C.LIVE_RECONNECTING}</p>;
  return null;
}
