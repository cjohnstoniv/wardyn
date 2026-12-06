/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// SummaryHeader's "Interactive — attachable" chip must claim
// attachability under the SAME predicate AttachTerminal itself gates on
// (attach-terminal.tsx: `if (!operator) { ...requires the admin role }`)
// — otherwise a member sees the chip promise attachability and then gets a
// red "requires the admin role" error the instant they open the terminal
// below it (OverviewTab renders <AttachTerminal> whenever `attachable`).
import type { ReactElement } from "react";
import { describe, it, expect, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { SupportHelperContext } from "../wardyn/support-helper-context";
import { waitingReauth } from "../wardyn/model-access-copy";
import { waitingAdoConsent } from "../../lib/reauth-waiting-copy";
import type { AgentRun, RunDetail, RunState } from "../../lib/types";
import { TERMINAL_RUN_STATES } from "../../lib/types";
import { RUN } from "../wardyn/copy";
import { aheadByHours } from "../../lib/test-clock";
import { RUN_HEADER } from "../wardyn/copy/run-header";
import { RUN_FACTS } from "../wardyn/copy/door";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { MODEL_PROVIDERS, providerStatus } from "../../lib/test-fixtures";
import type { SetupStatus } from "../../lib/types";
import { AUTONOMY_META } from "../wardyn/autonomy-meta";
import { PENDING_NO_DETAIL, STARTING_CONTAINER_CREATING, STARTING_UNSCHEDULABLE } from "./run-status-detail";
import { setField } from "../../../test/set-field";
import { END_RUN } from "../wardyn/copy/run-lifetime";
import { shortTime } from "../../lib/format";

// SummaryHeader now renders a "Runs" breadcrumb <Link> (react-router-dom),
// which throws outside a Router context — wrap every render the same way
// run-detail-ssh.test.tsx does for its own router-dependent screen.
function renderHeader(ui: ReactElement) {
  return render(<MemoryRouter>{ui}</MemoryRouter>);
}

const runningInteractive: AgentRun = {
  id: "run-1",
  created_at: "now",
  updated_at: "now",
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  interactive: true,
};

describe("SummaryHeader — a paused run (UXR-24)", () => {
  it("reads Paused in the state pill, in a neutral tone, whenever paused_at is set", () => {
    renderHeader(
      <OperatorProvider operator={true} principal="me">
        <SummaryHeader run={{ ...runningInteractive, paused_at: aheadByHours(-1), paused_reason: "idle" }} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    const pill = screen.getByText("Paused").closest("span[class*='rounded']") as HTMLElement;
    expect(pill.className).not.toMatch(/info|success|warning|danger/);
    expect(screen.queryByText("Running")).toBeNull();
  });
});

describe("SummaryHeader — a lost run is not Paused", () => {
  it.each(["reboot", "outage", "gone"] as const)("%s with paused_at set does not read Paused", (lost_reason) => {
    renderHeader(
      <OperatorProvider operator={true} principal="me">
        <SummaryHeader run={{ ...runningInteractive, paused_at: aheadByHours(-1), paused_reason: "idle", lost_reason }} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByText("Paused")).toBeNull();
  });
});

describe("SummaryHeader — attachable chip predicate", () => {
  // ticket: W25-1
  it("shows the plain 'Interactive' chip (no attachable claim) for a member", () => {
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("Interactive")).toBeInTheDocument();
    expect(screen.queryByText("Interactive — attachable")).toBeNull();
  });

  it("shows 'Interactive — attachable' for the run's own person, admin or not", () => {
    renderHeader(
      <OperatorProvider operator={true} principal="me">
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("Interactive — attachable")).toBeInTheDocument();
  });

  // #1476: entry is owner-gated, so a super admin on someone else's run is
  // not promised a terminal the server will refuse.
  it("a super admin on ANOTHER person's run gets the plain 'Interactive' chip", () => {
    renderHeader(
      <OperatorProvider operator={true} principal="sam@acme.io">
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("Interactive")).toBeInTheDocument();
    expect(screen.queryByText("Interactive — attachable")).toBeNull();
  });

  // A support helper whose grant opens the terminal: the chip agrees with the terminal TerminalPane opens.
  it("a support helper on another person's run gets 'Interactive — attachable'", () => {
    renderHeader(
      <OperatorProvider operator={true} principal="sam@acme.io">
        <SupportHelperContext.Provider value={true}>
          <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
        </SupportHelperContext.Provider>
      </OperatorProvider>,
    );
    expect(screen.getByText("Interactive — attachable")).toBeInTheDocument();
  });

  it("a super admin keeps 'attachable' on an operator-owned run", () => {
    renderHeader(
      <OperatorProvider operator={true} principal="sam@acme.io">
        <SummaryHeader run={{ ...runningInteractive, operator_owned: true }} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("Interactive — attachable")).toBeInTheDocument();
  });
});

// 0.9 (M-RN-3 RS3, #111): a neutral chip names the computer of a LOCAL run beside the barrier; a remote run's
// default place needs none (RN-Q14), so its header is what it was.
describe("SummaryHeader — where a local run is", () => {
  const onLaptop: AgentRun = { ...runningInteractive, placement: "local", runner_id: "11111111-2222-3333-4444-555555555555", runner_name: "laptop-7" };

  it("shows 'On {name}' for a local run", () => {
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={onLaptop} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("On laptop-7")).toBeInTheDocument();
  });

  it.each([["remote"], [""]] as const)("shows no chip for a run whose placement is %j", (placement) => {
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={{ ...onLaptop, placement }} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByText(/^On /)).toBeNull();
  });
});

