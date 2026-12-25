/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// WIDGET REGISTRY — the one place that says what a cockpit widget IS: its
// catalog label, its icon, how to render it, how big it comes out of the
// catalog, and where the two situational presets put it. The canvas, the
// catalog popover and the preset buttons all read this table, so adding a
// widget is one entry here rather than three edits in three files.
//
// The ids are NOT ours to choose: internal/api/ui_layout.go's
// runLayoutWidgetIDs is a CLOSED set the server validates every PUT against
// ("terminal, egress, files, sandbox, credentials, identity, effective-policy,
// desktop, ssh, service, machine, model-usage"). An id outside it is a 400, so this table's keys must match that slice
// exactly — the two halves of the contract are kept in sync by hand (C-UI adds
// `effective-policy` to BOTH, in the same commit — a client-only add would
// 400 every layout PUT that ever placed it). That file's own doc explains what
// is deliberately absent: `timeline` (deleted by the terminal-first redesign)
// and the three TABS, which have no x/y/w/h.
//
// No JSX here on purpose — this is a .ts data table, so the render functions
// use React.createElement rather than turning the registry into a component
// module.
import * as React from "react";
import { Box, FileDiff, Fingerprint, Gauge, Globe, HardDrive, HeartPulse, KeyRound, Monitor, ShieldCheck, SquareTerminal, Terminal } from "lucide-react";
import type {
  AuditEvent,
  CredentialGrant,
  EgressDecision,
  RunDetail,
} from "../../../lib/types";
import type { RunLayoutPreset, RunLayoutWidget } from "../../../lib/api/run-layout";
import type { ConsoleView } from "../../wardyn/console-view";
import type { SupportDoor } from "../../../lib/api/support";
import { ATTACH_TILE_DOORS, hasAnyDoor } from "../../wardyn/support-helper-lanes";
import { createRequestFromAudit } from "../../../lib/api/audit";
import { isBackgroundRun, mayEnterRunOrUnknown } from "../../../lib/run-entry";
import { isMacOSVM, isVMKind } from "../../../lib/types/machine-kind";
import { DesktopCard } from "../run-detail-desktop";
import { ConnectSSHCard } from "../run-detail-ssh";
import { MachineWidget } from "./widgets/machine-card";
import { withheldCredentialHosts } from "./widgets/effective-policy";
import { ServicePanel } from "./service-panel";
import { PreviewsPanel, isPreviewCreator } from "./previews-panel";
import {
  CredentialsWidget,
  EffectivePolicyWidget,
  EgressWidget,
  FilesChangedWidget,
  IdentityWidget,
  ModelUsageWidget,
  SandboxWidget,
} from "./widgets";

// The canvas grid. 12 columns is the house convention; 12 ROWS is what one
// viewport is worth — canvas.tsx derives rowHeight from the measured pane
// height so a preset that adds up to 12 rows fills the cockpit exactly and
// nothing scrolls. Anything past row 12 is below the canvas fold (the
// evidence rail worked the same way before this: it scrolled).
export const GRID_COLS = 12;
export const GRID_ROWS = 12;

export type WidgetId =
  | "terminal"
  | "egress"
  | "files"
  | "sandbox"
  | "model-usage"
  | "credentials"
  | "identity"
  | "effective-policy"
  | "desktop"
  | "ssh"
  | "service"
  | "machine"
  | "previews";

