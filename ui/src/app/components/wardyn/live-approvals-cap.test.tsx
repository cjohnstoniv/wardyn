/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A rule's max_scope on a live egress row: the caret menus grey out what is wider than the cap, the bare Deny never
// asks for a scope the cap or a missing expiry picker would make the server refuse, and a cap that tightens while the
// confirmation is open narrows it to Once before anything is sent.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest, ApprovalScope } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { denyDialogCopy } from "./copy/approvals";
import { decisionArgs } from "../../lib/types";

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

const row = (maxScope?: ApprovalScope): ApprovalRequest =>
  makeApproval({
    id: "held",
    run_id: "r1",
    kind: "egress_domain",
    requested_scope: { host: "held.example" },
    state: "PENDING",
    requested_at: "",
    ...(maxScope ? { max_scope: maxScope } : {}),
  });

async function mount(r: ApprovalRequest) {
  listApprovalsMock.mockResolvedValue([r]);
  render(
    <OperatorProvider operator securityOperator>
      <LiveApprovals runId="r1" />
    </OperatorProvider>,
  );
  return { panel: await screen.findByTestId("live-approvals"), user: userEvent.setup({ pointerEventsCheck: 0 }) };
}
const carets = (panel: HTMLElement) => within(panel).getAllByRole("button", { name: /more options/i });

describe("LiveApprovals under a rule's max_scope", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
  });

  it("greys out every scope above a Once cap in the approve menu, with the cap's reason, and lets Once through", async () => {
    const { panel, user } = await mount(row("once"));
    await user.click(carets(panel)[0]);
    const reason = DECIDERS_INBOX.SCOPE_CAP("Once");
    for (const name of [/^This run/, /^Until/, /^Always/]) {
      const item = await screen.findByRole("button", { name });
      expect(item).toBeDisabled();
      expect(item).toHaveTextContent(reason);
    }
    expect(screen.getByRole("button", { name: /^Once/ })).toBeEnabled();
  });

  it("leaves the menu alone on a row with no cap", async () => {
    const { panel, user } = await mount(row());
    await user.click(carets(panel)[0]);
    expect(await screen.findByRole("button", { name: /^This run/ })).toBeEnabled();
    expect(screen.getByRole("button", { name: /^Until/ })).toBeEnabled();
  });

  it("the bare Approve still sends no scope, and the bare Deny on a Once cap confirms Once", async () => {
    const { panel, user } = await mount(row("once"));
    await user.click(within(panel).getByRole("button", { name: "Approve" }));
    expect(approveMock).toHaveBeenCalledTimes(1);
    expect(approveMock.mock.calls[0]).toHaveLength(2);

    await user.click(within(panel).getByRole("button", { name: "Deny" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(denyDialogCopy("once"));
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
  });

  it("the bare Deny on an Until cap confirms Once with no expiry", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(within(panel).getByRole("button", { name: "Deny" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(denyDialogCopy("once"));
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
  });

  it("the bare Deny on an uncapped row keeps This run", async () => {
    const { panel, user } = await mount(row());
    await user.click(within(panel).getByRole("button", { name: "Deny" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(denyDialogCopy("run"));
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledWith("held", expect.any(String));
  });

  it("an Until picked from the deny menu is narrowed to Once, and not sent, when the cap tightens before the confirm", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[1]);
    await user.click(await screen.findByRole("button", { name: /^Deny until/ }));
    await user.click(await screen.findByRole("button", { name: "1 hour" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).not.toHaveTextContent(denyDialogCopy("once"));

    listApprovalsMock.mockResolvedValue([row("once")]);
    const seen = listApprovalsMock.mock.calls.length;
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("alertdialog")).toHaveTextContent(denyDialogCopy("once")));
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
  }, 15000);

  it("the bare Deny on an uncapped row is narrowed to Once, and not sent, when a refresh brings a Once cap", async () => {
    const { panel, user } = await mount(row());
    await user.click(within(panel).getByRole("button", { name: "Deny" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(denyDialogCopy("run"));

    listApprovalsMock.mockResolvedValue([row("once")]);
    const seen = listApprovalsMock.mock.calls.length;
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("alertdialog")).toHaveTextContent(denyDialogCopy("once")));
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledTimes(1);
    expect(denyMock).toHaveBeenCalledWith("held", expect.any(String), ...decisionArgs("once"));
    expect(denyMock.mock.calls[0][2]).toEqual({ scope: "once", until: undefined });
  }, 15000);
});
