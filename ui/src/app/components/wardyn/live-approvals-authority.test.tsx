/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The strip's scope carets follow their own row's buttons: who may act, a remembered refusal, a decision outstanding.
// What is sent is checked against the newest answer at the moment of sending, each row keeps its own busy state, a
// refusal lifts on a later positive answer, and an open menu that is taken away leaves focus in the strip.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, within, waitFor, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";

const listApprovalsMock = vi.fn((..._a: unknown[]): Promise<ApprovalRequest[]> => Promise.resolve([]));
const approveMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const denyMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: (...a: unknown[]) => denyMock(...a),
  },
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";
import { HttpError } from "../../lib/api/core";

function pending(over: Partial<ApprovalRequest> = {}): ApprovalRequest {
  return makeApproval({
    id: "a1",
    run_id: "r1",
    kind: "egress_domain",
    requested_scope: { host: "unlisted.example" },
    state: "PENDING",
    requested_at: "",
    ...over,
  });
}

const ROLE_SENTENCE = "Requires the admin or security admin role.";
const refusal = () => new HttpError(403, "you are not granted egress host unlisted.example", "capability_egress_host");
// What every poll answers; a test replaces it to change the list the next read returns.
let rows: ApprovalRequest[] = [];

async function mount(who: "member" | "operator") {
  rows = rows.length ? rows : [pending({ id: "e1" })];
  listApprovalsMock.mockImplementation(() => Promise.resolve(rows));
  const member = who === "member";
  render(
    <OperatorProvider operator={!member} securityOperator={!member}>
      <LiveApprovals runId="r1" />
    </OperatorProvider>,
  );
  return { panel: await screen.findByTestId("live-approvals"), user: userEvent.setup({ pointerEventsCheck: 0 }) };
}
const carets = (el: HTMLElement) => within(el).getAllByRole("button", { name: /more options/i });
const approveBtn = (el: HTMLElement) => within(el).getByRole("button", { name: /^Approve$/ });
const denyBtn = (el: HTMLElement) => within(el).getByRole("button", { name: /^Deny$/ });
const allOff = (el: HTMLElement) => {
  for (const b of [approveBtn(el), denyBtn(el), ...carets(el)]) expect(b).toBeDisabled();
};
const allOn = (el: HTMLElement) => {
  for (const b of [approveBtn(el), denyBtn(el), ...carets(el)]) expect(b).toBeEnabled();
};

async function laterRead() {
  const seen = listApprovalsMock.mock.calls.length;
  await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
}
// Holds the next poll, so its answer can be released inside the same act as a click.
async function holdNextPoll() {
  let release: (r: ApprovalRequest[]) => void = () => {};
  const before = listApprovalsMock.mock.calls.length;
  listApprovalsMock.mockImplementationOnce(() => new Promise<ApprovalRequest[]>((res) => (release = res)));
  await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(before), { timeout: 8000 });
  return release;
}
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

