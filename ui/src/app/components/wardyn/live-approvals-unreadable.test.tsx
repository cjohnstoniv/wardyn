/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A request whose approval rules cannot be read (the row's rules_unreadable): the notice, Once as the only choice where
// one request can be approved at all, nothing enabled where it cannot, and the refusal wording after a wider choice.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";
import { ReasonDialog } from "./reason-dialog";
import { APPROVAL_SCOPE_HINT, RULES_UNREADABLE as R } from "./copy/approvals";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { HOST_CALL_CARD as HC } from "./copy/files-review";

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
const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn(), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";
import { HttpError } from "../../lib/api/core";

const egress = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({ id: "e1", run_id: "r1", kind: "egress_domain", requested_scope: { host: "unlisted.example" }, state: "PENDING", requested_at: "", ...over });
const hostHold = (accepts: boolean, over: Partial<ApprovalRequest> = {}) =>
  ({
    id: "h1",
    run_id: "r1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    requested_scope: { host: "api.payments.example.com", method: "POST", path: "/v1/refunds", call_sha256: "7ab4c1e09d3f".padEnd(64, "0"), hold_seconds: 90, ...(accepts ? { accepts_once: true } : {}) },
    held: true,
    ...over,
  }) as ApprovalRequest;

const adoRow = (over: Partial<ApprovalRequest> = {}) =>
  ({
    id: "ado-1",
    run_id: "r1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    grant_id: "grant_1",
    requested_scope: { lane: "azure_devops", provider_id: "row_1", org: "acme", grant_id: "grant_1", capability: "code_write", repo: "api", ref_class: "", tool: "Azure DevOps", cmd: "Push" },
    ...over,
  }) as ApprovalRequest;

function mount(who: "operator" | "member") {
  const op = who === "operator";
  render(
    <OperatorProvider operator={op} securityOperator={op} principal="dana@acme.example">
      <LiveApprovals runId="r1" hasWorkspace />
    </OperatorProvider>,
  );
  return userEvent.setup({ pointerEventsCheck: 0 });
}
const buttons = (el: HTMLElement) => within(el).getAllByRole("button");
const named = (el: HTMLElement, name: RegExp) => within(el).getByRole("button", { name });

beforeEach(() => {
  listApprovalsMock.mockReset().mockResolvedValue([]);
  approveMock.mockReset().mockResolvedValue({});
  denyMock.mockReset().mockResolvedValue({});
  toastError.mockReset();
});

describe("the strip, rules that cannot be read", () => {
  it("an old payload with no mark shows no notice and today's hints", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true })]);
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    expect(within(row).queryByTestId("rules-unreadable-notice")).toBeNull();
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    const menu = await screen.findByRole("dialog", { name: /more options/i });
    expect(within(menu).getByRole("button", { name: /^This run/ })).toBeEnabled();
    expect(menu).toHaveTextContent(APPROVAL_SCOPE_HINT.run);
  });

  it("a stamped row for an operator: the notice, the default note, and Once as the only choice", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true, rules_unreadable: true, max_scope: "once" })]);
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    const notice = within(row).getByTestId("rules-unreadable-notice");
    expect(notice).toHaveTextContent(R.NOTICE_TITLE);
    expect(notice).toHaveTextContent(R.NOTICE_BODY);
    expect(notice).toHaveTextContent(R.DEFAULT_ONCE_NOTE);
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    const menu = await screen.findByRole("dialog", { name: /more options/i });
    const once = within(menu).getByRole("button", { name: /^Once/ });
    expect(once).toBeEnabled();
    expect(once).toHaveTextContent(R.ONCE_HINT);
    for (const wider of [/^This run/, /^Until/, /^Always/]) {
      const b = within(menu).getByRole("button", { name: wider });
      expect(b).toBeDisabled();
      expect(b).toHaveTextContent(R.SCOPE_HINT);
    }
    expect(menu).not.toHaveTextContent(DECIDERS_INBOX.SCOPE_CAP("Once"));
    await user.keyboard("{Escape}");
    await user.click(named(row, /^Approve$/));
    expect(approveMock).toHaveBeenCalledWith("e1", "approved live", { scope: "once" });
  });

  it("the Deny menu keeps its own words for Once", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true, rules_unreadable: true, max_scope: "once" })]);
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[1]);
    const menu = await screen.findByRole("dialog", { name: /more options/i });
    expect(menu).not.toHaveTextContent(R.ONCE_HINT);
    expect(within(menu).getByRole("button", { name: /^Deny once/ })).toBeEnabled();
  });

  it("a stamped row for a member with no server verdict gets the notice and nothing to press", async () => {
    listApprovalsMock.mockResolvedValue([egress({ rules_unreadable: true })]);
    mount("member");
    const row = await screen.findByTestId("live-approval-row");
    const notice = within(row).getByTestId("rules-unreadable-notice");
    expect(notice).toHaveTextContent(R.NOTICE_TITLE);
    expect(notice).not.toHaveTextContent(R.DEFAULT_ONCE_NOTE);
    for (const b of buttons(row)) expect(b).toBeDisabled();
  });

  it("a legacy host hold under unreadable rules says to retry, with nothing enabled", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(false, { decidable: true, rules_unreadable: true })]);
    mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(card).toHaveTextContent(R.RETRY_ONLY);
    for (const b of buttons(card)) expect(b).toBeDisabled();
    expect(within(card).queryByRole("button", { name: /^Just this request$/ })).toBeNull();
  });

  it("a host hold that takes Once offers only Once", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(true, { decidable: true, rules_unreadable: true })]);
    mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(within(card).getByTestId("rules-unreadable-notice")).toHaveTextContent(R.NOTICE_BODY);
    expect(card).toHaveTextContent(R.ONCE_HINT);
    expect(named(card, /^Approve for this run$/)).toBeDisabled();
    expect(named(card, /^Just this request$/)).toBeEnabled();
    expect(named(card, /^Deny$/)).toBeEnabled();
  });

  it("an exact host request keeps its own buttons and shows no notice", async () => {
    const exact = hostHold(false, { decidable: true, rules_unreadable: true });
    const sha = (c: string) => c.repeat(64);
    (exact.requested_scope as Record<string, unknown>).exact = {
      scheme: "https", port: 8443, instance: sha("5"), query_sha256: sha("3"), query_bytes: 1, media_type: "application/json",
      content_type_sha256: sha("7"), content_type_bytes: 1, content_encoding: "", body_sha256: sha("e"), body_bytes: 1,
    };
    listApprovalsMock.mockResolvedValue([exact]);
    mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(within(card).queryByTestId("rules-unreadable-notice")).toBeNull();
    for (const b of buttons(card)) expect(b).toBeEnabled();
  });
});

