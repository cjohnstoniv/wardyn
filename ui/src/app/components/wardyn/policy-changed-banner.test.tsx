/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Frames 2 to 4: the policy line, the banner on a row whose policy changed, and the 409 toast.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalKind, ApprovalRequest, MeCapabilities, RunDetail, SetupStatus } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { SCENARIO_HARNESSES } from "../../lib/new-run-fixtures/scenarios/harnesses";
import { HttpError } from "../../lib/api/core";
import { APPROVAL_HOST_EXACT as E, APPROVAL_MCP_CALL, APPROVAL_POLICY as P } from "./copy/approvals";
import { SECURITY_ONLY_REASON } from "./copy";
import { ModelAccessProvider } from "./model-access-context";
import { ApprovalCard, DecidedRow } from "../screens/approvals-cards";
import { isApprovalPolicyChanged, PolicyChangedBanner, PolicyGate, PolicyStampLine, policyStale } from "./policy-changed-banner";

const listApprovalsMock = vi.fn((..._a: unknown[]): Promise<ApprovalRequest[]> => Promise.resolve([]));
const approveMock = vi.fn((..._a: unknown[]): Promise<unknown> => Promise.resolve({}));
const toastError = vi.fn();
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: (...a: unknown[]) => approveMock(...a),
    deny: vi.fn(),
  },
}));
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: async () => ({ id: "r1", agent: "claude-code", repo: "acme/web-app", title: "Login test fix", state: "RUNNING", confinement_class: "CC1" }) satisfies Partial<RunDetail> },
}));
vi.mock("../../lib/api/permissions", () => ({
  permissions: {
    getMyCapabilities: () =>
      Promise.resolve({ grants: [], enforcement: {}, session_groups: [], groups_snapshot_stale: false, kinds_version: 1 } satisfies MeCapabilities),
  },
}));
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn(), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";
import { OperatorProvider } from "./operator-context";
import { ApprovalsScreen } from "../screens/approvals";

const DIGEST = "9f2c41ab07e3" + "c".repeat(52);
const MCP_DIGEST = "51d0a8c43f9e" + "b".repeat(52);
const row = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({ id: "a1", run_id: "r1", kind: "egress_domain", state: "PENDING", requested_at: "", requested_scope: { host: "registry.npmjs.org" }, ...over });