// Everything a widget can need, assembled once by the screen. Widgets keep
// their own props — this is only the bag the registry destructures from, so a
// widget's signature never has to know about the canvas.
export type WidgetContext = {
  // RunDetail, not AgentRun: the ssh widget (ConnectSSHCard below) reads
  // run.ui_apps, which only GET /runs/{id} — this screen's own fetch — sends.
  run: RunDetail;
  /** The run has stopped (isTerminalRunState). Inverted for the polling
   *  widgets' `live` prop, which asks the opposite question. */
  finished: boolean;
  /** The signed-in principal, for the ssh widget's owner-or-admin gate. */
  principal: string | null;
  /** Whether the viewer is an admin (useOperator). The ssh widget's gate is
   *  owner OR admin — the registry cannot express the admin arm without it,
   *  and the arm is not optional: all three server lanes are owner-or-admin
   *  (attach_ticket.go's isOperator, uigateway.go's ta.role check,
   *  sshgateway.go's admin arm), and ConnectSSHCard renders on both. */
  operator: boolean;
  /** Whether `operator`/`principal` are /me's answer (absent = true). False defers entry to the server. */
  operatorResolved?: boolean;
  /** M-7 (admin-member-modes-design.md §4.6): the ssh widget's gate adds
   *  "AND the user view" to owner-or-admin — the admin monitor carries no
   *  Connect-via-SSH door, even on the admin's own run. */
  view: ConsoleView;
  /** The setup answer's features.preview_urls: the site switch for preview URLs is on. Absent reads off. */
  previewsOn?: boolean;
  /** Whether the viewer is a security admin (useSecurityOperator): the Preview URLs tile lists and revokes for them. */
  securityOperator?: boolean;
  /** The doors of the OPEN support grant the viewer helps through on this run; null or absent for anyone else. A helper is
   *  an admin in the admin view, so the Desktop and Attach tiles admit them here, for the doors the grant opens only. */
  helperDoors?: readonly SupportDoor[] | null;
  grants: CredentialGrant[];
  egress: EgressDecision[];
  /** How many of this run's approvals are HELD right now — isHeld over the
   *  live PENDING rows (live-approvals.tsx), computed once by run-detail.tsx
   *  and shared by every surface that states the number.
   *
   *  B3: `egress` above is a projection of AUDIT rows, and the trail is
   *  append-only — an `egress.hold` row is a historical EVENT, so counting
   *  it counted every hold the run ever had, forever. The alarm chip said
   *  "3 held" on a run holding nothing. The audit rows stay as history; the
   *  COUNT comes from the live derivation every other surface already uses. */
  heldCount: number;
  audit: AuditEvent[];
  /** The Files and Sandbox evidence the status strip states (#3038); undefined until the first read lands. */
  evidence?: EvidenceFacts;
  /** Part of the trail is missing (its oldest and newest pages did not meet, or its latest read failed), so counts
   *  read off `audit` and `egress` are a floor and an empty list proves nothing. */
  auditGap?: boolean;
  onGoAudit: () => void;
  /** Opens the run page's Policy tab (the identity row's View link). */
  onGoPolicy: () => void;
  /** The terminal hero, built by run-detail.tsx — it owns AttachTerminal, the
   *  replay fallback and the held-approval strip that sits under the output.
   *  The registry only PLACES it; teaching this table to build it would drag
   *  the whole recording/attach fetch graph into a data file. */
  terminalPane: React.ReactNode;
  /** The decision part of the session column: the approvals that hold the run and the viewer note that goes with
   *  them. Its own field (#2912) so focus mode can seat it where the dock panel cannot cover it; the terminal
   *  widget renders it straight after `terminalPane`, so the run page reads as it always did. Undefined or null
   *  renders nothing. */
  decisionPane?: React.ReactNode;
};

/** What the evidence endpoints answered, read once for the status strip and the Files gate. null = nothing to read. */
export type EvidenceFacts = { files: number | null; sandbox: string | null };

export type WidgetPlacement = { x: number; y: number; w: number; h: number };

export type WidgetDef = {
  /** Catalog label. Deliberately the widget's own card title, so the catalog
   *  and the tile never call the same thing two different names. */
  label: string;
  Icon: React.ElementType;
  component: (ctx: WidgetContext) => React.ReactNode;
  /** Size (and floor) used when the catalog ADDS this widget. */
  defaultLayout: { w: number; h: number; minW: number; minH: number };
  /** Where each preset puts it. A preset that omits the widget does not place
   *  it at all — a stopped run has no sandbox to meter and nothing to attach
   *  to, so `finished` leaves both out (the catalog can still add them). */
  presets: Partial<Record<RunLayoutPreset, WidgetPlacement>>;
  /** False = render no tile at all right now. Only ssh needs this: its card
   *  returns null unless you may attach to a RUNNING run, and a null inside a
   *  grid tile is an empty box with a dot grid behind it, not nothing. Mirrors
   *  ConnectSSHCard's own gate (mayEnterRun, lib/run-entry.ts): the run's
   *  person, or an admin on a run no person owns. */
  available?: (ctx: WidgetContext) => boolean;
  /** Cannot be removed — see removeWidget below. */
  required?: boolean;
};

