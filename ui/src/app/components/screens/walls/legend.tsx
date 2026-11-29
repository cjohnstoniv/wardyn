/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's legend: one row per kind and tone the scene holds, then one per traffic class its counters carry. It
// draws what the model says and decides nothing; the unit projection's scene has no gates, credentials or doors, so
// its legend has none either. Also the Tone-to-class maps the HUD and the tables share.

import * as React from "react";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import type { CounterKey, CounterRow, NodeKind, RunScene, SceneNode, Tone } from "./walls-model";

/** A tone as text. `border` is a band's colour, unreadable as text, so a band's name reads in the foreground. */
export const TONE_TEXT: Record<Tone, string> = {
  primary: "text-primary",
  cyan: "text-cyan",
  danger: "text-danger",
  warning: "text-warning",
  muted: "text-muted-foreground",
  border: "text-foreground",
  violet: "text-violet",
  info: "text-info",
  foreground: "text-foreground",
};

/** A tone as a swatch fill. */
export const TONE_FILL: Record<Tone, string> = {
  primary: "bg-primary",
  cyan: "bg-cyan",
  danger: "bg-danger",
  warning: "bg-warning",
  muted: "bg-muted-foreground",
  border: "bg-border",
  violet: "bg-violet",
  info: "bg-info",
  foreground: "bg-foreground",
};

/** The counters whose class the scene draws as traffic. Tool and Not recorded are counts only. */
const TRAFFIC: readonly CounterKey[] = ["allowed", "refused", "held", "fault", "unclassified"];

export interface LegendRow {
  key: string;
  tone: Tone;
  text: string;
  /** The traffic class, for a row that stands for traffic. */
  traffic?: string;
}

const NODE_TEXT: Record<NodeKind, string> = {
  stratum: C.LEGEND.STRATUM,
  seam: C.LEGEND.SEAM,
  struck: C.LEGEND.STRUCK,
  path: C.LEGEND.PATH,
  exit: C.LEGEND.EXIT,
  org_exit: C.LEGEND.ORG_EXIT,
  gate: C.LEGEND.GATE,
  gate_cluster: C.LEGEND.GATE_CLUSTER,
  inner: C.LEGEND.INNER,
  credential: C.LEGEND.CREDENTIAL,
  copied_in: C.LEGEND.COPIED_IN,
  grant_unknown: C.LEGEND.GRANT_UNKNOWN,
  hold: C.LEGEND.HOLD,
  door_in: C.LEGEND.DOOR_IN,
};

function nodeText(scene: RunScene, n: SceneNode): string {
  if (n.kind === "stratum" && scene.projection === "unit") return C.LEGEND.STRATUM_UNIT;
  if (n.kind === "stratum" && n.tone === "violet") return C.LEGEND.RESTRICTION;
  if (n.kind === "path" && scene.projection === "unit") return C.LEGEND.PATH_UNIT;
  return NODE_TEXT[n.kind];
}

function trafficText(r: CounterRow): string {
  switch (r.key) {
    case "allowed":
      return C.LEGEND.ALLOWED;
    case "refused":
      return r.tone === "danger" ? C.LEGEND.REFUSED : C.LEGEND.UNIT_REFUSED;
    case "held":
      return r.tone === "warning" ? C.LEGEND.HELD : C.LEGEND.UNIT_HELD;
    case "fault":
      return C.LEGEND.FAULT;
    default:
      return C.LEGEND.UNCLASSIFIED;
  }
}

/** Every drawn node of a scene, in model order. */
export function sceneNodes(scene: RunScene): SceneNode[] {
  return [
    ...scene.strata,
    ...scene.paths,
    ...scene.exits,
    ...scene.gates,
    ...scene.inner,
    ...scene.struck,
    ...scene.holds,
    ...scene.grants,
    ...scene.doors,
  ];
}

/** The nodes drawn and inspected: a corporate proxy is drawn inside its cluster only, so a folded cluster hides it. */
export function drawnNodes(scene: RunScene, folded: boolean): SceneNode[] {
  return sceneNodes(scene).filter((n) => !(folded && n.group));
}

