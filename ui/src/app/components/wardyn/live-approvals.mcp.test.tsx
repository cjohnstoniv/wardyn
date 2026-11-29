/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A hold raised by an MCP server's sandbox: named by its server, and decided for the run at most.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { APPROVAL_SCOPE_HINT, APPROVAL_SCOPE_LABEL } from "./copy/approvals";
import { MCP_ROW } from "./copy/run-detail/mcp-servers";

const listApprovalsMock = vi.fn((..._a: unknown[]): Promise<ApprovalRequest[]> => Promise.resolve([]));
vi.mock("../../lib/api/approvals", () => ({
  approvals: { listApprovals: (...a: unknown[]) => listApprovalsMock(...a), approve: vi.fn(), deny: vi.fn() },
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";

const hold = (scope: Record<string, unknown>) =>
  makeApproval({ id: "a1", run_id: "r1", kind: "egress_domain", requested_scope: scope, state: "PENDING", requested_at: "" });

describe("LiveApprovals, a hold from an MCP server's sandbox", () => {
  beforeEach(() => listApprovalsMock.mockReset());

  it("names its server and offers Once, This run and Until... but not Always", async () => {
    listApprovalsMock.mockResolvedValue([hold({ host: "files.example.com", mcp_sandbox: "docs-search" })]);
    render(<LiveApprovals runId="r1" hasWorkspace />);
    const row = await screen.findByTestId("live-approval-row");
    expect(within(row).getByText(MCP_ROW.chip("docs-search"))).toBeInTheDocument();
    expect(within(row).getByText(MCP_ROW.source("docs-search"))).toBeInTheDocument();

    await userEvent.setup({ pointerEventsCheck: 0 }).click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    const menu = await screen.findByRole("dialog", { name: /more options/i });
    const buttons = within(menu).getAllByRole("button");
    expect(buttons.map((b) => b.textContent)).toEqual([
      `${APPROVAL_SCOPE_LABEL.once}${APPROVAL_SCOPE_HINT.once}`,
      `${APPROVAL_SCOPE_LABEL.run}${APPROVAL_SCOPE_HINT.run}`,
      `${APPROVAL_SCOPE_LABEL.until}${APPROVAL_SCOPE_HINT.until}`,
    ]);
  });

  it("leaves the agent's own hold as it was: no label, and Always still offered", async () => {
    listApprovalsMock.mockResolvedValue([hold({ host: "files.example.com" })]);
    render(<LiveApprovals runId="r1" hasWorkspace />);
    const row = await screen.findByTestId("live-approval-row");
    expect(within(row).queryByText(/^MCP: /)).toBeNull();
    await userEvent.setup({ pointerEventsCheck: 0 }).click(within(row).getAllByRole("button", { name: /more options/i })[0]);
    expect(await screen.findByRole("button", { name: /^Always/ })).toBeInTheDocument();
  });
});
