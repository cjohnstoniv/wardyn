/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's scene model: every rule that decides what a viewer sees, in one pure file. It turns the walls
// routes' bodies (lib/api/walls-view.ts) into nodes with a kind, a tone name, a label and the API source they came
// from. The canvas and the 2D tables draw these nodes and decide nothing. The unit admin's variant is
// buildUnitRunModel, not a second scene.
//
// Two rules hold everywhere: `danger` is only refused traffic and `warning` only held traffic, and the unit
// projection carries neither, nor any refusal reason, policy contact or matched rule.

import type {
  RunWalls,
  RunWallsExit,
  RunWallsLayer,
  WallsAnyCounters,
  WallsCounters,
  WallsEdge,
  WallsFrame,
  WallsFrameSample,
  WallsRunItem,
  WallsTopology,
  WallsUnit,
} from "../../../lib/api/walls-view";
import { shortRevision } from "../../../lib/api/egress-candidate";
import type { RunState } from "../../../lib/types/runs";
import { relativeTime } from "../../../lib/format";
import { runPath } from "../../wardyn/console-view";
import { runStateLabel } from "../../wardyn/primitives";
import { shortRunId } from "../../wardyn/run-ref";
import { RUN_VM_PAGE } from "../../wardyn/copy/run-cockpit";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";

export type Tone = "primary" | "cyan" | "danger" | "warning" | "muted" | "border" | "violet" | "info" | "foreground";
export type Projection = "security" | "owner" | "unit";

export type NodeKind =
  | "stratum" // a wall band: a policy layer, or a unit in the unit projection
  | "seam" // the "narrowed by policy" seam an unverified struck row stubs to
  | "struck" // a struck entry's stub
  | "path" // a way out: a served allowlist entry, or a host in the unit projection
  | "exit" // where one path leaves and lands
  | "org_exit" // the unit projection's one undifferentiated exit
  | "gate" // the direct gate or one corporate proxy
  | "gate_cluster" // the corporate proxies, folded
  | "inner" // a node inside the organisation
  | "credential" // a grant added at the door
  | "copied_in" // a grant copied into the room at dispatch
  | "grant_unknown" // a grant whose residency cannot be said
  | "hold" // the run's pending approvals, as one node
  | "door_in"; // an app the run serves, through the floor

export interface SceneNode {
  id: string;
  kind: NodeKind;
  tone: Tone;
  label: string;
  /** The label's source text looked like an IDN or carried stripped characters: show it as unverified text. */
  idn: boolean;
  source: string;
  count?: number;
  /** A hold's oldest wait as mm:ss, counted up from its requested_at when the scene was built. */
  wait?: string;
  detail?: string[];
  /** The node a path, an exit or a struck stub ends on: a gate, an inner node, a stratum, the seam, the org exit,
   *  or DOOR_ID. */
  to?: string;
  /** A hairpin's gate: the line runs out to it, then back in to `to`. */
  via?: string;
  /** The cluster node a corporate proxy folds into. */
  group?: string;
  /** A path's or an exit's destination (destOf), matched to a sample's host; the label is only its text. */
  dest?: string;
  /** Short tags drawn beside the node. */
  tags?: string[];
  /** A stratum that locked knobs: its seam is padlocked. */
  locked?: boolean;
  /** Where the node opens in the console. */
  href?: string;
}

export type CounterKey = "allowed" | "refused" | "fault" | "held" | "tool_rule" | "fidelity" | "unclassified";

export interface CounterRow {
  key: CounterKey;
  label: string;
  tone: Tone;
  value: number;
  /** The guest OS part of Refused, when there is one. */
  sub?: string;
}

/** One decision drawn as a flash: on the exit door, or at its path's end for a failure. */
export interface Impact {
  id: string;
  class: "refused" | "held" | "fault" | "unclassified";
  tone: Tone;
  anchor: "door" | "path_end";
  /** The path or exit node the impact belongs to, when its host is drawn. */
  pathId?: string;
  label: string;
  idn: boolean;
  at: number;
}

export interface RunScene {
  projection: Projection;
  run: {
    id: string;
    shape: "fence" | "wall" | "vault";
    plinth: null | "vm" | "macos";
    door: "none" | "gate" | "arch" | "closed";
    state: RunState;
  };
  strata: SceneNode[];
  paths: SceneNode[];
  exits: SceneNode[];
  gates: SceneNode[];
  inner: SceneNode[];
  struck: SceneNode[];
  holds: SceneNode[];
  grants: SceneNode[];
  doors: SceneNode[];
  counters: CounterRow[];
  /** The counters come from a base read that is still current: false from a stale frame until the next read. */
  baseCurrent: boolean;
  /** The last beat's traffic, null while it is unknown. It drives motion only, never a count. `sampled` is the ways
   *  out a sample showed allowed traffic on, the only ones a comet runs on. */
  live: { allowedPerSec: number; at: number; sampled: string[] } | null;
  badge: { known: number; discovered: number } | null;
  fidelity: number;
  partial: boolean;
  moreStruck: boolean;
}

