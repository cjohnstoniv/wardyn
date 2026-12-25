/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Pure data layer for the Getting Started funnel. Holds the frozen step
// ids/labels (e2e tests target them), the phase grouping the rail renders, and
// the honest per-step badge/done derivation the orchestrator reads. One
// badge-semantics delta from the design spec is folded in (see the workspaces
// case below). No React here by design — data/derivation only.
import type { EgressRedirect, SetupStatus, SiteConfig, Workspace } from "../../../lib/types";
import type { ProxyTestResult } from "../../../lib/api/health";
import { deploymentMode, deriveReadiness, Readiness } from "../../../lib/readiness";
import { DEMOS, DEMO_IDS, type Demo, type DemoId } from "../demos/demo-catalog";
import { isUsable } from "../../../lib/workspace-status";
import { T } from "../../../lib/integrations";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";

// Steps — ids/labels FROZEN (e2e tests target them). The single source of truth
// for the step contract; the orchestrator imports these rather than redefining.
// EVERY hands-on demo is its own funnel sub-step (so they render as separate
// items in the rail). Getting Started is now the ONE demos surface — /demos is
// a redirect — so this is the whole catalog, not a hand-kept subset of it.
// DERIVED from the catalog's own const-asserted id tuple rather than retyped
// here: a literal tuple is what keeps SetupStepId below a literal union
// (`DEMOS.map((d) => d.id)` would widen to string[]), and deriving it means a
// new demo can never be added to the catalog and forgotten in the funnel.
export const DEMO_STEP_IDS = DEMO_IDS;
export type DemoStepId = DemoId;

// Catalog order, scoped to one sub-section — the two demo PHASES below are
// each exactly this, so a demo's `section` field is the only thing that
// decides which group it appears in.
const demoStepsIn = (section: Demo["section"]): DemoStepId[] =>
  DEMOS.filter((d) => d.section === section).map((d) => d.id);

// 13 -> 9 collapse: `provider` (the two-level harness picker), `host_proxy`,
// `scm_provider`, `artifact_repo`, and `credentials` are GONE — their
// configuration now lives on /integrations (see ../integrations). `integrations`
// is the one new step: an embedded, thin view of that same page, so Getting
// Started never forks a second copy of that configuration surface.
//
// 9 -> 10: `corp_network` comes BACK as its own step, right before
// `integrations` — see corp-network-step.tsx and the PHASES comment below for
// why the ORDER, not a banner, is the actual fix.
//
// 10 -> 12 -> 10: the tier-1/2/3 library split briefly gave Directories & repos
// and Base images their own steps (`sources`, `images`) alongside `workspaces`
// under "Your work" (renamed "Code and workspaces" in M-6). Both retired with
// sources-library.tsx/image-catalog.tsx — `workspaces` (now backed by the
// single AddWorkspaceDialog, not the retired wizard) is on its own again.
//
// 10 -> 15 -> 5: /demos died and Getting Started briefly absorbed the whole
// catalog into the admin funnel (10 demos across two phases, 15 steps total).
// M-6 moved them back out, to User Getting Started (D5) — a demo is a sandbox
// run, a user act. `DemoStepId` stays part of this union (DemoDetail is
// rendered from both funnels), but PHASES below no longer walks any of them
// in the admin funnel. stepOrder(status) is the order actually walked; PHASES
// is the count to trust, not this history.
export type SetupStepId =
  | "environment"
  | "people"
  | "corp_network"
  | "integrations"
  | DemoStepId
  | "providers"
  | "workspaces"
  | "review";

// demo id → title, from the catalog (single source of truth for the demo steps'
// labels + headings, so they can't drift from what the demo pages show). No
// filter any more: every demo is a step, including the conditional ones — a
// step that isn't currently walkable still needs a label, because stepOrder
// drops it from the WALK, not from the contract.
const DEMO_TITLES = Object.fromEntries(DEMOS.map((d) => [d.id, d.title])) as Record<DemoStepId, string>;

