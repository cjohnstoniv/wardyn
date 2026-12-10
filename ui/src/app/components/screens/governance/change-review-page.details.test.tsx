/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A change's own page: the tabs at 1024 px and the stacked order with the pinned bar at 390 px, what it loads and
// when, how each decision ends, which changes read as stale, the request kinds, and the four mount points the review
// assistant fills. The fixtures follow the server's approvals block (internal/api/governance_change_approvals.go).
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { toast } from "sonner";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), warning: vi.fn() } }));

const getChangeMock = vi.fn();
const impactMock = vi.fn();
const approveMock = vi.fn();
const rejectMock = vi.fn();
const takeBackMock = vi.fn();
const noteMock = vi.fn();
vi.mock("../../../lib/api/governance", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/governance")>("../../../lib/api/governance");
  return {
    ...actual,
    governance: {
      ...actual.governance,
      getChange: (...a: unknown[]) => getChangeMock(...a),
      getChangeImpact: (...a: unknown[]) => impactMock(...a),
      approveChange: (...a: unknown[]) => approveMock(...a),
      rejectChange: (...a: unknown[]) => rejectMock(...a),
      takeBackApproval: (...a: unknown[]) => takeBackMock(...a),
      noteChange: (...a: unknown[]) => noteMock(...a),
    },
  };
});

// The four mount points, replaced by markers that record the change they were given.
const slots = vi.hoisted(() => ({ props: {} as Record<string, unknown>, column: false }));
vi.mock("./change-review-slots", async () => {
  const React = await import("react");
  const slot = (name: string) => (p: { change: unknown }) => {
    slots.props[name] = p.change;
    return React.createElement("span", { "data-testid": `slot-${name}` });
  };
  return {
    get REVIEW_ASSISTANT_COLUMN() {
      return slots.column;
    },
    ReviewAssistantColumn: slot("column"),
    ReviewAssistantSheetButton: slot("sheet"),
    ReviewReplaySlot: slot("replay"),
    ReviewHeaderChip: slot("chip"),
  };
});

import { HttpError } from "../../../lib/api/core";
import { CHANGE_APPROVALS, CHANGE_REVIEW } from "../../../lib/change-review-copy";
import { CHANGES, GOVERNANCE } from "../../../lib/governance-copy";
import { aheadByHours } from "../../../lib/test-clock";
import type { ChangeImpact, GovernanceChange, GovernanceChangeApprovals } from "../../../lib/types";
import { CHANGE_NOTE } from "../../wardyn/copy/change-note";
import { PAGE_NOT_FOUND } from "../../wardyn/copy/refusal";
import { OperatorProvider } from "../../wardyn/operator-context";
import { setField } from "../../../../test/set-field";
import { ChangeReviewPage } from "./change-review-page";

const SAMPLE_APPROVALS: GovernanceChangeApprovals = {
  required: 2,
  require_security: true,
  have: 1,
  entries: [{ approver: "sam@example.com", tier: "security_admin", approved_at: aheadByHours(-1), counts: true }],
  eligible: [{ principal: "p-kai", email: "kai@example.com", tier: "security_admin" }],
  uncountable: [{ why: "unconfirmed_people", count: 4 }],
  reach: "ok",
  still_needed: 1,
  remaining_eligible: 3,
  proposer_active: true,
  reject_reason_required: true,
  viewer: { state: "can_approve", last: true },
};

const WIDENING = {
  verdict: "widens" as const,
  widens: [{ field: "allowed_domains", entries: ["settle.partner-a.example"] }],
  risk: { before: { overall: "low" as const, items: [] }, after: { overall: "medium" as const, items: [] } },
};

function change(over: Partial<GovernanceChange> = {}): GovernanceChange {
  return {
    id: "c1",
    target_kind: "governance_unit",
    op: "update",
    target_key: "team-a",
    state: "pending",
    proposed_by: "rory@example.com",
    proposed_at: aheadByHours(-2),
    expires_at: aheadByHours(20),
    diff: {
      before: { ceiling: { allowed_domains: ["*.corp", "git.x"] }, name: "team-a" },
      after: { ceiling: { allowed_domains: ["*.corp"] }, name: "team-a" },
      changed: ["ceiling.allowed_domains"],
      review: WIDENING,
    },
    approvals: SAMPLE_APPROVALS,
    ...over,
  };
}