export type ListColumn =
  | "run"
  | "unit"
  | "runner"
  | "state"
  | "allowed"
  | "refused"
  | "fault"
  | "held"
  | "tool_rule"
  | "fidelity"
  | "unclassified";

export interface ListCell {
  key: ListColumn;
  text: string;
  idn?: boolean;
  /** The traffic tone of a count cell. */
  tone?: Tone;
}

export interface ListRow {
  kind: "run" | "elsewhere";
  id: string;
  href: string | null;
  cells: ListCell[];
  note?: string;
}

/** The exit door's node id: what a path with no landing, and every impact, is drawn on. */
export const DOOR_ID = "door";
export const ORG_EXIT_ID = "org-exit";
export const GATE_CLUSTER_ID = "gate:cluster";
export const SEAM_ID = "seam:narrowed";
/** The most paths one scene holds: the hosts of the topology's 15-minute window and the run stream's beats. */
export const MAX_PATHS = 500;

export const LIST_COLUMNS: Record<"security" | "unit", readonly ListColumn[]> = {
  security: ["run", "unit", "runner", "state", "allowed", "refused", "fault", "held", "tool_rule", "fidelity", "unclassified"],
  unit: ["run", "unit", "state", "allowed", "refused", "fault", "unclassified", "held"],
};

/** Each list column's heading. */
export const LIST_HEADINGS: Record<ListColumn, string> = {
  run: C.COL_RUN,
  unit: C.COL_UNIT,
  runner: C.COL_RUNNER,
  state: C.COL_STATE,
  allowed: C.ALLOWED,
  refused: C.REFUSED,
  fault: C.FAILED,
  held: C.HELD,
  tool_rule: C.TOOL,
  fidelity: C.NOT_RECORDED,
  unclassified: C.UNCLASSIFIED,
};

const SRC = {
  layers: C.SOURCE_RUN("layers[]"),
  struck: C.SOURCE_RUN("struck[]"),
  paths: C.SOURCE_RUN("paths[]"),
  exits: C.SOURCE_RUN("exits[]"),
  gates: C.SOURCE_RUN("gates[]"),
  inner: C.SOURCE_RUN("inner[]"),
  grants: C.SOURCE_RUN("grants[]"),
  holds: C.SOURCE_RUN("holds[]"),
  doors: C.SOURCE_RUN("doors[]"),
  units: C.SOURCE_TOPOLOGY("units[]"),
  runHost: C.SOURCE_TOPOLOGY("edges.run_host[]"),
  orgExit: C.SOURCE_TOPOLOGY("runs.items[]"),
  streamHosts: C.SOURCE_STREAM("hosts[]"),
};

// ---- labels

// C0 and C1 controls, and the bidi marks, embeddings, overrides and isolates.
const stripped = (cp: number): boolean =>
  cp <= 0x1f || (cp >= 0x7f && cp <= 0x9f) || cp === 0x200e || cp === 0x200f || (cp >= 0x202a && cp <= 0x202e) || (cp >= 0x2066 && cp <= 0x2069);

const LABEL_MAX = 64;

/** A recorded reason as drawn: the characters safeLabel strips are dropped, and it is never cut short. */
const reasonText = (s: string): string =>
  Array.from(String(s ?? ""))
    .filter((ch) => !stripped(ch.codePointAt(0)!))
    .join("");

/** A server string made safe to show as React text: control and bidi characters stripped, capped at 64 characters.
 *  `idn` marks text a person should not read as a plain ASCII name: punycode, any non-ASCII character, or anything
 *  stripped. Punycode is never decoded. */
export function safeLabel(s: string): { text: string; idn: boolean } {
  const raw = Array.from(String(s ?? ""));
  const kept = raw.filter((ch) => !stripped(ch.codePointAt(0)!));
  const text = kept.length > LABEL_MAX ? `${kept.slice(0, LABEL_MAX - 1).join("")}…` : kept.join("");
  const idn = kept.length !== raw.length || /xn--/i.test(raw.join("")) || raw.some((ch) => ch.codePointAt(0)! > 0x7f);
  return { text, idn };
}

/** The projection a topology caller reads: the security tier's only for a security operator whose scope is "org"
 *  or not yet known. Anything else, a scope this console predates included, is a unit admin's. */
export function projectionFor(securityOperator: boolean, scope?: "org" | "unit_subtree"): "security" | "unit" {
  return securityOperator && (scope === undefined || scope === "org") ? "security" : "unit";
}

/** The VM word a plinth names: the console's own machine words. */
export function plinthVm(plinth: RunScene["run"]["plinth"]): string | null {
  return plinth === "macos" ? C.PLINTH_MACOS : plinth === "vm" ? RUN_VM_PAGE.machineLinux : null;
}

/** The words a run's plinth carries. */
export function plinthLabels(plinth: RunScene["run"]["plinth"]): string[] {
  const vm = plinthVm(plinth);
  return vm ? [C.PLINTH_VM(vm)] : [];
}

