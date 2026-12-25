/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Summary view of a policy: every key under the name the console already
// uses for it, in headed sections, each name shown once with its values listed
// beneath. Raw keys belong to the YAML and JSON views; a key this file does not
// know still shows, under its raw name, in "Other settings".
//
// The spec is read defensively. It may be a hand-typed draft, so a known key
// holding the wrong shape is shown raw rather than read as something it is not.
import * as React from "react";
import { adoAccessSummary, ADOAccessSummary } from "../ado-access-summary";
import { CC_META } from "../cc-meta";
import { GIT_PAT_SCOPE, POLICY_UI_APPS } from "../copy";
import { PENDING_NAME, POLICY_DOCUMENT as D } from "../copy/policy-document";
import { EFFECT_PAST, splitToolRules } from "../policy-tool-rules";
import { Chip } from "../primitives";
import { readPATScope } from "../../../lib/git-pat-scope";
import { asFirstUseMode } from "../../../lib/types";
import type { ConfinementClass, HostRuleSet, RunPolicyHostMarks, RunPolicySpec, ToolRule } from "../../../lib/types";
import type { PolicyPreviewPending } from "../../../lib/types/policy-preview";
import { hostRuleLines } from "../../screens/new-run-flow/review/host-rules-lines";
import { CAPTION_LABEL, HOST_RULES, IP_LITERALS, POLICY_TAB, SUMMARY } from "../../screens/run-detail/policy-tab-copy";
import { HiddenChip } from "./hidden-chip";
import { pushesLines, toolRulesTail } from "./policy-facts";
import { WALL_PRESETS } from "../copy/wall-presets";
import { LOCAL_FOLDERS } from "../copy/local-folders";
import { RECORDING_LEVEL } from "../copy/recording-level";
import { RUN_COMPUTER_FOLDER } from "../copy/runners";
import { fmtBytes } from "../../../lib/format";
import type { LocalFolderWallLayer } from "../../../lib/types/runs-folder";
import { WHY_CARD } from "../../../lib/why-card-copy";

export const REDACTED = "<redacted>";

export type PolicyMark = "added" | "removed";

/** Which entries launch changed, so the Summary can flag them (run page only). */
export interface PolicyChangeMarks {
  of(field: string, entry: string): PolicyMark | undefined;
  /** Entries launch took out of a list; they are no longer in the spec. */
  removed(field: string): string[];
}

/** Barrier facts that are not part of the spec. A draft requests; a run used. */
export interface PolicyFacts {
  usedClass?: ConfinementClass;
  requestedClass?: ConfinementClass;
  /** Model providers whose gateway checks the run's prompts itself (run page only). */
  inspectionLeftTo?: string[];
  /** The layer that set each local_folders wall, by wall name (run page only: the run's sync.wall_layers). */
  localFolderLayers?: Record<string, LocalFolderWallLayer>;
}

type ChipSpec = { label: string; tone: "neutral" | "warning" | "info"; title?: string };
type Value = {
  text?: string;
  /** Set in monospace before the text: a host rule line starts with its host. */
  head?: string;
  mono?: boolean;
  /** A second, quieter line under the value before it. */
  note?: boolean;
  hidden?: boolean;
  hiddenTip?: string;
  mark?: PolicyMark;
  chips?: ChipSpec[];
  /** A chip pushed to the right edge of the value's line (a host's Inspected / Tunnel only). */
  end?: ChipSpec;
};
type Row = { label: string; raw?: boolean; values: Value[]; /** The spec fields the row is built from: where a field's source caption lands. */ fields?: string[] };
type Meaning = { chip?: ChipSpec; text: string };
type Group = { heading: string; intro?: string; rows: Row[]; items?: string[]; ado?: string[]; meanings?: Meaning[] };

/**
 * What the run page adds to the summary: for each spec field whose last recorded layer has a source phrase (the
 * runner's walls, a wall preset, an agent's rules) one caption, "<field label>: changed by <source>.", under the group
 * holding the field's last row; and whether pushes cannot be stopped on this install. Provenance records the last layer
 * to change a whole field, not which value it changed, so no value carries a source.
 */
export interface PolicyPresetNotes {
  /** Field (a provenance key) to the phrase naming its source, e.g. "this runner's walls". */
  sources?: ReadonlyMap<string, string>;
  pushesUnstoppable?: boolean;
}

