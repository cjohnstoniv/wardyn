/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { SetupStatus } from "../../../lib/types";


// api is mocked module-wide (by resolved path), which also covers the wizard's
// (../new-run/wizard.tsx) and NewRunDialog's own "../../../lib/api" imports —
// they resolve to the same physical module from a sibling directory at the
// same depth.
const getSetupStatusMock = vi.fn();
const listSecretsMock = vi.fn();
const setSecretMock = vi.fn();
const healthMock = vi.fn();
const listWorkspacesMock = vi.fn();
const getSiteConfigMock = vi.fn();
const putSiteConfigMock = vi.fn();
const testProxyMock = vi.fn();
const testRedirectMock = vi.fn();

// SetupScreen's tree spans the setup/secrets/health/workspaces/policies/
// runs/integrations domains (orchestrator + NewRunDialog + step bodies, incl.
// the embedded IntegrationsScreen); mock each.
const completeOnboardingMock = vi.fn(async () => {});
vi.mock("../../../lib/api/setup", () => ({
  setup: {
    getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a),
    completeOnboarding: () => completeOnboardingMock(),
  },
}));
vi.mock("../../../lib/api/secrets", () => ({
  secrets: {
    listSecrets: (...a: unknown[]) => listSecretsMock(...a),
    setSecret: (...a: unknown[]) => setSecretMock(...a),
  },
}));
vi.mock("../../../lib/api/health", () => ({
  health: {
    health: (...a: unknown[]) => healthMock(...a),
    // The orchestrator's own count derivation AND the embedded IntegrationsScreen
    // (its own independent fetch) both GET the site config — default to the
    // unconfigured zero value.
    getSiteConfig: (...a: unknown[]) => getSiteConfigMock(...a),
    // #484's People-step help card reads the same document with its ETag.
    getSiteConfigSnapshot: () => getSiteConfigMock().then((siteConfig: unknown) => ({ siteConfig, etag: null })),
    putSiteConfig: (...a: unknown[]) => putSiteConfigMock(...a),
    // Corporate network's connectivity gate (corp-network-step.tsx) — the
    // walkthroughs below aren't testing the gate itself, so they clear it with
    // one Test-proxy click against the no_runner default (see beforeEach).
    testProxy: (...a: unknown[]) => testProxyMock(...a),
    testRedirect: (...a: unknown[]) => testRedirectMock(...a),
  },
}));
vi.mock("../../../lib/api/workspaces", () => ({
  workspaces: { listWorkspaces: (...a: unknown[]) => listWorkspacesMock(...a), createWorkspace: vi.fn() },
}));
vi.mock("../../../lib/api/policies", () => ({
  policies: { listPolicies: () => Promise.resolve([]), createPolicy: vi.fn() },
}));
// The Workspaces step's user-drives card summarises GET /drives (the card is SUPER-only,
// and this suite runs on the operator-context's fail-open default).
const getDrivesMock = vi.fn();
vi.mock("../../../lib/api/drives", () => ({
  drives: { getDrives: (...a: unknown[]) => getDrivesMock(...a) },
}));
// The `providers` step's own card (setup/providers-card.tsx) and the
// orchestrator's providerCount both GET /workspace-providers — legacy open
// mode (zero rows) by default, like the other unconfigured fixtures above.
const getWorkspaceProvidersMock = vi.fn();
vi.mock("../../../lib/api/providers", () => ({
  providers: { getWorkspaceProviders: (...a: unknown[]) => getWorkspaceProvidersMock(...a) },
}));
vi.mock("../../../lib/api/runs", () => ({
  // The demo step's useDemoRuns calls getRun (reload re-attach) + killRun (end) in
  // addition to createRunWire; stub all three so the lazily-loaded step mounts cleanly.
  runs: { createRunWire: vi.fn(), getRun: vi.fn(), killRun: vi.fn() },
}));
// The connection step's cards derive from the SetupStatus/site-config/secrets
// mocks above — there is no separate GET /integrations fetch to stub any more
// (genericIntegrationsApi went with the catalog page it served).
// The Demos step embeds AttachTerminal (xterm) + LiveApprovals; neither renders in
// jsdom. Stub them to trivial nodes so the step's body mounts without a real PTY.
vi.mock("../../attach-terminal", () => ({
  AttachTerminal: () => null,
}));
vi.mock("../../wardyn/live-approvals", () => ({
  LiveApprovals: () => null,
}));
// Finish's "Switch to user view" flips an SSO session's view itself.
const switchViewMock = vi.fn(async (..._a: unknown[]) => {});
vi.mock("../../wardyn/console-view", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../wardyn/console-view")>()),
  switchView: (...a: unknown[]) => switchViewMock(...a),
}));


