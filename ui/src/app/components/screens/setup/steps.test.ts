/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import type { EgressRedirect, SetupStatus, Workspace, WorkspaceStatus } from "../../../lib/types";
import type { ProxyTestResult } from "../../../lib/api/health";
import { T } from "../../../lib/integrations";
import { deriveReadiness } from "../../../lib/readiness";
import {
  DEMO_STEP_IDS,
  OPTIONAL_STEPS,
  PHASES,
  STEP_HEADING,
  STEP_LABEL,
  STEP_ORDER,
  ceilingNarrows,
  corpNetworkGate,
  stepBadges,
  stepDone,
  stepOrder,
  walkableDemos,
  type CorpNetworkState,
} from "./steps";
import { DEMOS } from "../demos/demo-catalog";
import { baseStatus as sharedBaseStatus } from "../../../lib/test-fixtures";
import { aheadByHours } from "../../../lib/test-clock";

// This suite's own pin is CC1-only compatibility (no CC2/CC3), trimmed to only
// what these pure functions read.
function baseStatus(overrides: Partial<SetupStatus> = {}): SetupStatus {
  return sharedBaseStatus({
    runner: { driver: "docker", confinement_classes: ["CC1"] },
    ...overrides,
  });
}

function ws(id: string, status: WorkspaceStatus): Workspace {
  return {
    id,
    name: id,
    kind: "local_dir",
    source: `/tmp/${id}`,
    status,
    created_at: aheadByHours(-1),
    updated_at: aheadByHours(-1),
  };
}

describe("integrations badge — Optional -> Ready · N connected (Skipped is an orchestrator override)", () => {
  it("reads Optional/false with zero connected integrations", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).integrations).toEqual({
      text: "Optional",
      tone: "neutral",
    });
    expect(stepDone(status, readiness, [], 0).integrations).toBe(false);
  });

  it("reads 'Ready · N connected' and done=true once the count is > 0", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 3).integrations).toEqual({
      text: "Ready · 3 connected",
      tone: "success",
    });
    expect(stepDone(status, readiness, [], 3).integrations).toBe(true);
  });
});

describe("demos — advisory in the pure fns (per-demo checkmark is applied at the orchestrator)", () => {
  it("each demo step is Optional/false regardless of runs — the launched signal is per-browser, not in status", () => {
    const status = baseStatus({ has_runs: true });
    const readiness = deriveReadiness(status);
    for (const id of DEMO_STEP_IDS) {
      expect(stepBadges(status, readiness, [], 0)[id]).toEqual({ text: "Optional", tone: "neutral" });
      expect(stepDone(status, readiness, [], 0)[id]).toBe(false);
    }
  });
});

describe("environment badge", () => {
  it("reads amber 'Needs setup' (not ready-toned) when zero barriers are ready", () => {
    const status = baseStatus({ runner: { driver: "docker", confinement_classes: [] } });
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).environment).toEqual({
      text: "Needs setup",
      tone: "warning",
    });
    expect(stepDone(status, readiness, [], 0).environment).toBe(false);
  });
});