describe("SummaryHeader — the workload chip (T3-b)", () => {
  const chip = { name: "billing-api", owner: "service:billing" };

  it("says Workload: <name> and links to the workload's drawer", () => {
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} workload={chip} />
      </OperatorProvider>,
    );
    expect(screen.getByRole("link", { name: "Workload: billing-api" })).toHaveAttribute(
      "href",
      "/workloads?workload=billing-api&owner=service%3Abilling",
    );
  });

  it("is absent on a run no workload owns", () => {
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByText(/^Workload:/)).toBeNull();
  });

  it("links within the Admin view from an admin run page", () => {
    render(
      <MemoryRouter initialEntries={["/admin/runs/run-1"]}>
        <OperatorProvider operator={true}>
          <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} workload={chip} />
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(screen.getByRole("link", { name: "Workload: billing-api" })).toHaveAttribute(
      "href",
      "/admin/workloads?workload=billing-api&owner=service%3Abilling",
    );
  });
});

// #3034: the run's lifetime is two pill menus ending the facts row, not a full-width band under the header.
describe("SummaryHeader — the lifetime pills", () => {
  const live: AgentRun = { ...runningInteractive, created_by: "me", wait_budget_sec: 4 * 3600, run_limits: { user_changes_limits: true } };

  it("draws 'Ends: never' and 'Waits up to 4 h' in the facts row when the page can refresh the run", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={live} terminal={false} onKill={() => {}} onLifetimeChanged={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByTestId("run-ends-pill")).toHaveTextContent("Ends: never");
    expect(screen.getByTestId("run-waits-pill")).toHaveTextContent("Waits up to 4 h");
    expect(screen.queryByTestId("run-ends-row")).not.toBeInTheDocument();
  });

  it("draws no pills without a refresh callback, and none on a finished run", () => {
    const { rerender } = renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={live} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByTestId("run-ends-pill")).not.toBeInTheDocument();
    rerender(
      <MemoryRouter>
        <OperatorProvider operator={true}>
          <SummaryHeader run={{ ...live, state: "COMPLETED" }} terminal onKill={() => {}} onLifetimeChanged={() => {}} />
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(screen.queryByTestId("run-ends-pill")).not.toBeInTheDocument();
  });
});

// Command-bar reshape (design board seg2a): the fat identity card became a
// 52px single row at xl and up (wraps below). These pin the
// shape that survived the squeeze — task as the page's h1, terminal-disabled
// Kill, and the pending-approvals chip.
describe("SummaryHeader — command bar", () => {
  const taskRun: AgentRun = { ...runningInteractive, task: "audit the egress proxy for missing hosts" };

  it("renders run.task as the page's h1", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={taskRun} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(
      screen.getByRole("heading", { name: "audit the egress proxy for missing hosts", level: 1 }),
    ).toBeInTheDocument();
  });

  it("offers no Kill on a terminal run", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...taskRun, state: "COMPLETED" }} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByRole("button", { name: /end run/i })).toBeNull();
  });

  it("keeps Kill on a terminal run whose teardown the trail does not prove", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...taskRun, state: "KILLED" }} terminal={true} canKillAgain onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByRole("button", { name: /end run/i })).toBeEnabled();
  });

  it("keeps Kill enabled on a live run", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={taskRun} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByRole("button", { name: /end run/i })).toBeEnabled();
  });

  it("shows the pending-approval count when non-zero", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={taskRun} terminal={false} pendingApprovalCount={2} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText(/2 waiting/i)).toBeInTheDocument();
  });

  it("renders no pending-approval chip when the count is zero", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={taskRun} terminal={false} pendingApprovalCount={0} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByTestId("pending-approval-chip-text")).toBeNull();
  });

  it("drops the Review prompt from the chip when the viewer cannot decide", async () => {
    const goApprovals = vi.fn();
    renderHeader(
      <OperatorProvider operator={false}>
        <SummaryHeader run={taskRun} terminal={false} pendingApprovalCount={1} viewerBlocked onGoApprovals={goApprovals} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByText(/Review/)).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "1 waiting" }));
    expect(goApprovals).toHaveBeenCalledTimes(1);
  });

  it("makes the waiting chip a link to the Approvals tab when the page can open it", async () => {
    const goApprovals = vi.fn();
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={taskRun} terminal={false} pendingApprovalCount={1} onGoApprovals={goApprovals} onKill={() => {}} />
      </OperatorProvider>,
    );
    await userEvent.click(screen.getByRole("button", { name: /1 waiting · Review/ }));
    expect(goApprovals).toHaveBeenCalledTimes(1);
  });
});

