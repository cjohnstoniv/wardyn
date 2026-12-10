/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The org stop's HUD: where you are, the stops, search, the pool picker, the switches, the banners, the counters, the
// inspector, the first-visit key and the keys. Every control is a native element inside the screen's dark subtree;
// nothing is portalled. Banners read as info or muted: red and amber are refused and held traffic only. The state that
// moves between the stops lives in `useOrgNav`, so the HUD, the search, the table and, later, the canvas pick through
// one function.

import * as React from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { lsGet, lsSet } from "../../../lib/storage";
import { runPath } from "../../wardyn/console-view";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { GlassPanel, TONE_TEXT } from "./legend";
import { describeNode, inspectNode, ORG_NODE_ID, queueNodeId, searchOrg, UNPLACED_QUEUE_ID, type OrgAction, type OrgBuilding, type OrgFloor, type OrgModel, type OrgRoom } from "./org-model";
import type { WallsLive, WallsPrefs, WallsQuality } from "./walls-store";

const KEY_SEEN = "walls-citadel-key-seen";
const SWITCH = "rounded border border-border px-2 py-0.5 text-meta text-foreground aria-pressed:bg-accent aria-checked:bg-accent";
const QUALITIES: readonly { q: WallsQuality; label: string }[] = [
  { q: "ultra", label: P.qualityUltra },
  { q: "high", label: V.QUALITY_HIGH },
  { q: "low", label: V.QUALITY_LOW },
  { q: "2d", label: V.QUALITY_2D },
];

/** Whether the org stream is worth opening: only when a canvas can draw, which is where its beats are seen. */
export function orgStreamOn(listView: boolean, quality: WallsQuality, webgl2: boolean): boolean {
  return !listView && quality !== "2d" && webgl2;
}

// ---- where a node id is

type Located =
  | { kind: "building"; b: OrgBuilding; name: string }
  | { kind: "floor"; b: OrgBuilding; f: OrgFloor; name: string }
  | { kind: "room"; b: OrgBuilding; f: OrgFloor; r: OrgRoom; name: string }
  | { kind: "chip" | "queue"; b: OrgBuilding; f: OrgFloor; name: string }
  | { kind: "other"; name: string };

function locate(model: OrgModel, id: string): Located {
  for (const b of model.buildings) {
    if (b.nodeId === id) return { kind: "building", b, name: b.label };
    for (const f of b.floors) {
      if (f.nodeId === id) return { kind: "floor", b, f, name: f.label };
      if (f.folded?.nodeId === id) return { kind: "chip", b, f, name: C.FOLDED(f.folded.count) };
      if (f.queued > 0 && queueNodeId(f) === id) return { kind: "queue", b, f, name: C.QUEUE(f.queued) };
      const r = f.rooms.find((x) => x.nodeId === id);
      if (r) return { kind: "room", b, f, r, name: r.label };
    }
  }
  return { kind: "other", name: id === UNPLACED_QUEUE_ID ? C.QUEUE_UNPLACED(model.unplacedQueue) : "" };
}

/** Each pool once, in model order: its key, its label and its first floor (building order, then floor order). */
function poolsOf(model: OrgModel): { key: string; label: string; first: { b: OrgBuilding; f: OrgFloor } }[] {
  const seen = new Map<string, { key: string; label: string; first: { b: OrgBuilding; f: OrgFloor } }>();
  for (const b of model.buildings) for (const f of b.floors) if (!seen.has(f.key)) seen.set(f.key, { key: f.key, label: f.label, first: { b, f } });
  return [...seen.values()];
}

// ---- the stop's state

export interface OrgNav {
  stop: "org" | "building";
  buildingKey: string | null;
  poolKey: string | null;
  selectedId: string | null;
  hoverId: string | null;
  listView: boolean;
  homeSignal: number;
  /** The run a canvas should fly in to; set only while a canvas is on. */
  flyTo: string | null;
  canvasOn: boolean;
  setStop(stop: "org" | "building"): void;
  setHoverId(id: string | null): void;
  setListView(on: boolean): void;
  setFlyTo(id: string | null): void;
  home(): void;
  onPick(nodeId: string): void;
  pickPool(key: string | null): void;
  fly(runId: string): void;
  /** Esc: the pool, else the Building stop, else the selection. */
  back(): void;
}