type Bag = Record<string, unknown>;
const isBag = (v: unknown): v is Bag => v !== null && typeof v === "object" && !Array.isArray(v);
const asString = (v: unknown) => (typeof v === "string" && v ? v : undefined);
const asNumber = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? v : undefined);
const asBool = (v: unknown) => (typeof v === "boolean" ? v : undefined);
const asStrings = (v: unknown) => (Array.isArray(v) && v.every((x) => typeof x === "string") ? (v as string[]) : undefined);
const asBags = (v: unknown) => (Array.isArray(v) && v.every(isBag) ? (v as Bag[]) : undefined);
const asBag = (v: unknown) => (isBag(v) ? v : undefined);
// The Host rules meaning lines, one per effect shown (mock v9 rows 26 and 34, the once-or-run wording of the build notes).
const HOST_RULE_PATH_MEANING = "A path covers itself and every path under it.";
const HOST_RULE_HOLD_MEANING =
  "For a Hold rule, a person can decide once or for the run. A run decision applies to that host, method and path in this proxy instance.";
const HOST_RULE_APPROVE_EACH_MEANING =
  "For an Approve each rule: Each approval permits at most one matching request. Deny blocks matching requests in this proxy instance for the rest of the run. Another instance can ask again.";
const isEffect = (v: unknown) => v === "allow" || v === "deny" || v === "hold" || v === "approve_each";
const asHostRuleSets = (v: unknown): HostRuleSet[] | undefined =>
  Array.isArray(v) &&
  v.every(
    (s) =>
      isBag(s) &&
      Array.isArray(s.rules) &&
      s.rules.every(
        (r) =>
          isBag(r) && !!asString(r.host) && isEffect(r.effect) && (r.methods === undefined || !!asStrings(r.methods)) && (r.paths === undefined || !!asStrings(r.paths)),
      ),
  )
    ? (v as HostRuleSet[])
    : undefined;

/** The server's key for one rule set (types.HostRuleSetKey): methods and paths sorted and de-duplicated, then Go's JSON, which escapes < > &. */
export function hostRuleSetKey(set: HostRuleSet): string {
  const sorted = (a?: string[]) => (a?.length ? [...new Set(a)].sort() : undefined);
  const rules = set.rules.map((r) => ({ host: r.host, methods: sorted(r.methods), paths: sorted(r.paths), effect: r.effect }));
  return JSON.stringify({ rules }).replace(/[<>&\u2028\u2029]/g, (c) => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`);
}

const ccLabel = (cc: string) => CC_META[cc as ConfinementClass]?.label ?? cc;
const text = (t: string, extra?: Partial<Value>): Value => ({ text: t, ...extra });
const mono = (t: string, extra?: Partial<Value>): Value => ({ text: t, mono: true, ...extra });

const hostChip = (inspected: boolean): ChipSpec =>
  inspected ? { label: SUMMARY.inspected, tone: "info" } : { label: SUMMARY.tunnelOnly, tone: "neutral" };
const partlyChip: ChipSpec = { label: SUMMARY.partlyInspected, tone: "info" };

// A wall's layer in the why card's Set by words (policy-remedy.tsx setByLabel), so a chip and a refusal card never
// name one layer two ways.
const wallLayerLabel = (l: LocalFolderWallLayer): string =>
  l.layer === "boundary" || l.layer === "deployment"
    ? WHY_CARD.BOUNDARY
    : l.layer === "unit"
      ? l.name ? WHY_CARD.TEAM(l.name) : WHY_CARD.TEAM_FALLBACK
      : WHY_CARD.RUN_POLICY;

// The local_folders walls, one line per wall. A wall's chips name the layer that set it, and are drawn where the
// layer changes from the line before: walls one layer set share its chips, and two layers each show theirs. Unlike a
// provenance source (one per field, so a caption under the group), the server records this layer per wall
// (sync.wall_layers), so a chip on its own wall says what it means.
function localFolderLines(w: Bag, layers: Record<string, LocalFolderWallLayer> | undefined): Value[] {
  const out: Value[] = [];
  let shown: string | undefined;
  const wall = (name: string, line: string) => {
    const l = layers?.[name];
    const key = l && `${wallLayerLabel(l)}\n${l.locked === true}`;
    if (!l || key === shown) return out.push(text(line));
    shown = key;
    const chips: ChipSpec[] = [{ label: wallLayerLabel(l), tone: "info" }];
    if (l.locked) chips.push({ label: RECORDING_LEVEL.LOCKED, tone: "neutral" });
    return out.push(text(line, { chips }));
  };
  const mib = (v: unknown) => {
    const n = asNumber(v);
    return n && n > 0 ? fmtBytes(n * 1024 * 1024) : undefined;
  };
  if (asBool(w.deny_remote)) wall("deny_remote", LOCAL_FOLDERS.DENY_REMOTE);
  if (asBool(w.deny_pull)) wall("deny_pull", LOCAL_FOLDERS.DENY_PULL);
  const push = mib(w.max_push_mib);
  if (push) wall("max_push_mib", LOCAL_FOLDERS.MAX_PUSH(push));
  const pull = mib(w.max_pull_mib);
  if (pull) wall("max_pull_mib", LOCAL_FOLDERS.MAX_PULL(pull));
  const deny = asStrings(w.deny);
  if (deny && deny.length > 0) out.push(text(LOCAL_FOLDERS.DENY), mono(deny.join(", ")));
  return out;
}

// A host as the server normalises it (domainmatch.Classify, which reads an allowlist entry and a terminated host
// alike): lower case, no surrounding space or trailing dots, an IPv6 literal in its canonical form.
function normalHost(h: string): string {
  const t = h.trim().toLowerCase().replace(/\.+$/, "");
  if (!t.includes(":")) return t;
  try {
    return new URL(`http://[${t}]`).hostname.slice(1, -1);
  } catch {
    return t;
  }
}

