/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Close on a request whose policy changed: it posts the close-stale route, which the server answers by closing the row
// only while it is still stale, and has the caller read its list and count again. A row current again (409
// approval_policy_current) is read again with no closed toast. A server without the route leaves the row alone. It
// never denies. Approve and Deny stay off.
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
const closeStaleMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const toastError = vi.fn();
const toastSuccess = vi.fn();
const toastInfo = vi.fn();
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: vi.fn(),
    deny: (...a: unknown[]) => denyMock(...a),
    closeStale: (...a: unknown[]) => closeStaleMock(...a),
  },
}));
let runState: RunDetail["state"] = "RUNNING";
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: async () => ({ id: "r1", agent: "codex", repo: "acme/web-app", title: "Login test fix", state: runState, confinement_class: "CC1" }) satisfies Partial<RunDetail> },
}));
vi.mock("../../lib/api/permissions", () => ({
  permissions: {
    getMyCapabilities: () =>
      Promise.resolve({ grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 } satisfies MeCapabilities),
  },
}));
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastError(...a), success: (...a: unknown[]) => toastSuccess(...a), info: (...a: unknown[]) => toastInfo(...a) },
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
const policyCurrent = () => new HttpError(409, "It matches the current policy again.", "approval_policy_current");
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
  runState = "RUNNING";
  listApprovalsMock.mockReset();
  denyMock.mockReset();
  closeStaleMock.mockReset();
  closeStaleMock.mockResolvedValue({});
  toastError.mockReset();
  toastSuccess.mockReset();
  toastInfo.mockReset();
});

describe("Close on a stale request", () => {
  it("sends the close, never a plain deny, and asks the caller to read its list again; Approve and Deny stay off", async () => {
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await screen.findByText("Login test fix");
    expect(screen.getByText(P.CLOSE_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^approve$/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(closeStaleMock).toHaveBeenCalledWith("a1", P.CLOSE_REASON);
    expect(denyMock).not.toHaveBeenCalled();
    expect(toastSuccess).toHaveBeenCalledWith(P.TOAST_CLOSED);
    expect(toastError).not.toHaveBeenCalled();
  });

  it("a request current again is read again with no closed toast, so its buttons come back", async () => {
    closeStaleMock.mockRejectedValue(policyCurrent());
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
    expect(toastInfo).toHaveBeenCalledWith(P.NOW_CURRENT);
    expect(denyMock).not.toHaveBeenCalled();
  });

  it("a server without the close route leaves the row alone and never falls back to a deny", async () => {
    closeStaleMock.mockRejectedValue(new HttpError(404, "404 page not found", ""));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(toastInfo).toHaveBeenCalledWith(P.CLOSE_UNAVAILABLE));
    expect(onStaleClosed).not.toHaveBeenCalled();
    expect(denyMock).not.toHaveBeenCalled();
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: P.CLOSE })).toBeEnabled();
  });

  it("a run that ended refuses the close with a toast and the list is read again", async () => {
    closeStaleMock.mockRejectedValue(new HttpError(409, "The run has ended.", "approval_run_ended"));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(toastError).toHaveBeenCalledWith(P.CLOSE_FAILED, expect.anything());
    expect(toastSuccess).not.toHaveBeenCalled();
  });

  it("a request someone else decided first is read again without a closed toast", async () => {
    closeStaleMock.mockRejectedValue(new HttpError(409, "already decided", "approval_already_decided"));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(onStaleClosed).toHaveBeenCalledWith("a1"));
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
  });

  it("any other failure toasts and reads nothing", async () => {
    closeStaleMock.mockRejectedValue(new HttpError(500, "boom", "internal"));
    const onStaleClosed = vi.fn();
    showCard(stale(), onStaleClosed);
    await userEvent.click(await screen.findByRole("button", { name: P.CLOSE }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalledWith(P.CLOSE_FAILED, expect.anything()));
    expect(onStaleClosed).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: P.CLOSE })).toBeEnabled();
  });

  it("an exact host request offers Close too", async () => {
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

  it("is absent for a viewer who cannot decide the row: its unit's deciders leave the owner out, or its run ended", async () => {
    // A member viewer, not the security tier (the default identity), whose own run's unit rule names other deciders.
    const { unmount } = render(
      <OperatorProvider operator={false} securityOperator={false} principal="owner@acme.example">
        <MemoryRouter>
          <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
            <ApprovalCard item={stale({ deciders: ["unit_admins"] })} caps={null} onAct={() => {}} onAdoDecide={async () => {}} onPushDecide={async () => {}} onStaleClosed={vi.fn()} />
          </ModelAccessProvider>
        </MemoryRouter>
      </OperatorProvider>,
    );
    await screen.findByText("Login test fix");
    expect(screen.getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull();
    unmount();
    runState = "COMPLETED";
    const ended = showCard(stale(), vi.fn());
    await screen.findByText("Login test fix");
    await flush();
    expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull();
    ended.unmount();
    showCard(exactStale(), vi.fn());
    await screen.findByTestId("host-call-card");
    await flush();
    expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull();
    expect(closeStaleMock).not.toHaveBeenCalled();
  });

  it("on the Approvals screen, a close reads the list again and the request leaves it", async () => {
    let n = 0;
    listApprovalsMock.mockImplementation(async (state: unknown) => {
      if (state !== "PENDING") return [];
      n += 1;
      return n === 1 ? [stale()] : [];
    });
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
    expect(closeStaleMock).toHaveBeenCalledTimes(1);
    expect(denyMock).not.toHaveBeenCalled();
    expect(n).toBeGreaterThan(1);
    await vi.waitFor(() => expect(screen.queryByRole("button", { name: P.CLOSE })).toBeNull());
    expect(toastError).not.toHaveBeenCalled();
  });
});