describe("a refusal after a wider choice", () => {
  const above = () => new HttpError(403, "the deciders of unit u allow this egress_domain request to be decided up to \"run\"", "decision_scope_above_rule");

  it("says Once only when the newest row confirms the rules cannot be read", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true })]);
    approveMock.mockRejectedValueOnce(above());
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    listApprovalsMock.mockResolvedValue([egress({ decidable: true, rules_unreadable: true, max_scope: "once" })]);
    await user.click(await screen.findByRole("button", { name: /^This run/ }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(toastError.mock.calls[0][1]).toEqual({ description: R.AFTER_REFUSAL });
  });

  it("keeps the server's words when the newest row does not say so", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true })]);
    approveMock.mockRejectedValueOnce(above());
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    await user.click(await screen.findByRole("button", { name: /^This run/ }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(toastError.mock.calls[0][1]).toEqual({ description: above().message });
  });
});

describe("the approve dialog, rules that cannot be read", () => {
  const open = (action: "approve" | "deny", rulesUnreadable?: boolean) =>
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "e1", action, kind: "egress_domain", rulesUnreadable }} hasWorkspace onClose={() => {}} onSubmit={async () => true} />
      </OperatorProvider>,
    );

  it("shows the notice, selects Once and greys the wider choices with the Once hint", async () => {
    open("approve", true);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByTestId("rules-unreadable-notice")).toHaveTextContent(R.NOTICE_TITLE);
    expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveAttribute("aria-checked", "true");
    expect(within(dialog).getByRole("radio", { name: /^Once/ })).toHaveTextContent(R.ONCE_HINT);
    const run = within(dialog).getByRole("radio", { name: /^This run/ });
    expect(run).toBeDisabled();
    expect(run).toHaveTextContent(R.SCOPE_HINT);
  });

  it("a dialog that is off shows the retry help and no scope choice, and cannot be submitted", async () => {
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "e1", action: "approve", kind: "egress_domain", rulesUnreadable: true, decideOff: R.RETRY_ONLY }} hasWorkspace onClose={() => {}} onSubmit={async () => true} />
      </OperatorProvider>,
    );
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByTestId("decide-off-note")).toHaveTextContent(R.RETRY_ONLY);
    expect(within(dialog).queryByRole("radiogroup")).toBeNull();
    expect(within(dialog).queryByTestId("rules-unreadable-notice")).toBeNull();
    expect(within(dialog).getByRole("button", { name: /^approve$/i })).toBeDisabled();
  });

  it("an old payload keeps today's dialog", async () => {
    open("approve");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByTestId("rules-unreadable-notice")).toBeNull();
    expect(within(dialog).getByRole("radio", { name: /^This run/ })).toBeEnabled();
  });

  it("a Deny dialog carries no approval notice and not the approve words", async () => {
    open("deny", true);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByTestId("rules-unreadable-notice")).toBeNull();
    expect(dialog).not.toHaveTextContent(R.ONCE_HINT);
    expect(within(dialog).getByRole("radio", { name: /^Deny for this run/ })).toBeDisabled();
  });
});

