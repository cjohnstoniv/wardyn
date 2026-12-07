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

describe("Waiting on you — who gets the tab", () => {
  it("a security operator never gets it, even with rows that carry requested_by", async () => {
    mockPending = [egress("p1")];
    mockWaiting = [others("w1")];
    renderScreen({ security: true });
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    expect(knowsMock).not.toHaveBeenCalled();
    expect(waitingMock).not.toHaveBeenCalled();
  });

  it("an older server (the probe says it does not know decidable_by) gets no tab", async () => {
    mockKnows = false;
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(knowsMock).toHaveBeenCalledTimes(1));
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    expect(waitingMock).not.toHaveBeenCalled();
  });

  it("a probe that fails draws no tab and nothing else", async () => {
    knowsMock.mockRejectedValueOnce(new Error("503"));
    mockWaiting = [others("w1")];
    renderScreen();
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
  });

  it("a probe that could not tell is asked again on the next poll, and its yes draws the tab", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    knowsMock.mockResolvedValueOnce(null as never);
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(knowsMock).toHaveBeenCalledTimes(1));
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    expect(knowsMock).toHaveBeenCalledTimes(2);
  });

  it("a late ask that could not tell does not take back a yes another ask got", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    let late: (v: boolean | null) => void = () => {};
    knowsMock.mockImplementationOnce(() => new Promise((r) => (late = r)) as never);
    knowsMock.mockResolvedValueOnce(true);
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(knowsMock).toHaveBeenCalledTimes(1));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await act(async () => {
      late(null);
    });
    expect(waitingTab()).toBeInTheDocument();
  });

  it("an older server's no is final: the poll does not ask again", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    mockKnows = false;
    renderScreen();
    await waitFor(() => expect(knowsMock).toHaveBeenCalledTimes(1));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(knowsMock).toHaveBeenCalledTimes(1);
  });

  it("no tab until a row carries requested_by; drawn after, and still drawn when a later read has none", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    mockWaiting = [egress("own1", { deciders: ["owner", "group:eng-leads"] })];
    renderScreen();
    await waitFor(() => expect(waitingMock).toHaveBeenCalledTimes(1));
    await act(async () => {});
    expect(waitingTab()).not.toBeInTheDocument();

    mockWaiting = [others("w1")];
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());

    mockWaiting = [];
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(waitingMock.mock.calls.length).toBeGreaterThanOrEqual(3);
    expect(waitingTab()).toBeInTheDocument();
  });

  it("the badge equals the row count, and there is none at zero", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    mockWaiting = [others("w1"), others("w2"), others("w3")];
    renderScreen();
    const tab = await waitFor(() => {
      const t = waitingTab();
      expect(t).toBeInTheDocument();
      return t!;
    });
    expect(tab).toHaveTextContent(/Waiting on you\s*3$/);
    mockWaiting = [];
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    await waitFor(() => expect(waitingTab()).toHaveTextContent(/^Waiting on you$/));
  });

  it("the help line shows only while the tab is drawn", async () => {
    renderScreen();
    await screen.findByRole("tab", { name: /^Pending/ });
    await act(async () => {});
    expect(screen.queryByText(DECIDERS_INBOX.HELP)).not.toBeInTheDocument();
  });

  it("the help line shows with the tab", async () => {
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    expect(screen.getByText(DECIDERS_INBOX.HELP)).toBeInTheDocument();
  });

  it("?tab=waiting with the tab not drawn shows Pending", async () => {
    mockKnows = false;
    mockPending = [egress("p1")];
    renderScreen({ url: "/approvals?tab=waiting" });
    expect(await screen.findByText("Reach p1.example.com")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: /^Pending/ })).toHaveAttribute("data-state", "active");
  });

  it("?tab=waiting round-trips: it opens the tab once drawn and the tab writes it back", async () => {
    mockWaiting = [others("w1")];
    renderScreen({ url: "/approvals?tab=waiting" });
    await waitFor(() => expect(waitingTab()).toHaveAttribute("data-state", "active"));
    await userEvent.click(screen.getByRole("tab", { name: /^Pending/ }));
    expect(screen.getByTestId("search")).toHaveTextContent("");
    await userEvent.click(waitingTab()!);
    expect(screen.getByTestId("search")).toHaveTextContent("?tab=waiting");
  });
});