import { SetupScreen, setupDismissed, dismissSetup } from "./setup-screen";
import { baseStatus as sharedBaseStatus } from "../../../lib/test-fixtures";
import { DRIVES } from "../../../lib/user-drives-copy";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";
import { MEMBER_GETTING_STARTED } from "../../wardyn/copy/getting-started";
import { NO_BARRIER } from "../../wardyn/copy/run-clone";


// The Integrations step embeds IntegrationsScreen, and its own "Manage in
// Integrations" link both call useNavigate() — every render needs a Router
// ancestor now (react-router throws without one), which SetupScreen didn't
// require before this step existed.
function renderScreen(ui: Parameters<typeof render>[0], route = "/setup") {
  return render(<MemoryRouter initialEntries={[route]}>{ui}</MemoryRouter>);
}

// E2 provenance is additive/optional. The substrate map (in the shared default)
// names the concrete runtime each LIVE tier runs as; ready barrier cards render
// it. This suite's own pin is its `checks` array (gvisor/loopback/kvm/macos-kvm),
// reused across the review-step assertions below. loopback carries `blocking:
// true` on purpose — #161's own motivating case, a blocking WARN, so Review's
// "Blocking" group is proven by `blocking`, not by grade; kvm's `fail` has no
// `blocking` and lands under "Worth a look" for the same reason.
function baseStatus(overrides: Partial<SetupStatus> = {}): SetupStatus {
  return sharedBaseStatus({
    checks: [
      { id: "gvisor", label: "gVisor runtime", status: "ok", detail: "runsc detected" },
      { id: "loopback", label: "Loopback bind", status: "warn", detail: "bound to 0.0.0.0", blocking: true },
      { id: "kvm", label: "/dev/kvm", status: "fail", detail: "missing", fix: "enable virtualization" },
      { id: "macos-kvm", label: "macOS note", status: "info", detail: "CC3 unavailable on macOS" },
    ],
    ...overrides,
  });
}

// One enabled model provider serving a harness — what the server's llm_ready counts.
const MODEL_PROVIDER = { id: "corp", kind: "custom_endpoint", harnesses: ["claude-code"], host: "gw.corp.example" };

describe("setupDismissed()/dismissSetup() — localStorage flag", () => {
  beforeEach(() => localStorage.clear());

  it("round-trips through localStorage", () => {
    expect(setupDismissed()).toBe(false);
    dismissSetup();
    expect(setupDismissed()).toBe(true);
  });
});

