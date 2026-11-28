/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's HUD: the breadcrumb, the run state, the switches, the banners, the counters panel and the inspector, and
// the keys. Every control is a native button or radio group inside the screen's dark subtree; nothing is portalled.
// The run state reads as muted text, and banners as info or muted: red and amber are refused and held traffic only.

import * as React from "react";
import { Link, useNavigate } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { runStateLabel } from "../../wardyn/primitives";
import { shortRunId } from "../../wardyn/run-ref";
import { TONE_TEXT, drawnNodes } from "./legend";
import { plinthLabels, type RunScene, type SceneNode } from "./walls-model";
import type { WallsPrefs, WallsQuality } from "./walls-store";

const QUALITIES: readonly { q: WallsQuality; label: string }[] = [
  { q: "high", label: C.QUALITY_HIGH },
  { q: "low", label: C.QUALITY_LOW },
  { q: "2d", label: C.QUALITY_2D },
];

const SWITCH = "rounded border border-border px-2 py-0.5 text-meta text-foreground aria-pressed:bg-accent aria-checked:bg-accent";

export interface HudBarProps {
  scene: RunScene;
  prefs: WallsPrefs;
  listView: boolean;
  setListView(on: boolean): void;
}

/** The bar over the scene: where the run is, its state, the switches and the banners. */
export function HudBar({ scene, prefs, listView, setListView }: HudBarProps) {
  const shape = [C.SHAPE[scene.run.shape], ...plinthLabels(scene.run.plinth)].join(" · ");
  const banners: string[] = [];
  if (scene.partial) banners.push(C.PARTIAL);
  if (scene.fidelity > 0) banners.push(C.DECISIONS_NOT_RECORDED(scene.fidelity));
  if (!scene.baseCurrent) banners.push(C.COUNTS_STALE);
  return (
    <header className="space-y-2 border-b border-border px-4 py-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <nav aria-label={C.BREADCRUMB_ROOT} className="text-body">
          <Link to="/admin/walls" className="text-muted-foreground underline-offset-2 hover:underline">
            {C.BREADCRUMB_ROOT}
          </Link>
          <span aria-hidden className="px-1 text-muted-foreground">
            ›
          </span>
          <span className="text-foreground">{shortRunId(scene.run.id)}</span>
        </nav>
        <span data-testid="walls-run-state" className="text-body text-muted-foreground">
          {runStateLabel(scene.run.state)}
        </span>
        <span className="text-body text-muted-foreground">{shape}</span>
        {scene.badge && <span className="text-meta text-muted-foreground">{C.BADGE(scene.badge.known, scene.badge.discovered)}</span>}
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <button type="button" aria-pressed={prefs.reducedMotion} className={SWITCH} onClick={() => prefs.setReducedMotion(!prefs.reducedMotion)}>
            {C.REDUCED_MOTION}
          </button>
          <div role="radiogroup" aria-label={C.QUALITY} className="flex items-center gap-1">
            <span className="text-meta text-muted-foreground">{C.QUALITY}</span>
            {QUALITIES.map(({ q, label }) => (
              <button key={q} type="button" role="radio" aria-checked={prefs.quality === q} className={SWITCH} onClick={() => prefs.setQuality(q)}>
                {label}
              </button>
            ))}
          </div>
          <button type="button" aria-pressed={listView} className={SWITCH} onClick={() => setListView(!listView)}>
            {C.LIST_VIEW}
          </button>
        </div>
      </div>
      {(banners.length > 0 || scene.moreStruck) && (
        <div className="flex flex-wrap items-center gap-2">
          {banners.map((b) => (
            <p key={b} data-banner="" className="text-body text-info">
              {b}
            </p>
          ))}
          {scene.moreStruck && (
            <span data-banner="" className="rounded border border-border px-2 py-0.5 text-meta text-muted-foreground">
              {C.MORE_STRUCK}
            </span>
          )}
        </div>
      )}
      <p className="text-meta text-muted-foreground">{C.KEYS_HINT}</p>
    </header>
  );
}