// The terminal is the hero and the layout may not take that away: `required`
// makes the catalog refuse to remove it and normalizeLayout put it back if a
// layout arrives without it, and minW/minH keep a resize from shrinking it to
// a stub. Both are cheap; the pair means neither a drag, a resize, a catalog
// click nor a hand-written saved row can end with a cockpit that has no
// session in it.
export const RUN_WIDGETS: Record<WidgetId, WidgetDef> = {
  terminal: {
    label: "Terminal",
    Icon: SquareTerminal,
    component: (ctx) => React.createElement(React.Fragment, null, ctx.terminalPane, ctx.decisionPane),
    defaultLayout: { w: 8, h: 12, minW: 4, minH: 4 },
    presets: {
      // Live: the phase-1 cockpit exactly — session down the left, evidence
      // rail down the right.
      live: { x: 0, y: 0, w: 8, h: 12 },
      // Finished: the pane is a replay, so it yields half the width to the
      // diff the run actually produced.
      finished: { x: 0, y: 0, w: 7, h: 8 },
    },
    required: true,
  },
  egress: {
    label: "Egress",
    Icon: Globe,
    component: (ctx) =>
      React.createElement(EgressWidget, {
        egress: ctx.egress,
        heldCount: ctx.heldCount,
        incomplete: ctx.auditGap,
        onGoAudit: ctx.onGoAudit,
      }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 0, w: 4, h: 4 },
      finished: { x: 7, y: 4, w: 5, h: 4 },
    },
  },
  files: {
    label: "Files changed",
    Icon: FileDiff,
    component: (ctx) => React.createElement(FilesChangedWidget, { runId: ctx.run.id, live: !ctx.finished, agentConfig: ctx.run.agent_config_load }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 4, w: 4, h: 4 },
      finished: { x: 7, y: 0, w: 5, h: 4 },
    },
    // #3038: a finished run's sandbox is gone, so unless the strip read real files the tile would be a box around one
    // sentence the Files tile already says. A live run keeps it: files appear there as the agent works.
    // A run that asked for agent config keeps the tile, which says what the sandbox reported for each drive.
    available: (ctx) => !ctx.finished || (ctx.evidence?.files ?? 0) > 0 || (ctx.run.agent_config_load?.length ?? 0) > 0,
  },
  sandbox: {
    label: "Sandbox",
    Icon: Box,
    component: (ctx) => React.createElement(SandboxWidget, { runId: ctx.run.id, live: !ctx.finished, macOS: isMacOSVM(ctx.run) }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: { live: { x: 8, y: 8, w: 4, h: 4 } },
  },
  // Token counts from the run proxy. Unlike Sandbox it answers for a finished run, so it has a finished slot; that
  // slot is under Effective policy: the right half of that row is the Desktop tile's on a VM run.
  "model-usage": {
    label: "Model usage",
    Icon: Gauge,
    component: (ctx) => React.createElement(ModelUsageWidget, { runId: ctx.run.id, live: !ctx.finished }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 12, w: 4, h: 4 },
      finished: { x: 0, y: 16, w: 6, h: 4 },
    },
  },
  credentials: {
    label: "Credentials",
    Icon: KeyRound,
    component: (ctx) =>
      React.createElement(CredentialsWidget, {
        grants: ctx.grants,
        audit: ctx.audit,
        ado: { runId: ctx.run.id, paused: !!ctx.run.paused_at, live: !ctx.finished },
      }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 16, w: 4, h: 4 },
      finished: { x: 0, y: 8, w: 6, h: 4 },
    },
  },
  identity: {
    label: "Identity",
    Icon: Fingerprint,
    component: (ctx) =>
      React.createElement(IdentityWidget, { run: ctx.run, audit: ctx.audit, onGoPolicy: ctx.onGoPolicy, onGoAudit: ctx.onGoAudit }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 20, w: 4, h: 4 },
      finished: { x: 6, y: 8, w: 6, h: 4 },
    },
  },
  // §5c.8 (C-UI): "Effective policy" beside "Identity"'s own Policy row — one
  // line per tightening launch actually applied, read off the run's own
  // audit trail (the widget renders nothing when the datum itself is absent,
  // so it never claims a story the trail can't back).
  "effective-policy": {
    label: "Effective policy",
    Icon: ShieldCheck,
    component: (ctx) => React.createElement(EffectivePolicyWidget, { audit: ctx.audit }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {
      live: { x: 8, y: 33, w: 4, h: 4 },
      finished: { x: 0, y: 12, w: 6, h: 4 },
    },
    // The widget returns null whenever the run's own run.create row never
    // stamped clamp_warnings (a pre-C2 trail, or an audit read that failed) —
    // and a null inside a grid tile is a reserved hole mid-canvas, plus a dock
    // button that opens a blank pane (focus-mode.tsx). Same reason ssh carries
    // one: the predicate must mirror the component's own gate exactly.
    available: (ctx) =>
      createRequestFromAudit(ctx.audit).clamp_warnings !== undefined || withheldCredentialHosts(ctx.audit).length > 0,
  },
  // A VM run's desktop, in its own tile between Identity and Attach (it was a block inside the ssh tile).
  desktop: {
    label: "Desktop",
    Icon: Monitor,
    component: (ctx) => React.createElement(DesktopCard, { run: ctx.run }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 3 },
    // Above Attach in the live rail. The finished place is the one the Attach tile had for a finished macOS VM run's disk
    // line, which this tile now carries. (Migration 0236 appended Attach to saved finished layouts at x 0, below
    // everything; the console adds this tile to a saved layout itself, withDesktop.)
    presets: { live: { x: 8, y: 24, w: 4, h: 4 }, finished: { x: 6, y: 12, w: 6, h: 5 } },
    // DesktopCard's own gate, so the grid never holds an empty tile: a VM run the person may enter, while it runs or,
    // for a macOS VM, while the Mac's report of its disk has something to say. The admin monitor has
    // no door at all, even on the admin's own run (admin-member-modes-design.md §4.6, §6).
    // A helper of an open grant is the one exception to "user view": the tile draws, for a live VM run, when the grant
    // opens one of its two lanes (Open desktop, Files).
    available: (ctx) =>
      (ctx.view === "user" &&
        isVMKind(ctx.run.machine_kind) &&
        (ctx.run.state === "RUNNING" || (isMacOSVM(ctx.run) && !!ctx.run.macos_disk)) &&
        mayEnterRunOrUnknown(ctx.run, ctx.principal, ctx.operator, ctx.operatorResolved ?? true)) ||
      (!!ctx.helperDoors &&
        isVMKind(ctx.run.machine_kind) &&
        ctx.run.state === "RUNNING" &&
        !isBackgroundRun(ctx.run) &&
        // Files alone draws the tile only where the card draws the Files lane: not a macOS VM with no declared UI app.
        (ctx.helperDoors.includes("desktop") ||
          (ctx.helperDoors.includes("files") && (!isMacOSVM(ctx.run) || (ctx.run.ui_apps ?? []).length > 0)))),
  },
  ssh: {
    label: "Attach from your terminal",
    Icon: Terminal,
    component: (ctx) => React.createElement(ConnectSSHCard, { run: ctx.run }),
    defaultLayout: { w: 4, h: 5, minW: 3, minH: 4 },
    // LAST in the live rail on purpose: it is the one widget that can be
    // absent (owner-only), and with free placement an absent tile leaves a
    // hole — at the bottom of the rail that hole costs nothing, between two
    // widgets it is a visible gap on every run you did not start.
    presets: { live: { x: 8, y: 28, w: 4, h: 5 } },
    // ConnectSSHCard's mayEnterRun gate, plus the RUNNING check. A background run has no terminal, SSH or apps of
    // its own to attach to so its desktop's Watch lives in the Desktop tile alone.
    // M-7: AND the user view — the admin monitor carries no Connect-via-SSH
    // door at all, even on the admin's own run (admin-member-modes-design.md
    // §4.6, §6).
    // A helper of an open grant is the one exception to "user view": the tile draws when the grant opens one of its lanes
    // (SSH, Sync, UI apps). The CLI lane is not drawn for a helper.
    available: (ctx) =>
      (ctx.view === "user" &&
        ctx.run.state === "RUNNING" &&
        !isBackgroundRun(ctx.run) &&
        mayEnterRunOrUnknown(ctx.run, ctx.principal, ctx.operator, ctx.operatorResolved ?? true)) ||
      (!!ctx.helperDoors &&
        ctx.run.state === "RUNNING" &&
        !isBackgroundRun(ctx.run) &&
        hasAnyDoor(ctx.helperDoors, ATTACH_TILE_DOORS)),
  },
  // Mock r15 T1-c: the Service panel heads the Overview's right column, above Egress. It exists only on a live service
  // run, so the default layouts leave it out and presetLayout / withService add it (and make room) for one.
  service: {
    label: "Service",
    Icon: HeartPulse,
    component: (ctx) => React.createElement(ServicePanel, { run: ctx.run }),
    defaultLayout: { w: 4, h: 5, minW: 3, minH: 3 },
    presets: {},
    available: (ctx) => !!ctx.run.service && ctx.run.state === "RUNNING",
  },
  // Board KM-3: the kept machine of a run that keeps or resumed one, in the right column. A run with none has no tile, so
  // the default layouts leave it out and presetLayout / withMachine add it, below everything, for a run that has one.
  machine: {
    label: "Machine",
    Icon: HardDrive,
    component: (ctx) => React.createElement(MachineWidget, { run: ctx.run }),
    defaultLayout: { w: 4, h: 4, minW: 3, minH: 2 },
    presets: {},
    available: (ctx) => !!ctx.run.machine,
  },
  // Preview URLs: a port the run listens on, opened in its own tab on another address. Its own tile, below the rail's others,
  // because the Attach tile draws for no security admin and no background run, and both must see the previews or say why none.
  previews: {
    label: "Preview URLs",
    Icon: Globe,
    component: (ctx) => React.createElement(PreviewsPanel, { run: ctx.run }),
    defaultLayout: { w: 4, h: 5, minW: 3, minH: 3 },
    presets: { live: { x: 8, y: 37, w: 4, h: 5 } },
    // The site switch is on, the run has not ended, /me has answered, and the viewer is the run's own person (who creates
    // and opens) or a security admin (who lists and revokes). A service identity's sponsor is neither. Not gated on the view
    // or the run's mode: a background run keeps the tile and says why it has no previews.
    available: (ctx) =>
      ctx.previewsOn === true &&
      !ctx.finished &&
      ctx.operatorResolved === true &&
      (isPreviewCreator(ctx.run, ctx.principal, true) || ctx.securityOperator === true),
  },
};

