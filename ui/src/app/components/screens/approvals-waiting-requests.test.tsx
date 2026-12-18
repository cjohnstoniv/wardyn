/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router-dom";
import type { ApprovalRequest, MeCapabilities } from "../../lib/types";
import type { GovernanceRequest, GovernanceRequestList } from "../../lib/types/governance-requests";
import { aheadByHours } from "../../lib/test-clock";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";

const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn() } }));

let mockKnows = true;
let mockPending: ApprovalRequest[] = [];
// When set, the next PENDING read is held until this promise settles.
let mockPendingGate: Promise<void> | null = null;
let mockWaiting: ApprovalRequest[] = [];
let mockTruncated = false;
let mockDecided: Partial<Record<string, ApprovalRequest[]>> = {};
const knowsMock = vi.fn(async () => mockKnows);
const waitingMock = vi.fn(async () => ({ rows: mockWaiting, truncated: mockTruncated }));
const approveMock = vi.fn();
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: async (state: string) => {
      if (state !== "PENDING") return mockDecided[state] ?? [];
      // The rows as they stood when the read was asked for; a held read answers with those once it is released.
      const rows = mockPending;
      const gate = mockPendingGate;
      mockPendingGate = null;
      if (gate) await gate;
      return rows;
    },
    knowsDecidableBy: () => knowsMock(),
    listDecidableByMe: () => waitingMock(),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: vi.fn(),
  },
}));
const emptyElevation = (): GovernanceRequestList => ({ requests: [], offered: [], image_offered: false });
let mockElevation: () => Promise<GovernanceRequestList | null> = () => Promise.resolve(emptyElevation());
const elevationListMock = vi.fn(() => mockElevation());
const elevationApproveMock = vi.fn();
vi.mock("../../lib/api/governance-requests", () => ({
  requests: {
    list: () => elevationListMock(),
    approve: (...a: unknown[]) => elevationApproveMock(...a),
    reject: vi.fn(),
    create: vi.fn(),
  },
}));
let mockCaps: MeCapabilities = { grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 };
vi.mock("../../lib/api/permissions", () => ({ permissions: { getMyCapabilities: () => Promise.resolve(mockCaps) } }));
const getRun = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => {
      getRun(...a);
      return Promise.resolve({ id: "run_1", agent: "claude-code", repo: "acme/widgets", task: "Fix tests", confinement_class: "CC2", state: "RUNNING" });
    },
  },
}));
let mockGovernance: () => Promise<unknown> = () => Promise.resolve({ unit_names: {}, profiles: [] });
const governanceMock = vi.fn(() => mockGovernance());
vi.mock("../../lib/api/governance", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api/governance")>()),
  governance: { getGovernance: () => governanceMock() },
}));

import { ApprovalsScreen } from "./approvals";
import { OperatorProvider, RoleProvider } from "../wardyn/operator-context";
import { makeApproval } from "../../../test/factories";

const NOW = new Date().toISOString();
const egress = (id: string, extra: Partial<ApprovalRequest> = {}): ApprovalRequest => makeApproval({
  id,
  run_id: "4f2a91c0-1111-2222-3333-444455556666",
  kind: "egress_domain",
  requested_scope: { host: `${id}.example.com` },
  state: "PENDING",
  requested_at: NOW,
  ...extra,
});
const others = (id: string, extra: Partial<ApprovalRequest> = {}) =>
  egress(id, { requested_by: "dana.reyes@acme.example", deciders: ["owner", "unit_admins", "security"], ...extra });

function LocationProbe() {
  return <span data-testid="search">{useLocation().search}</span>;
}
function renderScreen({ security = false, url = "/approvals" }: { security?: boolean; url?: string } = {}) {
  return render(
    <OperatorProvider operator={false} securityOperator={security}>
      <RoleProvider role="user">
        <MemoryRouter initialEntries={[url]}>
          <ApprovalsScreen />
          <LocationProbe />
        </MemoryRouter>
      </RoleProvider>
    </OperatorProvider>,
  );
}
const waitingTab = () => screen.queryByRole("tab", { name: /^Waiting on you/ /* APPROVALS_TAB.WAITING */ });

beforeEach(() => {
  mockKnows = true;
  mockPending = [];
  mockPendingGate = null;
  mockWaiting = [];
  mockTruncated = false;
  mockDecided = {};
  mockCaps = { grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 };
  mockGovernance = () => Promise.resolve({ unit_names: {}, profiles: [] });
  toastError.mockClear();
  knowsMock.mockClear();
  waitingMock.mockClear();
  approveMock.mockReset();
  getRun.mockClear();
  governanceMock.mockClear();
  mockElevation = () => Promise.resolve(emptyElevation());
  elevationListMock.mockClear();
  elevationApproveMock.mockReset();
});
afterEach(() => vi.useRealTimers());

