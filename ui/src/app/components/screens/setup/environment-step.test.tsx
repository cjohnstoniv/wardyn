/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { SetupStatus } from "../../../lib/types";
import { EnvironmentStep, recommendedTier } from "./environment-step";
import {
  CONFINEMENT_CONSTANT_NOTE,
  CC_MATRIX_ROWS,
  CC_MATRIX_WHERE,
  CC_META,
} from "../../wardyn/cc-meta";
import { BTN, RESIDUAL_PREFIX, STATUS_LABEL } from "../../wardyn/copy";
import { CC_ORDER } from "../../../lib/types";
import { baseStatus as sharedBaseStatus } from "../../../lib/test-fixtures";
import { TIER_GUIDES } from "./setup-guide";

// Only the fields EnvironmentStep reads (runner + platform) carry meaning; the
// rest satisfy the type. CC1 + CC2 live, KVM-capable host so CC3 is "needs
// setup" (not incompatible). This suite's own pin is empty `providers`.
function baseStatus(overrides: Partial<SetupStatus> = {}): SetupStatus {
  return sharedBaseStatus({ providers: [], ...overrides });
}

// Disabled radios/buttons (#5) mean default pointerEventsCheck now passes — a
// click on a disabled control simply no-ops instead of tripping the guard.
const user = userEvent.setup();

function renderStep(props: Partial<React.ComponentProps<typeof EnvironmentStep>> = {}) {
  const onSelect = vi.fn();
  const utils = render(
    <EnvironmentStep
      status={props.status ?? baseStatus()}
      selected={props.selected ?? null}
      onSelect={props.onSelect ?? onSelect}
      recheckToken={props.recheckToken}
      rechecking={props.rechecking}
    />,
  );
  return { onSelect: props.onSelect ?? onSelect, ...utils };
}