// id→label lookup — the rail and the layout footer both need it; export once
// here instead of each rebuilding the same map.
export const STEP_LABEL: Record<SetupStepId, string> = {
  environment: "Environment",
  people: "People",
  corp_network: "Network",
  // "Secrets", not "Model & git host": every lane this step offers — API keys,
  // PATs, SSH keys, App credentials, even the login flows, which capture a
  // token — lands in the same secret store the Secrets page manages. The old
  // label named the two example objects and hid what the step actually is;
  // naming the category also stops it reading as irrelevant to someone whose
  // model or forge is not the one named.
  integrations: "Secrets",
  ...DEMO_TITLES,
  // §9.1's ORDER test: with azure_devops disabled, onboarding an ADO repo on
  // Workspaces is refused by admission, and that step looks broken when the
  // missing thing is a policy row one step earlier — so `providers` sits in
  // "Your work", right before `workspaces` (PHASES below).
  providers: PROVIDERS.STEP_LABEL,
  workspaces: "Workspaces",
  review: "Review",
};

export const STEP_HEADING: Record<SetupStepId, string> = {
  environment: "Pick your barrier",
  people: "Who can sign in",
  // Same string as the rail label. Renamed from "Corporate network": that
  // name described the WORST case rather than the step, and read as skippable
  // to everyone not behind a corporate proxy — when what the step actually
  // settles is whether a sandbox can reach the outside world at all, which
  // every install has to answer. The proxy and redirect tabs inside it are the
  // special cases, not the subject.
  corp_network: "Network",
  integrations: "Secrets",
  ...DEMO_TITLES,
  providers: PROVIDERS.STEP_HEADING,
  workspaces: "Onboard a workspace",
  review: "Review readiness",
};

// Phases (redesign) — groups the FROZEN steps above for the funnel layout.
// Translated 1:1 from the design's PHASES9 onto the real ids above.
export interface PhaseDef {
  id: string;
  label: string;
  steps: SetupStepId[];
}

// Walk order: essentials → code and workspaces → finish. Corporate network
// sits right after Environment, BEFORE Integrations: if this machine reaches
// the internet through a corporate proxy or an internal registry mirror, that
// has to be set up before a model provider or a git host is added, or an
// unconfigured corporate network reads as a bad credential (the ORDER is the
// fix, not a banner — see corp-network-step.tsx's T.CORP_LEDE). Integrations
// itself still carries the model/SCM-host picker; it no longer owns host proxy
// or egress redirection — those moved to Corporate network (T.EMBED_SCOPE_NOTE
// on the embedded list explains the split to anyone who visited it before).
//
// M-6 (admin-member-modes-design.md §4.8, D5): a demo is a sandbox run, a
// user act, so the two demo phases left the admin funnel for User Getting
// Started (member-getting-started.tsx, which filters DEMOS by section the
// same way demoStepsIn does below). `work` is renamed "Code and workspaces"
// (QM-8): in the Admin view nothing set up here is "yours" — the phase
// configures the org's Git providers and workspaces.
export const PHASES: PhaseDef[] = [
  { id: "essentials", label: "Essentials", steps: ["environment", "people", "corp_network", "integrations"] },
  { id: "work", label: "Code and workspaces", steps: ["providers", "workspaces"] },
  { id: "finish", label: "Finish", steps: ["review"] },
];

// The FULL contract order — every step that can exist. What is actually walked
// is stepOrder(status) below; this is the superset the rest of the module
// (labels, headings, badges) is exhaustive over.
export const STEP_ORDER: SetupStepId[] = PHASES.flatMap((p) => p.steps);

// #213 — three categories, not two. Four steps BLOCK a run (numbered "Step N
// of 4" in the shell); three more are real configuration that blocks nothing
// (Secrets / Workspace providers / Workspaces); the rest are demos that teach
// a guarantee and change nothing. Collapsing the last two into one
// undifferentiated "optional" list is what put Secrets behind a "Start the
// demo" button (issue #213) — the rail, Review, and the shell all key off
// these two lists (plus DEMO_STEP_IDS above) instead of the old flat
// OPTIONAL_STEPS alone.
export const REQUIRED_STEPS: SetupStepId[] = ["environment", "people", "corp_network", "review"];
export const CONFIG_STEPS: SetupStepId[] = ["integrations", "providers", "workspaces"];

// The two demo sections, exported for the rail/Review to render as separate
// subgroups (egress vs secrets) rather than one flat "Demos" list — the same
// `Demo.section` split PHASES above already keys its two demo phases on.
export const DEMO_EGRESS_IDS: DemoStepId[] = demoStepsIn("egress");
export const DEMO_SECRETS_IDS: DemoStepId[] = demoStepsIn("secrets");