// `truncate` on an `inline-flex` Chip clips mid-word with NO
// ellipsis — the anonymous flex child (the text node) gets min-content
// sizing regardless of the parent's own overflow-hidden. The chip's text
// must sit in an inner block span carrying `truncate`, not on the chip's
// own `inline-flex` className, or this test's selector finds nothing with
// that class inside the chip's text.
describe("SummaryHeader — failure_hint chip actually ellipsizes (review R-02)", () => {
  it("wraps the hint in a block span that carries truncate, not the inline-flex chip itself", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={{ ...runningInteractive, state: "FAILED", failure_hint: "a very long server-side reason" }}
          terminal={true}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    const hint = screen.getByText("a very long server-side reason");
    expect(hint.tagName).toBe("SPAN");
    expect(hint.className).toContain("truncate");
    expect(hint.className).toContain("block");
    expect(hint.className).toContain("min-w-0");
  });
});

// The driver's bare "exit code N" hint is the exit chip's own number again, so one chip shows it, not two.
describe("SummaryHeader: the exit code is shown once", () => {
  const failed = { ...runningInteractive, state: "FAILED" as const };
  it("leaves out a bare exit-code hint that the exit chip already shows", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...failed, failure_hint: "exit code 3" }} exitCode={3} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("exit 3")).toBeTruthy();
    expect(screen.queryByText("exit code 3")).toBeNull();
  });
  it("keeps a hint that says more than the exit code", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...failed, failure_hint: "exit code 137 (killed by signal 9)" }} exitCode={137} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("exit 137")).toBeTruthy();
    expect(screen.getByText("exit code 137 (killed by signal 9)")).toBeTruthy();
  });
});

// "Start a run like this one" on the header, for every terminal
// run (a strict superset of the failure block's 3 endings). Tab order clone
// -> kill: outline, never the header's one danger slot.
describe("SummaryHeader — clone door", () => {
  // ticket: 0.7.3 F7
  // The component itself gates on the `terminal` PROP, never on
  // `run.state` directly (run-detail-summary-header.tsx:233) — this loop pins
  // the CALLER's contract (every one of the 5 states in TERMINAL_RUN_STATES
  // is passed in as terminal={true} by run-detail.tsx), not a branch inside
  // SummaryHeader. That contract is worth 5 identical-looking cases: a state
  // dropped from the caller's terminal check would pass this test suite
  // silently if it were asserted only once.
  it.each(TERMINAL_RUN_STATES)("a terminal run's header offers the clone door (%s)", (state) => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={{ ...runningInteractive, state: state as RunState }}
          terminal={true}
          onKill={() => {}}
          onClone={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByRole("button", { name: RUN.CLONE_CTA })).toBeInTheDocument();
  });

  it("a live run's header offers no clone door", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} onClone={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByRole("button", { name: RUN.CLONE_CTA })).toBeNull();
  });

  it("renders no clone door when the page passes no onClone", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...runningInteractive, state: "COMPLETED" }} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByRole("button", { name: RUN.CLONE_CTA })).toBeNull();
  });

  it("clone is outline — Kill keeps the header's one danger slot", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={{ ...runningInteractive, state: "KILLED" }}
          terminal={true}
          canKillAgain
          onKill={() => {}}
          onClone={() => {}}
        />
      </OperatorProvider>,
    );
    const clone = screen.getByRole("button", { name: RUN.CLONE_CTA });
    expect(clone.className).not.toContain("text-danger");
    const kill = screen.getByRole("button", { name: /end run/i });
    expect(kill.className).toContain("text-danger");
  });
});

