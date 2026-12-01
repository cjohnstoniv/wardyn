/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Close on a request whose policy changed: it sends the existing deny, takes the server's 409 approval_policy_changed
// as the close it asked for, and has the caller read its list and count again. Approve and Deny stay off.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalRequest, MeCapabilities, RunDetail, SetupStatus } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { SCENARIO_HARNESSES } from "../../lib/new-run-fixtures/scenarios/harnesses";
import { HttpError } from "../../lib/api/core";
import { APPROVAL_HOST_EXACT as E, APPROVAL_POLICY as P } from "./copy/approvals";
import { ModelAccessProvider } from "./model-access-context";
import { ApprovalCard } from "../screens/approvals-cards";

const listApprovalsMock = vi.fn((..._a: unknown[]): Promise<ApprovalRequest[]> => Promise.resolve([]));
const denyMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const toastError = vi.fn();
const toastSuccess = vi.fn();
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: vi.fn(),
    deny: (...a: unknown[]) => denyMock(...a),
  },
}));
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: async () => ({ id: "r1", agent: "codex", repo: "acme/web-app", title: "Login test fix", state: "RUNNING", confinement_class: "CC1" }) satisfies Partial<RunDetail> },
}));
vi.mock("../../lib/api/permissions", () => ({
  permissions: {
    getMyCapabilities: () =>
      Promise.resolve({ grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 } satisfies MeCapabilities),
  },
}));
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastError(...a), success: (...a: unknown[]) => toastSuccess(...a), info: vi.fn() },
}));

import { OperatorProvider } from "./operator-context";
import { ApprovalsScreen } from "../screens/approvals";

const DIGEST = "9f2c41ab07e3" + "c".repeat(52);
const stale = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    id: "a1", run_id: "r1", kind: "egress_domain", state: "PENDING", requested_at: "", requested_scope: { host: "registry.npmjs.org" },
    policy_generation: 1, policy_digest: DIGEST, policy_changed: true, ...over,
  });
const exactStale = () =>
  stale({
    id: "apr_exact", kind: "tool_call",
    requested_scope: {
      host: "api.example.com", method: "POST", path: "/v1/items", call_sha256: "a".repeat(64), hold_seconds: 90,
      exact: {
        scheme: "https", port: 8443, instance: "5be14c09a7d2" + "0".repeat(20), query_sha256: "3".repeat(64), query_bytes: 214, media_type: "application/json",
        content_type_sha256: "7".repeat(64), content_type_bytes: 31, content_encoding: "", body_sha256: "e".repeat(64), body_bytes: 1229,
      },
    },
  });
const policyChanged = () => new HttpError(409, "The run's policy changed.", "approval_policy_changed");
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });

const showCard = (item: ApprovalRequest, onStaleClosed?: (id: string) => void | Promise<void>) =>
  render(
    <MemoryRouter>
      <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
        <ApprovalCard item={item} caps={null} onAct={() => {}} onAdoDecide={async () => {}} onPushDecide={async () => {}} onStaleClosed={onStaleClosed} />
      </ModelAccessProvider>
    </MemoryRouter>,
  );

beforeEach(() => {
  listApprovalsMock.mockReset();
  denyMock.mockReset();
  toastError.mockReset();
  toastSuccess.mockReset();
});

describe("Close on a stale request", () => {
  it("sends the deny, takes the 409 as closed, and asks the caller to read its list again; Approve and Deny stay off", async () => {
    denyMock.mockRejectedValue(policyChanged());
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await screen.findByText("Login test fix");
    expect(screen.getByText(P.CLOSE_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(denyMock).toHaveBeenCalledWith("a1", P.CLOSE_REASON);
    expect(toastSuccess).toHaveBeenCalledWith(P.TOAST_CLOSED);
    expect(toastError).not.toHaveBeenCalled();
  });

  it("a deny that lands is a close too", async () => {
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(toastSuccess).toHaveBeenCalledWith(P.TOAST_CLOSED);
  });

  it("a request someone else decided first is read again without a closed toast", async () => {
    denyMock.mockRejectedValue(new HttpError(409, "already decided", "approval_already_decided"));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
  });

  it("any other failure toasts and reads nothing", async () => {
    denyMock.mockRejectedValue(new HttpError(500, "boom", "internal"));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalledWith(P.CLOSE_FAILED, expect.anything()));
    expect(onStaleClosed).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: P.CLOSE })).toBeEnabled();
  });

  it("an exact host request offers Close too", async () => {
    denyMock.mockRejectedValue(policyChanged());
    const onStaleClosed = vi.fn();
    showCard(exactStale(), onStaleClosed);
    const card = await screen.findByTestId("host-call-card");
    expect(within(card).getByRole("button", { name: E.APPROVE })).toBeDisabled();
    await userEvent.click(within(card).getByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("apr_exact"));
  });

  it("is absent on a current request, and where the caller offers no refresh", async () => {
    const { unmount } = showCard(stale({ policy_changed: false }), vi.fn());
    await screen.findByText("Login test fix");
    expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull();
    unmount();
    showCard(stale());
    await screen.findByText("Login test fix");
    expect(screen.getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull();
  });

  it("on the Approvals screen, a 409 close reads the list again and the request leaves it", async () => {
    let n = 0;
    listApprovalsMock.mockImplementation(async (state: unknown) => {
      if (state !== "PENDING") return [];
      n += 1;
      return n === 1 ? [stale()] : [];
    });
    denyMock.mockRejectedValue(policyChanged());
    render(
      <OperatorProvider operator={false} securityOperator principal="admin@acme.example">
        <MemoryRouter initialEntries={["/approvals"]}>
          <ModelAccessProvider status={null} onRefresh={() => {}}>
            <ApprovalsScreen />
          </ModelAccessProvider>
        </MemoryRouter>
      </OperatorProvider>,
    );
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await flush();
    expect(denyMock).toHaveBeenCalledTimes(1);
    expect(n).toBeGreaterThan(1);
    await vi.waitFor(() => expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull());
    expect(toastError).not.toHaveBeenCalled();
  });
});
