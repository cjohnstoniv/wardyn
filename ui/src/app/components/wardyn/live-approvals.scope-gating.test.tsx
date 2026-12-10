/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, fireEvent, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";
import { OPERATOR_ONLY_REASON, SECURITY_ONLY_REASON } from "./copy";
import { aheadByHours } from "../../lib/test-clock";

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
const toastSuccess = vi.fn();
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: (...a: unknown[]) => toastSuccess(...a), info: vi.fn() } }));

import { LiveApprovals } from "./live-approvals";
import { HttpError } from "../../lib/api/core";
import { toDatetimeLocalValue } from "../../lib/datetime-local";
import { UNTIL_PAST } from "./copy/approvals";

function pending(over: Partial<ApprovalRequest> = {}): ApprovalRequest {
  return makeApproval({
    id: "a1",
    run_id: "r1",
    kind: "egress_domain",
    requested_scope: { host: "unlisted.example" },
    state: "PENDING",
    requested_at: "",
    ...over,
  });
}

describe("LiveApprovals", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
    toastSuccess.mockReset();
  });

  // Split button, caret side: bare click stays
  // "This run" (pinned above); the caret is the other three scopes.
  describe("scope caret", () => {
    it("offers all four scopes, Always disabled (and why) without a workspace", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      // Two carets render (approve + deny) — open the first (approve's).
      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);

      expect(await screen.findByText("Once")).toBeInTheDocument();
      expect(screen.getByText("This run")).toBeInTheDocument();
      expect(screen.getByText("Until…")).toBeInTheDocument();
      const always = screen.getByRole("button", { name: /^Always/ });
      expect(always).toBeDisabled(); // real disabled attribute, not aria-disabled
      expect(screen.getByText(/needs a workspace/i)).toBeInTheDocument();
    });

    // #481: pressing Enter on "Until…" swaps the popover's content but left
    // focus behind on the (now-unmounted) "Until…" button, so it fell to the
    // page body. "← Back" is the sub-view's first control — Enter should
    // land focus there.
    it("#481: choosing Until… moves focus to the sub-view's '← Back' control", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup();

      const caret = within(panel).getAllByRole("button", { name: /more options/i })[0];
      await user.click(caret);
      const until = await screen.findByText("Until…");
      until.closest("button")!.focus();
      await user.keyboard("{Enter}");

      expect(await screen.findByRole("button", { name: /back/i })).toHaveFocus();
    });

    it("picking Once from the approve caret decides immediately with scope once", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);
      await user.click(await screen.findByText("Once"));

      expect(approveMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
    });

    // These options were plain <button>s inside a Radix
    // DropdownMenuContent, whose own keydown handler swallows Tab and whose
    // roving-focus manager only ever registers DropdownMenuItems — never
    // these buttons. A keyboard-only operator could open the menu but never
    // move focus onto "Once". Driven with the keyboard alone: no user.click
    // ever lands on a scope option.
    it("the scope caret is reachable with the keyboard alone — Tab reaches Once, Enter decides", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup();

      const caret = within(panel).getAllByRole("button", { name: /more options/i })[0];
      caret.focus();
      await user.keyboard("{Enter}");

      const isOnceButton = () =>
        document.activeElement?.tagName === "BUTTON" && !!document.activeElement.textContent?.includes("Once");
      let reached = isOnceButton();
      for (let i = 0; i < 6 && !reached; i++) {
        await user.tab();
        reached = isOnceButton();
      }
      expect(reached).toBe(true);

      await user.keyboard("{Enter}");
      expect(approveMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
    });

    it("Always is enabled with hasWorkspace, and picking it decides with scope always", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" hasWorkspace />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);
      const always = await screen.findByRole("button", { name: /^Always/ });
      expect(always).not.toBeDisabled();
      await user.click(always);

      expect(approveMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "always", until: undefined });
    });

    it("picking a scope from the deny caret opens the confirm dialog with that scope's copy, not an immediate deny", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      // Second caret is the deny one.
      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[1]);
      await user.click(await screen.findByText("Deny once"));

      expect(denyMock).not.toHaveBeenCalled();
      expect(
        await screen.findByText(/denying blocks this one connection\. the agent can try again/i),
      ).toBeInTheDocument();

      const dialog = screen.getByRole("alertdialog");
      await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
      expect(denyMock).toHaveBeenCalledWith("held", expect.any(String), { scope: "once", until: undefined });
    });

    // The datetime-local's onChange must only set state, never call pick()
    // directly — committing on the FIRST complete value would decide on the
    // spot for Approve while the operator might still be scrubbing
    // hour/minute. The dialog variant (reason-dialog.tsx) follows the same
    // rule, behind the same kind of explicit confirm.
    it("the custom time input does not commit on change — only 'Use this time' does", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);
      await user.click(await screen.findByText("Until…"));

      // No time chosen yet: the confirm control is disabled, same shape as
      // ReasonDialog's Approve button while untilMissing.
      const confirm = screen.getByRole("button", { name: /use this time/i });
      expect(confirm).toBeDisabled();

      const input = screen.getByLabelText("Pick a time");
      // datetime-local wants "YYYY-MM-DDTHH:MM" — no seconds/millis, no "Z".
      const untilLocal = aheadByHours(24).slice(0, 16);
      fireEvent.change(input, { target: { value: untilLocal } });

      // Scrubbing to a complete value must not have decided anything yet.
      expect(approveMock).not.toHaveBeenCalled();
      expect(confirm).not.toBeDisabled();

      await user.click(confirm);
      expect(approveMock).toHaveBeenCalledWith("held", expect.any(String), {
        scope: "until",
        until: new Date(untilLocal).toISOString(),
      });
    });

  // The server refuses an expiry that is not after now (decision_expires_at in the past); the picker says so up front.
  it("a past time in the custom picker holds 'Use this time' back and says why", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);
    await user.click(await screen.findByText("Until…"));

    const input = screen.getByLabelText("Pick a time") as HTMLInputElement;
    expect(input.min).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/);
    const confirm = screen.getByRole("button", { name: /use this time/i });
    fireEvent.change(input, { target: { value: toDatetimeLocalValue(new Date(aheadByHours(-9600))) } });
    expect(confirm).toBeDisabled();
    expect(screen.getByRole("alert")).toHaveTextContent(UNTIL_PAST);

    fireEvent.change(input, { target: { value: toDatetimeLocalValue(new Date(aheadByHours(9600))) } });
    expect(confirm).not.toBeDisabled();
    expect(screen.queryByRole("alert")).toBeNull();
  });
  });

  // The inline gate must mirror server truth
  // (authorizeUserDecision, internal/api/approvals.go) — a member may decide
  // an egress_domain approval (this strip only ever shows rows on runs the
  // viewer owns), never credential/tool_call, regardless of role.
  describe("F-12 — member gating mirrors canDecideApproval, not a blanket operator check", () => {
    it("a member CAN Approve/Deny an egress_domain row, and sees its scope caret", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "e1", requested_scope: { host: "unlisted.example" } })]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByRole("button", { name: /^Approve$/ })).not.toBeDisabled();
      expect(within(panel).getByRole("button", { name: /^Deny$/ })).not.toBeDisabled();
      // The caret renders for a non-operator too, for the one kind a
      // member may actually decide.
      expect(within(panel).getAllByRole("button", { name: /more options/i })).toHaveLength(2);
      // No "admin only" hint: every row shown is one this member can decide.
      expect(screen.queryByText(/requires the admin role/i)).not.toBeInTheDocument();

      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(within(panel).getByRole("button", { name: /^Approve$/ }));
      expect(approveMock).toHaveBeenCalledWith("e1", expect.any(String));
    });

    // The list cannot say who holds the egress_host grant, so the first capability refusal is what closes the row.
    it("a capability_egress_host refusal turns that row's buttons off and names the admin", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "e1", requested_scope: { host: "unlisted.example" } })]);
      approveMock.mockRejectedValueOnce(new HttpError(403, "you are not granted egress host unlisted.example", "capability_egress_host"));
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(within(panel).getByRole("button", { name: /^Approve$/ }));

      await waitFor(() => expect(within(panel).getByRole("button", { name: /^Approve$/ })).toBeDisabled());
      expect(within(panel).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    });

    // #2604: the list carries the server's verdict (egress_host grant applied), so no click is needed to learn it.
    it("decidable=false turns the buttons off before any click and shows the admin-only hint; decidable=true leaves them on", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "e-no", requested_scope: { host: "unlisted.example" }, decidable: false }),
        pending({ id: "e-yes", requested_scope: { host: "listed.example" }, decidable: true }),
      ]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      const approve = within(panel).getAllByRole("button", { name: /^Approve$/ });
      const deny = within(panel).getAllByRole("button", { name: /^Deny$/ });
      expect(approve).toHaveLength(2);
      const off = approve.findIndex((b) => (b as HTMLButtonElement).disabled);
      expect(off).toBeGreaterThanOrEqual(0);
      expect(approve.filter((b) => !(b as HTMLButtonElement).disabled)).toHaveLength(1);
      expect(deny[off]).toBeDisabled();
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
      expect(approveMock).not.toHaveBeenCalled();
    });

    // A host the run owner's own walls deny can be denied but never approved.
    it("walls_block turns Approve off and leaves Deny on", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "w1", requested_scope: { host: "paste.example.net" }, decidable: true, walls_block: true })]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByRole("button", { name: /^Approve$/ })).toBeDisabled();
      expect(within(panel).getByRole("button", { name: /^Deny$/ })).not.toBeDisabled();
    });

    // Approve and Deny are the left half of a split button only when the scope caret is drawn beside them.
    it.each([
      ["a tool_call row has no caret, so both buttons keep their full outline", { id: "t1", kind: "tool_call", requested_scope: {}, decidable: true }, false, false],
      ["an egress row the walls block has a Deny caret only, so Approve stays whole", { id: "w1", requested_scope: { host: "paste.example.net" }, decidable: true, walls_block: true }, false, true],
      ["an egress row with both carets squares both buttons on the right", { id: "e1", requested_scope: { host: "ok.example.net" }, decidable: true }, true, true],
    ] as const)("%s", async (_name, row, approveSplit, denySplit) => {
      listApprovalsMock.mockResolvedValue([pending(row as never)]);
      render(
        <OperatorProvider operator securityOperator>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      for (const [name, split] of [["Approve", approveSplit], ["Deny", denySplit]] as const) {
        const cls = within(panel).getByRole("button", { name: new RegExp(`^${name}$`) }).className;
        expect(cls.includes("rounded-r-none"), `${name} rounded-r-none`).toBe(split);
        expect(cls.includes("border-r-0"), `${name} border-r-0`).toBe(split);
      }
    });

    it("decidable=true enables a row role+kind alone would have closed", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "t1", kind: "tool_call", requested_scope: {}, decidable: true })]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByRole("button", { name: /^Approve$/ })).not.toBeDisabled();
    });

    it("a member CANNOT Approve/Deny an api_key credential row — stays admin-only", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({
          id: "cred-key",
          kind: "credential",
          requested_scope: { host: "example.com", header: "X-Wardyn-Demo", secret_name: "wardyn-demo-key" },
        }),
      ]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByRole("button", { name: /^Approve$/ })).toBeDisabled();
      expect(within(panel).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
      // A non-egress kind never renders the caret regardless of role (decide
      // rule 4 400s any explicit scope on it) — unaffected by this fix.
      expect(within(panel).queryAllByRole("button", { name: /more options/i })).toHaveLength(0);
      // !securityOperator PASSES a security_admin, so the panel hint
      // must read SECURITY_ONLY_REASON, not the plain admin-only string.
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    });

    it("a member CANNOT Approve/Deny a tool_call row — stays admin-only", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "t1", kind: "tool_call", requested_scope: { tool: "Bash", cmd: "rm -rf build" } }),
      ]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).getByRole("button", { name: /^Approve$/ })).toBeDisabled();
      expect(within(panel).getByRole("button", { name: /^Deny$/ })).toBeDisabled();
    });

    it("a mixed strip shows the admin-only hint (a tool_call row is undecidable) even though the egress row IS decidable", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "e1", requested_scope: { host: "unlisted.example" } }),
        pending({ id: "t1", kind: "tool_call", requested_scope: { tool: "Bash", cmd: "ls" } }),
      ]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      // !securityOperator PASSES a security_admin, so the mixed-strip
      // hint must read SECURITY_ONLY_REASON, not the plain admin-only string.
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
      const rows = within(panel).getAllByTestId("live-approval-row");
      const egressRow = rows.find((r) => r.textContent?.includes("unlisted.example"))!;
      expect(within(egressRow).getByRole("button", { name: /^Approve$/ })).not.toBeDisabled();
    });

    it("an operator is unaffected — every kind stays fully decidable", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "e1", requested_scope: { host: "unlisted.example" } }),
        pending({ id: "t1", kind: "tool_call", requested_scope: { tool: "Bash", cmd: "ls" } }),
      ]);
      render(<LiveApprovals runId="r1" />); // useOperator()'s unwrapped default is TRUE
      const panel = await screen.findByTestId("live-approvals");
      for (const btn of within(panel).getAllByRole("button", { name: /^Approve$/ })) {
        expect(btn).not.toBeDisabled();
      }
      expect(screen.queryByText(/requires the admin role/i)).not.toBeInTheDocument();
    });
  });

  // Both admin-only reasons on this
  // strip are gated on !securityOperator, a predicate a security_admin PASSES —
  // so a refused member must read SECURITY_ONLY_REASON, never the plainer
  // OPERATOR_ONLY_REASON that would send a security_admin looking for a role
  // they already hold.
  describe("securityOperator gates read SECURITY_ONLY_REASON, not OPERATOR_ONLY_REASON", () => {
    it("panel hint (undecidable row for a member): SECURITY_ONLY_REASON, not OPERATOR_ONLY_REASON", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "t1", kind: "tool_call", requested_scope: { tool: "Bash", cmd: "ls" } }),
      ]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" />
        </OperatorProvider>,
      );
      await screen.findByTestId("live-approvals");
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
      expect(screen.queryByText(OPERATOR_ONLY_REASON)).not.toBeInTheDocument();
    });

    it("ScopeMenu's Always reason (member, hasWorkspace): SECURITY_ONLY_REASON, not OPERATOR_ONLY_REASON", async () => {
      listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example" } })]);
      render(
        <OperatorProvider operator={false} securityOperator={false}>
          <LiveApprovals runId="r1" hasWorkspace />
        </OperatorProvider>,
      );
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(within(panel).getAllByRole("button", { name: /more options/i })[0]);
      const always = await screen.findByRole("button", { name: /^Always/ });
      expect(always).toBeDisabled(); // hasWorkspace is true, so only !securityOperator disables it
      expect(screen.getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
      expect(screen.queryByText(OPERATOR_ONLY_REASON)).not.toBeInTheDocument();
    });
  });

  // A pending row whose host is the agent CLI's known telemetry endpoint
  // gets an identification tag; an ordinary off-policy host does not.
  describe("known-telemetry tag", () => {
    it("tags a row matching the known telemetry host, and only that row", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({ id: "telemetry", requested_scope: { host: "http-intake.logs.us5.datadoghq.com" } }),
        pending({ id: "other", requested_scope: { host: "api.internal.acme.com" } }),
      ]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const rows = within(panel).getAllByTestId("live-approval-row");
      expect(within(rows[0]).getByText("Agent telemetry")).toBeInTheDocument();
      expect(within(rows[1]).queryByText("Agent telemetry")).not.toBeInTheDocument();
    });
  });
});
