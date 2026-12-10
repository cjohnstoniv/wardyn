/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Approvals screen's cards keep a not_a_decider refusal as the live strip does: the row's controls go off, the MCP
// and host-call cards say the viewer is not one of the deciders, a handler drawn before the refusal sends nothing, and
// a read that began after the refusal and stamps the row decidable brings the controls back.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, within, act, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { HttpError } from "../../lib/api/core";
import type { ApprovalRequest } from "../../lib/types";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";

let rows: ApprovalRequest[] = [];
const approveMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const denyMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("../../lib/api/governance-requests", () => ({ requests: { list: () => Promise.resolve(null) } }));
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: async (state: string) => (state === "PENDING" ? rows : []),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: (...a: unknown[]) => denyMock(...a),
  },
}));
vi.mock("../../lib/api/permissions", () => ({
  permissions: { getMyCapabilities: () => Promise.resolve({ grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 }) },
}));
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: () => Promise.resolve({ id: "run_1", agent: "codex", repo: "acme/widgets", task: "t", confinement_class: "CC2", state: "RUNNING" }) },
}));

import { ApprovalsScreen } from "./approvals";
import { OperatorProvider } from "../wardyn/operator-context";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { makeApproval } from "../../../test/factories";

const base = { run_id: "run_1", state: "PENDING" as const, requested_at: new Date().toISOString() };
const pushRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "push-1",
    kind: "push_content",
    requested_scope: { repo: "github.com/acme/widgets", branch: "refs/heads/x", acts_as: "github_token:1", paths: ["a.txt"], paths_total: 1, commits: ["d".repeat(40)], paths_digest: "a".repeat(64), acts_as_kind: "github_app", acts_as_label: "dana@acme.example" },
    decidable: true,
    ...over,
  });
const mcpRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "mcp-1",
    kind: "tool_call",
    requested_scope: { tool: "mcp__jira__delete_issue", mcp_server: "jira", mcp_host: "jira.example.com", arguments: { id: 1 }, call_sha256: "ab".repeat(32) },
    call_text: { arguments: '{"id": 1}' },
    decidable: true,
    ...over,
  });

const handlerOf = (el: HTMLElement) => {
  const key = Object.keys(el).find((k) => k.startsWith("__reactProps$"))!;
  return (el as unknown as Record<string, { onClick: () => void }>)[key].onClick;
};
const refusal = () => new HttpError(403, "only an admin of this unit decides this", "not_a_decider");

beforeEach(() => {
  rows = [];
  approveMock.mockReset().mockResolvedValue({});
  denyMock.mockReset().mockResolvedValue({});
  vi.useFakeTimers({ shouldAdvanceTime: true });
});
afterEach(() => vi.useRealTimers());

async function mount() {
  render(
    <OperatorProvider operator securityOperator principal="dana@acme.example">
      <MemoryRouter>
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <ApprovalsScreen />
        </ModelAccessProvider>
      </MemoryRouter>
    </OperatorProvider>,
  );
  return userEvent.setup({ pointerEventsCheck: 0, advanceTimers: vi.advanceTimersByTime });
}
const poll = () => act(() => vi.advanceTimersByTimeAsync(10_500));

describe("the Approvals screen after a not_a_decider refusal", () => {
  it("turns a held push's controls off, and a handler drawn before the refusal sends nothing", async () => {
    rows = [pushRow()];
    approveMock.mockRejectedValueOnce(refusal());
    const user = await mount();
    const card = await screen.findByTestId("push-content-card");
    const stale = handlerOf(within(card).getByRole("button", { name: /^Approve$/ }));
    await user.click(within(card).getByRole("button", { name: /^Approve$/ }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(within(screen.getByTestId("push-content-card")).getByRole("button", { name: /^Approve$/ })).toBeDisabled());
    expect(within(screen.getByTestId("push-content-card")).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
    await act(async () => stale());
    expect(approveMock).toHaveBeenCalledTimes(1);
    expect(denyMock).not.toHaveBeenCalled();
  });

  it("says an MCP call's viewer is not one of the deciders, in place of the buttons", async () => {
    rows = [mcpRow()];
    approveMock.mockRejectedValueOnce(refusal());
    const user = await mount();
    const card = await screen.findByTestId("mcp-call-card");
    await user.click(within(card).getByRole("button", { name: /approve/i }));
    await waitFor(() => expect(within(screen.getByTestId("mcp-call-card")).getByText(DECIDERS_INBOX.NOT_ONE_OF_DECIDERS)).toBeInTheDocument());
    expect(within(screen.getByTestId("mcp-call-card")).queryByRole("button", { name: /approve/i })).toBeNull();
  });

  it("brings the controls back when a read that began after the refusal stamps the row decidable", async () => {
    rows = [pushRow()];
    approveMock.mockRejectedValueOnce(refusal());
    const user = await mount();
    const card = await screen.findByTestId("push-content-card");
    await user.click(within(card).getByRole("button", { name: /^Approve$/ }));
    await waitFor(() => expect(within(screen.getByTestId("push-content-card")).getByRole("button", { name: /^Approve$/ })).toBeDisabled());
    await poll();
    await waitFor(() => expect(within(screen.getByTestId("push-content-card")).getByRole("button", { name: /^Approve$/ })).toBeEnabled());
  });
});

describe("the Approvals screen when the newest row says the viewer cannot decide", () => {
  it("draws a held push's controls off from the first read, and sends nothing, with no refusal before", async () => {
    rows = [pushRow({ decidable: false })];
    await mount();
    const card = await screen.findByTestId("push-content-card");
    const approve = within(card).getByRole("button", { name: /^Approve$/ });
    expect(approve).toBeDisabled();
    expect(within(card).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
    await act(async () => handlerOf(approve)());
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("sends nothing from a handler drawn before a read that marks the row undecidable", async () => {
    rows = [pushRow()];
    await mount();
    const stale = handlerOf(within(await screen.findByTestId("push-content-card")).getByRole("button", { name: /^Deny$/ }));
    rows = [pushRow({ decidable: false })];
    await poll();
    await act(async () => stale());
    expect(denyMock).not.toHaveBeenCalled();
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("sends nothing from a handler drawn before a read that marks the row's policy changed", async () => {
    rows = [pushRow()];
    await mount();
    const stale = handlerOf(within(await screen.findByTestId("push-content-card")).getByRole("button", { name: /^Approve$/ }));
    rows = [pushRow({ policy_changed: true, decidable: false })];
    await poll();
    await act(async () => stale());
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("sends one decision when the same card's handler runs twice before the first answer", async () => {
    rows = [pushRow()];
    let answer: (v: unknown) => void = () => {};
    approveMock.mockImplementationOnce(() => new Promise((r) => (answer = r)));
    await mount();
    const go = handlerOf(within(await screen.findByTestId("push-content-card")).getByRole("button", { name: /^Approve$/ }));
    await act(async () => {
      go();
      go();
    });
    expect(approveMock).toHaveBeenCalledTimes(1);
    await act(async () => answer({}));
  });
});