describe("workspaces badge", () => {
  it("shows 'Ready · 2 onboarded' and done=true with two usable workspaces", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const workspaces = [ws("w1", "scanned"), ws("w2", "scanned")];
    expect(stepBadges(status, readiness, workspaces, 0).workspaces).toEqual({
      text: "Ready · 2 onboarded",
      tone: "success",
    });
    expect(stepDone(status, readiness, workspaces, 0).workspaces).toBe(true);
  });

  // The regression that made the product look permanently unfinished: the
  // terminal-success status moved from `ready` to `scanned`, and this badge
  // kept comparing against the literal `ready`. A workspace that had finished
  // scanning could never earn its checkmark. isUsable is the one predicate.
  it("counts a `scanned` workspace as done via the isUsable predicate", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const workspaces = [ws("w1", "scanned"), ws("w2", "scanned")];
    expect(stepBadges(status, readiness, workspaces, 0).workspaces).toEqual({
      text: "Ready · 2 onboarded",
      tone: "success",
    });
    expect(stepDone(status, readiness, workspaces, 0).workspaces).toBe(true);
  });

  // The regression this replaces: "In progress" was shown for anything not yet
  // scanned, and 0.5 removed the scan — so the rail read "Workspaces · In
  // progress" forever, beside a workspace a run could attach immediately. A
  // legacy pending_scan row (migration 0036 heals them) counts as onboarded.
  it("counts a legacy pending_scan workspace as onboarded — there is no in-progress state", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const workspaces = [ws("w1", "pending_scan")];
    expect(stepBadges(status, readiness, workspaces, 0).workspaces).toEqual({
      text: "Ready · 1 onboarded",
      tone: "success",
    });
    expect(stepDone(status, readiness, workspaces, 0).workspaces).toBe(true);
  });

  it("shows 'Optional' with no workspaces at all", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).workspaces).toEqual({
      text: "Optional",
      tone: "neutral",
    });
  });

  // The "N of M" split existed to report scan progress across a mixed list.
  // Every onboarded workspace is attachable now, so the count is just the count.
  it("counts every onboarded workspace, whatever legacy status it carries", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const workspaces = [ws("a", "scanned"), ws("b", "pending_scan")];
    expect(stepBadges(status, readiness, workspaces, 0).workspaces).toEqual({
      text: "Ready · 2 onboarded",
      tone: "success",
    });
  });
});

describe("environment done — barrier-only, matching its badge", () => {
  it("stays done under an unrelated failing check (Review owns the whole-checks rollup)", () => {
    const status = baseStatus({
      checks: [{ id: "runner", label: "Sandbox runner", status: "fail", detail: "no runner" }],
    });
    const readiness = deriveReadiness(status);
    // Badge and dot read the same barrier-only signal — no green badge with a
    // blank dot.
    expect(stepBadges(status, readiness, [], 0).environment.tone).toBe("success");
    expect(stepDone(status, readiness, [], 0).environment).toBe(true);
    // review still rolls the failure up.
    expect(stepDone(status, readiness, [], 0).review).toBe(false);
  });
});

describe("frozen contract — ids, labels, headings, order", () => {
  it("pins the frozen step ids and labels (e2e clicks `Next: {label}`)", () => {
    expect(Object.entries(STEP_LABEL)).toEqual([
      ["environment", "Environment"],
      ["people", "People"],
      ["corp_network", "Network"],
      ["integrations", "Secrets"],
      // Every demo sub-step — labels come from the demo catalog titles.
      ["sealed-box", "The sealed box"],
      ["fail-then-approve", "Fail, then approve"],
      ["held-at-the-door", "Held at the door"],
      ["lines-that-cant-be-crossed", "Lines that can't be crossed"],
      ["denied-however-spelled", "Denied, however you spell it"],
      ["agent-in-the-box", "The agent in the box"],
      ["record-a-policy", "Record a policy"],
      ["once-or-for-good", "Once, or for good"],
      ["write-only-by-design", "Write-only, even for you"],
      ["key-never-in-the-box", "The key that never enters the box"],
      ["authorized-not-issued", "Authorized, not issued"],
      ["rest-api-token", "A bearer token for a real API"],
      ["pat-stdout-only", "A PAT that only ever exists in a pipe"],
      ["ssh-at-the-proxy", "The SSH key that stays at the proxy"],
      ["github-app-broker", "A token the sandbox never even sees"],
      ["sts-fail-closed", "No identity, no credential"],
      // "Code and workspaces" (was "Your work", renamed M-6/QM-8) is
      // `providers` (org policy over git hosts and storage ceilings, before
      // Workspaces per the ORDER test §9.1) then workspaces — the tier-1/2
      // library steps (Directories & repos, Base images) are retired;
      // sources-library.tsx/image-catalog.tsx are gone.
      ["providers", "Providers"],
      ["workspaces", "Workspaces"],
      ["review", "Review"],
    ]);
    expect(STEP_HEADING.environment).toBe("Pick your barrier");
    expect(STEP_HEADING.people).toBe("Who can sign in");
    expect(STEP_HEADING.corp_network).toBe("Network");
    expect(STEP_HEADING.integrations).toBe("Secrets");
  });

  it("pins STEP_ORDER to the phase walk (essentials -> code and workspaces -> finish) — no demos (M-6/D5)", () => {
    expect(STEP_ORDER).toEqual([
      "environment",
      "people",
      "corp_network",
      "integrations",
      "providers",
      "workspaces",
      "review",
    ]);
    expect(STEP_ORDER).toHaveLength(7);
    expect(PHASES.flatMap((p) => p.steps)).toEqual(STEP_ORDER);
    expect(PHASES.find((p) => p.id === "work")?.label).toBe("Code and workspaces");
    // M-6 (D5): a demo is a sandbox run, a user act — the admin funnel walks
    // none of them any more, though the catalog itself (DEMO_STEP_IDS) is
    // unchanged; User Getting Started (member-getting-started.tsx) walks it
    // instead via the same DEMOS/section filter demoStepsIn used here.
    expect(DEMO_STEP_IDS).toEqual(DEMOS.map((d) => d.id));
    expect(STEP_ORDER.some((id) => (DEMO_STEP_IDS as readonly string[]).includes(id))).toBe(false);
  });

  it("corp_network is required, not optional — proof of internet access gates Next", () => {
    expect(OPTIONAL_STEPS.has("corp_network")).toBe(false);
  });

  it("people is required, not optional — it's an explainer, not a task", () => {
    expect(OPTIONAL_STEPS.has("people")).toBe(false);
  });
});