describe("an Azure DevOps escalation, rules that cannot be read", () => {
  it("sends Once on Approve and on Deny, and offers no wider scope", async () => {
    listApprovalsMock.mockResolvedValue([adoRow({ decidable: true, rules_unreadable: true })]);
    const user = mount("operator");
    const card = await screen.findByTestId("ado-capability-card");
    await user.click(within(card).getByRole("button", { name: /more options/i }));
    const menu = await screen.findByRole("dialog", { name: /more options/i });
    expect(within(menu).getByRole("button", { name: /^This run/ })).toBeDisabled();
    expect(within(menu).getByRole("button", { name: /^Once/ })).toBeEnabled();
    await user.keyboard("{Escape}");
    await user.click(named(card, /^Approve$/));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("ado-1", "approved live", { scope: "once" });
    await user.click(await screen.findByRole("button", { name: /^Deny$/ }));
    await waitFor(() => expect(denyMock).toHaveBeenCalledTimes(1));
    expect(denyMock).toHaveBeenCalledWith("ado-1", expect.anything(), { scope: "once" });
  });

  it("is off for a row with no server yes", async () => {
    listApprovalsMock.mockResolvedValue([adoRow({ rules_unreadable: true })]);
    mount("operator");
    const card = await screen.findByTestId("ado-capability-card");
    expect(named(card, /^Approve$/)).toBeDisabled();
    expect(named(card, /^Deny$/)).toBeDisabled();
  });

  it("an unmarked row sends This run as before", async () => {
    listApprovalsMock.mockResolvedValue([adoRow({ decidable: true })]);
    const user = mount("operator");
    const card = await screen.findByTestId("ado-capability-card");
    await user.click(named(card, /^Approve$/));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("ado-1", "approved live", { scope: "run" });
  });
});