// THE walk order for a given readiness. A demo whose precondition isn't met
// (`needsModel` without a connected model, `needsSecret` without that secret
// stored) is DROPPED, because its Start is closed: offering the step would put
// a dead end in the rail, and its run-create would 422 on the missing secret
// ref anyway.
//
// A SELECTOR, deliberately — not a mutated module const: STEP_ORDER has to
// stay the stable superset the labels/badges/persisted visited-set are keyed
// by, and status arrives asynchronously.
//
// `null` (status not loaded yet) returns the FULL order: at mount the ?step=
// deep link is validated against this, and refusing an unmet step before the
// answer is known would bounce a legitimate link on every cold load. The
// orchestrator re-corrects once status lands (setup-screen.tsx).
// A demo's precondition — the ONLY gate a conditional demo gets (never a
// disabled Start; see demos/demo-runner.tsx's own header comment). True for
// every keyless demo; `barrierReady` is DemoDetail's own separate gate,
// checked once a demo is actually open.
function demoMet(d: Demo, llmReady: boolean, present: string[]): boolean {
  return !((d.needsModel && !llmReady) || (d.needsSecret && !present.includes(d.needsSecret)));
}

export function stepOrder(status: SetupStatus | null): SetupStepId[] {
  if (!status) return STEP_ORDER;
  const { llmReady } = deriveReadiness(status);
  const present = status.secrets.present;
  const unmet = new Set<string>(DEMOS.filter((d) => !demoMet(d, llmReady, present)).map((d) => d.id));
  return STEP_ORDER.filter((id) => !unmet.has(id));
}

// The demos User Getting Started (member-getting-started.tsx) may actually
// offer right now — M-6 moved the demos themselves out of the admin funnel's
// walk, and this is the gate that moved with them (the same precondition
// stepOrder used to filter STEP_ORDER by, before PHASES stopped walking any
// demo id at all). `status` null (not yet loaded) offers nothing, same as
// stepOrder's own null branch is FULL rather than empty for the opposite
// reason: that branch trusts a ?step= link that already named a real step;
// this one is a first render with no honest answer yet for a precondition it
// cannot check.
export function walkableDemos(status: SetupStatus | null): Demo[] {
  if (!status) return [];
  const { llmReady } = deriveReadiness(status);
  const present = status.secrets.present;
  return DEMOS.filter((d) => demoMet(d, llmReady, present));
}

// M-6 (D5, admin-member-modes-design.md §4.8/§6): whether a member's own
// ceiling (internal/api's narrowUserInlinePolicy/filterUserGrants,
// invoked via boundUserSpec at run-create) would rewrite THIS demo's
// policy in a way that changes what it actually demonstrates — never merely
// requires an extra click. Per the owner's 2026-09-25 ruling, a demo this
// narrows is HIDDEN from the user's Getting Started (setup/steps.ts callers),
// not offered watch-only. Read directly off the demo's own policy shape —
// the same things the ceiling narrows — rather than a hand-maintained id
// list that could drift from demo-catalog.ts: `allow_all_egress` is dropped,
// `wait_for_review` is raised to `deny_with_review`, and an
// api_key/git_pat/ssh_key/cloud_sts eligible_grants entry is dropped.
// github_token is NOT in this set (#850): that grant survives the ceiling
// with approval forced on, so the demo still runs — it is not narrowed in
// the sense this function cares about. #850 has the full per-demo
// accounting, read against the shipped default policy.
const CEILING_GRANT_KINDS = new Set(["api_key", "git_pat", "ssh_key", "cloud_sts"]);
export function ceilingNarrows(d: Demo): boolean {
  if (d.policy.allow_all_egress) return true;
  if (d.policy.first_use_approval === "wait_for_review") return true;
  return !!d.policy.eligible_grants?.some((g) => CEILING_GRANT_KINDS.has(g.kind));
}

// The honest "N optional setup steps follow" count the setup shell's counter
// renders (#213). A true constant (CONFIG_STEPS never drops a member) —
// `status` stays a parameter for call-site symmetry with stepOrder/
// walkableDemos, and in case a future optional step ever gets a precondition
// of its own. M-6 (D5) dropped the once-live `demos` count: the admin funnel
// walks none any more (they moved to User Getting Started), so it was always
// zero — "0 demos follow" was a stale, faintly false claim the counter no
// longer makes at all.
export function optionalStepCounts(_status: SetupStatus | null): { config: number } {
  return { config: CONFIG_STEPS.length };
}

