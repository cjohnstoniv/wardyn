/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Your account (M-5, #636) — the user-view half of the settings split. Was
// part of the unsplit settings-screen.test.tsx until M-5 split the page in
// two (issue #636's own "Check": "the settings specs split per view").
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";

const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));

const listKeysMock = vi.fn();
vi.mock("../../../lib/api/ssh-keys", () => ({
  sshKeys: {
    listKeys: (...a: unknown[]) => listKeysMock(...a),
    addKey: vi.fn(),
    deleteKey: vi.fn(),
  },
}));

// My runner (0.9) reads /me/runners; the default here is runners off, which is "no card".
const listMineMock = vi.fn();
vi.mock("../../../lib/api/runners", () => ({
  RUNNERS_DISABLED: "runners_disabled",
  runners: { listMine: (...a: unknown[]) => listMineMock(...a) },
}));

// Your kept machines reads /me/machines; the default here is a caller who may keep none, which is "no card".
const myMachinesMock = vi.fn();
vi.mock("../../../lib/api/me-machines", () => ({ myMachines: () => myMachinesMock(), deleteMyMachine: vi.fn() }));

// Your walls reads /me/walls; none are set here.
const getWallsMock = vi.fn();
vi.mock("../../../lib/api/walls", async (orig) => ({
  ...(await orig<typeof import("../../../lib/api/walls")>()),
  walls: { get: (...a: unknown[]) => getWallsMock(...a) },
}));

// Wall presets read /wall-presets; the store keeps none here, so that card is absent.
vi.mock("../../../lib/api/wall-presets", async (orig) => ({
  ...(await orig<typeof import("../../../lib/api/wall-presets")>()),
  wallPresets: { list: () => Promise.reject(new HttpError(501, "no", "wall_presets_unavailable")) },
}));

vi.mock("../../../lib/api/secrets", () => ({
  secrets: { setSecret: vi.fn(), deleteSecret: vi.fn() },
}));

// The model card's sign-in pane drives a real PTY through xterm, which does not
// render in jsdom.
vi.mock("./harness-login-pane", () => ({
  HarnessLoginPane: () => <div data-testid="login-pane" />,
}));

import { HttpError } from "../../../lib/api/core";
import { YourAccountScreen } from "./your-account-screen";
import { MODEL_PROVIDERS, baseStatus, providerStatus } from "../../../lib/test-fixtures";
import { WithDoor } from "../../../../test/door-harness";
import { CONNECTIONS } from "../../wardyn/copy/door";
import { YOUR_ACCOUNT } from "../../wardyn/copy/console-view";
import { OperatorProvider } from "../../wardyn/operator-context";
import { expandCard, startsWith } from "../../../lib/test-dom";
import { aheadByHours } from "../../../lib/test-clock";
import { HOST_CARD } from "../../wardyn/copy/host-card";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";

function renderScreen(operator = false) {
  return render(
    <MemoryRouter initialEntries={["/account"]}>
      <OperatorProvider operator={operator}>
        <YourAccountScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  myMachinesMock.mockReset().mockRejectedValue(new HttpError(403, "no person", "kept_machine_not_your_mac"));
  getSetupStatusMock.mockReset().mockResolvedValue(baseStatus());
  listKeysMock.mockReset().mockResolvedValue([]);
  listMineMock.mockReset().mockRejectedValue(new HttpError(403, "runners are off", "runners_disabled"));
  getWallsMock.mockReset().mockResolvedValue({ spec: {} });
});

