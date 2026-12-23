/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import {
  RunStateBadge,
  ConfinementChip,
  AutonomyChip,
  ActorTypeChip,
  OutcomeBadge,
  ApprovalKindChip,
  ApprovalStateBadge,
} from "./primitives";
import type {
  RunState,
  ConfinementClass,
  ActorType,
  Outcome,
  ApprovalKind,
  ApprovalState,
} from "../../lib/types";
import { AgentBadge, Chip } from "./primitives";
import type { AutonomyLevel } from "../../lib/api/governance";
import { AUTONOMY_META, AUTONOMY_NO_CAP_LABEL } from "./autonomy-meta";

// Regression for the COMPLETED-state cluster + the "enum badges crash on
// unmapped wire values" HIGH finding. Before the fix, a backend value the UI
// did not know about (e.g. COMPLETED) made `meta[value]` undefined and
// dereferencing it threw inside render, blanking the whole console. These tests
// assert (1) COMPLETED renders, and (2) every enum badge degrades to a neutral
// chip showing the raw value instead of throwing.

describe("RunStateBadge", () => {
  it("renders the COMPLETED state", () => {
    render(<RunStateBadge state="COMPLETED" />);
    expect(screen.getByText("Completed")).toBeInTheDocument();
  });

  it("renders the QUEUED state as Queued, not as the raw value", () => {
    render(<RunStateBadge state="QUEUED" />);
    expect(screen.getByText("Queued")).toBeInTheDocument();
  });

  it("says a state in another word when given one, keeping the state's tone", () => {
    render(<RunStateBadge state="QUEUED" word="Scheduled" />);
    expect(screen.getByText("Scheduled")).toBeInTheDocument();
    expect(screen.queryByText("Queued")).toBeNull();
  });

  it("renders PAUSED as Paused, not as the raw value", () => {
    render(<RunStateBadge state="PAUSED" />);
    expect(screen.getByText("Paused")).toBeInTheDocument();
  });

  it("renders a known state", () => {
    render(<RunStateBadge state="RUNNING" />);
    expect(screen.getByText("Running")).toBeInTheDocument();
  });

  // CONSOLE-RULES §5: solid saturated red is KILLED's reserved treatment and it
  // does not survive as bare text, so the label variant — which drops the pill
  // everywhere else, for the board card's row 2 — keeps the chip for this one
  // state. Nothing pinned that carve-out.
  it("the label variant drops the pill, except for KILLED", () => {
    const killed = render(<RunStateBadge state="KILLED" variant="label" />);
    expect(screen.getByText("Killed")).toBeInTheDocument();
    expect(killed.container.querySelector(".bg-danger")).not.toBeNull();
    killed.unmount();

    // FAILED is danger too, but not solid — it renders as the bare word.
    const failed = render(<RunStateBadge state="FAILED" variant="label" />);
    expect(screen.getByText("Failed")).toBeInTheDocument();
    expect(failed.container.querySelector(".bg-danger")).toBeNull();
  });

  it("does not throw on an unknown state and shows the raw value", () => {
    const unknown = "SOME_FUTURE_STATE" as RunState;
    expect(() => render(<RunStateBadge state={unknown} />)).not.toThrow();
    expect(screen.getByText("SOME_FUTURE_STATE")).toBeInTheDocument();
  });
});

describe("fail-soft enum badges", () => {
  it("ConfinementChip tolerates an unknown class", () => {
    expect(() =>
      render(<ConfinementChip value={"CC9" as ConfinementClass} />),
    ).not.toThrow();
    expect(screen.getByText("CC9")).toBeInTheDocument();
  });

  it("ActorTypeChip tolerates an unknown actor", () => {
    expect(() => render(<ActorTypeChip type={"robot" as ActorType} />)).not.toThrow();
    expect(screen.getByText("robot")).toBeInTheDocument();
  });

  it("OutcomeBadge tolerates an unknown outcome", () => {
    expect(() => render(<OutcomeBadge outcome={"weird" as Outcome} />)).not.toThrow();
    expect(screen.getByText("weird")).toBeInTheDocument();
  });

  it("ApprovalKindChip tolerates an unknown kind", () => {
    expect(() =>
      render(<ApprovalKindChip kind={"mystery" as ApprovalKind} />),
    ).not.toThrow();
    expect(screen.getByText("mystery")).toBeInTheDocument();
  });

  it("ApprovalStateBadge tolerates an unknown state", () => {
    expect(() =>
      render(<ApprovalStateBadge state={"PARTIAL" as ApprovalState} />),
    ).not.toThrow();
    // Title-cased rendering of the raw value.
    expect(screen.getByText("Partial")).toBeInTheDocument();
  });
});