// ---- the run

export function runShape(item: WallsRunItem): Pick<RunScene["run"], "shape" | "plinth"> {
  if (item.machine_kind === "linux_vm") return { shape: "vault", plinth: "vm" };
  if (item.machine_kind === "macos_vm") return { shape: "vault", plinth: "macos" };
  // An unknown class draws as the least confined shape, never as a stronger one.
  const shape = item.confinement_class === "CC3" ? "vault" : item.confinement_class === "CC2" ? "wall" : "fence";
  return { shape, plinth: null };
}

export function runDoor(item: WallsRunItem, projection: Projection): RunScene["run"]["door"] {
  if (projection === "unit") return "closed";
  switch (item.egress) {
    case "sealed":
      return "none";
    case "allowlist":
      return "gate";
    case "open":
      return "arch";
    default:
      return "closed";
  }
}

function emptyScene(projection: Projection, item: WallsRunItem): RunScene {
  return {
    projection,
    run: { id: item.id, ...runShape(item), door: runDoor(item, projection), state: item.state },
    strata: [],
    paths: [],
    exits: [],
    gates: [],
    inner: [],
    struck: [],
    holds: [],
    grants: [],
    doors: [],
    counters: [],
    baseCurrent: false,
    live: null,
    badge: null,
    fidelity: 0,
    partial: false,
    moreStruck: false,
  };
}

// Node ids stay unique within a scene: a repeat gets a "#n" suffix.
function idMaker(): (base: string) => string {
  const seen = new Map<string, number>();
  return (base) => {
    const n = seen.get(base) ?? 0;
    seen.set(base, n + 1);
    return n === 0 ? base : `${base}#${n}`;
  };
}

const LAYER_LABEL: Record<string, string> = {
  member: C.LAYER.MEMBER,
  operator: C.LAYER.OPERATOR,
  boundary: C.LAYER.BOUNDARY,
  deployment: C.LAYER.DEPLOYMENT,
  unit: C.LAYER.UNIT,
  restriction: C.LAYER.RESTRICTION,
  personal: C.LAYER.PERSONAL,
  wall_preset: C.LAYER.WALL_PRESET,
  agent_rules: C.LAYER.AGENT_RULES,
  policy: C.LAYER.POLICY,
};

// The layer kinds the refold names without a name of their own.
const NAMELESS_LAYERS = new Set(["deployment", "boundary"]);

// The owner reads a restriction as "policy", with no name; the server already sends it so, and this holds it.
function ownerLayer(projection: Projection, layer: string, name: string | undefined): { layer: string; name: string | undefined } {
  return projection === "owner" && layer === "restriction" ? { layer: "policy", name: undefined } : { layer, name };
}

/** mm:ss since `at`, counted up; a time stamped ahead of this clock, or none, reads 00:00. */
function waitText(at: string): string {
  const ms = Date.now() - Date.parse(at);
  const s = Number.isFinite(ms) ? Math.max(0, Math.floor(ms / 1000)) : 0;
  return `${String(Math.floor(s / 60)).padStart(2, "0")}:${String(s % 60).padStart(2, "0")}`;
}

function layerText(layer: string): { text: string; idn: boolean } {
  return LAYER_LABEL[layer] !== undefined ? { text: LAYER_LABEL[layer], idn: false } : safeLabel(layer);
}

function stratumNode(projection: Projection, l: RunWallsLayer, id: string): SceneNode {
  const { layer, name } = ownerLayer(projection, l.layer, l.name);
  const head = layerText(layer);
  const n = name ? safeLabel(name) : null;
  const detail: string[] = [];
  if (l.knobs.length) detail.push(C.KNOBS(l.knobs.map((k) => safeLabel(k).text).join(", ")));
  const locked = l.locked ?? [];
  if (locked.length) detail.push(C.LOCKED(locked.map((k) => safeLabel(k).text).join(", ")));
  return {
    id,
    kind: "stratum",
    tone: layer === "restriction" ? "violet" : "border",
    label: n ? `${head.text} · ${n.text}` : head.text,
    idn: head.idn || !!n?.idn,
    source: SRC.layers,
    detail,
    locked: locked.length > 0,
  };
}

const DISCOVERED_LABEL: Record<string, string> = {
  approval: C.DISCOVERED_BY.APPROVAL,
  wildcard: C.DISCOVERED_BY.WILDCARD,
  allow_all: C.DISCOVERED_BY.ALLOW_ALL,
};

