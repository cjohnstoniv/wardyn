/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's Policy tab and the runner's walls: no change group (the server records no runner cause), only a caption,
// "<field label>: changed by this runner's walls.", under the group holding the field's last row (provenance layer
// runner_walls). The server records the last layer to change a whole field, not which value it changed, so no value
// carries a source chip; the per-value "Added at start" marks stay.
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
import { WHY_CARD } from "../../../lib/why-card-copy";
import { POLICY_TAB } from "./policy-tab-copy";

const OLD_CHIP = WHY_CARD.RUNNER_WALLS;
const CAPTION = (label: string) => `${label}: changed by this runner's walls.`;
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
const dtOf = (label: string) => within(summary()).queryByText(label, { selector: "dt" });
// The li of this host (or other value) in the summary row with this label.
const valueOf = (label: string, value: string) => within(dtOf(label)!.nextElementSibling as HTMLElement).getByText(value).closest("li") as HTMLElement;
// The captions under the summary's groups: the `<p>`s that read "<label>: changed by ...".
const captions = () => [...summary().querySelectorAll("p")].map((p) => p.textContent ?? "").filter((t) => t.includes(": changed by "));
// Nothing in any row's values reads as a source: no caption text, no old chip, no info chip but the added mark.
function expectNoSourceOnValues() {
  for (const dd of summary().querySelectorAll("dd")) {
    expect(dd.textContent).not.toContain("changed by");
    expect(dd.textContent).not.toContain(OLD_CHIP);
  }
}

beforeEach(() => {
  cleanup();
  getPolicyMock.mockReset();
});

describe("PolicyTab: the runner's walls caption", () => {
  it("names the runner under the Network group once, outside the list, with the added mark on the added host and no chip on either", async () => {
    await show(
      view({ denied_domains: ["ads.example.net", "tracker.example.org"] } as RunPolicySpec, { denied_domains: RUNNER }, {
        changes: [{ cause: "overlay", field: "denied_domains", added: ["tracker.example.org"] }],
      }),
    );
    expect(captions()).toEqual([CAPTION("Blocked hosts")]);
    const p = within(summary()).getByText(CAPTION("Blocked hosts")).closest("p") as HTMLElement;
    expect(p).not.toBeNull();
    expect(p.closest("dl")).toBeNull();
    // After the group's rows.
    expect(dtOf("Blocked hosts")!.closest("dl")!.compareDocumentPosition(p) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(valueOf("Blocked hosts", "tracker.example.org")).toHaveTextContent(POLICY_TAB.chipAdded);
    expect(valueOf("Blocked hosts", "ads.example.net")).not.toHaveTextContent(POLICY_TAB.chipAdded);
    expectNoSourceOnValues();
    expect(screen.queryByRole("heading", { name: OLD_CHIP })).toBeNull();
  });

  it("draws none when another layer decided the field", async () => {
    await show(view({ denied_domains: ["x.example"] } as RunPolicySpec, { denied_domains: { layer: "personal" } }));
    expect(dtOf("Blocked hosts")).not.toBeNull();
    expect(captions()).toEqual([]);
    expect(screen.queryByText(OLD_CHIP)).toBeNull();
  });

  it("names the runner under the Tools and pushes group for a later server that records push_rules", async () => {
    await show(view({ push_rules: { deny_all: true } } as RunPolicySpec, { push_rules: RUNNER }));
    expect(captions()).toEqual([CAPTION("Push rules")]);
    expectNoSourceOnValues();
  });

  it("captions the recording floor and a desktop block under Other settings, where the summary shows them by key", async () => {
    await show(view({ recording: "terminal", desktop: { paste_in: "blocked" } } as unknown as RunPolicySpec, { recording: RUNNER, desktop: RUNNER }));
    expect(captions()).toEqual([CAPTION("desktop"), CAPTION("recording")]);
    expectNoSourceOnValues();
  });

  it("keeps one Blocked hosts caption, the runner's, when the preset changed other fields", async () => {
    const sealed = { id: "sealed", name: "Sealed", scope: "builtin" as const, version: 1, narrowed: ["allowed_domains"] };
    await show(
      view(
        { denied_domains: ["ads.example.net"], allowed_domains: ["docs.example.com"], min_confinement_class: "CC3" } as RunPolicySpec,
        { denied_domains: RUNNER, allowed_domains: { layer: "wall_preset" }, min_confinement_class: { layer: "wall_preset" } },
        { wall_preset: sealed },
      ),
      { ...RUN, wall_preset: sealed } as RunDetail,
    );
    expect(captions().filter((c) => c.startsWith("Blocked hosts"))).toEqual([CAPTION("Blocked hosts")]);
    expect(captions().sort()).toEqual(["Allowed hosts: changed by the Sealed wall preset.", CAPTION("Blocked hosts"), "Minimum: changed by the Sealed wall preset."]);
    expectNoSourceOnValues();
  });
});