// A host, and its port when it names a valid one (0 for none): "host", "host:443" or "[v6]:443".
function hostAndPort(s: string): { host: string; port: number } {
  const t = s.trim().toLowerCase().replace(/\.+$/, "");
  const m = /^\[(.*)\]:(\d+)$/.exec(t) ?? /^([^:]+):(\d+)$/.exec(t);
  const port = m ? Number(m[2]) : 0;
  return m && port >= 1 && port <= 65535 ? { host: normalHost(m[1]), port } : { host: normalHost(t), port: 0 };
}

// How the server reads an Inspected entry of a record with no `partial` (scopedHostMarks), without wildcard
// matching: a host and port is opened whole, and so is a host with no port that `terminated` lists with no port;
// else it is opened in part, on the `terminated` entries of that host (none for a wildcard, whose hosts cannot be
// told from here). Both sides are normalised as the server does. cmd/wardyn/run_policy.go reads it the same way.
function legacyOpened(entry: string, terminated: readonly string[] | undefined): { whole: boolean; sub: string[] } {
  if (entry.trim().startsWith("*")) return { whole: false, sub: [] };
  const want = hostAndPort(entry);
  if (want.port !== 0) return { whole: true, sub: [] };
  const sub: string[] = [];
  for (const t of terminated ?? []) {
    const got = hostAndPort(t);
    if (got.host !== want.host) continue;
    if (got.port === 0) return { whole: true, sub: [] };
    sub.push(t);
  }
  return { whole: false, sub };
}

export function cpuText(millis?: number): string {
  return millis ? SUMMARY.cpuValue(String(Number((millis / 1000).toFixed(2)))) : SUMMARY.standardLimit;
}

export const mibText = (n?: number) => (n ? SUMMARY.mibValue(n) : SUMMARY.standardLimit);

export function firstUseText(approval: unknown, holdSeconds: number | undefined): string {
  const mode = asFirstUseMode(approval);
  if (mode === "wait_for_review") return SUMMARY.held(holdSeconds || 30);
  return mode === "deny_with_review" ? SUMMARY.refusedThenApproval : SUMMARY.refused;
}

/** True when the reader was shown a blanked value anywhere in the spec. */
export function specIsRedacted(value: unknown): boolean {
  if (value === REDACTED) return true;
  if (Array.isArray(value)) return value.some(specIsRedacted);
  return isBag(value) && Object.values(value).some(specIsRedacted);
}

// What a grant is for: its repositories, else its host, else the secret it reads.
function grantName(scope: Bag): string {
  if (Array.isArray(scope.repos)) return scope.repos.map(String).join(", ");
  return asString(scope.host) ?? asString(scope.secret_name) ?? asString(scope.name) ?? "";
}

function grantValues(grant: Bag): Value[] {
  const scope = asBag(grant.scope) ?? {};
  const approval: ChipSpec[] = grant.requires_approval === true ? [{ label: SUMMARY.needsApproval, tone: "warning" }] : [];
  if (grant.kind !== "git_pat") {
    const name = grantName(scope);
    return [name === REDACTED ? { hidden: true, chips: approval } : mono(name, { chips: approval })];
  }
  // A git access token is narrowed: its host, then what the run's token may do.
  const pat = readPATScope(scope);
  const narrowed: ChipSpec[] = [];
  if (pat.access === "read") narrowed.push({ label: SUMMARY.readOnly, tone: "neutral", title: GIT_PAT_SCOPE.HONESTY_TOKEN });
  if (pat.api) narrowed.push({ label: GIT_PAT_SCOPE.RUN_API, tone: "neutral", title: GIT_PAT_SCOPE.HONESTY_TOKEN });
  const repos =
    pat.repos === undefined
      ? text(GIT_PAT_SCOPE.RUN_REPOS_ALL)
      : pat.repos.length === 0
        ? text(GIT_PAT_SCOPE.REPOS_NONE)
        : mono(pat.repos.join(", "));
  return [mono(pat.host, { chips: [...approval, ...narrowed] }), repos];
}