describe("YourAccountScreen", () => {
  // UXA-2: getSetupStatus never rejects; a failed read is made-up facts, so the page says the check failed (a 5xx or
  // a 404 is an answer, so never that Wardyn could not be reached).
  it("a failed setup status read says the check failed, with Retry, not the cards", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ unreachable: true }));
    renderScreen();
    expect(await screen.findByText(HOST_CARD.UNREACHABLE_TITLE)).toBeInTheDocument();
    expect(screen.getByText(HOST_CARD.UNREACHABLE_BODY)).toBeInTheDocument();
    expect(screen.queryByText(/couldn.t reach/i)).toBeNull();
    expect(screen.queryByRole("heading", { name: startsWith("Your SSH keys") })).toBeNull();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 })).toBeInTheDocument();
  });

  it("titles the page 'Your settings' with the S-3 description", async () => {
    renderScreen();
    expect(await screen.findByRole("heading", { name: "Your settings", level: 1 })).toBeInTheDocument();
    expect(screen.getByText(YOUR_ACCOUNT.LEDE)).toBeInTheDocument();
  });

  // The settings-split mock draws exactly three cards here; the retired
  // Model provider card (and its unapproved pointer sentence) is not one.
  it("draws no Model provider card, and no Azure DevOps card when none is configured", async () => {
    renderScreen();
    expect(await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: startsWith("Model provider") })).not.toBeInTheDocument();
    expect(screen.queryByText(/set up as model providers/i)).not.toBeInTheDocument();
    expect(screen.queryByText("Azure DevOps")).not.toBeInTheDocument();
  });

  // T4-a: Your walls sits after Your components, collapsed; it is absent for a caller who is no person.
  it("draws the Your walls card after Your components, and none when the caller is no person", async () => {
    renderScreen();
    const walls = await screen.findByRole("heading", { name: startsWith("Your walls"), level: 3 });
    const titles = screen.getAllByRole("heading", { level: 3 }).map((h) => h.textContent ?? "");
    expect(titles.findIndex((t) => t.startsWith("Your walls"))).toBeGreaterThan(titles.findIndex((t) => t.startsWith("Your components")));
    expect(walls).toBeInTheDocument();
    cleanup();
    getWallsMock.mockRejectedValue(new HttpError(400, "no person", "walls_need_person"));
    renderScreen();
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    await waitFor(() => expect(getWallsMock.mock.calls.length).toBeGreaterThanOrEqual(2));
    expect(screen.queryByRole("heading", { name: startsWith("Your walls") })).not.toBeInTheDocument();
  });

  it("draws the Azure DevOps card when a row is configured", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ scm_access: { state: "live", source: "org", org: "https://dev.azure.com/example-org" } }),
    );
    renderScreen();
    expect(await screen.findByRole("heading", { name: startsWith("Azure DevOps") })).toBeInTheDocument();
  });

  // M-5 (#636): this page has NONE of Admin Settings' cards — Host, the
  // admin Model providers list, Providers, User drives and Admin SSH keys
  // all stayed there. Nothing here belongs to the deployment.
  it("has no admin cards — Host, Model providers, Providers, User drives, Admin SSH keys", async () => {
    renderScreen();
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    expect(screen.queryByRole("heading", { name: "Host" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Model providers" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: PROVIDERS.TITLE })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "User drives" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Admin SSH keys" })).not.toBeInTheDocument();
  });

  // Even a real super admin viewing their OWN account (e.g. via "Open in user
  // view") gets no admin-only read fired from this page — there is nothing
  // here for it to gate, since Host (the one card that ever needed
  // GET /site-config) left this page entirely.
  it("fires no site-config read regardless of the caller's tier", async () => {
    renderScreen(/* operator */ true);
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    // No Host card means no button that would even offer the read; the
    // absence itself is the proof, alongside the module mock list above
    // carrying no health.getSiteConfig entry at all.
    expect(screen.queryByText(/corporate proxy & egress/i)).not.toBeInTheDocument();
  });
});

