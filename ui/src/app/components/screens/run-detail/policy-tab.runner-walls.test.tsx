/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's Policy tab and the runner's walls: no change group (the server records no runner cause), only an info chip,
// "This runner's walls", on the first value of each summary row whose fields the runner's walls decided
// (provenance layer runner_walls), in the order the wall preset's chip, the runner's, then an agent's.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import type { RunDetail, RunPolicySpec, RunPolicyView } from "../../../lib/types";

const getPolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { getPolicy: (...a: unknown[]) => getPolicyMock(...a) },
}));
vi.mock("../../wardyn/model-access-context", () => ({
  useShellSetupStatus: () => ({ status: null, refresh: () => undefined }),
}));

import { OperatorProvider } from "../../wardyn/operator-context";
import { PolicyTab } from "./policy-tab";

const CHIP = "This runner's walls";
const RUN = {
  id: "run-1",
  created_at: "2026-09-29T14:00:00Z",
  updated_at: "2026-09-29T14:00:00Z",
  created_by: "dana@acme.example",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "t",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
} as RunDetail;
const RUNNER = { layer: "runner_walls", name: "r-laptop" };

function view(spec: RunPolicySpec, provenance: RunPolicyView["provenance"], over: Partial<RunPolicyView> = {}): RunPolicyView {
  return { run_id: "run-1", state: "recorded", source: { kind: "stored", policy_id: "p1", name: "ci" }, spec, redacted: false, changes: [], complete: true, provenance, ...over };
}

async function show(v: RunPolicyView, run: RunDetail = RUN) {
  getPolicyMock.mockResolvedValue(v);
  render(
    <OperatorProvider operator={false} principal="dana@acme.example">
      <PolicyTab run={run} />
    </OperatorProvider>,
  );
  await screen.findByTestId("run-policy-tab");
}

const summary = () => screen.getByTestId("policy-summary");
// The first value of the summary row with this label, or null when the summary draws no such row.
function firstValue(label: string): HTMLElement | null {
  const dt = within(summary()).queryByText(label, { selector: "dt" });
  return (dt?.nextElementSibling?.querySelector("ul > li") as HTMLElement | null) ?? null;
}
const chipsIn = (el: HTMLElement | null) => ["Wall preset: Sealed", CHIP, "Agent rules: claude-code"].filter((c) => el?.textContent?.includes(c)).sort((a, b) => el!.textContent!.indexOf(a) - el!.textContent!.indexOf(b));

beforeEach(() => {
  cleanup();
  getPolicyMock.mockReset();
});

describe("PolicyTab: the runner's walls chip", () => {
  it("draws it on the Blocked hosts row's first value, and no change group for the runner", async () => {
    await show(view({ denied_domains: ["x.example", "y.example"] } as RunPolicySpec, { denied_domains: RUNNER }));
    const first = firstValue("Blocked hosts");
    expect(first).not.toBeNull();
    expect(within(first!).getByText(CHIP)).toBeInTheDocument();
    expect(first!.textContent).toContain("x.example");
    // Only the row's first value carries it.
    expect(within(summary()).getAllByText(CHIP)).toHaveLength(1);
    // No change group for the runner.
    expect(screen.queryByRole("heading", { name: CHIP })).toBeNull();
  });

  it("draws none when another layer decided the field", async () => {
    await show(view({ denied_domains: ["x.example"] } as RunPolicySpec, { denied_domains: { layer: "personal" } }));
    expect(firstValue("Blocked hosts")).not.toBeNull();
    expect(screen.queryByText(CHIP)).toBeNull();
  });

  it("draws it on the Pushes row's first value for a later server that records push_rules", async () => {
    await show(view({ push_rules: { deny_all: true } } as RunPolicySpec, { push_rules: RUNNER }));
    const first = firstValue("Pushes");
    expect(first).not.toBeNull();
    expect(within(first!).getByText(CHIP)).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: CHIP })).toBeNull();
  });

  it("draws none for the recording floor or a desktop block, which have no summary row", async () => {
    await show(view({ recording: "terminal", desktop: { paste_in: "blocked" } } as unknown as RunPolicySpec, { recording: RUNNER, desktop: RUNNER }));
    expect(screen.queryByText(CHIP)).toBeNull();
    expect(screen.queryByRole("heading", { name: CHIP })).toBeNull();
  });

  it("puts the wall preset's chip, then the runner's, then the agent's on the Pushes row's first value", async () => {
    const sealed = { id: "sealed", name: "Sealed", scope: "builtin" as const, version: 1, narrowed: ["github_capabilities"] };
    await show(
      view(
        { push_rules: { deny_all: true }, github_capabilities: ["code_read"], git_push_any_branch: false } as unknown as RunPolicySpec,
        { github_capabilities: { layer: "wall_preset" }, push_rules: RUNNER, git_push_any_branch: { layer: "agent_rules", name: "claude-code" } },
        { wall_preset: sealed },
      ),
      { ...RUN, wall_preset: sealed } as RunDetail,
    );
    expect(chipsIn(firstValue("Pushes"))).toEqual(["Wall preset: Sealed", CHIP, "Agent rules: claude-code"]);
    expect(screen.queryByRole("heading", { name: CHIP })).toBeNull();
  });
});