function exitLanding(e: RunWallsExit, gateIds: Set<string>, innerIds: Set<string>): Pick<SceneNode, "to" | "via" | "tags"> {
  const tags: string[] = [];
  if (e.discovered) tags.push(C.DISCOVERED(DISCOVERED_LABEL[e.discovered] ?? safeLabel(e.discovered).text));
  if (!e.route) return { to: DOOR_ID, tags: [C.ROUTE_NOT_REPORTED, ...tags] };
  const gate = e.gate && gateIds.has(e.gate) ? `gate:${e.gate}` : undefined;
  const inner = e.inner && innerIds.has(e.inner) ? `inner:${e.inner}` : undefined;
  if (e.hairpin && gate && inner) return { to: inner, via: gate, tags: [C.HAIRPIN, ...tags] };
  const to = e.route === "internal" ? (inner ?? gate) : (gate ?? inner);
  return { to: to ?? DOOR_ID, tags };
}

/** The scene of GET /runs/{id}/walls, for the security tier or the run's owner. Its counters are empty until
 *  withBase sets them. */
export function buildRunModel(body: RunWalls): RunScene {
  const projection: Projection = body.projection === "security" ? "security" : "owner";
  const scene = emptyScene(projection, body.run);
  const id = idMaker();

  // Strata, and the seam an unverified struck row stubs to.
  const strata = body.layers.map((l) => {
    const { layer, name } = ownerLayer(projection, l.layer, l.name);
    return stratumNode(projection, l, id(`stratum:${layer}:${name ?? ""}`));
  });
  // A remover's band: the exact layer and name. Only a nameless kind matches by kind alone. layers[] holds each knob's
  // last setter only, so a named remover (a parent unit, an earlier restriction) can have no band: it goes to the seam.
  const stratumOf = (layer: string, name: string | undefined): string | undefined => {
    const exact = strata.find((s) => s.id === `stratum:${layer}:${name ?? ""}`)?.id;
    if (exact || !NAMELESS_LAYERS.has(layer)) return exact;
    return strata.find((s) => s.id.startsWith(`stratum:${layer}:`))?.id;
  };
  let seam = false;
  const struck = body.struck.map((r): SceneNode => {
    const e = safeLabel(r.entry);
    const by = r.removed_by ? ownerLayer(projection, r.removed_by.layer, r.removed_by.name) : null;
    let to = by && r.removed_by?.verified ? stratumOf(by.layer, by.name) : undefined;
    if (!to) {
      to = SEAM_ID;
      seam = true;
    }
    const detail = [safeLabel(r.field).text, safeLabel(r.cause).text];
    if (by) detail.push(r.removed_by?.verified ? C.REMOVED_BY(by.name ? `${layerText(by.layer).text} · ${safeLabel(by.name).text}` : layerText(by.layer).text) : C.NARROWED_BY_POLICY);
    return { id: id(`struck:${r.entry}`), kind: "struck", tone: "muted", label: e.text, idn: e.idn, source: SRC.struck, detail, to };
  });
  if (seam) strata.push({ id: SEAM_ID, kind: "seam", tone: "border", label: C.NARROWED_BY_POLICY, idn: false, source: SRC.struck });

  // Gates: the direct gate, and the corporate proxies folded into one cluster.
  const gatesIn = body.gates ?? [];
  const upstream = gatesIn.filter((g) => g.kind === "upstream");
  const gates: SceneNode[] = [];
  for (const g of gatesIn.filter((x) => x.kind !== "upstream")) {
    gates.push({ id: id(`gate:${g.id}`), kind: "gate", tone: "foreground", label: C.DIRECT, idn: false, source: SRC.gates, detail: g.addr ? [safeLabel(g.addr).text] : [] });
  }
  if (upstream.length) {
    gates.push({ id: GATE_CLUSTER_ID, kind: "gate_cluster", tone: "foreground", label: C.CORPORATE_PROXIES(upstream.length), idn: false, source: SRC.gates, count: upstream.length });
    for (const g of upstream) {
      const detail: string[] = [];
      if (g.ca_trusted) detail.push(C.CA_TRUSTED);
      if (g.addr) detail.push(safeLabel(g.addr).text);
      gates.push({ id: id(`gate:${g.id}`), kind: "gate", tone: "foreground", label: C.CORPORATE_PROXY(g.ordinal), idn: false, source: SRC.gates, detail, group: GATE_CLUSTER_ID });
    }
  }

  const inner = (body.inner ?? []).map((n): SceneNode => {
    const l = safeLabel(n.label);
    const detail: string[] = [n.kind];
    if (n.suffix) detail.push(safeLabel(n.suffix).text);
    const tone: Tone = n.kind === "control_plane" || n.kind === "secret_store" ? "primary" : "foreground";
    return { id: id(`inner:${n.id}`), kind: "inner", tone, label: l.text, idn: l.idn, source: SRC.inner, detail };
  });

  // Exits land on their gate or inner node; a path lands where its exit does.
  const gateIds = new Set(gatesIn.map((g) => g.id));
  const innerIds = new Set((body.inner ?? []).map((n) => n.id));
  const exitsIn = body.exits ?? [];
  const exits = exitsIn.map((e): SceneNode => {
    const p = safeLabel(e.path);
    return { id: id(`exit:${e.path}`), kind: "exit", tone: "cyan", label: p.text, idn: p.idn, source: SRC.exits, dest: destOf(e.path), ...exitLanding(e, gateIds, innerIds) };
  });
  const paths = body.paths.map((p): SceneNode => {
    const l = safeLabel(p.entry);
    const i = exitsIn.findIndex((e) => e.path === p.entry);
    const landing = i >= 0 ? { to: exits[i].to, via: exits[i].via } : { to: DOOR_ID };
    const tags = p.kind === "host" ? [] : [p.kind === "allow_all" ? C.MAY_GO_HERE_ALLOW_ALL : C.MAY_GO_HERE];
    // The security projection alone carries the reasons recorded when the run started; the owner's has neither field.
    const reasons = !p.reason_required
      ? []
      : p.reasons?.length
        ? p.reasons.map((r) => C.PATH_REASON(LAYER_LABEL[r.layer] ?? r.layer, reasonText(r.reason)))
        : [C.PATH_NO_REASON];
    return { id: id(`path:${p.entry}`), kind: "path", tone: "cyan", label: l.text, idn: l.idn, source: SRC.paths, dest: destOf(p.entry), detail: [p.kind, ...reasons], tags, ...landing };
  });

  const grants = body.grants.map((g): SceneNode => {
    const base = { id: id(`grant:${g.id}`), label: g.kind, idn: false, source: SRC.grants };
    if (g.inside_sandbox === false) return { ...base, kind: "credential", tone: "primary", detail: [C.ADDED_AT_DOOR], to: DOOR_ID };
    if (g.inside_sandbox === true) return { ...base, kind: "copied_in", tone: "muted", detail: [C.COPIED_IN] };
    return { ...base, kind: "grant_unknown", tone: "muted", detail: [C.CANNOT_BE_SAID] };
  });

  // One hold node at the door: the count and the oldest wait. There is no expiry on the wire, so no countdown.
  const holds: SceneNode[] = [];
  if (body.holds.length) {
    const oldest = body.holds.reduce((a, b) => (Date.parse(b.requested_at) < Date.parse(a.requested_at) ? b : a));
    holds.push({
      id: "hold",
      kind: "hold",
      tone: "warning",
      label: C.HELD_FOR_APPROVAL,
      idn: false,
      source: SRC.holds,
      count: body.holds.length,
      wait: waitText(oldest.requested_at),
      // A wait stamped ahead of this clock reads "just now", never as a time still to come.
      detail: [C.HELD_SINCE(relativeTime(Date.parse(oldest.requested_at) > Date.now() ? new Date().toISOString() : oldest.requested_at))],
      to: DOOR_ID,
      href: `${runPath("admin", body.run.id)}?tab=approvals`,
    });
  }

  // Doors in: only the apps the run serves, through the floor.
  const doors = body.doors
    .filter((d) => d.kind === "ui_app")
    .map((d): SceneNode => {
      const n = d.name ? safeLabel(d.name) : { text: C.DOOR_APP, idn: false };
      const detail: string[] = [];
      if (d.port) detail.push(C.PORT(d.port));
      if (d.inbound) detail.push(C.INBOUND);
      return { id: id(`door:${d.name ?? ""}:${d.port ?? ""}`), kind: "door_in", tone: "info", label: n.text, idn: n.idn, source: SRC.doors, detail };
    });

  return {
    ...scene,
    strata,
    paths,
    exits,
    gates,
    inner,
    struck,
    holds,
    grants,
    doors,
    badge: { known: body.paths.filter((p) => p.kind === "host").length, discovered: exitsIn.filter((e) => !!e.discovered).length },
    partial: !!body.partial,
    moreStruck: !!body.next_cursor,
  };
}

