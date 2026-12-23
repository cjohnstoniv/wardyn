/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A held kubectl write on the run's live strip: the card that shows the exact body, with Approve off while the server sent
// none, so the strip never offers a plain Approve for a write whose body the person has not seen.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { OperatorProvider } from "./operator-context";
import { KUBE_CALL_CARD } from "./copy/files-review";
import { APPROVAL_MCP_CALL } from "./copy/approvals";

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
import { makeApproval } from "../../../test/factories";

const MCP_APPROVE = APPROVAL_MCP_CALL.APPROVE;

const BODY = '{\n  "spec": {\n    "replicas": 3\n  }\n}';
const kubeRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    id: "k1",
    run_id: "r1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    requested_scope: {
      cluster: "k8s.staging.acme.example",
      namespace: "payments-staging",
      method: "PATCH",
      path: "/apis/apps/v1/namespaces/payments-staging/deployments/checkout",
      call_sha256: "5be1c09f7a2d".padEnd(64, "0"),
      hold_seconds: 90,
    },
    held: true,
    decidable: true,
    ...over,
  });

function mount() {
  render(
    <OperatorProvider operator securityOperator principal="dana@acme.example">
      <LiveApprovals runId="r1" hasWorkspace />
    </OperatorProvider>,
  );
  return userEvent.setup({ pointerEventsCheck: 0 });
}

beforeEach(() => {
  listApprovalsMock.mockReset().mockResolvedValue([]);
  approveMock.mockReset().mockResolvedValue({});
  denyMock.mockReset().mockResolvedValue({});
});

describe("the strip, a held kubectl write", () => {
  it("shows the exact body and sends Approve when the server sent the text", async () => {
    listApprovalsMock.mockResolvedValue([kubeRow({ call_text: { arguments: BODY } })]);
    const user = mount();
    const row = await screen.findByTestId("kube-call-card");
    expect(row).toHaveTextContent(KUBE_CALL_CARD.FIELD_BODY);
    expect(row).toHaveTextContent('"replicas": 3');
    const approve = within(row).getByRole("button", { name: new RegExp(`^${MCP_APPROVE}`) });
    expect(approve).toBeEnabled();
    await user.click(approve);
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
  });

  it("keeps Approve off, and says why, when the server sent no call text", async () => {
    listApprovalsMock.mockResolvedValue([kubeRow()]);
    mount();
    const row = await screen.findByTestId("kube-call-card");
    expect(within(row).getByRole("button", { name: new RegExp(`^${MCP_APPROVE}`) })).toBeDisabled();
    expect(row).toHaveTextContent(KUBE_CALL_CARD.NO_TEXT);
  });
});

describe("the strip, an approval sent after a later listing", () => {
  beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
  afterEach(() => vi.useRealTimers());

  // The handler a still-drawn Approve button holds: read from the element, so it can run after the strip has moved on.
  const handlerOf = (el: HTMLElement) => {
    const key = Object.keys(el).find((k) => k.startsWith("__reactProps$"))!;
    return (el as unknown as Record<string, { onClick: () => void }>)[key].onClick;
  };

  it("sends nothing when the newest listing lost the exact body, and Deny still goes", async () => {
    listApprovalsMock.mockResolvedValue([kubeRow({ call_text: { arguments: BODY } })]);
    const user = mount();
    const card = await screen.findByTestId("kube-call-card");
    const staleApprove = handlerOf(within(card).getByRole("button", { name: new RegExp(`^${MCP_APPROVE}`) }));
    listApprovalsMock.mockResolvedValue([kubeRow()]);
    await act(() => vi.advanceTimersByTimeAsync(2500));
    await act(async () => staleApprove());
    expect(approveMock).not.toHaveBeenCalled();
    await user.click(within(await screen.findByTestId("kube-call-card")).getByRole("button", { name: /deny/i }));
    await waitFor(() => expect(denyMock).toHaveBeenCalledTimes(1));
  });

  it("sends nothing when the newest listing no longer holds the request", async () => {
    listApprovalsMock.mockResolvedValue([kubeRow({ call_text: { arguments: BODY } })]);
    mount();
    const card = await screen.findByTestId("kube-call-card");
    const staleApprove = handlerOf(within(card).getByRole("button", { name: new RegExp(`^${MCP_APPROVE}`) }));
    listApprovalsMock.mockResolvedValue([]);
    await act(() => vi.advanceTimersByTimeAsync(2500));
    await act(async () => staleApprove());
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("sends when the newest listing still carries the body, empty arguments included", async () => {
    listApprovalsMock.mockResolvedValue([kubeRow({ call_text: { arguments: BODY } })]);
    mount();
    const card = await screen.findByTestId("kube-call-card");
    const approve = handlerOf(within(card).getByRole("button", { name: new RegExp(`^${MCP_APPROVE}`) }));
    listApprovalsMock.mockResolvedValue([kubeRow({ call_text: { arguments: "" } })]);
    await act(() => vi.advanceTimersByTimeAsync(2500));
    await act(async () => approve());
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
  });
});