// The run's state is said once, as the badge; the sentence beside it says what the run is doing.
describe("SummaryHeader — state once, with a visible status sentence", () => {
  it("shows no separate state glyph beside the title", () => {
    renderHeader(
      <OperatorProvider operator>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(document.querySelector("[data-attention]")).toBeNull();
    expect(screen.getAllByText("Running", { exact: true })).toHaveLength(1);
  });

  it.each([
    ["RUNNING", false, 0, RUN_HEADER.WORKING],
    ["RUNNING", false, 2, RUN_HEADER.WAITING],
    ["COMPLETED", true, 0, RUN_HEADER.FINISHED],
    ["FAILED", true, 0, RUN_HEADER.FAILED],
    ["KILLED", true, 1, RUN_HEADER.KILLED],
  ])("a %s run (terminal %s, %i pending) says: %s", (state, terminal, pending, sentence) => {
    renderHeader(
      <OperatorProvider operator>
        <SummaryHeader
          run={{ ...runningInteractive, state: state as RunState }}
          terminal={terminal}
          pendingApprovalCount={pending}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByTestId("run-status-sentence")).toHaveTextContent(sentence);
  });

  it("a run that ended says how long it ran and when it ended", () => {
    const created = aheadByHours(-2);
    const updated = new Date(Date.parse(created) + 38 * 60_000).toISOString();
    renderHeader(
      <OperatorProvider operator>
        <SummaryHeader
          run={{
            ...runningInteractive,
            state: "COMPLETED",
            created_at: created,
            updated_at: updated,
          }}
          terminal
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByText(/^Ran 38m 0s · ended /)).toBeInTheDocument();
  });

  it("puts Rename and Copy link in More on a phone-width header, and Kill on the title row", async () => {
    renderHeader(
      <OperatorProvider operator principal="me">
        <SummaryHeader run={runningInteractive} terminal={false} onCopyLink={() => {}} onRename={() => {}} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByRole("button", { name: END_RUN })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: RUN_HEADER.MORE }));
    expect(await screen.findByRole("menuitem", { name: "Copy link to this run" })).toBeInTheDocument();
  });

  // "sandbox held" would send the person looking for an Approve
  // button that does not exist for this kind. The chip names what they can do,
  // and KEEPS THE COUNT (round-2 UX S8): a count-free string would hide a
  // co-pending egress approval, so the person signs in and the run still sits.
  it("a held run waiting on an AWS sign-in says so, and still counts the others", () => {
    renderHeader(
      // The run's OWNER (created_by "me") — "your sign-in" is true of them, and
      // only of them.
      <OperatorProvider operator principal="me">
        <SummaryHeader
          run={runningInteractive}
          terminal={false}
          pendingApprovalCount={2}
          sandboxHeld
          awaitingReauth
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByText(waitingReauth(2))).toBeInTheDocument();
    expect(screen.queryByText(/sandbox held/i)).not.toBeInTheDocument();
    expect(waitingReauth(2)).toMatch(/1 more waiting/);
    expect(waitingReauth(1)).toBe("Waiting for your AWS sign-in");
  });

  // W6-U SHOULD-1 — the same chip, read by somebody who is not the owner: an
  // admin opening a member's held run, or a member under a shared-lane row
  // whose own cockpit row says "ask your admin". Only the owner's sign-in
  // clears the hold, so "your" was false on both.
  it("…and says whose sign-in it is when the reader is NOT the owner", () => {
    renderHeader(
      <OperatorProvider operator principal="admin@corp">
        <SummaryHeader
          run={runningInteractive}
          terminal={false}
          pendingApprovalCount={1}
          sandboxHeld
          awaitingReauth
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByText(waitingReauth(1, false))).toBeInTheDocument();
    expect(waitingReauth(1, false)).toBe("Waiting for the owner's AWS sign-in");
    expect(screen.queryByText(waitingReauth(1))).not.toBeInTheDocument();
    // The count clause is unchanged by the audience (round-2 UX S8).
    expect(waitingReauth(3, false)).toMatch(/2 more waiting/);
  });

  // S10 round 2 (F13) — the Azure DevOps twin: same shape, a DIFFERENT
  // provider, so the cockpit chip must never say "AWS" for this one.
  it("a held run waiting on an Azure DevOps sign-in names Azure DevOps, never AWS", () => {
    renderHeader(
      <OperatorProvider operator principal="me">
        <SummaryHeader
          run={runningInteractive}
          terminal={false}
          pendingApprovalCount={2}
          sandboxHeld
          awaitingAdoConsent
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByText(waitingAdoConsent(2))).toBeInTheDocument();
    expect(waitingAdoConsent(2)).toMatch(/1 more waiting/);
    expect(waitingAdoConsent(1)).toBe("Waiting for your Azure DevOps sign-in");
    expect(screen.queryByText(/AWS/)).not.toBeInTheDocument();
  });

  it("…and says whose Azure DevOps sign-in it is when the reader is NOT the owner", () => {
    renderHeader(
      <OperatorProvider operator principal="admin@corp">
        <SummaryHeader
          run={runningInteractive}
          terminal={false}
          pendingApprovalCount={1}
          sandboxHeld
          awaitingAdoConsent
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByText(waitingAdoConsent(1, false))).toBeInTheDocument();
    expect(waitingAdoConsent(1, false)).toBe("Waiting for the owner's Azure DevOps sign-in");
    expect(screen.queryByText(waitingAdoConsent(1))).not.toBeInTheDocument();
  });
});