const TREE: ChangeImpact = { computed: "tree", as_of: aheadByHours(0), people: [], live_runs_total: 3 };

function Where() {
  const l = useLocation();
  return <p data-testid="where">{l.pathname + l.search}</p>;
}

// The page lays out on its own width, which jsdom does not measure: a page 800 px wide gets tabs, one 390 px wide is
// stacked, whatever the window is.
let widthSpy: ReturnType<typeof vi.spyOn> | undefined;
function stubWidth(wide: boolean) {
  widthSpy?.mockRestore();
  widthSpy = vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(wide ? 800 : 390);
}

function renderPage(c: GovernanceChange | Error, principal = "bo@example.com", path = `/admin/governance/changes/${(c as GovernanceChange).id}`) {
  if (c instanceof Error) getChangeMock.mockRejectedValue(c);
  else getChangeMock.mockResolvedValue(c);
  return render(
    <MemoryRouter initialEntries={[path]}>
      <OperatorProvider operator={false} principal={principal}>
        <Routes>
          <Route path="/admin/governance/changes/:id" element={<ChangeReviewPage />} />
          <Route path="/admin/governance" element={<Where />} />
          <Route path="*" element={<p>{PAGE_NOT_FOUND.TITLE}</p>} />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
}

const follows = (a: Element, b: Element) => Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
const approveButton = () => screen.getByRole("button", { name: CHANGES.APPROVE });
const rejectButton = () => screen.getByRole("button", { name: CHANGES.REJECT });

beforeEach(() => {
  for (const m of [getChangeMock, impactMock, approveMock, rejectMock, takeBackMock, noteMock]) m.mockReset();
  impactMock.mockResolvedValue(TREE);
  slots.props = {};
  slots.column = false;
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.warning).mockClear();
  stubWidth(true);
});

afterEach(() => {
  vi.unstubAllGlobals();
  widthSpy?.mockRestore();
  widthSpy = undefined;
});


describe("stale", () => {
  const STALE_IMPACT: ChangeImpact = { computed: "none", not_computed: "stale", as_of: aheadByHours(0) };

  it("before a decision, a profile change whose impact is stale says so and turns both buttons off", async () => {
    impactMock.mockResolvedValue(STALE_IMPACT);
    renderPage(change());
    const banner = await screen.findByTestId("change-stale");
    expect(banner).toHaveTextContent(
      "This change is stale: team-a changed after it was proposed. It can't apply, and its approvals are void. Ask rory@example.com to propose it again.",
    );
    expect(approveButton()).toBeDisabled();
    expect(rejectButton()).toBeDisabled();
  });

  it.each(["governance_membership", "governance_boundary"])("%s is replayed too, so its stale impact says stale", async (kind) => {
    impactMock.mockResolvedValue(STALE_IMPACT);
    renderPage(change({ target_kind: kind }));
    expect(await screen.findByTestId("change-stale")).toBeInTheDocument();
  });

  it("never infers it before a decision for a kind the impact route does not replay", async () => {
    impactMock.mockResolvedValue(STALE_IMPACT);
    renderPage(change({ target_kind: "role_mapping", target_key: "ops" }));
    await screen.findByTestId("change-approvals");
    await waitFor(() => expect(impactMock).toHaveBeenCalled());
    expect(screen.queryByTestId("change-stale")).toBeNull();
    expect(approveButton()).toBeEnabled();
  });

  it("is not read from an impact that is merely not computed", async () => {
    impactMock.mockResolvedValue({ computed: "none", not_computed: "kind", as_of: aheadByHours(0) });
    renderPage(change());
    await screen.findByTestId("change-approvals");
    await waitFor(() => expect(impactMock).toHaveBeenCalled());
    expect(screen.queryByTestId("change-stale")).toBeNull();
  });

  it("any kind reads stale once its own state says so, with both buttons off", async () => {
    renderPage(change({ target_kind: "role_mapping", target_key: "ops", state: "stale" }));
    expect(await screen.findByTestId("change-stale")).toBeInTheDocument();
    expect(approveButton()).toBeDisabled();
    expect(rejectButton()).toBeDisabled();
  });

  it("any kind reads stale once a decision answers 409 governance_change_stale", async () => {
    approveMock.mockRejectedValue(new HttpError(409, "this change is stale", "governance_change_stale"));
    renderPage(change({ target_kind: "role_mapping", target_key: "ops" }));
    await screen.findByTestId("change-approvals");
    await userEvent.click(approveButton());
    expect(await screen.findByTestId("change-stale")).toBeInTheDocument();
    expect(approveButton()).toBeDisabled();
    expect(rejectButton()).toBeDisabled();
  });
});