export const WIDGET_IDS = Object.keys(RUN_WIDGETS) as WidgetId[];

function isWidgetId(id: string): id is WidgetId {
  return id in RUN_WIDGETS;
}

/** The Service panel's size, and the column it takes when the layout has no right column to read. */
const SERVICE_AT = { x: 8, y: 0, w: 4, h: 5 };

/** Where the right column starts: the left edge of the widgets that reach the grid's right edge without spanning it, else the default column. */
function rightColumnX(layout: RunLayoutWidget[]): number {
  const reaching = layout.filter((w) => w.x > 0 && w.x + w.w >= GRID_COLS).map((w) => w.x);
  return reaching.length > 0 ? Math.min(...reaching) : SERVICE_AT.x;
}

/** The layout with the Service panel at the top of the right column and everything under it moved down to make room. */
export function withService(layout: RunLayoutWidget[]): RunLayoutWidget[] {
  if (layout.some((w) => w.widget === "service")) return layout;
  const x = Math.min(rightColumnX(layout), GRID_COLS - SERVICE_AT.w);
  const under = (w: RunLayoutWidget) => w.x < x + SERVICE_AT.w && w.x + w.w > x;
  return [...layout.map((w) => (under(w) ? { ...w, y: w.y + SERVICE_AT.h } : w)), { widget: "service", ...SERVICE_AT, x }];
}

