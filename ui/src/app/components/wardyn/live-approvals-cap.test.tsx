/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A rule's max_scope on a live egress row: the caret menus grey out what is wider than the cap, the bare Deny never
// asks for a scope the cap or a missing expiry picker would make the server refuse, and a cap that tightens while the
// confirmation is open narrows it to Once before anything is sent.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, within, waitFor, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest, ApprovalScope } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { denyDialogCopy } from "./copy/approvals";
import { toDatetimeLocalValue } from "../../lib/datetime-local";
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

const row = (maxScope?: ApprovalScope, id = "held"): ApprovalRequest =>
  makeApproval({
    id,
    run_id: "r1",
    kind: "egress_domain",
    requested_scope: { host: `${id}.example` },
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

  it("takes an open Until preset list away when a refresh brings a Once cap, so nothing is sent", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[0]);
    await user.click(await screen.findByRole("button", { name: /^Until/ }));
    expect(await screen.findByRole("button", { name: "1 hour" })).toBeInTheDocument();

    listApprovalsMock.mockResolvedValue([row("once")]);
    const seen = listApprovalsMock.mock.calls.length;
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
    await waitFor(() => expect(screen.queryByRole("button", { name: "1 hour" })).toBeNull());
    expect(screen.getByRole("button", { name: /^Until/ })).toBeDisabled();
    expect(approveMock).not.toHaveBeenCalled();
  }, 15000);

  it("takes an open custom time away when a refresh brings a Once cap, so nothing is sent", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[0]);
    await user.click(await screen.findByRole("button", { name: /^Until/ }));
    fireEvent.change(await screen.findByLabelText("Pick a time"), { target: { value: toDatetimeLocalValue(new Date(Date.now() + 3 * 3_600_000)) } });
    expect(screen.getByRole("button", { name: "Use this time" })).toBeEnabled();

    listApprovalsMock.mockResolvedValue([row("once")]);
    const seen = listApprovalsMock.mock.calls.length;
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
    await waitFor(() => expect(screen.queryByRole("button", { name: "Use this time" })).toBeNull());
    expect(screen.getByRole("button", { name: /^Until/ })).toBeDisabled();
    expect(approveMock).not.toHaveBeenCalled();
  }, 15000);

  // A poll answer that is received and processed, but whose render has not happened yet: the click lands inside the same act.
  async function holdNextPoll() {
    let release: (rows: ApprovalRequest[]) => void = () => {};
    const before = listApprovalsMock.mock.calls.length;
    listApprovalsMock.mockImplementationOnce(() => new Promise<ApprovalRequest[]>((res) => (release = res)));
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(before), { timeout: 8000 });
    return release;
  }
  const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });

  it("a preset picked in the same turn as a Once cap arrives sends nothing, and the picker is gone after the render", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[0]);
    await user.click(await screen.findByRole("button", { name: /^Until/ }));
    const release = await holdNextPoll();
    const preset = await screen.findByRole("button", { name: "1 hour" });
    await act(async () => {
      release([row("once")]);
      await new Promise((r) => setTimeout(r, 0));
      // The answer has been taken, and the picker has not re-rendered yet.
      expect(screen.getByRole("button", { name: "1 hour" })).toBe(preset);
      fireEvent.click(preset);
    });
    expect(approveMock).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByRole("button", { name: "1 hour" })).toBeNull());
    expect(screen.getByRole("button", { name: /^Until/ })).toBeDisabled();
  }, 15000);

  it("an explicit This run picked in the same turn as a Once cap arrives sends nothing", async () => {
    const { panel, user } = await mount(row());
    await user.click(carets(panel)[0]);
    const item = await screen.findByRole("button", { name: /^This run/ });
    const release = await holdNextPoll();
    await act(async () => {
      release([row("once")]);
      await new Promise((r) => setTimeout(r, 0));
      expect(item).toBeEnabled();
      fireEvent.click(item);
    });
    expect(approveMock).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("button", { name: /^This run/ })).toBeDisabled());
  }, 15000);

  it("a Deny confirmed in the same turn as a Once cap arrives sends nothing, shows Once, and the next click sends it", async () => {
    const { panel, user } = await mount(row());
    await user.click(within(panel).getByRole("button", { name: "Deny" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(denyDialogCopy("run"));
    const release = await holdNextPoll();
    await act(async () => {
      release([row("once")]);
      await new Promise((r) => setTimeout(r, 0));
      fireEvent.click(within(dialog).getByRole("button", { name: /^deny$/i }));
    });
    await flush();
    expect(denyMock).not.toHaveBeenCalled();
    expect(screen.getByRole("alertdialog")).toHaveTextContent(denyDialogCopy("once"));
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).toHaveBeenCalledTimes(1);
    expect(denyMock.mock.calls[0][2]).toEqual({ scope: "once", until: undefined });
  }, 15000);

  it("an older answer that comes back late does not loosen a cap a newer answer set", async () => {
    listApprovalsMock.mockResolvedValue([row(undefined, "a"), row("until", "b")]);
    render(
      <OperatorProvider operator securityOperator>
        <LiveApprovals runId="r1" />
      </OperatorProvider>,
    );
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    // A poll goes out and stays out; it will carry the old, looser caps.
    const olderRelease = await holdNextPoll();
    // A decision on the other row reads the list again, and that newer read carries the tighter cap.
    listApprovalsMock.mockResolvedValue([row("once", "b")]);
    const rowA = within(panel).getAllByTestId("live-approval-row")[0];
    await user.click(within(rowA).getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(1));
    await act(async () => {
      olderRelease([row(undefined, "a"), row("until", "b")]);
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(1);
    await user.click(carets(panel)[0]);
    expect(await screen.findByRole("button", { name: /^Until/ })).toBeDisabled();
  }, 15000);

  it("leaves an open Until picker and its time alone when the cap loosens or still allows Until", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[0]);
    await user.click(await screen.findByRole("button", { name: /^Until/ }));
    expect(await screen.findByRole("button", { name: "1 hour" })).toBeInTheDocument();
    for (const cap of [undefined, "until" as const]) {
      listApprovalsMock.mockResolvedValue([row(cap)]);
      const seen = listApprovalsMock.mock.calls.length;
      await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
      expect(screen.getByRole("button", { name: "1 hour" })).toBeInTheDocument();
    }
  }, 20000);

  it("keeps a custom time typed into the open picker when the cap loosens or still allows Until", async () => {
    const { panel, user } = await mount(row("until"));
    await user.click(carets(panel)[0]);
    await user.click(await screen.findByRole("button", { name: /^Until/ }));
    const typed = toDatetimeLocalValue(new Date(Date.now() + 3 * 3_600_000));
    fireEvent.change(await screen.findByLabelText("Pick a time"), { target: { value: typed } });
    for (const cap of [undefined, "until" as const]) {
      listApprovalsMock.mockResolvedValue([row(cap)]);
      const seen = listApprovalsMock.mock.calls.length;
      await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
      expect((screen.getByLabelText("Pick a time") as HTMLInputElement).value).toBe(typed);
      expect(screen.getByRole("button", { name: "Use this time" })).toBeEnabled();
    }
  }, 20000);
});

