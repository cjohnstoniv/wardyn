/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Approvals inbox for a request whose approval rules cannot be read (the row's rules_unreadable): a member and a
// security caller with no server yes get no choice, a poll that lands under an open dialog is judged at the send, the
// sent scope is Once, and a refusal keeps the server's words when the newest read fails.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, within, act, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalRequest } from "../../lib/types";

let rows: ApprovalRequest[] = [];
let failList = false;
const approveMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const denyMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn() } }));
vi.mock("../../lib/api/governance-requests", () => ({ requests: { list: () => Promise.resolve(null) } }));
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: async (state: string) => {
      if (failList) throw new Error("503");
      return state === "PENDING" ? rows : [];
    },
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
import { APPROVAL_SCOPE_LABEL, RULES_UNREADABLE as R } from "../wardyn/copy/approvals";
import { APPROVALS } from "../../lib/approvals-copy";
import { HttpError } from "../../lib/api/core";
import { SECURITY_ONLY_REASON } from "../wardyn/copy";
import { decisionArgs } from "../../lib/types";
import { makeApproval } from "../../../test/factories";

const egress = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({ id: "apr_1", run_id: "run_1", kind: "egress_domain", requested_scope: { host: "api.example.com" }, state: "PENDING", requested_at: new Date().toISOString(), ...over });

const kubeRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    id: "k1",
    run_id: "run_1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    requested_scope: { cluster: "k8s.example", namespace: "staging", method: "PATCH", path: "/apis/apps/v1/namespaces/staging/deployments/web", call_sha256: "5be1c09f7a2d".padEnd(64, "0"), hold_seconds: 90 },
    held: true,
    call_text: { arguments: "{}" },
    ...over,
  });
const handlerOf = (el: HTMLElement) => {
  const key = Object.keys(el).find((k) => k.startsWith("__reactProps$"))!;
  return (el as unknown as Record<string, { onClick: () => void }>)[key].onClick;
};

const once = new RegExp(`^${APPROVAL_SCOPE_LABEL.once}`);

async function mount(who: { operator: boolean; securityOperator: boolean }) {
  render(
    <OperatorProvider operator={who.operator} securityOperator={who.securityOperator} principal="dana@acme.example">
      <MemoryRouter>
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <ApprovalsScreen />
        </ModelAccessProvider>
      </MemoryRouter>
    </OperatorProvider>,
  );
  return userEvent.setup({ pointerEventsCheck: 0, advanceTimers: vi.advanceTimersByTime });
}

beforeEach(() => {
  rows = [];
  failList = false;
  approveMock.mockReset().mockResolvedValue({});
  denyMock.mockReset().mockResolvedValue({});
  toastError.mockReset();
  vi.useFakeTimers({ shouldAdvanceTime: true });
});
afterEach(() => vi.useRealTimers());

describe("the Approvals inbox, rules that cannot be read", () => {
  it("a member gets Approve and Deny off on a marked row with no server yes", async () => {
    rows = [egress({ rules_unreadable: true })];
    await mount({ operator: false, securityOperator: false });
    const approve = await screen.findByRole("button", { name: /^approve$/i });
    expect(approve).toBeDisabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeDisabled();
  });

  it("a security caller gets both off on a marked row whose server verdict is absent", async () => {
    rows = [egress({ rules_unreadable: true })];
    await mount({ operator: true, securityOperator: true });
    expect(await screen.findByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeDisabled();
    // The card says to retry, not that security access is missing.
    expect(screen.getByText(R.RETRY_ONLY)).toBeInTheDocument();
    expect(screen.queryByText(SECURITY_ONLY_REASON)).toBeNull();
  });

  it("a security caller with the server's yes opens on Once and the send carries Once", async () => {
    rows = [egress({ rules_unreadable: true, decidable: true })];
    const user = await mount({ operator: true, securityOperator: true });
    await user.click(await screen.findByRole("button", { name: /^approve$/i }));
    const dialog = within(await screen.findByRole("dialog"));
    expect(dialog.getByRole("radio", { name: once })).toHaveAttribute("aria-checked", "true");
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("apr_1", "", ...decisionArgs("once"));
  });

  it("sends nothing when a poll lands under the open dialog and marks the row with no yes", async () => {
    rows = [egress()];
    const user = await mount({ operator: false, securityOperator: false });
    await user.click(await screen.findByRole("button", { name: /^approve$/i }));
    await screen.findByRole("dialog");
    rows = [egress({ rules_unreadable: true })];
    await act(() => vi.advanceTimersByTimeAsync(10_500));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(R.RETRY_ONLY);
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("titles a refusal confirmed as unreadable rules with the generic failure, and explains it in the description", async () => {
    rows = [egress({ decidable: true })];
    approveMock.mockRejectedValueOnce(new HttpError(403, "above the rule", "decision_scope_above_rule"));
    const user = await mount({ operator: true, securityOperator: true });
    await user.click(await screen.findByRole("button", { name: /^approve$/i }));
    const dialog = within(await screen.findByRole("dialog"));
    rows = [egress({ decidable: true, rules_unreadable: true })];
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(toastError.mock.calls[0][0]).toBe(APPROVALS.TOAST_APPROVE_FAILED);
    expect(toastError.mock.calls[0][1]).toEqual({ description: R.AFTER_REFUSAL });
  });

  it("keeps the server's words when the read after a refusal fails", async () => {
    rows = [egress({ decidable: true })];
    approveMock.mockRejectedValueOnce(new HttpError(403, "the deciders allow this request up to \"once\"", "decision_scope_above_rule"));
    const user = await mount({ operator: true, securityOperator: true });
    await user.click(await screen.findByRole("button", { name: /^approve$/i }));
    const dialog = within(await screen.findByRole("dialog"));
    failList = true;
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(JSON.stringify(toastError.mock.calls[0])).not.toContain(R.AFTER_REFUSAL);
  });
});

describe("the Approvals inbox, an approval of a held kubectl write sent after a later listing", () => {
  const approveName = /^approve once/i;
  for (const [label, next] of [
    ["lost the exact body", () => [kubeRow({ call_text: undefined })]],
    ["no longer holds the request", () => [] as ApprovalRequest[]],
  ] as const) {
    it(`sends nothing when the newest listing ${label}`, async () => {
      rows = [kubeRow()];
      await mount({ operator: true, securityOperator: true });
      const approve = await screen.findByRole("button", { name: approveName });
      const stale = handlerOf(approve);
      rows = next();
      await act(() => vi.advanceTimersByTimeAsync(10_500));
      await act(async () => stale());
      expect(approveMock).not.toHaveBeenCalled();
    });
  }
});