/**
 * What a saved layout holds in place of the Service panel once the person has removed it. The panel's smallest size is
 * 3×3, so a 1×1 entry cannot be the panel itself. A saved layout with no Service entry at all predates the panel and
 * gets it (withService); one with this entry was saved after, with the panel taken out, and does not.
 */
export const SERVICE_REMOVED: RunLayoutWidget = { widget: "service", x: 0, y: 0, w: 1, h: 1 };

export const isServiceRemoved = (w: RunLayoutWidget): boolean => w.widget === "service" && w.w === 1 && w.h === 1;

/**
 * What a saved layout holds in place of the Desktop tile once the person has removed it, as SERVICE_REMOVED does for
 * the panel (the tile's smallest size is 3×3, so 1×1 cannot be the tile). A saved layout with no Desktop entry at all
 * predates the tile and, on a VM run, gets it (withDesktop); one with this entry was saved after, with the tile taken
 * out, and does not.
 */
export const DESKTOP_REMOVED: RunLayoutWidget = { widget: "desktop", x: 0, y: 0, w: 1, h: 1 };

export const isDesktopRemoved = (w: RunLayoutWidget): boolean => w.widget === "desktop" && w.w === 1 && w.h === 1;

/**
 * The layout with a Desktop tile when it has none: in the Attach tile's place, which the tile sat above in the preset,
 * with every widget at or below that row moved down to make room (all columns, so nothing a partial-column move
 * would have pushed into another can collide). With no Attach tile it goes where an add puts it, below everything.
 * A layout with no overlap stays without one, and a layout that has the tile is left as it is.
 */
