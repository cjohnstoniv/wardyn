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
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";
import { RUN_HEADER } from "../wardyn/copy/run-header";
import { RUNS_ROW_WORD } from "../wardyn/copy/runs-landing";
import { rowPresentation } from "./runs/runs-model";
import { viewerNoDecision } from "./run-detail/viewer-blocked";
import { makeRun } from "../../../test/factories";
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

function renderRun(rows: () => ApprovalRequest[], who: { operator: boolean; securityOperator: boolean }) {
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
  return userEvent.setup({ pointerEventsCheck: 0, advanceTimers: vi.advanceTimersByTimeAsync });
}

async function openTab(rows: () => ApprovalRequest[], who: { operator: boolean; securityOperator: boolean }, label: string = APPROVALS_TAB.WAITING) {
  const user = renderRun(rows, who);
  await user.click(await screen.findByRole("tab", { name: /approvals/i }));
  const region = await screen.findByRole("region", { name: label });
  return { user, region: within(region) };
}

describe("RunDetailScreen Approvals tab: rules that cannot be read", () => {
  it("a member gets Approve and Deny off, and the header and the tab label say retry, on a marked row with no server yes", async () => {
    const { region } = await openTab(() => [MARKED()], { operator: false, securityOperator: false }, APPROVALS_TAB.WAITING_RETRY);
    await waitFor(() => expect(region.getByRole("button", { name: /^approve$/i })).toBeDisabled());
    expect(region.getByRole("button", { name: /^deny$/i })).toBeDisabled();
  });

  it("a security caller gets Approve and Deny off on a marked row whose server verdict is absent", async () => {
    const { region } = await openTab(() => [MARKED()], { operator: true, securityOperator: true }, APPROVALS_TAB.WAITING_RETRY);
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

describe("RunDetailScreen Approvals tab: a dialog whose request leaves the list", () => {
  it("cannot be submitted once the same request comes back decided by someone else", async () => {
    let current = [EGRESS("egress-1", { host: "registry.example.test" })];
    const { user, region } = await openTab(() => current, { operator: true, securityOperator: true });
    await user.click(await region.findByRole("button", { name: /^approve$/i }));
    await screen.findByRole("dialog");
    current = [{ ...EGRESS("egress-1", { host: "registry.example.test" }), state: "APPROVED" } as ApprovalRequest];
    await act(() => vi.advanceTimersByTimeAsync(4000));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(DECIDERS_INBOX.REQUEST_GONE);
    expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(approveMock).not.toHaveBeenCalled();
  });

  it("cannot be submitted once a refresh lands without the request", async () => {
    let current = [EGRESS("egress-1", { host: "registry.example.test" })];
    const { user, region } = await openTab(() => current, { operator: true, securityOperator: true });
    await user.click(await region.findByRole("button", { name: /^approve$/i }));
    await screen.findByRole("dialog");
    current = [];
    await act(() => vi.advanceTimersByTimeAsync(4000));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByTestId("decide-off-note")).toHaveTextContent(DECIDERS_INBOX.REQUEST_GONE);
    expect(dialog.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(approveMock).not.toHaveBeenCalled();
  });
});

describe("RunDetailScreen Approvals tab: an approval of a held kubectl write sent after a later listing", () => {
  const kube = (over: Partial<ApprovalRequest> = {}) =>
    ({
      id: "k1",
      run_id: "run-1",
      kind: "tool_call",
      state: "PENDING",
      requested_at: new Date().toISOString(),
      requested_scope: { cluster: "k8s.example", namespace: "staging", method: "PATCH", path: "/apis/apps/v1/namespaces/staging/deployments/web", call_sha256: "5be1c09f7a2d".padEnd(64, "0"), hold_seconds: 90 },
      held: true,
      call_text: { arguments: "{}" },
      ...over,
    }) as ApprovalRequest;
  const handlerOf = (el: HTMLElement) => {
    const key = Object.keys(el).find((k) => k.startsWith("__reactProps$"))!;
    return (el as unknown as Record<string, { onClick: () => void }>)[key].onClick;
  };

  for (const [label, next] of [
    ["lost the exact body", () => [kube({ call_text: undefined })]],
    ["no longer holds the request", () => [] as ApprovalRequest[]],
    ["holds it as decided by someone else", () => [kube({ state: "APPROVED" })]],
  ] as const) {
    it(`sends nothing when the newest listing ${label}`, async () => {
      let current = [kube()];
      const { region } = await openTab(() => current, { operator: true, securityOperator: true });
      const stale = handlerOf(await region.findByRole("button", { name: /^approve once/i }));
      current = next();
      await act(() => vi.advanceTimersByTimeAsync(4000));
      await act(async () => stale());
      expect(approveMock).not.toHaveBeenCalled();
    });
  }
});

describe("RunDetailScreen: a hold no one can decide", () => {
  // The only pending request is a legacy run-only host hold under unreadable rules. The detail answer carries no
  // attention, so the page reads the rows; the strip carries the row and no separate decision bar mounts.
  const legacyHold = (): ApprovalRequest =>
    ({
      id: "host-1",
      run_id: "run-1",
      kind: "tool_call",
      state: "PENDING",
      requested_at: new Date().toISOString(),
      requested_scope: { host: "api.payments.example.com", method: "POST", path: "/v1/refunds", call_sha256: "7ab4c1e09d3f".padEnd(64, "0"), hold_seconds: 90 },
      held: true,
      rules_unreadable: true,
      decidable: true,
    }) as ApprovalRequest;

  for (const who of [
    ["a member", { operator: false, securityOperator: false }],
    ["a security caller", { operator: true, securityOperator: true }],
  ] as const) {
    it(`says no one can decide it, with no Review prompt and no decision bar, for ${who[0]}`, async () => {
      renderRun(() => [legacyHold()], who[1]);
      expect(await screen.findByText(RUN_HEADER.NO_DECISION)).toBeInTheDocument();
      expect(screen.queryByText(RUN_HEADER.WAITING_FOR_ADMIN)).toBeNull();
      expect(screen.queryByText(RUN_HEADER.WAITING)).toBeNull();
      expect(screen.queryByText(/· Review/)).toBeNull();
      expect(screen.queryByTestId("decision-bar")).toBeNull();
      expect((await screen.findByTestId("host-call-card"))).toHaveTextContent(RULES_UNREADABLE.RETRY_ONLY);
    });
  }

  it("labels the Approvals tab the same way", async () => {
    await openTab(() => [legacyHold()], { operator: true, securityOperator: true }, APPROVALS_TAB.NO_DECISION);
  });

  it("agrees with the runs list row for the same hold", async () => {
    const row = rowPresentation(makeRun({ attention: { kind: "approval", by: "none", pending: 1 } }), false);
    expect(row).toMatchObject({ word: RUNS_ROW_WORD.HELD_NO_DECISION, action: null, needsYou: false });
    expect(viewerNoDecision([legacyHold()])).toBe(true);
    renderRun(() => [legacyHold()], { operator: false, securityOperator: false });
    expect(await screen.findByText(RUN_HEADER.NO_DECISION)).toBeInTheDocument();
  });
});
