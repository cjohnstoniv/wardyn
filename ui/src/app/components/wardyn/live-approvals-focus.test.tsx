/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Where keyboard focus goes in the live approvals strip: after a decision takes the focused row out of it, and when
// the Deny confirmation closes. Never the page.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, within, waitFor } from "@testing-library/react";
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

const row = (id: string, over: Partial<ApprovalRequest> = {}) =>
  makeApproval({ id, run_id: "r1", kind: "egress_domain", requested_scope: { host: `${id}.example` }, state: "PENDING", requested_at: "", ...over });
const pushCard = (id: string) =>
  makeApproval({
    id,
    run_id: "r1",
    kind: "push_content",
    requested_scope: { repo: "github.com/acme/widgets", branch: "refs/heads/x", acts_as: "github_token:1", paths: ["a.txt"], paths_total: 1, commits: ["d".repeat(40)], paths_digest: "a".repeat(64), acts_as_kind: "github_app", acts_as_label: "dana@acme.example" },
    state: "PENDING",
    requested_at: "",
  });
// What every read answers; a decision removes its row, as the server's list would.
let rows: ApprovalRequest[] = [];
const leaves = (id: string) => () => {
  rows = rows.filter((r) => r.id !== id);
  return Promise.resolve({});
};

async function mount() {
  listApprovalsMock.mockImplementation(() => Promise.resolve(rows));
  render(
    <OperatorProvider operator securityOperator>
      <LiveApprovals runId="r1" />
    </OperatorProvider>,
  );
  const panel = await screen.findByTestId("live-approvals");
  return { panel, user: userEvent.setup({ pointerEventsCheck: 0 }) };
}
const rowEls = (panel: HTMLElement) => within(panel).getAllByTestId("live-approval-row");
const approve = (r: HTMLElement) => within(r).getByRole("button", { name: /^Approve$/ });
const deny = (r: HTMLElement) => within(r).getByRole("button", { name: /^Deny$/ });
const caretOf = (r: HTMLElement, i: number) => within(r).getAllByRole("button", { name: /more options/i })[i];
const headingOf = (panel: HTMLElement) => within(panel).getByText("Approval needed — off-policy egress").parentElement;
const settled = async (el: () => Element | null) => {
  await waitFor(() => expect(document.activeElement).toBe(el()));
  await new Promise((r) => setTimeout(r, 50));
  expect(document.activeElement).toBe(el());
  expect(document.activeElement).not.toBe(document.body);
};

beforeEach(() => {
  rows = [];
  listApprovalsMock.mockReset().mockResolvedValue([]);
  approveMock.mockReset().mockResolvedValue({});
  denyMock.mockReset().mockResolvedValue({});
});

