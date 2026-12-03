/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// An approve that a walls layer refused turns that row's Approve off on the strip, and Deny stays on. A later read
// does not turn it back on: a layer the list could not read leaves the row unmarked while the approve still refuses.
// The run page holds the same refusals above its tabs: the strip reads them, and hands its own walls refusals up.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";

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
import { HttpError } from "../../lib/api/core";

const ROW = makeApproval({ id: "e1", run_id: "r1", kind: "egress_domain", requested_scope: { host: "paste.example.net" }, state: "PENDING", requested_at: "" });

async function mount(props: Partial<Parameters<typeof LiveApprovals>[0]> = {}) {
  listApprovalsMock.mockImplementation(() => Promise.resolve([ROW]));
  render(
    <OperatorProvider operator={false} securityOperator={false}>
      <LiveApprovals runId="r1" {...props} />
    </OperatorProvider>,
  );
  return { panel: await screen.findByTestId("live-approvals"), user: userEvent.setup({ pointerEventsCheck: 0 }) };
}
const approveBtn = (el: HTMLElement) => within(el).getByRole("button", { name: /^Approve$/ });
const denyBtn = (el: HTMLElement) => within(el).getByRole("button", { name: /^Deny$/ });
const carets = (el: HTMLElement) => within(el).queryAllByRole("button", { name: /more options/i });
// The refusal has been handled once its toast is out and the row is no longer busy (Deny is off while it is).
async function refused(el: HTMLElement) {
  await waitFor(() => expect(toast.error).toHaveBeenCalled());
  await waitFor(() => expect(denyBtn(el)).toBeEnabled());
}

describe("LiveApprovals: an approve a walls layer refused", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
    vi.mocked(toast.error).mockClear();
  });

  it.each(["boundary_host", "restriction_host", "wall_preset_host", "agent_rules_host", "runner_walls_host", "personal_walls_host"])(
    "a %s refusal turns Approve and its caret off, and leaves Deny on",
    async (reason) => {
      approveMock.mockRejectedValueOnce(new HttpError(403, "x", reason));
      const { panel, user } = await mount();
      expect(carets(panel)).toHaveLength(2);
      await user.click(approveBtn(panel));
      await refused(panel);
      expect(approveBtn(panel)).toBeDisabled();
      expect(carets(panel)).toHaveLength(1);
    },
  );

  it("keeps Approve off after a later read that does not mark the row, and Deny still asks", async () => {
    approveMock.mockRejectedValueOnce(new HttpError(403, "x", "runner_walls_host"));
    const { panel, user } = await mount();
    await user.click(approveBtn(panel));
    await refused(panel);
    expect(approveBtn(panel)).toBeDisabled();
    const seen = listApprovalsMock.mock.calls.length;
    await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(seen + 1), { timeout: 8000 });
    expect(approveBtn(panel)).toBeDisabled();
    expect(approveMock).toHaveBeenCalledTimes(1);
    // Deny still asks for its confirmation.
    await user.click(denyBtn(panel));
    expect(await screen.findByRole("alertdialog")).toBeInTheDocument();
  }, 20000);

  it.each([
    ["a 409 with a walls reason", new HttpError(409, "x", "runner_walls_host")],
    ["a 403 with no walls reason", new HttpError(403, "x", "")],
  ])("leaves Approve on after %s, and hands nothing to the page", async (_name, e) => {
    const onWallsRefusal = vi.fn();
    approveMock.mockRejectedValueOnce(e);
    const { panel, user } = await mount({ onWallsRefusal });
    await user.click(approveBtn(panel));
    await refused(panel);
    expect(approveBtn(panel)).toBeEnabled();
    expect(carets(panel)).toHaveLength(2);
    expect(onWallsRefusal).not.toHaveBeenCalled();
  });

  it("turns Approve off for a row the page holds a walls refusal for, and leaves Deny on", async () => {
    const { panel } = await mount({ wallsHeld: new Set(["e1"]) });
    expect(await within(panel).findByRole("button", { name: /^Approve$/ })).toBeDisabled();
    expect(denyBtn(panel)).toBeEnabled();
    expect(carets(panel)).toHaveLength(1);
  });

  it.each([
    ["runner_walls_host", ["e1"]],
    ["capability_egress_host", []],
  ])("hands a %s refusal to the page as %j", async (reason, ids) => {
    const onWallsRefusal = vi.fn();
    approveMock.mockRejectedValueOnce(new HttpError(403, "x", reason));
    const { panel, user } = await mount({ onWallsRefusal });
    await user.click(approveBtn(panel));
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    expect(onWallsRefusal.mock.calls.map((c) => c[0])).toEqual(ids);
  });
});