/** The counters panel: the 15-minute base, one line per counter. */
export function CountersPanel({ scene }: { scene: RunScene }) {
  return (
    <section aria-label={C.LAST_15_MIN}>
      <h2 className="label-eyebrow">{C.LAST_15_MIN}</h2>
      <ul className="mt-2 space-y-1 text-body">
        {scene.counters.map((r) => (
          <li key={r.key} data-traffic={r.key} className={`flex flex-wrap justify-between gap-x-2 ${TONE_TEXT[r.tone]}`}>
            <span>{r.label}</span>
            <span>{r.value}</span>
            {r.sub && <span className="w-full text-meta text-muted-foreground">{r.sub}</span>}
          </li>
        ))}
      </ul>
    </section>
  );
}

/** The inspector: the picked node's label, its detail lines, and where its data came from. */
export function Inspector({ node, linkRef }: { node: SceneNode | null; linkRef?: React.Ref<HTMLAnchorElement> }) {
  return (
    <section aria-label={C.INSPECTOR} data-testid="walls-inspector">
      <h2 className="label-eyebrow">{C.INSPECTOR}</h2>
      {node ? (
        <div className="mt-2 space-y-1 text-body">
          <p className={node.idn ? "italic text-foreground" : "text-foreground"} title={node.idn ? C.IDN_NOTE : undefined}>
            {node.label}
            {node.count !== undefined && <span className="ml-2 text-muted-foreground">{node.count}</span>}
          </p>
          {[...(node.detail ?? []), ...(node.tags ?? [])].map((d, i) => (
            <p key={`${i}:${d}`} className="text-muted-foreground">
              {d}
            </p>
          ))}
          {node.href && (
            <Link ref={linkRef} to={node.href} data-testid="walls-inspector-approvals" className="text-info underline-offset-2 hover:underline">
              {C.APPROVALS_LINK}
            </Link>
          )}
          <p className="text-meta text-muted-foreground">{C.SOURCE(node.source)}</p>
        </div>
      ) : (
        <p className="mt-2 text-body text-muted-foreground">{C.INSPECTOR_EMPTY}</p>
      )}
    </section>
  );
}

export interface HudKeys {
  scene: RunScene;
  folded: boolean;
  selectedId: string | null;
  setSelectedId(id: string | null): void;
  toggleFold(): void;
  home(): void;
  /** The scene element: Tab cycles the inspector only while it has focus. */
  sceneRef: React.RefObject<HTMLElement | null>;
  /** The inspector's Approvals link: Enter on a selected hold moves focus to it. */
  linkRef: React.RefObject<HTMLAnchorElement | null>;
}

const editable = (t: EventTarget | null): boolean =>
  t instanceof HTMLElement && (t.isContentEditable || t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT");

/** The run's keys. Tab and Shift+Tab step the inspector through the drawn nodes in model order while the scene has
 *  focus, and past either end let focus move on, so the scene never traps it. H goes home, G folds or unfolds the
 *  proxy cluster, Enter moves focus from the scene to the selected node's Approvals link, and Esc goes back to the list. */
export function useHudKeys({ scene, folded, selectedId, setSelectedId, toggleFold, home, sceneRef, linkRef }: HudKeys) {
  const navigate = useNavigate();
  const latest = React.useRef({ scene, folded, selectedId });
  latest.current = { scene, folded, selectedId };
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.altKey || e.ctrlKey || e.metaKey || editable(e.target)) return;
      if (e.target instanceof Element && e.target.closest('[role="dialog"]')) return;
      const { scene: s, folded: f, selectedId: sel } = latest.current;
      if (e.key === "Tab") {
        if (!sceneRef.current || document.activeElement !== sceneRef.current) return;
        const nodes = drawnNodes(s, f);
        const at = nodes.findIndex((n) => n.id === sel);
        const next = at < 0 ? (e.shiftKey ? nodes.length - 1 : 0) : at + (e.shiftKey ? -1 : 1);
        if (next < 0 || next >= nodes.length) return;
        e.preventDefault();
        setSelectedId(nodes[next].id);
        return;
      }
      if (e.key === "Enter") {
        if (!sceneRef.current || document.activeElement !== sceneRef.current || !linkRef.current) return;
        e.preventDefault();
        linkRef.current.focus();
        return;
      }
      if (e.key === "h" || e.key === "H") home();
      else if (e.key === "g" || e.key === "G") toggleFold();
      else if (e.key === "Escape") void navigate("/admin/walls");
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [navigate, setSelectedId, toggleFold, home, sceneRef, linkRef]);
}