describe("people badge/done", () => {
  it("reads Single-user for local/token/disabled auth and is done on arrival", () => {
    const status = baseStatus({ auth: { mode: "local", local_loopback: false } });
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).people).toEqual({ text: "Single-user", tone: "neutral" });
    expect(stepDone(status, readiness, [], 0).people).toBe(true);
  });

  it("reads Multi-user for sso auth", () => {
    const status = baseStatus({ auth: { mode: "sso", local_loopback: false } });
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).people).toEqual({ text: "Multi-user", tone: "neutral" });
    expect(stepDone(status, readiness, [], 0).people).toBe(true);
  });
});

// stepOrder(status) — the WALK, as opposed to STEP_ORDER's full contract.
// Since M-6 (D5) it walks no demo id at all — PHASES doesn't offer any —
// so its own pin is just that null still returns the full (now demo-free)
// order for the ?step= initializer.
describe("stepOrder — the admin funnel's walk (no demos, since M-6/D5)", () => {
  it("null status (pre-load) returns the FULL order — the ?step= initializer validates against it", () => {
    expect(stepOrder(null)).toEqual(STEP_ORDER);
  });

  it("never contains a demo id, met or not", () => {
    const order = stepOrder(
      baseStatus({ providers: [{ tool: "claude", installed: true }] }),
    );
    for (const id of DEMO_STEP_IDS) expect(order).not.toContain(id);
  });
});