// A STARTING run says what it is waiting ON — an identical "Starting" badge
// alone gives no way to tell a first pull from a hang.
describe("SummaryHeader — the startup reason (finding 6)", () => {
  const starting = (extra: Partial<AgentRun>): AgentRun => ({
    ...runningInteractive,
    state: "STARTING",
    interactive: false,
    ...extra,
  });

  it("says what it is waiting on as a visible sentence, not a tooltip", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={starting({ status_detail: "agent: ContainerCreating", status_reason: "ContainerCreating" })}
          terminal={false}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByTestId("run-status-sentence")).toHaveTextContent(STARTING_CONTAINER_CREATING);
  });

  it("a reason that cannot be waited out is said in full too", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={starting({ status_detail: "pod: Unschedulable: no room", status_reason: "Unschedulable" })}
          terminal={false}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.getByTestId("run-status-sentence")).toHaveTextContent(STARTING_UNSCHEDULABLE);
  });

  it("says NOTHING on a run that is no longer starting, even carrying a stale detail", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={{
            ...runningInteractive,
            state: "COMPLETED",
            status_detail: "agent: ContainerCreating",
            status_reason: "ContainerCreating",
          }}
          terminal
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.queryByText(STARTING_CONTAINER_CREATING)).toBeNull();
  });
});

// #125 — PENDING's own first tick, before the substrate has sent anything:
// statusChip widened from STARTING-only to STARTING || PENDING, and an empty
// status_detail on PENDING gets its own sentence rather than rendering nothing.
describe("SummaryHeader — PENDING's own queued sentence (#125)", () => {
  const pending = (extra: Partial<AgentRun>): AgentRun => ({
    ...runningInteractive,
    state: "PENDING",
    interactive: false,
    ...extra,
  });

  // SF-25: the mock (packet-4.html state 3) has only the reused Pending
  // badge plus the visible sentence — no separate "Queued" info chip, which
  // would say the badge's own fact a second time.
  it("shows only the Pending badge, no separate info chip, for a PENDING run with no status_detail yet", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={pending({ status_detail: "" })} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("Pending")).toBeInTheDocument();
    expect(screen.queryByText("Queued")).toBeNull();
    // The line under the badge uses the badge's word; Queued is the separate pool-slot wait (#2922).
    expect(PENDING_NO_DETAIL).toMatch(/^Pending — /);
  });

  // SF-25: a tooltip alone cannot be read on a touch device — the mock
  // (packet-4.html state 3) shows the sentence as a visible line under the
  // header, byte-exact, not only on the chip's `title`.
  it("also renders the queued sentence as a visible line under the header, not only on the chip's title", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={pending({ status_detail: "" })} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText(PENDING_NO_DETAIL)).toBeInTheDocument();
  });

  it("a real stage line replaces the queued sentence the moment one lands", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={pending({ status_detail: "pod: Unschedulable: no room", status_reason: "Unschedulable" })}
          terminal={false}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.queryByText(PENDING_NO_DETAIL)).toBeNull();
    expect(screen.getByText(STARTING_UNSCHEDULABLE)).toBeInTheDocument();
  });

  // review defect 3: PENDING_NO_DETAIL is a PENDING-only fact — STARTING's own
  // empty-detail case was already correctly silent before #125 (no ordinary
  // wait worth naming before the pod is even scheduled) and must stay that
  // way; the widened `run.state === "STARTING" || "PENDING"` gate must not
  // have smuggled the queued sentence into the STARTING arm too.
  it("never shows the queued sentence for a STARTING run with no status_detail — that stays silent", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader
          run={{ ...runningInteractive, state: "STARTING", interactive: false, status_detail: "" }}
          terminal={false}
          onKill={() => {}}
        />
      </OperatorProvider>,
    );
    expect(screen.queryByText(PENDING_NO_DETAIL)).toBeNull();
    expect(screen.getByTestId("run-summary-header")).not.toHaveTextContent(PENDING_NO_DETAIL);
  });
});