describe("a change one person decides", () => {
  it("shows One person decides in the panel, and today's Approve and Reject", async () => {
    renderPage(change({ approvals: undefined, approvers: [{ kind: "security" }] }));
    expect(await screen.findByText(CHANGE_APPROVALS.ONE_PERSON)).toBeInTheDocument();
    expect(screen.queryByTestId("change-approvals-progress")).toBeNull();
    expect(screen.getByLabelText(CHANGES.REASON_LABEL)).toBeInTheDocument();
    expect(approveButton()).toBeEnabled();
    expect(rejectButton()).toBeEnabled();
    expect(screen.queryByTestId("change-viewer-status")).toBeNull();
  });

  it("an own change that only security can decide keeps its note, Reject on and Approve off", async () => {
    renderPage(change({ approvals: undefined, approvers: [{ kind: "security" }] }), "rory@example.com");
    expect(await screen.findByText(CHANGE_NOTE.OWN_SECURITY_TITLE)).toBeInTheDocument();
    expect(screen.queryByText(CHANGES.OWN_NOTE)).toBeNull();
    expect(approveButton()).toBeDisabled();
    expect(rejectButton()).toBeEnabled();
  });

  it("an own change keeps OWN_NOTE when anyone but security can decide", async () => {
    renderPage(change({ approvals: undefined, approvers: [{ kind: "security" }, { kind: "unit_admin", unit_name: "Payments" }] }), "rory@example.com");
    expect(await screen.findByText(CHANGES.OWN_NOTE)).toBeInTheDocument();
    expect(screen.queryByText(CHANGE_NOTE.OWN_SECURITY_TITLE)).toBeNull();
  });
});