/** Where a run page's crumb asks the org stop to open: its router state's `buildingKey` or `poolKey`, when it is a
 *  non-empty string. Any other state opens the city. */
function startOf(state: unknown): { buildingKey: string | null; poolKey: string | null } {
  const s = typeof state === "object" && state !== null ? (state as Record<string, unknown>) : {};
  const key = (v: unknown): string | null => (typeof v === "string" && v !== "" ? v : null);
  return { buildingKey: key(s.buildingKey), poolKey: key(s.poolKey) };
}

export function useOrgNav(model: OrgModel | null, canvasOn: boolean): OrgNav {
  const navigate = useNavigate();
  const location = useLocation();
  // Read once, on mount: the stops below are this hook's own state from then on.
  const [start] = React.useState(() => startOf(location.state));
  const [stop, setStop] = React.useState<"org" | "building">(start.buildingKey ? "building" : "org");
  const [buildingKey, setBuildingKey] = React.useState<string | null>(start.buildingKey);
  const [poolKey, setPoolKey] = React.useState<string | null>(start.poolKey);
  const [selectedId, setSelectedId] = React.useState<string | null>(null);
  const [hoverId, setHoverId] = React.useState<string | null>(null);
  const [listView, setListView] = React.useState(false);
  const [homeSignal, setHomeSignal] = React.useState(0);
  const [flyTo, setFlyTo] = React.useState<string | null>(null);

  const onPick = React.useCallback(
    (nodeId: string) => {
      if (nodeId === "ground") {
        setPoolKey(null);
        setSelectedId(null);
        return;
      }
      setSelectedId(nodeId);
      const at = model ? locate(model, nodeId) : null;
      if (!at || at.kind === "other") return;
      setBuildingKey(at.b.key);
      if (at.kind === "building") setStop("building");
      else if (at.kind === "floor") setPoolKey(at.f.key);
    },
    [model],
  );
  const pickPool = React.useCallback(
    (key: string | null) => {
      setPoolKey(key);
      const first = key && model ? poolsOf(model).find((p) => p.key === key)?.first : undefined;
      if (!first) return;
      setSelectedId(first.f.nodeId);
      setBuildingKey(first.b.key);
    },
    [model],
  );
  const fly = React.useCallback(
    (runId: string) => {
      if (canvasOn) setFlyTo(runId);
      else void navigate(`/admin/walls/runs/${encodeURIComponent(runId)}`);
    },
    [canvasOn, navigate],
  );
  const back = React.useCallback(() => {
    if (poolKey) setPoolKey(null);
    else if (stop === "building") setStop("org");
    else setSelectedId(null);
  }, [poolKey, stop]);
  const home = React.useCallback(() => setHomeSignal((n) => n + 1), []);
  return { stop, buildingKey, poolKey, selectedId, hoverId, listView, homeSignal, flyTo, canvasOn, setStop, setHoverId, setListView, setFlyTo, home, onPick, pickPool, fly, back };
}

// ---- the keys

const editable = (t: EventTarget | null): boolean =>
  t instanceof HTMLElement && (t.isContentEditable || t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT");

// Esc, H and /. Keys other than Esc are ignored while focus is in an input.
function useCitadelKeys(nav: OrgNav, search: React.RefObject<HTMLInputElement | null>) {
  const latest = React.useRef(nav);
  latest.current = nav;
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey) return;
      if (e.key === "Escape") latest.current.back();
      else if (editable(e.target)) return;
      // H flies the camera home, so it does nothing where no canvas is drawn.
      else if (e.key === "h" || e.key === "H") {
        if (latest.current.canvasOn) latest.current.home();
      }
      else if (e.key === "/") {
        e.preventDefault();
        search.current?.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [search]);
}

// ---- the HUD

export interface CitadelHudProps {
  model: OrgModel;
  nav: OrgNav;
  /** The screen's one prefs value; the HUD never reads the hook itself. */
  prefs: WallsPrefs;
  live: WallsLive | null;
  baseCurrent: boolean;
  /** The slot: the 2D tables, the list view, or (later) the canvas. */
  children: React.ReactNode;
}

type SheetTab = "inspector" | "counters" | "key";