// #93/#96 — the run header's autonomy chip, beside ConfinementChip.
// run.autonomy_level freezes the level resolveRunAutonomy capped this run at,
// at create time (0.8 #97).
describe("SummaryHeader — the autonomy chip beside the barrier chip", () => {
  it("renders the level's friendly label when the run carries one", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...runningInteractive, autonomy_level: "L1" }} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText(AUTONOMY_META.L1.label)).toBeInTheDocument();
    // The wire code stays out of accessible content — same D4 rule
    // ConfinementChip follows.
    expect(screen.queryByText("L1")).toBeNull();
  });

  it("renders no autonomy chip at all for a run with an empty autonomy_level", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={runningInteractive} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    for (const meta of Object.values(AUTONOMY_META)) {
      expect(screen.queryByText(meta.label)).toBeNull();
    }
  });
});

// #543 (design §5.7, decision 5), #996: the run's model provider, a neutral
// chip in the header's chip bar — named by the server, which says when the
// provider is gone. The viewer's own /setup/status is never consulted, so a
// provider it does not list (an agent this person can't launch) is not
// "removed".
describe("SummaryHeader — the run's model provider chip", () => {
  const { gateway } = MODEL_PROVIDERS;
  function withStatus(status: SetupStatus | null, run: RunDetail) {
    renderHeader(
      <ModelAccessProvider status={status} onRefresh={() => {}}>
        <OperatorProvider operator={false}>
          <SummaryHeader run={run} terminal={false} onKill={() => {}} />
        </OperatorProvider>
      </ModelAccessProvider>,
    );
  }

  it("names the provider the run chose, from the run", () => {
    withStatus(providerStatus([{ provider: gateway }]), {
      ...runningInteractive,
      model_provider_id: gateway.id,
      model_provider_name: gateway.name,
    });
    expect(screen.getByText(RUN_FACTS.PROVIDER(gateway.name, false))).toBeInTheDocument();
  });

  it("names a provider this viewer's setup status does not list, without calling it removed", () => {
    withStatus(providerStatus([]), {
      ...runningInteractive,
      model_provider_id: gateway.id,
      model_provider_name: gateway.name,
    });
    expect(screen.getByText(RUN_FACTS.PROVIDER(gateway.name, false))).toBeInTheDocument();
  });

  it("a provider deleted since: its name, marked removed because the server says so", () => {
    withStatus(providerStatus([{ provider: gateway }]), {
      ...runningInteractive,
      model_provider_id: "old-gateway",
      model_provider_name: "Old gateway",
      model_provider_deleted: true,
    });
    expect(screen.getByText(RUN_FACTS.PROVIDER("Old gateway", true))).toBeInTheDocument();
  });

  it("no name to show: the id, and removed only when the server says deleted", () => {
    withStatus(null, { ...runningInteractive, model_provider_id: gateway.id });
    expect(screen.getByText(RUN_FACTS.PROVIDER(gateway.id, false))).toBeInTheDocument();
  });

  it("a run under no provider block has no chip", () => {
    withStatus(providerStatus([{ provider: gateway }]), runningInteractive);
    expect(screen.queryByText(/^Model provider · /)).toBeNull();
  });
});

// #1234: the thin line under the bar for a run a portal launched. The two
// strings are the approved canon, asserted verbatim.
describe("SummaryHeader — Launched via", () => {
  const portalId = "0b1c2d3e-0000-4000-8000-000000000001";
  function header(run: RunDetail) {
    renderHeader(<SummaryHeader run={run} terminal={false} onKill={() => {}} />);
  }

  it("a portal-launched run: the line, with the portal's name", () => {
    header({ ...runningInteractive, created_via: portalId, created_via_name: "Acme Support Portal" });
    expect(screen.getByTestId("run-launched-via")).toHaveTextContent(/^Launched via Acme Support Portal$/);
  });

  it("a portal the server could not name: the fallback line", () => {
    header({ ...runningInteractive, created_via: portalId });
    expect(screen.getByTestId("run-launched-via")).toHaveTextContent(/^Launched via a portal$/);
  });

  it("a self-launched run: no line", () => {
    header({ ...runningInteractive, created_via_name: "Acme Support Portal" });
    expect(screen.queryByTestId("run-launched-via")).toBeNull();
    expect(screen.queryByText(/Launched via/)).toBeNull();
  });
});

