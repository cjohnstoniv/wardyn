/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ComponentProps } from "react";
import { describe, it, expect, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { SetupLayout } from "./setup-layout";
import { OPTIONAL_STEPS, STEP_ORDER, type SetupStepId } from "./steps";
import { HOST_CARD } from "../../wardyn/copy/host-card";
import { NO_BARRIER } from "../../wardyn/copy/run-clone";

function renderLayout(overrides: Partial<ComponentProps<typeof SetupLayout>> = {}) {
  const props: ComponentProps<typeof SetupLayout> = {
    current: "environment",
    rail: <div>rail</div>,
    checking: false,
    lastCheckedLabel: "just now",
    onRecheck: vi.fn(),
    onSelect: vi.fn(),
    onFinish: vi.fn(),
    operator: true,
    children: <div>step body</div>,
    ...overrides,
  };
  return render(<SetupLayout {...props} />);
}

describe("SetupLayout", () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 });

  // #2847: the full-width "Host status" bar is gone; its Re-check, live text and stamp sit at the right end of
  // the step's eyebrow row, on a required and on an optional step alike, in three states.
  describe("the eyebrow row's Re-check (#2847)", () => {
    it.each(["environment", "integrations"] as const)("%s: one Re-check, no 'Host status' words", async (current) => {
      const onRecheck = vi.fn();
      renderLayout({ current, onRecheck });
      expect(screen.queryByText(/host status/i)).not.toBeInTheDocument();
      await user.click(screen.getByRole("button", { name: "Re-check" }));
      expect(onRecheck).toHaveBeenCalledTimes(1);
    });

    it("the button shares the row with the step counter, and the stamp reads beside it", () => {
      renderLayout({ current: "environment", order: ["environment", "review"], lastCheckedLabel: HOST_CARD.CHECKED_JUST_NOW });
      const row = screen.getByText(/^Step 1 of 2$/).closest(".label-eyebrow")!.parentElement!;
      expect(row).toContainElement(screen.getByRole("button", { name: "Re-check" }));
      expect(row).toHaveTextContent(HOST_CARD.CHECKED_JUST_NOW);
    });

    it("first visit (no stamp) says nothing; checking shows the in-flight text and disables the button", () => {
      const { unmount } = renderLayout({ lastCheckedLabel: "" });
      expect(screen.queryByText(/checked|checking/i)).not.toBeInTheDocument();
      unmount();
      renderLayout({ checking: true, lastCheckedLabel: "" });
      expect(screen.getByText("Checking Wardyn's setup…")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Re-check" })).toBeDisabled();
    });
  });

  // #2844: the 1024-1279 band keeps the full rail, so its grid column is 200px (240px at xl), never the 56px icon column.
  it("gives the rail a 200px column from lg and 240px from xl, never 56px (#2844)", () => {
    const { container } = renderLayout();
    const grid = container.querySelector("aside")!.parentElement!;
    expect(grid.className).toContain("lg:grid-cols-[200px_minmax(0,1fr)]");
    expect(grid.className).toContain("xl:grid-cols-[240px_minmax(0,1fr)]");
    expect(grid.className).not.toContain("56px");
  });

  it("renders the step heading from STEP_HEADING and an Optional chip on an optional step", () => {
    renderLayout({ current: "integrations" });
    expect(screen.getByRole("heading", { name: /^secrets$/i })).toBeInTheDocument();
    expect(screen.getByText("Optional")).toBeInTheDocument();
  });

  it("does not render an Optional chip on the environment step", () => {
    renderLayout({ current: "environment" });
    expect(screen.getByRole("heading", { name: /pick your barrier/i })).toBeInTheDocument();
    expect(screen.queryByText("Optional")).not.toBeInTheDocument();
  });

  // People directly follows Environment (Phase 5) — see steps.ts's PHASES.
  it("footer renders 'Next: People' on the environment step and calls onSelect(\"people\")", async () => {
    const onSelect = vi.fn();
    renderLayout({ current: "environment", onSelect });
    const nextBtn = screen.getByRole("button", { name: /^next: people$/i });
    await user.click(nextBtn);
    expect(onSelect).toHaveBeenCalledWith("people");
  });

  // No phase is collapsible in the rail, so the phase-level skip control never
  // renders — every optional step (including Integrations) is simply one you
  // Next past; there is no separate in-step skip control any more (dfb51d8
  // deleted the last of them).
  it("offers no phase-level skip control now that no phase is collapsible", () => {
    renderLayout({ current: "integrations" });
    expect(screen.queryByRole("button", { name: /skip network/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^skip .* network$/i })).not.toBeInTheDocument();
  });

  // Generic gate — SetupLayout has no idea which step set this or why (see
  // steps.ts's corpNetworkGate, the current sole producer of one).
  describe("nextGate — the footer's generic Next gate (head/reason/action)", () => {
    it("Next is enabled and nothing extra renders when nextGate is absent", () => {
      renderLayout({ current: "environment" });
      expect(screen.getByRole("button", { name: /^next: people$/i })).toBeEnabled();
    });

    it("blocked without an action: Next is disabled, the head and reason render", () => {
      renderLayout({
        current: "environment",
        nextGate: { blocked: true, head: "Connectivity isn't proven yet", reason: "One probe, and this step is done.", tone: "warning" },
      });
      expect(screen.getByRole("button", { name: /^next: people$/i })).toBeDisabled();
      expect(screen.getByText("Connectivity isn't proven yet")).toBeInTheDocument();
      expect(screen.getByText("One probe, and this step is done.")).toBeInTheDocument();
    });

    // F3-F9: the gate row is announced to a screen reader the moment its
    // verdict changes — a probe landing, a redirect proving reached — without
    // requiring the operator to re-focus the footer to discover it settled.
    it("the head/reason gate row renders inside a role=status/aria-live=polite region", () => {
      // ticket: F3-F9
      renderLayout({
        current: "environment",
        nextGate: { blocked: true, head: "Connectivity isn't proven yet", reason: "One probe, and this step is done.", tone: "warning" },
      });
      const head = screen.getByText("Connectivity isn't proven yet");
      const region = head.closest('[role="status"]');
      expect(region).not.toBeNull();
      expect(region).toHaveAttribute("aria-live", "polite");
    });

    it("blocked WITH an action: Next stays, disabled, with its reason, and the action is a link beside it that fires its handler", async () => {
      const onAction = vi.fn();
      const onSelect = vi.fn();
      renderLayout({
        current: "environment",
        onSelect,
        nextGate: {
          blocked: true,
          head: "A redirect isn't being enforced",
          action: { label: "Open Egress redirection", onClick: onAction },
        },
      });
      const next = screen.getByRole("button", { name: /^next: people$/i });
      expect(next).toBeDisabled();
      expect(next).toHaveAccessibleDescription("A redirect isn't being enforced");
      await user.click(screen.getByRole("button", { name: /^open egress redirection$/i }));
      expect(onAction).toHaveBeenCalled();
      expect(onSelect).not.toHaveBeenCalled();
    });

    // The action button stands in for corp-network-egress.tsx's
    // inline Test/Test-all buttons, which are already disabled={!operator} —
    // this shared footer button had no such check.
    it("blocked WITH an action, a non-operator: the button is disabled and never fires", async () => {
      const onAction = vi.fn();
      renderLayout({
        current: "environment",
        operator: false,
        nextGate: {
          blocked: true,
          head: "Connectivity isn't proven yet",
          reason: "One probe.",
          action: { label: "Open Egress redirection", onClick: onAction },
        },
      });
      const button = screen.getByRole("button", { name: /^open egress redirection$/i });
      expect(button).toBeDisabled();
      await user.click(button);
      expect(onAction).not.toHaveBeenCalled();
    });

    it("the footer is Back and Next only, pinned so both stay reachable on a long step", () => {
      renderLayout({ current: "environment", nextGate: { blocked: true, head: "Connectivity isn't proven yet" } });
      const footer = screen.getByRole("button", { name: /^back$/i }).closest("footer")!;
      expect(footer).toHaveClass("sticky", "bottom-0");
      expect(within(footer).getAllByRole("button").map((b) => b.textContent)).toEqual(["Back", "Next: People"]);
    });

    it("an ENABLED gate with a head/reason renders them as a neutral standing note beside a working Next", async () => {
      const onSelect = vi.fn();
      renderLayout({
        current: "environment",
        onSelect,
        nextGate: { blocked: false, head: "Nothing to test with", reason: "Nothing was proven here.", tone: "neutral" },
      });
      const next = screen.getByRole("button", { name: /^next: people$/i });
      expect(next).toBeEnabled();
      expect(screen.getByText("Nothing to test with")).toBeInTheDocument();
      expect(screen.getByText("Nothing was proven here.")).toBeInTheDocument();
      await user.click(next);
      expect(onSelect).toHaveBeenCalled();
    });

    it("an enabled gate's action is IGNORED — the fix-it button exists only while blocked", () => {
      renderLayout({
        current: "environment",
        nextGate: { blocked: false, action: { label: "Should not render", onClick: vi.fn() } },
      });
      expect(screen.getByRole("button", { name: /^next: people$/i })).toBeEnabled();
      expect(screen.queryByRole("button", { name: /should not render/i })).not.toBeInTheDocument();
    });

    it("nextLabel/onNext rename and repoint a rendered Next — the step's own internal stop, not the exit", async () => {
      const onNext = vi.fn();
      const onSelect = vi.fn();
      renderLayout({
        current: "corp_network",
        onSelect,
        nextGate: { blocked: false, nextLabel: "Next: Egress redirection", onNext },
      });
      const btn = screen.getByRole("button", { name: /^next: egress redirection$/i });
      await user.click(btn);
      expect(onNext).toHaveBeenCalled();
      expect(onSelect).not.toHaveBeenCalled();
    });

    it("the relabel applies to a DISABLED Next too (probe in flight already names where a pass will go)", () => {
      renderLayout({
        current: "corp_network",
        nextGate: { blocked: true, head: "Probe in flight", tone: "neutral", nextLabel: "Next: Egress redirection" },
      });
      expect(screen.getByRole("button", { name: /^next: egress redirection$/i })).toBeDisabled();
    });

    it("backOverride repoints Back (the mirror: Egress redirection returns to Host proxy)", async () => {
      const backOverride = vi.fn();
      const onSelect = vi.fn();
      renderLayout({ current: "corp_network", onSelect, backOverride });
      await user.click(screen.getByRole("button", { name: /^back$/i }));
      expect(backOverride).toHaveBeenCalled();
      expect(onSelect).not.toHaveBeenCalled();
    });

    it("the gate never renders on the LAST step (there is no Next to gate)", () => {
      renderLayout({
        current: "review",
        nextGate: { blocked: true, head: "Should never appear here.", reason: "Nor this." },
      });
      expect(screen.queryByText("Should never appear here.")).not.toBeInTheDocument();
    });
  });

  // #11: the footer used to render its OWN "Launch your first run" button
  // (gated on canLaunch) — an exact duplicate of step-bodies.tsx's LaunchStep,
  // which renders inside `children` on the last step and owns that gating
  // now (see step-bodies.test.tsx). Deleted here; nothing left to test at
  // this layer once the shell stopped taking onLaunch/canLaunch at all.
  it("renders no launch button of its own on the last step — only 'Finish setup' and 'Back'", () => {
    renderLayout({ current: "review" });
    expect(screen.queryByRole("button", { name: /launch your first run/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /finish setup/i })).toBeInTheDocument();
  });

  // #214 — Setup cannot finish on a host with no barrier: `finishGate` is the
  // one gate this footer carries with no `next` step left to render it
  // beside (mirrors nextGate's own head/reason shape above).
  describe("finishGate — the footer's Finish-setup gate", () => {
    it("Finish setup is enabled and nothing extra renders when finishGate is absent", () => {
      renderLayout({ current: "review" });
      expect(screen.getByRole("button", { name: /finish setup/i })).toBeEnabled();
    });

    it("Finish setup is disabled and the gate's head/reason render beside it", () => {
      renderLayout({
        current: "review",
        finishGate: { head: NO_BARRIER.FINISH_GATE_HEAD, reason: "Wardyn confines every run." },
      });
      expect(screen.getByRole("button", { name: /finish setup/i })).toBeDisabled();
      expect(screen.getByText(NO_BARRIER.FINISH_GATE_HEAD)).toBeInTheDocument();
      expect(screen.getByText("Wardyn confines every run.")).toBeInTheDocument();
    });
  });

  // The fast-path banner ("You're ready — launch your first run now" + Keep
  // setting up) was REMOVED: it duplicated the Launch step's own affordance and
  // shouted over the step the operator was actually working on. Launching early
  // is still available from the rail's Launch step at any time.
  it("renders no fast-path banner even when fully ready", () => {
    renderLayout({ current: "workspaces" });
    expect(screen.queryByText(/you're ready — launch your first run now/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /keep setting up/i })).not.toBeInTheDocument();
  });
});

// MEDIUM-2: nextGate is produced only ON corp_network, so every step AFTER it
// that the orchestrator's crossing guard still refuses used to render a live
// Next whose click silently no-op'd. The shell asks the same predicate the
// guard uses and disables the button, with the gate's reason as VISIBLE text
// underneath (#497 — never a title tooltip a disabled control can't surface).
describe("refuseNext — a refused forward move renders a DISABLED Next, not a dead-enabled one", () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 });

  it("disables Next and shows the refusal reason as visible text, untitled", async () => {
    const onSelect = vi.fn();
    renderLayout({
      current: "people",
      onSelect,
      refuseNext: () => "Connectivity isn't proven yet.",
    });
    const next = screen.getByRole("button", { name: /^next:/i });
    expect(next).toBeDisabled();
    expect(next).not.toHaveAttribute("title");
    expect(screen.getByText("Connectivity isn't proven yet.")).toBeInTheDocument();
    await user.click(next);
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("undefined means allowed — Next stays enabled with no refusal text", () => {
    renderLayout({ current: "people", refuseNext: () => undefined });
    const next = screen.getByRole("button", { name: /^next:/i });
    expect(next).toBeEnabled();
    expect(next).not.toHaveAttribute("title");
  });
});

