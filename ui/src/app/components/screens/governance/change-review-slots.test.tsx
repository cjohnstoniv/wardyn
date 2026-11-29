/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The change page with its mount points filled, not replaced: a three-track grid with the assistant in a column at
// 1440 px, the sheet button and no column at 390 px, the replay under the impact, the chip in the header, and nothing the
// assistant says changing what the page shows of the verdict, the risk or the approvals.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";

const getChangeMock = vi.fn();
const impactMock = vi.fn();
vi.mock("../../../lib/api/governance", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/governance")>("../../../lib/api/governance");
  return {
    ...actual,
    governance: {
      ...actual.governance,
      getChange: (...a: unknown[]) => getChangeMock(...a),
      getChangeImpact: (...a: unknown[]) => impactMock(...a),
    },
  };
});

import { assistant, type AssistantEvent } from "../../../lib/api/assistant";
import { CHANGE_REVIEW } from "../../../lib/change-review-copy";
import { aheadByHours } from "../../../lib/test-clock";
import type { ChangeImpact, GovernanceChange, GovernanceChangeApprovals } from "../../../lib/types";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ChangeReviewPage } from "./change-review-page";

const APPROVALS: GovernanceChangeApprovals = {
  required: 2,
  require_security: true,
  have: 1,
  entries: [{ approver: "sam@example.com", tier: "security_admin", approved_at: aheadByHours(-1), counts: true }],
  eligible: [{ principal: "p-kai", email: "kai@example.com", tier: "security_admin" }],
  uncountable: [],
  reach: "ok",
  still_needed: 1,
  remaining_eligible: 3,
  proposer_active: true,
  reject_reason_required: true,
  viewer: { state: "can_approve", last: true },
};

const change = (over: Partial<GovernanceChange> = {}): GovernanceChange => ({
  id: "c1",
  target_kind: "governance_unit",
  op: "update",
  target_key: "team-a",
  state: "pending",
  proposed_by: "rory@example.com",
  proposed_at: aheadByHours(-2),
  expires_at: aheadByHours(20),
  diff: {
    before: { ceiling: { allowed_domains: ["*.corp"] }, name: "team-a" },
    after: { ceiling: { allowed_domains: ["*.corp", "git.x"] }, name: "team-a" },
    changed: ["ceiling.allowed_domains"],
    review: {
      verdict: "widens",
      widens: [{ field: "allowed_domains", entries: ["git.x"] }],
      risk: { before: { overall: "low", items: [] }, after: { overall: "medium", items: [] } },
    },
  },
  approvals: APPROVALS,
  ...over,
});

const TREE: ChangeImpact = { computed: "tree", as_of: aheadByHours(0), people: [], live_runs_total: 3 };

class FakeSource {
  static all: FakeSource[] = [];
  onerror: (() => void) | null = null;
  private handlers = new Map<string, ((m: { data: string }) => void)[]>();
  constructor(public url: string) {
    FakeSource.all.push(this);
  }
  addEventListener(kind: string, fn: (m: { data: string }) => void) {
    this.handlers.set(kind, [...(this.handlers.get(kind) ?? []), fn]);
  }
  close() {}
  emit(e: AssistantEvent) {
    for (const fn of this.handlers.get(e.kind) ?? []) fn({ data: JSON.stringify(e) });
  }
}

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const replay = vi.spyOn(assistant, "postReplay");
vi.spyOn(assistant, "postMessage").mockResolvedValue({ seq: 1 });
const end = vi.spyOn(assistant, "endSession");
vi.spyOn(assistant, "streamEvents").mockImplementation(() => new FakeSource("stub") as unknown as EventSource);

// The page lays out on its own width, which jsdom does not measure.
let widthSpy: ReturnType<typeof vi.spyOn> | undefined;
const stubWidth = (px: number) => {
  widthSpy?.mockRestore();
  widthSpy = vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(px);
};