describe("LiveApprovals scope carets follow who may act", () => {
  beforeEach(() => {
    rows = [];
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
  });

  it("(A) turns both carets off for a row the server says the member may not decide", async () => {
    rows = [pending({ id: "e1", decidable: false })];
    const { panel } = await mount("member");
    allOff(panel);
  });

  it("(B) turns both carets off after a capability refusal turns Approve off", async () => {
    approveMock.mockRejectedValueOnce(refusal());
    const { panel, user } = await mount("member");
    await user.click(approveBtn(panel));
    await waitFor(() => expect(approveBtn(panel)).toBeDisabled());
    allOff(panel);
  });

  it("(C) closes an open approve menu when a later read says the row is off, and sends nothing", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    await user.click(carets(panel)[0]);
    await screen.findByRole("button", { name: /^Once/ });
    rows = [pending({ id: "e1", decidable: false })];
    await laterRead();
    await waitFor(() => expect(screen.queryByRole("button", { name: /^Once/ })).toBeNull());
    allOff(panel);
    expect(approveMock).not.toHaveBeenCalled();
  }, 20000);

  it("(D) closes an open deny menu when a later read says the row is off, and opens no confirmation", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    await user.click(carets(panel)[1]);
    await screen.findByRole("button", { name: /^Deny once/ });
    rows = [pending({ id: "e1", decidable: false })];
    await laterRead();
    await waitFor(() => expect(screen.queryByRole("button", { name: /^Deny once/ })).toBeNull());
    allOff(panel);
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(denyMock).not.toHaveBeenCalled();
  }, 20000);

  it("(E) an approve pick in the same turn as an off answer sends nothing", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    await user.click(carets(panel)[0]);
    const item = await screen.findByRole("button", { name: /^Once/ });
    const release = await holdNextPoll();
    await act(async () => {
      release([pending({ id: "e1", decidable: false })]);
      await sleep(0);
      fireEvent.click(item);
    });
    expect(approveMock).not.toHaveBeenCalled();
  }, 20000);

  it("(F) a deny pick in the same turn as an off answer opens no confirmation and sends nothing", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    await user.click(carets(panel)[1]);
    const item = await screen.findByRole("button", { name: /^Deny once/ });
    const release = await holdNextPoll();
    await act(async () => {
      release([pending({ id: "e1", decidable: false })]);
      await sleep(0);
      fireEvent.click(item);
    });
    await flush();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(denyMock).not.toHaveBeenCalled();
  }, 20000);

  it("(G) two picks in one turn send once, and the row's controls go off", async () => {
    approveMock.mockImplementation(() => new Promise(() => {}));
    const { panel, user } = await mount("operator");
    await user.click(carets(panel)[0]);
    const item = await screen.findByRole("button", { name: /^Once/ });
    await act(async () => {
      fireEvent.click(item);
      fireEvent.click(item);
    });
    expect(approveMock).toHaveBeenCalledTimes(1);
    await waitFor(() => allOff(panel));
  });

  it("(H) a deny confirmation sends nothing once a later read says the row is off, and closes", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    await user.click(denyBtn(panel));
    const dialog = await screen.findByRole("alertdialog");
    rows = [pending({ id: "e1", decidable: false })];
    await laterRead();
    fireEvent.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    await flush();
    expect(denyMock).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  }, 20000);

  it("(I) lifts a remembered refusal when a read started after it stamps the row decidable", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    approveMock.mockRejectedValueOnce(refusal());
    const { panel, user } = await mount("member");
    await user.click(approveBtn(panel));
    await waitFor(() => expect(approveBtn(panel)).toBeDisabled());
    await laterRead();
    await waitFor(() => allOn(panel));
    expect(screen.queryByText(ROLE_SENTENCE)).toBeNull();
  }, 20000);

  it("(J) control: a read started before the refusal does not lift it", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    const { panel, user } = await mount("member");
    const release = await holdNextPoll();
    approveMock.mockRejectedValueOnce(refusal());
    await user.click(approveBtn(panel));
    await waitFor(() => expect(approveBtn(panel)).toBeDisabled());
    await act(async () => {
      release([pending({ id: "e1", decidable: true })]);
      await sleep(0);
    });
    await flush();
    expect(approveBtn(panel)).toBeDisabled();
  }, 20000);

  it("(K) control: a row with no decidable keeps its refusal after a later read, and shows the role sentence", async () => {
    approveMock.mockRejectedValueOnce(refusal());
    const { panel, user } = await mount("member");
    await user.click(approveBtn(panel));
    await waitFor(() => expect(approveBtn(panel)).toBeDisabled());
    await laterRead();
    expect(approveBtn(panel)).toBeDisabled();
    expect(screen.getByText(ROLE_SENTENCE)).toBeInTheDocument();
  }, 20000);

  it("(S) each row keeps its own busy state: a decision on one never turns the other's controls on or off", async () => {
    rows = [pending({ id: "e1" }), pending({ id: "e2", requested_scope: { host: "other.example" } })];
    const settle = new Map<string, () => void>();
    approveMock.mockImplementation((id: unknown) => new Promise((res) => settle.set(String(id), () => res({}))));
    const { panel, user } = await mount("operator");
    const [r1, r2] = within(panel).getAllByTestId("live-approval-row");
    await user.click(approveBtn(r1));
    await user.click(approveBtn(r2));
    allOff(r1);
    allOff(r2);
    await act(async () => {
      settle.get("e1")?.();
      await sleep(0);
    });
    allOff(r2);
    expect(approveMock).toHaveBeenCalledTimes(2);
    await act(async () => {
      settle.get("e2")?.();
      await sleep(0);
    });
    await waitFor(() => expect(approveBtn(within(panel).getAllByTestId("live-approval-row")[1])).toBeEnabled());
  }, 20000);

  // Control: the row's button is already disabled in the DOM by the time the second click lands, so this passes on the
  // old code too; (E), (F) and (G) are the tests that pin the same-turn send check.
  it("(T) control: a click in the same turn as the refusal sends nothing more", async () => {
    rows = [pending({ id: "e1", decidable: true })];
    approveMock.mockRejectedValueOnce(refusal());
    const { panel } = await mount("member");
    const approve = approveBtn(panel);
    await act(async () => {
      fireEvent.click(approve);
      await sleep(0);
      fireEvent.click(approve);
    });
    expect(approveMock).toHaveBeenCalledTimes(1);
  }, 20000);

  describe("focus when an open menu is taken away", () => {
    it("(P) goes to the row when the row turns off", async () => {
      rows = [pending({ id: "e1", decidable: true })];
      const { panel, user } = await mount("member");
      await user.click(carets(panel)[0]);
      await screen.findByRole("button", { name: /^Once/ });
      rows = [pending({ id: "e1", decidable: false })];
      await laterRead();
      await waitFor(() => expect(screen.queryByRole("button", { name: /^Once/ })).toBeNull());
      const row = within(panel).getByTestId("live-approval-row");
      await waitFor(() => expect(document.activeElement).toBe(row));
      await sleep(50);
      expect(document.activeElement).toBe(row);
      expect(document.activeElement).not.toBe(document.body);
    }, 20000);

    it("(Q) goes to the heading row when the row leaves the strip", async () => {
      rows = [pending({ id: "e1" }), pending({ id: "e2", requested_scope: { host: "other.example" } })];
      const { panel, user } = await mount("operator");
      await user.click(carets(within(panel).getAllByTestId("live-approval-row")[0])[0]);
      await screen.findByRole("button", { name: /^Once/ });
      rows = [pending({ id: "e2", requested_scope: { host: "other.example" } })];
      await laterRead();
      await waitFor(() => expect(screen.queryByRole("button", { name: /^Once/ })).toBeNull());
      const heading = within(panel).getByText("Approval needed — off-policy egress").parentElement;
      await waitFor(() => expect(document.activeElement).toBe(heading));
      await sleep(50);
      expect(document.activeElement).toBe(heading);
      expect(document.activeElement).not.toBe(document.body);
    }, 20000);

    it("(R) goes to the strip's one line when no row is left", async () => {
      const { panel, user } = await mount("operator");
      await user.click(carets(panel)[0]);
      await screen.findByRole("button", { name: /^Once/ });
      rows = [];
      await laterRead();
      const idle = await screen.findByTestId("live-approvals-idle");
      await waitFor(() => expect(document.activeElement).toBe(idle));
      await sleep(50);
      expect(document.activeElement).toBe(idle);
      expect(document.activeElement).not.toBe(document.body);
    }, 20000);

    it("(U) a pick leaves focus on the row, not the page", async () => {
      approveMock.mockImplementation(() => new Promise(() => {}));
      const { panel, user } = await mount("operator");
      await user.click(carets(panel)[0]);
      await user.click(await screen.findByRole("button", { name: /^Once/ }));
      await flush();
      expect(document.activeElement).toBe(within(panel).getByTestId("live-approval-row"));
      expect(document.activeElement).not.toBe(document.body);
    }, 20000);
  });
});