// #1197 L2, review round 2 (F3/F5): what the Rename draft is seeded with,
// and what happens when it is submitted empty.
describe("SummaryHeader — Rename draft seeding and empty-submit", () => {
  const user = userEvent.setup();
  const ownedRun: AgentRun = { ...runningInteractive, created_by: "me" };

  // F3: an untitled run must not seed the draft from the WHOLE task —
  // runHeadline's own fallback (title, then task, then "—") would seed a
  // multi-line or 200+-char task verbatim, which the server refuses on
  // Save, or the literal "—" for a task-less run.
  it("seeds the draft from the task's first line (word-boundary, 80 chars) for an untitled run", async () => {
    const run: AgentRun = {
      ...ownedRun,
      title: undefined,
      task: "Fix the flaky test\nSee the CI log for the full stack trace",
    };
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} onRename={() => {}} />
      </OperatorProvider>,
    );
    await user.click(screen.getByRole("button", { name: "Rename" }));
    expect(screen.getByLabelText("Title")).toHaveValue("Fix the flaky test");
  });

  it("seeds the draft from the run's own trimmed title when it has one", async () => {
    const run: AgentRun = { ...ownedRun, title: "  My saved title  ", task: "irrelevant task text" };
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} onRename={() => {}} />
      </OperatorProvider>,
    );
    await user.click(screen.getByRole("button", { name: "Rename" }));
    expect(screen.getByLabelText("Title")).toHaveValue("My saved title");
  });

  // F5: an emptied draft is Cancel, not a "renamed to blank" success.
  it("treats an empty draft as Cancel — onRename is never called, and the toast never fires", async () => {
    const onRename = vi.fn();
    const run: AgentRun = { ...ownedRun, title: "Has a title", task: "irrelevant" };
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} onRename={onRename} />
      </OperatorProvider>,
    );
    await user.click(screen.getByRole("button", { name: "Rename" }));
    const input = screen.getByLabelText("Title");
    await user.clear(input);
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(onRename).not.toHaveBeenCalled();
    // The form closes like a Cancel would — no lingering edit row.
    expect(screen.queryByLabelText("Title")).toBeNull();
  });

  // The edit row unmounts with the field that held focus; focus must land on the Rename button, not the body.
  describe.each([
    ["Cancel", async () => user.click(screen.getByRole("button", { name: "Cancel" }))],
    ["Save", async () => user.click(screen.getByRole("button", { name: "Save" }))],
    ["Escape in the field", async () => user.keyboard("{Escape}")],
  ])("closing the edit row with %s", (_name, close) => {
    it("puts focus back on the Rename button", async () => {
      const run: AgentRun = { ...ownedRun, title: "Has a title", task: "irrelevant" };
      renderHeader(
        <OperatorProvider operator={false} principal="me">
          <SummaryHeader run={run} terminal={false} onKill={() => {}} onRename={() => {}} />
        </OperatorProvider>,
      );
      await user.click(screen.getByRole("button", { name: "Rename" }));
      expect(screen.getByLabelText("Title")).toHaveFocus();
      await close();
      expect(screen.queryByLabelText("Title")).toBeNull();
      expect(screen.getByRole("button", { name: "Rename" })).toHaveFocus();
    });
  });

  it("still submits a non-empty edited draft", async () => {
    const onRename = vi.fn();
    const run: AgentRun = { ...ownedRun, title: "Has a title", task: "irrelevant" };
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} onRename={onRename} />
      </OperatorProvider>,
    );
    await user.click(screen.getByRole("button", { name: "Rename" }));
    const input = screen.getByLabelText("Title");
    await user.clear(input);
    setField(input, "A real new title");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(onRename).toHaveBeenCalledWith("A real new title");
  });
});

describe("SummaryHeader: total run time of an ended run (#2521)", () => {
  // Dated from the clock, so no literal date sits in the file (scripts/check-fixture-dates.sh).
  const t0 = Math.floor(Date.now() / 1000) * 1000 - 3 * 86_400_000;
  const at = (offsetMs: number) => new Date(t0 + offsetMs).toISOString();
  it("is measured to ended_at, not to a later updated_at from teardown or the boot sweep", () => {
    const run = {
      ...runningInteractive,
      state: "COMPLETED",
      created_at: at(0),
      ended_at: at(5 * 60_000),
      updated_at: at(2 * 86_400_000),
    } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    // The clock beside it is the end time too, not the teardown two days later.
    expect(screen.getByLabelText("Total run time 5m 0s")).toHaveTextContent(`Ran 5m 0s · ended ${shortTime(at(5 * 60_000))}`);
  });

  it("falls back to updated_at when the run has no ended_at", () => {
    const run = {
      ...runningInteractive,
      state: "COMPLETED",
      created_at: at(0),
      updated_at: at(7 * 60_000),
    } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText("Total run time 7m 0s")).toHaveTextContent(`ended ${shortTime(at(7 * 60_000))}`);
  });
});