describe("EnvironmentStep — matrix-as-picker", () => {
  // The tier table scrolls sideways inside the content column, which is the viewport minus the sidebar and the
  // rail. Sized from its content (a 160px label column and three 160px tiers), it fits from a narrower window.
  it("sizes the tier table from its content: a 160px label column and a 640px floor", () => {
    renderStep();
    const table = screen.getByRole("radiogroup", { name: "Barrier tier" }).querySelector("table")!;
    expect(table.className).toContain("min-w-[640px]");
    expect(table.className).not.toContain("min-w-[720px]");
    expect(table.querySelector("th")!.className).toContain("w-[160px]");
  });

  it("(1) renders a radiogroup with three tier radios named Fence/Wall/Vault", () => {
    renderStep();
    expect(screen.getByRole("radiogroup", { name: "Barrier tier" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Fence/ })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Wall/ })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Vault/ })).toBeInTheDocument();
    expect(screen.getAllByRole("radio")).toHaveLength(3);
  });

  it("never claims the pick is saved: nothing persists it, New Run resolves its own default (#2574)", () => {
    renderStep();
    expect(screen.queryByText(/saved in this browser|save it in this browser/i)).not.toBeInTheDocument();
    expect(screen.getByText(/new runs default to the strongest barrier installed here/i)).toBeInTheDocument();
  });

  it("(2a) selecting a column by click calls onSelect with its wire class", async () => {
    const { onSelect } = renderStep();
    await user.click(screen.getByRole("radio", { name: /Wall/ }));
    expect(onSelect).toHaveBeenCalledWith("CC2");
  });

  it("(2b) selecting via keyboard (focus + Enter) calls onSelect", async () => {
    const { onSelect } = renderStep();
    const wall = screen.getByRole("radio", { name: /Wall/ });
    wall.focus();
    await user.keyboard("{Enter}");
    expect(onSelect).toHaveBeenCalledWith("CC2");
  });

  it("(2c) aria-checked follows the selected prop", () => {
    renderStep({ selected: "CC2" });
    expect(screen.getByRole("radio", { name: /Wall/ })).toHaveAttribute("aria-checked", "true");
    expect(screen.getByRole("radio", { name: /Fence/ })).toHaveAttribute("aria-checked", "false");
    expect(screen.getByRole("radio", { name: /Vault/ })).toHaveAttribute("aria-checked", "false");
  });

  it("(3) an unavailable tier radio is disabled and never selects", async () => {
    const { onSelect } = renderStep();
    const vault = screen.getByRole("radio", { name: /Vault/ });
    expect(vault).toBeDisabled();
    await user.click(vault);
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("(4) clicking a selectable column's body cell selects it", async () => {
    const { onSelect } = renderStep();
    // The Wall column's Mechanism cell — clicking anywhere in the column selects.
    await user.click(screen.getByText(/gVisor userspace kernel intercepts syscalls/));
    expect(onSelect).toHaveBeenCalledWith("CC2");
  });

  // A click on the radio that is already checked still reports the pick: the setup screen reads an explicit click
  // as a pin over the resolved default.
  it("a click on the already-checked radio still calls onSelect, once", async () => {
    const { onSelect } = renderStep({ selected: "CC2" });
    await user.click(screen.getByRole("radio", { name: /Wall/ }));
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(onSelect).toHaveBeenCalledWith("CC2");
  });

  // The group holds a button that is not a radio (Show setup command, in the Wall column). Tab and Shift+Tab walk
  // the page in DOM order: the checked radio is the one radio stop, and the button is reached from it and back.
  it("keeps Tab and Shift+Tab in DOM order around a setup button inside the group", async () => {
    const status = baseStatus({ runner: { driver: "docker", confinement_classes: ["CC1", "CC3"] } });
    const onSelect = vi.fn();
    render(
      <>
        <button type="button">before</button>
        <EnvironmentStep status={status} selected="CC3" onSelect={onSelect} />
        <button type="button">after</button>
      </>,
    );
    const setup = screen.getByRole("button", { name: BTN.showSetupCommand });
    const vault = screen.getByRole("radio", { name: /Vault/ });
    screen.getByRole("button", { name: "before" }).focus();
    // Forward: the setup button sits before Vault in the DOM, so it comes first; then the checked radio.
    await user.tab();
    expect(setup).toHaveFocus();
    await user.tab();
    expect(vault).toHaveFocus();
    await user.tab();
    expect(screen.getByRole("button", { name: "after" })).toHaveFocus();
    // Backward: the same stops in reverse, and the group is left.
    await user.tab({ shift: true });
    expect(vault).toHaveFocus();
    await user.tab({ shift: true });
    expect(setup).toHaveFocus();
    await user.tab({ shift: true });
    expect(screen.getByRole("button", { name: "before" })).toHaveFocus();
  });

  it("(5) Show setup command reveals the command; a re-check then shows still-not-detected", async () => {
    // Only CC2 is needs-setup here (CC3 is incompatible with no KVM), so there is
    // exactly one Show-setup-command button to drive.
    const status = baseStatus({
      runner: { driver: "docker", confinement_classes: ["CC1"] },
      platform: { os: "linux", wsl: false, kvm: false },
    });
    const { rerender } = renderStep({ status, recheckToken: 0 });

    // ui-setup-1's manualSteps disclosure also mentions "wardyn setup wall" in
    // prose, so scope the command assertion to the <code> element it's the
    // literal command of.
    expect(screen.queryByText(/wardyn setup wall/, { selector: "code" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: BTN.showSetupCommand }));
    expect(screen.getByText(/wardyn setup wall/, { selector: "code" })).toBeInTheDocument();
    expect(screen.queryByText(/Still not detected/)).not.toBeInTheDocument();

    // A completed host re-check bumps the token while the panel is open.
    rerender(
      <EnvironmentStep
        status={status}
        selected={null}
        onSelect={vi.fn()}
        recheckToken={1}
      />,
    );
    expect(screen.getByText(/Still not detected/)).toBeInTheDocument();
  });

  it("(5b) the revealed command panel also renders the guide's docNote and manualSteps disclosure", async () => {
    const status = baseStatus({
      runner: { driver: "docker", confinement_classes: ["CC1"] },
      platform: { os: "linux", wsl: false, kvm: false },
    });
    renderStep({ status });
    await user.click(screen.getByRole("button", { name: BTN.showSetupCommand }));

    const guide = TIER_GUIDES.CC2!;
    expect(screen.getByText(guide.docNote!)).toBeInTheDocument();

    const details = screen.getByText("Manual steps").closest("details")!;
    expect(details).toBeInTheDocument();
    for (const step of guide.manualSteps!) {
      expect(within(details).getByText(step)).toBeInTheDocument();
    }
  });

  it("(6) a KVM-less host marks Vault incompatible with the concrete /dev/kvm reason", () => {
    const status = baseStatus({ platform: { os: "linux", wsl: false, kvm: false } });
    renderStep({ status });
    // Phrase unique to the incompatible-reason paragraph (the CC3 mechanism row
    // also mentions /dev/kvm, so match the reason's own wording).
    expect(screen.getByText(/doesn't expose \/dev\/kvm/)).toBeInTheDocument();
    expect(screen.getByText(STATUS_LABEL.incompatible)).toBeInTheDocument();
  });

  it("(7) a ready tier shows the substrate it runs as", () => {
    renderStep();
    // Both live tiers (CC1, CC2) show their substrate; the exact runtime is unique.
    expect(screen.getAllByText(/Running here as/)).toHaveLength(2);
    expect(screen.getByText("oci/runc")).toBeInTheDocument();
    expect(screen.getByText("oci/runsc")).toBeInTheDocument();
  });

  it("(8) the every-tier constant note appears exactly once", () => {
    renderStep();
    expect(
      screen.getAllByText(
        /Whatever the barrier, every run still gets Wardyn's egress filtering/,
      ),
    ).toHaveLength(1);
    // Sanity: the reused verbatim string is the one being rendered.
    expect(CONFINEMENT_CONSTANT_NOTE).toMatch(/every run still gets Wardyn's egress filtering/);
  });

  it("(9) no runner: shows the danger card and still renders all three tier names", () => {
    const status = baseStatus({ runner: { driver: "none", confinement_classes: [] } });
    renderStep({ status });
    expect(screen.getByText(/No sandbox runner/)).toBeInTheDocument();
    expect(screen.getAllByRole("radio")).toHaveLength(3);
    // The three friendly names still render inside the read-only matrix.
    const group = screen.getByRole("radiogroup", { name: "Barrier tier" });
    expect(within(group).getByText("Fence")).toBeInTheDocument();
    expect(within(group).getByText("Wall")).toBeInTheDocument();
    expect(within(group).getByText("Vault")).toBeInTheDocument();
  });

  // #2875, #2877: the danger icon keeps its size in a narrow flex row, and both build flags read as commands.
  it("(9b) no runner without a driver: the icon cannot shrink and both flags are mono", () => {
    renderStep({ status: baseStatus({ runner: { driver: "none", confinement_classes: [] } }) });
    const card = screen.getByText(/No sandbox runner/).closest("div.rounded-xl") as HTMLElement;
    expect(card.querySelector("svg")).toHaveClass("shrink-0");
    expect(within(card).getByText("-runner docker")).toHaveClass("font-mono");
    expect(within(card).getByText("-tags docker")).toHaveClass("font-mono");
  });

  it("(10) exactly one Recommended chip renders, tone=neutral (CONSOLE-RULES §2 — a recommendation is not an action)", () => {
    const status = baseStatus({ platform: { os: "linux", wsl: false, kvm: false } });
    renderStep({ status });
    const chips = screen.getAllByText("Recommended");
    expect(chips).toHaveLength(1);
    expect(chips[0]).toHaveClass("border-border");
    expect(chips[0]).not.toHaveClass("border-primary/25");
  });

  // #213 — the recommendation is the strongest INSTALLED barrier, and the
  // note under the matrix says what's stronger and not yet set up.
  it("names the stronger, not-yet-installed tiers under the matrix", () => {
    // ticket: R2
    renderStep(); // default fixture: CC1+CC2 installed, kvm true
    expect(
      screen.getByText(
        "Recommended is the strongest barrier installed on this host. Vault is stronger and each needs a one-time setup step.",
      ),
    ).toBeInTheDocument();
  });

  // #510-F9 — two stronger tiers left to name pluralises correctly ("are"),
  // unlike the single-tier R2 case above ("is").
  it("(R2b) pluralises the note when TWO stronger tiers remain", () => {
    const status = baseStatus({ runner: { driver: "docker", confinement_classes: ["CC1"] } });
    renderStep({ status });
    expect(
      screen.getByText(
        "Recommended is the strongest barrier installed on this host. Wall and Vault are stronger and each needs a one-time setup step.",
      ),
    ).toBeInTheDocument();
  });

  // #213 — the host-reports-nothing case: no chip at all, and the note says
  // why instead of silently omitting Recommended.
  it("a host reporting no barrier gets no Recommended chip and the honest 'nothing to recommend' note", () => {
    // ticket: R3
    const status = baseStatus({ runner: { driver: "docker", confinement_classes: [] } });
    renderStep({ status });
    expect(screen.queryByText("Recommended")).not.toBeInTheDocument();
    expect(
      screen.getByText(
        "Nothing is recommended while the host reports no barrier. Wardyn recommends what it can see, not what the operating system suggests.",
      ),
    ).toBeInTheDocument();
  });

  // Honesty invariants (delete-the-row must fail the suite)
  it("the permanent Doesn't-stop row renders RESIDUAL_PREFIX + each tier's residual", () => {
    // ticket: H1
    renderStep();
    expect(screen.getByText(RESIDUAL_PREFIX)).toBeInTheDocument();
    for (const cc of ["CC1", "CC2", "CC3"] as const) {
      expect(screen.getByText(CC_META[cc].doesntProtect)).toBeInTheDocument();
    }
  });

  it("a caveat matrix cell's title === RESIDUAL_PREFIX + its tier's residual", () => {
    // ticket: H2
    renderStep();
    // CC2 carries caveat marks (kernel-exploit + full-break-in rows). Its cell
    // title must reuse the residual copy verbatim — no re-authored risk wording.
    const expected = `${RESIDUAL_PREFIX} ${CC_META.CC2.doesntProtect}`;
    const caveats = screen.getAllByLabelText("Yes, with caveat");
    expect(caveats.some((el) => el.getAttribute("title") === expected)).toBe(true);
  });

  // Data-drift guard: this step is the ONLY render site of CC_MATRIX_ROWS, so
  // a row added to — or regraded in — cc-meta.ts must show up here or nowhere
  // at all. Tone is counted off the three graded-cell aria-labels rather than
  // the CSS classes, since the rest of the step carries success/warning tones
  // too.
  it("renders every CC_MATRIX_ROWS label + where-it-runs cell, graded from the data", () => {
    // ticket: H3
    renderStep();
    for (const row of CC_MATRIX_ROWS) {
      expect(screen.getByText(row.label)).toBeInTheDocument();
    }
    expect(screen.getByText(CC_MATRIX_WHERE.label)).toBeInTheDocument();
    for (const cc of CC_ORDER) {
      expect(screen.getByText(CC_MATRIX_WHERE.cells[cc])).toBeInTheDocument();
    }
    const want = { yes: 0, caveat: 0, no: 0 };
    for (const row of CC_MATRIX_ROWS) {
      for (const cc of CC_ORDER) want[row.cells[cc]]++;
    }
    expect({
      yes: screen.getAllByLabelText("Yes").length,
      caveat: screen.getAllByLabelText("Yes, with caveat").length,
      no: screen.getAllByLabelText("No").length,
    }).toEqual(want);
  });

  // recommendedTier helper (exported for tests only)
  it("recommendedTier picks the strongest INSTALLED tier, never inferred from hardware or the OS", () => {
    // ticket: R1
    // Default fixture: CC1+CC2 installed, CC3 not — CC2 is recommended even
    // though this host is kvm-capable (kvm:true) and could in principle run
    // Vault: #213's whole point is that "could run it" is not "recommended".
    expect(recommendedTier(baseStatus())).toBe("CC2");
    // A kvm-less host with the SAME installed classes recommends the same
    // CC2 — kvm no longer plays into the recommendation at all.
    expect(recommendedTier(baseStatus({ platform: { os: "linux", wsl: false, kvm: false } }))).toBe("CC2");
    // Vault installed (whatever the OS/kvm probe says) is recommended outright.
    expect(
      recommendedTier(
        baseStatus({
          runner: { driver: "docker", confinement_classes: ["CC1", "CC2", "CC3"] },
          platform: { os: "linux", wsl: false, kvm: false },
        }),
      ),
    ).toBe("CC3");
    // The host-reports-nothing case (#213's explicit coverage requirement):
    // nothing is recommended, full stop — never a fallback guess.
    expect(recommendedTier(baseStatus({ runner: { driver: "docker", confinement_classes: [] } }))).toBeNull();
  });

  // #11 additions
  it("(11a) clicking a NON-selectable column's body cell does NOT call onSelect", async () => {
    const { onSelect } = renderStep(); // CC3 is needs-setup here (not ready) ⇒ unselectable
    await user.click(screen.getByText(/Kata microVM/)); // the Vault Mechanism cell
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("(11b) no runner: all three tier radios render disabled", () => {
    const status = baseStatus({ runner: { driver: "none", confinement_classes: [] } });
    renderStep({ status });
    for (const radio of screen.getAllByRole("radio")) {
      expect(radio).toBeDisabled();
    }
  });

  // #2839/#2840: the read-only matrix is not dimmed to illegibility, shows no
  // selection, and its scroller contains the sr-only labels (no sideways page).
  it("(11b2) no runner: the matrix is readable, nothing looks selected, the scroller is positioned", () => {
    const status = baseStatus({ runner: { driver: "none", confinement_classes: [] } });
    renderStep({ status, selected: "CC1" });
    const group = screen.getByRole("radiogroup", { name: "Barrier tier" });
    expect(group.className).toContain("relative");
    expect(group.className).not.toContain("opacity-60");
    expect(group.className).not.toContain("pointer-events-none");
    for (const radio of screen.getAllByRole("radio")) {
      expect(radio).toHaveAttribute("aria-checked", "false");
    }
    expect(group.querySelector(".border-primary")).toBeNull();
  });

  it("(11c) ArrowRight moves selection to the next selectable tier (Fence → Wall)", async () => {
    const { onSelect } = renderStep();
    screen.getByRole("radio", { name: /Fence/ }).focus();
    // Held, because Radix moves focus on a timer and only checks while the arrow is still down.
    await user.keyboard("{ArrowRight>}");
    await waitFor(() => expect(onSelect).toHaveBeenCalledWith("CC2"));
    await user.keyboard("{/ArrowRight}");
  });

  it("(11c-wrap) ArrowRight from Wall wraps past disabled Vault back to Fence", async () => {
    // Default fixture: CC1+CC2 selectable, CC3 needs-setup (kvm:true, so NOT
    // hardware-incompatible) and therefore unselectable — the wrap must SKIP
    // Vault and land on Fence.
    const { onSelect } = renderStep();
    screen.getByRole("radio", { name: /Wall/ }).focus();
    await user.keyboard("{ArrowRight>}");
    await waitFor(() => expect(onSelect).toHaveBeenCalledWith("CC1"));
    await user.keyboard("{/ArrowRight}");
  });

  it("radio click fires onSelect exactly once (no th-bubble double-fire)", async () => {
    const { onSelect } = renderStep();
    await user.click(screen.getByRole("radio", { name: /Wall/ }));
    expect(onSelect).toHaveBeenCalledTimes(1);
  });

  it("(11d) rechecking shows Checking… chips and hides the Still-not-detected line", async () => {
    const status = baseStatus({
      runner: { driver: "docker", confinement_classes: ["CC1"] },
      platform: { os: "linux", wsl: false, kvm: false },
    });
    // Reveal the command, bump the token, then flip rechecking on: the still-not-
    // detected line must yield to the in-flight "Checking…" state.
    const { rerender } = renderStep({ status, recheckToken: 0 });
    await user.click(screen.getByRole("button", { name: BTN.showSetupCommand }));
    rerender(
      <EnvironmentStep
        status={status}
        selected={null}
        onSelect={vi.fn()}
        recheckToken={1}
        rechecking
      />,
    );
    expect(screen.queryByText(/Still not detected/)).not.toBeInTheDocument();
    expect(screen.getAllByText(/Checking/).length).toBeGreaterThan(0);
  });

  // HIGH-4: a member's redacted runner is Driver:"" (the Go zero value, not
  // the "none" sentinel) — must read identically to "none", not fall through
  // to the wrong ("start the Docker daemon") fix text.
  it("an empty driver string reads as no-driver, with the -runner docker fix (not the daemon fix)", () => {
    // ticket: HIGH-4
    const status = baseStatus({ runner: { driver: "", confinement_classes: [] } });
    renderStep({ status });
    expect(screen.getByText(/No sandbox runner/)).toBeInTheDocument();
    expect(screen.getByText(/-runner docker/)).toBeInTheDocument();
    expect(screen.queryByText(/start the Docker daemon/)).not.toBeInTheDocument();
  });

  it("a Kubernetes install with no classes gets the chart fix, not the Docker daemon fix", () => {
    const status = baseStatus({ runner: { driver: "k8s", confinement_classes: [] } });
    renderStep({ status });
    expect(screen.getByText(/No sandbox runner/)).toBeInTheDocument();
    expect(screen.getByText(/k8s\.runtimeClasses settings/)).toBeInTheDocument();
    expect(screen.queryByText(/start the Docker daemon/)).not.toBeInTheDocument();
  });

  // X3-F1: the HIGH-4 fold above is right only when the classes list is ALSO
  // empty. A member's redacted body carries Driver:"" WITH the real
  // confinement_classes, so folding "" into no-driver read a hidden runner as
  // an absent one: the red "No sandbox runner" card, an operator-only fix they
  // cannot run, and — the third symptom — a dead picker, because `selectable`
  // is gated on the same `noRunner`. Unknown, not broken.
  it("an empty driver WITH live classes is unknown, not absent: no card, picker still selectable", async () => {
    // ticket: X3-F1
    const status = baseStatus({ runner: { driver: "", confinement_classes: ["CC1", "CC2"] } });
    const { onSelect } = renderStep({ status });
    expect(screen.queryByText(/No sandbox runner/)).not.toBeInTheDocument();
    expect(screen.queryByText(/-runner docker/)).not.toBeInTheDocument();
    const wall = screen.getByRole("radio", { name: /Wall/ });
    expect(wall).not.toBeDisabled();
    await user.click(wall);
    expect(onSelect).toHaveBeenCalledWith("CC2");
  });

  // The OTHER leg of the narrowed predicate. "none" is the runner's own
  // sentinel — a deliberate answer, not a withheld one — so it stays no-driver
  // whatever the classes say. Without this case the predicate could be
  // simplified to `classes.length === 0` alone and every other pin here would
  // still pass.
  it('an explicit "none" driver keeps the card even with classes present', () => {
    // ticket: X3-F1
    renderStep({ status: baseStatus({ runner: { driver: "none", confinement_classes: ["CC1"] } }) });
    expect(screen.getByText(/No sandbox runner/)).toBeInTheDocument();
    expect(screen.getByText(/-runner docker/)).toBeInTheDocument();
  });
});

// k8s variant rows — Runner/Egress containment/Confinement classes/Agent
// images. Absent entirely on a non-k8s driver; the tier matrix itself is
// unaffected either way (same builder, k8s-shaped status data).
describe("EnvironmentStep — k8s rows (prompt-v4)", () => {
  function k8sStatus(overrides: Partial<SetupStatus> = {}): SetupStatus {
    return baseStatus({
      runner: { driver: "k8s", confinement_classes: ["CC1"], confinement_substrates: { CC1: "k8s/(default)" } },
      checks: [{ id: "agent_image", label: "Agent image toolchains", status: "info", detail: "Configured claude-code agent image: ghcr.io/x" }],
      ...overrides,
    });
  }

  it("absent on a docker driver", () => {
    renderStep({ status: baseStatus() });
    expect(screen.queryByLabelText("Kubernetes environment")).not.toBeInTheDocument();
  });

  it("renders Runner/Egress containment/Confinement classes/Agent images on a k8s driver", () => {
    renderStep({
      status: k8sStatus({
        checks: [
          {
            id: "k8s_egress_containment",
            label: "Egress containment",
            status: "ok",
            detail: "Enforcing · NetworkPolicy (the boot-time canary proved a deny-all policy actually blocks egress).",
          },
          { id: "agent_image", label: "Agent image toolchains", status: "info", detail: "Configured claude-code agent image: ghcr.io/x" },
        ],
      }),
    });
    const panel = screen.getByLabelText("Kubernetes environment");
    expect(within(panel).getByText("Runner")).toBeInTheDocument();
    expect(within(panel).getByText("Kubernetes")).toBeInTheDocument();
    expect(within(panel).getByText("Egress containment")).toBeInTheDocument();
    expect(within(panel).getByText(/Enforcing · NetworkPolicy/)).toBeInTheDocument();
    expect(within(panel).getByText("Confinement classes")).toBeInTheDocument();
    expect(within(panel).getByText(/CC1 \(k8s\/\(default\)\)/)).toBeInTheDocument();
    expect(within(panel).getByText("Agent image toolchains")).toBeInTheDocument();
  });

  it("shows the several-replicas row under Runner when the server sends it, and none otherwise", () => {
    renderStep({
      status: k8sStatus({
        checks: [
          {
            id: "registered_runners_ha",
            label: "Runners with several replicas",
            status: "warn",
            detail:
              "Runners connect to one server replica. A launch, terminal or revive that another replica serves finds the runner offline. Keep one replica while you use runners.",
          },
        ],
      }),
    });
    const rows = within(screen.getByLabelText("Kubernetes environment")).getAllByRole("listitem");
    expect(rows[0]).toHaveTextContent("RunnerKubernetes");
    expect(rows[1].textContent).toBe(
      "Runners with several replicasRunners connect to one server replica. A launch, terminal or revive that another replica serves finds the runner offline. Keep one replica while you use runners.",
    );
  });

  it("omits the several-replicas row when the server does not send it", () => {
    renderStep({ status: k8sStatus() });
    expect(screen.queryByText("Runners with several replicas")).not.toBeInTheDocument();
  });

  it("Not-enforcing reuses the backend row's exact dual-form fix — never dropped to Enforcing's style", () => {
    renderStep({
      status: k8sStatus({
        checks: [
          {
            id: "k8s_egress_containment",
            label: "Egress containment",
            status: "fail",
            detail: "Not enforcing — the boot-time canary proved this cluster's CNI does not enforce NetworkPolicy.",
            fix: "Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) and fix the cluster's CNI/NetworkPolicy support to restore real confinement.",
          },
        ],
      }),
    });
    const panel = screen.getByLabelText("Kubernetes environment");
    expect(within(panel).getByText(/Not enforcing/)).toBeInTheDocument();
    expect(within(panel).getByText(/helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL/)).toBeInTheDocument();
    // The Enforcing row's own sentence, as the server words it (setup_checks.go): this case's row must not borrow it.
    expect(within(panel).queryByText(/Enforcing · NetworkPolicy \(the boot-time canary proved/)).not.toBeInTheDocument();
  });

  it("Indeterminate (field/row absent despite a k8s driver) never borrows Enforcing's style", () => {
    // No k8s_egress_containment row in checks at all — the honest local fallback.
    renderStep({ status: k8sStatus({ checks: [] }) });
    const panel = screen.getByLabelText("Kubernetes environment");
    expect(within(panel).getByText(/Indeterminate/)).toBeInTheDocument();
    expect(within(panel).queryByText(/^Enforcing/)).not.toBeInTheDocument();
  });

  it("the honest ceiling sentence names what CC2/CC3 need when only CC1 is live", () => {
    renderStep({ status: k8sStatus() }); // confinement_classes: ["CC1"] only
    const panel = screen.getByLabelText("Kubernetes environment");
    expect(within(panel).getByText(/CC2 needs a gVisor RuntimeClass; CC3 needs Kata\./)).toBeInTheDocument();
  });

  it("no ceiling sentence once the cluster maps all three classes", () => {
    renderStep({
      status: k8sStatus({
        runner: {
          driver: "k8s",
          confinement_classes: ["CC1", "CC2", "CC3"],
          confinement_substrates: { CC1: "k8s/(default)", CC2: "k8s/runsc", CC3: "k8s/kata-qemu" },
        },
      }),
    });
    const panel = screen.getByLabelText("Kubernetes environment");
    expect(within(panel).queryByText(/needs a gVisor RuntimeClass/)).not.toBeInTheDocument();
    expect(within(panel).getByText(/CC1 \(k8s\/\(default\)\), CC2 \(k8s\/runsc\), CC3 \(k8s\/kata-qemu\)/)).toBeInTheDocument();
  });

  // The tier matrix's own per-column guidance (below the
  // k8s rows above) must be driver-aware, not docker-shaped regardless of
  // driver — a k8s operator must not see `wardyn setup wall`, "not listed in
  // docker info runtimes", or a KVM-bind-mount /dev/kvm verdict probed on
  // wardynd's own host, none of which apply to a cluster. The real lever is
  // k8s.runtimeClasses, and this step must name it.
  describe("tier-matrix guidance is driver-aware", () => {
    it("a k8s driver's needs-setup column shows the Helm RuntimeClass command, never `wardyn setup wall`", async () => {
      // CC1+CC3 live so CC2 is the ONLY needs-setup column — isolates the
      // Show-setup-command button the same way the incompatible test below does.
      renderStep({
        status: k8sStatus({
          runner: { driver: "k8s", confinement_classes: ["CC1", "CC3"], confinement_substrates: { CC1: "k8s/(default)", CC3: "k8s/kata-qemu" } },
        }),
      });
      await user.click(screen.getByRole("button", { name: BTN.showSetupCommand }));
      expect(screen.queryByText(/wardyn setup wall/)).not.toBeInTheDocument();
      expect(screen.getByText(/k8s\.runtimeClasses\.CC2/)).toBeInTheDocument();
    });

    it("a k8s driver's still-not-detected line is RuntimeClass-shaped, never `docker info`", async () => {
      const status = k8sStatus({
        runner: { driver: "k8s", confinement_classes: ["CC1", "CC3"], confinement_substrates: { CC1: "k8s/(default)", CC3: "k8s/kata-qemu" } },
      });
      const { rerender } = renderStep({ status, recheckToken: 0 });
      await user.click(screen.getByRole("button", { name: BTN.showSetupCommand }));
      rerender(<EnvironmentStep status={status} selected={null} onSelect={vi.fn()} recheckToken={1} />);
      expect(screen.queryByText(/docker info/)).not.toBeInTheDocument();
      expect(screen.getByText(/no RuntimeClass is pinned to CC2/)).toBeInTheDocument();
    });

    it("a KVM-less k8s cluster never marks Vault 'Incompatible here' — a docker host's own /dev/kvm probe says nothing about cluster nodes", () => {
      // CC2 also live so CC3 is the ONLY needs-setup/incompatible column —
      // isolates the assertion to Vault specifically.
      renderStep({
        status: k8sStatus({
          runner: { driver: "k8s", confinement_classes: ["CC1", "CC2"], confinement_substrates: { CC1: "k8s/(default)", CC2: "k8s/runsc" } },
          platform: { os: "linux", wsl: false, kvm: false },
        }),
      });
      expect(screen.queryByText(STATUS_LABEL.incompatible)).not.toBeInTheDocument();
      expect(screen.queryByText(/doesn't expose \/dev\/kvm/)).not.toBeInTheDocument();
      const vault = screen.getByRole("radio", { name: /Vault/ });
      expect(within(vault.closest("th")!).getByRole("button", { name: BTN.showSetupCommand })).toBeInTheDocument();
    });
  });
});
