/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Where keyboard focus goes in the live approvals strip: after a decision takes the focused row out of it, and when
// the Deny confirmation closes. Never the page.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, waitFor } from "@testing-library/react";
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