// walkableDemos(status) — the gate that moved WITH the demos to User Getting
// Started (member-getting-started.tsx): the same needsModel/needsSecret
// precondition stepOrder used to filter the admin funnel's walk by.
describe("walkableDemos — conditional demos are offered only once their precondition is met", () => {
  const secretName = DEMOS.find((d) => d.needsSecret)!.needsSecret!;
  const withSecret = (names: string[]) => baseStatus({ secrets: { present: names, github_app: false } });
  const ids = (status: SetupStatus | null) => walkableDemos(status).map((d) => d.id);

  it("null status (not yet loaded) offers nothing", () => {
    expect(walkableDemos(null)).toEqual([]);
  });

  it("drops the needsModel demo without a model and the needsSecret demos without the secret", () => {
    const order = ids(baseStatus());
    expect(order).not.toContain("agent-in-the-box");
    // EVERY needsSecret demo drops — derived, so a new gated demo is covered
    // automatically (was: only the two original ids pinned by hand).
    for (const d of DEMOS.filter((x) => x.needsSecret)) {
      expect(order).not.toContain(d.id);
    }
    // The unconditional demos always stay, in catalog order.
    expect(order).toContain("write-only-by-design");
    expect(order).toContain("record-a-policy");
    expect(order).toEqual(DEMOS.filter((d) => order.includes(d.id)).map((d) => d.id));
  });

  it("restores the granted secrets demos once the secret is stored", () => {
    const order = ids(withSecret([secretName]));
    expect(order).toContain("key-never-in-the-box");
    expect(order).toContain("authorized-not-issued");
    // …and still not the harness demo: a secret is not a model.
    expect(order).not.toContain("agent-in-the-box");
  });

  it("a different secret name doesn't unlock them — the ref is by NAME", () => {
    expect(ids(withSecret(["some-other-key"]))).not.toContain("key-never-in-the-box");
  });

  // Since 0.8 (#548) the server's llm_ready — an enabled model provider
  // serves a harness — is the one model path, in every view: an operator's
  // own CLI login or key is not a model credential for any run.
  it("restores the harness demo once a model provider serves a harness, admin or member", () => {
    expect(ids(baseStatus({ providers: [], llm_ready: true }))).toContain("agent-in-the-box");
    expect(ids(baseStatus({ checks_redacted: true, providers: [], llm_ready: true }))).toContain("agent-in-the-box");
  });

  it("a detected host CLI with no model provider does not restore the harness demo", () => {
    const order = ids(
      baseStatus({ llm_ready: false, providers: [{ tool: "claude", installed: true }] }),
    );
    expect(order).not.toContain("agent-in-the-box");
  });
});

// ceilingNarrows(demo) — pinned to #850's per-demo table (read against the
// shipped default policy): the demos whose inline policy a user's ceiling
// would rewrite (and are therefore HIDDEN from the user's Getting Started,
// per the owner's 2026-09-25 ruling), and the ones it leaves alone.
// github-app-broker is UNTOUCHED here: #850 keeps that demo's github_token
// grant with approval forced on rather than dropping it, so the demo still
// runs — a click of approval, not a narrowed lesson.
describe("ceilingNarrows — the demos a user's ceiling would rewrite (#850)", () => {
  const narrowed = [
    "held-at-the-door",
    "lines-that-cant-be-crossed",
    "denied-however-spelled",
    "record-a-policy",
    "key-never-in-the-box",
    "authorized-not-issued",
    "rest-api-token",
    "pat-stdout-only",
    "ssh-at-the-proxy",
    "sts-fail-closed",
  ];
  const untouched = [
    "sealed-box",
    "fail-then-approve",
    "agent-in-the-box",
    "once-or-for-good",
    "write-only-by-design",
    "github-app-broker",
  ];

  it("covers every catalog demo, split per the #850 table", () => {
    expect([...narrowed, ...untouched].sort()).toEqual(DEMOS.map((d) => d.id).sort());
    expect(DEMOS.filter(ceilingNarrows).map((d) => d.id).sort()).toEqual([...narrowed].sort());
  });
});