// A host's path id and label in the unit projection: one path per host and port.
const hostKey = (host: string, port: number | undefined): string => `path:${host}:${port ?? 0}`;
const hostText = (host: string, port: number | undefined): string => (port && port !== 80 && port !== 443 ? `${host}:${port}` : host);

// An IPv6 literal in the server's canonical form (domainmatch.CanonHost); anything else as it is.
function canonHost(host: string): string {
  if (!host.includes(":")) return host;
  let ip: string;
  try {
    ip = new URL(`http://[${host}]`).hostname.slice(1, -1);
  } catch {
    return host;
  }
  const v4 = /^::ffff:([0-9a-f]+):([0-9a-f]+)$/.exec(ip);
  return v4 ? v4.slice(1).flatMap((h) => [parseInt(h, 16) >> 8, parseInt(h, 16) & 255]).join(".") : ip;
}

// The one key of an entry's or a sampled row's destination, never shown: the canonical host, a space, then the port
// unless it is 80 or 443. An IPv6 host has colons of its own, so host:port could name two destinations.
function destOf(entry: string, port?: number): string {
  const spelled = port === undefined ? /^(\[.*\]|[^:]*):(\d+)$/.exec(entry.trim()) : null;
  const host = (spelled ? spelled[1] : entry.trim()).replace(/^\[|\]$/g, "").replace(/\.+$/, "").toLowerCase();
  const p = spelled ? Number(spelled[2]) : port;
  return `${canonHost(host)} ${p && p !== 80 && p !== 443 ? p : ""}`;
}