// Plan section G: ConfinementChip's tooltip used to fabricate security
// semantics ("Permissive sandbox" / "Scoped credentials + egress filtering" /
// "Hardened: HITL approvals required") that the backend does not tie to the
// confinement class. The hint now comes from the shared, honest
// wardyn/cc-meta.ts (same source New Run's Barrier control and the
// Getting-started/Settings barrier matrix read) — substrate only. These
// tests pin the honest wording and guard against the fabricated strings
// creeping back in.
describe("ConfinementChip tooltip honesty", () => {
  function titleOf(value: ConfinementClass): string {
    const { container } = render(<ConfinementChip value={value} />);
    return container.querySelector("[title]")?.getAttribute("title") ?? "";
  }

  it("CC1 tooltip describes the hardened-runc substrate", () => {
    expect(titleOf("CC1")).toMatch(/runc/i);
  });

  it("CC2 tooltip describes the gVisor substrate", () => {
    expect(titleOf("CC2")).toMatch(/gVisor/i);
  });

  it("CC3 tooltip describes the Kata microVM substrate", () => {
    expect(titleOf("CC3")).toMatch(/kata microVM/i);
  });

  it("no class's tooltip fabricates credential/egress/HITL semantics", () => {
    for (const cc of ["CC1", "CC2", "CC3"] as ConfinementClass[]) {
      const title = titleOf(cc);
      expect(title).not.toMatch(/scoped credentials/i);
      expect(title).not.toMatch(/hitl/i);
      expect(title).not.toMatch(/permissive sandbox/i);
    }
  });

  it("keeps the internal wire class in the tooltip ONLY, never in accessible content", () => {
    // ticket: D4
    const { container } = render(<ConfinementChip value="CC2" />);
    // The tooltip carries the mechanism + internal class for a sighted power-user's hover…
    const title = container.querySelector("[title]")?.getAttribute("title") ?? "";
    expect(title).toMatch(/CC2/);
    // …but the wire code must NEVER reach accessible content — no sr-only twin,
    // no aria-label leak. A screen reader reads the DOM text (the visible label),
    // and getByText / textContent must not surface the internal class or mechanism.
    expect(container.textContent).not.toMatch(/\bCC[123]\b/);
    expect(container.textContent).not.toMatch(/gVisor|runc|Kata/i);
    // The visible barrier label IS the accessible name.
    expect(screen.getByText(/Fence|Wall|Vault/)).toBeInTheDocument();
  });
});

// AutonomyChip (0.8 #93) — the same shape as ConfinementChip: a friendly
// label on the face, the internal wire level (L0-L3) in the tooltip only
// (docs/design/CONSOLE-RULES.md), and always `neutral`-toned because a cap is
// not a run state.
describe("AutonomyChip", () => {
  function titleOf(level: AutonomyLevel | null | undefined): string {
    const { container } = render(<AutonomyChip level={level} />);
    return container.querySelector("[title]")?.getAttribute("title") ?? "";
  }

  it.each(["L0", "L1", "L2", "L3"] as AutonomyLevel[])("renders %s's friendly label, not the wire code", (level) => {
    render(<AutonomyChip level={level} />);
    expect(screen.getByText(AUTONOMY_META[level].label)).toBeInTheDocument();
    expect(screen.queryByText(level)).not.toBeInTheDocument();
  });

  it("keeps the internal wire level in the tooltip ONLY, never in accessible content", () => {
    // ticket: D4
    const title = titleOf("L1");
    expect(title).toMatch(/\bL1\b/);
    expect(title).toMatch(AUTONOMY_META.L1.tagline);
    const { container } = render(<AutonomyChip level="L1" />);
    expect(container.textContent).not.toMatch(/\bL[0-3]\b/);
  });

  it("renders the no-cap label for null/undefined, with an explanatory tooltip", () => {
    render(<AutonomyChip level={null} />);
    expect(screen.getByText(AUTONOMY_NO_CAP_LABEL)).toBeInTheDocument();
    expect(screen.queryByText(/^L[0-3]$/)).not.toBeInTheDocument();
    expect(titleOf(undefined)).toMatch(/no autonomy rubric/i);
  });

  it("tolerates an unknown level rather than throwing", () => {
    expect(() => render(<AutonomyChip level={"L9" as AutonomyLevel} />)).not.toThrow();
    expect(screen.getByText("L9")).toBeInTheDocument();
  });
});

// ui-approvals-2: ApprovalKindChip used to keep its OWN wire-shaped label
// table ("egress-domain", "tool-call") instead of reading copy.ts's
// APPROVAL_KIND_LABEL (via WIRE_TO_COPY) the way approvals.tsx's adjacent
// title/banner already does — so the chip and the human-language title next
// to it disagreed on every row.
describe("ApprovalKindChip — human copy, not a raw wire token", () => {
  it("renders the SAME human labels APPROVAL_KIND_LABEL defines, not the wire enum re-punctuated", () => {
    render(<ApprovalKindChip kind="egress_domain" />);
    expect(screen.getByText("Network egress")).toBeInTheDocument();
    expect(screen.queryByText("egress-domain")).not.toBeInTheDocument();
  });

  it("credential -> 'Credential'", () => {
    render(<ApprovalKindChip kind="credential" />);
    expect(screen.getByText("Credential")).toBeInTheDocument();
  });

  it("tool_call -> 'Tool call', not 'tool-call'", () => {
    render(<ApprovalKindChip kind="tool_call" />);
    expect(screen.getByText("Tool call")).toBeInTheDocument();
    expect(screen.queryByText("tool-call")).not.toBeInTheDocument();
  });
});

describe("AgentBadge — an agent this console has no chip for", () => {
  it("shows the shared generic mark, not its first two letters", () => {
    render(<AgentBadge agent="gemini-cli" />);
    expect(screen.getByText("AG")).toBeInTheDocument();
    expect(screen.queryByText("GE")).not.toBeInTheDocument();
  });
});

// #2590 follow-up: a caller's text-meta must not strip the Chip's own line-height, nor its tone colour.
describe("Chip — a size token beside the base classes", () => {
  it("keeps leading-5 and the tone colour when the caller passes text-meta", () => {
    render(<Chip tone="danger" className="px-1.5 py-0 text-meta">3 deny</Chip>);
    const chip = screen.getByText("3 deny");
    expect(chip).toHaveClass("leading-5", "text-meta", "text-danger");
  });
});
