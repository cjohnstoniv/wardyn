/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router-dom";
import type { ApprovalRequest, MeCapabilities } from "../../lib/types";
import { PUSH } from "../wardyn/copy/push";

// HIGH fix (error handling): approve/deny were unguarded awaits. A rejected
// deny() must NOT leave the dialog's confirm button spinning forever, must
// surface a toast.error, and must keep the dialog open (so the operator can
// retry or cancel). These tests pin that behavior.

// Mock sonner so we can assert toast.error fires without rendering a real toaster.
const toastError = vi.fn();
const toastSuccess = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastError(...a), success: (...a: unknown[]) => toastSuccess(...a) },
}));

// Hand-rolled api fake. listApprovals returns one pending request of
// mockPendingKind (default "credential"; tests override it to prove
// kind-aware decide gating), or none when mockPendingEmpty is set (the
// empty-state copy test); deny() rejects to simulate a 409 / network
// failure. `mock`-prefixed so vi.mock's hoisting can reference them.
let mockPendingKind: ApprovalRequest["kind"] = "credential";
let mockPendingEmpty = false;
let mockCancelledRow = false;
// The reason the cancelled archive row recorded (internal/api terminalCancelReason); absent reads as unknown.
let mockCancelReason: string | undefined;
let mockExpiredPushRow = false;
// every listApprovals call rejects while true — simulates a transient
// fetchAll() failure (Promise.all over the 5 states) without having to race
// individual calls within one Promise.all.
let mockFailAllLists = false;
// What those rejections carry; null is a plain network-style failure.
let mockListError: Error | null = null;
// freezes every listApprovals call until resolved, so a test can
// inspect the DOM DURING an in-flight refresh (decide()'s silent fetchAll()
// vs. the old load()'s loading-skeleton flash).
let mockListDeferred: Promise<void> | null = null;
const denyMock = vi.fn();
const approveMock = vi.fn();
// The held elevation requests are read with the lists; these tests are about the approvals, so the route answers as an older server does.
vi.mock("../../lib/api/governance-requests", () => ({ requests: { list: () => Promise.resolve(null) } }));
vi.mock("../../lib/api/approvals", () => {
  return {
    approvals: {
      listApprovals: async (state: string) => {
        if (mockListDeferred) await mockListDeferred;
        if (mockFailAllLists) return Promise.reject(mockListError ?? new Error("503"));
        if (state === "PENDING" && !mockPendingEmpty) {
          return Promise.resolve([
            {
              id: "apr_1",
              run_id: "run_1",
              kind: mockPendingKind,
              // A credential_reauth row carries the lane and the SUBJECT whose
              // sign-in resolves it — the wire fields reauthAudience grades the
              // viewer against (approvals-reauth.test.tsx owns the four cells;
              // this case is the owner's).
              requested_scope:
                mockPendingKind === "credential_reauth"
                  ? { mechanism: "bedrock_sso", credential_source: "per_user", owner: "you@corp" }
                  : mockPendingKind === "push_content"
                    ? {
                        repo: "github.com/acme/widgets",
                        branch: "refs/heads/feature/x",
                        acts_as: "github_token:11111111-1111-1111-1111-111111111111",
                        paths: ["a.txt", "b.txt"],
                        paths_total: 2,
                        commits: ["deadbeef".repeat(5)],
                        paths_digest: "a".repeat(64),
                        acts_as_kind: "github_app",
                        acts_as_label: "dana@acme.example",
                      }
                    : { host: "api.example.com" },
              state: "PENDING",
              requested_at: new Date().toISOString(),
            } satisfies ApprovalRequest,
          ]);
        }
        // the archived row a terminal run's cascade writes — decided_by
        // "system", reason run_killed. Off by default so no existing case sees
        // a second row in the Decided tab.
        if (state === "CANCELLED" && mockCancelledRow) {
          return Promise.resolve([
            {
              id: "apr_2",
              run_id: "run_1",
              kind: "egress_domain",
              requested_scope: { host: "api.example.com" },
              state: "CANCELLED",
              requested_at: new Date().toISOString(),
              decided_at: new Date().toISOString(),
              decided_by: "system",
              reason: mockCancelReason,
            } satisfies ApprovalRequest,
          ]);
        }
        // #181: a held push that timed out — the decided list's own
        // push_content/EXPIRED special case (PUSH.TIMEOUT_BODY).
        if (state === "EXPIRED" && mockExpiredPushRow) {
          return Promise.resolve([
            {
              id: "apr_3",
              run_id: "run_1",
              kind: "push_content",
              requested_scope: {
                repo: "github.com/acme/widgets",
                branch: "refs/heads/feature/x",
                acts_as: "github_token:11111111-1111-1111-1111-111111111111",
                paths: ["a.txt"],
                paths_total: 1,
                commits: ["deadbeef".repeat(5)],
                paths_digest: "a".repeat(64),
                acts_as_kind: "github_app",
                acts_as_label: "dana@acme.example",
              },
              state: "EXPIRED",
              requested_at: new Date().toISOString(),
            } satisfies ApprovalRequest,
          ]);
        }
        return Promise.resolve([]);
      },
      deny: (...a: unknown[]) => denyMock(...a),
      approve: (...a: unknown[]) => approveMock(...a),
    },
  };
});
// GET /me/capabilities backs the member why-denied surface below. Default: an
// empty, unenforced set — which is 0.5's behaviour, so every pre-existing test
// in this file is unaffected by it.
let mockCaps: MeCapabilities = {
  grants: [],
  enforcement: {},
  session_groups: [],
  groups_snapshot_stale: false,
  kinds_version: 1,
};
vi.mock("../../lib/api/permissions", () => ({
  permissions: { getMyCapabilities: () => Promise.resolve(mockCaps) },
}));