describe("SummaryHeader: elapsed time of a kept run", () => {
  const t0 = Math.floor(Date.now() / 1000) * 1000 - 3 * 86_400_000;
  const at = (offsetMs: number) => new Date(t0 + offsetMs).toISOString();
  it("stops at lost_at for a run whose lease ended and that stays RUNNING, not at now", () => {
    const run = {
      ...runningInteractive,
      state: "RUNNING",
      created_at: at(0),
      lost_at: at(9 * 60_000),
      lost_reason: "ended",
      updated_at: at(2 * 86_400_000),
    } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText("Total run time 9m 0s")).toHaveTextContent(`Ran 9m 0s · ended ${shortTime(at(9 * 60_000))}`);
  });

  it("keeps counting for a running run that lost its sandbox for another reason", () => {
    const run = { ...runningInteractive, state: "RUNNING", created_at: at(0), lost_at: at(9 * 60_000), lost_reason: "outage" } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByLabelText(/^Total run time/)).toBeNull();
    expect(screen.getByLabelText(/^Running for /)).toBeInTheDocument();
  });
});

describe("SummaryHeader — a scheduled run's badge", () => {
  const queued = (reason: string): AgentRun => ({
    ...runningInteractive,
    state: "QUEUED",
    queue: { pool_id: "p", queued_at: "", deadline_at: "", position: 0, reason, start_at: "2026-10-21T02:00:00Z", time_zone: "UTC" },
  });
  const show = (run: AgentRun) =>
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );

  it("reads Scheduled while it waits for its time and Waiting for sign-in once due, never Queued", () => {
    show(queued("scheduled"));
    expect(screen.getByText("Scheduled")).toBeInTheDocument();
    expect(screen.queryByText("Queued")).toBeNull();
    cleanup();
    show(queued("owner_sign_in"));
    expect(screen.getByText("Waiting for sign-in")).toBeInTheDocument();
  });

  it("keeps Queued for a run that waits for a slot", () => {
    show(queued("runner_pool_at_capacity"));
    expect(screen.getByText("Queued")).toBeInTheDocument();
  });
});

describe("SummaryHeader — a live service's badge", () => {
  const svc = (over: Partial<AgentRun> = {}): AgentRun => ({
    ...runningInteractive, interactive: false, service: { restart: "on_failure" },
    service_status: { health: "unhealthy", reason: "restarting", restarts: 3, observed_at: aheadByHours(-0.01) }, ...over,
  });
  const show = (run: AgentRun) =>
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );

  it("carries the list's chip: the health word, the restarts and the warning tone, with no Interactive chip", () => {
    show(svc());
    expect(screen.getByText("Unhealthy · 3 restarts").closest("span[class*='rounded']")?.className).toMatch(/warning/);
    expect(screen.queryByText("Running")).toBeNull();
    expect(screen.queryByText("Interactive")).toBeNull();
  });

  it("with Wardyn's check opted in, a missing check reading reads Starting inside the grace and Health unknown after it", () => {
    const probe = { restart: "on_failure" as const, port: 8080, health: { interval_sec: 15, failure_threshold: 3, probe: "control_plane" as const } };
    const healthy = { health: "healthy" as const, restarts: 0, observed_at: aheadByHours(-0.01) };
    show(svc({ service: probe, service_status: healthy, created_at: aheadByHours(-0.01), admitted_at: aheadByHours(-0.01) }));
    expect(screen.getByText("Starting")).toBeInTheDocument();
    cleanup();
    show(svc({ service: probe, service_status: healthy, created_at: aheadByHours(-2), admitted_at: aheadByHours(-2) }));
    expect(screen.getByText("Health unknown")).toBeInTheDocument();
    cleanup();
    show(svc({ service_status: healthy, created_at: aheadByHours(-2), admitted_at: aheadByHours(-2) }));
    expect(screen.getByText("Healthy")).toBeInTheDocument();
  });

  it("reads Starting before the first health read, and plain Running for a run that is not a service", () => {
    const fresh = { created_at: aheadByHours(-0.05), admitted_at: aheadByHours(-0.05) };
    show(svc({ service_status: undefined, ...fresh }));
    expect(screen.getByText("Starting")).toBeInTheDocument();
    cleanup();
    // ten minutes past admission with no reading, the grace is over: renewal reads it as unknown
    show(svc({ service_status: undefined, created_at: aheadByHours(-0.2), admitted_at: aheadByHours(-0.2) }));
    expect(screen.getByText("Health unknown")).toBeInTheDocument();
    expect(screen.queryByText("Starting")).not.toBeInTheDocument();
    cleanup();
    show(svc({ service: undefined, service_status: undefined }));
    expect(screen.getByText("Running")).toBeInTheDocument();
  });
});