export function withDesktop(layout: RunLayoutWidget[]): RunLayoutWidget[] {
  if (layout.some((w) => w.widget === "desktop")) return layout;
  const ssh = layout.find((x) => x.widget === "ssh");
  if (!ssh) return addWidget(layout, "desktop");
  const { h, minW } = RUN_WIDGETS.desktop.defaultLayout;
  const at = { x: ssh.x, y: ssh.y, w: Math.max(ssh.w, minW), h };
  return [...layout.map((o) => (o.y >= at.y ? { ...o, y: o.y + at.h } : o)), { widget: "desktop", ...at }];
}

/**
 * What a saved layout holds in place of the Machine tile once the person has removed it, as DESKTOP_REMOVED does for the
 * Desktop tile (the tile's smallest size is 3×2, so 1×1 cannot be the tile). A saved layout with no Machine entry at all
 * predates the tile and, on a run with a kept machine, gets it (withMachine); one with this entry was saved after, with
 * the tile taken out, and does not.
 */
export const MACHINE_REMOVED: RunLayoutWidget = { widget: "machine", x: 0, y: 0, w: 1, h: 1 };

export const isMachineRemoved = (w: RunLayoutWidget): boolean => w.widget === "machine" && w.w === 1 && w.h === 1;

/**
 * What a saved layout holds in place of the Preview URLs tile once the person has removed it, as MACHINE_REMOVED does for
 * the Machine tile. A saved live layout with no Preview URLs entry at all predates the tile and gets it (withPreviews); one
 * with this entry was saved after, with the tile taken out, and does not.
 */
export const PREVIEWS_REMOVED: RunLayoutWidget = { widget: "previews", x: 0, y: 0, w: 1, h: 1 };

export const isPreviewsRemoved = (w: RunLayoutWidget): boolean => w.widget === "previews" && w.w === 1 && w.h === 1;

/** The layout with a Preview URLs tile when it has none: at the foot of the right column, where it costs the rest nothing. A layout that has the tile is left as it is. */
export function withPreviews(layout: RunLayoutWidget[]): RunLayoutWidget[] {
  if (layout.some((w) => w.widget === "previews")) return layout;
  const { w, h } = RUN_WIDGETS.previews.defaultLayout;
  const x = Math.min(rightColumnX(layout), GRID_COLS - w);
  const y = layout.filter((o) => o.x < x + w && o.x + o.w > x).reduce((bottom, o) => Math.max(bottom, o.y + o.h), 0);
  return [...layout, { widget: "previews", x, y, w, h }];
}

/** A saved layout for a live run: the Preview URLs tile is there unless the person took it out. The finished preset has no slot for it. */
export function forPreviews(layout: RunLayoutWidget[], preset: RunLayoutPreset): RunLayoutWidget[] {
  return preset === "live" ? withPreviews(layout) : layout;
}