function hostPath(host: string, port: number | undefined, source: string): SceneNode {
  const l = safeLabel(hostText(host, port));
  return { id: hostKey(host, port), kind: "path", tone: "cyan", label: l.text, idn: l.idn, source, to: ORG_EXIT_ID };
}

// The run's own unit and its ancestors up to the first one the caller administers, and whether one was reached.
function unitChain(item: WallsRunItem, units: WallsUnit[], adminUnitIds: readonly string[]): { chain: WallsUnit[]; reached: boolean } {
  const byId = new Map(units.map((u) => [u.id, u]));
  const chain: WallsUnit[] = [];
  const seen = new Set<string>();
  for (let cur = item.unit_id; cur && !seen.has(cur); ) {
    seen.add(cur);
    const u = byId.get(cur);
    if (!u) break;
    chain.push(u);
    if (adminUnitIds.includes(u.id)) return { chain, reached: true };
    cur = u.parent_id;
  }
  return { chain, reached: false };
}

/** Whether a topology run's unit chain reaches a unit the caller administers. One that does not is outside their
 *  scope: the run view shows it as not found and never builds, frames or counts it. */
export function unitRunInScope(item: WallsRunItem, units: WallsUnit[], adminUnitIds: readonly string[]): boolean {
  return unitChain(item, units, adminUnitIds).reached;
}

/** The scene of one topology run for a unit admin: traffic only. Strata are the run's own unit and its ancestors up
 *  to the first one the caller administers; every path lands on one org exit; nothing else is drawn. A run outside
 *  the caller's scope (unitRunInScope) gets no strata, paths or exits; the store never shows such a scene. */
export function buildUnitRunModel(item: WallsRunItem, units: WallsUnit[], edges: WallsEdge[], adminUnitIds: readonly string[]): RunScene {
  const scene = emptyScene("unit", item);
  const { chain, reached } = unitChain(item, units, adminUnitIds);
  if (!reached) return scene;
  const strata = chain.map((u): SceneNode => {
    const l = safeLabel(u.name);
    return { id: `stratum:unit:${u.id}`, kind: "stratum", tone: "border", label: l.text, idn: l.idn, source: SRC.units };
  });
  const paths: SceneNode[] = [];
  const have = new Set<string>();
  for (const e of edges) {
    if (e.run_id !== item.id || paths.length >= MAX_PATHS) continue;
    const key = hostKey(e.host, e.port);
    if (have.has(key)) continue;
    have.add(key);
    paths.push(hostPath(e.host, e.port, SRC.runHost));
  }
  const orgExit: SceneNode = { id: ORG_EXIT_ID, kind: "org_exit", tone: "foreground", label: C.ORG_EXIT, idn: false, source: SRC.orgExit };
  return { ...scene, strata, paths, exits: [orgExit] };
}

// ---- counters

const num = (v: unknown): number => (typeof v === "number" && Number.isFinite(v) ? v : 0);

export function counterRows(projection: Projection, c: WallsAnyCounters): CounterRow[] {
  const guest = num(c.guest);
  const refused: CounterRow = { key: "refused", label: C.REFUSED, tone: projection === "unit" ? "muted" : "danger", value: num(c.refused) };
  if (guest > 0) refused.sub = C.GUEST_OS(guest);
  if (projection === "unit") {
    return [
      { key: "allowed", label: C.ALLOWED, tone: "cyan", value: num(c.allowed) },
      refused,
      { key: "fault", label: C.FAILED, tone: "muted", value: num(c.fault) },
      { key: "unclassified", label: C.UNCLASSIFIED, tone: "muted", value: num(c.unclassified) },
      { key: "held", label: C.HELD, tone: "muted", value: num(c.held) },
      { key: "fidelity", label: C.NOT_RECORDED, tone: "muted", value: num(c.fidelity) },
    ];
  }
  return [
    { key: "allowed", label: C.ALLOWED, tone: "cyan", value: num(c.allowed) },
    refused,
    { key: "fault", label: C.FAILED, tone: "muted", value: num(c.fault) },
    { key: "held", label: C.HELD, tone: "warning", value: num(c.held) },
    { key: "tool_rule", label: C.TOOL, tone: "muted", value: num((c as Partial<WallsCounters>).tool_rule) },
    { key: "fidelity", label: C.NOT_RECORDED, tone: "muted", value: num(c.fidelity) },
    { key: "unclassified", label: C.UNCLASSIFIED, tone: "muted", value: num(c.unclassified) },
  ];
}

/** Sets the 15-minute base: the counter rows, `fidelity` and `partial`, from route B's counters or, for a unit
 *  admin, the topology item's. The only function that sets them; it also marks the base current. */
export function withBase(scene: RunScene, counters: WallsAnyCounters, partial: boolean): RunScene {
  return { ...scene, counters: counterRows(scene.projection, counters), fidelity: num(counters.fidelity), partial, baseCurrent: true };
}

