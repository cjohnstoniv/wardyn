/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's Policy tab and where a setting's source shows: one caption per field, "<field label>: changed by <source>.",
// under the group holding the field's last row, for a wall preset or an agent's rules (the runner's walls are in
// policy-tab.runner-walls.test.tsx). Provenance records the last layer to change a whole field, not which value it
// changed, so no value carries a source chip.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import type { RunDetail, RunPolicyChange, RunPolicyView } from "../../../lib/types";

const getPolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { getPolicy: (...a: unknown[]) => getPolicyMock(...a) },
}));
// The shell's setup status names the agents; null (the default) is a console that has not read it, so a caption says the id.
const shell = vi.hoisted(() => ({ harnesses: null as { id: string; display: string }[] | null }));
vi.mock("../../wardyn/model-access-context", () => ({
  useShellSetupStatus: () => ({ status: shell.harnesses ? { harnesses: shell.harnesses } : null, refresh: () => undefined }),
}));

import { aheadByHours } from "../../../lib/test-clock";
import { OperatorProvider } from "../../wardyn/operator-context";
import { PolicyTab } from "./policy-tab";
import { POLICY_TAB, SUMMARY } from "./policy-tab-copy";

const RUN = {
  id: "run-1",
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
  created_by: "dana@acme.example",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "t",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
} as RunDetail;

function view(over: Partial<RunPolicyView> = {}): RunPolicyView {
  return { run_id: "run-1", state: "recorded", source: { kind: "stored", policy_id: "p1", name: "ci" }, spec: {} as never, redacted: false, changes: [], complete: true, ...over };
}

function show(v: RunPolicyView, opts: { run?: RunDetail } = {}) {
  getPolicyMock.mockResolvedValue(v);
  render(
    <OperatorProvider operator={false} principal="dana@acme.example">
      <PolicyTab run={opts.run ?? RUN} />
    </OperatorProvider>,
  );
}

const change = (c: Partial<RunPolicyChange> & Pick<RunPolicyChange, "cause" | "field">): RunPolicyChange => c;
const ready = () => screen.findByTestId("run-policy-tab");

beforeEach(() => {
  cleanup();
  getPolicyMock.mockReset();
});