/** The layout with a Machine tile when it has none: at the foot of the right column, where it costs the rest nothing. A layout that has the tile is left as it is. */
export function withMachine(layout: RunLayoutWidget[]): RunLayoutWidget[] {
  if (layout.some((w) => w.widget === "machine")) return layout;
  const { w, h } = RUN_WIDGETS.machine.defaultLayout;
  const x = Math.min(rightColumnX(layout), GRID_COLS - w);
  const y = layout.filter((o) => o.x < x + w && o.x + o.w > x).reduce((bottom, o) => Math.max(bottom, o.y + o.h), 0);
  return [...layout, { widget: "machine", x, y, w, h }];
}

/** A layout for a run that has a kept machine: the tile is there unless the person took it out. */
export function forMachineRun(layout: RunLayoutWidget[], machine: boolean): RunLayoutWidget[] {
  return machine ? withMachine(layout) : layout;
}

/** A layout for one run: a service run's live layout has the Service panel, one saved before the panel existed included. */
export function forRun(layout: RunLayoutWidget[], preset: RunLayoutPreset, service: boolean): RunLayoutWidget[] {
  return service && preset === "live" ? withService(layout) : layout;
}

/** A saved layout for a VM run: the Desktop tile is there unless the person took it out. */
export function forVMRun(layout: RunLayoutWidget[], vm: boolean): RunLayoutWidget[] {
  return vm ? withDesktop(layout) : layout;
}

/**
 * The situational default for a preset, in wire shape. `service`: the run is a service, which adds its panel. `vm`: the
 * run is a VM run, which has the Desktop tile; any other run's rail closes the tile's rows, so no gap is left in it. `machine`: the
 * run keeps or resumed a kept machine, which has the Machine tile at the foot of the right column.
 */
export function presetLayout(preset: RunLayoutPreset, service = false, vm = false, machine = false): RunLayoutWidget[] {
  const slot = RUN_WIDGETS.desktop.presets[preset];
  const base = WIDGET_IDS.flatMap((id) => {
    if (id === "desktop" && !vm) return [];
    const at = RUN_WIDGETS[id].presets[preset];
    return at ? [{ widget: id, ...at }] : [];
  }).map((w) => (!vm && slot && w.y >= slot.y + slot.h && w.x < slot.x + slot.w && w.x + w.w > slot.x ? { ...w, y: w.y - slot.h } : w));
  return forMachineRun(forRun(base, preset, service), machine);
}

// The ONE guard every layout passes through — load, add, remove, preset
// switch. Drops ids this build cannot render (the server's set may outgrow
// the console's), drops duplicates (two tiles with the same key is a React
// bug, not a layout), and restores the terminal if a layout arrives without
// it. Fixing it here rather than at each call site is why "the terminal
// cannot be removed to nothing" needs no other enforcement.
export function normalizeLayout(
  layout: RunLayoutWidget[],
  preset: RunLayoutPreset,
): RunLayoutWidget[] {
  const seen = new Set<string>();
  const out: RunLayoutWidget[] = [];
  for (const w of layout) {
    if (!isWidgetId(w.widget) || seen.has(w.widget) || isServiceRemoved(w) || isDesktopRemoved(w) || isMachineRemoved(w) || isPreviewsRemoved(w)) continue;
    seen.add(w.widget);
    out.push({ widget: w.widget, x: w.x, y: w.y, w: w.w, h: w.h });
  }
  for (const id of WIDGET_IDS) {
    if (RUN_WIDGETS[id].required && !seen.has(id)) {
      const at = RUN_WIDGETS[id].presets[preset] ?? {
        x: 0,
        y: 0,
        ...RUN_WIDGETS[id].defaultLayout,
      };
      out.unshift({ widget: id, x: at.x, y: at.y, w: at.w, h: at.h });
    }
  }
  return out;
}

/** Add a widget below everything already placed (full width of its default). */
export function addWidget(layout: RunLayoutWidget[], id: WidgetId): RunLayoutWidget[] {
  if (layout.some((w) => w.widget === id)) return layout;
  const bottom = layout.reduce((y, w) => Math.max(y, w.y + w.h), 0);
  const { w, h } = RUN_WIDGETS[id].defaultLayout;
  return [...layout, { widget: id, x: 0, y: bottom, w, h }];
}

/** Remove a widget. A `required` widget is refused — same layout back. */
export function removeWidget(layout: RunLayoutWidget[], id: WidgetId): RunLayoutWidget[] {
  if (RUN_WIDGETS[id].required) return layout;
  return layout.filter((w) => w.widget !== id);
}