describe("the proposer's note", () => {
  it("shows the note as plain text after the amber notes and before the reason", async () => {
    const c = change({
      approvals: undefined,
      note: { reason: "<b>not html</b> https://example.com", ticket: "https://example.com/t/1" },
      diff: { ...change().diff, notes: ["omits the egress list"] },
    });
    renderPage(c);
    const block = await screen.findByTestId("change-note");
    expect(within(block).getByRole("heading", { name: CHANGE_NOTE.WHY_TITLE })).toBeInTheDocument();
    expect(block).toHaveTextContent("<b>not html</b> https://example.com");
    expect(block.querySelector("a, b")).toBeNull();
    expect(within(block).getByText("https://example.com/t/1").className).toContain("font-mono");
    expect(follows(screen.getByText(GOVERNANCE.OMISSION_TITLE), block)).toBe(true);
    expect(follows(block, screen.getByLabelText(CHANGES.REASON_LABEL))).toBe(true);
  });

  it("is offered Add a note only to the proposer, and Edit note when there is one", async () => {
    const { unmount } = renderPage(change({ approvals: undefined }));
    await screen.findByLabelText(CHANGES.REASON_LABEL);
    expect(screen.queryByRole("button", { name: CHANGE_NOTE.ADD })).toBeNull();
    unmount();
    renderPage(change({ approvals: undefined, note: { reason: "why" } }), "rory@example.com");
    expect(await screen.findByRole("button", { name: CHANGE_NOTE.EDIT })).toBeInTheDocument();
  });

  it("opens the form in place and hides the decider's reason and buttons while it is open", async () => {
    renderPage(change({ approvals: undefined }), "rory@example.com");
    await userEvent.click(await screen.findByRole("button", { name: CHANGE_NOTE.ADD }));
    expect(screen.getByLabelText(CHANGE_NOTE.WHY_LABEL)).toBeInTheDocument();
    expect(screen.queryByLabelText(CHANGES.REASON_LABEL)).toBeNull();
    expect(screen.queryByRole("button", { name: CHANGES.REJECT })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: CHANGE_NOTE.CANCEL }));
    expect(screen.getByLabelText(CHANGES.REASON_LABEL)).toBeInTheDocument();
  });

  it("a save toasts and shows the returned note on the page, keeping the approvals", async () => {
    noteMock.mockResolvedValue(change({ note: { reason: "Raise the cap", ticket: "CHG-1" } }));
    renderPage(change(), "rory@example.com");
    await userEvent.click(await screen.findByRole("button", { name: CHANGE_NOTE.ADD }));
    setField(screen.getByLabelText(CHANGE_NOTE.WHY_LABEL), "Raise the cap");
    setField(screen.getByLabelText(CHANGE_NOTE.TICKET_LABEL), "CHG-1");
    await userEvent.click(screen.getByRole("button", { name: CHANGE_NOTE.SAVE }));
    expect(noteMock).toHaveBeenCalledWith("c1", { reason: "Raise the cap", ticket: "CHG-1" });
    expect(toast.success).toHaveBeenCalledWith(CHANGE_NOTE.SAVED);
    expect(await screen.findByTestId("change-note")).toHaveTextContent("Raise the cap");
    expect(screen.getByRole("button", { name: CHANGE_NOTE.EDIT })).toBeInTheDocument();
    expect(screen.getByTestId("change-approvals-progress")).toBeInTheDocument();
  });

  it("a 404 on save returns to the queue, and a 409 reads the change again and keeps the refusal", async () => {
    noteMock.mockRejectedValueOnce(new HttpError(409, "no longer pending")).mockRejectedValueOnce(new HttpError(404, "gone"));
    renderPage(change({ approvals: undefined }), "rory@example.com");
    await userEvent.click(await screen.findByRole("button", { name: CHANGE_NOTE.ADD }));
    setField(screen.getByLabelText(CHANGE_NOTE.WHY_LABEL), "x");
    await userEvent.click(screen.getByRole("button", { name: CHANGE_NOTE.SAVE }));
    expect(await screen.findByText("no longer pending")).toBeInTheDocument();
    await waitFor(() => expect(getChangeMock).toHaveBeenCalledTimes(2));
    await userEvent.click(screen.getByRole("button", { name: CHANGE_NOTE.SAVE }));
    expect(await screen.findByTestId("where")).toHaveTextContent("/admin/governance?tab=changes");
  });
});