// Steps that render an "Optional" chip in the shell (everything outside the
// three Essentials and two Finish steps). Exported so the layout and its test
// share one list instead of each hardcoding the same membership. Keyed to the
// FULL STEP_ORDER, not the walked one: it's only ever asked `.has(current)`
// about a step that is on screen, so a superset costs nothing and one list
// beats a second status-aware selector.
// Corporate network is NOT optional (see corpNetworkGate below): proof of
// internet access gates Next, on the theory that everything after it — a
// model provider, a git host — looks broken when it's really the network
// that's blocked. Only its own honest bypasses (no_runner, not_run,
// timed_out) move you past it without proof. Integrations/Providers/
// Workspaces are OPTIONAL — every category they cover is itself skippable;
// Wardyn runs with none of them connected. The barrier (Environment) plus
// People/Network/Review are the only hard requirements (REQUIRED_STEPS
// above) — built from CONFIG_STEPS + DEMO_STEP_IDS so the two lists stay the
// single source of truth for what's in this set.
export const OPTIONAL_STEPS = new Set<SetupStepId>([...CONFIG_STEPS, ...DEMO_STEP_IDS]);

// Honest per-step badges (B4) — reflect reality, never a false "Done".
// stepBadges/stepDone carry one design delta (see the workspaces case below).
export type StepBadge = { text: string; tone: "success" | "warning" | "neutral" | "info" };

// The Review badge must not read
// "Ready to launch" while a confinement floor warning is standing (every run
// on the default policy is refused before it launches) — see stepBadges' review case below.
export const REVIEW_BADGE_FLOOR_WARN = "Ready, except the default policy";

// Corporate network's badge/gate facts. The first three are SiteConfig-derived
// (see corp-network-step.tsx's isProxyConfigured/proxyDetected, the SAME
// helpers the step body itself renders from, so the rail can never disagree
// with it); the rest are THIS-SESSION probe/visit facts the step body reports
// upward via a callback (see CorpNetworkStep's onGateChange) — lifted here,
// rather than left as the step's own local state, because the step unmounts
// on navigation and the gate must survive leaving and re-entering it. Never
// persisted: a stale "reached" surviving a page reload would be exactly the
// false reassurance this whole feature exists to prevent.
/** The fields a proxy probe depends on; a change to any makes a held proxy verdict stale. */
export function upstreamKey(c: SiteConfig | null | undefined): string {
  return JSON.stringify([c?.upstream_proxy_url, c?.upstream_proxy_secret_ref, c?.upstream_proxy_no_proxy]);
}

/** What each redirect's test answers for, by `from`: its own target and token, the upstream it went through, and every
 *  earlier redirect with a token for the same host, since runs refuse a second token or port there. */
