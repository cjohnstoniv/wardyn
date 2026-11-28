/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A live run polls every few seconds. A poll that lands while the operator has the approve dialog open must not
// change the scope or the reason they chose: the decision is sent exactly as the dialog showed it.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, within, fireEvent, act, waitFor } from "@testing-library/react";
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
import { setField } from "../../../test/set-field";
import { decisionArgs } from "../../lib/types";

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



beforeEach(() => {
  vi.clearAllMocks();
  vi.useFakeTimers({ shouldAdvanceTime: true });
});
afterEach(() => vi.useRealTimers());

async function openApprove(rows: () => ApprovalRequest[]) {
  getRunMock.mockImplementation(async () => ({ ...RUN_ROW }));
  listApprovalsMock.mockImplementation(async () => rows());
  approveMock.mockResolvedValue({});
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
  const user = userEvent.setup({ pointerEventsCheck: 0, advanceTimers: vi.advanceTimersByTime });
  await user.click(await screen.findByRole("tab", { name: /approvals/i }));
  const region = await screen.findByRole("region", { name: APPROVALS_TAB.WAITING });
  fireEvent.click(within(region).getByRole("button", { name: /^approve$/i }));
  return { user, dialog: within(await screen.findByRole("dialog")) };
}
const once = () => new RegExp(`^${APPROVAL_SCOPE_LABEL.once}`);

describe("RunDetailScreen Approvals tab: a poll under an open dialog", () => {
  it("sends the scope and reason the operator chose after a refresh of equal data", async () => {
    const { user, dialog } = await openApprove(() => [EGRESS("egress-1", { host: "registry.example.test" })]);
    await user.click(dialog.getByRole("radio", { name: once() }));
    setField(dialog.getByRole("textbox"), "checked the host");

    const polled = listApprovalsMock.mock.calls.length;
    await act(() => vi.advanceTimersByTimeAsync(4000));
    expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(polled);

    const again = within(screen.getByRole("dialog"));
    expect(again.getByRole("radio", { name: once() })).toHaveAttribute("aria-checked", "true");
    await user.click(again.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("egress-1", "checked the host", ...decisionArgs("once"));
  });

  it("opens a request capped at Once on Once, with Until, This run and Always disabled, and sends the Once args", async () => {
    const { user, dialog } = await openApprove(() => [{ ...EGRESS("egress-1", { host: "registry.example.test" }), max_scope: "once" }]);
    expect(dialog.getByRole("radio", { name: once() })).toHaveAttribute("aria-checked", "true");
    for (const label of [APPROVAL_SCOPE_LABEL.until, APPROVAL_SCOPE_LABEL.run, APPROVAL_SCOPE_LABEL.always]) {
      expect(dialog.getByRole("radio", { name: new RegExp(`^${label}`) })).toBeDisabled();
    }
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("egress-1", "", ...decisionArgs("once"));
  });

  it("narrows a chosen This run to Once when a poll brings a Once cap, and keeps the reason", async () => {
    let cap: ApprovalRequest["max_scope"];
    const { user, dialog } = await openApprove(() => [{ ...EGRESS("egress-1", { host: "registry.example.test" }), max_scope: cap }]);
    setField(dialog.getByRole("textbox"), "checked the host");
    expect(dialog.getByRole("radio", { name: /^This run/ })).toHaveAttribute("aria-checked", "true");
    cap = "once";
    await act(() => vi.advanceTimersByTimeAsync(4000));
    const again = within(screen.getByRole("dialog"));
    expect(again.getByRole("radio", { name: once() })).toHaveAttribute("aria-checked", "true");
    expect((again.getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked the host");
    await user.click(again.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("egress-1", "checked the host", ...decisionArgs("once"));
  });

  it("applies no cap to a credential request: it has no scope menu and approves with no scope args", async () => {
    const cred = { id: "cred-1", run_id: "run-1", kind: "credential", requested_scope: {}, state: "PENDING", requested_at: new Date().toISOString(), max_scope: "once" } as ApprovalRequest;
    const { user, dialog } = await openApprove(() => [cred]);
    expect(dialog.queryByRole("radiogroup")).toBeNull();
    await user.click(dialog.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("cred-1", "", ...decisionArgs("run"));
  });

  it("sends nothing on an Approve clicked in the same turn as a Once cap arrives; the next click sends Once", async () => {
    let release: (rows: ApprovalRequest[]) => void = () => {};
    const { user, dialog } = await openApprove(() => [EGRESS("egress-1", { host: "registry.example.test" })]);
    setField(dialog.getByRole("textbox"), "checked the host");
    listApprovalsMock.mockImplementationOnce(() => new Promise<ApprovalRequest[]>((res) => (release = res)));
    await act(() => vi.advanceTimersByTimeAsync(4000));
    await act(async () => {
      release([{ ...EGRESS("egress-1", { host: "registry.example.test" }), max_scope: "once" }]);
      await vi.advanceTimersByTimeAsync(0);
      // The answer has been taken and the dialog has not re-rendered yet: it still shows This run.
      expect(screen.getByRole("radio", { name: /^This run/ })).toHaveAttribute("aria-checked", "true");
      fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /^approve$/i }));
    });
    expect(approveMock).not.toHaveBeenCalled();
    const again = within(screen.getByRole("dialog"));
    expect(again.getByRole("radio", { name: once() })).toHaveAttribute("aria-checked", "true");
    expect((again.getByRole("textbox") as HTMLTextAreaElement).value).toBe("checked the host");
    await user.click(again.getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("egress-1", "checked the host", ...decisionArgs("once"));
  });
});
