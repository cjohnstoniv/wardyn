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
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { SupportHelperContext } from "../wardyn/support-helper-context";
import type { AgentRun, RunState } from "../../lib/types";
import { TERMINAL_RUN_STATES } from "../../lib/types";
import { RUN, RUN_MODE } from "../wardyn/copy";
import { aheadByHours } from "../../lib/test-clock";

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
    expect(screen.getByText(RUN_MODE.interactive.label)).toBeInTheDocument();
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
    expect(screen.getByText(RUN_MODE.interactive.label)).toBeInTheDocument();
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