function summarize(
  spec: RunPolicySpec,
  marks: PolicyChangeMarks | undefined,
  facts: PolicyFacts | undefined,
  pending: readonly PolicyPreviewPending[] | undefined,
  hostMarks: RunPolicyHostMarks | undefined,
  notes: PolicyPresetNotes | undefined,
): Group[] {
  const raw = spec as unknown as Bag;
  const known = new Set<string>();
  // A key is shown under its display name only when it holds the shape that
  // row reads. An absent key shows nothing; anything else falls to Other settings.
  const take = <T,>(key: string, read: (v: unknown) => T | undefined): T | undefined => {
    const v = raw[key];
    if (v === undefined || v === null) {
      known.add(key);
      return undefined;
    }
    const out = read(v);
    if (out !== undefined) known.add(key);
    return out;
  };
  const groups: Group[] = [];
  const add = (heading: string, rows: Row[]) => {
    if (rows.length === 0) return false;
    // A raw "Other settings" row only repeats a key a named row may also read (github_capabilities, in Pushes), so it
    // never takes the caption from that row.
    for (const r of rows) for (const f of r.fields ?? []) if (heading !== D.OTHER_SETTINGS || !drives.has(f)) drives.set(f, heading);
    return groups.push({ heading, rows });
  };
  // A row names the spec fields it is built from, so a field's source caption lands in the group of its last row.
  const row = (label: string, values: Value[], ...fields: string[]): Row => ({ label, values, fields });
  const drives = new Map<string, string>();
  const entries = (items: string[], field: string): Value[] => [
    ...items.map((h) => mono(h, { mark: marks?.of(field, h) })),
    ...(marks?.removed(field) ?? []).filter((h) => !items.includes(h)).map((h) => mono(h, { mark: "removed" })),
  ];

  const barrier: Row[] = [];
  if (facts?.usedClass) barrier.push(row(SUMMARY.used, [text(ccLabel(facts.usedClass))]));
  if (facts?.requestedClass) barrier.push(row(D.REQUESTED_CLASS, [text(ccLabel(facts.requestedClass))]));
  const floor = take("min_confinement_class", asString);
  if (floor) barrier.push(row(SUMMARY.minimum, [text(ccLabel(floor))], "min_confinement_class"));
  add(SUMMARY.barrier, barrier);

  const network: Row[] = [];
  const allowAll = take("allow_all_egress", asBool);
  const allowed = take("allowed_domains", asStrings);
  const meanings: Meaning[] = [];
  const opened = (hosts: readonly string[] | undefined): Value[] =>
    (hosts ?? []).map((h) => mono(h, { end: hostChip(true) }));
  const outside = opened(hostMarks?.outside);
  if (allowAll) {
    // Nothing is listed, so the hosts the proxy opens are the ones outside the allowlist.
    network.push(row(SUMMARY.allowedHosts, [text(D.ALLOW_ALL), ...outside], "allow_all_egress", "allowed_domains"));
    if (outside.length > 0) meanings.push({ chip: hostChip(true), text: SUMMARY.inspectedMeaning });
    if (hostMarks) meanings.push({ text: SUMMARY.tunnelOnlyAllowAll });
  } else if (allowed || outside.length > 0) {
    const inspected = new Set(hostMarks?.inspected);
    const partial = hostMarks?.partial ?? {};
    let partlyListed = false;
    let partlyUnlisted = false;
    // An entry opened only in part is followed by a quieter line naming the destinations that are opened.
    const hosts = entries(allowed ?? [], "allowed_domains").flatMap((v): Value[] => {
      if (!hostMarks || !v.text || v.mark === "removed") return [v];
      const subset = Object.prototype.hasOwnProperty.call(partial, v.text) ? partial[v.text] : undefined;
      // A record with no `partial` (an older server, or a current one with no partly-opened entry) lists an entry as
      // inspected when the proxy opened any of it: read it by what `terminated` shows (legacyOpened).
      const legacy = hostMarks.partial === undefined && inspected.has(v.text) ? legacyOpened(v.text, hostMarks.terminated) : undefined;
      if (subset || (legacy && !legacy.whole)) {
        const list = subset ?? legacy?.sub ?? [];
        if (list.length > 0) partlyListed = true;
        else partlyUnlisted = true;
        const opened = list.length > 0 ? [text(SUMMARY.opens(list.join(", ")), { note: true })] : [];
        return [{ ...v, end: partlyChip }, ...opened];
      }
      return [{ ...v, end: hostChip(inspected.has(v.text)) }];
    });
    network.push(row(SUMMARY.allowedHosts, hosts.length + outside.length > 0 ? [...hosts, ...outside] : [text(SUMMARY.none)], "allow_all_egress", "allowed_domains"));
    if (hosts.concat(outside).some((v) => v.end?.label === SUMMARY.inspected)) {
      meanings.push({ chip: hostChip(true), text: SUMMARY.inspectedMeaning });
    }
    if (partlyListed) meanings.push({ chip: partlyChip, text: SUMMARY.partlyInspectedMeaning });
    if (partlyUnlisted) meanings.push({ chip: partlyChip, text: SUMMARY.partlyInspectedUnlistedMeaning });
    if (hosts.some((v) => v.end?.label === SUMMARY.tunnelOnly)) {
      meanings.push({ chip: hostChip(false), text: SUMMARY.tunnelOnlyMeaning });
    }
  }
  const blocked = entries(take("denied_domains", asStrings) ?? [], "denied_domains");
  if (blocked.length > 0) network.push(row(SUMMARY.blockedHosts, blocked, "denied_domains"));
  // Shown only when the document names it: an older document that omits it gets no row, never an invented "off".
  // The text describes the setting; a removed value is a struck entry, not a claim about the policy now.
  // The wire omits false, so a switch turned off can arrive as no value with only its removed `true`: show that.
  const ipLiterals = take("refuse_ip_literals", asBool);
  const ipRemoved = (marks?.removed("refuse_ip_literals") ?? []).filter((v) => v !== String(ipLiterals));
  if (ipLiterals !== undefined || ipRemoved.length > 0) {
    const line = (on: boolean | string) => (on === true || on === "true" ? IP_LITERALS.on : IP_LITERALS.off);
    network.push(
      row(IP_LITERALS.label, [
        ...(ipLiterals !== undefined ? [text(line(ipLiterals), { mark: marks?.of("refuse_ip_literals", String(ipLiterals)) })] : []),
        ...ipRemoved.map((v) => text(line(v), { mark: "removed" as const })),
      ], "refuse_ip_literals"),
    );
  }
  // One line per host the rules name, the same words Review uses. Marks are per rule set on the wire, so the lines before launch
  // are read from the sets before launch (the current sets less the added ones, plus the removed ones): a line is added when
  // no line before said the same, and removed when no line now says the same.
  const hostRules = take("host_rules", asHostRuleSets);
  const removedSets = (marks?.removed("host_rules") ?? []).flatMap((e) => {
    try {
      return asHostRuleSets([JSON.parse(e)]) ?? [];
    } catch {
      return [];
    }
  });
  const nowLines = hostRuleLines(hostRules).lines;
  const wasSets = [...(hostRules ?? []).filter((set) => marks?.of("host_rules", hostRuleSetKey(set)) !== "added"), ...removedSets];
  const wasLines = hostRuleLines(wasSets).lines;
  const wasText = new Set(wasLines.map((l) => l.text));
  const nowText = new Set(nowLines.map((l) => l.text));
  const ruleValue = (l: { host: string; text: string }, mark?: PolicyMark): Value => ({ head: l.host, text: l.text.slice(l.host.length), mark });
  const hostRuleValues = [
    ...nowLines.map((l) => ruleValue(l, wasText.has(l.text) ? undefined : "added")),
    ...wasLines.filter((l) => !nowText.has(l.text)).map((l) => ruleValue(l, "removed")),
  ];
  if (hostRuleValues.length > 0) {
    network.push(row(HOST_RULES.label, hostRuleValues, "host_rules"));
    // A struck-through (removed) line keeps its meaning too, so the effects come from the current and the removed sets.
    const has = (effect: string) => [...(hostRules ?? []), ...removedSets].some((s) => s.rules.some((r) => r.effect === effect));
    meanings.push(
      { text: HOST_RULE_PATH_MEANING },
      ...(has("hold") ? [{ text: HOST_RULE_HOLD_MEANING }] : []),
      ...(has("approve_each") ? [{ text: HOST_RULE_APPROVE_EACH_MEANING }] : []),
      { text: HOST_RULES.narrows },
    );
  }
  // The wire still accepts the legacy boolean here.
  const firstUse = take("first_use_approval", (v) => (typeof v === "string" || typeof v === "boolean" ? v : undefined));
  // The hold is read whether or not the policy names a mode: it shows under the
  // same title either way, never as a raw key.
  const holdSeconds = take("first_use_hold_seconds", asNumber);
  if (firstUse !== undefined || holdSeconds) {
    const waits = firstUse !== undefined && asFirstUseMode(firstUse) === "wait_for_review";
    network.push(
      row(SUMMARY.otherHost, [
        ...(firstUse !== undefined ? [text(firstUseText(firstUse, holdSeconds))] : []),
        ...(holdSeconds && !waits ? [text(SUMMARY.held(holdSeconds))] : []),
      ], "first_use_approval", "first_use_hold_seconds"),
    );
  }
  const holds = take("max_holds", asNumber);
  if (holds) network.push(row(D.HOLDS_AT_ONCE, [text(String(holds))], "max_holds"));
  const methods = take("allowed_methods", asStrings);
  if (methods) network.push(row(SUMMARY.requestTypes, [text(methods.length > 0 ? methods.join(", ") : SUMMARY.allMethods)], "allowed_methods"));
  const inspection = take("llm_inspection", asBag);
  if (inspection) {
    const on = typeof inspection.mode === "string" && inspection.mode !== "" && inspection.mode !== "off";
    // A gateway that checks prompts itself changes the line only while checks are on.
    const leftTo = on && facts?.inspectionLeftTo?.length ? facts.inspectionLeftTo.join(", ") : "";
    const alertOnly = inspection.mode === "alert" ? [text(SUMMARY.alertOnly)] : [];
    const found = Object.entries(SUMMARY.detectors).flatMap(([key, label]) => (inspection[key] === true ? [label] : []));
    const looksFor = on && found.length ? [text(SUMMARY.looksFor(found.join(", ")))] : [];
    network.push(
      row(
        SUMMARY.traffic,
        leftTo
          ? [text(SUMMARY.onExcept(leftTo)), ...alertOnly, ...looksFor, text(SUMMARY.leftTo(leftTo, inspection.detect_secrets === true), { note: true })]
          : [text(on ? SUMMARY.on : SUMMARY.off), ...alertOnly, ...looksFor],
        "llm_inspection",
      ),
    );
  }
  add(SUMMARY.network, network);
  if (meanings.length > 0) groups.find((g) => g.heading === SUMMARY.network)!.meanings = meanings;

  // One row per kind of credential, each grant listed under it.
  const byKind = new Map<string, Row>();
  for (const grant of take("eligible_grants", asBags) ?? []) {
    const kind = String(grant.kind ?? "");
    const label = SUMMARY.grantKinds[kind];
    const held = byKind.get(kind) ?? { label: label ?? kind, raw: !label, values: [] };
    held.values.push(...grantValues(grant));
    byKind.set(kind, held);
  }
  add(SUMMARY.credentials, [...byKind.values()].map((r) => ({ ...row(r.label, r.values, "eligible_grants"), raw: r.raw })));

  const ado = take("azure_devops_capabilities", asStrings);
  // The real one-line summary; capabilities it does not know are still listed.
  if (ado && ado.length > 0) {
    groups.push(adoAccessSummary(ado).parts.length > 0 ? { heading: SUMMARY.ado, rows: [], ado } : { heading: SUMMARY.ado, rows: [], items: ado });
    drives.set("azure_devops_capabilities", SUMMARY.ado);
  }

  const files: Row[] = [];
  const mounts = take("workspace_mounts", asBags);
  if (mounts && mounts.length > 0) {
    files.push(
      row(
        SUMMARY.folders,
        mounts.map((m) => {
          const target = String(m.target ?? "");
          const source = asString(m.source);
          const hidden = !source || source === REDACTED;
          const readOnly = m.read_only !== false ? ` · ${SUMMARY.readOnly}` : "";
          return mono(`${target}${hidden ? "" : ` ← ${source}`}${readOnly}`, {
            hidden,
            hiddenTip: POLICY_TAB.mountHiddenTip,
            mark: marks?.of("workspace_mounts", target),
          });
        }),
        "workspace_mounts",
      ),
    );
  }
  const localFolders = take("local_folders", asBag);
  const folderLines = localFolders ? localFolderLines(localFolders, facts?.localFolderLayers) : [];
  if (folderLines.length > 0) files.push(row(RUN_COMPUTER_FOLDER.TITLE, folderLines, "local_folders"));
  const repos = take("workspace_repos", asBags);
  if (repos && repos.length > 0) {
    files.push(
      row(
        SUMMARY.repos,
        repos.map((r) => {
          const repo = String(r.repo ?? "");
          const ref = asString(r.ref);
          const target = asString(r.target);
          return mono(`${repo}${ref ? ` at ${ref}` : ""}${target ? ` → ${target}` : ""}`, {
            mark: marks?.of("workspace_repos", ref ? `${repo}@${ref}` : repo),
          });
        }),
        "workspace_repos",
      ),
    );
  }
  add(SUMMARY.files, files);

  const tools: Row[] = [];
  const rules = take("tool_rules", asBags);
  if (rules) {
    // Each named rule, then the "*" default only where the policy spells it out.
    const { named, defaultEffect, explicitDefault } = splitToolRules(rules as unknown as ToolRule[]);
    const values = named.map((r) => text(D.TOOL_RULE(String(r.tool), EFFECT_PAST[r.effect] ?? String(r.effect))));
    if (explicitDefault) values.push(text(toolRulesTail(defaultEffect)));
    if (values.length > 0) tools.push(row(SUMMARY.toolRules, values, "tool_rules"));
  }
  const push = take("push_rules", asBag);
  const deny = asStrings(push?.deny_paths) ?? [];
  const hold = asStrings(push?.require_review_paths) ?? [];
  if (deny.length > 0) tools.push(row(SUMMARY.pushDeny, deny.map((p) => mono(p, { mark: marks?.of("push_rules", p) })), "push_rules"));
  if (hold.length > 0) tools.push(row(SUMMARY.pushHold, hold.map((p) => mono(p, { mark: marks?.of("push_rules", p) })), "push_rules"));
  // A limit the broker enforces, so a reviewer sees why a push was refused or timed out.
  const maxFile = asNumber(push?.max_file_size_mib);
  const holdFor = asNumber(push?.hold_seconds);
  const inspect = asNumber(push?.max_inspect_pack_mib);
  if (maxFile) tools.push(row(SUMMARY.pushMaxFile, [text(SUMMARY.mibValue(maxFile))], "push_rules"));
  if (holdFor) tools.push(row(SUMMARY.pushHoldFor, [text(SUMMARY.secondsValue(holdFor))], "push_rules"));
  if (inspect) tools.push(row(SUMMARY.pushInspectPack, [text(SUMMARY.mibValue(inspect))], "push_rules"));
  const anyBranch = take("git_push_any_branch", asBool);
  // Every push refused, or no write access, outranks where a push could go.
  // The server says when pushes cannot be stopped on this install (broker off, no code_write): that outranks both.
  // Every push refused outranks it: deny_all also refuses an unbrokered push to a known forge host, so the line never shows then.
  const denyAll = spec.push_rules?.deny_all === true;
  const pushLines = notes?.pushesUnstoppable && !denyAll ? [WALL_PRESETS.PUSHES_UNSTOPPABLE] : pushesLines({ ...spec, git_push_any_branch: anyBranch });
  if (pushLines.length > 0) tools.push(row(SUMMARY.pushes, pushLines.map((l) => text(l)), "push_rules", "git_push_any_branch", "github_capabilities", "azure_devops_capabilities"));
  add(SUMMARY.tools, tools);

  const apps = take("ui_apps", asBags);
  if (apps && apps.length > 0) {
    add(SUMMARY.apps, [
      row(
        POLICY_UI_APPS.label,
        apps.map((a) => {
          const name = String(a.name ?? "");
          return mono(POLICY_UI_APPS.value(name, Number(a.port), asString(a.path) ?? "/", a.kind === "desktop"), { mark: marks?.of("ui_apps", name) });
        }),
        "ui_apps",
      ),
    ]);
  }

  const limits: Row[] = [];
  const res = take("resources", asBag) ?? {};
  const cpu = asNumber(res.cpu_millis);
  const memory = asNumber(res.memory_mib);
  const pids = asNumber(res.pids_limit);
  const disk = asNumber(res.disk_mib);
  // Provenance records the whole `resources` field, so the four sizes share one caption.
  if (cpu) limits.push(row(SUMMARY.cpu, [text(cpuText(cpu))], "resources"));
  if (memory) limits.push(row(SUMMARY.memory, [text(mibText(memory))], "resources"));
  if (pids) limits.push(row(SUMMARY.processes, [text(String(pids))], "resources"));
  if (disk) limits.push(row(SUMMARY.disk, [text(mibText(disk))], "resources"));
  const stop = take("auto_stop_after_sec", asNumber);
  if (stop && stop > 0) limits.push(row(SUMMARY.idle, [text(D.STOPS_AFTER(Math.max(1, Math.round(stop / 60))))], "auto_stop_after_sec"));
  add(SUMMARY.limits, limits);

  add(
    D.OTHER_SETTINGS,
    Object.keys(raw)
      .filter((k) => !known.has(k))
      .map((k): Row => ({ label: k, raw: true, values: [mono(JSON.stringify(raw[k]))], fields: [k] })),
  );

  // Launch-only checks are one titled list, never shown as an enforced result.
  if (pending && pending.length > 0) {
    groups.push({ heading: D.CHECKED_AT_LAUNCH, intro: D.PENDING, rows: [], items: pending.map((k) => PENDING_NAME[k] ?? k) });
  }
  // One caption per field whose last layer has a source phrase, under the group holding the field's last row, after
  // the group's own meanings, in the order of CAPTION_LABEL (the spec's field order). A field with no row gets none.
  const order = Object.keys(CAPTION_LABEL);
  const rank = (f: string) => (order.includes(f) ? order.indexOf(f) : order.length);
  for (const [field, source] of [...(notes?.sources ?? [])].sort((x, y) => rank(x[0]) - rank(y[0]))) {
    const group = groups.find((g) => g.heading === drives.get(field));
    if (group) group.meanings = [...(group.meanings ?? []), { text: SUMMARY.changedBy(CAPTION_LABEL[field] ?? field, source) }];
  }
  return groups;
}

