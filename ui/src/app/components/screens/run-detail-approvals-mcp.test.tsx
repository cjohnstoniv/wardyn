/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's Approvals tab does not offer Always on a hold that came from an MCP server's sandbox: the server
// accepts once, until and run for it. An ordinary hold keeps Always.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, fireEvent } from "@testing-library/react";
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
import { APPROVALS_TAB, APPROVAL_SCOPE_LABEL } from "../wardyn/copy/approvals";

const ME = "member@corp";
const RUN_ROW = {
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: ME,
  agent: "claude-code",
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


async function openDecision(scope: Record<string, unknown>) {
  getRunMock.mockResolvedValue(RUN_ROW);
  listApprovalsMock.mockResolvedValue([EGRESS("egress-1", scope)]);
  render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <OperatorProvider operator securityOperator principal={ME}>
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </ModelAccessProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
  const user = userEvent.setup({ pointerEventsCheck: 0 });
  await user.click(await screen.findByRole("tab", { name: /approvals/i }));
  const region = await screen.findByRole("region", { name: APPROVALS_TAB.WAITING });
  fireEvent.click(within(region).getByRole("button", { name: /^approve$/i }));
  return within(await screen.findByRole("dialog"));
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("RunDetailScreen Approvals tab: the scope menu", () => {
  it("offers no Always on a hold from an MCP server's sandbox", async () => {
    const dialog = await openDecision({ host: "registry.example.test", mcp_sandbox: "docs-index" });
    expect(dialog.getAllByRole("radio").map((r) => r.textContent)).not.toContainEqual(expect.stringContaining(APPROVAL_SCOPE_LABEL.always));
    expect(dialog.getByRole("radio", { name: new RegExp(APPROVAL_SCOPE_LABEL.run) })).toBeInTheDocument();
  });

  it("keeps Always on an ordinary hold", async () => {
    const dialog = await openDecision({ host: "registry.example.test" });
    expect(dialog.getAllByRole("radio").map((r) => r.textContent)).toContainEqual(expect.stringContaining(APPROVAL_SCOPE_LABEL.always));
  });
});
