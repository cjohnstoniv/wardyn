/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The strip's own cards (Azure DevOps, git push, host call) follow the same rule as its egress rows: controls off for a
// row the list says the viewer may not decide or a refusal this strip has seen, a refusal kept until a later read says
// the viewer may decide, and a second send dropped while one is out.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ApprovalRequest } from "../../lib/types";
import { OperatorProvider } from "./operator-context";
import { SECURITY_ONLY_REASON } from "./copy";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";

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
import { makeApproval } from "../../../test/factories";

const base = { run_id: "r1", state: "PENDING" as const, requested_at: new Date().toISOString() };
const adoRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "ado-1",
    kind: "tool_call",
    grant_id: "grant_1",
    requested_scope: { lane: "azure_devops", provider_id: "row_1", org: "acme", grant_id: "grant_1", capability: "code_write", repo: "api", ref_class: "", tool: "Azure DevOps", cmd: "Push" },
    ...over,
  });
const pushRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "push-1",
    kind: "push_content",
    requested_scope: { repo: "github.com/acme/widgets", branch: "refs/heads/x", acts_as: "github_token:1", paths: ["a.txt"], paths_total: 1, commits: ["d".repeat(40)], paths_digest: "a".repeat(64), acts_as_kind: "github_app", acts_as_label: "dana@acme.example" },
    ...over,
  });
const hostRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "host-1",
    kind: "tool_call",
    requested_scope: { host: "api.payments.example.com", method: "POST", path: "/v1/refunds", call_sha256: "7ab4c1e09d3f".padEnd(64, "0"), hold_seconds: 90 },
    held: true,
    ...over,
  });

const mcpRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({
    ...base,
    id: "mcp-1",
    kind: "tool_call",
    requested_scope: { tool: "mcp__docs__search", mcp_server: "docs", mcp_tool: "search", call_sha256: "9bd2c1e09d3f".padEnd(64, "0"), hold_seconds: 90 },
    call_text: { arguments: "{}" },
    ...over,
  });
const egressRow = (over: Partial<ApprovalRequest> = {}) =>
  makeApproval({ ...base, id: "eg-1", kind: "egress_domain", requested_scope: { host: "other.example" }, decidable: false, ...over });
const notDecider = () => new HttpError(403, "only the run's owner or an admin of this unit decides this", "not_a_decider");
const CARDS = [
  ["Azure DevOps", "ado-capability-card", adoRow],
  ["git push", "push-content-card", pushRow],
] as const;

function mount(securityOperator = true) {
  return render(
    <OperatorProvider operator={securityOperator} securityOperator={securityOperator} principal="dana@acme.example">
      <LiveApprovals runId="r1" run={{ created_by: "dana@acme.example", state: "RUNNING" }} />
    </OperatorProvider>,
  );
}
const btn = (card: HTMLElement, name: RegExp) => within(card).getByRole("button", { name });
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