describe("corp_network gate — corpNetworkGate drives the footer (head/reason/action), the badge, and stepDone", () => {
  const unset: CorpNetworkState = {
    proxyConfigured: false,
    proxyDetected: false,
    redirectCount: 0,
    probeRunning: false,
    customDraft: "",
    redirectProbes: {},
  };
  const reached: ProxyTestResult = { state: "reached", detail: "Reached … — payloads matched", via: "proxy" };
  const reachedDirect: ProxyTestResult = { state: "reached", detail: "Reached … directly — payloads matched", via: "direct" };
  const blocked: ProxyTestResult = { state: "blocked", detail: "connection refused" };
  const intercepted: ProxyTestResult = { state: "blocked", detail: "something answered", intercepted: true };
  const customPass: ProxyTestResult = { state: "reached", detail: "The request completed", custom: true };
  const noRunner: ProxyTestResult = { state: "no_runner", detail: "no runner configured" };
  const notRun: ProxyTestResult = { state: "not_run", detail: "The probe never ran: run.dispatch: create sandbox failed" };
  const timedOut: ProxyTestResult = {
    state: "timed_out",
    detail: "The probe sandbox started and ran, but the run never reported completion within 90s. sandbox agent status at the deadline: running",
  };
  const bypass: ProxyTestResult = { state: "bypass", detail: "reachable directly too" };

  it("reads 'Untested'/off with the probe action before any probe has run (the default when corpNetwork is omitted)", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    expect(stepBadges(status, readiness, [], 0).corp_network).toEqual({ text: "Untested", tone: "warning" });
    expect(stepDone(status, readiness, [], 0).corp_network).toBe(false);
    expect(corpNetworkGate(unset, [])).toEqual({
      on: false,
      head: T.GATE_HEAD_UNTESTED,
      reason: T.GATE_UNTESTED,
      tone: "warning",
      action: { label: "Test connectivity", kind: "probe" },
    });
  });

  it("a probe in flight locks the gate with its own neutral head — and the badge reads Testing…", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, probeRunning: true };
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: false, head: T.GATE_HEAD_RUNNING, reason: T.GATE_RUNNING, tone: "neutral" });
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({ text: "Testing…", tone: "info" });
  });

  it("a typed custom URL relabels the probe action to 'Test this URL' — the one launch point names what it will try", () => {
    const corpNetwork = { ...unset, proxyProbe: blocked, customDraft: "https://intranet.corp/health" };
    expect(corpNetworkGate(corpNetwork, []).action).toEqual({ label: "Test this URL", kind: "probe_custom" });
    // Whitespace alone is not a URL.
    expect(corpNetworkGate({ ...corpNetwork, customDraft: "   " }, []).action).toEqual({
      label: "Test connectivity",
      kind: "probe",
    });
  });

  it("a detected-but-unconfigured proxy reads 'Detected — not configured' pre-probe (evidence, amber)", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyDetected: true };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Detected — not configured",
      tone: "warning",
    });
  });

  it("blocked locks with its head + sentence + the probe action", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: blocked };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({ text: "Blocked", tone: "warning" });
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
    expect(corpNetworkGate(corpNetwork, [])).toEqual({
      on: false,
      head: T.GATE_HEAD_BLOCKED,
      reason: T.GATE_BLOCKED,
      tone: "warning",
      action: { label: "Test connectivity", kind: "probe" },
    });
  });

  it("intercepted is a blocked FLAVOR rendered apart — its own badge text, head, and instruction", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: intercepted };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Blocked · intercepted",
      tone: "warning",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({
      on: false,
      head: T.GATE_HEAD_INTERCEPTED,
      reason: T.GATE_INTERCEPTED,
      tone: "warning",
      action: { label: "Test connectivity", kind: "probe" },
    });
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
  });

  it("no_runner UNLOCKS Next with a neutral standing note but never earns the checkmark — nothing was proven", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: noRunner };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Untested · no runner",
      tone: "neutral",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: true, head: T.GATE_HEAD_NORUNNER, reason: T.NORUNNER_NOTE, tone: "neutral" });
    // done = gate.on && reached (the mock's own rule): the operator may
    // continue, but the step never claims a proof Wardyn could not collect.
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
    // The bypass holds even with unconfigured/untested redirects sitting there —
    // no_runner means NOTHING on this host can be probed, egress included.
    const redirects: EgressRedirect[] = [{ from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" }];
    expect(corpNetworkGate(corpNetwork, redirects).on).toBe(true);
  });

  it("not_run UNLOCKS Next with a neutral standing note but never earns the checkmark — the probe sandbox never started, nothing was proven", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: notRun };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Untested · probe never ran",
      tone: "neutral",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: true, head: T.GATE_HEAD_NOT_RUN, reason: T.NOT_RUN_NOTE, tone: "neutral" });
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
    // Same reason as no_runner: a launch failure means NOTHING on this host
    // was probed, egress included.
    const redirects: EgressRedirect[] = [{ from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" }];
    expect(corpNetworkGate(corpNetwork, redirects).on).toBe(true);
  });

  it("timed_out UNLOCKS Next with a neutral standing note but never earns the checkmark — the sandbox ran but never reported back, nothing was proven", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: timedOut };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Untested · no report from the sandbox",
      tone: "neutral",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: true, head: T.GATE_HEAD_TIMED_OUT, reason: T.TIMED_OUT_NOTE, tone: "neutral" });
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
    // Same reason as no_runner/not_run: nothing on this host was probed,
    // egress included — a redirect row itself timed_out isn't "untested"
    // either (it's the same structural bypass), so the gate still unlocks.
    const redirects: EgressRedirect[] = [{ from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" }];
    expect(corpNetworkGate(corpNetwork, redirects).on).toBe(true);
    expect(corpNetworkGate({ ...unset, proxyProbe: reached, redirectProbes: { "https://registry.npmjs.org": timedOut } }, redirects).on).toBe(true);
  });

  it("reached + zero redirects is DONE outright — no tab detour; nothing here must be configured", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: reachedDirect };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Reached · direct",
      tone: "success",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: true });
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(true);
  });

  it("a custom-endpoint pass unlocks with its standing note and the weaker info badge — never the success treatment", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: customPass };
    expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({
      text: "Reached · custom endpoint",
      tone: "info",
    });
    expect(corpNetworkGate(corpNetwork, [])).toEqual({ on: true, head: T.GATE_HEAD_CUSTOM_ON, reason: T.GATE_CUSTOM_ON, tone: "neutral" });
    // A custom pass IS reached — it earns the checkmark; the tone and the
    // standing note carry the weaker footing.
    expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(true);
  });

  it("an untested redirect blocks with the prove-them sentence and a Test-the-redirect action (plural label at 2+)", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = { ...unset, proxyProbe: reached, redirectCount: 1 };
    const one: EgressRedirect[] = [{ from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" }];
    expect(stepDone(status, readiness, [], 0, corpNetwork, one).corp_network).toBe(false);
    expect(corpNetworkGate(corpNetwork, one)).toEqual({
      on: false,
      head: T.GATE_HEAD_EGRESS_UNTESTED,
      reason: T.GATE_EGRESS_UNTESTED,
      tone: "warning",
      action: { label: "Test the redirect", kind: "test_redirects" },
    });
    const two: EgressRedirect[] = [...one, { from: "https://pypi.org/simple", to: "https://mirror.corp.internal/pypi" }];
    expect(corpNetworkGate(corpNetwork, two).action).toEqual({ label: "Test all redirects", kind: "test_redirects" });
  });

  it("a redirect whose probe could not run (not_run / no_runner) is not 'untested': nothing on this page can fix it, so the step passes through like the proxy verdict does", () => {
    const one: EgressRedirect[] = [{ from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" }];
    const corpNetwork = { ...unset, proxyProbe: reached, redirectCount: 1, redirectProbes: { "https://registry.npmjs.org": notRun } };
    expect(corpNetworkGate(corpNetwork, one)).toEqual({ on: true });
    const noRunner: ProxyTestResult = { state: "no_runner", detail: "no runner configured, nothing to launch a probe with" };
    expect(corpNetworkGate({ ...corpNetwork, redirectProbes: { "https://registry.npmjs.org": noRunner } }, one)).toEqual({ on: true });
    // Next opens, but the step is not marked done: the redirect is not proven.
    const status = baseStatus();
    expect(stepDone(status, deriveReadiness(status), [], 0, corpNetwork, one).corp_network).toBe(false);
    // A genuinely untested sibling still holds the step.
    const two: EgressRedirect[] = [...one, { from: "https://pypi.org/simple", to: "https://mirror.corp.internal/pypi" }];
    expect(corpNetworkGate(corpNetwork, two).head).toBe(T.GATE_HEAD_EGRESS_UNTESTED);
  });

  it("settings that could not be read hold Next and the badge, whatever was tested before", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    for (const proxyProbe of [reached, notRun]) {
      const corpNetwork = { ...unset, configUnread: true, proxyProbe };
      expect(corpNetworkGate(corpNetwork, [])).toMatchObject({ on: false, head: T.GATE_HEAD_CONFIG_UNREAD });
      expect(stepBadges(status, readiness, [], 0, corpNetwork).corp_network).toEqual({ text: "Settings not loaded", tone: "warning" });
      expect(stepDone(status, readiness, [], 0, corpNetwork).corp_network).toBe(false);
    }
  });

  it("failing rows are NAMED, all at once, with an Open-Egress action — a bypassed and a blocked redirect both count", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const corpNetwork = {
      ...unset,
      proxyProbe: reached,
      redirectCount: 2,
      redirectProbes: { "https://registry.npmjs.org": bypass, "https://pypi.org/simple": blocked },
    };
    const redirects: EgressRedirect[] = [
      { from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" },
      { from: "https://pypi.org/simple", to: "https://mirror.corp.internal/pypi" },
    ];
    expect(stepDone(status, readiness, [], 0, corpNetwork, redirects).corp_network).toBe(false);
    const g = corpNetworkGate(corpNetwork, redirects);
    expect(g.head).toBe(T.GATE_HEAD_EGRESS_FAILING);
    expect(g.reason).toBe(
      "Fix https://registry.npmjs.org and https://pypi.org/simple above — every configured redirect must prove reached before this step hands off. Or remove the rows.",
    );
    expect(g.action).toEqual({ label: "Open Egress redirection", kind: "open_egress" });
    // UI-SETUP-6: the badge counting configured (not proven) redirects would
    // read "Reached · proxy + 2 redirects" in success tone right beside a
    // gate that's locked on those exact two rows — an operator scanning the
    // rail (the rail's whole job) would conclude the opposite of the truth.
    // No "+ N redirects" clause at all until every configured row proves it.
    expect(stepBadges(status, readiness, [], 0, corpNetwork, redirects).corp_network).toEqual({
      text: "Reached · proxy",
      tone: "success",
    });
  });

  // UI-SETUP-13: off the egress tab, "Open Egress redirection" navigates
  // there and is worth offering. Already on it, the identical click does
  // nothing — no navigation, no state change — because the operator is
  // looking straight at the rows the reason names; the panel's own "Test
  // all"/remove/edit controls are the real recovery.
  it("the failing-redirect action drops out once the egress tab is already showing — no dead click", () => {
    const corpNetwork = {
      ...unset,
      proxyProbe: reached,
      redirectCount: 2,
      redirectProbes: { "https://registry.npmjs.org": bypass, "https://pypi.org/simple": blocked },
    };
    const redirects: EgressRedirect[] = [
      { from: "https://registry.npmjs.org", to: "https://mirror.corp.internal" },
      { from: "https://pypi.org/simple", to: "https://mirror.corp.internal/pypi" },
    ];
    const onEgress = corpNetworkGate(corpNetwork, redirects, "egress");
    expect(onEgress.head).toBe(T.GATE_HEAD_EGRESS_FAILING);
    expect(onEgress.action).toBeUndefined();
    // On the proxy tab (or the default, untouched call) the real fix-it
    // navigation still renders.
    expect(corpNetworkGate(corpNetwork, redirects, "proxy").action).toEqual({
      label: "Open Egress redirection",
      kind: "open_egress",
    });
    expect(corpNetworkGate(corpNetwork, redirects).action).toEqual({
      label: "Open Egress redirection",
      kind: "open_egress",
    });
  });

  // The mock's own self-contradiction (prose says "proxy + 3 redirects" but
  // renders a 4-entry fixture) — the badge must derive the count from the
  // data, never a fixed word, so this reads "+ 4 redirects" here.
  it("derives the redirect count from the data — Reached · proxy + 4 redirects once every one reaches, not a stale '3'", () => {
    const status = baseStatus();
    const readiness = deriveReadiness(status);
    const froms = ["a.example.com", "b.example.com", "c.example.com", "d.example.com"];
    const redirects: EgressRedirect[] = froms.map((from) => ({ from, to: `${from}.mirror.corp.internal` }));
    const corpNetwork: CorpNetworkState = {
      ...unset,
      proxyProbe: reached,
      proxyConfigured: true,
      redirectCount: 4,
      redirectProbes: Object.fromEntries(froms.map((f) => [f, reached])),
    };
    expect(stepBadges(status, readiness, [], 0, corpNetwork, redirects).corp_network).toEqual({
      text: "Reached · proxy + 4 redirects",
      tone: "success",
    });
    expect(stepDone(status, readiness, [], 0, corpNetwork, redirects).corp_network).toBe(true);
  });
});

