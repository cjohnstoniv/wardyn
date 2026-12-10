/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest } from "../../lib/types";
import { makeApproval } from "../../../test/factories";
import { OperatorProvider } from "./operator-context";
import { HOST_CALL_CARD } from "./copy/files-review";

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
import { APPROVALS } from "../../lib/approvals-copy";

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

  it("shows the idle hint when nothing is pending", async () => {
    render(<LiveApprovals runId="r1" />);
    expect(await screen.findByTestId("live-approvals-idle")).toBeInTheDocument();
  });

  it("#3030: a strip row reads the Approvals card's human title, with Approve before Deny", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "t", requested_scope: { host: "title.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const row = await screen.findByTestId("live-approval-row");
    expect(within(row).getByText("Reach title.example")).toBeInTheDocument();
    const approve = within(row).getByRole("button", { name: "Approve" });
    const deny = within(row).getByRole("button", { name: "Deny" });
    expect(approve.compareDocumentPosition(deny) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  // #2912: under 640px the title takes its own line, whole, and the verdict controls sit under it at the right. jsdom
  // applies no CSS, so this pins the classes; the e2e focus-dock-decision spec measures the result.
  it("#2912: the request row wraps below 640px — title on its own line, never truncated there", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "w", requested_scope: { host: "wrap.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const row = await screen.findByTestId("live-approval-row");
    expect(row).toHaveClass("flex-wrap");
    const title = within(row).getByText("Reach wrap.example");
    expect(title).toHaveClass("sm:truncate");
    expect(title).not.toHaveClass("truncate");
    expect(title.parentElement).toHaveClass("max-sm:basis-full");
    expect(within(row).getByRole("button", { name: "Approve" }).closest("div.max-sm\\:ml-auto")).not.toBeNull();
  });

  it("flags a wait_for_review request as HELD ('waiting') and only this run's approvals", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({ id: "held", requested_scope: { host: "held.example", mode: "wait_for_review" } }),
      pending({ id: "other", run_id: "other-run", requested_scope: { host: "other.example" } }),
    ]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getByText("Reach held.example")).toBeInTheDocument();
    expect(within(panel).queryByText("other.example")).not.toBeInTheDocument(); // filtered by runId
    expect(within(panel).getByText("waiting")).toBeInTheDocument(); // per-row held badge (exact)
    expect(within(panel).getByText(/Sandbox is waiting/i)).toBeInTheDocument(); // header
  });

  // The proxy's real hold times out at 30s
  // (defaultHoldTimeout) while the approval row stays PENDING for up to 24h —
  // isHeld must stop claiming a live hold once that window has passed.
  it("stops flagging a wait_for_review request as held once the proxy's 30s hold has elapsed", async () => {
    const stale = new Date(Date.now() - 31_000).toISOString();
    listApprovalsMock.mockResolvedValue([
      pending({ id: "stale", requested_scope: { host: "stale.example", mode: "wait_for_review" }, requested_at: stale }),
    ]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getByText("Reach stale.example")).toBeInTheDocument();
    expect(within(panel).queryByText("waiting")).not.toBeInTheDocument();
    expect(within(panel).queryByText(/Sandbox is waiting/i)).not.toBeInTheDocument();
  });

  // A poll failure must not render the same affirmative
  // "Watching for…" text a confirmed-empty poll gets.
  it("shows a poll-error state instead of the idle hint when listApprovals rejects with nothing pending", async () => {
    listApprovalsMock.mockRejectedValue(new Error("network error"));
    render(<LiveApprovals runId="r1" />);
    expect(await screen.findByTestId("live-approvals-poll-error")).toBeInTheDocument();
    expect(screen.queryByTestId("live-approvals-idle")).not.toBeInTheDocument();
  });

  // {host,secret_name} with no header/format classifies as git_pat under the
  // credentialKind heuristic (copy.ts) — a resident, agent-readable PAT whose
  // blast-radius card (TTL, "the agent's process can read this") is the whole
  // point of deciding it, so it stays off this strip and routes via the
  // Approvals screen's kind-aware card instead.
  it("a pending git_pat-shaped credential stays out of the strip (its blast-radius card lives on the Approvals screen)", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({ id: "cred", kind: "credential", requested_scope: { host: "api.example", secret_name: "x" } }),
    ]);
    render(<LiveApprovals runId="r1" />);
    expect(await screen.findByTestId("live-approvals-idle")).toBeInTheDocument();
    expect(screen.queryByTestId("live-approvals")).not.toBeInTheDocument();
  });

  // An api_key-shaped scope (carries `header`) is the opposite case: it is
  // raised from INSIDE the sandbox mid-run, over the broker's own route — the
  // same decision-visible-where-it-happens principle egress/tool_call rows
  // already get, so it renders on the strip, titled with the host like an
  // egress row.
  it("a pending api_key-shaped credential renders on the strip, titled with the host", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({
        id: "cred-key",
        kind: "credential",
        requested_scope: { host: "example.com", header: "X-Wardyn-Demo", secret_name: "wardyn-demo-key" },
      }),
    ]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getByText(/for example\.com$/)).toBeInTheDocument();
  });

  // The demo card sets carryCredentialKinds; no other mount does, so stripCarries alone decides there.
  describe("carryCredentialKinds", () => {
    const gitPat = () =>
      pending({
        id: "cred-pat",
        kind: "credential",
        requested_scope: { host: "example.com", secret_name: "wardyn-demo-key" },
      });

    it("(a) without the prop, a git_pat credential is not on the strip", async () => {
      // The egress row is the positive control: once it renders, the poll has answered, so the git_pat row's absence is
      // the filter's doing and not a first render before the poll.
      listApprovalsMock.mockResolvedValue([gitPat(), pending({ id: "egress-ctl", requested_scope: { host: "ctl.example" } })]);
      render(<LiveApprovals runId="r1" />);
      expect(await screen.findByText("Reach ctl.example")).toBeInTheDocument();
      expect(screen.getAllByTestId("live-approval-row")).toHaveLength(1);
      expect(screen.queryByText("Hand git a token for example.com")).not.toBeInTheDocument();
      expect(screen.queryByTestId("live-approval-banner-cred-pat")).not.toBeInTheDocument();
    });

    it("(b) with the prop, a git_pat credential is on the strip with its what and blast lines, and Approve is bare", async () => {
      listApprovalsMock.mockResolvedValue([gitPat()]);
      render(<LiveApprovals runId="r1" carryCredentialKinds={["git_pat"]} />);
      const row = await screen.findByTestId("live-approval-row");
      expect(within(row).getByText("Hand git a token for example.com")).toBeInTheDocument();
      const banner = within(row).getByTestId("live-approval-banner-cred-pat");
      expect(banner).toHaveTextContent("A stored git access token for example.com authenticates this clone");
      expect(banner).toHaveTextContent("it stays live until you revoke it on example.com");

      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(within(row).getByRole("button", { name: "Approve" }));
      // A literal 2-argument call: decide refuses an explicit decision_scope on a non-egress kind.
      expect(approveMock).toHaveBeenCalledWith("cred-pat", expect.any(String));
      expect(approveMock.mock.calls[0]).toHaveLength(2);
    });

    it("(c) an api_key credential is carried with or without the prop, and has no banner", async () => {
      listApprovalsMock.mockResolvedValue([
        pending({
          id: "cred-key",
          kind: "credential",
          requested_scope: { host: "example.com", header: "X-Wardyn-Demo", secret_name: "wardyn-demo-key" },
        }),
      ]);
      const { unmount } = render(<LiveApprovals runId="r1" />);
      expect(await screen.findByTestId("live-approval-row")).toBeInTheDocument();
      expect(screen.queryByTestId("live-approval-banner-cred-key")).not.toBeInTheDocument();
      unmount();
      render(<LiveApprovals runId="r1" carryCredentialKinds={["git_pat"]} />);
      expect(await screen.findByTestId("live-approval-row")).toBeInTheDocument();
      expect(screen.queryByTestId("live-approval-banner-cred-key")).not.toBeInTheDocument();
    });
  });

  // Deny's confirm copy must own up to what the click actually refuses: a
  // mint, not the host. The egress sentence ("blocks this host…") would be
  // FALSE here — denying withholds the credential; the allowlist is
  // unaffected. Same pin shape as the tool_call precedent above.
  it("denying an api_key-shaped credential shows the mint-refusal copy, not the egress host sentence", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({
        id: "cred-key",
        kind: "credential",
        requested_scope: { host: "example.com", header: "X-Wardyn-Demo", secret_name: "wardyn-demo-key" },
      }),
    ]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/refuses this credential mint/i)).toBeInTheDocument();
    expect(within(dialog).queryByText(/blocks this host/i)).not.toBeInTheDocument();
  });

  // The toolgate is tool_call's first producer: a `hold` run parks the agent on
  // every mutating tool call, and this strip is where that run is decided.
  describe("tool_call rows", () => {
    const LONG_CMD = "npm install ".repeat(12).trim();

    function toolRow(over: Partial<ApprovalRequest> = {}) {
      return pending({
        id: "t1",
        kind: "tool_call",
        requested_scope: { tool: "Bash", cmd: "rm -rf build" },
        ...over,
      });
    }

    it("titles a tool call as Run <cmd>, clipped for the strip with the full string on the title", async () => {
      listApprovalsMock.mockResolvedValue([toolRow({ requested_scope: { tool: "Bash", cmd: LONG_CMD } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const full = `Run ${LONG_CMD}`;
      const line = within(panel).getByTitle(full);
      expect(line.textContent).toBe(full.slice(0, 71) + "…");
      expect(line.textContent!.length).toBeLessThan(full.length);
    });

    // decide rule 4 (approvals.go): ANY explicit decision_scope on a non-egress
    // approval is a 400 — so a tool row must offer no scope to pick, and must
    // decide with the BODYLESS default (a literal 2-argument api call).
    it("renders NO scope caret and approves with a bodyless decision", async () => {
      listApprovalsMock.mockResolvedValue([toolRow()]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).queryAllByRole("button", { name: /more options/i })).toHaveLength(0);

      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(within(panel).getByRole("button", { name: /approve/i }));
      expect(approveMock).toHaveBeenCalledWith("t1", expect.any(String));
    });

    it("keeps the caret on an egress row in the same strip", async () => {
      listApprovalsMock.mockResolvedValue([toolRow(), pending({ id: "e1", requested_scope: { host: "unlisted.example" } })]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      // Two carets total: approve + deny, from the egress row alone.
      expect(within(panel).getAllByRole("button", { name: /more options/i })).toHaveLength(2);
    });

    it("denies through the confirm dialog, with tool copy — not the egress host sentence", async () => {
      listApprovalsMock.mockResolvedValue([toolRow()]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      const user = userEvent.setup({ pointerEventsCheck: 0 });

      await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
      expect(denyMock).not.toHaveBeenCalled();
      const dialog = await screen.findByRole("alertdialog");
      expect(within(dialog).getByText(/refuses this tool call/i)).toBeInTheDocument();
      expect(within(dialog).queryByText(/blocks this host/i)).not.toBeInTheDocument();

      await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));
      expect(denyMock).toHaveBeenCalledWith("t1", expect.any(String));
    });

    // The toolgate blocks the agent ON the PENDING row, so a tool-only strip is
    // a HELD strip (isHeld) and takes the held heading — never the egress one.
    it("never claims off-policy egress over a tool-only strip, and says the sandbox is waiting", async () => {
      listApprovalsMock.mockResolvedValue([toolRow()]);
      render(<LiveApprovals runId="r1" />);
      const panel = await screen.findByTestId("live-approvals");
      expect(within(panel).queryByText(/off-policy egress/i)).not.toBeInTheDocument();
      expect(within(panel).getByText(/Sandbox is waiting/i)).toBeInTheDocument();
      // …and the row flags the live hold, like a wait_for_review egress row.
      expect(within(panel).getByText("waiting")).toBeInTheDocument();
    });
  });

  it("approves inline via the API", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example", mode: "wait_for_review" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(panel).getByRole("button", { name: /approve/i }));
    expect(approveMock).toHaveBeenCalledWith("held", expect.any(String));
  });

  it("confirms an inline approve with the same toast the Approvals screen gives", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "held", requested_scope: { host: "held.example", mode: "wait_for_review" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(panel).getByRole("button", { name: /approve/i }));
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith(APPROVALS.TOAST_APPROVED));
  });

  // The FULL sentence, leading "Denying" included — a partial match on just
  // "for the rest of this run" would still pass if the trailing clause
  // silently regressed to a claim a different scope falsifies (see
  // copy.ts's denyDialogCopy: `once` re-raises, `always` outlives the run and
  // is undoable, so neither could honestly carry the OLD "no undo and no
  // re-raise" clause this replaced).
  const DENY_RUN_SCOPE_SENTENCE =
    /denying blocks this host for the rest of this run\. the agent won't be able to reach it, and you won't be asked again\./i;

  // A Deny click on the live strip must not go straight to
  // the API — a misclick must be recoverable via Cancel, not just fast.
  it("Deny opens a confirm dialog and does NOT call the API until confirmed", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "a1", requested_scope: { host: "risky.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
    expect(denyMock).not.toHaveBeenCalled();
    expect(await screen.findByText(DENY_RUN_SCOPE_SENTENCE)).toBeInTheDocument();

    // Cancel backs out with no API call and no lingering dialog.
    await user.click(screen.getByRole("button", { name: /cancel/i }));
    expect(denyMock).not.toHaveBeenCalled();
    expect(screen.queryByText(DENY_RUN_SCOPE_SENTENCE)).not.toBeInTheDocument();
  });

  // The strip empties under an open confirmation (the request was decided elsewhere): the dialog goes with it, and
  // must not come back for that vanished request when the next row arrives.
  it("a deny confirmation does not reopen for a vanished request when a later row arrives", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "a1", requested_scope: { host: "risky.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
    await screen.findByRole("alertdialog");

    listApprovalsMock.mockResolvedValue([]);
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument(), { timeout: 4000 });

    listApprovalsMock.mockResolvedValue([pending({ id: "b1", requested_scope: { host: "other.example" } })]);
    expect(await screen.findByText(/other\.example/, undefined, { timeout: 4000 })).toBeInTheDocument();
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  }, 15_000);

  it("confirming the Deny dialog calls the API exactly once", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "a1", requested_scope: { host: "risky.example" } })]);
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: /^deny$/i }));

    expect(denyMock).toHaveBeenCalledTimes(1);
    expect(denyMock).toHaveBeenCalledWith("a1", expect.any(String));
  });

  // The confirm button must be gated the instant it fires — a double-click
  // (or a second Enter) while the first deny is still in flight must not
  // fire it twice.
  it("disables the confirm button the instant it fires, so a second click can't re-deny", async () => {
    listApprovalsMock.mockResolvedValue([pending({ id: "a1", requested_scope: { host: "risky.example" } })]);
    let release: (v: unknown) => void = () => {};
    denyMock.mockImplementation(() => new Promise((r) => (release = r)));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    await user.click(within(panel).getByRole("button", { name: /^deny$/i }));
    const dialog = await screen.findByRole("alertdialog");
    const confirm = within(dialog).getByRole("button", { name: /^deny$/i });
    await user.click(confirm);
    expect(confirm).toBeDisabled();

    await user.click(confirm);
    expect(denyMock).toHaveBeenCalledTimes(1);
    release({});
  });
});