// RunContextRow (redesign) fetches the gated run to inline its context — and
// the card above reads its STATE off that same fetch, so the tests
// drive it from here.
let mockRunState = "RUNNING";
let mockRunWorkspaceIds: string[] | undefined;
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: () =>
      Promise.resolve({
        id: "run_1",
        agent: "claude-code",
        repo: "acme/widgets",
        task: "Fix flaky auth tests",
        confinement_class: "CC2",
        state: mockRunState,
        workspace_ids: mockRunWorkspaceIds,
      }),
  },
}));

import { ApprovalsScreen, deriveTitle } from "./approvals";
import { FILE_DOWNLOAD_CARD, HOST_CALL_CARD, KUBE_CALL_CARD } from "../wardyn/copy/files-review";
import { OperatorProvider } from "../wardyn/operator-context";
import { HttpError } from "../../lib/api/core";
import { STATES } from "../wardyn/states";
import { APPROVAL, SECURITY_ONLY_REASON } from "../wardyn/copy";

// Every describe below assumes a LIVE run unless it says otherwise;
// the decision pair is gated on the run's state, and there is no archived CANCELLED row.
beforeEach(() => {
  mockRunState = "RUNNING";
  mockRunWorkspaceIds = undefined;
  mockCancelledRow = false;
  mockCancelReason = undefined;
  mockExpiredPushRow = false;
  mockFailAllLists = false;
  mockListError = null;
  mockListDeferred = null;
});