// M3: the shell walks stepOrder(status), not the full contract — a filtered-out
// conditional demo is neither counted in "Step N of M" nor stepped through.
describe("order — the walked steps, not the whole contract", () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 });

  it("counts and steps through only the given order", async () => {
    const onSelect = vi.fn();
    const order: SetupStepId[] = ["environment", "corp_network", "integrations", "sealed-box", "review"];
    renderLayout({ current: "sealed-box", order, onSelect });
    expect(screen.getByText("Step 4 of 5")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^next: review$/i }));
    expect(onSelect).toHaveBeenCalledWith("review");
    await user.click(screen.getByRole("button", { name: /^back$/i }));
    expect(onSelect).toHaveBeenCalledWith("integrations");
  });

  // #213 — the honest "N optional setup steps follow" subline, live-derived
  // by the caller (steps.ts's optionalStepCounts) rather than hand-kept here
  // — absent renders the bare Step-number line, so callers that don't pass it
  // (most of this file's other tests) are unaffected.
  it("renders the requiredSummary subline on a required (in-order) step, and omits it when absent", () => {
    const order: SetupStepId[] = ["environment", "corp_network", "integrations", "review"];
    const { rerender } = renderLayout({ current: "environment", order });
    expect(
      screen.queryByText(/Required before a run can launch\./),
    ).not.toBeInTheDocument();
    rerender(
      <SetupLayout
        current="environment"
        rail={<div>rail</div>}
        checking={false}
        lastCheckedLabel="just now"
        onRecheck={vi.fn()}
        onSelect={vi.fn()}
        onFinish={vi.fn()}
        operator
        order={order}
        requiredSummary={{ config: 3 }}
      >
        <div>step body</div>
      </SetupLayout>,
    );
    expect(
      screen.getByText("Required before a run can launch. 3 optional setup steps follow."),
    ).toBeInTheDocument();
  });

  // #213: `current` not being in `order` at all is now the STEADY state for
  // any of the ~19 optional/demo steps (order is REQUIRED_STEPS in real
  // usage) — it renders "Optional", never "Step 0 of M" or a clamped "Step 1".
  it("a current step not in order renders 'Optional', never a Step-number line", () => {
    const order: SetupStepId[] = ["environment", "corp_network", "integrations", "review"];
    renderLayout({ current: "sealed-box", order });
    // Two "Optional" texts now: the eyebrow line this test is pinning, and
    // the unrelated heading's StatusChip badge (sealed-box is itself an
    // OPTIONAL_STEPS member) — the subline underneath is the unique tell.
    expect(screen.getAllByText("Optional").length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("Not required before a run can launch.")).toBeInTheDocument();
    expect(screen.queryByText("Step 0 of 4")).not.toBeInTheDocument();
    expect(screen.queryByText(/^Step \d+ of 4$/)).not.toBeInTheDocument();
  });

  // The optional-step footer returns to the required walk (decision #3) —
  // the LAST member of `order` — rather than stepping through whatever comes
  // after it in some other sequence.
  it("an optional step's footer offers 'Back to required steps' / 'Done with this one', both targeting the last required step", async () => {
    const onSelect = vi.fn();
    const order: SetupStepId[] = ["environment", "corp_network", "integrations", "review"];
    renderLayout({ current: "sealed-box", order, onSelect });
    expect(screen.queryByRole("button", { name: /^back$/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^next:/i })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^back to required steps$/i }));
    expect(onSelect).toHaveBeenCalledWith("review");
    onSelect.mockClear();
    await user.click(screen.getByRole("button", { name: /^done with this one$/i }));
    expect(onSelect).toHaveBeenCalledWith("review");
  });

  it("an optional step's 'Done with this one' and 'Back to required steps' are disabled, with the refusal as visible text — not a title", () => {
    const order: SetupStepId[] = ["environment", "corp_network", "integrations", "review"];
    renderLayout({
      current: "sealed-box",
      order,
      refuseNext: (next) => (next === "review" ? "Prove network access first." : undefined),
    });
    const done = screen.getByRole("button", { name: /^done with this one$/i });
    expect(done).toBeDisabled();
    expect(done).not.toHaveAttribute("title");
    expect(screen.getByText("Prove network access first.")).toBeInTheDocument();
    // "Back to required steps" makes the same move, so it is refused for the same reason (#2578):
    // a live button that does nothing is a dead click.
    expect(screen.getByRole("button", { name: /^back to required steps$/i })).toBeDisabled();
  });
});

describe("Optional chip — set-exact across every step", () => {
  for (const step of STEP_ORDER) {
    it(`${OPTIONAL_STEPS.has(step) ? "shows" : "hides"} the Optional chip on ${step}`, () => {
      renderLayout({ current: step });
      const heading = screen.getByRole("heading", { level: 2 });
      const row = heading.parentElement?.textContent ?? "";
      if (OPTIONAL_STEPS.has(step)) {
        expect(row).toMatch(/Optional/);
      } else {
        expect(row).not.toMatch(/Optional/);
      }
      cleanup();
    });
  }
});