/** A rebuilt scene keeps the last beat's `live` and, for a unit admin, the paths frames added. */
export function carryLive(prev: RunScene | null, next: RunScene): RunScene {
  if (!prev || prev.run.id !== next.run.id || prev.projection !== next.projection) return next;
  if (next.projection !== "unit") return { ...next, live: prev.live };
  const have = new Set(next.paths.map((p) => p.id));
  const added = prev.paths.filter((p) => p.source === SRC.streamHosts && !have.has(p.id));
  return { ...next, live: prev.live, paths: [...next.paths, ...added].slice(0, MAX_PATHS) };
}

// ---- frames

// control and config make no impact, path or count here, and tool_rule only its Tool counter row: the door's control
// leg pulse and the tool glyph in the room have no model output yet.
const IMPACT_CLASSES = new Set(["refused", "held", "fault", "unclassified"]);
const CLASS_LABEL: Record<Impact["class"], string> = { refused: C.REFUSED, held: C.HELD, fault: C.FAILED, unclassified: C.UNCLASSIFIED };

function impactTone(projection: Projection, cls: Impact["class"]): Tone {
  if (projection === "unit") return "muted";
  return cls === "refused" ? "danger" : cls === "held" ? "warning" : "muted";
}

function pathFor(scene: RunScene, s: WallsFrameSample): string | undefined {
  if (!s.host) return undefined;
  if (scene.projection === "unit") {
    const key = hostKey(s.host, s.port);
    return scene.paths.some((p) => p.id === key) ? key : undefined;
  }
  const dest = destOf(s.host, s.port ?? 0);
  return (scene.exits.find((e) => e.dest === dest) ?? scene.paths.find((p) => p.dest === dest))?.id;
}

// Every node drawn for an allowed sample's host: a path and the exit it goes by share a destination, and either may be
// the one with the line.
function sampledWays(scene: RunScene, s: WallsFrameSample): string[] {
  const id = s.class === "allowed" ? pathFor(scene, s) : undefined;
  if (!id) return [];
  if (scene.projection === "unit") return [id];
  const dest = destOf(s.host!, s.port ?? 0);
  return [...scene.exits, ...scene.paths].filter((n) => n.dest === dest).map((n) => n.id);
}

/** One beat of the run stream. It sets `live` and, for a unit admin, adds the beat's hosts as paths; it never
 *  changes a count. Its samples become impacts, refused first. */
export function applyFrame(scene: RunScene, frame: WallsFrame, nowMs: number): { scene: RunScene; impacts: Impact[] } {
  if (frame.stale) return { scene: { ...scene, live: null, baseCurrent: false }, impacts: [] };
  const entry = frame.runs.find((r) => r.run_id === scene.run.id);
  if (!entry) return { scene: { ...scene, live: { allowedPerSec: 0, at: nowMs, sampled: [] } }, impacts: [] };

  let paths = scene.paths;
  if (scene.projection === "unit") {
    const have = new Set(paths.map((p) => p.id));
    const added: SceneNode[] = [];
    for (const h of entry.hosts ?? []) {
      const key = hostKey(h.host, h.port);
      if (have.has(key) || paths.length + added.length >= MAX_PATHS) continue;
      have.add(key);
      added.push(hostPath(h.host, h.port, SRC.streamHosts));
    }
    if (added.length) paths = [...paths, ...added];
  }
  const sampled = (entry.samples ?? []).flatMap((s) => sampledWays({ ...scene, paths }, s));
  // Refused rows fill a frame's few samples first: a beat that sampled no allowed one keeps the last beat's ways. One
  // whose allowed hosts have no line here has none.
  const sawAllowed = (entry.samples ?? []).some((s) => s.class === "allowed");
  const live = { allowedPerSec: num(entry.counters?.allowed), at: nowMs, sampled: sawAllowed ? sampled : (scene.live?.sampled ?? []) };
  const next: RunScene = { ...scene, paths, live };

  const samples = [...(entry.samples ?? [])].sort((a, b) => Number(b.class === "refused") - Number(a.class === "refused"));
  const impacts: Impact[] = [];
  for (const s of samples) {
    if (!IMPACT_CLASSES.has(s.class)) continue;
    const cls = s.class as Impact["class"];
    // A unit admin's label is the class only, even when the frame carries more.
    const reason = next.projection !== "unit" && cls === "refused" && s.refusal_reason ? safeLabel(s.refusal_reason) : null;
    const pathId = pathFor(next, s);
    impacts.push({
      id: s.id,
      class: cls,
      tone: impactTone(next.projection, cls),
      anchor: cls === "fault" && pathId ? "path_end" : "door",
      pathId,
      label: reason ? reason.text : CLASS_LABEL[cls],
      idn: reason ? reason.idn : false,
      at: nowMs,
    });
  }
  return { scene: next, impacts };
}

// ---- the list view