// 20s suite default, not vitest's 5s: every test here renders the full SetupScreen
// (a heavy tree) and several walk multiple funnel steps with real user-event
// clicks and lazily-loaded step bodies. They run 1.5-4.5s locally but flake
// against the 5s default on a loaded CI runner — the walks are the point of the
// tests, so give the whole suite headroom rather than chasing individual timeouts.
describe("SetupScreen", { timeout: 20_000 }, () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 });

  beforeEach(() => {
    localStorage.clear();
    completeOnboardingMock.mockClear();
    switchViewMock.mockReset().mockResolvedValue(undefined);
    getSetupStatusMock.mockReset().mockResolvedValue(baseStatus());
    listSecretsMock.mockReset().mockResolvedValue([]);
    setSecretMock.mockReset().mockResolvedValue(undefined);
    healthMock.mockReset().mockResolvedValue({ confinement_classes: ["CC1", "CC2"] });
    // The Workspaces step fetches the onboarded list on mount; without this reset an
    // unmocked vi.fn() returns undefined and .then(setWorkspaces) throws.
    listWorkspacesMock.mockReset().mockResolvedValue([]);
    // The orchestrator's own SiteConfig read AND the embedded IntegrationsScreen's
    // independent one both GET on mount (unconfigured zero value by default).
    getSiteConfigMock.mockReset().mockResolvedValue({});
    putSiteConfigMock.mockReset().mockResolvedValue({ siteConfig: {}, danglingSecretRefs: [], onboardingCompletedAtIgnored: false, appliesFrom: "", sourcesNoLongerAdmitted: null }); // F6-F6: SiteConfigSaveResult, not void
    getDrivesMock
      .mockReset()
      .mockResolvedValue({ drives: [], grants: [], host_roots_configured: false, runner_target: "docker" });
    // The `providers` step's own card and the orchestrator's providerCount
    // both GET /workspace-providers — legacy open mode (zero rows) by default.
    getWorkspaceProvidersMock.mockReset().mockResolvedValue({ providers: {}, etag: null });
    // no_runner (this suite mocks no real sandbox runner) is the honest,
    // non-blocking default — see clearCorpNetworkGate for why that's the
    // right fixture for walkthroughs that aren't testing the gate itself.
    testProxyMock.mockReset().mockResolvedValue({ state: "no_runner", detail: "no runner configured, nothing to launch a probe with" });
    testRedirectMock.mockReset().mockResolvedValue({ state: "no_runner", detail: "no runner configured, nothing to launch a probe with" });
  });

  // Corporate network (steps.ts's corpNetworkGate) now requires proof
  // of connectivity before Next unlocks. no_runner is the ONE honest bypass —
  // Wardyn can't probe in this jsdom suite anyway — so a single Test-proxy
  // click clears the gate for every walkthrough below that isn't exercising
  // the gate itself (that coverage lives in corp-network-step.test.tsx and
  // setup-layout.test.tsx).
  // …and steps through the Egress redirection tab: the forward walk passes
  // THROUGH it (navigation, not a gate), so after this helper a single
  // "Next:" click advances to Integrations.
  const clearCorpNetworkGate = async () => {
    await user.click(screen.getByRole("button", { name: /^test connectivity$/i }));
    await screen.findByText(/can.t test here/i);
    await user.click(screen.getByRole("button", { name: /^next: egress redirection$/i }));
    await screen.findByText(/nothing redirected on this host/i);
  };

  // A 5xx or a 404 lands the same made-up status, and either is an answer: the page says the check failed.
  it("a failed setup status read: says the check failed + Re-check, never the no-runner danger card", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({
        unreachable: true,
        ready: true,
        runner: { driver: "none", confinement_classes: [] },
        has_runs: false,
      }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);

    expect(await screen.findByText(MEMBER_GETTING_STARTED.UNREACHABLE_TITLE)).toBeInTheDocument();
    expect(screen.getByText(/The setup status request failed, so nothing on this page would be accurate\./)).toBeInTheDocument();
    expect(screen.queryByText(/couldn.t reach/i)).toBeNull();
    expect(screen.getByRole("button", { name: /re-check/i })).toBeInTheDocument();
    // None of the step machinery renders from the made-up fields.
    expect(screen.queryByText(/no sandbox runner/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: /pick your barrier/i })).not.toBeInTheDocument();
  });

  // #213 — the counter counts only what BLOCKS a run. The walk via the
  // footer's Next/Back is now the four required steps
  // [environment, people, corp_network, review] — Secrets, the ten demos,
  // Workspace providers and Workspaces are OFF that walk entirely, reached
  // only from the rail or Review's own optional lists (see the next test).
  it("walks the four required steps via Next/Back, and bounds hold at both ends", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />);

    // environment (first) step — barrier-led; the tier cards render, the
    // cross-cutting checks do NOT (they moved to the Review step).
    expect(await screen.findByRole("heading", { name: /pick your barrier/i })).toBeInTheDocument();
    expect(screen.getByText("Fence")).toBeInTheDocument();
    expect(screen.queryByText("gVisor runtime")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^back$/i })).toBeDisabled();
    expect(screen.getByText("Step 1 of 4")).toBeInTheDocument();

    // People directly follows Environment — a pure explainer, done on
    // arrival, with no gate of its own.
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    expect(await screen.findAllByText("Single-user")).not.toHaveLength(0);
    expect(screen.getByText("Step 2 of 4")).toBeInTheDocument();

    // Corporate network directly follows People (the order itself is the
    // fix for "blocked network reads as bad credential" — see steps.ts).
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    expect(await screen.findByRole("heading", { name: /^network$/i })).toBeInTheDocument();
    expect(screen.getByText("Step 3 of 4")).toBeInTheDocument();
    await clearCorpNetworkGate();

    // Next now goes STRAIGHT to Review — Secrets/Providers/Workspaces/the
    // demos are no longer counted or stepped through on this walk (#213).
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    expect(await screen.findByRole("heading", { name: /review readiness/i })).toBeInTheDocument();
    expect(screen.getByText("gVisor runtime")).toBeInTheDocument();
    expect(screen.getByText("Step 4 of 4")).toBeInTheDocument();

    // Review is the last required step: no more Next, and no launch CTA of
    // its own.
    expect(screen.queryByRole("button", { name: /^next:/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: /launch your first run/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /finish setup/i })).toBeInTheDocument();

    // Back from Review returns to Network — the previous REQUIRED step, not
    // whatever optional step used to sit between them.
    await user.click(screen.getByRole("button", { name: /^back$/i }));
    expect(await screen.findByRole("heading", { name: /^network$/i })).toBeInTheDocument();
  });

  // #214 — Setup cannot finish on a host with no barrier: the SAME fact
  // (readiness.barrierReady) that disables New Run's own Launch button also
  // disables Finish setup, with the reason stated beside it and a route back
  // to the Environment step — never a tooltip on the disabled button.
  it("#214: Finish setup is disabled with a stated reason on a host with no barrier", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ runner: { driver: "docker", confinement_classes: [] } }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByRole("heading", { name: /pick your barrier/i });
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    await screen.findByRole("heading", { name: /^network$/i });
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    await screen.findByRole("heading", { name: /review readiness/i });

    const finishButton = screen.getByRole("button", { name: /finish setup/i });
    expect(finishButton).toBeDisabled();
    expect(screen.getByText(NO_BARRIER.FINISH_GATE_HEAD)).toBeInTheDocument();
    expect(screen.getByText(/wardyn confines every run/i)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /set up a barrier/i })).toHaveAttribute(
      "href",
      "/setup?step=environment",
    );
  });

  // #1328 review F2 — the funnel mounts at EITHER /setup or /admin/setup
  // (App.tsx's RequireSetup sends a gated admin to the latter); the gate's
  // link is RELATIVE (`?step=environment`, resolved against whichever base
  // is already current) precisely so it can never itself drop an admin out
  // of the Admin view. An absolute `/setup?step=environment` link — what
  // this test would have pinned before the fix — resolves to the WRONG
  // path here: it would send the admin to a switch-view interstitial or a
  // refusal instead of back to this same funnel's own Environment step
  // (console-view.tsx's viewVerdict).
  it("#1328 F2: the Finish-setup gate's link stays under /admin/setup when the funnel is mounted there", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ runner: { driver: "docker", confinement_classes: [] } }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />, "/admin/setup");
    await screen.findByRole("heading", { name: /pick your barrier/i });
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i }));
    await screen.findByRole("heading", { name: /^network$/i });
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    await screen.findByRole("heading", { name: /review readiness/i });

    expect(screen.getByRole("button", { name: /finish setup/i })).toBeDisabled();
    expect(screen.getByRole("link", { name: /set up a barrier/i })).toHaveAttribute(
      "href",
      "/admin/setup?step=environment",
    );
  });

  // The same coverage the old linear walk gave each optional step — reached
  // from the rail now, since Next no longer passes through any of them.
  // M-6 (D5) moved every demo out of this funnel entirely (see
  // member-getting-started.test.tsx for their new coverage), so this walk
  // covers only the three real optional-config steps now.
  it("reaches every optional step from the rail, each with the optional-step footer, none on the required walk", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await screen.findByRole("heading", { name: /^network$/i });
    await clearCorpNetworkGate();

    // The one "Setup steps" nav is the rail (#2844).
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const nav = navs[navs.length - 1];

    // Secrets — folds in the model/SCM-host picker.
    await user.click(within(nav).getByRole("button", { name: /^secrets/i }));
    expect(await screen.findByRole("heading", { name: /^secrets$/i })).toBeInTheDocument();
    // Its footer is the optional-step pair, never a numbered Next.
    expect(screen.queryByRole("button", { name: /^next:/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^back to required steps$/i })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^done with this one$/i })).toBeInTheDocument();

    // No demo is offered by this rail any more (M-6/D5) — not even the
    // TEACH+GATE one, which used to stay reachable with a disabled Start
    // regardless of readiness.
    expect(within(nav).queryByRole("button", { name: /^the sealed box/i })).not.toBeInTheDocument();
    expect(within(nav).queryByRole("button", { name: /a token the sandbox never even sees/i })).not.toBeInTheDocument();
    expect(within(nav).queryByRole("button", { name: /the agent in the box/i })).not.toBeInTheDocument();
    expect(screen.queryByText(/demos/i)).not.toBeInTheDocument();

    // Workspace providers — its body is the card, zero teal.
    await user.click(within(nav).getByRole("button", { name: /^providers/i }));
    expect(await screen.findByTestId("providers-card")).toBeInTheDocument();

    // …then Workspaces (AddWorkspaceDialog + a simple list) plus the
    // user-drives card under it — persistent storage gets no step of its
    // own, so this card is the ONLY place the funnel mentions it. Same
    // component as Settings' fifth card.
    await user.click(within(nav).getByRole("button", { name: /^workspaces/i }));
    expect(await screen.findByText(/never a raw host path/i)).toBeInTheDocument();
    expect(await screen.findByTestId("user-drives-card")).toBeInTheDocument();
    expect(screen.getByText(DRIVES.CARD_EMPTY)).toBeInTheDocument();
  });

  // The gate itself, wired end to end through the real orchestrator — the unit
  // coverage for each rule lives in steps.test.ts (corpNetworkGate) and
  // corp-network-step.test.tsx (the step body reporting upward); this proves
  // setup-screen.tsx actually connects them.
  // ?step= deep link: the Integrations page's proxy banner hands off to
  // Corporate network with it, now that the step is the only place a proxy is
  // configured (see integrations-screen.tsx's "Open Corporate network").
  it("opens the step named by ?step=, and ignores a bogus one rather than blowing up", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=corp_network");
    expect(await screen.findByRole("heading", { name: /^network$/i })).toBeInTheDocument();

    cleanup();
    renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=not-a-step");
    expect(await screen.findByRole("heading", { name: /pick your barrier/i })).toBeInTheDocument();
  });

  // A deep link past corp_network is the same click-past the rail
  // guards — a bookmarked/pasted `?step=` must not skip the mandatory proof
  // any more than a rail click can. Once status (and so the gate) loads, an
  // over-reaching initial step gets pulled back to corp_network.
  it("a ?step= deep link past the unproven corp_network gate is corrected back to it", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=integrations");
    expect(await screen.findByRole("heading", { name: /^network$/i })).toBeInTheDocument();
  });

  // M-6 (D5): every demo left this funnel for User Getting Started
  // (member-getting-started.test.tsx now owns their walkable/gated
  // coverage). A demo id is no longer a real step here at all — the old
  // "crossing gate exemption for a demo link" and "needsSecret demo
  // re-corrects to the nearest surviving step" describe blocks tested
  // exactly that carve-out, which retired with the demos themselves. What's
  // left to prove at this layer is the ordinary case every other bogus
  // `?step=` id already gets (see "opens the step named by ?step=" above):
  // a demo id validates against nothing in stepOrder any more, so it falls
  // back to the funnel's first step, same as any other unknown id — never a
  // 500, never a stuck deep link.
  it("a ?step=<demo> deep link is just another unknown id now — falls back to the first step", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=sealed-box");
    expect(await screen.findByRole("heading", { name: /pick your barrier/i })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: /the sealed box/i })).not.toBeInTheDocument();
  });

  // loadSecrets must be folded into the SAME recheck every "Re-check" here
  // calls, or the Integrations rail badge can't see a secret added/deleted
  // in the embedded step until a reload — and the PRESS forces a host
  // re-detect the MOUNT must not.
  it("Re-check re-fetches secret names and forces a host re-detect; the mount fetch does neither", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    expect(listSecretsMock).toHaveBeenCalledTimes(1); // the mount-time fetch
    expect(getSetupStatusMock.mock.calls[0][0]?.recheck).toBeFalsy();
    // U2-02: and no "checked" stamp — the mount read is answered from the memo.
    expect(screen.queryByText(/checked/i)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^re-check$/i }));
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalledTimes(2));
    expect(listSecretsMock).toHaveBeenCalledTimes(2);
    expect(getSetupStatusMock.mock.calls[1][0]).toEqual({ recheck: true });
    // R-09: that forced read returned the SAME host_proxy — what a wedged host
    // gives once hostProxyRecheck's 2s wait expires. Forcing is not proof.
    expect(screen.queryByText(/checked/i)).not.toBeInTheDocument();
    const found = { value: "http://p:3128", source: "env", has_credentials: false };
    getSetupStatusMock.mockResolvedValue(baseStatus({ host_proxy: { has_credentials: false, http_proxy: found } }));
    await user.click(screen.getByRole("button", { name: /^re-check$/i }));
    await waitFor(() => expect(screen.getByText(/checked just now/i)).toBeInTheDocument());
  });

  // Phase 5 — the People step: renders with its label/heading, its badge reads
  // the deployment mode, and it's done on arrival (an explainer, not a task).
  describe("People step", () => {
    it("renders the label, heading and Single-user badge, and is done on arrival", async () => {
      renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=people");
      // Exactly ONE "Who can sign in" heading: the page heading (STEP_HEADING)
      // carries it and the DeploymentStep's card deliberately has no title, so
      // assistive tech never hears the same name twice at the same level.
      expect(await screen.findAllByRole("heading", { name: /who can sign in/i })).toHaveLength(1);

      const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
      const nav = within(navs[navs.length - 1]);
      const btn = nav.getByRole("button", { name: /^people/i });
      expect(within(btn).getByText("Single-user")).toBeInTheDocument();
      // done.people === true: the checkmark renders on arrival, no action taken.
      expect(btn.querySelector("svg.lucide-check")).toBeInTheDocument();
    });

    // 0.8.6 ppl-p2 (mock M12): both modes point at the admin People page.
    it("links to the admin People page in single-user mode", async () => {
      renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=people");
      const link = await screen.findByRole("link", { name: "Manage people any time under People in the admin view." });
      expect(link).toHaveAttribute("href", "/admin/people");
    });

    it("links to the admin People page in multi-user mode, beside the access panel", async () => {
      getSetupStatusMock.mockResolvedValue(baseStatus({ auth: { mode: "sso", local_loopback: false } }));
      renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=people");
      const link = await screen.findByRole("link", { name: "Manage people any time under People in the admin view." });
      expect(link).toHaveAttribute("href", "/admin/people");
    });

    // Negative control: sso reads Multi-user, not Single-user, on the same step.
    it("reads Multi-user when auth.mode is sso", async () => {
      getSetupStatusMock.mockResolvedValue(baseStatus({ auth: { mode: "sso", local_loopback: false } }));
      renderScreen(<SetupScreen onDone={() => {}} />, "/setup?step=people");
      expect(await screen.findAllByText("Multi-user")).not.toHaveLength(0);
      expect(screen.queryAllByText("Single-user")).toHaveLength(0);
    });
  });

  it("the connection step renders the shared cards (not the old catalog) and the rail badge counts a connection", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ llm_ready: true, model_providers: [MODEL_PROVIDER] }));
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");

    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    // #213 — Secrets is off the required walk; reach it from the rail.
    const navsInit = screen.getAllByRole("navigation", { name: /setup steps/i });
    await user.click(within(navsInit[navsInit.length - 1]).getByRole("button", { name: /^secrets/i }));
    expect(
      await screen.findByRole("heading", { name: /^secrets$/i }),
    ).toBeInTheDocument();
    // Neither the deleted /integrations catalog nor the retired Model
    // provider card.
    expect(screen.queryByRole("heading", { name: "Model provider" })).not.toBeInTheDocument();
    expect(screen.queryByText(/set up as model providers/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("radiogroup", { name: /git host/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /add integration/i })).not.toBeInTheDocument();
    // The one "Setup steps" nav is the rail (#2844).
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const nav = navs[navs.length - 1];
    const btn = within(nav).getByRole("button", { name: /^secrets/i });
    expect(await within(btn).findByText("Ready · 1 connected")).toBeInTheDocument();
  });

  // #1421 — the count is the server's model-provider truth. An operator key a
  // status still lists is no model path (#548), so it must not earn the badge.
  it("the badge ignores stale model-key secrets — they are no model provider", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ secrets: { present: ["anthropic-api-key", "openai-api-key"], github_app: false } }),
    );
    listSecretsMock.mockResolvedValue(["anthropic-api-key", "openai-api-key"]);
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();

    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const btn = within(navs[navs.length - 1]).getByRole("button", { name: /^secrets/i });
    expect(await within(btn).findByText("Optional")).toBeInTheDocument();
    expect(within(btn).queryByText(/connected/)).not.toBeInTheDocument();
  });

  it("a disabled model provider earns no badge even when llm_ready", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ llm_ready: true, model_providers: [{ ...MODEL_PROVIDER, disabled: true }] }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();

    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const btn = within(navs[navs.length - 1]).getByRole("button", { name: /^secrets/i });
    expect(await within(btn).findByText("Optional")).toBeInTheDocument();
  });

  // The step is two cards, Model provider and Git host — the catalog for
  // GENERIC categories (package feeds, registries, cloud, data, MCP, work
  // tracking, observability, other) is gone, so a stored generic row must
  // NOT earn the badge for something the step cannot configure.
  it("the badge ignores a generic-kind row — the step configures model + git host only", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ integrations: [{ id: "jira-1", kind: "jira", name: "Jira" }] }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();

    // The one "Setup steps" nav is the rail (#2844).
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const nav = navs[navs.length - 1];
    const btn = within(nav).getByRole("button", { name: /^secrets/i });
    expect(await within(btn).findByText("Optional")).toBeInTheDocument();
    expect(within(btn).queryByText(/connected/)).not.toBeInTheDocument();
  });

  // A failed refresh after a good read is "unknown", not "zero": the rail keeps the last count.
  it("the Providers badge keeps its count when a later read fails", async () => {
    getWorkspaceProvidersMock
      .mockReset()
      .mockResolvedValueOnce({ providers: { git: [{ id: "git-1", host: "git.example.com", disabled: false }] }, etag: null })
      .mockRejectedValue(new Error("boom"));
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const rail = within(navs[navs.length - 1]);
    const btn = rail.getByRole("button", { name: new RegExp(`^${PROVIDERS.STEP_LABEL}`) });
    expect(await within(btn).findByText(PROVIDERS.STEP_BADGE_READY(1))).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /^re-check$/i }));
    await waitFor(() => expect(getWorkspaceProvidersMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalledTimes(2));
    expect(within(btn).getByText(PROVIDERS.STEP_BADGE_READY(1))).toBeInTheDocument();
  });

  it("the Providers badge says unavailable, not Skipped, when no read has worked yet, and clears when one does", async () => {
    getWorkspaceProvidersMock
      .mockReset()
      .mockRejectedValueOnce(new Error("boom"))
      .mockResolvedValue({ providers: { git: [{ id: "git-1", host: "git.example.com", disabled: false }] }, etag: null });
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const rail = within(navs[navs.length - 1]);
    const btn = rail.getByRole("button", { name: new RegExp(`^${PROVIDERS.STEP_LABEL}`) });
    // Visit Providers and move on with the first read failed: a visited, unconfigured step would read "Skipped".
    await user.click(btn);
    await screen.findByRole("heading", { name: PROVIDERS.STEP_HEADING });
    await user.click(rail.getByRole("button", { name: /^secrets/i }));
    await screen.findByRole("heading", { name: /^secrets$/i });
    expect(await within(btn).findByText("Unavailable · re-check")).toBeInTheDocument();
    expect(within(btn).queryByText("Skipped")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /^re-check$/i }));
    expect(await within(btn).findByText(PROVIDERS.STEP_BADGE_READY(1))).toBeInTheDocument();
  });

  it("the Providers badge keeps Skipped when a read confirmed an empty list and a later refresh fails", async () => {
    getWorkspaceProvidersMock
      .mockReset()
      .mockResolvedValueOnce({ providers: {}, etag: null })
      .mockRejectedValue(new Error("boom"));
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
    const rail = within(navs[navs.length - 1]);
    const btn = rail.getByRole("button", { name: new RegExp(`^${PROVIDERS.STEP_LABEL}`) });
    await user.click(btn);
    await screen.findByRole("heading", { name: PROVIDERS.STEP_HEADING });
    await user.click(rail.getByRole("button", { name: /^secrets/i }));
    await screen.findByRole("heading", { name: /^secrets$/i });
    expect(await within(btn).findByText("Skipped")).toBeInTheDocument();

    const readsBefore = getWorkspaceProvidersMock.mock.calls.length;
    await user.click(screen.getByRole("button", { name: /^re-check$/i }));
    await waitFor(() => expect(getWorkspaceProvidersMock.mock.calls.length).toBeGreaterThan(readsBefore));
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalledTimes(2));
    expect(within(btn).getByText("Skipped")).toBeInTheDocument();
    expect(within(btn).queryByText("Unavailable · re-check")).not.toBeInTheDocument();
  });
});
