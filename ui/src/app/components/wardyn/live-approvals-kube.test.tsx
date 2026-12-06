/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A held kubectl write on the run's live strip: the card that shows the exact body, with Approve off while the server sent
// none, so the strip never offers a plain Approve for a write whose body the person has not seen.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { OperatorProvider } from "./operator-context";
import { KUBE_CALL_CARD } from "./copy/files-review";
import { APPROVAL_MCP_CALL } from "./copy/approvals";

const listApprovalsMock = vi.fn((..._a: unknown[]): Promise<ApprovalRequest[]> => Promise.resolve([]));
const approveMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: vi.fn(),
  },
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";

const MCP_APPROVE = APPROVAL_MCP_CALL.APPROVE;

const BODY = '{\n  "spec": {\n    "replicas": 3\n  }\n}';
const kubeRow = (over: Partial<ApprovalRequest> = {}) =>
  ({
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
  }) as ApprovalRequest;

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