// M3 — the strip sits UNDER the terminal it belongs to, so it caps at two rows
// and offers the rest behind the board's own "Show all N". That cap is what
// makes the ordering load-bearing: an implicit "whatever the API returned"
// order was harmless while every row was visible, and hides the one decision
// parking the sandbox the moment it is not.
describe("LiveApprovals — precedence and the two-row overflow", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
    approveMock.mockReset().mockResolvedValue({});
    denyMock.mockReset().mockResolvedValue({});
  });

  /** n passive rows, then one held row LAST — the order the API might send. */
  function heldLast(passiveCount: number): ApprovalRequest[] {
    const rows = Array.from({ length: passiveCount }, (_, i) =>
      pending({ id: `p${i}`, requested_scope: { host: `passive${i}.example` } }),
    );
    return [
      ...rows,
      pending({
        id: "held",
        requested_at: new Date().toISOString(),
        requested_scope: { host: "held.example", mode: "wait_for_review" },
      }),
    ];
  }

  it("shows at most two rows and offers the rest — the strip never grows past the terminal", async () => {
    listApprovalsMock.mockResolvedValue(heldLast(3));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(2);
    expect(within(panel).getByTestId("live-approvals-show-all")).toHaveTextContent("Show all 4");
  });

  it("puts the HELD request first, even when the API sends it last — held outranks passive", async () => {
    listApprovalsMock.mockResolvedValue(heldLast(3));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const rows = within(panel).getAllByTestId("live-approval-row");
    expect(rows[0]).toHaveTextContent("Reach held.example");
    // The regression the cap creates: the one decision parking the sandbox
    // must never be the row behind "Show all".
    expect(within(panel).getByText("Reach held.example")).toBeInTheDocument();
  });

  it("Show all reveals every row, and folds back", async () => {
    listApprovalsMock.mockResolvedValue(heldLast(3));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");

    await userEvent.click(within(panel).getByTestId("live-approvals-show-all"));
    expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(4);
    expect(within(panel).getByTestId("live-approvals-show-all")).toHaveTextContent("Show fewer");

    await userEvent.click(within(panel).getByTestId("live-approvals-show-all"));
    expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(2);
  });

  it("offers no overflow control when everything already fits", async () => {
    listApprovalsMock.mockResolvedValue(heldLast(1));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getAllByTestId("live-approval-row")).toHaveLength(2);
    expect(within(panel).queryByTestId("live-approvals-show-all")).not.toBeInTheDocument();
  });

  it("disables the row the instant Approve fires, without flashing a spinner (CONSOLE-RULES §7)", async () => {
    listApprovalsMock.mockResolvedValue([pending()]);
    let release: (v: unknown) => void = () => {};
    approveMock.mockImplementation(() => new Promise((r) => (release = r)));
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    const approve = within(panel).getByRole("button", { name: /^Approve$/ });

    await userEvent.click(approve);
    // Disabled immediately; useDeferredBusy holds the spinner back, so a fast
    // response never flashes one.
    expect(approve).toBeDisabled();
    expect(panel.querySelector(".animate-spin")).toBeNull();
    release({});
  });
});

