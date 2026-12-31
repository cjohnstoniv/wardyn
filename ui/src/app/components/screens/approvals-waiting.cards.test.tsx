/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Approvals screen's "Waiting on you" tab, the deciders lines on its cards, the basis line on decided rows,
// the scope cap in the Approve dialog and the three refusal toasts. The api module is mocked wholesale, as
// approvals.test.tsx does; its own reads are pinned in lib/api/approvals-decidable.test.ts.
// Its elevation-request and image-request tests are in approvals-waiting-requests.test.tsx.

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router-dom";
import type { ApprovalRequest, MeCapabilities } from "../../lib/types";
import type { GovernanceRequestList } from "../../lib/types/governance-requests";
import { setField } from "../../../test/set-field";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";
import { SECURITY_ONLY_REASON } from "../wardyn/copy";

const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn() } }));

let mockKnows = true;
let mockPending: ApprovalRequest[] = [];
// When set, the next PENDING read is held until this promise settles.
let mockPendingGate: Promise<void> | null = null;
// The rows the last PENDING read answered with.
let servedPending: ApprovalRequest[] = [];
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
      servedPending = rows;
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
import { HttpError } from "../../lib/api/core";
import { RULES_UNREADABLE } from "../wardyn/copy/approvals";

const NOW = new Date().toISOString();
const egress = (id: string, extra: Partial<ApprovalRequest> = {}): ApprovalRequest => ({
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

describe("Pending cards — who decides", () => {
  it("an own card whose rule leaves the owner out draws the pair disabled and says someone else decides", async () => {
    mockKnows = false;
    mockPending = [egress("p1", { deciders: ["unit_admins", "security"] })];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    expect(screen.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeDisabled();
    expect(screen.getByText(DECIDERS_INBOX.SOMEONE_ELSE)).toBeInTheDocument();
    expect(screen.queryByText(SECURITY_ONLY_REASON)).not.toBeInTheDocument();
    expect(screen.getByText(DECIDERS_INBOX.DECIDED_BY_LABEL).closest("p")).toHaveTextContent(
      "Decided by: admins of this unit or a security admin",
    );
  });

  it("an own card whose rule names the owner keeps working buttons", async () => {
    mockKnows = false;
    mockPending = [egress("p1", { deciders: ["owner", "group:eng-leads"] })];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    expect(screen.getByRole("button", { name: /^approve$/i })).toBeEnabled();
    expect(screen.queryByText(DECIDERS_INBOX.SOMEONE_ELSE)).not.toBeInTheDocument();
  });

  it("a card with no deciders draws none of the new lines", async () => {
    mockKnows = false;
    mockPending = [egress("p1")];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    expect(screen.queryByText(DECIDERS_INBOX.DECIDED_BY_LABEL)).not.toBeInTheDocument();
    expect(screen.queryByText(DECIDERS_INBOX.CANT_OPEN_RUN)).not.toBeInTheDocument();
  });

  it("the Approve dialog offers nothing wider than the rule's max_scope", async () => {
    mockKnows = false;
    mockPending = [egress("p1", { deciders: ["owner"], max_scope: "until" })];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("radio", { name: /^This run/ })).toBeDisabled();
    expect(within(dialog).getByRole("radio", { name: /^Always/ })).toBeDisabled();
    expect(within(dialog).getByRole("radio", { name: /^Until/ })).toBeEnabled();
  });

  it("a request capped at Once opens on Once, with the rest disabled, and approves with the Once args", async () => {
    mockKnows = false;
    approveMock.mockReset().mockResolvedValue({});
    mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" })];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
    for (const name of [/^Until/, /^This run/, /^Always/]) expect(within(dialog).getByRole("radio", { name })).toBeDisabled();
    await userEvent.click(within(dialog).getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("p1", "", { scope: "once", until: undefined });
  });

  describe("a cap that changes under an open Approve dialog", () => {
    const pollOnce = () => act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
    // The page draws Pending until it knows the Waiting on you tab applies, so a request in both lists has two cards
    // in turn: a click before the switch lands on the one about to go.
    const waitingShown = () => screen.findByRole("tab", { name: /^waiting on you/i, selected: true });
    // The tab is drawn once its own list has been read; an open dialog hides it from the accessibility tree.
    const waitingRead = () => screen.findByRole("tab", { name: /^waiting on you/i, hidden: true });
    async function openFor(host: string, url = "/approvals") {
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen({ url });
      if (url.includes("tab=waiting")) await waitingShown();
      await screen.findByText(`Reach ${host}.example.com`);
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      setField(within(dialog).getByRole("textbox"), "checked it");
      expect(within(dialog).getByRole("radio", { name: /^This run/ })).toHaveAttribute("aria-checked", "true");
      return dialog;
    }
const expectGone = () => {
      const dialog = within(screen.getByRole("dialog"));
      expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(DECIDERS_INBOX.REQUEST_GONE);
      expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
      expect(approveMock).not.toHaveBeenCalled();
    };
    const expectOnceKeptReason = async () => {
      const dialog = screen.getByRole("dialog");
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
      expect((within(dialog).getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked it");
      await userEvent.click(within(dialog).getByRole("button", { name: /^approve$/i }));
      await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    };

    it("narrows to Once, keeps the reason and sends Once when the pending list brings a Once cap", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "run" })];
      await openFor("p1");
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" })];
      await pollOnce();
      await expectOnceKeptReason();
      expect(approveMock).toHaveBeenCalledWith("p1", "checked it", { scope: "once", until: undefined });
    });

    it("does the same when the Waiting on you list brings the Once cap", async () => {
      mockWaiting = [others("w1", { max_scope: "run" })];
      await openFor("w1", "/approvals?tab=waiting");
      mockWaiting = [others("w1", { max_scope: "once" })];
      await pollOnce();
      await expectOnceKeptReason();
      expect(approveMock).toHaveBeenCalledWith("w1", "checked it", { scope: "once", until: undefined });
    });

    it("takes the tighter cap when the request is in both lists", async () => {
      mockPending = [others("b1", { max_scope: "run" })];
      mockWaiting = [others("b1", { max_scope: "run" })];
      await openFor("b1");
      await waitingRead();
      mockWaiting = [others("b1", { max_scope: "once" })];
      await pollOnce();
      await expectOnceKeptReason();
    });

    it("sends nothing on a click in the same turn as the tighter answer; the next click sends Once", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "run" })];
      await openFor("p1");
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" })];
      let release: () => void = () => {};
      mockPendingGate = new Promise<void>((res) => (release = res));
      await pollOnce();
      await act(async () => {
        release();
        await new Promise((r) => setTimeout(r, 0));
        // The answer has been taken and the dialog has not re-rendered yet: it still shows This run.
        expect(screen.getByRole("radio", { name: /^This run/ })).toHaveAttribute("aria-checked", "true");
        fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i }));
      });
      expect(approveMock).not.toHaveBeenCalled();
      await expectOnceKeptReason();
      expect(approveMock).toHaveBeenCalledWith("p1", "checked it", { scope: "once", until: undefined });
    });

    it("lifts the cap, keeping Once and the reason, when a later read holds the request with no cap", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      setField(within(dialog).getByRole("textbox"), "checked it");
      expect(within(dialog).getByRole("radio", { name: /^This run/ })).toBeDisabled();
      mockPending = [egress("p1", { deciders: ["owner"] })];
      await pollOnce();
      const now = within(screen.getByRole("dialog"));
      expect(now.getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
      expect((now.getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked it");
      expect(now.getByRole("radio", { name: /^This run/ })).toBeEnabled();
      await userEvent.click(now.getByRole("radio", { name: /^This run/ }));
      await userEvent.click(now.getByRole("button", { name: /^approve$/i }));
      await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
      expect(approveMock).toHaveBeenCalledWith("p1", "checked it");
    });

    it("keeps the tighter cap when the other list still carries one", async () => {
      mockPending = [others("b1", { max_scope: "once" })];
      mockWaiting = [others("b1", { max_scope: "once" })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      renderScreen();
      await waitingRead();
      await screen.findByText("Reach b1.example.com");
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      mockPending = [others("b1")];
      await pollOnce();
      // The Pending read saw the uncapped row, and the Waiting one still caps the dialog.
      expect(servedPending).toBe(mockPending);
      expect(within(screen.getByRole("dialog")).getByRole("radio", { name: /^This run/ })).toBeDisabled();
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
      mockWaiting = [others("b1")];
      await pollOnce();
      expect(within(screen.getByRole("dialog")).getByRole("radio", { name: /^This run/ })).toBeEnabled();
    });

    it("cannot be submitted when the request is in neither list any more", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" }), egress("p2", { deciders: ["owner"] })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
      const dialog = await screen.findByRole("dialog");
      mockPending = [egress("p2", { deciders: ["owner"] })];
      await pollOnce();
      expect(dialog).toBeInTheDocument();
      expectGone();
    });

    it("sends nothing on a click in the same turn as the request leaving both lists", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" }), egress("p2", { deciders: ["owner"] })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
      const dialog = await screen.findByRole("dialog");
      setField(within(dialog).getByRole("textbox"), "checked it");
      // The cap is lifted and This run is chosen on purpose.
      mockPending = [egress("p1", { deciders: ["owner"] }), egress("p2", { deciders: ["owner"] })];
      await pollOnce();
      await userEvent.click(within(screen.getByRole("dialog")).getByRole("radio", { name: /^This run/ }));
      // Then a page without the request arrives, and the click lands in the same turn.
      mockPending = [egress("p2", { deciders: ["owner"] })];
      let release: () => void = () => {};
      mockPendingGate = new Promise<void>((res) => (release = res));
      await pollOnce();
      await act(async () => {
        release();
        await new Promise((r) => setTimeout(r, 0));
        expect(screen.getByRole("radio", { name: /^This run/ })).toHaveAttribute("aria-checked", "true");
        fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i }));
      });
      expect(approveMock).not.toHaveBeenCalled();
      expectGone();
      expect((within(screen.getByRole("dialog")).getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked it");
    });

    it("opens under the tighter cap when the clicked card is looser than the other list, and cannot be submitted when both rows go", async () => {
      mockPending = [others("b1", { max_scope: "run" })];
      mockWaiting = [others("b1", { max_scope: "once" })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      renderScreen();
      await waitingRead();
      await screen.findByText("Reach b1.example.com");
      await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
      const dialog = await screen.findByRole("dialog");
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
      mockPending = [];
      mockWaiting = [];
      await pollOnce();
      expectGone();
    });

    it("opens under the newest answer's cap when the old Run card is clicked in the same turn it arrives, and cannot be submitted when the row goes", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "run" })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" })];
      let release: () => void = () => {};
      mockPendingGate = new Promise<void>((res) => (release = res));
      await pollOnce();
      await act(async () => {
        release();
        await new Promise((r) => setTimeout(r, 0));
        // The Once answer has been taken and the card has not re-rendered: the dialog opens from the old Run card.
        fireEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      });
      const dialog = await screen.findByRole("dialog");
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
      mockPending = [];
      await pollOnce();
      expectGone();
    });

    it("keeps a cap narrowed while open, and cannot be submitted once the request drops out of both lists", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "run" }), egress("p2", { deciders: ["owner"] })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
      const dialog = await screen.findByRole("dialog");
      setField(within(dialog).getByRole("textbox"), "checked it");
      mockPending = [egress("p1", { deciders: ["owner"], max_scope: "once" }), egress("p2", { deciders: ["owner"] })];
      await pollOnce();
      expect(within(screen.getByRole("dialog")).getByRole("radio", { name: /^This run/ })).toBeDisabled();
      mockPending = [egress("p2", { deciders: ["owner"] })];
      await pollOnce();
      expectGone();
      expect((within(screen.getByRole("dialog")).getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked it");
    });

    it("cannot be submitted after a Waiting on you read lands without the request, and stays usable when that read fails", async () => {
      mockWaiting = [others("w1", {})];
      const dialog0 = await openFor("w1", "/approvals?tab=waiting");
      expect(dialog0).toBeInTheDocument();
      waitingMock.mockRejectedValueOnce(new Error("503"));
      await pollOnce();
      expect(within(screen.getByRole("dialog")).queryByTestId("decide-off-note")).toBeNull();
      expect(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i })).toBeEnabled();
      mockWaiting = [];
      await pollOnce();
      expectGone();
    });

    it("judges a dialog opened from Waiting on you by that list's row, not by an older copy in Pending", async () => {
      mockPending = [others("w1", {})];
      mockWaiting = [others("w1", { decidable: true })];
      await openFor("w1", "/approvals?tab=waiting");
      // The Waiting on you list now marks the request with no yes; Pending still holds the old, unmarked copy.
      mockWaiting = [others("w1", { rules_unreadable: true })];
      await pollOnce();
      const dialog = within(screen.getByRole("dialog"));
      expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(RULES_UNREADABLE.RETRY_ONLY);
      expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
      expect(approveMock).not.toHaveBeenCalled();
    });

    it("sends nothing from an old Waiting on you kubectl card once that list has dropped the body, whatever Pending holds", async () => {
      const kube = (over: Partial<ApprovalRequest> = {}) =>
        others("k1", {
          kind: "tool_call",
          requested_scope: { cluster: "k8s.example", namespace: "staging", method: "PATCH", path: "/apis/apps/v1/namespaces/staging/deployments/web", call_sha256: "5be1c09f7a2d".padEnd(64, "0"), hold_seconds: 90 },
          held: true,
          decidable: true,
          call_text: { arguments: "{}" },
          ...over,
        });
      mockPending = [kube()];
      mockWaiting = [kube()];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      renderScreen({ url: "/approvals?tab=waiting" });
      await waitingShown();
      await screen.findByRole("button", { name: /^approve once/i });
      // The Waiting on you answer without the body is taken, and the click lands before the card has re-rendered.
      let release: () => void = () => {};
      waitingMock.mockImplementationOnce(() => new Promise((res) => (release = () => res({ rows: [kube({ call_text: undefined })], truncated: false }))));
      await pollOnce();
      const button = screen.getByRole("button", { name: /^approve once/i });
      await act(async () => {
        release();
        await new Promise((r) => setTimeout(r, 0));
        fireEvent.click(button);
      });
      expect(approveMock).not.toHaveBeenCalled();
    });

    it("explains a refusal from the origin list's own read even while the other list's read fails", async () => {
      mockKnows = true;
      mockPending = [egress("p1", { deciders: ["owner"], decidable: true })];
      await openFor("p1");
      approveMock.mockRejectedValueOnce(new HttpError(403, "above the rule", "decision_scope_above_rule"));
      mockPending = [egress("p1", { deciders: ["owner"], decidable: true, rules_unreadable: true })];
      waitingMock.mockRejectedValue(new Error("503"));
      await userEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i }));
      await waitFor(() => expect(toastError).toHaveBeenCalled());
      expect(toastError.mock.calls[0][1]).toEqual({ description: RULES_UNREADABLE.AFTER_REFUSAL });
      waitingMock.mockImplementation(async () => ({ rows: mockWaiting, truncated: mockTruncated }));
    });

    it("gives no hint from the Waiting on you list once that tab is off and its read was skipped (#4688)", async () => {
      mockKnows = true;
      mockWaiting = [others("w1", { decidable: true })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockRejectedValueOnce(new HttpError(403, "above the rule", "decision_scope_above_rule"));
      const view = renderScreen({ url: "/approvals?tab=waiting" });
      await screen.findByText("Reach w1.example.com");
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      setField(within(dialog).getByRole("textbox"), "checked it");
      // The list marks the request, then the tab goes off (a security operator has no such list): later refreshes skip its read.
      mockWaiting = [others("w1", { decidable: true, rules_unreadable: true })];
      await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
      view.rerender(
        <OperatorProvider operator={false} securityOperator={true}>
          <RoleProvider role="user">
            <MemoryRouter initialEntries={["/approvals?tab=waiting"]}>
              <ApprovalsScreen />
              <LocationProbe />
            </MemoryRouter>
          </RoleProvider>
        </OperatorProvider>,
      );
      await userEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i }));
      // The ordinary refusal toast marks the end of the error path; the hint must not have been shown by then.
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(DECIDERS_INBOX.TOAST_SCOPE_ABOVE_RULE, { description: "above the rule" }));
      expect(toastError.mock.calls.some((c) => (c[1] as { description?: string } | undefined)?.description === RULES_UNREADABLE.AFTER_REFUSAL)).toBe(false);
    });

    it("keeps the narrowing when an older read comes back late", async () => {
      mockKnows = false;
      mockPending = [egress("p1", { deciders: ["owner"] }), egress("p2", { deciders: ["owner"] })];
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen();
      await screen.findByText("Reach p1.example.com");
      // A poll goes out and is held; it carries the old rows. A decision on p1 then reads the list again.
      let release: () => void = () => {};
      mockPendingGate = new Promise<void>((res) => (release = res));
      await pollOnce();
      await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
      mockPending = [egress("p2", { deciders: ["owner"], max_scope: "once" })];
      await userEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: /^approve$/i }));
      await waitFor(() => expect(screen.queryByText("Reach p1.example.com")).not.toBeInTheDocument());
      await act(async () => {
        release();
        await new Promise((r) => setTimeout(r, 0));
      });
      expect(screen.queryByText("Reach p1.example.com")).not.toBeInTheDocument();
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
    });
  });

  it("a credential request with a max_scope shows no scope menu and approves with no scope args", async () => {
    mockKnows = false;
    approveMock.mockReset().mockResolvedValue({});
    mockPending = [{ ...egress("p1", { deciders: ["owner", "security"], max_scope: "once" }), kind: "credential", requested_scope: { host: "api.example.com", secret_name: "k" } } as ApprovalRequest];
    renderScreen({ security: true });
    await screen.findAllByRole("button", { name: /^approve$/i });
    await userEvent.click(screen.getAllByRole("button", { name: /^approve$/i })[0]);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByRole("radiogroup")).toBeNull();
    await userEvent.click(within(dialog).getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock.mock.calls[0]).toHaveLength(2);
  });
});