describe("PolicyTab: source captions", () => {
  const withPreset = (wall_preset: RunDetail["wall_preset"]) => ({ ...RUN, wall_preset }) as RunDetail;
  const sealed = { id: "sealed", name: "Sealed", scope: "builtin" as const, version: 1 };
  const policy = (over: Partial<RunPolicyView> = {}) =>
    view({
      spec: { allowed_domains: ["a.example.com"], push_rules: { deny_all: true }, git_push_any_branch: false } as never,
      provenance: { allowed_domains: { layer: "wall_preset" }, push_rules: { layer: "wall_preset" }, first_use_approval: { layer: "deployment" } },
      wall_preset: { ...sealed, narrowed: ["allowed_domains", "push_rules"] },
      ...over,
    });
  const summary = () => screen.getByTestId("policy-summary");
  const captions = () => [...summary().querySelectorAll("p")].map((p) => p.textContent ?? "").filter((t) => t.includes(": changed by "));
  const group = (heading: string) => within(summary()).getByRole("heading", { name: heading }).parentElement as HTMLElement;
  const li = (scope: HTMLElement, text: string) => within(scope).getByText(text).closest("li") as HTMLElement;
  // No source on any value: a source reads as a caption, never inside a row's values.
  const noSourceOnValues = () => {
    for (const dd of summary().querySelectorAll("dd")) expect(dd.textContent).not.toMatch(/changed by|Wall preset:|Agent rules:|runner's walls/);
  };

  it("names the preset in one caption per field it decided, and puts no chip on a value", async () => {
    show(policy(), { run: withPreset(sealed) });
    await ready();
    expect(captions()).toEqual(["Allowed hosts: changed by the Sealed wall preset.", "Push rules: changed by the Sealed wall preset."]);
    noSourceOnValues();
  });

  it("intersection: names the preset under Network, marks the removed host, and puts no chip on the first host", async () => {
    show(
      view({
        spec: { allowed_domains: ["docs.example.com", "github.com"] } as never,
        changes: [change({ cause: "wall_preset", field: "allowed_domains", removed: ["cdn.example.net"] })],
        provenance: { allowed_domains: { layer: "wall_preset" } },
        wall_preset: { id: "d1", name: "Docs triage", scope: "org", version: 4, narrowed: ["allowed_domains"] },
      }),
      { run: withPreset({ id: "d1", name: "Docs triage", scope: "org", version: 4 }) },
    );
    await ready();
    expect(captions()).toEqual(["Allowed hosts: changed by the Docs triage wall preset."]);
    expect(li(group("Network"), "cdn.example.net")).toHaveTextContent(POLICY_TAB.chipRemoved);
    expect(li(group("Network"), "docs.example.com")).toHaveTextContent(/^docs\.example\.com$/);
    noSourceOnValues();
  });

  it("tool rules: names the agent by its display name under Tools and pushes, and no chip on the inherited Bash deny", async () => {
    shell.harnesses = [{ id: "release", display: "Release agent" }];
    try {
      show(
        view({
          spec: { tool_rules: [{ tool: "Bash", effect: "deny" }, { tool: "WebFetch", effect: "deny" }] } as never,
          provenance: { tool_rules: { layer: "agent_rules", name: "release" } },
          wall_preset: undefined,
        }),
      );
      await ready();
      expect(captions()).toEqual(["Tool rules: changed by Release agent's rules."]);
      expect(li(group(SUMMARY.tools), "Bash — denied")).toHaveTextContent(/^Bash — denied$/);
      noSourceOnValues();
    } finally {
      shell.harnesses = null;
    }
  });

  it("push rules: one caption after the group's last push row, and no source on any push row", async () => {
    show(
      view({
        spec: { push_rules: { deny_paths: [".github/workflows/**", "deploy/**"], max_inspect_pack_mib: 32 }, git_push_any_branch: false } as never,
        provenance: { push_rules: { layer: "agent_rules", name: "release" }, git_push_any_branch: { layer: "agent_rules", name: "release" } },
        wall_preset: undefined,
      }),
    );
    await ready();
    const tools = group(SUMMARY.tools);
    expect(captions()).toEqual(["Any branch: changed by release's rules.", "Push rules: changed by release's rules."]);
    const lastRow = within(tools).getByText(SUMMARY.pushInspectPack, { selector: "dt" });
    const first = within(tools).getByText("Push rules: changed by release's rules.").closest("p")!;
    expect(lastRow.compareDocumentPosition(first) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    noSourceOnValues();
  });

  it("scalar: names the preset on the Minimum", async () => {
    show(view({ spec: { min_confinement_class: "CC3" } as never, provenance: { min_confinement_class: { layer: "wall_preset" } }, wall_preset: { ...sealed, narrowed: ["min_confinement_class"] } }), { run: withPreset(sealed) });
    await ready();
    expect(captions()).toEqual(["Minimum: changed by the Sealed wall preset."]);
    noSourceOnValues();
  });

  it("a named row that passed no field before: a preset that shortened the idle stop", async () => {
    show(view({ spec: { auto_stop_after_sec: 60 } as never, provenance: { auto_stop_after_sec: { layer: "wall_preset" } }, wall_preset: { ...sealed, narrowed: ["auto_stop_after_sec"] } }), { run: withPreset(sealed) });
    await ready();
    expect(captions()).toEqual(["When idle: changed by the Sealed wall preset."]);
    expect(group("Limits")).toHaveTextContent("Stops after 1 minutes");
    noSourceOnValues();
  });

  it("stacks two captions of one group in field order, the preset's then the agent's", async () => {
    show(
      view({
        spec: { allowed_domains: ["a.example.com"], denied_domains: ["ads.example.net"] } as never,
        provenance: { denied_domains: { layer: "agent_rules", name: "claude-code" }, allowed_domains: { layer: "wall_preset" } },
        wall_preset: { ...sealed, narrowed: ["allowed_domains"] },
      }),
      { run: withPreset(sealed) },
    );
    await ready();
    expect(captions()).toEqual(["Allowed hosts: changed by the Sealed wall preset.", "Blocked hosts: changed by claude-code's rules."]);
    expect(within(group("Network")).getAllByText(/: changed by /)).toHaveLength(2);
  });

  it("names the agent by its display name when the shell's setup status has it", async () => {
    shell.harnesses = [{ id: "claude-code", display: "Claude Code" }];
    try {
      show(policy({ provenance: { allowed_domains: { layer: "agent_rules", name: "claude-code" } }, wall_preset: undefined }));
      await ready();
      expect(captions()).toEqual(["Allowed hosts: changed by Claude Code's rules."]);
    } finally {
      shell.harnesses = null;
    }
  });

  it("draws no caption for a personal preset a non-owner reads, which carries its scope alone", async () => {
    show(policy({ wall_preset: { scope: "person" } }), { run: withPreset({ scope: "person" }) });
    await ready();
    expect(captions()).toEqual([]);
    expect(screen.queryByText(/^Wall preset: /, { selector: "[data-testid=policy-summary] *" })).toBeNull();
  });
});
