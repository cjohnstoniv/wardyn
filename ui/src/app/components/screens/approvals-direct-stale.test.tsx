/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Approvals inbox's direct actions (an Azure DevOps escalation, a held push, a held kubectl write) sent from a handler
// drawn before a later listing: with the request gone from the list the card came from, or no longer pending, nothing is
// sent, a deny included; a kubectl deny still goes while the row is pending and has lost its body.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, within, act, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalRequest } from "../../lib/types";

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
const adoRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "ado-1",
    kind: "tool_call",
    grant_id: "grant_1",
    requested_scope: { lane: "azure_devops", provider_id: "row_1", org: "acme", grant_id: "grant_1", capability: "code_write", repo: "api", ref_class: "", tool: "Azure DevOps", cmd: "Push" },
    decidable: true,
    ...over,
  });
const pushRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "push-1",
    kind: "push_content",
    requested_scope: { repo: "github.com/acme/widgets", branch: "refs/heads/x", acts_as: "github_token:1", paths: ["a.txt"], paths_total: 1, commits: ["d".repeat(40)], paths_digest: "a".repeat(64), acts_as_kind: "github_app", acts_as_label: "dana@acme.example" },
    decidable: true,
    ...over,
  });
const kubeRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "k1",
    kind: "tool_call",
    requested_scope: { cluster: "k8s.example", namespace: "staging", method: "PATCH", path: "/apis/apps/v1/namespaces/staging/deployments/web", call_sha256: "5be1c09f7a2d".padEnd(64, "0"), hold_seconds: 90 },
    held: true,
    decidable: true,
    call_text: { arguments: "{}" },
    ...over,
  });

const handlerOf = (el: HTMLElement) => {
  const key = Object.keys(el).find((k) => k.startsWith("__reactProps$"))!;
  return (el as unknown as Record<string, { onClick: () => void }>)[key].onClick;
};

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

describe("the Approvals inbox, a direct action after a later listing", () => {
  const cases = [
    ["an Azure DevOps escalation", () => adoRow(), "ado-capability-card"],
    ["a held push", () => pushRow(), "push-content-card"],
  ] as const;

  for (const [label, make, testId] of cases) {
    for (const verb of ["Approve", "Deny"] as const) {
      it(`sends no ${verb.toLowerCase()} for ${label} once the list has dropped it`, async () => {
        rows = [make()];
        await mount();
        const stale = handlerOf(within(await screen.findByTestId(testId)).getByRole("button", { name: new RegExp(`^${verb}$`) }));
        rows = [];
        await poll();
        await act(async () => stale());
        expect(approveMock).not.toHaveBeenCalled();
        expect(denyMock).not.toHaveBeenCalled();
      });

      it(`sends no ${verb.toLowerCase()} for ${label} once it has left the pending state`, async () => {
        rows = [make()];
        await mount();
        const stale = handlerOf(within(await screen.findByTestId(testId)).getByRole("button", { name: new RegExp(`^${verb}$`) }));
        rows = [{ ...make(), state: "APPROVED" } as ApprovalRequest];
        await poll();
        await act(async () => stale());
        expect(approveMock).not.toHaveBeenCalled();
        expect(denyMock).not.toHaveBeenCalled();
      });
    }
  }

  it("sends no deny for a held kubectl write once the list has dropped it", async () => {
    rows = [kubeRow()];
    await mount();
    const stale = handlerOf(within(await screen.findByTestId("kube-call-card")).getByRole("button", { name: /deny/i }));
    rows = [];
    await poll();
    await act(async () => stale());
    expect(denyMock).not.toHaveBeenCalled();
  });

  it("still denies a held kubectl write that lost its body while it is pending", async () => {
    rows = [kubeRow()];
    const user = await mount();
    await screen.findByTestId("kube-call-card");
    rows = [kubeRow({ call_text: undefined })];
    await poll();
    await user.click(within(await screen.findByTestId("kube-call-card")).getByRole("button", { name: /deny/i }));
    await waitFor(() => expect(denyMock).toHaveBeenCalledTimes(1));
    expect(approveMock).not.toHaveBeenCalled();
  });
});