describe("focus after a successful decision takes the focused row out of the strip", () => {
  it("goes to the next row's container", async () => {
    rows = [row("e1"), row("e2"), row("e3")];
    approveMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[0]));
    expect(approveMock).toHaveBeenCalledTimes(1);
    await settled(() => rowEls(panel)[0]);
    expect(rowEls(panel)[0]).toHaveTextContent("e2.example");
  }, 20000);

  it("a middle row hands focus to the row after it, not the first", async () => {
    rows = [row("e1"), row("e2"), row("e3")];
    approveMock.mockImplementationOnce(leaves("e2"));
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[1]));
    await settled(() => rowEls(panel)[1]);
    expect(rowEls(panel)[1]).toHaveTextContent("e3.example");
    expect(rowEls(panel)).toHaveLength(2);
  }, 20000);

  it("uses the order from when the decision was sent, even if the row left the list while it was out", async () => {
    rows = [row("e1"), row("e2"), row("e3")];
    let release: () => void = () => {};
    approveMock.mockImplementationOnce(() => new Promise((res) => (release = () => res({}))));
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[1]));
    rows = [row("e1"), row("e3")];
    // The next poll draws the list without the row, while its decision is still out.
    await waitFor(() => expect(rowEls(panel)[1]).toHaveTextContent("e3.example"), { timeout: 8000 });
    release();
    await settled(() => rowEls(panel)[1]);
    expect(rowEls(panel)[1]).toHaveTextContent("e3.example");
  }, 20000);

  it("goes to the next card when the rows after it are cards", async () => {
    rows = [pushCard("p1"), pushCard("p2")];
    approveMock.mockImplementationOnce(leaves("p1"));
    const { panel, user } = await mount();
    await user.click(within(screen.getAllByTestId("push-content-card")[0]).getByRole("button", { name: /^Approve$/ }));
    await settled(() => screen.getByTestId("push-content-card").closest("[tabindex='-1']"));
    expect(within(panel).getAllByTestId("push-content-card")).toHaveLength(1);
  }, 20000);

  it("keeps the intent when the read after the decision fails, and acts on the list that shows the row gone", async () => {
    rows = [row("e1"), row("e2")];
    approveMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    listApprovalsMock.mockImplementationOnce(() => Promise.reject(new Error("read failed")));
    await user.click(approve(rowEls(panel)[0]));
    await screen.findByTestId("live-approvals");
    // The old list is still up and focus is where the person left it.
    expect(rowEls(panel)).toHaveLength(2);
    await waitFor(() => expect(rowEls(panel)).toHaveLength(1), { timeout: 8000 });
    await settled(() => rowEls(panel)[0]);
  }, 20000);

  it("leaves focus the person moved while the read was failing", async () => {
    rows = [row("e1"), row("e2")];
    approveMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    listApprovalsMock.mockImplementationOnce(() => Promise.reject(new Error("read failed")));
    await user.click(approve(rowEls(panel)[0]));
    await screen.findByTestId("live-approvals");
    const other = approve(rowEls(panel)[1]);
    other.focus();
    await waitFor(() => expect(rowEls(panel)).toHaveLength(1), { timeout: 8000 });
    await new Promise((r) => setTimeout(r, 50));
    expect(document.activeElement).toBe(other);
  }, 20000);

  describe("two decisions out at once", () => {
    // Four rows, all drawn: a is decided first, c second (the person's latest), and c's answer comes back before a's.
    async function start() {
      rows = [row("a"), row("b"), row("c"), row("d")];
      const release = new Map<string, () => void>();
      approveMock.mockImplementation((id: unknown) => new Promise((res) => release.set(String(id), () => res(leaves(String(id))()))));
      const { panel, user } = await mount();
      await user.click(screen.getByTestId("live-approvals-show-all"));
      await waitFor(() => expect(rowEls(panel)).toHaveLength(4));
      await user.click(approve(rowEls(panel)[0]));
      await user.click(approve(rowEls(panel)[2]));
      expect(approveMock).toHaveBeenCalledTimes(2);
      return { panel, user, release };
    }
    const bothBack = (release: Map<string, () => void>) =>
      act(async () => {
        release.get("c")?.();
        release.get("a")?.();
        await new Promise((r) => setTimeout(r, 0));
      });

    it("the latest decision's row decides where focus goes, whichever answer comes back last", async () => {
      const { panel, release } = await start();
      await bothBack(release);
      await waitFor(() => expect(rowEls(panel)).toHaveLength(2));
      await settled(() => rowEls(panel)[1]);
      expect(rowEls(panel)[1]).toHaveTextContent("d.example");
    }, 20000);

    it("leaves focus on a separate control that survived", async () => {
      const { panel, release } = await start();
      const other = approve(rowEls(panel)[1]);
      other.focus();
      await bothBack(release);
      await waitFor(() => expect(rowEls(panel)).toHaveLength(2));
      await new Promise((r) => setTimeout(r, 50));
      expect(document.activeElement).toBe(other);
    }, 20000);
  });

  it("goes to the heading row when the decided row was the last", async () => {
    rows = [row("e1"), row("e2")];
    approveMock.mockImplementationOnce(leaves("e2"));
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[1]));
    await settled(() => headingOf(panel));
  }, 20000);

  it("goes to the strip's one line when no row is left", async () => {
    rows = [row("e1")];
    approveMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[0]));
    const idle = await screen.findByTestId("live-approvals-idle");
    await settled(() => idle);
  }, 20000);

  it("a pick from the scope menu does the same", async () => {
    rows = [row("e1"), row("e2")];
    approveMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    await user.click(caretOf(rowEls(panel)[0], 0));
    await user.click(await screen.findByRole("button", { name: /^Once/ }));
    await settled(() => rowEls(panel)[0]);
    expect(rowEls(panel)[0]).toHaveTextContent("e2.example");
  }, 20000);

  it("leaves focus the person moved elsewhere alone", async () => {
    rows = [row("e1"), row("e2")];
    let release: () => void = () => {};
    approveMock.mockImplementationOnce(
      () => new Promise((res) => (release = () => res(leaves("e1")()))),
    );
    const { panel, user } = await mount();
    await user.click(approve(rowEls(panel)[0]));
    const other = approve(rowEls(panel)[1]);
    other.focus();
    release();
    await waitFor(() => expect(rowEls(panel)).toHaveLength(1));
    await new Promise((r) => setTimeout(r, 50));
    expect(document.activeElement).toBe(other);
  }, 20000);

  it("a Deny that fails leaves the row and its focus where they were", async () => {
    rows = [row("e1")];
    denyMock.mockRejectedValueOnce(new Error("boom"));
    const { panel, user } = await mount();
    await user.click(deny(rowEls(panel)[0]));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Deny$/ }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(() => deny(rowEls(panel)[0]));
  }, 20000);
});