const elevationRequest = (id: string, extra: Partial<GovernanceRequest> = {}): GovernanceRequest =>
  ({
    id,
    target_kind: "governance_elevation",
    op: "create",
    target_key: "u1",
    state: "pending",
    kind: "elevation",
    unit_id: "u1",
    unit_name: "Payments",
    duration: "4h",
    proposed_by: "dana.reyes@acme.example",
    proposed_at: aheadByHours(-0.05),
    expires_at: aheadByHours(24),
    diff: { before: null, after: null, changed: [] },
    note: { reason: "Production incident", ticket: "INC-2210" },
    mine: false,
    decidable: true,
    deciders: [{ kind: "unit_admin" }, { kind: "security" }],
    ...extra,
  }) as GovernanceRequest;
const serveElevation = (over: Partial<GovernanceRequestList>) => {
  mockElevation = () => Promise.resolve({ ...emptyElevation(), ...over });
};
const ELEVATE_TITLE = "Elevate dana.reyes@acme.example to Payments for 4 hours";

describe("Approvals: elevation requests", () => {
  it("a decidable elevation request alone opens the Waiting on you tab, with badge 1", async () => {
    serveElevation({ requests: [elevationRequest("e1")] });
    renderScreen();
    const tab = await waitFor(() => {
      const t = waitingTab();
      expect(t).toBeInTheDocument();
      return t!;
    });
    expect(tab).toHaveTextContent(/Waiting on you\s*1$/);
    await userEvent.click(tab);
    expect(await screen.findByText(ELEVATE_TITLE)).toBeInTheDocument();
    expect(screen.queryByText(DECIDERS_INBOX.EMPTY_TITLE)).not.toBeInTheDocument();
  });

  it("the badge counts the decider cards and the approval cards together, cards first", async () => {
    mockWaiting = [others("w1")];
    serveElevation({ requests: [elevationRequest("e1")] });
    renderScreen();
    const tab = await waitFor(() => {
      const t = waitingTab();
      expect(t).toHaveTextContent(/Waiting on you\s*2$/);
      return t!;
    });
    await userEvent.click(tab);
    const title = await screen.findByText(ELEVATE_TITLE);
    const approval = await screen.findByText("Reach w1.example.com");
    expect(title.compareDocumentPosition(approval) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("a decider whose probe missed still gets the tab and the card", async () => {
    mockKnows = false;
    serveElevation({ requests: [elevationRequest("e1")] });
    renderScreen();
    const tab = await waitFor(() => {
      const t = waitingTab();
      expect(t).toBeInTheDocument();
      return t!;
    });
    expect(tab).toHaveTextContent(/Waiting on you\s*1$/);
    await userEvent.click(tab);
    expect(await screen.findByText(ELEVATE_TITLE)).toBeInTheDocument();
  });

  it("only a pending, decidable request is a decider card", async () => {
    serveElevation({
      requests: [
        elevationRequest("e1", { decidable: false }),
        elevationRequest("e2", { state: "applied" }),
        elevationRequest("e3", { kind: "image", state: "applied" }),
        elevationRequest("e4", { mine: true, decidable: false }),
      ],
    });
    renderScreen();
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
  });

  it("a security operator gets no decider cards and no tab", async () => {
    serveElevation({ requests: [elevationRequest("e1")] });
    renderScreen({ security: true });
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    expect(screen.queryByText(ELEVATE_TITLE)).not.toBeInTheDocument();
  });

  it("Approve on a decider card approves the request, with no dialog", async () => {
    elevationApproveMock.mockResolvedValue({});
    serveElevation({ requests: [elevationRequest("e1")] });
    renderScreen();
    await userEvent.click(await waitFor(() => {
      const t = waitingTab();
      expect(t).toBeInTheDocument();
      return t!;
    }));
    await screen.findByText(ELEVATE_TITLE);
    await userEvent.click(screen.getByRole("button", { name: /Approve/ }));
    expect(elevationApproveMock).toHaveBeenCalledWith("e1");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("Your requests is drawn above the tabs", async () => {
    serveElevation({ offered: [{ unit_id: "u1", unit_name: "Payments", max_elevation: "4h" }] });
    renderScreen();
    const title = await screen.findByText("Your requests");
    const pending = screen.getByRole("tab", { name: /^Pending/ });
    expect(title.compareDocumentPosition(pending) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByRole("button", { name: "Request elevation" })).toBeInTheDocument();
  });

  it("Your requests is drawn for a security operator who may ask", async () => {
    serveElevation({ offered: [{ unit_id: "u1", unit_name: "Payments", max_elevation: "4h" }] });
    renderScreen({ security: true });
    expect(await screen.findByText("Your requests")).toBeInTheDocument();
  });

  it("a 404 on the list (an older server) draws nothing", async () => {
    mockElevation = () => Promise.resolve(null);
    renderScreen();
    await screen.findByRole("tab", { name: /^Pending/ });
    await waitFor(() => expect(elevationListMock).toHaveBeenCalled());
    await act(async () => {});
    expect(screen.queryByText("Your requests")).not.toBeInTheDocument();
  });

  it("a failed first read draws the card's own error, and the rest of the screen still works", async () => {
    mockElevation = () => Promise.reject(new Error("503"));
    mockPending = [egress("p1")];
    renderScreen();
    expect(await screen.findByText("Your requests")).toBeInTheDocument();
    expect(await screen.findByText("Reach p1.example.com")).toBeInTheDocument();
  });

  it("a failed poll after a good read keeps the last good list", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    serveElevation({ offered: [{ unit_id: "u1", unit_name: "Payments", max_elevation: "4h" }] });
    renderScreen();
    await screen.findByText("Your requests");
    mockElevation = () => Promise.reject(new Error("503"));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(elevationListMock.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect(screen.getByRole("button", { name: "Request elevation" })).toBeInTheDocument();
  });
});

const IMAGE_NAME = "ghcr.io/acme/build-tools";
const IMAGE_DIGEST = "sha256:4f2a91c37be0d5a8e61c29f04b7d3a5c8e9f1a2b3c4d5e6f708192a3b4c5d6e7";
const imageRequest = (id: string, extra: Partial<GovernanceRequest> = {}): GovernanceRequest =>
  elevationRequest(id, {
    target_kind: "governance_image_request",
    kind: "image",
    duration: undefined,
    image: `${IMAGE_NAME}@${IMAGE_DIGEST}`,
    deciders: [{ kind: "security" }, { kind: "group", name: "platform-leads" }],
    ...extra,
  });
const IMAGE_TITLE = "Grant dana.reyes@acme.example one image, by digest";
const openWaiting = async () => {
  await userEvent.click(
    await waitFor(() => {
      const t = waitingTab();
      expect(t).toBeInTheDocument();
      return t!;
    }),
  );
};

describe("Approvals: image requests", () => {
  it("a decidable image request alone opens Waiting on you with badge 1 and draws the image card", async () => {
    serveElevation({ requests: [imageRequest("m1")] });
    renderScreen();
    await waitFor(() => expect(waitingTab()).toHaveTextContent(/Waiting on you\s*1$/));
    await openWaiting();
    expect(await screen.findByText(IMAGE_TITLE)).toBeInTheDocument();
    expect(screen.getByText(IMAGE_NAME)).toBeInTheDocument();
    expect(screen.getByText(IMAGE_DIGEST)).toBeInTheDocument();
    expect(screen.queryByText(DECIDERS_INBOX.EMPTY_TITLE)).not.toBeInTheDocument();
  });

  it("an image and an elevation request draw both cards before the approval cards, with badge 3", async () => {
    mockWaiting = [others("w1")];
    serveElevation({ requests: [elevationRequest("e1"), imageRequest("m1")] });
    renderScreen();
    await waitFor(() => expect(waitingTab()).toHaveTextContent(/Waiting on you\s*3$/));
    await openWaiting();
    const elevate = await screen.findByText(ELEVATE_TITLE);
    const image = await screen.findByText(IMAGE_TITLE);
    const approval = await screen.findByText("Reach w1.example.com");
    expect(elevate.compareDocumentPosition(approval) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(image.compareDocumentPosition(approval) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("an image and an elevation request alone give badge 2", async () => {
    serveElevation({ requests: [elevationRequest("e1"), imageRequest("m1")] });
    renderScreen();
    await waitFor(() => expect(waitingTab()).toHaveTextContent(/Waiting on you\s*2$/));
  });

  it("a security operator gets no image card and no tab", async () => {
    serveElevation({ requests: [imageRequest("m1")] });
    renderScreen({ security: true });
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    expect(screen.queryByText(IMAGE_TITLE)).not.toBeInTheDocument();
  });

  it("a request that is not decidable, is the viewer's own or is decided gets no card", async () => {
    serveElevation({
      requests: [
        imageRequest("m1", { decidable: false }),
        imageRequest("m2", { mine: true, decidable: false }),
        imageRequest("m3", { state: "applied" }),
        imageRequest("m4", { state: "rejected" }),
      ],
    });
    renderScreen();
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    expect(screen.queryByText(IMAGE_TITLE)).not.toBeInTheDocument();
  });

  it("Approve on the image card approves the request, with no dialog", async () => {
    elevationApproveMock.mockResolvedValue({});
    serveElevation({ requests: [imageRequest("m1")] });
    renderScreen();
    await openWaiting();
    await screen.findByText(IMAGE_TITLE);
    await userEvent.click(screen.getByRole("button", { name: /Approve/ }));
    expect(elevationApproveMock).toHaveBeenCalledWith("m1");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("the Decided tab draws no image row", async () => {
    serveElevation({ requests: [imageRequest("m1"), imageRequest("m2", { state: "applied" })] });
    renderScreen();
    await openWaiting();
    await screen.findByText(IMAGE_TITLE);
    await userEvent.click(screen.getByRole("tab", { name: /^Decided/ }));
    await act(async () => {});
    expect(screen.queryByText(IMAGE_TITLE)).not.toBeInTheDocument();
    expect(screen.queryByText(IMAGE_NAME)).not.toBeInTheDocument();
  });
});