// The strip's poll status and rows follow the newest main read, whether it succeeded or failed.
describe("LiveApprovals poll status across reads that finish out of order", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
  });

  // Holds the next poll so a later read can finish first; the held one is settled by hand, either way.
  async function holdNextPollSettling() {
    let resolve: (rows: ApprovalRequest[]) => void = () => {};
    let reject: (e: unknown) => void = () => {};
    const before = listApprovalsMock.mock.calls.length;
    listApprovalsMock.mockImplementationOnce(
      () =>
        new Promise<ApprovalRequest[]>((res, rej) => {
          resolve = res;
          reject = rej;
        }),
    );
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(before), { timeout: 8000 });
    return { resolve, reject };
  }
  const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });

  it("an older failed read never hides a newer empty answer behind the retrying line", async () => {
    const { panel, user } = await mount(row(undefined, "a"));
    const held = await holdNextPollSettling();
    listApprovalsMock.mockResolvedValue([]);
    await user.click(within(panel).getByRole("button", { name: "Approve" }));
    expect(await screen.findByTestId("live-approvals-idle")).toBeInTheDocument();
    await act(async () => {
      held.reject(new Error("network error"));
      await new Promise((r) => setTimeout(r, 0));
    });
    await flush();
    expect(screen.getByTestId("live-approvals-idle")).toBeInTheDocument();
    expect(screen.queryByTestId("live-approvals-poll-error")).toBeNull();
  }, 20000);

  it("an older answer never empties the strip after a newer read failed", async () => {
    const { panel, user } = await mount(row(undefined, "a"));
    const held = await holdNextPollSettling();
    listApprovalsMock.mockRejectedValueOnce(new Error("network error"));
    const seen = listApprovalsMock.mock.calls.length;
    await user.click(within(panel).getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen), { timeout: 8000 });
    await flush();
    await act(async () => {
      held.resolve([]);
      await new Promise((r) => setTimeout(r, 0));
    });
    await flush();
    expect(screen.queryByTestId("live-approvals-idle")).toBeNull();
    expect(screen.getAllByTestId("live-approval-row")).toHaveLength(1);
  }, 20000);
});
