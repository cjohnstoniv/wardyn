/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's Approvals tab for a request whose approval rules cannot be read (the row's rules_unreadable): a member and a
// security caller with no server yes get the notice and no choice, a poll that lands under an open dialog is judged at
// the send, and the sent scope is Once.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, within, act, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import type { ApprovalRequest } from "../../lib/types";

const getRunMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => getRunMock(...a),
    getGrants: vi.fn().mockResolvedValue([]),
    killRun: vi.fn(),
    getFiles: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getResources: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getModelUsage: vi.fn().mockResolvedValue({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
    getAttachHolder: vi.fn().mockResolvedValue({ held: false }),
    takeoverAttach: vi.fn(),
  },
}));
const listApprovalsMock = vi.fn();
const approveMock = vi.fn();
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: vi.fn(),
  },
}));
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  audit: { listAudit: vi.fn().mockResolvedValue([]) },
  egressFromAudit: () => [],
  exitCodeFromAudit: (await importOriginal<typeof import("../../lib/api/audit")>()).exitCodeFromAudit,
  createRequestFromAudit: () => ({}),
  runEndingFromAudit: () => undefined,
}));
vi.mock("../../lib/api/recordings", () => ({ recordings: { getRecording: vi.fn().mockResolvedValue(null) } }));
vi.mock("../../lib/api/health", () => ({ health: { health: vi.fn().mockResolvedValue({}) } }));
vi.mock("sonner", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn() } }));

import { RunDetailScreen } from "./run-detail";
import { OperatorProvider } from "../wardyn/operator-context";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { APPROVALS_TAB, APPROVAL_SCOPE_LABEL, RULES_UNREADABLE } from "../wardyn/copy/approvals";
import { RUNS_ROW_WORD } from "../wardyn/copy/runs-landing";
import { decisionArgs } from "../../lib/types";

const ME = "member@corp";
const RUN_ROW = {
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: ME,
  agent: "codex",
  repo: "acme/widgets",
  task: "fetch a package",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://wardyn.local/agent-run/run-1",
  runner_target: "docker",
  interactive: false,
};
const EGRESS = (id: string, scope: Record<string, unknown>): ApprovalRequest => ({
  id,
  run_id: "run-1",
  kind: "egress_domain",
  requested_scope: scope,
  state: "PENDING",
  requested_at: new Date().toISOString(),
} as ApprovalRequest);




const once = () => new RegExp(`^${APPROVAL_SCOPE_LABEL.once}`);
const MARKED = (over: Partial<ApprovalRequest> = {}): ApprovalRequest => ({ ...EGRESS("egress-1", { host: "registry.example.test" }), rules_unreadable: true, ...over });

beforeEach(() => {
  vi.clearAllMocks();
  vi.useFakeTimers({ shouldAdvanceTime: true });
});
afterEach(() => vi.useRealTimers());

async function openTab(rows: () => ApprovalRequest[], who: { operator: boolean; securityOperator: boolean }, label: string = APPROVALS_TAB.WAITING) {
  getRunMock.mockImplementation(async () => ({ ...RUN_ROW }));
  listApprovalsMock.mockImplementation(async () => rows());
  approveMock.mockResolvedValue({});
  render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <OperatorProvider operator={who.operator} securityOperator={who.securityOperator} principal={ME}>
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </ModelAccessProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
  const user = userEvent.setup({ pointerEventsCheck: 0, advanceTimers: vi.advanceTimersByTimeAsync });
  await user.click(await screen.findByRole("tab", { name: /approvals/i }));
  const region = await screen.findByRole("region", { name: label });
  return { user, region: within(region) };
}

describe("RunDetailScreen Approvals tab: rules that cannot be read", () => {
  it("a member gets Approve and Deny off, and the header says so, on a marked row with no server yes", async () => {
    const { region } = await openTab(() => [MARKED()], { operator: false, securityOperator: false }, RUNS_ROW_WORD.WAITING_FOR_ADMIN);
    await waitFor(() => expect(region.getByRole("button", { name: /^approve$/i })).toBeDisabled());
    expect(region.getByRole("button", { name: /^deny$/i })).toBeDisabled();
  });

  it("a security caller gets Approve and Deny off on a marked row whose server verdict is absent", async () => {
    const { region } = await openTab(() => [MARKED()], { operator: true, securityOperator: true }, RUNS_ROW_WORD.WAITING_FOR_ADMIN);
    await waitFor(() => expect(region.getByRole("button", { name: /^approve$/i })).toBeDisabled());
    expect(region.getByRole("button", { name: /^deny$/i })).toBeDisabled();
  });

  it("a security caller with the server's yes opens on Once and sends Once", async () => {
    const { user, region } = await openTab(() => [MARKED({ decidable: true })], { operator: true, securityOperator: true });
    await user.click(await region.findByRole("button", { name: /^approve$/i }));
    const dialog = within(await screen.findByRole("dialog"));
    expect(dialog.getByRole("radio", { name: once() })).toHaveAttribute("aria-checked", "true");
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("egress-1", "", ...decisionArgs("once"));
  });

  it("sends nothing when a poll lands under the open dialog and marks the row with no yes", async () => {
    let marked = false;
    const rows = () => [marked ? MARKED() : EGRESS("egress-1", { host: "registry.example.test" })];
    const { user, region } = await openTab(rows, { operator: false, securityOperator: false });
    await user.click(await region.findByRole("button", { name: /^approve$/i }));
    await screen.findByRole("dialog");
    marked = true;
    await act(() => vi.advanceTimersByTimeAsync(4000));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(RULES_UNREADABLE.RETRY_ONLY);
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    expect(approveMock).not.toHaveBeenCalled();
  });
});
