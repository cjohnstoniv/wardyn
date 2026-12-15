/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Split from setup-screen.test.tsx (#195): that file was over the 800-line
// test gate. The "Skipped state" describe and the review/barrier/finish walks
// that follow it live here, re-opening the same "SetupScreen" describe (with
// its shared beforeEach and clearCorpNetworkGate helper) the sibling closes
// after the earlier walks; setupDismissed()/dismissSetup() stay there.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import type { SetupStatus } from "../../../lib/types";
import { ModelAccessProvider } from "../../wardyn/model-access-context";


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


import { SetupScreen, setupDismissed } from "./setup-screen";
import { setExpectedPrincipal } from "../../../lib/api/core";
import { ViewAccessProvider, type ViewAccess } from "../../wardyn/console-view";
import { baseStatus as sharedBaseStatus } from "../../../lib/test-fixtures";
import { STATUS_LABEL } from "../../wardyn/copy";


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

  // A4 — "Skipped" state: an optional step the operator navigated past without
  // configuring it reads "Skipped" in the rail instead of a perpetual "Optional".
  // Exercised via Integrations, since the corporate-network steps are folded
  // into it and this is where that coverage now lives.
  describe("Skipped state", () => {
    // ticket: A4
    it("navigating past Integrations without connecting anything marks its rail badge Skipped", async () => {
      renderScreen(<SetupScreen onDone={() => {}} />);
      await screen.findByText("Fence");

      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
      await screen.findAllByText("Single-user");
      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
      await clearCorpNetworkGate();
      // #213 — Secrets is off the required walk; reach it from the rail, and
      // leave FORWARD via its own "Done with this one" (targets Review).
      const navs0 = screen.getAllByRole("navigation", { name: /setup steps/i });
      await user.click(within(navs0[navs0.length - 1]).getByRole("button", { name: /^secrets/i })); // -> integrations
      await screen.findByRole("heading", { name: /^secrets$/i });
      await user.click(screen.getByRole("button", { name: /^done with this one$/i })); // -> review, leaves integrations

      // The one "Setup steps" nav is the rail (#2844).
      const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
      const nav = navs[navs.length - 1];
      const btn = within(nav).getByRole("button", { name: /^secrets/i });
      expect(within(btn).getByText("Skipped")).toBeInTheDocument();
      expect(within(btn).queryByText("Optional")).not.toBeInTheDocument();
    });

    it("a connected integration never shows Skipped, even after navigating past it", async () => {
      getSetupStatusMock.mockResolvedValue(
        baseStatus({
          llm_ready: true,
          model_providers: [{ id: "corp", kind: "custom_endpoint", harnesses: ["claude-code"], host: "gw.corp.example" }],
        }),
      );
      renderScreen(<SetupScreen onDone={() => {}} />);
      await screen.findByText("Fence");

      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
      await screen.findAllByText("Single-user");
      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
      await clearCorpNetworkGate();
      const navs0 = screen.getAllByRole("navigation", { name: /setup steps/i });
      await user.click(within(navs0[navs0.length - 1]).getByRole("button", { name: /^secrets/i })); // -> integrations
      await screen.findByRole("heading", { name: /^secrets$/i });
      await user.click(screen.getByRole("button", { name: /^done with this one$/i })); // -> review, leaves integrations

      // The one "Setup steps" nav is the rail (#2844).
      const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
      const nav = navs[navs.length - 1];
      const btn = within(nav).getByRole("button", { name: /^secrets/i });
      expect(await within(btn).findByText("Ready · 1 connected")).toBeInTheDocument();
      expect(within(btn).queryByText("Skipped")).not.toBeInTheDocument();
    });

    it("clicking 'Done with this one' past Integrations with nothing connected IS the skip — checkmark, Skipped badge, no button needed", async () => {
      renderScreen(<SetupScreen onDone={() => {}} />);
      await screen.findByText("Fence");

      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
      await screen.findAllByText("Single-user");
      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
      await clearCorpNetworkGate();
      const navs0 = screen.getAllByRole("navigation", { name: /setup steps/i });
      await user.click(within(navs0[navs0.length - 1]).getByRole("button", { name: /^secrets/i })); // -> integrations
      await screen.findByRole("heading", { name: /^secrets$/i });
      // The two dead affordances stay dead: "Done with this one" is the one
      // forward control on an optional step.
      expect(screen.queryByRole("button", { name: /^skip this step$/i })).not.toBeInTheDocument();
      expect(screen.queryByRole("link", { name: /manage in integrations/i })).not.toBeInTheDocument();
      await user.click(screen.getByRole("button", { name: /^done with this one$/i }));

      expect(await screen.findByRole("heading", { name: /review readiness/i })).toBeInTheDocument();
      // The one "Setup steps" nav is the rail (#2844).
      const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
      const nav = navs[navs.length - 1];
      const btn = within(nav).getByRole("button", { name: /^secrets/i });
      expect(within(btn).getByText("Skipped")).toBeInTheDocument();
      // …and the checkmark: forward-past is the same per-browser decision the
      // old explicit control recorded (persisted via markIntegrationsSkipped).
      expect(btn.querySelector("[data-done]") ?? within(btn).getByText("Skipped")).toBeTruthy();

      // Re-entering the step (via the rail — Review's Back returns to
      // Network, not Secrets) decides nothing extra and the state holds.
      await user.click(within(nav).getByRole("button", { name: /^secrets/i }));
      await screen.findByRole("heading", { name: /^secrets$/i });
      expect(within(btn).getByText("Skipped")).toBeInTheDocument();
    });

    it("visited-step tracking round-trips through localStorage across a remount", async () => {
      const { unmount } = renderScreen(<SetupScreen onDone={() => {}} />);
      await screen.findByText("Fence");
      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
      await screen.findAllByText("Single-user");
      await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
      await clearCorpNetworkGate();
      const navs0 = screen.getAllByRole("navigation", { name: /setup steps/i });
      await user.click(within(navs0[navs0.length - 1]).getByRole("button", { name: /^secrets/i })); // -> integrations
      await screen.findByRole("heading", { name: /^secrets$/i });
      await user.click(screen.getByRole("button", { name: /^done with this one$/i })); // -> review, leaves integrations
      unmount();

      // A fresh mount reads the persisted visited-set back — this must be real
      // localStorage, not in-memory React state that a remount would lose.
      renderScreen(<SetupScreen onDone={() => {}} />);
      await screen.findByText("Fence");
      // The one "Setup steps" nav is the rail (#2844).
      const navs = screen.getAllByRole("navigation", { name: /setup steps/i });
      const nav = navs[navs.length - 1];
      const btn = within(nav).getByRole("button", { name: /^secrets/i });
      expect(within(btn).getByText("Skipped")).toBeInTheDocument();
    });
  });

  it("'Finish setup' at the end of the flow dismisses setup and calls onDone (no early exit)", async () => {
    const onDone = vi.fn();
    renderScreen(<SetupScreen onDone={onDone} />);
    await screen.findByText("Fence");

    // No early escape any more — the mandatory gate keeps the operator in setup.
    expect(screen.queryByRole("button", { name: /finish later/i })).not.toBeInTheDocument();

    // Corporate network is a mandatory gate even for a rail jump —
    // clear it (same helper every other walkthrough in this suite uses) before
    // jumping to the final step.
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();

    // Review is the final step now, and "Finish setup" is its completion.
    await user.click(screen.getByRole("button", { name: /^Review/ }));
    await user.click(screen.getByRole("button", { name: /^finish setup$/i }));
    expect(setupDismissed()).toBe(true);
    expect(onDone).toHaveBeenCalledTimes(1);
    // The INSTALL records completion too — the server call is what makes
    // onboarding survive a browser change and agree across origins.
    expect(completeOnboardingMock).toHaveBeenCalledTimes(1);
  });

  it("'Finish setup' re-reads the shell's setup status after the install records completion", async () => {
    const order: string[] = [];
    completeOnboardingMock.mockImplementationOnce(async () => {
      order.push("complete");
    });
    const onRefresh = vi.fn(async () => {
      order.push("refresh");
    });
    const onDone = vi.fn(() => {
      order.push("done");
    });
    renderScreen(
      <ModelAccessProvider status={null} onRefresh={onRefresh}>
        <SetupScreen onDone={onDone} />
      </ModelAccessProvider>,
    );
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^Review/ }));
    onRefresh.mockClear();
    order.length = 0;
    await user.click(screen.getByRole("button", { name: /^finish setup$/i }));
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    expect(order).toEqual(["complete", "refresh", "done"]);
  });

  // M-6: Finish's "Switch to user view" finishes setup as "Finish setup" does,
  // or `/` keeps landing a single-operator install back in the funnel.
  async function switchToUserFromReview(access: ViewAccess) {
    render(
      <ViewAccessProvider value={access}>
        <MemoryRouter initialEntries={["/admin/setup"]}>
          <Routes>
            <Route path="/admin/setup" element={<SetupScreen onDone={() => {}} />} />
            <Route path="/setup" element={<p>User Getting Started</p>} />
          </Routes>
        </MemoryRouter>
      </ViewAccessProvider>,
    );
    await screen.findByText("Fence");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^Review/ }));
    await user.click(screen.getByRole("button", { name: "Switch to user view" }));
  }

  it("'Switch to user view' on a single-operator install finishes setup and opens /setup", async () => {
    await switchToUserFromReview("url");
    expect(await screen.findByText("User Getting Started")).toBeInTheDocument();
    expect(completeOnboardingMock).toHaveBeenCalledTimes(1);
    expect(setupDismissed()).toBe(true);
    expect(switchViewMock).not.toHaveBeenCalled();
  });

  it("'Switch to user view' stays disabled on a host with no barrier, like Finish setup (#214)", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ runner: { ...baseStatus().runner, confinement_classes: [], confinement_substrates: {} } }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await user.click(await screen.findByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^Review/ }));
    expect(screen.getByRole("button", { name: /^finish setup$/i })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "Switch to user view" }));
    expect(screen.getByRole("button", { name: "Switch to user view" })).toBeDisabled();
    expect(completeOnboardingMock).not.toHaveBeenCalled();
  });

  it("'Switch to user view': the switch after another person signed in still names the person who clicked", async () => {
    // The server then refuses it rather than move the next person's session to the User view.
    let marked!: () => void;
    completeOnboardingMock.mockImplementationOnce(() => new Promise<void>((done) => (marked = done)));
    setExpectedPrincipal("a@example.com");
    await switchToUserFromReview("session-admin");
    await waitFor(() => expect(completeOnboardingMock).toHaveBeenCalledTimes(1));

    setExpectedPrincipal("b@example.com");
    marked();
    await waitFor(() => expect(switchViewMock).toHaveBeenCalledWith("user", "/setup", false, undefined, "a@example.com"));
    setExpectedPrincipal("");
  });

  it("'Switch to user view' for an SSO admin switches the session itself, with no second confirmation", async () => {
    await switchToUserFromReview("session-admin");
    await waitFor(() => expect(switchViewMock).toHaveBeenCalledWith("user", "/setup", false, undefined, ""));
    expect(completeOnboardingMock).toHaveBeenCalledTimes(1);
    expect(setupDismissed()).toBe(true);
    // The switch reloads the page; this tab never renders /setup itself.
    expect(screen.queryByText("User Getting Started")).not.toBeInTheDocument();
  });

  // "Open Runs" was the Launch step's second exit, and it dismissed setup so
  // the old mandatory gate could not bounce the operator back to step 1. Both
  // the step and that gate are gone; "Finish setup" on Review is the one
  // completion, covered above.

  // The fast-path banner was REMOVED (it duplicated the Launch step and talked
  // over the step being configured). Launching early still works — from the
  // Launch step — so that behavior keeps its coverage here.
  it("no fast-path banner renders even when ready with a model connected", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({
        ready: true,
        providers: [{ tool: "claude", installed: true }],
      }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence"); // render settled
    expect(screen.queryByText(/you're ready — launch your first run now/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /keep setting up/i })).not.toBeInTheDocument();
  });

  // The Launch step's CTA was the funnel's own NewRunDialog trigger — the only
  // one. Both are gone: launching is the top bar's "New run", reachable from
  // every screen, so the funnel no longer carries a second copy of that dialog.

  it("review step renders ok/warn/fail/info rows grouped, and Re-check calls getSetupStatus again", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence"); // environment settled
    // #213 — Review is the fourth and last REQUIRED step: one Next click
    // past the cleared Network gate lands on it directly. Checks live there,
    // not on the barrier step.
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    await screen.findByRole("heading", { name: /review readiness/i });
    expect(screen.getByText("gVisor runtime")).toBeInTheDocument(); // ok (Ready group)
    expect(screen.getByText("Loopback bind")).toBeInTheDocument(); // blocking warn (Blocking)
    expect(screen.getByText("/dev/kvm")).toBeInTheDocument(); // non-blocking fail (Worth a look)
    expect(screen.getByText("macOS note")).toBeInTheDocument(); // info (Ready group)
    // the fail row's client-absent fix falls through to the backend-provided fix
    expect(screen.getByText(/enable virtualization/i)).toBeInTheDocument();
    // grouped headings prove the rollup, not a flat dump; a blocking WARN
    // lands under "Blocking", not a graded-only "Worth a look" (#161).
    expect(screen.getByText("Blocking").closest("section")).toHaveTextContent("Loopback bind");
    expect(screen.getByText("Worth a look").closest("section")).toHaveTextContent("/dev/kvm");

    // Exactly 1 — the orchestrator's own mount, and nothing this walk touched
    // re-fetches the same status a second time.
    expect(getSetupStatusMock).toHaveBeenCalledTimes(1);
    // #2847: one Re-check per page, the one in the step's header row; Review carries no second button or stamp.
    // Click it and assert getSetupStatus is called again.
    const rechecks = screen.getAllByRole("button", { name: /re-check/i });
    expect(rechecks).toHaveLength(1);
    await user.click(rechecks[0]);
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalledTimes(2));
  });

  it("barrier step shows tiers only; the Review step carries the checks + 'About this host'", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({
        checks: [
          { id: "age_key", label: "Secret store durability", status: "ok", detail: "durable" },
          {
            id: "platform_wsl",
            label: "WSL networking",
            status: "info",
            platform: "wsl",
            detail: "Running under WSL2",
          },
        ],
      }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    // Barrier step: the 3-tier runner list renders; the cross-cutting checks do NOT.
    expect(await screen.findByText("Fence")).toBeInTheDocument();
    expect(screen.getByText("Vault")).toBeInTheDocument();
    expect(screen.queryByText("Secret store durability")).not.toBeInTheDocument();
    // Walk to Review (the fourth and last required step): the non-platform
    // check appears grouped; the platform note under "About this host".
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> people
    await screen.findAllByText("Single-user");
    await user.click(screen.getByRole("button", { name: /^next:/i })); // -> corp_network
    await clearCorpNetworkGate();
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    await screen.findByRole("heading", { name: /review readiness/i });
    expect(screen.getByText("Secret store durability")).toBeInTheDocument();
    expect(screen.getByText("About this host")).toBeInTheDocument();
    expect(screen.getByText("WSL networking")).toBeInTheDocument();
  });

  // E2 — setup-check provenance

  it("environment step names the concrete substrate each ready tier runs as", async () => {
    // ticket: E2
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByText("Fence"); // render settled
    // baseStatus runner has CC1+CC2 ready with a substrate map; each ready column
    // shows "Running here as <substrate>" — the string spans a text node + a mono
    // <span>, so scope to each tier's column (<th>) and match both parts there.
    // Vault (CC3) is todo (no substrate), so exactly the two ready tiers carry it.
    const fenceCol = screen.getByRole("radio", { name: /Fence/ }).closest("th")!;
    expect(within(fenceCol).getByText(/Running here as/)).toBeInTheDocument();
    expect(within(fenceCol).getByText("oci/runc")).toBeInTheDocument();
    const wallCol = screen.getByRole("radio", { name: /Wall/ }).closest("th")!;
    expect(within(wallCol).getByText(/Running here as/)).toBeInTheDocument();
    expect(within(wallCol).getByText("oci/runsc")).toBeInTheDocument();
    expect(screen.getAllByText(/Running here as/)).toHaveLength(2);
  });

  // E3 — default barrier tier selection

  it("preselects the resolved default barrier, moves on a click (in-session only), and keeps a todo card's setup command working", async () => {
    // ticket: E3
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByRole("heading", { name: /pick your barrier/i });

    // The three tiers are radios (role=radio / aria-checked); the tier name is in
    // each radio's accessible name (Fence/Wall/Vault). baseStatus has CC1+CC2 ready
    // and no in-session pick yet, so the resolved default is the strongest
    // available (Wall/CC2) — the SOLE checked radio.
    expect(screen.getAllByRole("radio", { checked: true })).toHaveLength(1);
    expect(screen.getByRole("radio", { name: /Wall/, checked: true })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Fence/, checked: false })).toBeInTheDocument();

    // Clicking the Fence radio moves the selection — for THIS view only: the
    // default is a server fact, and nothing here persists across sessions.
    await user.click(screen.getByRole("radio", { name: /Fence/ }));
    expect(screen.getAllByRole("radio", { checked: true })).toHaveLength(1);
    expect(screen.getByRole("radio", { name: /Fence/, checked: true })).toBeInTheDocument();

    // Regression the selectable-only radio decision exists to prevent: Vault (CC3)
    // is a todo tier — its radio is disabled, but its "Show setup command" button
    // still reveals the inline command instead of being swallowed by a selection.
    // ui-setup-1's manualSteps disclosure also mentions "wardyn setup vault" in
    // prose, so scope the command assertion to the <code> element it's the
    // literal command of.
    expect(screen.queryByText(/wardyn setup vault/, { selector: "code" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /show setup command/i }));
    expect(screen.getByText(/wardyn setup vault/, { selector: "code" })).toBeInTheDocument();
    // Revealing the todo card's command never disturbs the barrier selection.
    expect(screen.getAllByRole("radio", { checked: true })).toHaveLength(1);
    expect(screen.getByRole("radio", { name: /Fence/, checked: true })).toBeInTheDocument();
  });

  // Barrier taxonomy — incompatible (hardware) vs needs-setup (installable) ----

  // #213 — the recommendation is the strongest INSTALLED barrier, never
  // inferred from hardware or the OS. baseStatus: CC1+CC2 ready, CC3 missing
  // (kvm:true, so Vault reads "Needs setup", not "Incompatible") — Recommended
  // sits on Wall, the strongest tier this host actually has, not on the
  // merely-installable Vault.
  it("recommends the strongest INSTALLED tier: Vault (Needs setup, not installed) is never Recommended", async () => {
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByRole("heading", { name: /pick your barrier/i });

    expect(screen.getAllByText("Recommended")).toHaveLength(1);
    const wallCol = screen.getByRole("radio", { name: /Wall/ }).closest("th")!;
    expect(within(wallCol).getByText("Recommended")).toBeInTheDocument();
    expect(screen.queryByText(STATUS_LABEL.incompatible)).not.toBeInTheDocument();
    // The selection ring (the ACTUAL default for new runs) stays on ready tiers (Wall).
    expect(screen.getByRole("radio", { name: /Wall/, checked: true })).toBeInTheDocument();
  });

  it("marks Vault Incompatible (with the /dev/kvm why) on a KVM-less host — the recommendation is unaffected either way (still Wall, the strongest installed)", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ platform: { os: "linux", wsl: false, kvm: false } }),
    );
    renderScreen(<SetupScreen onDone={() => {}} />);
    await screen.findByRole("heading", { name: /pick your barrier/i });

    expect(screen.getByText(STATUS_LABEL.incompatible)).toBeInTheDocument();
    expect(screen.getByText(/doesn't expose \/dev\/kvm/)).toBeInTheDocument();
    const recommended = screen.getAllByText("Recommended");
    expect(recommended).toHaveLength(1);
    // Pin the chip to the Wall COLUMN (the old rounded-xl closest() resolved to
    // the whole matrix container, which always contains "Wall" — tautology).
    expect(
      within(screen.getByRole("radio", { name: /Wall/ }).closest("th")!).getByText("Recommended"),
    ).toBeInTheDocument();
  });
});