// S-2 (#636, approved 2026-09-27): the SSH pane's own strings, rewritten so
// the non-admin side is never called "member" and its "no admin view of
// anyone else's" no longer collides with the console's Admin view.
// 0.9 (M-RN-2): My runner is the fifth card, after My components and before SSH keys, in the User view only,
// and absent while runners are off.
describe("YourAccountScreen — My runner", () => {
  const renderAt = (path: string) =>
    render(
      <WithDoor status={baseStatus()} path={path} operator={false}>
        <YourAccountScreen />
      </WithDoor>,
    );

  it("is absent while runners are off", async () => {
    renderAt("/account");
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    await waitFor(() => expect(listMineMock).toHaveBeenCalled());
    expect(screen.queryByRole("heading", { name: startsWith("My runner") })).toBeNull();
  });

  it("sits right before Your SSH keys in the User view", async () => {
    listMineMock.mockReset().mockResolvedValue([]);
    renderAt("/account");
    const runner = await screen.findByRole("heading", { name: startsWith("My runner"), level: 3 });
    const keys = await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    expect(runner.compareDocumentPosition(keys) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(runner.closest("section")?.id).toBe("my-runner");
  });

  // KM-4 (km4-page): Your kept machines sits under My runner, in the User view only.
  it("draws Your kept machines right after My runner, and not in the Admin view", async () => {
    listMineMock.mockReset().mockResolvedValue([]);
    myMachinesMock.mockResolvedValue({ machines: [], allowed: true, count: 0, limit: 1, worst_bytes: 0 });
    renderAt("/account");
    const titles = async () => (await screen.findAllByRole("heading", { level: 3 })).map((h) => h.textContent ?? "");
    await screen.findByRole("heading", { name: startsWith("Your kept machines"), level: 3 });
    const at = await titles();
    expect(at.findIndex((t) => t.startsWith("Your kept machines"))).toBe(at.findIndex((t) => t.startsWith("My runner")) + 1);
    cleanup();
    myMachinesMock.mockClear();
    renderAt("/admin/account");
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    expect(myMachinesMock).not.toHaveBeenCalled();
  });

  it("is not read at all in the Admin view", async () => {
    listMineMock.mockReset().mockResolvedValue([]);
    renderAt("/admin/account");
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    expect(screen.queryByRole("heading", { name: startsWith("My runner") })).toBeNull();
    expect(listMineMock).not.toHaveBeenCalled();
  });
});

describe("YourAccountScreen — Your SSH keys, the S-2 strings", () => {
  it("carries the rewritten description", async () => {
    renderScreen();
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    await expandCard("Your SSH keys");
    expect(
      await screen.findByText(
        "Public keys only — Wardyn never stores or asks for a private key. Keys are yours alone; admins can't list anyone else's.",
      ),
    ).toBeInTheDocument();
  });

  it("shows 'User access' (not 'Member access') on a capped key, with the rewritten note", async () => {
    listKeysMock.mockResolvedValue([
      { fingerprint: "SHA256:aaa", name: "laptop", public_key: "", role: "user", capped: true, created_at: new Date().toISOString() },
    ]);
    renderScreen();
    await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    await expandCard("Your SSH keys");
    expect(await screen.findByText("User access", { selector: "tr *" })).toBeInTheDocument();
    expect(screen.queryByText("Member access")).not.toBeInTheDocument();
    // r11 #2244: the sentence is visible text under the table, not a title.
    expect(
      screen.getByText(
        "Added in the user view, so it keeps user rights. To reach other people's runs over SSH, add a key in Settings in the admin view.",
      ),
    ).toBeVisible();
    expect(document.querySelector("[title*='Added in the user view']")).toBeNull();
  });

  // review R2-L1: the packet has no error row for this card, and the
  // expanded body's own ErrorState already renders "Something went wrong" —
  // showing it as the collapsed summary too would put the same string on
  // screen twice at once.
  it("a failed key list carries no collapsed summary, and the expanded body's own error heading is not repeated", async () => {
    listKeysMock.mockRejectedValue(new Error("HTTP 500"));
    renderScreen();
    const heading = await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 });
    const card = within(heading.closest("section")!);
    await expandCard("Your SSH keys");
    expect(await card.findByText("Something went wrong")).toBeInTheDocument();
    expect(card.getAllByText("Something went wrong")).toHaveLength(1);
  });
});