describe("what the page renders from the server's diff", () => {
  it("renders an assignment's embedded profile summary from the diff, and looks nothing up", async () => {
    renderPage(
      change({
        approvals: undefined,
        target_kind: "governance_membership",
        op: "upsert",
        diff: {
          after: {
            subject_type: "group",
            subject: "g",
            unit_id: "p9",
            priority: 0,
            unit: { id: "p9", name: "Embedded profile", ceiling: { allowed_domains: ["a.example"] }, limits: {} },
          },
          changed: ["unit_id"],
        },
      }),
    );
    const section = await screen.findByTestId("change-assigned-profile");
    expect(within(section).getByText(CHANGES.ASSIGNED_PROFILE)).toBeInTheDocument();
    expect(within(section).getByText("Embedded profile")).toBeInTheDocument();
    expect(section.textContent).toContain("a.example");
  });

  it("on an assignment, puts the notes after the profile it assigns and before the reason", async () => {
    const notes = ["first note"];
    renderPage(
      change({
        approvals: undefined,
        target_kind: "governance_membership",
        op: "upsert",
        diff: {
          after: { subject_type: "group", subject: "g", unit_id: "p9", priority: 0, unit: { id: "p9", name: "Embedded profile", ceiling: {}, limits: {} } },
          changed: ["unit_id"],
          notes,
        },
      }),
    );
    const assigned = await screen.findByText(CHANGES.ASSIGNED_PROFILE);
    expect(follows(assigned, screen.getByText(GOVERNANCE.OMISSION_TITLE))).toBe(true);
    expect(follows(screen.getByText(notes[0]), screen.getByLabelText(CHANGES.REASON_LABEL))).toBe(true);
  });

  it("shows an absent side as Not set", async () => {
    renderPage(change({ approvals: undefined, op: "create", diff: { after: { name: "team-a" }, changed: ["name"] } }));
    await userEvent.click(await screen.findByRole("tab", { name: CHANGE_REVIEW.RAW_DIFF }));
    expect(within(screen.getByTestId("change-raw-diff")).getAllByText(CHANGES.DIFF_UNSET).length).toBeGreaterThan(0);
  });

  it("names a runner trust change by the runner's name and shows its fields on the raw diff", async () => {
    const id = "3f9c1c2e-7a41-4d0b-9e6a-5b2f0d8c1a77";
    renderPage(
      change({
        id,
        approvals: undefined,
        target_kind: "runner_trust",
        target_key: id,
        diff: { before: { name: "dana-laptop", trust_class: "personal" }, after: { name: "dana-laptop", trust_class: "managed_device" }, changed: ["trust_class"] },
      }),
    );
    expect(await screen.findByRole("heading", { level: 1 })).toHaveTextContent("dana-laptop");
    await userEvent.click(screen.getByRole("tab", { name: CHANGE_REVIEW.RAW_DIFF }));
    const raw = screen.getByTestId("change-raw-diff");
    expect(within(raw).getByText("trust_class")).toBeInTheDocument();
    expect(within(raw).getByText("personal")).toBeInTheDocument();
    expect(within(raw).getByText("managed_device")).toBeInTheDocument();
  });

  it("shows no notes heading for a change that carries none", async () => {
    renderPage(change({ approvals: undefined }));
    await screen.findByTestId("change-verdict");
    expect(screen.queryByText(GOVERNANCE.OMISSION_TITLE)).toBeNull();
  });
});

describe("a request kind", () => {
  const elevation = (over: Partial<GovernanceChange> = {}) =>
    change({
      id: "e1",
      target_kind: "governance_elevation",
      op: "create",
      target_key: "e1",
      approvals: undefined,
      proposed_by: "alice",
      diff: { after: { unit_id: "u1", unit_name: "Payments", subject: "alice", duration: "4h" }, changed: ["duration"] },
      note: { reason: "Production incident", ticket: "SUP-1" },
      ...over,
    });

  it("reads Person, Unit and Length, the target in the title, and keeps the full diff", async () => {
    renderPage(elevation());
    const title = await screen.findByRole("heading", { level: 1 });
    expect(title).toHaveTextContent(/Elevation · New\s*alice → Payments/);
    const rows = screen.getAllByRole("row").map((r) => r.textContent);
    expect(rows).toEqual([
      `${CHANGE_NOTE.ELEV_PERSON}alice`,
      `${CHANGE_NOTE.ELEV_UNIT}Payments`,
      `${CHANGE_NOTE.ELEV_LENGTH}${CHANGE_NOTE.ELEV_LENGTH_VALUE("4 hours")}`,
    ]);
    expect(screen.getByText(CHANGES.DIFF_FULL)).toBeInTheDocument();
    expect(screen.getByTestId("change-note")).toHaveTextContent("Production incident");
  });

  it("has no tabs, no impact and no risk, and says one person decides in place of the panel", async () => {
    renderPage(elevation());
    await screen.findByRole("heading", { level: 1 });
    expect(screen.queryByRole("tablist")).toBeNull();
    expect(screen.getByText(CHANGE_APPROVALS.ONE_PERSON)).toBeInTheDocument();
    expect(screen.queryByTestId("change-verdict")).toBeNull();
    expect(screen.queryByTestId("change-impact")).toBeNull();
    expect(screen.queryByTestId("change-risk")).toBeNull();
    expect(impactMock).not.toHaveBeenCalled();
  });

  it("someone else's keeps Reject and Approve and the decider's reason", async () => {
    renderPage(elevation());
    expect(await screen.findByLabelText(CHANGES.REASON_LABEL)).toBeInTheDocument();
    expect(rejectButton()).toBeEnabled();
    expect(approveButton()).toBeEnabled();
    expect(screen.queryByRole("button", { name: CHANGE_NOTE.WITHDRAW_REQUEST })).toBeNull();
  });

  it("the person's own reads Withdraw request, with no reason field and Approve off, and posts no reason", async () => {
    rejectMock.mockResolvedValue({});
    renderPage(elevation(), "alice");
    expect(await screen.findByText(CHANGE_NOTE.OWN_REQUEST)).toBeInTheDocument();
    expect(screen.queryByLabelText(CHANGES.REASON_LABEL)).toBeNull();
    expect(approveButton()).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: CHANGE_NOTE.WITHDRAW_REQUEST }));
    expect(rejectMock).toHaveBeenCalledWith("e1", "");
  });

  it("an image request reads its person, image, digest and unit", async () => {
    const ref = "registry.example/app@sha256:" + "a".repeat(64);
    renderPage(
      elevation({
        id: "i1",
        target_kind: "governance_image_request",
        diff: { after: { image: ref, unit_id: "u1", unit_name: "Payments", subject: "alice" }, changed: ["image"] },
        note: undefined,
      }),
    );
    expect(await screen.findByRole("heading", { level: 1 })).toHaveTextContent("Image · New");
    expect(screen.getAllByRole("row").length).toBe(5);
    expect(screen.queryByTestId("change-verdict")).toBeNull();
  });

  it("a request whose people it cannot read keeps its raw diff, open", async () => {
    renderPage(elevation({ diff: { after: { subject: "alice" }, changed: [] } }));
    expect(await screen.findByTestId("change-raw-diff")).toHaveAttribute("open");
  });
});