describe("focus when the Deny confirmation closes", () => {
  const openFromCaret = async (panel: HTMLElement, user: ReturnType<typeof userEvent.setup>, at = 0) => {
    await user.click(caretOf(rowEls(panel)[at], 1));
    await user.click(await screen.findByRole("button", { name: /^Deny once/ }));
    return screen.findByRole("alertdialog");
  };

  it("goes back to the caret on Cancel", async () => {
    rows = [row("e1")];
    const { panel, user } = await mount();
    const dialog = await openFromCaret(panel, user);
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(() => caretOf(rowEls(panel)[0], 1));
  }, 20000);

  it("goes back to the Deny button on Cancel when the button opened it", async () => {
    rows = [row("e1")];
    const { panel, user } = await mount();
    await user.click(deny(rowEls(panel)[0]));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(() => deny(rowEls(panel)[0]));
  }, 20000);

  it("goes to the heading row on Confirm when the row left", async () => {
    rows = [row("e1"), row("e2")];
    denyMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    const dialog = await openFromCaret(panel, user);
    await user.click(within(dialog).getByRole("button", { name: /^Deny$/ }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(() => headingOf(panel));
  }, 20000);

  it("goes to the strip's one line on Confirm when no row is left", async () => {
    rows = [row("e1")];
    denyMock.mockImplementationOnce(leaves("e1"));
    const { panel, user } = await mount();
    const dialog = await openFromCaret(panel, user);
    await user.click(within(dialog).getByRole("button", { name: /^Deny$/ }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    const idle = await screen.findByTestId("live-approvals-idle");
    await settled(() => idle);
  }, 20000);

  it("goes to the row's container on Confirm when the row stays but its caret turns off", async () => {
    rows = [row("e1", { decidable: true })];
    denyMock.mockRejectedValueOnce(new HttpError(403, "not granted", "capability_egress_host"));
    const { panel, user } = await mount();
    const dialog = await openFromCaret(panel, user);
    await user.click(within(dialog).getByRole("button", { name: /^Deny$/ }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(() => rowEls(panel)[0]);
  }, 20000);
});
