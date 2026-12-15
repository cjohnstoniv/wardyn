/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's HUD: the breadcrumb (the root, the run's machine and pool from the org model, the run), the run state, the switches, the banners, the keys strip, the counters panel and the
// inspector, and the keys. Every control is a native button or radio group inside the screen's dark subtree; nothing is portalled.
// The run state reads as muted text, and banners as info or muted: red and amber are refused and held traffic only.

import * as React from "react";
import { Link, useNavigate } from "react-router-dom";
import { WALLS_CITADEL as WC } from "../../wardyn/copy/walls-citadel";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { runStateLabel } from "../../wardyn/primitives";
import { shortRunId } from "../../wardyn/run-ref";
import { HelpDialog, KBD, KEYS } from "./help";
import { GlassPanel, TONE_TEXT, drawnNodes } from "./legend";
import type { OrgModel } from "./org-model";
import { Scrub, beatRows } from "./scrub";
import { plinthLabels, type RunScene, type SceneNode } from "./walls-model";
import { type RunBeat, useWallsOrg, type WallsPrefs, type WallsQuality } from "./walls-store";
import { INNER_KIND } from "./walls-table";

const QUALITIES: readonly { q: WallsQuality; label: string }[] = [
  { q: "ultra", label: P.qualityUltra },
  { q: "high", label: C.QUALITY_HIGH },
  { q: "low", label: C.QUALITY_LOW },
  { q: "2d", label: C.QUALITY_2D },
];

const SWITCH = "rounded border border-border px-2 py-0.5 text-meta text-foreground aria-pressed:bg-accent aria-checked:bg-accent";

const editable = (t: EventTarget | null): boolean =>
  t instanceof HTMLElement && (t.isContentEditable || t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT");

/** Whether a key press belongs to something else: a field, a held modifier, a handler that took it, or an open dialog. */
const keyIgnored = (e: KeyboardEvent): boolean =>
  e.defaultPrevented ||
  e.altKey ||
  e.ctrlKey ||
  e.metaKey ||
  editable(e.target) ||
  (e.target instanceof Element && e.target.closest('[role="dialog"], dialog[open]') !== null) ||
  document.querySelector("dialog[open]") !== null;

interface Crumb {
  label: string;
  idn: boolean;
  /** The router state the org stop opens at. */
  state: { buildingKey: string } | { poolKey: string };
}

/** The run's machine, then its pool: its building and floor in the org model the viewer reads. A model of another
 *  projection, or one that does not hold the run, gives no crumbs; a floor with no pool gives no pool crumb. */
function runCrumbs(model: OrgModel | null, scene: RunScene): Crumb[] {
  if (!model || model.projection !== scene.projection || !Object.prototype.hasOwnProperty.call(model.runIndex, scene.run.id)) return [];
  const at = model.runIndex[scene.run.id];
  const b = model.buildings.find((x) => x.key === at.building);
  if (!b) return [];
  const out: Crumb[] = [{ label: b.label, idn: b.idn, state: { buildingKey: b.key } }];
  const f = b.floors.find((x) => x.folded?.nodeId === at.nodeId || x.rooms.some((r) => r.nodeId === at.nodeId));
  if (f && f.poolId !== null) out.push({ label: f.label, idn: f.idn, state: { poolKey: f.key } });
  return out;
}

export interface HudBarProps {
  scene: RunScene;
  prefs: WallsPrefs;
  listView: boolean;
  setListView(on: boolean): void;
}

/** The bar over the scene: where the run is, its state, the switches and the banners. */
export function HudBar({ scene, prefs, listView, setListView }: HudBarProps) {
  const [helpOpen, setHelpOpen] = React.useState(false);
  const opener = React.useRef<HTMLElement | null>(null);
  const helpButton = React.useRef<HTMLButtonElement>(null);
  const latest = React.useRef({ prefs, listView, setListView, helpOpen });
  latest.current = { prefs, listView, setListView, helpOpen };
  // The org model's topology is read on mount, on the org stop's shared key (for a unit admin, the key the run's own
  // read uses too); a re-render reads the cache and asks for nothing. Its labels are already made safe.
  const { model } = useWallsOrg();
  const crumbs = React.useMemo(() => runCrumbs(model, scene), [model, scene]);
  const openHelp = React.useCallback(() => {
    opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setHelpOpen(true);
  }, []);
  const closeHelp = React.useCallback(() => {
    setHelpOpen(false);
    const back = opener.current && opener.current !== document.body && opener.current.isConnected ? opener.current : helpButton.current;
    back?.focus();
  }, []);
  // ?, L and M: the keys this bar owns, because it holds the prefs, the List switch and the help dialog.
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (latest.current.helpOpen || keyIgnored(e)) return;
      const { prefs: p, listView: l, setListView: set } = latest.current;
      if (e.key === "?") openHelp();
      else if (e.key === "l" || e.key === "L") set(!l);
      else if (e.key === "m" || e.key === "M") p.setReducedMotion(!p.reducedMotion);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [openHelp]);
  const shape = [C.SHAPE[scene.run.shape], ...plinthLabels(scene.run.plinth)].join(" · ");
  const banners: string[] = [];
  if (scene.partial) banners.push(C.PARTIAL);
  if (scene.fidelity > 0) banners.push(C.DECISIONS_NOT_RECORDED(scene.fidelity));
  if (!scene.baseCurrent) banners.push(C.COUNTS_STALE);
  return (
    <header className="space-y-2 border-b border-border px-4 py-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <nav aria-label={WC.CRUMB_NAV} className="text-body">
          <Link to="/admin/walls" className="text-muted-foreground underline-offset-2 hover:underline">
            {C.BREADCRUMB_ROOT}
          </Link>
          {crumbs.map((c) => (
            <React.Fragment key={"buildingKey" in c.state ? `b:${c.state.buildingKey}` : `p:${c.state.poolKey}`}>
              <span aria-hidden className="px-1 text-muted-foreground">
                ›
              </span>
              <Link
                to="/admin/walls"
                state={c.state}
                title={c.idn ? C.IDN_NOTE : undefined}
                className={`text-muted-foreground underline-offset-2 hover:underline${c.idn ? " italic" : ""}`}
              >
                {c.label}
              </Link>
            </React.Fragment>
          ))}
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
        <GlassPanel as="div" className="ml-auto flex flex-wrap items-center gap-2 px-2 py-1">
          <button type="button" aria-pressed={prefs.reducedMotion} className={SWITCH} onClick={() => prefs.setReducedMotion(!prefs.reducedMotion)}>
            {C.REDUCED_MOTION}
          </button>
          <RadioGroup
            aria-label={C.QUALITY}
            value={prefs.quality}
            onValueChange={(q) => prefs.setQuality(q as WallsQuality)}
            className="flex items-center gap-1"
          >
            <span className="text-meta text-muted-foreground">{C.QUALITY}</span>
            {QUALITIES.map(({ q, label }) => (
              <RadioGroupItem key={q} variant="plain" value={q} className={SWITCH}>
                {label}
              </RadioGroupItem>
            ))}
          </RadioGroup>
          <button type="button" aria-pressed={listView} className={SWITCH} onClick={() => setListView(!listView)}>
            {C.LIST_VIEW}
          </button>
        </GlassPanel>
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
      <GlassPanel as="div" data-testid="walls-keys" className="flex flex-wrap items-center gap-x-4 gap-y-1 px-3 py-1.5 text-meta text-muted-foreground max-sm:hidden">
        {KEYS.map((k) => {
          const keys = (
            <>
              {k.keys.map((x) => (
                <kbd key={x} className={KBD}>
                  {x}
                </kbd>
              ))}{" "}
              {k.label}
            </>
          );
          return k.label === P.keysHelp ? (
            <button key={k.label} ref={helpButton} type="button" className="inline-flex items-center gap-1 hover:text-foreground" onClick={openHelp}>
              {keys}
            </button>
          ) : (
            <span key={k.label} className="inline-flex items-center gap-1">
              {keys}
            </span>
          );
        })}
      </GlassPanel>
      <HelpDialog open={helpOpen} scene={scene} onClose={closeHelp} />
    </header>
  );
}