function MarkChip({ mark }: { mark: PolicyMark }) {
  return mark === "added" ? (
    <Chip tone="info">{POLICY_TAB.chipAdded}</Chip>
  ) : (
    <Chip tone="neutral">{POLICY_TAB.chipRemoved}</Chip>
  );
}

export function PolicySummary({
  spec,
  marks,
  facts,
  pending,
  hostMarks,
  notes,
  headingLevel = 3,
}: {
  spec: RunPolicySpec;
  marks?: PolicyChangeMarks;
  facts?: PolicyFacts;
  pending?: readonly PolicyPreviewPending[];
  /** Which allowed hosts the run's proxy opens (run page only); with none given no host is marked. */
  hostMarks?: RunPolicyHostMarks;
  /** The wall preset's chips and the unstoppable-push line (run page only). */
  notes?: PolicyPresetNotes;
  /** The level of the section headings, set by where the document sits on its page. */
  headingLevel?: 3 | 4;
}) {
  const groups = summarize(spec, marks, facts, pending, hostMarks, notes);
  const Heading = headingLevel === 4 ? "h4" : "h3";
  if (groups.length === 0) return <p className="text-sm text-muted-foreground">{SUMMARY.none}</p>;
  return (
    <div
      data-testid="policy-summary"
      className="grid items-start gap-x-6 gap-y-4 [grid-template-columns:repeat(auto-fit,minmax(min(300px,100%),1fr))]"
    >
      {groups.map((g) => (
        <section key={g.heading} className="flex min-w-0 flex-col gap-2 border-t border-border pt-3">
          <Heading className="text-sm font-semibold text-foreground">{g.heading}</Heading>
          {g.intro && <p className="text-sm text-muted-foreground">{g.intro}</p>}
          {g.items && (
            <ul className="grid gap-x-4 gap-y-1 [grid-template-columns:repeat(auto-fit,minmax(min(180px,100%),1fr))]">
              {g.items.map((item) => (
                <li key={item} className="text-sm text-foreground">
                  {item}
                </li>
              ))}
            </ul>
          )}
          {g.ado && <ADOAccessSummary caps={g.ado} />}
          {g.rows.length > 0 && (
            <dl className="grid grid-cols-[minmax(0,9.5rem)_minmax(0,1fr)] gap-x-4 gap-y-2">
              {g.rows.map((r) => (
                <React.Fragment key={r.label}>
                  <dt className={r.raw ? "font-mono text-sm text-muted-foreground" : "text-sm text-muted-foreground"}>{r.label}</dt>
                  <dd className="min-w-0">
                    <ul className="flex flex-col gap-0.5">
                      {r.values.map((v, i) => (
                        <li key={i} className="flex flex-wrap items-baseline gap-2 text-sm text-foreground [overflow-wrap:anywhere]">
                          {v.text && v.head ? (
                            <span>
                              <span className="font-mono">{v.head}</span>
                              {v.text}
                            </span>
                          ) : (
                            v.text && <span className={v.mono ? "font-mono" : v.note ? "text-xs text-muted-foreground" : undefined}>{v.text}</span>
                          )}
                          {v.hidden && <HiddenChip tip={v.hiddenTip} />}
                          {v.chips?.map((c) => (
                            <span key={c.label} title={c.title}>
                              <Chip tone={c.tone}>{c.label}</Chip>
                            </span>
                          ))}
                          {v.mark && <MarkChip mark={v.mark} />}
                          {v.end && (
                            <span className="ml-auto">
                              <Chip tone={v.end.tone}>{v.end.label}</Chip>
                            </span>
                          )}
                        </li>
                      ))}
                    </ul>
                  </dd>
                </React.Fragment>
              ))}
            </dl>
          )}
          {g.meanings?.map((m) => (
            <p key={m.text} className="flex flex-wrap items-baseline gap-2 text-sm text-muted-foreground">
              {m.chip && <Chip tone={m.chip.tone}>{m.chip.label}</Chip>}
              <span>{m.text}</span>
            </p>
          ))}
        </section>
      ))}
    </div>
  );
}