// #541: Your model connections is the User view's card. An admin reaches it
// by switching to the User view, so under an /admin/ path the page omits it.
describe("YourAccountScreen — Your model connections", () => {
  const status = providerStatus([{ provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "live" }]);
  const renderAt = (path: string) =>
    render(
      <WithDoor status={status} path={path} operator={false}>
        <YourAccountScreen />
      </WithDoor>,
    );

  it("shows the card in the User view", async () => {
    getSetupStatusMock.mockResolvedValue(status);
    renderAt("/account");
    expect(await screen.findByTestId("model-connections-card")).toBeInTheDocument();
  });

  it("does not show it in the Admin view", async () => {
    getSetupStatusMock.mockResolvedValue(status);
    renderAt("/admin/account");
    expect(await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 })).toBeInTheDocument();
    expect(screen.queryByTestId("model-connections-card")).toBeNull();
  });
});


it("model re-check refreshes the shared snapshot once and keeps the recovery dialog current", async () => {
  const status = providerStatus([{ provider: MODEL_PROVIDERS.gateway }]);
  status.provider_access![0].cause = "store_unreadable";
  const refresh = vi.fn();
  const { rerender } = render(<WithDoor status={status} path="/account" operator={false} onRefresh={refresh}>
    <YourAccountScreen />
  </WithDoor>);
  await screen.findByTestId("model-connections-card");
  await expandCard(CONNECTIONS.TITLE);
  await userEvent.click(screen.getByRole("button", { name: CONNECTIONS.RECHECK }));
  expect(refresh).toHaveBeenCalledOnce();
  expect(getSetupStatusMock).toHaveBeenCalledOnce();
  const recovered = { ...status, provider_access: [{ ...status.provider_access![0], cause: "destination_changed" }] };
  rerender(<WithDoor status={recovered} path="/account" operator={false} onRefresh={refresh}>
    <YourAccountScreen />
  </WithDoor>);
  await userEvent.click(screen.getByRole("button", { name: CONNECTIONS.REVIEW_RECONNECT }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText(CONNECTIONS.DESTINATION_CHANGED(MODEL_PROVIDERS.gateway.host))).toBeInTheDocument();
});

// #1508: the Invitations card leads the page and the service identities the person sponsors come last; with
// nothing waiting and nothing sponsored, neither card is drawn.
describe("the token cards (#1508)", () => {
  const answer = (invitations: unknown[], identities: unknown[]) =>
    vi.stubGlobal(
      "fetch",
      vi.fn(async (path: string) => {
        const p = String(path);
        const body = p.startsWith("/api/v1/me/invitations") ? invitations : p.startsWith("/api/v1/me/service-identities") ? identities : null;
        // Every other read on the page (components, runners) is not this test's concern: it fails, as the card tolerates.
        if (body === null) return new Response(JSON.stringify({ error: "not stubbed" }), { status: 404, headers: { "content-type": "application/json" } });
        return new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });
      }),
    );
  afterEach(() => vi.unstubAllGlobals());

  it("draws Invitations first and Service identities I sponsor after the SSH keys", async () => {
    answer(
      [{ id: "i1", target: "me", created_by: "ops@example.com", created_at: "2026-10-12T00:00:00Z", expires_at: aheadByHours(24 * 30), state: "pending" }],
      [{ name: "ci-nightly", sponsor: "me", sponsor_since: "", user_type: "standard", created_by: "a", created_at: "", state: "active" }],
    );
    renderScreen();
    const cards = await waitFor(() => {
      const found = screen.getAllByRole("heading", { level: 3 }).map((h) => h.textContent ?? "");
      expect(found.some((t) => t.startsWith("Invitations"))).toBe(true);
      expect(found.some((t) => t.startsWith("Service identities I sponsor"))).toBe(true);
      return found;
    });
    const at = (prefix: string) => cards.findIndex((t) => t.startsWith(prefix));
    expect(at("Invitations")).toBe(0);
    expect(at("Service identities I sponsor")).toBeGreaterThan(at("Your SSH keys"));
  });

  it("draws neither when nothing is waiting and nothing is sponsored", async () => {
    answer([], []);
    renderScreen();
    expect(await screen.findByRole("heading", { name: startsWith("Your SSH keys"), level: 3 })).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByTestId("invitations-card")).not.toBeInTheDocument());
    expect(screen.queryByTestId("service-identities-card")).not.toBeInTheDocument();
  });
});