export function redirectTestKeys(c: SiteConfig | null | undefined): Map<string, string> {
  const rows = c?.egress_redirects ?? [];
  const host = (to: string) => to.trim().toLowerCase().replace(/^https?:\/\//, "").split(/[/?#]/)[0].replace(/:\d+$/, "");
  const hasToken = (r: EgressRedirect) => !!(r.token_secret_ref || r.token_integration_ref);
  const own = (r: EgressRedirect) => [r.from, r.to, r.ecosystem || "", r.token_secret_ref || "", r.token_integration_ref || ""];
  return new Map(
    rows.map((r, i) => {
      const earlier = hasToken(r) ? rows.slice(0, i).filter((e) => hasToken(e) && host(e.to) === host(r.to)) : [];
      return [r.from, JSON.stringify([upstreamKey(c), ...[r, ...earlier].map(own)])];
    }),
  );
}

/** One test and the saved settings it tested (`key`: upstreamKey or redirectTestKeys). It counts only while the config
 *  this screen holds still has that key. */
export interface HeldTest {
  key: string;
  /** The number of the attempt in flight: only that attempt's answer is taken. Absent when none is. */
  run?: number;
  /** The attempt in flight goes to an address the person typed. */
  custom?: boolean;
  /** The last answer for `key`, kept while a repeat is in flight. */
  result?: ProxyTestResult;
}

/** Corporate network's facts for this session, held by setup-screen.tsx because the step and its tabs unmount. */
export interface CorpHeldGate {
  customDraft: string;
  proxyTest?: HeldTest;
  /** By the redirect's `from`: it has no server id. */
  redirectTests: Record<string, HeldTest | undefined>;
}

/** The held tests that count for `c`; every reader goes through here. */
export function currentTests(held: CorpHeldGate, c: SiteConfig | null | undefined) {
  const count = (t: HeldTest | undefined, key: string) => (t?.key === key ? t : undefined);
  const redirects: Record<string, HeldTest | undefined> = {};
  for (const [from, key] of redirectTestKeys(c)) redirects[from] = count(held.redirectTests[from], key);
  return { proxy: count(held.proxyTest, upstreamKey(c)), redirects };
}

/** What the gate and the badge read of the held tests. */
export function corpTestFacts(
  held: CorpHeldGate,
  c: SiteConfig | null | undefined,
): Pick<CorpNetworkState, "proxyProbe" | "probeRunning" | "customDraft" | "redirectProbes"> {
  const { proxy, redirects } = currentTests(held, c);
  const redirectProbes: Record<string, ProxyTestResult> = {};
  for (const [from, t] of Object.entries(redirects)) if (t?.result) redirectProbes[from] = t.result;
  return { proxyProbe: proxy?.result, probeRunning: proxy?.run !== undefined, customDraft: held.customDraft, redirectProbes };
}

export interface CorpNetworkState {
  /** The last read of the saved settings failed, so what this screen holds may not be what is saved. */
  configUnread?: boolean;
  proxyConfigured: boolean;
  proxyDetected: boolean;
  redirectCount: number;
  /** Last real test-proxy probe this session (T.TEST_*, never cached/inferred) — undefined until the operator runs one. */
  proxyProbe?: ProxyTestResult;
  /** A connectivity probe is in flight right now — the gate renders "Probe in
   *  flight" and offers nothing else while the sandbox is out. */
  probeRunning: boolean;
  /** What's typed in "Test against a URL of your own" — the gate's probe
   *  action relabels to "Test this URL" the moment this is non-empty, so the
   *  one launch point always names what it is about to try. Transient, never
   *  persisted. */
  customDraft: string;
  /** Each configured redirect's last result for the settings as saved (currentTests), by `from`: a missing key means untested. */
  redirectProbes: Record<string, ProxyTestResult>;
}
const CORP_NETWORK_UNSET: CorpNetworkState = {
  proxyConfigured: false,
  proxyDetected: false,
  redirectCount: 0,
  probeRunning: false,
  customDraft: "",
  redirectProbes: {},
};

// THE gate, in the mock's own ladder (wardyn-proto.js's corpGate): Next
// unlocks ONLY on a probe that returned reached — or on no_runner / not_run /
// timed_out, where Wardyn is structurally incapable of collecting the proof
// (no runner at all, the probe sandbox never got to running, or it ran but
// never reported back) and so does not get to demand it. There is no
// click-past. `reason` is the specific, actionable sentence rendered beside
// the button it locks (setup-layout.tsx); on the states that unlock WITHOUT
// the full builtin proof (no_runner, not_run, timed_out, a custom-endpoint
// pass) the gate is on but the reason stays, as a NEUTRAL
// standing note — the operator continues, and the weaker footing stays said.
// Also the single source of truth corpNetworkBadge and stepDone's
// corp_network line both read, so the rail badge, the checkmark, and the
// Next button can never disagree about what this step actually proved.
// The fix-it button the footer offers IN PLACE of a disabled Next while the
// gate is locked (the mock's corpFoot `action`): the gate row is the one
// place a probe is launched from, and it names what it will do. `kind` is
// dispatched by the orchestrator to the step's registered handlers
// (setup-screen.tsx) — the pure layer only decides WHICH action applies.
export type CorpGateActionKind = "probe" | "probe_custom" | "open_egress" | "test_redirects";

export interface CorpNetworkGate {
  on: boolean;
  /** Bold one-line state headline (T.GATE_HEAD_*), rendered above `reason`. */
  head?: string;
  reason?: string;
  tone?: "warning" | "neutral";
  action?: { label: string; kind: CorpGateActionKind };
}

// "a", "a and b", "a, b and c" — the mock's own join for naming every failing
// redirect at once (its corpGate builds the same list from Mono chunks).
function listJoin(names: string[]): string {
  if (names.length <= 1) return names[0] ?? "";
  return `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

// Ladder (order matters, and is the mock's): probe in flight -> saved settings not read -> no_runner /
// not_run / timed_out bypass -> intercepted (a blocked flavor with its own
// instruction — a different person to call) -> blocked -> untested -> failing
// rows named all at once -> untested rows -> a custom pass unlocks with its standing note.
// What is required is the PROOF, not configuration: no rung demands a visit
// to Egress redirection — a host with no proxy and no redirects passes this
// step with one click of Test connectivity. Anything configured must still
// prove itself.
export function corpNetworkGate(
  c: CorpNetworkState,
  redirects: EgressRedirect[],
  // Which sub-tab is showing right now — ONLY consulted for the
  // failing-redirect rung's action below: "Open Egress redirection" is a
  // dead click when that's already the tab on screen (the real recovery,
  // fixing/removing a row or the panel's own "Test all", lives right there).
  // Defaulted so every other call site (stepDone, most tests) is unaffected.
  tab: "proxy" | "egress" = "proxy",
): CorpNetworkGate {
  const p = c.proxyProbe;
  if (c.probeRunning) return { on: false, head: T.GATE_HEAD_RUNNING, reason: T.GATE_RUNNING, tone: "neutral" };
  if (c.configUnread) return { on: false, head: T.GATE_HEAD_CONFIG_UNREAD, reason: T.GATE_CONFIG_UNREAD, tone: "warning" };
  if (p?.state === "no_runner") return { on: true, head: T.GATE_HEAD_NORUNNER, reason: T.NORUNNER_NOTE, tone: "neutral" };
  if (p?.state === "not_run") return { on: true, head: T.GATE_HEAD_NOT_RUN, reason: T.NOT_RUN_NOTE, tone: "neutral" };
  if (p?.state === "timed_out") return { on: true, head: T.GATE_HEAD_TIMED_OUT, reason: T.TIMED_OUT_NOTE, tone: "neutral" };
  // Once the operator has typed a URL of their own, the gate probes THAT —
  // the one launch point relabels so it always says which endpoint it will try.
  const probe: CorpNetworkGate["action"] = c.customDraft.trim()
    ? { label: "Test this URL", kind: "probe_custom" }
    : { label: "Test connectivity", kind: "probe" };
  if (p?.state === "blocked") {
    return p.intercepted
      ? { on: false, head: T.GATE_HEAD_INTERCEPTED, reason: T.GATE_INTERCEPTED, tone: "warning", action: probe }
      : { on: false, head: T.GATE_HEAD_BLOCKED, reason: T.GATE_BLOCKED, tone: "warning", action: probe };
  }
  if (p?.state !== "reached") return { on: false, head: T.GATE_HEAD_UNTESTED, reason: T.GATE_UNTESTED, tone: "warning", action: probe };
  const bad = redirects.filter((red) => {
    const s = c.redirectProbes[red.from]?.state;
    return s === "blocked" || s === "bypass";
  });
  if (bad.length > 0) {
    return {
      on: false,
      head: T.GATE_HEAD_EGRESS_FAILING,
      reason: `Fix ${listJoin(bad.map((red) => red.from))} above — every configured redirect must prove reached before this step hands off. Or remove the rows.`,
      tone: "warning",
      // Off the egress tab, the action navigates there. Already there, there
      // is nothing left for the footer to DO — no action beats a button that
      // clicks to nowhere.
      action: tab === "egress" ? undefined : { label: "Open Egress redirection", kind: "open_egress" },
    };
  }
  // no_runner / not_run / timed_out rows are not "untested": nothing on this
  // page can make a sandbox that will not start (or never reports back) test
  // them, so they get the same neutral pass-through the proxy verdict gets
  // (the standing note still shows).
  const untested = redirects.filter((red) => {
    const s = c.redirectProbes[red.from]?.state;
    return s !== "reached" && s !== "not_run" && s !== "no_runner" && s !== "timed_out";
  });
  if (untested.length > 0) {
    return {
      on: false,
      head: T.GATE_HEAD_EGRESS_UNTESTED,
      reason: T.GATE_EGRESS_UNTESTED,
      tone: "warning",
      action: { label: untested.length > 1 ? "Test all redirects" : "Test the redirect", kind: "test_redirects" },
    };
  }
  if (p.custom) return { on: true, head: T.GATE_HEAD_CUSTOM_ON, reason: T.GATE_CUSTOM_ON, tone: "neutral" };
  return { on: true };
}

const allReached = (c: CorpNetworkState, redirects: EgressRedirect[]) =>
  redirects.every((r) => c.redirectProbes[r.from]?.state === "reached");

// The badge is the CONNECTIVITY FACT, not a done-ness judgment (the mock's
// corpBadge): "Reached · proxy" states what the probe proved even while the
// egress side still holds Next — the gate note and the egress tab's own dot
// carry that, and stepDone (gate.on && reached) owns the checkmark. Amber
// until proven, never green for anything unproven, counts always DERIVED.
function corpNetworkBadge(c: CorpNetworkState, redirects: EgressRedirect[]): StepBadge {
  const p = c.proxyProbe;
  if (c.probeRunning) return { text: "Testing…", tone: "info" };
  if (c.configUnread) return { text: "Settings not loaded", tone: "warning" };
  if (p?.state === "no_runner") return { text: "Untested · no runner", tone: "neutral" };
  if (p?.state === "not_run") return { text: "Untested · probe never ran", tone: "neutral" };
  if (p?.state === "timed_out") return { text: "Untested · no report from the sandbox", tone: "neutral" };
  if (p?.state === "blocked") {
    return { text: p.intercepted ? "Blocked · intercepted" : "Blocked", tone: "warning" };
  }
  if (p?.state !== "reached") {
    if (c.proxyDetected && !c.proxyConfigured) return { text: "Detected — not configured", tone: "warning" };
    return { text: "Untested", tone: "warning" };
  }
  // A custom pass must never read as the verified builtin one: info tone, no
  // redirect arithmetic — the claim is only "an endpoint of yours answered".
  if (p.custom) return { text: "Reached · custom endpoint", tone: "info" };
  const via = p.via ?? (c.proxyConfigured ? "proxy" : "direct");
  // "+ N redirects" is a PROVEN claim, not a configured-count — a row whose
  // own probe came back blocked/bypass must never inflate this success-tone
  // line (the "never green for anything unproven" contract above). Checked
  // against the CURRENT redirect list, not c.redirectProbes' raw size: a
  // since-removed redirect's stale "reached" entry must not count either.
  const allProven = redirects.length > 0 && allReached(c, redirects);
  const plus = allProven ? ` + ${redirects.length} redirect${redirects.length === 1 ? "" : "s"}` : "";
  return { text: `Reached · ${via === "direct" ? "direct" : "proxy"}${plus}`, tone: "success" };
}

export function stepBadges(
  status: SetupStatus,
  r: Readiness,
  workspaces: Workspace[],
  // Count of connected integrations (any category). The orchestrator derives
  // it from setup status (modelProviderCount); this pure function only needs
  // the resulting number.
  integrationsCount: number,
  corpNetwork: CorpNetworkState = CORP_NETWORK_UNSET,
  // The SAME list corpNetworkGate/stepDone already take (below) — corpNetworkBadge
  // needs it to know which configured redirects are actually proven.
  corpNetworkRedirects: EgressRedirect[] = [],
  // Count of ENABLED git-provider rows (§7.5: "counts ENABLED rows, never
  // hosts") — the orchestrator owns fetching GET /workspace-providers; this
  // pure function only needs the resulting number. Defaulted like corpNetwork
  // above, so every existing call site (steps.test.ts) is unaffected.
  providerCount = 0,
): Record<SetupStepId, StepBadge> {
  // Each demo sub-step is a "try it" step. The pure badge stays advisory (neutral
  // "Optional"); the orchestrator upgrades a demo to a green "Done · demo run" once
  // it's been launched (a per-browser signal that doesn't belong in this pure fn).
  const demoBadges = Object.fromEntries(
    DEMO_STEP_IDS.map((id) => [id, { text: "Optional", tone: "neutral" } as StepBadge]),
  ) as Record<DemoStepId, StepBadge>;
  return {
    environment: r.barrierReady
      ? { text: `Ready · ${r.barrierCount} of 3 barriers`, tone: "success" }
      : { text: "Needs setup", tone: "warning" },
    people:
      deploymentMode(status) === "multi-user"
        ? { text: "Multi-user", tone: "neutral" }
        : { text: "Single-user", tone: "neutral" },
    corp_network: corpNetworkBadge(corpNetwork, corpNetworkRedirects),
    // Ladder: Optional -> Skipped (visited, left unconfigured — applied by the
    // orchestrator's generic visited-steps override, see setup-screen.tsx) ->
    // Ready · N connected.
    integrations:
      integrationsCount > 0
        ? { text: `Ready · ${integrationsCount} connected`, tone: "success" }
        : { text: "Optional", tone: "neutral" },
    ...demoBadges,
    // Same ladder: Optional -> Skipped (orchestrator's visited override) ->
    // Ready · N providers (git rows decide the one done rule for this
    // step; the Agents-tab count rides the card summary, not this badge).
    providers:
      providerCount > 0
        ? { text: PROVIDERS.STEP_BADGE_READY(providerCount), tone: "success" }
        : { text: "Optional", tone: "neutral" },
    // An onboarded workspace IS a ready workspace — see lib/workspace-status.ts.
    // There is no scan step left to split "In progress" from "N of M
    // onboarded" over: with no scan, "In progress" would be a state nothing
    // could ever leave, and the rail would read "Workspaces · In progress"
    // forever next to a workspace a run could attach immediately.
    workspaces: workspaces.length
      ? { text: `Ready · ${workspaces.length} onboarded`, tone: "success" }
      : { text: "Optional", tone: "neutral" },
    // Review rolls up every check. It's "warning" only when a real blocker exists
    // (a failing check), else a neutral/green summary — the readiness verdict, not
    // a per-topic nag (those live on their own steps now). The one hard requirement
    // is the BARRIER (backend `ready`); a model is optional, so it never blocks the
    // "ready" verdict here (the fast-path banner still needs one — it advertises a
    // one-click run — but that's a nudge, not a gate).
    review: status.checks.some((c) => c.status === "fail")
      ? { text: "Needs attention", tone: "warning" }
      : // `ready` stays the documented barrier-only signal (4
        // other consumers read it that way) — only this badge is wrong when the
        // confinement floor exceeds what this runner advertises (its own check
        // stays a `warn`, by design: profile/stored-policy runs are unaffected).
        r.ready && status.checks.some((c) => c.id === "confinement_floor" && c.status === "warn")
        ? { text: REVIEW_BADGE_FLOOR_WARN, tone: "warning" }
        : r.ready
          ? { text: "Ready to launch", tone: "success" }
          : { text: "Set up the barrier first", tone: "neutral" },
  };
}

export function stepDone(
  status: SetupStatus,
  r: Readiness,
  workspaces: Workspace[],
  integrationsCount: number,
  corpNetwork: CorpNetworkState = CORP_NETWORK_UNSET,
  corpNetworkRedirects: EgressRedirect[] = [],
  providerCount = 0,
): Record<SetupStepId, boolean> {
  // Demos: advisory here (all false). The orchestrator ORs in the per-browser
  // "launched demos" set to earn each demo's checkmark — kept out of this pure fn
  // so its signature (and every steps.test call site) stays unchanged.
  const demoDone = Object.fromEntries(DEMO_STEP_IDS.map((id) => [id, false])) as Record<
    DemoStepId,
    boolean
  >;
  return {
    // Environment = "Pick your barrier" — barrier-only, the same signal its badge
    // reads. An unrelated failing check must not blank this dot while the badge
    // stays green (Review owns the whole-checks rollup).
    environment: r.barrierReady,
    // People is an explainer, not a task — done on arrival is honest (there is
    // nothing to configure here to "finish" it).
    people: true,
    // The mock's own done rule (wardyn-proto.js): gate.on && reached. no_runner
    // UNLOCKS Next (Wardyn can't demand proof it can't collect) but never
    // earns the checkmark — nothing was proven; a custom pass does count as
    // reached (its weaker footing is carried by the badge tone and gate note).
    // A redirect that could not be tested lets Next through too, and is no more proven.
    corp_network:
      corpNetworkGate(corpNetwork, corpNetworkRedirects).on &&
      corpNetwork.proxyProbe?.state === "reached" &&
      allReached(corpNetwork, corpNetworkRedirects),
    // A forward Next past the step with nothing connected (setup-screen's
    // selectStep -> markIntegrationsSkipped)
    // ORs in from the orchestrator, exactly like the old model-skip override —
    // this pure fn only knows about a real connected integration.
    integrations: integrationsCount > 0,
    ...demoDone,
    // enabledGitProviders > 0 (§9.1) — the same shape as `integrations` above.
    providers: providerCount > 0,
    // Design delta: done only once a workspace is actually READY, matching the
    // badge above — merely onboarding one (still scanning/building/verifying)
    // no longer earns the stepper checkmark.
    workspaces: workspaces.some((w) => isUsable(w.status)),
    // Barrier is the only hard requirement; a model is optional (skippable), so
    // Review is done once the barrier is up and no check is failing.
    review: r.ready && !status.checks.some((c) => c.status === "fail"),
  };
}