describe("Waiting on you — the tab's body", () => {
  it("lists the rows with the Requested by row, no Open run link and no run read", async () => {
    mockWaiting = [others("w1"), others("w2", { second_human: true })];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!);
    expect(await screen.findByText("Reach w1.example.com")).toBeInTheDocument();
    expect(screen.getAllByText("dana.reyes@acme.example")).toHaveLength(2);
    expect(screen.getAllByText("4f2a91c0")).toHaveLength(2);
    expect(screen.getAllByText(DECIDERS_INBOX.CANT_OPEN_RUN)).toHaveLength(2);
    expect(screen.queryByRole("link", { name: /open run/i })).not.toBeInTheDocument();
    expect(screen.getAllByText(DECIDERS_INBOX.DECIDED_BY_LABEL)[0].closest("p")).toHaveTextContent(
      "Decided by: the run's owner, admins of this unit or a security admin",
    );
    expect(screen.getAllByText(DECIDERS_INBOX.SECOND_PERSON)).toHaveLength(1);
    expect(getRun).not.toHaveBeenCalled();
  });

  it("an own row on the tab still reads the run (it can be opened) and says you", async () => {
    mockWaiting = [others("w1"), egress("own1", { deciders: ["owner", "group:eng-leads"] })];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!);
    await screen.findByText("Reach own1.example.com");
    await waitFor(() => expect(getRun).toHaveBeenCalledTimes(1));
    const lines = screen.getAllByText(DECIDERS_INBOX.DECIDED_BY_LABEL).map((l) => l.closest("p")!.textContent);
    expect(lines).toContain("Decided by: you or the eng-leads group");
  });

  it("Approve is enabled for a non-security decider on someone else's egress row, even under an ungranted host", async () => {
    mockCaps = { ...mockCaps, enforcement: { egress_host: true } };
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!);
    await screen.findByText("Reach w1.example.com");
    expect(screen.getByRole("button", { name: /^approve$/i })).toBeEnabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeEnabled();
  });

  it("empty: the state with See decided, which opens the Decided tab", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!, { advanceTimers: vi.advanceTimersByTimeAsync });
    mockWaiting = [];
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(await screen.findByText(DECIDERS_INBOX.EMPTY_TITLE)).toBeInTheDocument();
    expect(screen.getByText(DECIDERS_INBOX.EMPTY_BODY)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: DECIDERS_INBOX.EMPTY_ACTION }), { advanceTimers: vi.advanceTimersByTimeAsync });
    expect(screen.getByRole("tab", { name: /^Decided/ })).toHaveAttribute("data-state", "active");
  });

  it("truncated: the note sits above the cards and the cards stay", async () => {
    mockTruncated = true;
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!);
    const note = await screen.findByText(DECIDERS_INBOX.TRUNCATED);
    const card = screen.getByText("Reach w1.example.com");
    expect(note.compareDocumentPosition(card) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("a failed poll keeps the cards on screen", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    mockWaiting = [others("w1")];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!, { advanceTimers: vi.advanceTimersByTimeAsync });
    await screen.findByText("Reach w1.example.com");
    waitingMock.mockRejectedValueOnce(new Error("503"));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(screen.getByText("Reach w1.example.com")).toBeInTheDocument();
    expect(screen.getByText(DECIDERS_INBOX.UNAVAILABLE)).toBeInTheDocument();
    // The next read that lands takes the notice away.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(screen.queryByText(DECIDERS_INBOX.UNAVAILABLE)).not.toBeInTheDocument();
    expect(screen.getByText("Reach w1.example.com")).toBeInTheDocument();
  });
});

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
    async function openFor(host: string, url = "/approvals") {
      vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
      approveMock.mockResolvedValue({});
      renderScreen({ url });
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
      await screen.findByText("Reach b1.example.com");
      await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
      const dialog = await screen.findByRole("dialog");
      mockPending = [others("b1")];
      await pollOnce();
      expect(within(screen.getByRole("dialog")).getByRole("radio", { name: /^This run/ })).toBeDisabled();
      expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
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

describe("Pending cards — a security operator", () => {
  it("reads the run's owner, not you, for the owner entry", async () => {
    mockPending = [egress("p1", { deciders: ["owner", "security"] })];
    renderScreen({ security: true });
    await screen.findByText("Reach p1.example.com");
    expect(screen.getByText(DECIDERS_INBOX.DECIDED_BY_LABEL).closest("p")).toHaveTextContent(
      "Decided by: the run's owner or a security admin",
    );
  });
});

const KEY = "0123456789abcdef".repeat(4);
const mcpRow = (id: string, extra: Partial<ApprovalRequest> = {}): ApprovalRequest => ({
  id,
  run_id: "4f2a91c0-1111-2222-3333-444455556666",
  kind: "tool_call",
  requested_scope: {
    tool: "mcp__jira__delete_issue",
    mcp_server: "jira",
    mcp_host: "jira.example.com",
    arguments: { id: 1 },
    call_sha256: KEY,
  },
  call_text: { arguments: '{\n  "id": 1\n}' },
  state: "PENDING",
  requested_at: NOW,
  ...extra,
});
const pushRow = (id: string, extra: Partial<ApprovalRequest> = {}): ApprovalRequest => ({
  id,
  run_id: "4f2a91c0-1111-2222-3333-444455556666",
  kind: "push_content",
  requested_scope: {
    repo: "github.com/acme/widgets",
    branch: "refs/heads/feature/x",
    acts_as: "github_token:11111111-1111-1111-1111-111111111111",
    paths: ["a.txt"],
    paths_total: 1,
    commits: ["deadbeef".repeat(5)],
    paths_digest: "a".repeat(64),
    acts_as_kind: "github_app",
    acts_as_label: "dana@acme.example",
  },
  state: "PENDING",
  requested_at: NOW,
  ...extra,
});
const adoRow = (id: string, extra: Partial<ApprovalRequest> = {}): ApprovalRequest => ({
  id,
  run_id: "4f2a91c0-1111-2222-3333-444455556666",
  grant_id: "grant_1",
  kind: "tool_call",
  requested_scope: {
    lane: "azure_devops",
    provider_id: "row_1",
    org: "acme",
    grant_id: "grant_1",
    capability: "code_write",
    repo: "payments-api",
    ref_class: "",
    tool: "Azure DevOps",
    cmd: "Push commits (code_write) in acme/payments-api",
  },
  state: "PENDING",
  requested_at: NOW,
  ...extra,
});
const enabledApproves = () =>
  screen.queryAllByRole("button", { name: /^approve/i }).filter((b) => !(b as HTMLButtonElement).disabled);

describe("The other cards' decide gate", () => {
  const kinds: [string, (id: string, extra?: Partial<ApprovalRequest>) => ApprovalRequest, string][] = [
    ["MCP call", mcpRow, "mcp-call-card"],
    ["push", pushRow, "push-content-card"],
    ["Azure DevOps", adoRow, "ado-capability-card"],
  ];
  it.each(kinds)("a non-security decider on the Waiting tab can approve a %s card", async (_name, make, testId) => {
    mockWaiting = [make("w1", { requested_by: "dana.reyes@acme.example", deciders: ["group:eng-leads"] })];
    renderScreen();
    await waitFor(() => expect(waitingTab()).toBeInTheDocument());
    await userEvent.click(waitingTab()!);
    const card = await screen.findByTestId(testId);
    // The MCP card's button reads "Approve once": one call, decided once.
    expect(within(card).getByRole("button", { name: /^approve/i })).toBeEnabled();
    expect(within(card).getByRole("button", { name: /^deny/i })).toBeEnabled();
    expect(getRun).not.toHaveBeenCalled();
  });

  it.each(kinds)("a Pending-tab non-owner is still disabled on a %s card", async (_name, make, testId) => {
    mockKnows = false;
    mockPending = [make("p1", { decidable: false })];
    renderScreen();
    const card = await screen.findByTestId(testId);
    await act(async () => {});
    expect(within(card).queryAllByRole("button", { name: /^approve/i }).filter((b) => !(b as HTMLButtonElement).disabled)).toHaveLength(0);
    expect(enabledApproves()).toHaveLength(0);
  });
});

describe("Decided rows — the basis line", () => {
  const decided = (id: string, basis?: string): ApprovalRequest => ({
    ...egress(id),
    state: "APPROVED",
    decided_by: "dana.reyes",
    decided_at: NOW,
    ...(basis !== undefined ? { decision_basis: basis } : {}),
  });
  const openDecided = async () => {
    renderScreen();
    await userEvent.click(await screen.findByRole("tab", { name: /^Decided/ }));
  };

  it("says each of the five fixed bases, and none for an absent or unknown basis", async () => {
    mockKnows = false;
    mockDecided.APPROVED = [
      decided("a", "owner"),
      decided("b", "group:eng-leads"),
      decided("c", "security"),
      decided("d", "policy"),
      decided("e", "admin_token"),
      decided("f"),
      decided("g", "mystery"),
    ];
    await openDecided();
    await screen.findByText("Reach a.example.com");
    expect(screen.getByText("Decided as the run's owner")).toBeInTheDocument();
    expect(screen.getByText("Decided as a member of the eng-leads group")).toBeInTheDocument();
    expect(screen.getByText("Decided as a security admin")).toBeInTheDocument();
    expect(screen.getByText("Decided by an approval rule, not a person")).toBeInTheDocument();
    expect(screen.getByText("Decided with the admin token")).toBeInTheDocument();
    expect(screen.getAllByText(/^Decided (as|by|with)/)).toHaveLength(5);
    // No unit-admin basis on screen: nothing asked for names.
    expect(governanceMock).not.toHaveBeenCalled();
    // The by/when meta is unchanged.
    expect(screen.getAllByText(/^by dana\.reyes · /)).toHaveLength(7);
  });

  it("names the unit for unit_admin:<id> from the governance names and the listed profiles", async () => {
    mockKnows = false;
    mockGovernance = () => Promise.resolve({ unit_names: { u1: "Payments" }, profiles: [{ id: "u2", name: "Platform" }] });
    mockDecided.APPROVED = [decided("a", "unit_admin:u1"), decided("b", "unit_admin:u2")];
    await openDecided();
    expect(await screen.findByText("Decided as an admin of Payments")).toBeInTheDocument();
    expect(screen.getByText("Decided as an admin of Platform")).toBeInTheDocument();
    expect(governanceMock).toHaveBeenCalledTimes(1);
  });

  it("falls back to a unit admin when the name is unknown or the governance read is refused, and does not retry", async () => {
    mockKnows = false;
    let refuse!: (e: unknown) => void;
    mockGovernance = () => new Promise((_, rej) => (refuse = rej));
    mockDecided.APPROVED = [decided("a", "unit_admin:u1")];
    await openDecided();
    await screen.findByText("Reach a.example.com");
    expect(screen.getByText("Decided as a unit admin")).toBeInTheDocument();
    await act(async () => refuse(new HttpError(403, "forbidden")));
    expect(screen.getByText("Decided as a unit admin")).toBeInTheDocument();
    expect(governanceMock).toHaveBeenCalledTimes(1);
  });
});

describe("Refusal toasts", () => {
  const openApprove = async () => {
    mockKnows = false;
    mockPending = [egress("p1", { deciders: ["owner"] })];
    renderScreen();
    await screen.findByText("Reach p1.example.com");
    await userEvent.click(screen.getByRole("button", { name: /^approve$/i }));
    const dialog = await screen.findByRole("dialog");
    await userEvent.click(within(dialog).getByRole("button", { name: /^approve$/i }));
  };

  it("not_a_decider reads as its own toast with the server's sentence", async () => {
    approveMock.mockRejectedValue(new HttpError(403, "only the run's owner or an admin of this unit decides this", "not_a_decider"));
    await openApprove();
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(DECIDERS_INBOX.TOAST_NOT_A_DECIDER, {
        description: "only the run's owner or an admin of this unit decides this",
      }),
    );
    expect(DECIDERS_INBOX.TOAST_NOT_A_DECIDER).toBe("Someone else decides this request");
  });

  it("decision_scope_above_rule reads as its own toast with the server's sentence", async () => {
    approveMock.mockRejectedValue(new HttpError(403, "this unit allows nothing wider than until", "decision_scope_above_rule"));
    await openApprove();
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(DECIDERS_INBOX.TOAST_SCOPE_ABOVE_RULE, {
        description: "this unit allows nothing wider than until",
      }),
    );
    expect(DECIDERS_INBOX.TOAST_SCOPE_ABOVE_RULE).toBe("That choice is wider than this unit allows");
  });

  it("deciders_unreadable reads as its own toast with a fixed body", async () => {
    approveMock.mockRejectedValue(new HttpError(503, "could not read deciders", "deciders_unreadable"));
    await openApprove();
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(DECIDERS_INBOX.TOAST_UNREADABLE, {
        description: DECIDERS_INBOX.TOAST_UNREADABLE_BODY,
      }),
    );
    expect(DECIDERS_INBOX.TOAST_UNREADABLE).toBe("Couldn't check who decides this");
    expect(DECIDERS_INBOX.TOAST_UNREADABLE_BODY).toBe("Nothing was decided. Try again in a moment.");
  });

  it("any other error keeps today's toast", async () => {
    approveMock.mockRejectedValue(new HttpError(409, "already decided", "conflict"));
    await openApprove();
    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastError.mock.calls[0][0]).not.toBe(DECIDERS_INBOX.TOAST_NOT_A_DECIDER);
    expect(toastError.mock.calls[0][1]).toEqual({ description: "already decided" });
  });
});