/** A unit's candidate allowlist as the list shows it: its short revision and the facts of its current counts. */
export interface CandidateCard {
  unitId: string;
  name: { text: string; idn: boolean };
  revision: string;
  /** All three counts are 0: nothing was allowed under this revision yet. */
  none: boolean;
  facts: { label: string; value: string; sub: string }[];
}

const countText = (n: number): string => n.toLocaleString("en-US");

/** The units that carry a candidate allowlist, in topology order. Brokered requests are counted apart from the
 *  checked ones, so a unit whose traffic is all brokered never reads as nothing seen. */
export function candidateCards(topo: WallsTopology): CandidateCard[] {
  return topo.units.flatMap((u): CandidateCard[] => {
    const c = u.candidate;
    if (!c) return [];
    const checked = num(c.listed) + num(c.would_deny);
    const brokered = num(c.brokered);
    const facts: CandidateCard["facts"] = [];
    if (checked) {
      facts.push({
        label: C.CANDIDATE_CHECKED_LABEL,
        value: C.CANDIDATE_CHECKED(num(c.would_deny), checked),
        sub: C.CANDIDATE_CHECKED_SUB(countText(num(c.listed)), countText(num(c.would_deny))),
      });
    }
    if (brokered) facts.push({ label: C.CANDIDATE_BROKERED_LABEL, value: C.CANDIDATE_BROKERED(brokered), sub: C.CANDIDATE_BROKERED_SUB });
    return [{ unitId: u.id, name: safeLabel(u.name), revision: shortRevision(c.revision), none: !checked && !brokered, facts }];
  });
}

function countCell(key: ListColumn, tone: Tone, c: WallsAnyCounters | undefined, field: string): ListCell {
  if (!c) return { key, text: C.NO_VALUE, tone };
  return { key, text: String(num((c as unknown as Record<string, unknown>)[field])), tone };
}

/** The list view's Runs table: the security tier's columns only for a security caller on the org scope. A unit
 *  admin also gets one summary row for the runs outside their units. */
export function listRows(topo: WallsTopology, projection: Projection): ListRow[] {
  const unit = projection !== "security" || topo.scope !== "org";
  const names = new Map(topo.units.map((u) => [u.id, u.name]));
  const rows = topo.runs.items.map((item): ListRow => {
    const name = item.unit_id && names.has(item.unit_id) ? safeLabel(names.get(item.unit_id)!) : null;
    const c = item.counters;
    const cells: ListCell[] = [
      { key: "run", text: shortRunId(item.id) },
      name ? { key: "unit", text: name.text, idn: name.idn } : { key: "unit", text: C.NO_VALUE },
    ];
    if (!unit) cells.push({ key: "runner", text: item.runner_id ? shortRunId(item.runner_id) : C.REMOTE_HOSTED });
    cells.push({ key: "state", text: runStateLabel(item.state) });
    if (unit) {
      cells.push(
        countCell("allowed", "cyan", c, "allowed"),
        countCell("refused", "muted", c, "refused"),
        countCell("fault", "muted", c, "fault"),
        countCell("unclassified", "muted", c, "unclassified"),
        countCell("held", "muted", c, "held"),
      );
    } else {
      cells.push(
        countCell("allowed", "cyan", c, "allowed"),
        countCell("refused", "danger", c, "refused"),
        countCell("fault", "muted", c, "fault"),
        countCell("held", "warning", c, "held"),
        countCell("tool_rule", "muted", c, "tool_rule"),
        countCell("fidelity", "muted", c, "fidelity"),
        countCell("unclassified", "muted", c, "unclassified"),
      );
    }
    return { kind: "run", id: item.id, href: `/admin/walls/runs/${encodeURIComponent(item.id)}`, cells };
  });
  // The elsewhere totals count differently from the caller's own rows (wallsTopoElsewhere, walls_topology.go:969-971):
  // held counts runs, not_allowed every deny row of any class, and allowed keeps rows the caller's counters leave
  // out. So no figure sits under a column of the unit's own counts.
  const e = topo.elsewhere;
  if (unit && e) {
    rows.push({
      kind: "elsewhere",
      id: "elsewhere",
      href: null,
      cells: [
        { key: "run", text: C.ELSEWHERE },
        { key: "unit", text: C.ELSEWHERE_RUNS(e.runs) },
        { key: "state", text: C.ELSEWHERE_LIVE(e.live) },
        { key: "allowed", text: C.NO_VALUE, tone: "muted" },
        { key: "refused", text: C.NO_VALUE, tone: "muted" },
        { key: "fault", text: C.NO_VALUE, tone: "muted" },
        { key: "unclassified", text: C.NO_VALUE, tone: "muted" },
        { key: "held", text: C.ELSEWHERE_HELD_RUNS(e.held), tone: "muted" },
      ],
      note: [C.ELSEWHERE_NOT_ALLOWED(e.not_allowed), C.ELSEWHERE_ALLOWED(e.allowed)].join(" · "),
    });
  }
  return rows;
}
