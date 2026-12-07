/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run header's exit chip reads the run's own exit_code first and the audit trail only as a fallback for a run
// that record does not carry one for.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";

const getRunMock = vi.fn();
const listAuditMock = vi.fn();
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
vi.mock("../../lib/api/approvals", () => ({
  approvals: { listApprovals: vi.fn().mockResolvedValue([]), approve: vi.fn(), deny: vi.fn() },
}));
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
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

const RUN = {
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "codex-cli",
  repo: "acme/widgets",
  task: "fix the flaky test",
  confinement_class: "CC2",
  state: "FAILED",
  spiffe_id: "spiffe://wardyn.local/agent-run/run-1",
  runner_target: "docker",
  interactive: false,
};

function renderRun(run: Record<string, unknown>) {
  getRunMock.mockResolvedValue(run);
  render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <OperatorProvider operator securityOperator principal="me">
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </ModelAccessProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
}

const complete = (exit_code: number) => ({
  id: "complete-1",
  time: new Date().toISOString(),
  actor_type: "system",
  actor: "wardynd",
  action: "run.complete",
  target: "run-1",
  outcome: "failure",
  data: { exit_code },
});

beforeEach(() => {
  vi.clearAllMocks();
  listAuditMock.mockReset();
  listAuditMock.mockResolvedValue([]);
});

describe("RunDetailScreen: the header's exit code", () => {
  it("shows the run's own exit_code when its audit slice is empty", async () => {
    renderRun({ ...RUN, exit_code: 3 });
    expect(await screen.findByText("exit 3")).toBeInTheDocument();
  });

  it("shows a clean exit 0 from the run record", async () => {
    renderRun({ ...RUN, state: "COMPLETED", exit_code: 0 });
    expect(await screen.findByText("exit 0")).toBeInTheDocument();
  });

  it("prefers the recorded exit_code over the audit row's", async () => {
    listAuditMock.mockImplementation((_id: unknown, filter?: { action?: string }) =>
      Promise.resolve(filter?.action === "run.complete" ? [complete(137)] : []));
    renderRun({ ...RUN, exit_code: 2 });
    expect(await screen.findByText("exit 2")).toBeInTheDocument();
    expect(screen.queryByText("exit 137")).not.toBeInTheDocument();
  });

  it("falls back to the audit row for a run with no exit_code", async () => {
    listAuditMock.mockImplementation((_id: unknown, filter?: { action?: string }) =>
      Promise.resolve(filter?.action === "run.complete" ? [complete(5)] : []));
    renderRun(RUN);
    expect(await screen.findByText("exit 5")).toBeInTheDocument();
  });
});