describe("LiveApprovals cards follow who may decide and what is in flight", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
  });

  for (const [name, testid, make] of CARDS) {
    describe(name, () => {
      it("both buttons are off for a row the list says the viewer may not decide", async () => {
        listApprovalsMock.mockResolvedValue([make({ decidable: false })]);
        mount();
        const card = await screen.findByTestId(testid);
        expect(btn(card, /^Approve$/)).toBeDisabled();
        expect(btn(card, /^Deny$/)).toBeDisabled();
      });

      it("a deciders refusal turns both buttons off and they stay off on a read that does not say decidable", async () => {
        listApprovalsMock.mockResolvedValue([make()]);
        approveMock.mockRejectedValueOnce(notDecider());
        mount();
        const card = await screen.findByTestId(testid);
        fireEvent.click(btn(card, /^Approve$/));
        await waitFor(() => expect(btn(card, /^Approve$/)).toBeDisabled());
        expect(btn(card, /^Deny$/)).toBeDisabled();
        const reads = listApprovalsMock.mock.calls.length;
        await waitFor(() => expect(listApprovalsMock.mock.calls.length).toBeGreaterThan(reads + 1), { timeout: 8000 });
        expect(btn(card, /^Approve$/)).toBeDisabled();
        expect(btn(card, /^Deny$/)).toBeDisabled();
      }, 20000);

      it("a later read that says decidable turns them back on", async () => {
        listApprovalsMock.mockResolvedValue([make()]);
        approveMock.mockRejectedValueOnce(notDecider());
        mount();
        const card = await screen.findByTestId(testid);
        fireEvent.click(btn(card, /^Approve$/));
        await waitFor(() => expect(btn(card, /^Approve$/)).toBeDisabled());
        listApprovalsMock.mockResolvedValue([make({ decidable: true })]);
        await waitFor(() => expect(btn(card, /^Approve$/)).toBeEnabled(), { timeout: 8000 });
        expect(btn(card, /^Deny$/)).toBeEnabled();
      }, 20000);

      it("a second click in the same turn sends nothing more", async () => {
        listApprovalsMock.mockResolvedValue([make()]);
        mount();
        const card = await screen.findByTestId(testid);
        const approve = btn(card, /^Approve$/);
        await act(async () => {
          fireEvent.click(approve);
          fireEvent.click(approve);
          await sleep(0);
        });
        expect(approveMock).toHaveBeenCalledTimes(1);
      });
    });
  }

  describe("host call", () => {
    it("a deciders refusal takes the decision buttons away, and a second click in the same turn sends one", async () => {
      listApprovalsMock.mockResolvedValue([hostRow()]);
      approveMock.mockRejectedValueOnce(notDecider());
      mount(false);
      const card = await screen.findByTestId("host-call-card");
      const approve = within(card).getAllByRole("button").find((b) => /approve/i.test(b.textContent ?? ""))!;
      await act(async () => {
        fireEvent.click(approve);
        fireEvent.click(approve);
        await sleep(0);
      });
      expect(approveMock).toHaveBeenCalledTimes(1);
      await waitFor(() => expect(within(card).queryAllByRole("button")).toHaveLength(0));
    }, 20000);
  });

  describe("who may decide, and what is shown", () => {
    it("a push card is decidable for a viewer without the role when the server says so", async () => {
      listApprovalsMock.mockResolvedValue([pushRow({ decidable: true })]);
      mount(false);
      const card = await screen.findByTestId("push-content-card");
      expect(btn(card, /^Approve$/)).toBeEnabled();
      expect(btn(card, /^Deny$/)).toBeEnabled();
    });

    it("a push card from a server that says nothing still follows the role, and a refusal still turns it off", async () => {
      listApprovalsMock.mockResolvedValue([pushRow()]);
      mount(false);
      const card = await screen.findByTestId("push-content-card");
      expect(within(card).queryByRole("button", { name: /^Approve$/ })).toBeNull();
      expect(within(card).getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    });

    it("a refusal naming the deciders rule says so, not that the admin role is missing", async () => {
      listApprovalsMock.mockResolvedValue([pushRow({ decidable: true })]);
      approveMock.mockRejectedValueOnce(notDecider());
      mount(false);
      const card = await screen.findByTestId("push-content-card");
      fireEvent.click(btn(card, /^Approve$/));
      const panel = screen.getByTestId("live-approvals");
      await waitFor(() => expect(within(panel).getByText(DECIDERS_INBOX.NOT_ONE_OF_DECIDERS)).toBeInTheDocument());
      expect(within(panel).queryByText(SECURITY_ONLY_REASON)).toBeNull();
      expect(btn(card, /^Approve$/)).toBeDisabled();
    });

    it("a row the role keeps out still says the role is missing", async () => {
      listApprovalsMock.mockResolvedValue([{ ...adoRow(), id: "tool-1", grant_id: undefined, requested_scope: { tool: "shell", cmd: "ls" }, decidable: false } as ApprovalRequest]);
      mount(false);
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
      expect(within(panel).queryByText(DECIDERS_INBOX.NOT_ONE_OF_DECIDERS)).toBeNull();
    });
  });

  describe("a mixed strip: one row the role keeps out, one the deciders rule refused", () => {
    it.each([
      ["host call", "host-call-card", hostRow],
      ["MCP call", "mcp-call-card", mcpRow],
    ] as const)("the %s card names the rule on its own row, and the role line stays for the other", async (_n, testid, make) => {
      listApprovalsMock.mockResolvedValue([make({ decidable: true }), egressRow()]);
      approveMock.mockRejectedValueOnce(notDecider());
      mount(false);
      const card = await screen.findByTestId(testid);
      const approve = within(card).getAllByRole("button").find((b) => /approve/i.test(b.textContent ?? ""))!;
      fireEvent.click(approve);
      await waitFor(() => expect(within(card).getByText(DECIDERS_INBOX.NOT_ONE_OF_DECIDERS)).toBeInTheDocument());
      expect(within(card).queryByText(/Only the run's owner or an admin can decide this/)).toBeNull();
      expect(within(screen.getByTestId("live-approvals")).getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    });

    it("a host call card the role keeps out (no refusal) still says the role", async () => {
      listApprovalsMock.mockResolvedValue([hostRow({ decidable: false })]);
      mount(false);
      const card = await screen.findByTestId("host-call-card");
      expect(within(card).getByText(/Only the run's owner or an admin can decide this/)).toBeInTheDocument();
      expect(within(card).queryByText(DECIDERS_INBOX.NOT_ONE_OF_DECIDERS)).toBeNull();
    });
  });

  describe("two cards deciding at once", () => {
    it("each card stays busy until its own decision is back", async () => {
      listApprovalsMock.mockResolvedValue([pushRow({ id: "push-1" }), pushRow({ id: "push-2" })]);
      const settle = new Map<string, () => void>();
      approveMock.mockImplementation((id: unknown) => new Promise((res) => settle.set(String(id), () => res({}))));
      mount();
      await waitFor(() => expect(screen.getAllByTestId("push-content-card")).toHaveLength(2));
      const [one, two] = screen.getAllByTestId("push-content-card");
      await act(async () => {
        fireEvent.click(btn(one, /^Approve$/));
        await sleep(0);
        fireEvent.click(btn(two, /^Approve$/));
        await sleep(0);
      });
      expect(approveMock).toHaveBeenCalledTimes(2);
      for (const card of [one, two]) {
        expect(btn(card, /^Approve$/)).toBeDisabled();
        expect(btn(card, /^Deny$/)).toBeDisabled();
      }
      await act(async () => {
        settle.get("push-1")?.();
        await sleep(0);
      });
      expect(btn(two, /^Approve$/)).toBeDisabled();
    });
  });

  describe("a row whose policy changed after the card was drawn", () => {
    // A click inside a disabled fieldset never reaches the handler, so the test holds the handler from before the change
    // and calls it after: the send check itself must refuse.
    it("sends nothing from a handler held across the change", async () => {
      listApprovalsMock.mockResolvedValue([pushRow()]);
      mount();
      const card = await screen.findByTestId("push-content-card");
      const approve = btn(card, /^Approve$/);
      const propsKey = Object.keys(approve).find((k) => k.startsWith("__reactProps")) as string;
      const held = (approve as unknown as Record<string, { onClick: () => void }>)[propsKey].onClick;
      // Only the policy flag changes, so the stale check is the one thing that can refuse the send.
      listApprovalsMock.mockResolvedValue([pushRow({ policy_changed: true })]);
      await waitFor(() => expect(btn(card, /^Approve$/)).toBeDisabled(), { timeout: 8000 });
      await act(async () => {
        held();
        await sleep(0);
      });
      expect(approveMock).not.toHaveBeenCalled();
    }, 20000);
  });
});