describe("review gate — the BARRIER is the only hard requirement; a model is optional", () => {
  it("barrier-only host (no model): review already claims launch-readiness", () => {
    // backend ready=true is barrier-only (setup.go); no model connected — and that
    // is enough: a plain governed run / interactive run needs no model.
    const status = baseStatus({ ready: true });
    const r = deriveReadiness(status);
    const badges = stepBadges(status, r, [], 0);
    expect(badges.review).toEqual({ text: "Ready to launch", tone: "success" });
    expect(stepDone(status, r, [], 0).review).toBe(true);
  });

  it("no barrier: review nudges to set up the barrier first (the one requirement)", () => {
    const status = baseStatus({ ready: false, runner: { driver: "none", confinement_classes: [] } });
    const r = deriveReadiness(status);
    const badges = stepBadges(status, r, [], 0);
    expect(badges.review).toEqual({ text: "Set up the barrier first", tone: "neutral" });
    expect(stepDone(status, r, [], 0).review).toBe(false);
  });

  // The confinement_floor check stays a `warn` (by design — profile/stored-
  // policy runs are unaffected, so `fail` would be dishonest), but "Ready to
  // launch" over-claims while the default policy 422s every run that doesn't
  // pin one. `ready` itself is untouched (barrier-only, 4 other consumers
  // read it that way) — only the badge changes.
  it("a standing confinement-floor warning keeps Review honest, without touching `ready`", () => {
    const status = baseStatus({
      ready: true,
      checks: [{ id: "confinement_floor", label: "Confinement floor", status: "warn", detail: "floor exceeds this runner" }],
    });
    const r = deriveReadiness(status);
    const badges = stepBadges(status, r, [], 0);
    expect(badges.review).toEqual({ text: "Ready, except the default policy", tone: "warning" });
    // `ready` (the barrier signal) still says yes — only this badge disagrees.
    expect(r.ready).toBe(true);
    expect(stepDone(status, r, [], 0).review).toBe(true);
  });

  it("a connected model is a bonus, not a gate: same success texts as barrier-only", () => {
    const status = baseStatus({
      ready: true,
      secrets: { present: ["anthropic-api-key"], github_app: false },
    });
    const r = deriveReadiness(status);
    const badges = stepBadges(status, r, [], 1);
    expect(badges.review).toEqual({ text: "Ready to launch", tone: "success" });
    expect(stepDone(status, r, [], 1).review).toBe(true);
  });

  it("integrations step is Optional (neutral), never a 'Needs setup' warning, with nothing connected", () => {
    const status = baseStatus({ ready: true });
    const r = deriveReadiness(status);
    expect(stepBadges(status, r, [], 0).integrations).toEqual({ text: "Optional", tone: "neutral" });
  });
});