/** The counters panel: the 15-minute base, one line per counter, and the scrub under them. A beat picked on the scrub
 *  shows its own counts until Back to live. */
export function CountersPanel({ scene }: { scene: RunScene }) {
  const [beat, setBeat] = React.useState<RunBeat | null>(null);
  const rows = beat ? beatRows(scene, beat) : scene.counters;
  return (
    <GlassPanel aria-label={C.LAST_15_MIN} className="p-3">
      <h2 className="label-eyebrow">{C.LAST_15_MIN}</h2>
      <ul className="mt-2 space-y-1 text-body">
        {rows.map((r) => (
          <li key={r.key} data-traffic={r.key} className={`flex flex-wrap justify-between gap-x-2 ${TONE_TEXT[r.tone]}`}>
            <span>{r.label}</span>
            <span>{r.value}</span>
            {r.sub && <span className="w-full text-meta text-muted-foreground">{r.sub}</span>}
          </li>
        ))}
      </ul>
      <Scrub scene={scene} picked={beat} onPick={setBeat} />
    </GlassPanel>
  );
}

/** The inspector: the picked node's label, its detail lines, and where its data came from. */
export function Inspector({ node, linkRef }: { node: SceneNode | null; linkRef?: React.Ref<HTMLAnchorElement> }) {
  return (
    <GlassPanel aria-label={C.INSPECTOR} data-testid="walls-inspector" className="p-3">
      <h2 className="label-eyebrow">{C.INSPECTOR}</h2>
      {node ? (
        <div className="mt-2 space-y-1 text-body">
          <p className={node.idn ? "italic text-foreground" : "text-foreground"} title={node.idn ? C.IDN_NOTE : undefined}>
            {node.label}
            {node.count !== undefined && <span className="ml-2 text-muted-foreground">{node.count}</span>}
          </p>
          {[...(node.detail ?? []).map((d, i) => (node.kind === "inner" && i === 0 ? C.INNER_LINE(INNER_KIND[d] ?? d) : d)), ...(node.tags ?? [])].map((d, i) => (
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
    </GlassPanel>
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

/** The run's keys. Tab and Shift+Tab step the inspector through the drawn nodes in model order while the scene has
 *  focus, and past either end let focus move on, so the scene never traps it. H goes home, G folds or unfolds the
 *  proxy cluster, ] and [ step the inspector through the strata in model order and wrap, Enter moves focus from the scene to the selected node's Approvals link, and Esc goes back to the list. */
export function useHudKeys({ scene, folded, selectedId, setSelectedId, toggleFold, home, sceneRef, linkRef }: HudKeys) {
  const navigate = useNavigate();
  const latest = React.useRef({ scene, folded, selectedId });
  latest.current = { scene, folded, selectedId };
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (keyIgnored(e)) return;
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
      else if (e.key === "]" || e.key === "[") {
        const strata = latest.current.scene.strata;
        if (strata.length === 0) return;
        const at = strata.findIndex((n) => n.id === latest.current.selectedId);
        const step = e.key === "]" ? 1 : -1;
        const next = at < 0 ? (step > 0 ? 0 : strata.length - 1) : (at + step + strata.length) % strata.length;
        setSelectedId(strata[next].id);
      }
      else if (e.key === "Escape") void navigate("/admin/walls");
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [navigate, setSelectedId, toggleFold, home, sceneRef, linkRef]);
}