export function legendRows(scene: RunScene): LegendRow[] {
  const rows: LegendRow[] = [];
  const seen = new Set<string>();
  const add = (row: LegendRow) => {
    if (seen.has(row.key)) return;
    seen.add(row.key);
    rows.push(row);
  };
  for (const n of sceneNodes(scene)) {
    add({ key: `${n.kind}:${n.tone}`, tone: n.tone, text: nodeText(scene, n), traffic: n.kind === "hold" ? "held" : undefined });
    if (n.via) add({ key: "hairpin", tone: n.tone, text: C.LEGEND.HAIRPIN });
    if (n.kind === "path" && n.tags?.includes(C.MAY_GO_HERE)) add({ key: "fan", tone: n.tone, text: C.LEGEND.FAN });
  }
  for (const r of scene.counters) {
    if (TRAFFIC.includes(r.key)) add({ key: `traffic:${r.key}`, tone: r.tone, text: trafficText(r), traffic: r.key });
  }
  return rows;
}

/** A HUD panel: the glass fill, the hairline border, and four 12 px corner ticks. The caller adds its own padding. */
export function GlassPanel({ as: Tag = "section", className = "", children, ...rest }: React.HTMLAttributes<HTMLElement> & { as?: "section" | "div" }) {
  const tick = "pointer-events-none absolute size-3 border-border-strong";
  return (
    <Tag {...rest} className={`relative rounded-md border border-border bg-card/72 backdrop-blur-[14px] ${className}`}>
      <span aria-hidden className={`${tick} -left-px -top-px border-l border-t`} />
      <span aria-hidden className={`${tick} -right-px -top-px border-r border-t`} />
      <span aria-hidden className={`${tick} -bottom-px -left-px border-b border-l`} />
      <span aria-hidden className={`${tick} -bottom-px -right-px border-b border-r`} />
      {children}
    </Tag>
  );
}

/** A glyph's stroke by tone. A tone with no entry reads in the muted foreground. */
const GLYPH_STROKE: Partial<Record<Tone, string>> = {
  danger: "stroke-danger",
  warning: "stroke-warning",
  cyan: "stroke-cyan",
  muted: "stroke-muted-foreground",
  border: "stroke-border",
};

/** A glyph's shape by traffic class, so the meaning does not rest on colour: refused a starburst, held two bars,
 *  allowed an arrow, failed with the cause unknown a broken ring, not recorded a hatch, anything else a line. */
const GLYPH_PATH: Record<string, string> = {
  refused: "M12 1v10M7 6h10M8.5 2.5l7 7M15.5 2.5l-7 7",
  held: "M8 2v8M16 2v8",
  allowed: "M3 6h16M15 2l5 4-5 4",
  fault: "M12 1.5A4.5 4.5 0 0 0 7.5 6M12 10.5A4.5 4.5 0 0 0 16.5 6",
  unclassified: "M4 10l6-8M10 10l6-8M16 10l6-8",
};
const GLYPH_LINE = "M3 6h18";

function Glyph({ tone, traffic }: { tone: Tone; traffic?: string }) {
  return (
    <svg aria-hidden viewBox="0 0 24 12" width={24} height={12} fill="none" strokeWidth={1.5} strokeLinecap="round" className={`mt-0.5 shrink-0 ${GLYPH_STROKE[tone] ?? "stroke-muted-foreground"}`}>
      <path d={(traffic && GLYPH_PATH[traffic]) || GLYPH_LINE} />
    </svg>
  );
}

export function Legend({ scene }: { scene: RunScene }) {
  return (
    <GlassPanel aria-label={C.LEGEND_TITLE} className="p-3">
      <h2 className="label-eyebrow">{C.LEGEND_TITLE}</h2>
      <ul className="mt-2 space-y-1 text-meta">
        {legendRows(scene).map((r) => (
          <li key={r.key} data-legend={r.key} data-traffic={r.traffic} className="flex items-start gap-2">
            <span aria-hidden className={`mt-1 inline-block size-2 shrink-0 rounded-full ${TONE_FILL[r.tone]}`} />
            <Glyph tone={r.tone} traffic={r.traffic} />
            <span className="text-foreground">{r.text}</span>
          </li>
        ))}
      </ul>
    </GlassPanel>
  );
}