// The strip's PENDING read must carry ?run_id=. Filtering the fleet's
// list in the browser filters AFTER the server's requested_at DESC window
// (internal/api/approvals.go:56-61), so on a busy fleet this run's own holds
// never reach the strip that is supposed to be its primary decision surface.
describe("LiveApprovals — the PENDING read is scoped server-side", () => {
  beforeEach(() => {
    listApprovalsMock.mockReset().mockResolvedValue([]);
  });

  it("asks /approvals for THIS run, so a hold past the list window still lands on the strip", async () => {
    listApprovalsMock.mockImplementation((_state: unknown, runId: unknown) =>
      Promise.resolve(runId === "r1" ? [pending({ id: "scoped" })] : []),
    );
    render(<LiveApprovals runId="r1" />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getByText("Reach unlisted.example")).toBeInTheDocument();
    expect(listApprovalsMock).toHaveBeenCalledWith("PENDING", "r1");
  });

  // F2MULTI-4: the strip names the asking agent on a tool call of a run with two or more agents, never on
  // a run with one, and never on a plain egress row (it has no per-harness credential).
  it("names the asking agent after a tool call on a run with several agents, and never on one with one", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({ kind: "tool_call", requested_scope: { tool: "Bash", cmd: "npm ci", harness: "claude-code" } }),
    ]);
    const many = { created_by: "dana", state: "RUNNING" as const, agents: [{ agent: "claude-code" }, { agent: "codex-cli" }] };
    const { unmount } = render(<LiveApprovals runId="r1" run={many} />);
    const panel = await screen.findByTestId("live-approvals");
    expect(within(panel).getByText("Run npm ci")).toBeInTheDocument();
    expect(within(panel).getByText("· Asked by Claude Code")).toBeInTheDocument();
    unmount();
    render(<LiveApprovals runId="r1" run={{ ...many, agents: [{ agent: "claude-code" }] }} />);
    expect(await screen.findByText("Run npm ci")).toBeInTheDocument();
    expect(screen.queryByText(/Asked by/)).toBeNull();
  });

  it("does not name an agent on an egress row, even on a run with several agents", async () => {
    listApprovalsMock.mockResolvedValue([pending({ requested_scope: { host: "registry.npmjs.org", harness: "claude-code" } })]);
    const many = { created_by: "dana", state: "RUNNING" as const, agents: [{ agent: "claude-code" }, { agent: "codex-cli" }] };
    render(<LiveApprovals runId="r1" run={many} />);
    expect(await screen.findByText("Reach registry.npmjs.org")).toBeInTheDocument();
    expect(screen.queryByText(/Asked by/)).toBeNull();
  });

  it("a held host request renders the host call card, whole host and run-scope note, not the generic row", async () => {
    const host = "api.payments.example.com";
    const path = "/v1/" + "refunds/".repeat(9) + "xxxx"; // 80 chars: the generic row's 72-char title would clip the host away
    expect(path).toHaveLength(80);
    listApprovalsMock.mockResolvedValue([
      pending({
        id: "h1",
        kind: "tool_call",
        requested_scope: { host, method: "POST", path, call_sha256: "7ab4c1e09d3f".padEnd(64, "0") },
      }),
    ]);
    render(
      <OperatorProvider operator securityOperator principal="dana@acme.example">
        <LiveApprovals runId="r1" />
      </OperatorProvider>,
    );
    const card = await screen.findByTestId("host-call-card");
    expect(screen.queryByTestId("live-approval-row")).toBeNull();
    expect(within(card).getAllByRole("definition").map((d) => d.textContent)).toEqual([host, "POST", path]);
    expect(card).toHaveTextContent(HOST_CALL_CARD.WHAT("POST", path, host));
    expect(within(card).getByRole("button", { name: HOST_CALL_CARD.APPROVE })).toBeInTheDocument();
    expect(within(card).queryByRole("button", { name: /^Approve$/ })).toBeNull();
    await userEvent.click(within(card).getByRole("button", { name: HOST_CALL_CARD.APPROVE }));
    expect(approveMock).toHaveBeenCalledWith("h1", "approved live");
  });

  it("a held host request whose proxy accepts once is approved once by Just this request", async () => {
    listApprovalsMock.mockResolvedValue([
      pending({
        id: "h2",
        kind: "tool_call",
        requested_scope: { host: "api.example.com", method: "POST", path: "/admin", call_sha256: "ab".padEnd(64, "0"), accepts_once: true },
      }),
    ]);
    render(
      <OperatorProvider operator securityOperator principal="dana@acme.example">
        <LiveApprovals runId="r1" />
      </OperatorProvider>,
    );
    const card = await screen.findByTestId("host-call-card");
    await userEvent.click(within(card).getByRole("button", { name: HOST_CALL_CARD.APPROVE_ONCE }));
    expect(approveMock).toHaveBeenCalledWith("h2", "approved live", { scope: "once" });
  });
});