describe("the policy line", () => {
  it("names the run's generation and its 12-hex digest, with a button that copies the whole digest", () => {
    render(<PolicyStampLine item={row({ policy_generation: 3, policy_digest: DIGEST })} />);
    expect(screen.getByTestId("policy-stamp")).toHaveTextContent("Assigned policy generation 3 (sha256 9f2c41ab07e3…)");
    expect(screen.getByRole("button", { name: P.COPY_DIGEST })).toBeInTheDocument();
  });

  it("drops the digest part, and the button, when none was recorded", () => {
    render(<PolicyStampLine item={row({ policy_generation: 3 })} />);
    expect(screen.getByTestId("policy-stamp").textContent).toBe("Assigned policy generation 3");
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("frame 4: an MCP stamp names the server in mono, with the digest", () => {
    render(<PolicyStampLine item={row({ policy_mcp_server: "github", policy_digest: MCP_DIGEST })} />);
    const line = screen.getByTestId("policy-stamp");
    expect(line).toHaveTextContent("Raised under the policy of MCP server github (sha256 51d0a8c43f9e…)");
    expect(within(line).getByText("github").tagName).toBe("CODE");
  });

  it("a pending row with no stamp says its policy at request time is unknown; a decided one says nothing", () => {
    const { unmount } = render(<PolicyStampLine item={row()} />);
    expect(screen.getByTestId("policy-stamp")).toHaveTextContent("Policy at request time unknown");
    unmount();
    render(<PolicyStampLine item={row({ state: "CANCELLED" })} />);
    expect(screen.queryByTestId("policy-stamp")).toBeNull();
  });

  it.each<ApprovalKind>(["credential_reauth", "human_takeover", "file_download"])("an exempt %s row shows neither the line nor the banner", (kind) => {
    const item = row({ kind, policy_generation: 3, policy_digest: DIGEST, policy_changed: true });
    render(
      <>
        <PolicyStampLine item={item} />
        <PolicyChangedBanner item={item} />
      </>,
    );
    expect(screen.queryByTestId("policy-stamp")).toBeNull();
    expect(screen.queryByTestId("policy-changed-banner")).toBeNull();
    expect(policyStale(item)).toBe(false);
  });
});

describe("the banner and its gate", () => {
  it("frame 2: shows on a pending row whose policy changed, with the amended words", () => {
    render(<PolicyChangedBanner item={row({ policy_changed: true })} />);
    const banner = screen.getByRole("status");
    expect(banner).toHaveTextContent("Wardyn can't verify that this approval matches the current policy. You can no longer decide it.");
  });

  it("is stale only for a pending, non-exempt row marked changed (value table)", () => {
    const table: [Partial<ApprovalRequest>, boolean][] = [
      [{ policy_changed: true }, true],
      [{ policy_changed: false }, false],
      [{}, false],
      [{ policy_changed: true, state: "CANCELLED" }, false],
      [{ policy_changed: true, kind: "tool_call" }, true],
      [{ policy_changed: true, kind: "credential" }, true],
      [{ policy_changed: true, kind: "file_download" }, false],
    ];
    for (const [over, want] of table) expect(policyStale(row(over)), JSON.stringify(over)).toBe(want);
  });

  it("turns every button inside the gate off when stale, and leaves them live otherwise", () => {
    const { rerender } = render(
      <PolicyGate item={row({ policy_changed: true })}>
        <button type="button">Approve</button>
      </PolicyGate>,
    );
    expect(screen.getByRole("status")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    rerender(
      <PolicyGate item={row()}>
        <button type="button">Approve</button>
      </PolicyGate>,
    );
    expect(screen.queryByRole("status")).toBeNull();
    expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  });
});

const showCard = (it: ApprovalRequest) =>
  render(
    <MemoryRouter>
      <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
        <ApprovalCard item={it} caps={null} onAct={() => {}} onAdoDecide={async () => {}} onPushDecide={async () => {}} />
      </ModelAccessProvider>
    </MemoryRouter>,
  );

describe("the approval card", () => {
  it("frame 4: an MCP sandbox's egress hold wears its server's policy line", async () => {
    showCard(row({ requested_scope: { host: "api.github.com", mcp_sandbox: "github" }, policy_mcp_server: "github", policy_digest: MCP_DIGEST }));
    await screen.findByText("Login test fix");
    expect(screen.getByTestId("policy-stamp")).toHaveTextContent("Raised under the policy of MCP server github (sha256 51d0a8c43f9e…)");
    expect(screen.queryByTestId("policy-changed-banner")).toBeNull();
    expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  });

  it("frame 2/4: a stale row keeps its line, shows the banner, and Approve and Deny go off", async () => {
    showCard(row({ policy_generation: 3, policy_digest: DIGEST, policy_changed: true }));
    await screen.findByText("Login test fix");
    expect(screen.getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(screen.getByTestId("policy-stamp")).toHaveTextContent("Assigned policy generation 3");
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Deny" })).toBeDisabled();
  });

  it("frame 3: a row Wardyn closed for a changed policy reads its own sentence in History, under its line", () => {
    render(
      <MemoryRouter>
        <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
          <DecidedRow
            item={row({ state: "CANCELLED", decided_by: "system", reason: "policy_changed", policy_generation: 3, policy_digest: DIGEST })}
            showRun={false}
          />
        </ModelAccessProvider>
      </MemoryRouter>,
    );
    expect(screen.getByTestId("policy-stamp")).toHaveTextContent("Assigned policy generation 3 (sha256 9f2c41ab07e3…)");
    expect(screen.getByText(P.CLOSED)).toBeInTheDocument();
    expect(screen.getByText(P.CLOSED)).toHaveTextContent("Closed because Wardyn could not verify a current policy match. Nobody approved or denied this request.");
  });
});

describe("the 409 toast", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset();
    approveMock.mockReset();
    toastError.mockReset();
  });

  it("recognises the server's refusal by its reason alone", () => {
    expect(isApprovalPolicyChanged(new HttpError(409, "x", "approval_policy_changed"))).toBe(true);
    expect(isApprovalPolicyChanged(new HttpError(409, "x", "approval_already_decided"))).toBe(false);
    expect(isApprovalPolicyChanged(new Error("approval_policy_changed"))).toBe(false);
  });

  it("frame 3: a decide answered 409 approval_policy_changed toasts the amended words and reads the list again", async () => {
    const stale = row({ policy_generation: 3, policy_digest: DIGEST });
    listApprovalsMock.mockResolvedValue([stale]);
    approveMock.mockRejectedValue(new HttpError(409, "The run's policy changed.", "approval_policy_changed"));
    render(<LiveApprovals runId="r1" hasWorkspace />);
    const rowEl = await screen.findByTestId("live-approval-row");
    const reads = listApprovalsMock.mock.calls.length;
    await userEvent.click(within(rowEl).getByRole("button", { name: /^Approve/ }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastError).toHaveBeenCalledWith("Wardyn closed this request because it could not verify a current policy match. A later attempt needs a new approval.");
    await vi.waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(reads));
  });

  it("any other refusal keeps the generic toast", async () => {
    listApprovalsMock.mockResolvedValue([row()]);
    approveMock.mockRejectedValue(new HttpError(500, "boom", "internal"));
    render(<LiveApprovals runId="r1" hasWorkspace />);
    await userEvent.click(within(await screen.findByTestId("live-approval-row")).getByRole("button", { name: /^Approve/ }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastError.mock.calls[0][0]).not.toBe(P.TOAST_CHANGED);
  });

  it("frame 2: a stale strip row shows the banner, and Approve and Deny are off", async () => {
    listApprovalsMock.mockResolvedValue([row({ policy_generation: 3, policy_changed: true })]);
    render(<LiveApprovals runId="r1" hasWorkspace />);
    const rowEl = await screen.findByTestId("live-approval-row");
    expect(within(rowEl).getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(within(rowEl).getByRole("button", { name: /^Approve/ })).toBeDisabled();
    expect(within(rowEl).getByRole("button", { name: /^Deny/ })).toBeDisabled();
  });
});

describe("the 409 toast on the Approvals screen", () => {
  it("frame 3: an exact row's Approve answered 409 approval_policy_changed toasts the amended words and reads the lists again", async () => {
    listApprovalsMock.mockReset();
    approveMock.mockReset();
    toastError.mockReset();
    const hostRow = makeApproval({
      id: "apr_exact",
      run_id: "r1",
      kind: "tool_call",
      state: "PENDING",
      requested_at: new Date(Date.now() - 12_000).toISOString(),
      policy_generation: 3,
      policy_digest: DIGEST,
      requested_scope: {
        host: "api.example.com",
        method: "POST",
        path: "/v1/items",
        call_sha256: "a".repeat(64),
        hold_seconds: 90,
        exact: {
          scheme: "https", port: 8443, instance: "5be14c09a7d2" + "0".repeat(20), query_sha256: "3".repeat(64), query_bytes: 214, media_type: "application/json",
          content_type_sha256: "7".repeat(64), content_type_bytes: 31, content_encoding: "", body_sha256: "e".repeat(64), body_bytes: 1229,
        },
      },
    });
    listApprovalsMock.mockImplementation(async (state: unknown) => [hostRow].filter((r) => r.state === state));
    approveMock.mockRejectedValue(new HttpError(409, "The run's policy changed.", "approval_policy_changed"));
    render(
      <OperatorProvider operator={false} securityOperator principal="admin@acme.example">
        <MemoryRouter initialEntries={["/approvals"]}>
          <ModelAccessProvider status={null} onRefresh={() => {}}>
            <ApprovalsScreen />
          </ModelAccessProvider>
        </MemoryRouter>
      </OperatorProvider>,
    );
    const card = await screen.findByTestId("host-call-card");
    const reads = listApprovalsMock.mock.calls.length;
    await userEvent.click(within(card).getByRole("button", { name: "Approve this request once" }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(approveMock).toHaveBeenCalledWith("apr_exact", "approved", { scope: "once" });
    expect(toastError).toHaveBeenCalledWith(P.TOAST_CHANGED);
    await vi.waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(reads));
  });
});

// The exact wire row the server sends for a stale row: policy_changed true and decidable false, for any viewer.
const exactWire = (over: Partial<ApprovalRequest> = {}): ApprovalRequest =>
  makeApproval({
    id: "apr_exact",
    run_id: "r1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date(Date.now() - 12_000).toISOString(),
    policy_generation: 3,
    policy_digest: DIGEST,
    requested_scope: {
      host: "api.example.com",
      method: "POST",
      path: "/v1/items",
      call_sha256: "a".repeat(64),
      hold_seconds: 90,
      exact: {
        scheme: "https", port: 8443, instance: "5be14c09a7d2" + "0".repeat(20), query_sha256: "3".repeat(64), query_bytes: 214, media_type: "application/json",
        content_type_sha256: "7".repeat(64), content_type_bytes: 31, content_encoding: "", body_sha256: "e".repeat(64), body_bytes: 1229,
      },
    },
    ...over,
  });

describe("the live strip", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset();
    approveMock.mockReset();
    toastError.mockReset();
  });
  const mountLive = (rows: ApprovalRequest[], securityOperator: boolean) => {
    listApprovalsMock.mockResolvedValue(rows);
    return render(
      <OperatorProvider operator={securityOperator} securityOperator={securityOperator} principal="dana@acme.example">
        <LiveApprovals runId="r1" hasWorkspace />
      </OperatorProvider>,
    );
  };

  it("a generic row carries its run stamp, its MCP stamp, or the unknown fallback", async () => {
    mountLive(
      [
        row({ id: "g1", requested_scope: { host: "one.example.com" }, policy_generation: 3, policy_digest: DIGEST }),
        row({ id: "g2", requested_scope: { host: "two.example.com", mcp_sandbox: "github" }, policy_mcp_server: "github", policy_digest: MCP_DIGEST }),
        row({ id: "g3", requested_scope: { host: "three.example.com" } }),
      ],
      true,
    );
    await screen.findAllByTestId("live-approval-row");
    fireEvent.click(await screen.findByTestId("live-approvals-show-all"));
    const rows = await screen.findAllByTestId("live-approval-row");
    expect(rows).toHaveLength(3);
    const lines = rows.map((r) => within(r).getByTestId("policy-stamp").textContent);
    expect(lines).toEqual([
      "Assigned policy generation 3 (sha256 9f2c41ab07e3…)",
      "Raised under the policy of MCP server github (sha256 51d0a8c43f9e…)",
      "Policy at request time unknown",
    ]);
  });

  it("a stale generic row keeps its stamp beside the banner, and the strip does not call it admin-only", async () => {
    mountLive([row({ policy_generation: 3, policy_digest: DIGEST, policy_changed: true, decidable: false })], false);
    const rowEl = await screen.findByTestId("live-approval-row");
    expect(within(rowEl).getByTestId("policy-stamp")).toHaveTextContent("Assigned policy generation 3");
    expect(within(rowEl).getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(screen.queryByText(SECURITY_ONLY_REASON)).toBeNull();
  });

  it.each([
    ["an admin", true],
    ["an observer", false],
  ])("a stale exact row with decidable false (%s): inert controls, the exact notes, and no role statement", async (_who, securityOperator) => {
    mountLive([exactWire({ policy_changed: true, decidable: false })], securityOperator);
    const card = await screen.findByTestId("host-call-card");
    expect(within(card).getByTestId("policy-changed-banner")).toHaveTextContent(P.BANNER);
    expect(within(card).getByRole("button", { name: E.APPROVE })).toBeDisabled();
    expect(within(card).getByRole("button", { name: "Deny" })).toBeDisabled();
    expect(card).toHaveTextContent(E.DENY_NOTE);
    expect(card).not.toHaveTextContent(APPROVAL_MCP_CALL.CANNOT_DECIDE);
    expect(screen.queryByText(SECURITY_ONLY_REASON)).toBeNull();
  });

  it("a current exact row with decidable false still says who can decide it", async () => {
    mountLive([exactWire({ decidable: false })], false);
    const card = await screen.findByTestId("host-call-card");
    expect(card).toHaveTextContent(APPROVAL_MCP_CALL.CANNOT_DECIDE);
  });
});

describe("a policy-closed 409 on the Approvals screen holds the row until a read lands", () => {
  const later = <T,>() => {
    let resolve!: (v: T) => void;
    let reject!: (e: unknown) => void;
    const promise = new Promise<T>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    return { promise, resolve, reject };
  };
  const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });
  const mountScreen = () =>
    render(
      <OperatorProvider operator={false} securityOperator principal="admin@acme.example">
        <MemoryRouter initialEntries={["/approvals"]}>
          <ModelAccessProvider status={null} onRefresh={() => {}}>
            <ApprovalsScreen />
          </ModelAccessProvider>
        </MemoryRouter>
      </OperatorProvider>,
    );
  const noLiveButton = (name: string | RegExp) => {
    for (const b of screen.queryAllByRole("button", { name })) expect(b).toBeDisabled();
  };
  const closed = () => new HttpError(409, "The run's policy changed.", "approval_policy_changed");

  beforeEach(() => {
    listApprovalsMock.mockReset();
    approveMock.mockReset();
    toastError.mockReset();
  });

  it("a delayed read keeps the card, off, until it lands", async () => {
    const reads = [later<ApprovalRequest[]>()];
    let n = 0;
    listApprovalsMock.mockImplementation(async (state: unknown) => {
      if (state !== "PENDING") return [];
      n += 1;
      return n === 1 ? [exactWire()] : reads[0].promise;
    });
    approveMock.mockRejectedValue(closed());
    mountScreen();
    await userEvent.click(await screen.findByRole("button", { name: E.APPROVE }));
    await flush();
    expect(toastError).toHaveBeenCalledTimes(1);
    expect(toastError).toHaveBeenCalledWith(P.TOAST_CHANGED);
    expect(n).toBeGreaterThan(1);
    noLiveButton(E.APPROVE);
    noLiveButton("Deny");
    // A second click while the read is out sends nothing.
    for (const b of screen.queryAllByRole("button", { name: E.APPROVE })) await userEvent.click(b);
    expect(approveMock).toHaveBeenCalledTimes(1);
    await act(async () => reads[0].resolve([]));
    await flush();
    expect(screen.queryByTestId("host-call-card")).toBeNull();
  });

  it("a failed read keeps the original card, off, and sends no second decision", async () => {
    let n = 0;
    listApprovalsMock.mockImplementation(async (state: unknown) => {
      if (state !== "PENDING") return [];
      n += 1;
      if (n === 1) return [exactWire()];
      throw new Error("network");
    });
    approveMock.mockRejectedValue(closed());
    mountScreen();
    await userEvent.click(await screen.findByRole("button", { name: E.APPROVE }));
    await flush();
    await flush();
    expect(toastError).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("host-call-card")).toBeInTheDocument();
    noLiveButton(E.APPROVE);
    noLiveButton("Deny");
    for (const b of screen.queryAllByRole("button", { name: E.APPROVE })) await userEvent.click(b);
    expect(approveMock).toHaveBeenCalledTimes(1);
  });

  it("through the reason dialog: one toast, the dialog closes, and the card stays off over a delayed read", async () => {
    const hold = later<ApprovalRequest[]>();
    const egress = row({ id: "e1", requested_scope: { host: "registry.npmjs.org" } });
    let n = 0;
    listApprovalsMock.mockImplementation(async (state: unknown) => {
      if (state !== "PENDING") return [];
      n += 1;
      return n === 1 ? [egress] : hold.promise;
    });
    approveMock.mockRejectedValue(closed());
    mountScreen();
    fireEvent.click(await screen.findByRole("button", { name: /^approve$/i }));
    await flush();
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: /^approve$/i }));
    await flush();
    expect(approveMock).toHaveBeenCalledTimes(1);
    expect(toastError).toHaveBeenCalledTimes(1);
    expect(toastError).toHaveBeenCalledWith(P.TOAST_CHANGED);
    expect(screen.queryByRole("dialog")).toBeNull();
    noLiveButton(/^approve$/i);
    await act(async () => hold.resolve([]));
    await flush();
    expect(screen.queryByText("Reach registry.npmjs.org")).toBeNull();
  });
});