describe("ApprovalsScreen ?tab=", () => {
  it("?tab=decided opens the Decided tab (the audit chip's target); the default stays Pending", async () => {
    render(
      <MemoryRouter initialEntries={["/approvals?tab=decided"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const decided = await screen.findByRole("tab", { name: /decided/i });
    expect(decided).toHaveAttribute("aria-selected", "true");
  });

  it("negative control: without ?tab= the Pending tab is selected", async () => {
    render(
      <MemoryRouter initialEntries={["/approvals"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const decided = await screen.findByRole("tab", { name: /decided/i });
    expect(decided).toHaveAttribute("aria-selected", "false");
  });

  // ?tab=decided is read at mount but was never written back
  // (setSearchParams never called) — the Decided view couldn't be
  // reloaded/shared/reached by Back. audit.tsx's run_id filter does this
  // correctly (setSearchParams on every change); mirror it here.
  function LocationProbe() {
    const location = useLocation();
    return <div data-testid="location-search">{location.search}</div>;
  }

  it("clicking the Decided tab writes ?tab=decided back into the URL", async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={["/approvals"]}>
        <LocationProbe />
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    await screen.findByRole("button", { name: /^approve$/i });
    // Radix's Tabs.Trigger activates off the full pointer-event sequence —
    // a bare fireEvent.click never fires onValueChange (run-detail.test.tsx
    // precedent uses userEvent for the same reason).
    await user.click(screen.getByRole("tab", { name: /decided/i }));
    await waitFor(() => expect(screen.getByTestId("location-search")).toHaveTextContent("tab=decided"));
  });

  it("switching back to Pending clears the tab param", async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={["/approvals?tab=decided"]}>
        <LocationProbe />
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    await screen.findByRole("tab", { name: /decided/i, selected: true });
    await user.click(screen.getByRole("tab", { name: /pending/i }));
    await waitFor(() => expect(screen.getByTestId("location-search")).toHaveTextContent(""));
  });
});

// without this, one transient failure on mount would leave
// status="error" forever while the 10s poll keeps silently filling
// pendingItems and the nav badge — the queue would look stuck on "Something
// went wrong" while the badge claims "1 pending". The tick heals status back
// to "ready", paused only while the FOREGROUND load is in flight (audit.tsx
// precedent) so a poll tick during the error state can still recover it.
describe("ApprovalsScreen — a poll tick heals a stuck error state", () => {
  beforeEach(() => {
    mockPendingKind = "credential";
  });

  it("mount fails, then a poll tick succeeds — the queue recovers from the error view", async () => {
    // Fake timers BEFORE render: usePoll's setInterval has to be the fake
    // one, or advancing time never reaches a tick (audit.test.tsx precedent).
    vi.useFakeTimers();
    try {
      mockFailAllLists = true;
      render(
        <MemoryRouter>
          <ApprovalsScreen />
        </MemoryRouter>,
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();

      mockFailAllLists = false;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });
      expect(screen.getByRole("button", { name: /^approve$/i })).toBeInTheDocument();
      expect(screen.queryByRole("button", { name: /retry/i })).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("neg: the loading skeleton still shows on first mount, not the error view", async () => {
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    // Before the initial fetch settles, neither the error view nor the queue
    // has rendered yet — the skeleton is up (this control would still pass
    // if `status` were initialised to "ready" without asserting the
    // skeleton is actually THERE, not just that the error view isn't).
    expect(screen.queryByRole("button", { name: /retry/i })).not.toBeInTheDocument();
    expect(document.querySelector(".animate-pulse")).not.toBeNull();
    await screen.findByRole("button", { name: /^approve$/i });
  });
});

describe("ApprovalsScreen — deciding refreshes silently, no skeleton flash", () => {
  beforeEach(() => {
    mockPendingKind = "credential";
  });

  it("decide() does not flip back to the loading skeleton mid-refresh", async () => {
    approveMock.mockResolvedValue(undefined);
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const approveBtn = await screen.findByRole("button", { name: /^approve$/i });
    fireEvent.click(approveBtn);
    // The trigger ("Approve") and the dialog's confirm button share the same
    // label — scope to the open dialog.
    const dialog = await screen.findByRole("dialog");
    // Freeze the refresh fetchAll() decide() kicks off, so the DOM mid-flight
    // is inspectable.
    let release: () => void = () => {};
    mockListDeferred = new Promise<void>((res) => {
      release = res;
    });
    fireEvent.click(within(dialog).getByRole("button", { name: /^approve$/i }));
    await waitFor(() => expect(approveMock).toHaveBeenCalled());
    // decide() itself has resolved; its silent refresh is frozen in flight.
    // load() would have flipped status to "loading" BEFORE even calling
    // fetchAll — the skeleton would already be showing. fetchAll() never
    // touches status on the way in, so it must not be.
    expect(document.querySelector(".animate-pulse")).toBeNull();
    release();
    await waitFor(() => expect(toastSuccess).toHaveBeenCalled());
    expect(document.querySelector(".animate-pulse")).toBeNull();
  });
});

// A terminal run's PENDING approvals.
//
// Killing a run must not strand its approvals: left PENDING, they would sit
// for up to 24h (WARDYN_APPROVAL_EXPIRY_AFTER) while the console keeps
// offering Approve and Deny on them. Both buttons would be dead — the
// sandbox is torn down, the identity revoked, the server refuses — and a
// dead control on a governance surface reads as "this is still yours to
// answer". 0.7.2 cancels them server-side (types.ApprovalCancelled) and the
// screen stops asking.
describe("ApprovalsScreen — the run has ended", () => {
  it("offers no decision on a KILLED run, and says what happened instead", async () => {
    mockRunState = "KILLED";
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );

    // The sentence arrives with the run fetch the context row already makes.
    expect(await screen.findByText(APPROVAL.CANCELLED_BODY)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^approve$/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /^deny$/i })).toBeNull();
  });

  // The negative control, and the reason the gate reads the RUN rather than
  // just the approval: a live run's queue is untouched.
  it("leaves the decision pair alone while the run is still going", async () => {
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByRole("button", { name: /^approve$/i })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^deny$/i })).toBeInTheDocument();
    expect(screen.queryByText(APPROVAL.CANCELLED_BODY)).toBeNull();
  });

  // The archived side. "Cancelled · by system · 3h ago" could mean anyone
  // withdrew it; the row has to say that NOTHING was decided — which is a
  // different fact from a denial, and the only one true here.
  it.each([
    ["Pending", "/approvals"],
    ["Decided", "/approvals?tab=decided"],
  ])("a failed %s read the server worded shows its sentence, not the default line", async (_tab, url) => {
    mockFailAllLists = true;
    mockListError = new HttpError(500, "Your sentence from the server.", "load_failed");
    render(
      <MemoryRouter initialEntries={[url]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it.each([
    ["run_lost", APPROVAL.CANCELLED_LOST, "ended"],
    ["run_ended", APPROVAL.CANCELLED_BODY, "lost contact"],
    ["run_killed", APPROVAL.CANCELLED_BODY, "lost contact"],
    [undefined, APPROVAL.CANCELLED_UNKNOWN, "ended"],
    ["something_new", APPROVAL.CANCELLED_UNKNOWN, "ended"],
  ])("a CANCELLED row recorded as %s says nothing was approved or denied, in its own words", async (reason, sentence, notSaid) => {
    mockCancelledRow = true;
    mockCancelReason = reason;
    render(
      <MemoryRouter initialEntries={["/approvals?tab=decided"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const line = await screen.findByText(sentence);
    expect(line).toHaveTextContent("Nothing was approved and nothing was denied.");
    expect(line.textContent).not.toContain(notSaid === "ended" ? "run ended" : notSaid);
    expect(screen.getByText("by system", { exact: false })).toBeInTheDocument();
  });

});

// Host-wide egress approvals.
//
// An egress_domain approval has always been HOST-WIDE — the proxy strips any
// port before keying the decision (approvalHostKey). Three surfaces relied on
// that quietly while "Reach api.example.com" read, to a human, like the one
// connection in front of them. 0.7.2 says it out loud; the port-scoped
// semantic is a 0.8 change at three places at once.
describe("ApprovalsScreen — an egress approval says it is host-wide", () => {
  it("states the host-wide scope on an egress_domain card", async () => {
    mockPendingKind = "egress_domain";
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByText(APPROVAL.HOST_WIDE_NOTE)).toBeInTheDocument();
  });

  // #2859: the note runs the card's width; no 72-character cap left "on it." alone on a line.
  it("lets the host-wide note use the card's width", async () => {
    mockPendingKind = "egress_domain";
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    expect((await screen.findByText(APPROVAL.HOST_WIDE_NOTE)).className).not.toMatch(/max-w-/);
  });

  it("says nothing of the sort on a credential card, where it would be false", async () => {
    mockPendingKind = "credential";
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    await screen.findByRole("button", { name: /^approve$/i });
    expect(screen.queryByText(APPROVAL.HOST_WIDE_NOTE)).toBeNull();
  });
});

// #638 — a run opened FROM /admin/approvals stays in the Admin view: the plain
// /runs/:id path is the User view's (the owner cockpit on a "url"-access
// install, a refusal for an admin-only token). Both run links on the screen —
// the pending card's "Open run" and the decided row's run reference — go through
// runPath; the User-view mount keeps /runs/:id.
describe("ApprovalsScreen — run links stay in the view they are opened from (#638)", () => {
  it("/admin/approvals: the pending card's Open run goes to /admin/runs/:id", async () => {
    render(
      <MemoryRouter initialEntries={["/admin/approvals"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const open = await screen.findByRole("link", { name: /open run/i });
    expect(open).toHaveAttribute("href", "/admin/runs/run_1");
  });

  it("/admin/approvals: the decided row's run link goes to /admin/runs/:id", async () => {
    mockCancelledRow = true;
    render(
      <MemoryRouter initialEntries={["/admin/approvals?tab=decided"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const link = await screen.findByRole("link", { name: "Run" });
    expect(link).toHaveAttribute("href", "/admin/runs/run_1");
  });

  it("negative control: /approvals keeps both links on /runs/:id", async () => {
    mockCancelledRow = true;
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={["/approvals"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const open = await screen.findByRole("link", { name: /open run/i });
    expect(open).toHaveAttribute("href", "/runs/run_1");
    await user.click(screen.getByRole("tab", { name: /decided/i }));
    const link = await screen.findByRole("link", { name: "Run" });
    expect(link).toHaveAttribute("href", "/runs/run_1");
  });
});

// #181 — the held-push card on the standalone /approvals queue.
describe("ApprovalsScreen — a held push (#181)", () => {
  beforeEach(() => {
    mockPendingKind = "push_content";
    denyMock.mockReset();
    approveMock.mockReset();
  });

  it("renders the push card (kind chip 'Push', repository, branch, acts-as-label) and Approve round-trips with no scope", async () => {
    render(
      <MemoryRouter>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    const card = await screen.findByTestId("push-content-card");
    expect(within(card).getByText(PUSH.CARD_TITLE)).toBeInTheDocument();
    expect(within(card).getByText("github.com/acme/widgets")).toBeInTheDocument();
    expect(within(card).getByText("dana@acme.example")).toBeInTheDocument();
    fireEvent.click(within(card).getByRole("button", { name: /^Approve$/ }));
    await waitFor(() => expect(approveMock).toHaveBeenCalledTimes(1));
    // No ReasonDialog, no decision_scope — a literal 2-argument call.
    expect(approveMock).toHaveBeenCalledWith("apr_1", "approved");
  });

  it("a member sees the full card but no Approve/Deny — admin-only, no ownership carve-out", async () => {
    render(
      <OperatorProvider operator={false} securityOperator={false}>
        <MemoryRouter>
          <ApprovalsScreen />
        </MemoryRouter>
      </OperatorProvider>,
    );
    const card = await screen.findByTestId("push-content-card");
    expect(within(card).queryByRole("button", { name: /^Approve$/ })).not.toBeInTheDocument();
    expect(within(card).queryByRole("button", { name: /^Deny$/ })).not.toBeInTheDocument();
    expect(within(card).getByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    // Still sees everything — "decides nothing" is not "sees nothing".
    expect(within(card).getByText("github.com/acme/widgets")).toBeInTheDocument();
  });

  it("a timed-out push in the Decided tab reads PUSH.TIMEOUT_BODY", async () => {
    mockExpiredPushRow = true;
    render(
      <MemoryRouter initialEntries={["/approvals?tab=decided"]}>
        <ApprovalsScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByText(PUSH.TIMEOUT_BODY)).toBeInTheDocument();
  });
});

describe("deriveTitle for the download and kubectl cards", () => {
  it("names a file_download by its file", () => {
    expect(deriveTitle("file_download", { name: "build-logs.tar.gz", bytes: 3, sha256: "ab", requested_by: "dana" })).toBe(
      FILE_DOWNLOAD_CARD.LIST_TITLE("build-logs.tar.gz"),
    );
    expect(FILE_DOWNLOAD_CARD.LIST_TITLE("build-logs.tar.gz")).toBe("Download build-logs.tar.gz");
  });

  it("names a kubectl write by its method and namespace, ahead of the MCP and plain tool_call arms", () => {
    const scope = { cluster: "k8s.example.com", namespace: "team-a", method: "PATCH", path: "/apis/apps/v1/namespaces/team-a/deployments/web", call_sha256: "ab".repeat(32) };
    expect(deriveTitle("tool_call", scope)).toBe(KUBE_CALL_CARD.LIST_TITLE("PATCH", "team-a"));
    expect(KUBE_CALL_CARD.LIST_TITLE("PATCH", "team-a")).toBe("kubectl PATCH in team-a");
    expect(deriveTitle("tool_call", { tool: "mcp__jira__delete_issue", mcp_server: "jira", call_sha256: "ab".repeat(32) })).toBe("Call mcp__jira__delete_issue on jira");
  });
});

describe("deriveTitle for the host call card", () => {
  it("names a held host request by method, path and host, ahead of the plain tool_call arm", () => {
    const scope = { host: "api.payments.example.com", method: "POST", path: "/v1/refunds", call_sha256: "ab".repeat(32), hold_seconds: 90 };
    expect(deriveTitle("tool_call", scope)).toBe("POST /v1/refunds on api.payments.example.com");
    expect(HOST_CALL_CARD.LIST_TITLE("POST", "/v1/refunds", "api.payments.example.com")).toBe("POST /v1/refunds on api.payments.example.com");
  });
  it("leaves an MCP call and a kubectl write to their own arms", () => {
    expect(deriveTitle("tool_call", { tool: "t", mcp_server: "jira", mcp_host: "jira.example.com", call_sha256: "ab".repeat(32) })).toBe("Call t on jira");
    expect(deriveTitle("tool_call", { host: "h", cluster: "k8s", namespace: "ns", method: "GET", path: "/", call_sha256: "ab".repeat(32) })).toBe("kubectl GET in ns");
  });
});