describe("a host hold, rules that cannot be read", () => {
  it("a legacy hold says to retry later and not that only this request can be approved", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(false, { decidable: true, rules_unreadable: true })]);
    mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(card).toHaveTextContent(R.RETRY_ONLY);
    expect(card).not.toHaveTextContent(R.NOTICE_BODY);
    expect(card).not.toHaveTextContent(HC.DENY_NOTE);
  });

  it("a modern non-exact hold uses the one-request denial words, and Deny sends Once", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(true, { decidable: true, rules_unreadable: true })]);
    const user = mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(card).toHaveTextContent(HC.DENY_ONE_NOTE);
    expect(card).not.toHaveTextContent(HC.DENY_NOTE);
    expect(card).not.toHaveTextContent(R.RETRY_ONLY);
    await user.click(named(card, /^Deny$/));
    await waitFor(() => expect(denyMock).toHaveBeenCalledTimes(1));
    expect(denyMock).toHaveBeenCalledWith("h1", expect.anything(), { scope: "once" });
  });

  it("Just this request sends Once", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(true, { decidable: true, rules_unreadable: true })]);
    const user = mount("operator");
    const card = await screen.findByTestId("host-call-card");
    await user.click(named(card, /^Just this request$/));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("h1", expect.anything(), { scope: "once" });
  });

  it("an unmarked hold keeps today's denial words", async () => {
    listApprovalsMock.mockResolvedValue([hostHold(true, { decidable: true })]);
    mount("operator");
    const card = await screen.findByTestId("host-call-card");
    expect(card).not.toHaveTextContent(HC.DENY_ONE_NOTE);
    expect(card).toHaveTextContent(HC.DENY_NOTE);
  });
});

describe("a member, rules that cannot be read", () => {
  it("gets the strip's Approve off on a marked row the server has not said they may decide", async () => {
    listApprovalsMock.mockResolvedValue([egress({ rules_unreadable: true })]);
    mount("member");
    const row = await screen.findByTestId("live-approval-row");
    expect(named(row, /^Approve$/)).toBeDisabled();
  });
});

describe("a poll that marks a row while its dialog is open", () => {
  beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
  afterEach(() => vi.useRealTimers());

  it("the strip's Deny confirmation stays open, says why and cannot be confirmed", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true })]);
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    await user.click(named(row, /^Deny$/));
    const dialog = await screen.findByRole("alertdialog");
    listApprovalsMock.mockResolvedValue([egress({ rules_unreadable: true })]);
    await act(() => vi.advanceTimersByTimeAsync(2500));
    expect(await within(dialog).findByTestId("deny-off-note")).toHaveTextContent(R.RETRY_ONLY);
    expect(within(dialog).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
    expect(denyMock).not.toHaveBeenCalled();
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  });
});

describe("a refusal confirmed as unreadable rules", () => {
  const above = () => new HttpError(403, "above the rule", "decision_scope_above_rule");

  it("advises Once only when the server says this viewer may decide", async () => {
    listApprovalsMock.mockResolvedValue([egress({ decidable: true })]);
    approveMock.mockRejectedValueOnce(above());
    const user = mount("operator");
    const row = await screen.findByTestId("live-approval-row");
    await user.click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    listApprovalsMock.mockResolvedValue([egress({ rules_unreadable: true })]);
    await user.click(await screen.findByRole("button", { name: /^This run/ }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(toastError.mock.calls[0][1]).toEqual({ description: above().message });
  });
});

describe("the card chips on a marked row with no server yes", () => {
  const mcp = () =>
    ({
      id: "m1",
      run_id: "r1",
      kind: "tool_call",
      state: "PENDING",
      requested_at: new Date().toISOString(),
      requested_scope: { tool: "mcp__docs__search", mcp_server: "docs", mcp_tool: "search", call_sha256: "9bd2c1e09d3f".padEnd(64, "0"), hold_seconds: 90 },
      call_text: { arguments: "{}" },
      rules_unreadable: true,
    }) as ApprovalRequest;

  it("say to try again later, not that only an owner or admin can decide", async () => {
    listApprovalsMock.mockResolvedValue([mcp(), hostHold(true, { id: "h2", rules_unreadable: true })]);
    mount("operator");
    const host = await screen.findByTestId("host-call-card");
    expect(host).toHaveTextContent(R.RETRY_ONLY);
    expect(host).not.toHaveTextContent(/Only the run/i);
    const mcpCard = await screen.findByTestId("mcp-call-card");
    expect(mcpCard).toHaveTextContent(R.RETRY_ONLY);
    expect(mcpCard).not.toHaveTextContent(/Only the run/i);
  });
});