export function CitadelHud({ model, nav, prefs, live, baseCurrent, children }: CitadelHudProps) {
  const searchRef = React.useRef<HTMLInputElement>(null);
  const [query, setQuery] = React.useState("");
  const [keyOpen, setKeyOpen] = React.useState(() => lsGet(KEY_SEEN) !== "1");
  const [sheetOpen, setSheetOpen] = React.useState(true);
  const [tab, setTab] = React.useState<SheetTab>("inspector");
  useCitadelKeys(nav, searchRef);

  const security = model.projection === "security";
  const hits = React.useMemo(() => searchOrg(model, query), [model, query]);
  const pools = React.useMemo(() => poolsOf(model), [model]);
  const building = nav.buildingKey ? model.buildings.find((b) => b.key === nav.buildingKey) : undefined;
  const pool = nav.poolKey ? pools.find((p) => p.key === nav.poolKey) : undefined;
  const selected = nav.selectedId ? locate(model, nav.selectedId) : null;
  // The list view says its own partial and "not shown" lines, so the HUD does not say them twice.
  const banners: string[] = [];
  if (model.partial && !nav.listView) banners.push(V.PARTIAL);
  if (!baseCurrent) banners.push(V.COUNTS_STALE);
  if (live === "unavailable") banners.push(V.LIVE_UNAVAILABLE);
  else if (live === "reconnecting") banners.push(V.LIVE_RECONNECTING);
  const elsewhereRuns = model.elsewhere?.runs;
  if (!security && (typeof elsewhereRuns === "number" || elsewhereRuns === "<5") && !nav.listView) banners.push(V.NOT_SHOWN_ELSEWHERE(elsewhereRuns));
  const hover = nav.hoverId ? describeNode(model, nav.hoverId) : "";
  const hideKey = () => {
    lsSet(KEY_SEEN, "1");
    setKeyOpen(false);
  };
  const phone = (t: SheetTab) => (tab === t && sheetOpen ? "" : "max-sm:hidden");

  return (
    <>
      <header className="space-y-2 border-b border-border px-4 py-3">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <nav aria-label={C.CRUMB_NAV} className="text-body">
            <button type="button" className="text-muted-foreground underline-offset-2 hover:underline" onClick={() => nav.setStop("org")}>
              {C.CRUMB_ORG}
            </button>
            {nav.stop === "building" && building && (
              <>
                <span aria-hidden className="px-1 text-muted-foreground">
                  ›
                </span>
                <button type="button" className="text-muted-foreground underline-offset-2 hover:underline" onClick={() => nav.setStop("building")}>
                  {building.label}
                </button>
              </>
            )}
            {pool && (
              <>
                <span aria-hidden className="px-1 text-muted-foreground">
                  ›
                </span>
                <button type="button" className="text-foreground underline-offset-2 hover:underline" onClick={() => nav.pickPool(pool.key)}>
                  {pool.label}
                </button>
              </>
            )}
          </nav>
          <div role="group" aria-label={C.STOPS} className="flex items-center gap-1">
            <button type="button" aria-pressed={nav.stop === "org"} className={SWITCH} onClick={() => nav.setStop("org")}>
              {C.STOP_ORG}
            </button>
            <button type="button" aria-pressed={nav.stop === "building"} disabled={!building} className={SWITCH} onClick={() => nav.setStop("building")}>
              {C.STOP_BUILDING}
            </button>
            <button
              type="button"
              aria-pressed={false}
              disabled={selected?.kind !== "room"}
              className={SWITCH}
              onClick={() => selected?.kind === "room" && nav.fly(selected.r.runId)}
            >
              {C.STOP_RUN}
            </button>
          </div>
          <GlassPanel as="div" className="ml-auto flex flex-wrap items-center gap-2 px-2 py-1">
            <select aria-label={C.POOL_PICKER} value={nav.poolKey ?? ""} className="rounded border border-border bg-background px-2 py-0.5 text-meta text-foreground max-sm:hidden" onChange={(e) => nav.pickPool(e.target.value || null)}>
              <option value="">{C.ALL_POOLS}</option>
              {pools.map((p) => (
                <option key={p.key} value={p.key}>
                  {p.label}
                </option>
              ))}
            </select>
            <button type="button" aria-pressed={prefs.reducedMotion} className={`${SWITCH} max-sm:hidden`} onClick={() => prefs.setReducedMotion(!prefs.reducedMotion)}>
              {V.REDUCED_MOTION}
            </button>
            <RadioGroup
              aria-label={V.QUALITY}
              value={prefs.quality}
              onValueChange={(q) => prefs.setQuality(q as WallsQuality)}
              className="flex items-center gap-1"
            >
              <span className="text-meta text-muted-foreground">{V.QUALITY}</span>
              {QUALITIES.map(({ q, label }) => (
                <RadioGroupItem key={q} variant="plain" value={q} className={SWITCH}>
                  {label}
                </RadioGroupItem>
              ))}
            </RadioGroup>
            <button type="button" aria-pressed={nav.listView} className={`${SWITCH} max-sm:hidden`} onClick={() => nav.setListView(!nav.listView)}>
              {V.LIST_VIEW}
            </button>
            <button type="button" aria-pressed={keyOpen} className={`${SWITCH} max-sm:hidden`} onClick={() => setKeyOpen(true)}>
              {C.KEY_OPENER}
            </button>
          </GlassPanel>
        </div>
        <div className="flex flex-wrap items-start gap-2">
          <input
            ref={searchRef}
            type="search"
            aria-label={security ? C.SEARCH_PLACEHOLDER : C.SEARCH_PLACEHOLDER_UNIT}
            placeholder={security ? C.SEARCH_PLACEHOLDER : C.SEARCH_PLACEHOLDER_UNIT}
            value={query}
            className="min-w-0 flex-1 rounded border border-border bg-background px-2 py-1 text-body text-foreground sm:max-w-sm"
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && hits[0]) nav.onPick(hits[0]);
            }}
          />
          {hits.length > 0 && (
            <ul aria-label={security ? C.SEARCH_PLACEHOLDER : C.SEARCH_PLACEHOLDER_UNIT} className="flex flex-wrap gap-1">
              {hits.map((id) => (
                <li key={id}>
                  <button type="button" data-hit={id} className={SWITCH} onClick={() => nav.onPick(id)}>
                    {locate(model, id).name}
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
        {banners.length > 0 && (
          <div className="flex flex-wrap items-center gap-2">
            {banners.map((b) => (
              <p key={b} data-banner="" className="text-body text-info">
                {b}
              </p>
            ))}
          </div>
        )}
        <p className="text-meta text-muted-foreground">{hover || (nav.canvasOn ? C.KEYS_HINT : C.KEYS_HINT_FLAT)}</p>
      </header>
      <div className="grid gap-4 px-4 py-3 lg:grid-cols-[minmax(0,1fr)_18rem]">
        <div className="min-w-0">{children}</div>
        <aside className="min-w-0 space-y-4 max-sm:fixed max-sm:inset-x-0 max-sm:bottom-0 max-sm:z-10 max-sm:max-h-[55vh] max-sm:overflow-y-auto max-sm:border-t max-sm:border-border max-sm:bg-background max-sm:p-3">
          <div className="hidden items-center gap-1 max-sm:flex">
            <button type="button" aria-expanded={sheetOpen} aria-label={C.SHEET_GRIP} className={SWITCH} onClick={() => setSheetOpen((o) => !o)}>
              ≡
            </button>
            {(["inspector", "counters", "key"] as const).map((t) => (
              <button key={t} type="button" role="tab" aria-selected={tab === t} className={SWITCH} onClick={() => {
                  setTab(t);
                  setSheetOpen(true);
                }}>
                {t === "inspector" ? V.INSPECTOR : t === "counters" ? V.COUNTERS : C.KEY_TAB}
              </button>
            ))}
          </div>
          <div className={phone("inspector")}>
            <InspectorPanel model={model} nodeId={nav.selectedId ?? ORG_NODE_ID} nav={nav} />
          </div>
          <div className={phone("counters")}>
            <GlassPanel aria-label={V.LAST_15_MIN} className="p-3">
              <h2 className="label-eyebrow">{V.LAST_15_MIN}</h2>
              <ul className="mt-2 space-y-1 text-body">
                {model.counters.map((r) => (
                  <li key={r.key} data-traffic={r.key} className={`flex flex-wrap justify-between gap-x-2 ${TONE_TEXT[r.tone]}`}>
                    <span>{r.label}</span>
                    <span>{r.value}</span>
                    {r.sub && <span className="w-full text-meta text-muted-foreground">{r.sub}</span>}
                  </li>
                ))}
              </ul>
            </GlassPanel>
          </div>
          {keyOpen && (
            <div className={phone("key")}>
              <KeyPanel security={security} onHide={hideKey} />
            </div>
          )}
        </aside>
      </div>
    </>
  );
}

function InspectorPanel({ model, nodeId, nav }: { model: OrgModel; nodeId: string; nav: OrgNav }) {
  const info = inspectNode(model, nodeId);
  const act = (a: OrgAction, i: number): React.ReactNode => {
    if (a.kind === "fly") return <button key={i} type="button" className={SWITCH} onClick={() => nav.fly(a.runId)}>{C.FLY_IN}</button>;
    if (a.kind === "pool") return <button key={i} type="button" className={SWITCH} onClick={() => nav.pickPool(a.poolKey)}>{C.SHOW_POOL}</button>;
    const href = a.kind === "open_run" ? runPath("admin", a.runId) : a.href;
    const label = a.kind === "open_run" ? C.OPEN_RUN : a.label;
    return (
      <Link key={i} to={href} className="text-info underline-offset-2 hover:underline">
        {label}
      </Link>
    );
  };
  return (
    <GlassPanel aria-label={V.INSPECTOR} data-testid="walls-inspector" className="p-3 text-body">
      <div className="space-y-2">
        <h2 className="label-eyebrow">{V.INSPECTOR}</h2>
        <h3 className="text-meta text-muted-foreground">{C.INSPECT_WHAT}</h3>
        <p className="text-foreground">{info.what}</p>
        {info.facts.length > 0 && (
          <>
            <h3 className="text-meta text-muted-foreground">{C.INSPECT_STATE}</h3>
            <dl className="space-y-1">
              {info.facts.map((f, i) => (
                <div key={`${i}:${f.label}`} className="flex flex-wrap justify-between gap-x-2">
                  <dt className="text-muted-foreground">{f.label}</dt>
                  <dd className="text-foreground">{f.value}</dd>
                </div>
              ))}
            </dl>
          </>
        )}
        <h3 className="text-meta text-muted-foreground">{C.INSPECT_CAN}</h3>
        {info.actions.length === 0 ? <p className="text-muted-foreground">{C.NOTHING_TO_DO}</p> : <div className="flex flex-wrap items-center gap-2">{info.actions.map(act)}</div>}
      </div>
    </GlassPanel>
  );
}

function KeyPanel({ security, onHide }: { security: boolean; onHide(): void }) {
  const rows: [string, string][] = [
    [C.KEY_CITY, C.KEY_CITY_WHAT],
    [C.KEY_BUILDING, security ? C.KEY_BUILDING_WHAT : C.KEY_BUILDING_WHAT_UNIT],
    ...(security
      ? ([
          [C.KEY_TOWER, C.KEY_TOWER_WHAT],
          [C.KEY_CAMPUS, C.KEY_CAMPUS_WHAT],
          [C.KEY_HOUSE, C.KEY_HOUSE_WHAT],
          [C.KEY_UNLISTED, C.KEY_UNLISTED_WHAT],
        ] as [string, string][])
      : []),
    [C.KEY_FLOOR, C.KEY_FLOOR_WHAT],
    [C.KEY_ROOM, C.KEY_ROOM_WHAT],
  ];
  return (
    <GlassPanel aria-label={C.KEY_TITLE} data-testid="walls-key" className="p-3 text-body">
      <div className="space-y-2">
        <h2 className="label-eyebrow">{C.KEY_TITLE}</h2>
        <p className="text-muted-foreground">{C.KEY_INTRO}</p>
        <dl className="space-y-1">
          {rows.map(([k, what]) => (
            <div key={k} className="flex flex-wrap gap-x-2">
              <dt className="text-foreground">{k}</dt>
              <dd className="text-muted-foreground">{what}</dd>
            </div>
          ))}
        </dl>
        <button type="button" className={SWITCH} onClick={onHide}>
          {C.KEY_HIDE}
        </button>
      </div>
    </GlassPanel>
  );
}