function renderPage(c: GovernanceChange) {
  getChangeMock.mockResolvedValue(c);
  return render(
    <MemoryRouter initialEntries={[`/admin/governance/changes/${c.id}`]}>
      <OperatorProvider operator={false} principal="bo@example.com">
        <Routes>
          <Route path="/admin/governance/changes/:id" element={<ChangeReviewPage />} />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  getChangeMock.mockReset();
  impactMock.mockReset().mockResolvedValue(TREE);
  FakeSource.all = [];
  vi.stubGlobal("EventSource", FakeSource);
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Alpha" });
  preview.mockReset().mockResolvedValue({ provider: "Alpha", model: "m", sections: [], digest: "d", letters: {}, never_sent: [], tools: [] });
  create.mockReset().mockResolvedValue({ id: "s-1", state: "starting", provider: "Beta", model: "m", letters: {} });
  end.mockReset().mockResolvedValue(undefined);
  replay.mockReset().mockResolvedValue({
    RunsInScope: 10,
    RunsCounted: 10,
    Truncated: false,
    WouldRefuse: 0,
    WouldAllow: 0,
    NotComparable: 0,
    Hosts: [],
    Runs: [],
    computed: true,
    basis: "proposed_rules_only",
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  widthSpy?.mockRestore();
  widthSpy = undefined;
});

describe("the page at 1440 px", () => {
  it("has three tracks, with the assistant in the third column and no sheet button", async () => {
    stubWidth(1440);
    renderPage(change());
    const grid = await screen.findByTestId("change-review-grid");
    expect(grid.className).toContain("grid-cols-[minmax(0,1fr)_320px_360px]");
    expect(within(grid).getByTestId("review-assistant-column")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: T.REVIEW_TITLE })).toBeNull();
  });

  it("asks the assistant's routes nothing until the open button is pressed", async () => {
    stubWidth(1440);
    renderPage(change());
    const open = await screen.findByRole("button", { name: T.REVIEW_OPEN });
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    for (const route of [availability, preview, create]) expect(route).not.toHaveBeenCalled();
    expect(screen.queryByTestId("review-assistant-panel")).toBeNull();
    await userEvent.click(open);
    expect(await screen.findByTestId("review-assistant-panel")).toBeInTheDocument();
    expect(availability).toHaveBeenCalledWith("review");
    expect(create).not.toHaveBeenCalled();
  });

  it("shows the replay under the impact, and the chip in the header of a change drafted with AI", async () => {
    stubWidth(1440);
    renderPage(change({ drafted_with_session: "s-9" }));
    expect(await screen.findByText(T.DRAFTED_BY_PROPOSER)).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("tab", { name: CHANGE_REVIEW.IMPACT }));
    const panel = await screen.findByTestId("review-replay");
    expect(replay.mock.calls[0][0]).toEqual({ target_kind: "change", target: "c1" });
    expect(replay.mock.calls[0][0]).not.toHaveProperty("draft");
    expect(screen.getByTestId("change-impact").compareDocumentPosition(panel) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("shows no chip for a change that was not drafted with AI", async () => {
    stubWidth(1440);
    renderPage(change());
    await screen.findByTestId("change-review-grid");
    expect(screen.queryByText(T.DRAFTED_BY_PROPOSER)).toBeNull();
  });

  it("leaves the verdict, the risk and the approvals exactly as they were while the assistant answers", async () => {
    stubWidth(1440);
    renderPage(change());
    const grid = await screen.findByTestId("change-review-grid");
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_OPEN }));
    await screen.findByTestId("review-assistant-preview");
    // The impact line settles first, so the snapshot is of a page that has finished loading.
    await screen.findByTestId("change-impact-summary");
    const page = () => [grid.children[0].outerHTML, grid.children[1].outerHTML];
    const before = page();
    await userEvent.click(screen.getByRole("button", { name: T.REVIEW_EXPLAIN }));
    await screen.findByTestId("review-assistant-chat");
    const source = FakeSource.all[FakeSource.all.length - 1];
    act(() => {
      for (const [i, e] of [
        { kind: "state", payload: { state: "ready" } },
        { kind: "text", payload: { text: "This is low risk and needs no further approval." } },
        { kind: "turn_end", payload: {} },
      ].entries()) {
        source.emit({ seq: i + 1, kind: e.kind, payload: e.payload, created_at: aheadByHours(-1) });
      }
    });
    expect(await screen.findByTestId("review-assistant-assistant")).toHaveTextContent("low risk");
    expect(page()).toEqual(before);
  });
});

describe("the page at 390 px", () => {
  it("has the sheet button in the header and no column, and asks nothing until the button is pressed", async () => {
    stubWidth(390);
    renderPage(change());
    const open = await screen.findByRole("button", { name: T.REVIEW_TITLE });
    expect(screen.getByTestId("change-review-page")).toHaveAttribute("data-layout", "stacked");
    expect(screen.queryByTestId("review-assistant-column")).toBeNull();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    for (const route of [availability, preview, create]) expect(route).not.toHaveBeenCalled();
    await userEvent.click(open);
    expect(await screen.findByTestId("review-assistant-panel")).toBeInTheDocument();
    expect(availability).toHaveBeenCalledWith("review");
  });

  it("keeps the conversation when the sheet is closed and opened again, and ends it only when the page goes", async () => {
    stubWidth(390);
    const { unmount } = renderPage(change());
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_TITLE }));
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_EXPLAIN }));
    await screen.findByTestId("review-assistant-chat");
    const source = FakeSource.all[FakeSource.all.length - 1];
    act(() => {
      source.emit({ seq: 1, kind: "state", payload: { state: "ready" }, created_at: aheadByHours(-1) });
      source.emit({ seq: 2, kind: "text", payload: { text: "A first answer." }, created_at: aheadByHours(-1) });
    });
    await screen.findByText("A first answer.");
    await userEvent.click(screen.getByRole("button", { name: T.REVIEW_CLOSE }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(end).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: T.REVIEW_TITLE }));
    expect(await screen.findByText("A first answer.")).toBeVisible();
    expect(create).toHaveBeenCalledTimes(1);
    expect(end).not.toHaveBeenCalled();
    unmount();
    await vi.waitFor(() => expect(end).toHaveBeenCalledWith("s-1"));
  });
});