describe("the mount points for the review assistant", () => {
  it("renders the header chip and the sheet button once each with the change, at every width", async () => {
    renderPage(change());
    await screen.findByRole("heading", { level: 1 });
    expect(screen.getAllByTestId("slot-chip")).toHaveLength(1);
    expect(screen.getAllByTestId("slot-sheet")).toHaveLength(1);
    expect((slots.props.chip as GovernanceChange).id).toBe("c1");
    expect((slots.props.sheet as GovernanceChange).id).toBe("c1");
  });

  it("renders the replay slot once in the Impact tab, and once in the stacked order", async () => {
    const { unmount } = renderPage(change());
    await screen.findByRole("tabpanel");
    expect(screen.queryByTestId("slot-replay")).toBeNull();
    await userEvent.click(screen.getByRole("tab", { name: CHANGE_REVIEW.IMPACT }));
    const replay = screen.getByTestId("slot-replay");
    expect(screen.getAllByTestId("slot-replay")).toHaveLength(1);
    expect((slots.props.replay as GovernanceChange).id).toBe("c1");
    await screen.findByTestId("change-impact");
    expect(follows(screen.getByTestId("change-impact"), replay)).toBe(true);
    unmount();
    stubWidth(false);
    renderPage(change());
    const stackedReplay = await screen.findByTestId("slot-replay");
    expect(follows(await screen.findByTestId("change-impact"), stackedReplay)).toBe(true);
  });

  it("keeps the grid at two tracks, and no column, while the assistant column is off", async () => {
    renderPage(change());
    await screen.findByRole("heading", { level: 1 });
    const grid = screen.getByTestId("change-review-grid");
    expect(grid.className).toContain("minmax(0,1fr)_320px]");
    expect(grid.className).not.toContain("360px");
    expect(screen.queryByTestId("slot-column")).toBeNull();
  });

  it("gains the third track and renders the column after the panel when it is turned on", async () => {
    slots.column = true;
    renderPage(change());
    await screen.findByRole("heading", { level: 1 });
    expect(screen.getByTestId("change-review-grid").className).toContain("minmax(0,1fr)_320px_360px]");
    const column = screen.getByTestId("slot-column");
    expect(screen.getAllByTestId("slot-column")).toHaveLength(1);
    expect((slots.props.column as GovernanceChange).id).toBe("c1");
    expect(follows(screen.getByTestId("change-approvals"), column)).toBe(true);
  });
});
