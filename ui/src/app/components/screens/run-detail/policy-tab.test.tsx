/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's Policy tab (GET /runs/{id}/policy): every state the read can
// land in, the source line per kind, the changes grouped by cause, the edited-
// since banner, hidden values and the Copy YAML output. The strings are the
// owner-approved mock's; policy-tab-copy.test.ts pins them character for
// character, so this file asserts through the copy module for the sentences
// and literally for the parts the mock fixes.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { RunDetail, RunPolicyChange, RunPolicySpec, RunPolicyView } from "../../../lib/types";

const getPolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { getPolicy: (...a: unknown[]) => getPolicyMock(...a) },
}));

// The shell's setup status names the agents; null (the default) is a console that has not read it, so the chip says the id.
const shell = vi.hoisted(() => ({ harnesses: null as { id: string; display: string }[] | null }));
vi.mock("../../wardyn/model-access-context", () => ({
  useShellSetupStatus: () => ({ status: shell.harnesses ? { harnesses: shell.harnesses } : null, refresh: () => undefined }),
}));

import { aheadByHours } from "../../../lib/test-clock";
import { toYaml } from "../../wardyn/yaml-block";
import { OperatorProvider } from "../../wardyn/operator-context";
import { PolicyTab } from "./policy-tab";
import { AS_VALUE, AS_VALUE_CAUSE, CHANGE_HEADING, POLICY_TAB } from "./policy-tab-copy";
import { GIT_PAT_SCOPE } from "../../wardyn/copy";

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

const SPEC: RunPolicySpec = {
  allowed_domains: ["api.anthropic.com", "registry.npmjs.org"],
  denied_domains: ["corp.example"],
  first_use_approval: "deny_with_review",
  min_confinement_class: "CC2",
  eligible_grants: [
    { kind: "github_token", scope: { repos: ["acme/payments-api"] }, requires_approval: false },
    { kind: "git_pat", scope: { host: "dev.azure.com" }, requires_approval: true },
  ],
  auto_stop_after_sec: 3600,
  workspace_mounts: [{ source: "/srv/shared", target: "/home/agent/work/shared", read_only: true }],
  workspace_repos: [{ repo: "acme/payments-api", target: "work/payments-api" }],
  resources: { cpu_millis: 2000, memory_mib: 4096, disk_mib: 10240 },
  tool_rules: [
    { tool: "Bash", effect: "hold" },
    { tool: "WebFetch", effect: "deny" },
  ],
  push_rules: { deny_paths: [".github/workflows/**"] },
};

function view(over: Partial<RunPolicyView> = {}): RunPolicyView {
  return {
    run_id: "run-1",
    state: "recorded",
    source: { kind: "stored", policy_id: "p1", name: "ci" },
    spec: SPEC,
    redacted: false,
    changes: [],
    complete: true,
    ...over,
  };
}

function show(v: RunPolicyView | Error, opts: { principal?: string; run?: RunDetail } = {}) {
  if (v instanceof Error) getPolicyMock.mockRejectedValue(v);
  else getPolicyMock.mockResolvedValue(v);
  const tree = (run: RunDetail) => (
    <OperatorProvider operator={false} principal={opts.principal ?? "dana@acme.example"}>
      <PolicyTab run={run} />
    </OperatorProvider>
  );
  const utils = render(tree(opts.run ?? RUN));
  return { ...utils, rerunAs: (run: RunDetail) => utils.rerender(tree(run)) };
}

const change = (c: Partial<RunPolicyChange> & Pick<RunPolicyChange, "cause" | "field">): RunPolicyChange => c;

async function ready() {
  await screen.findByTestId("run-policy-tab");
}

beforeEach(() => {
  cleanup();
  getPolicyMock.mockReset();
});

describe("PolicyTab — states", () => {
  it("shows the lead, the source line and the sentence for a recorded run", async () => {
    show(view());
    await ready();
    expect(screen.getByText(POLICY_TAB.lead)).toBeInTheDocument();
    expect(screen.getByText('Started from the saved policy "ci".')).toBeInTheDocument();
    expect(getPolicyMock).toHaveBeenCalledWith("run-1");
  });

  it("not_yet: the source line and S-27, and no policy", async () => {
    show(view({ state: "not_yet", spec: undefined, redacted: false }));
    await ready();
    expect(screen.getByText('Started from the saved policy "ci".')).toBeInTheDocument();
    expect(screen.getByText("Wardyn records this run's policy when its sandbox is set up. This run hasn't reached that step.")).toBeInTheDocument();
    expect(screen.queryByText(POLICY_TAB.lead)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: POLICY_TAB.copyYaml })).not.toBeInTheDocument();
  });

  it("never: S-28 under the source line, with no policy and no scope sentence", async () => {
    show(view({ state: "never", spec: undefined, source: { kind: "inline" } }));
    await ready();
    expect(screen.getByText("Started from a policy written for this run.")).toBeInTheDocument();
    expect(screen.getByText("This run stopped before its sandbox was set up, so no policy was applied to it.")).toBeInTheDocument();
    expect(screen.queryByText(POLICY_TAB.scope)).not.toBeInTheDocument();
  });

  it("never with no derivable source states no source at all", async () => {
    show(view({ state: "never", spec: undefined, source: { kind: "unknown" } }));
    await ready();
    expect(screen.queryByText(POLICY_TAB.sourceUnknown)).not.toBeInTheDocument();
    expect(screen.getByText(POLICY_TAB.never)).toBeInTheDocument();
  });

  it("error: S-29 with Retry, and Retry reads again", async () => {
    const { container } = show(new Error("boom"));
    expect(await screen.findByText("Couldn't load this run's policy.")).toBeInTheDocument();
    expect(container.textContent).not.toContain("boom");
    getPolicyMock.mockResolvedValue(view());
    await userEvent.click(screen.getByRole("button", { name: /retry/i }));
    await ready();
    expect(getPolicyMock).toHaveBeenCalledTimes(2);
  });

  it("old run: keeps the recorded policy and its changes, then says some may be missing (S-30)", async () => {
    show(view({ complete: false, changes: [change({ cause: "workspace", field: "allowed_domains", added: ["registry.npmjs.org"] })] }));
    await ready();
    expect(screen.getByText("Changed when the run started")).toBeInTheDocument();
    expect(screen.getByText(CHANGE_HEADING.workspace)).toBeInTheDocument();
    expect(screen.getByText("This run started before Wardyn recorded each change, so some changes may not be listed.")).toBeInTheDocument();
  });

  it("old run with no changes never claims the run got the policy exactly as written", async () => {
    show(view({ complete: false, changes: [] }));
    await ready();
    expect(screen.queryByText(POLICY_TAB.nothingChanged)).not.toBeInTheDocument();
    expect(screen.queryByText(POLICY_TAB.changesHeading)).not.toBeInTheDocument();
    expect(screen.getByText(POLICY_TAB.incomplete)).toBeInTheDocument();
  });

  it("empty changes on a complete record: S-13, and S-30 is absent", async () => {
    show(view({ changes: [] }));
    await ready();
    expect(screen.getByText("Nothing was changed. The run got the policy exactly as written.")).toBeInTheDocument();
    expect(screen.queryByText(POLICY_TAB.incomplete)).not.toBeInTheDocument();
  });

  it("reads again when the run's state changes while the tab stays open, keeping the last answer on screen", async () => {
    const { rerunAs } = show(view());
    await ready();
    rerunAs({ ...RUN, state: "COMPLETED" });
    await waitFor(() => expect(getPolicyMock).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId("run-policy-tab")).toBeInTheDocument();
  });
});

describe("PolicyTab — answers that arrive out of order", () => {
  const sourceName = (name: string) => view({ source: { kind: "stored", policy_id: "p1", name } });
  const hold = () => {
    let release!: (v: RunPolicyView) => void;
    const promise = new Promise<RunPolicyView>((ok) => (release = ok));
    return { promise, release };
  };

  it("a read dropped by a state change never replaces the newer answer, however late it lands", async () => {
    const stale = hold();
    getPolicyMock.mockReturnValueOnce(stale.promise).mockResolvedValueOnce(sourceName("zeta"));
    const tree = (run: RunDetail) => (
      <OperatorProvider operator={false} principal="dana@acme.example">
        <PolicyTab run={run} />
      </OperatorProvider>
    );
    const { rerender } = render(tree(RUN));
    rerender(tree({ ...RUN, state: "COMPLETED" }));
    await screen.findByText(/zeta/);
    await act(async () => stale.release(sourceName("omega")));
    expect(screen.queryByText(/omega/)).not.toBeInTheDocument();
    expect(screen.getByText(/zeta/)).toBeInTheDocument();
  });

  it("a read for a run the tab has left never shows over the run now read", async () => {
    const first = hold();
    const second = hold();
    getPolicyMock.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);
    const tree = (run: RunDetail) => (
      <OperatorProvider operator={false} principal="dana@acme.example">
        <PolicyTab run={run} />
      </OperatorProvider>
    );
    const { rerender } = render(tree(RUN));
    rerender(tree({ ...RUN, id: "run-2" }));
    await act(async () => first.release(sourceName("alpha")));
    expect(screen.queryByText(/alpha/)).not.toBeInTheDocument();
    await act(async () => second.release(sourceName("beta")));
    expect(await screen.findByText(/beta/)).toBeInTheDocument();
  });
});

describe("PolicyTab — the source line for each kind (S-3..S-10)", () => {
  const cases: [string, RunPolicyView["source"], string][] = [
    ["saved", { kind: "stored", name: "ci" }, 'Started from the saved policy "ci".'],
    ["saved, deleted", { kind: "stored", name: "ci", deleted: true }, 'Started from the saved policy "ci", which has since been deleted.'],
    ["saved, deleted, no name", { kind: "stored", deleted: true }, "Started from a saved policy that has since been deleted."],
    ["inline", { kind: "inline" }, "Started from a policy written for this run."],
    ["default", { kind: "default" }, "Started from your organization's default policy."],
    ["profile", { kind: "unit", name: "walled" }, "Started from the walled governance profile."],
    ["unknown", { kind: "unknown" }, "Wardyn set this policy for this run."],
  ];
  it.each(cases)("%s", async (_n, source, text) => {
    show(view({ source }));
    await ready();
    expect(screen.getByText(text)).toBeInTheDocument();
  });

  it("names the preset under the source line", async () => {
    show(view({ source: { kind: "stored", name: "ci", preset: "nightly-audit", preset_version: 3 } }));
    await ready();
    expect(screen.getByText('Launched from the preset "nightly-audit", version 3.')).toBeInTheDocument();
  });

  it("has no preset line when the run used none", async () => {
    show(view());
    await ready();
    expect(screen.queryByText(/Launched from the preset/)).not.toBeInTheDocument();
  });
});

describe("PolicyTab — the edited-since banner (saved policies only)", () => {
  it("changed: S-11a, with the saved policy's current name", async () => {
    show(view({ stored_policy_now: { state: "changed", name: "ci-renamed" } }));
    await ready();
    expect(screen.getByTestId("policy-since-banner")).toHaveTextContent(
      'The saved policy "ci-renamed" has changed since this run started. This page shows what the run got.',
    );
  });

  it("updated (an older run): the softer S-11b", async () => {
    show(view({ stored_policy_now: { state: "updated" } }));
    await ready();
    expect(screen.getByTestId("policy-since-banner")).toHaveTextContent(
      'The saved policy "ci" was updated after this run started, so it may read differently now. This page shows what the run got.',
    );
  });

  it.each(["same", "deleted"] as const)("%s: no banner", async (state) => {
    show(view({ stored_policy_now: { state } }));
    await ready();
    expect(screen.queryByTestId("policy-since-banner")).not.toBeInTheDocument();
  });

  it("a run from the default or a profile never gets one", async () => {
    show(view({ source: { kind: "default" } }));
    await ready();
    expect(screen.queryByTestId("policy-since-banner")).not.toBeInTheDocument();
  });
});

describe("PolicyTab — changes grouped by cause", () => {
  it("names each cause with its own heading and marks entries Added or Removed at start", async () => {
    show(
      view({
        changes: [
          change({ cause: "workspace", field: "allowed_domains", added: ["registry.npmjs.org"] }),
          change({ cause: "source_control", field: "allowed_domains", added: ["ghes.acme.example:443"] }),
          change({ cause: "component", field: "allowed_domains", added: ["org-api.acme.example"] }),
          change({ cause: "model_access", field: "allowed_domains", added: ["llm-gateway.acme.example:443"] }),
          change({
            cause: "mirror",
            field: "allowed_domains",
            added: ["npm.mirror.acme.example:443"],
            removed: ["registry.npmjs.org"],
          }),
          change({ cause: "git_broker", field: "denied_domains", added: ["github.com", "api.github.com"] }),
          change({ cause: "launch", field: "allowed_domains", added: ["status.acme.example"] }),
        ],
      }),
    );
    await ready();
    for (const h of [
      "Added for the workspace",
      "Added so the run can reach its code",
      "Added for an attached component",
      "Added so the agent can reach its model",
      "Switched to your organization's package mirror",
      "Routed through Wardyn's GitHub connection",
      "Set by Wardyn when the run started",
    ]) {
      expect(screen.getByRole("heading", { name: h })).toBeInTheDocument();
    }
    const mirror = screen.getByRole("heading", { name: "Switched to your organization's package mirror" }).parentElement!;
    expect(within(mirror).getByText("npm.mirror.acme.example:443").parentElement).toHaveTextContent("Added at start");
    expect(within(mirror).getByText("registry.npmjs.org").parentElement).toHaveTextContent("Removed at start");
  });

  it("reads the IP-address switch as the setting, labelled, for an addition and a removal", async () => {
    const ON = "When allow-all egress is on, refuse connections to IP addresses unless they are listed exactly in Allowed hosts.";
    show(
      view({
        changes: [
          change({ cause: "overlay", field: "refuse_ip_literals", added: ["true"] }),
          change({ cause: "launch", field: "refuse_ip_literals", removed: ["true"] }),
        ],
      }),
    );
    await ready();
    const set = screen.getByRole("heading", { name: CHANGE_HEADING.overlay }).parentElement!;
    const added = within(set).getByText(ON).parentElement!;
    expect(added).toHaveTextContent("Added at start");
    expect(added).toHaveTextContent("IP addresses");
    expect(within(set).getByText(ON)).not.toHaveClass("font-mono");
    const launch = screen.getByRole("heading", { name: CHANGE_HEADING.launch }).parentElement!;
    const removed = within(launch).getByText(ON).parentElement!;
    expect(removed).toHaveTextContent("Removed at start");
    expect(removed).toHaveTextContent("IP addresses");
    expect(removed).not.toHaveTextContent("Refuse IP addresses");
    expect(screen.queryByText("true")).not.toBeInTheDocument();
  });

  it("an unrecognised cause falls under the generic heading", async () => {
    show(view({ changes: [change({ cause: "something_new", field: "allowed_domains", added: ["x.example"] })] }));
    await ready();
    expect(screen.getByRole("heading", { name: CHANGE_HEADING.launch })).toBeInTheDocument();
  });

  it("names the profile (S-20) and keeps two profiles' walls apart", async () => {
    show(
      view({
        changes: [
          change({ cause: "unit", field: "denied_domains", added: ["corp.example"], unit: "walled" }),
          change({ cause: "unit", field: "denied_domains", added: ["paste.example"], unit: "strict" }),
        ],
      }),
    );
    await ready();
    expect(screen.getByRole("heading", { name: "Limited by the walled governance profile" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Limited by the strict governance profile" })).toBeInTheDocument();
  });

  it("restart (S-21): dated, and its entries carry no chip", async () => {
    show(view({ changes: [change({ cause: "restart", field: "denied_domains", added: ["paste.example"], at: "2026-09-29T12:00:00Z" })] }));
    await ready();
    const h = screen.getByRole("heading", { name: /^Blocked when the run was restarted on / });
    expect(h.textContent).toMatch(/Sep 29, 2026/);
    expect(within(h.parentElement!).getByText("paste.example").parentElement).not.toHaveTextContent("Added at start");
  });

  it("disk size (S-22): a bare number reads as MiB, with no chip", async () => {
    show(view({ changes: [change({ cause: "org_disk", field: "resources.disk_mib", added: ["20480"] })] }));
    await ready();
    const g = screen.getByRole("heading", { name: "Disk size set from your organization's default" }).parentElement!;
    expect(within(g).getByText("20480 MiB").parentElement).not.toHaveTextContent("Added at start");
  });

  it("disk size from a pool's default reads as the pool's, with no chip", async () => {
    show(view({ changes: [change({ cause: "pool_disk", field: "resources.disk_mib", added: ["20480"] })] }));
    await ready();
    const g = screen.getByRole("heading", { name: "Disk size set from this pool's default" }).parentElement!;
    expect(within(g).getByText("20480 MiB").parentElement).not.toHaveTextContent("Added at start");
  });

  describe("limits: whose limits", () => {
    const limits = view({
      changes: [
        change({
          cause: "limits",
          field: "allowed_domains",
          removed: ["pastebin.com"],
          detail: ["dropped 1 egress domain(s) not in operator allowlist: pastebin.com", 'confinement raised from "CC1" to operator minimum "CC2"'],
        }),
      ],
    });

    it("the run's owner reads S-14a", async () => {
      show(limits, { principal: "dana@acme.example" });
      await ready();
      expect(screen.getByRole("heading", { name: "Narrowed to fit your limits" })).toBeInTheDocument();
    });

    it("any other reader reads S-14b, naming the person, and the server's lines verbatim", async () => {
      show(limits, { principal: "admin@acme.example" });
      await ready();
      expect(screen.getByRole("heading", { name: "Narrowed to fit the limits set for dana@acme.example" })).toBeInTheDocument();
      expect(screen.getByText("dropped 1 egress domain(s) not in operator allowlist: pastebin.com")).toBeInTheDocument();
      expect(screen.getByText('confinement raised from "CC1" to operator minimum "CC2"')).toBeInTheDocument();
    });
  });

  // T4-c (board R16): the walls group is headed by whose walls they are, and every change row keeps its entry,
  // field and chip in the same three columns, in every group.
  describe("walls: whose walls, and the aligned columns", () => {
    const walls = view({
      changes: [
        change({ cause: "walls", field: "allowed_domains", removed: ["pypi.org"] }),
        change({ cause: "source_control", field: "allowed_domains", added: ["registry.example.com"] }),
      ],
    });

    it("the run's owner reads Your walls, any other reader {person}'s walls", async () => {
      show(walls, { principal: "dana@acme.example" });
      await ready();
      expect(screen.getByRole("heading", { name: "Your walls" })).toBeInTheDocument();
      cleanup();
      show(walls, { principal: "admin@acme.example" });
      await ready();
      expect(screen.getByRole("heading", { name: "dana@acme.example's walls" })).toBeInTheDocument();
    });

    it("draws each row as entry, field name and chip, in the same columns in every group", async () => {
      show(walls);
      await ready();
      const group = (heading: string) => screen.getByRole("heading", { name: heading }).parentElement!;
      const rows = [within(group("Your walls")).getByText("pypi.org").closest("li")!, within(group("Added so the run can reach its code")).getByText("registry.example.com").closest("li")!];
      expect(rows[0]).toHaveTextContent("pypi.orgAllowed hostsRemoved at start");
      expect(rows[1]).toHaveTextContent("registry.example.comAllowed hostsAdded at start");
      expect(rows[0].className).toBe(rows[1].className);
      expect(rows[0].className).toContain("sm:grid-cols-[minmax(0,1fr)_170px_128px]");
      expect(rows[0].children).toHaveLength(3);
    });

    it("names a field in the console's words and leaves a field it does not know blank, never a wire name", async () => {
      show(
        view({
          changes: [
            change({ cause: "walls", field: "desktop", added: ["Block copy out"] }),
            change({ cause: "launch", field: "max_holds", added: ["3"] }),
          ],
        }),
      );
      await ready();
      expect(screen.getByText("Block copy out").closest("li")).toHaveTextContent("Block copy outClipboard and filesAdded at start");
      expect(screen.getByText("3").closest("li")).not.toHaveTextContent("max_holds");
    });

    it("draws a desktop direction in plain text and names a GitHub capability change", async () => {
      show(
        view({
          changes: [
            change({ cause: "walls", field: "desktop", added: ["Block copy out"] }),
            change({ cause: "launch", field: "github_capabilities", added: ["code_read"] }),
          ],
        }),
      );
      await ready();
      expect(screen.getByText("Block copy out")).not.toHaveClass("font-mono");
      expect(screen.getByText("code_read").closest("li")).toHaveTextContent("code_readGitHub accessAdded at start");
    });
  });

  // The server keys a repo with a ref as `repo@ref`.
  it("keeps the Added chip on a repo that carries a ref", async () => {
    show(
      view({
        spec: { ...SPEC, workspace_repos: [{ repo: "acme/api", ref: "main", target: "work/api" }] },
        changes: [change({ cause: "workspace", field: "workspace_repos", added: ["acme/api@main"] })],
      }),
    );
    await ready();
    expect(rowValue("Files and code", "Repositories")).toHaveTextContent("acme/api at main → work/api" + "Added at start");
  });

  it("reads single-value changes in the console's own words, never as wire codes", async () => {
    show(
      view({
        changes: [
          change({ cause: "limits", field: "min_confinement_class", added: ["CC2"], removed: ["CC1"] }),
          change({ cause: "limits", field: "first_use_approval", added: ["deny_with_review"], removed: ["wait_for_review"] }),
          change({ cause: "limits", field: "resources.memory_mib", added: ["4096"] }),
          change({ cause: "limits", field: "resources.disk_mib", added: ["9000"] }),
          change({ cause: "limits", field: "resources.cpu_millis", added: ["1500"] }),
        ],
      }),
    );
    await ready();
    const g = screen.getByRole("heading", { name: CHANGE_HEADING.limitsOwn }).parentElement!;
    for (const t of ["Wall", "Fence", "Any other host: Refused, then sent for approval", "4096 MiB", "9000 MiB", "1.5 CPU"]) {
      expect(within(g).getByText(t)).toBeInTheDocument();
    }
    for (const raw of ["CC2", "CC1", "deny_with_review", "wait_for_review"]) {
      expect(within(g).queryByText(raw)).not.toBeInTheDocument();
    }
  });

  it("names the first-use setting beside its value, so a bare 'Refused' is not read as a host (#2926)", async () => {
    show(view({ changes: [change({ cause: "limits", field: "first_use_approval", added: ["deny_with_review"] })] }));
    await ready();
    const g = screen.getByRole("heading", { name: CHANGE_HEADING.limitsOwn }).parentElement!;
    expect(within(g).getByText("Any other host: Refused, then sent for approval")).toBeInTheDocument();
    expect(within(g).queryByText("Refused, then sent for approval")).not.toBeInTheDocument();
  });

  it("a change to wait_for_review names the policy's own hold time, not the default", async () => {
    show(
      view({
        spec: { ...SPEC, first_use_approval: "wait_for_review", first_use_hold_seconds: 45 },
        changes: [change({ cause: "limits", field: "first_use_approval", added: ["wait_for_review"] })],
      }),
    );
    await ready();
    const g = screen.getByRole("heading", { name: CHANGE_HEADING.limitsOwn }).parentElement!;
    expect(within(g).getByText("Any other host: Held for up to 45 seconds while someone decides")).toBeInTheDocument();
    expect(within(g).queryByText(/30 seconds/)).not.toBeInTheDocument();
  });

  it("flags a changed entry in the Summary too", async () => {
    show(view({ changes: [change({ cause: "workspace", field: "allowed_domains", added: ["registry.npmjs.org"] })] }));
    await ready();
    const row = rowValue("Network", "Allowed hosts");
    expect(within(row).getByText("registry.npmjs.org").closest("li")).toHaveTextContent("Added at start");
    expect(within(row).getByText("api.anthropic.com").closest("li")).not.toHaveTextContent("Added at start");
  });

  it("lists a host launch removed among the allowed hosts, marked Removed at start", async () => {
    show(
      view({
        changes: [
          change({ cause: "mirror", field: "allowed_domains", removed: ["pypi.org"] }),
          // A restart's removal happened later: it is not a change made at start.
          change({ cause: "restart", field: "allowed_domains", removed: ["paste.example"], at: aheadByHours(-24) }),
        ],
      }),
    );
    await ready();
    const row = rowValue("Network", "Allowed hosts");
    expect(within(row).getByText("pypi.org").closest("li")).toHaveTextContent("Removed at start");
    expect(within(row).queryByText("paste.example")).toBeNull();
  });
});

function sectionFor(title: string): HTMLElement {
  return screen.getByRole("heading", { name: title, level: 4 }).parentElement!;
}

function rowValue(section: string, label: string): HTMLElement {
  // A section can share its title with its only row (Credentials, Traffic checks).
  const dt = within(sectionFor(section)).getAllByText(label).find((el) => el.tagName === "DT");
  return dt!.nextElementSibling as HTMLElement;
}

describe("PolicyTab — the Summary", () => {
  it("renders every section from the policy, reusing the console's own wording", async () => {
    show(view());
    await ready();
    expect(rowValue("Network", "Allowed hosts")).toHaveTextContent("api.anthropic.comregistry.npmjs.org");
    expect(rowValue("Network", "Blocked hosts")).toHaveTextContent("corp.example");
    expect(rowValue("Network", "Any other host")).toHaveTextContent("Refused, then sent for approval");
    expect(rowValue("Barrier", "Minimum")).toHaveTextContent("Wall");
    expect(rowValue("Barrier", "This run used")).toHaveTextContent("Wall");
    expect(rowValue("Credentials", "GitHub access")).toHaveTextContent("acme/payments-api");
    const pat = rowValue("Credentials", "Git access token");
    expect(pat).toHaveTextContent("dev.azure.com");
    expect(pat).toHaveTextContent("Needs approval");
    expect(rowValue("Files and code", "Folders from the host")).toHaveTextContent(
      "/home/agent/work/shared ← /srv/shared · Read-only",
    );
    expect(rowValue("Files and code", "Repositories")).toHaveTextContent("acme/payments-api → work/payments-api");
    // One title, each rule listed beneath it.
    expect(within(rowValue("Tools and pushes", "Tool rules")).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "Bash — held",
      "WebFetch — denied",
    ]);
    expect(rowValue("Tools and pushes", "Deny")).toHaveTextContent(".github/workflows/**");
    expect(rowValue("Limits", "CPU")).toHaveTextContent("2 CPU");
    expect(rowValue("Limits", "Memory")).toHaveTextContent("4096 MiB");
    expect(rowValue("Limits", "Disk")).toHaveTextContent("10240 MiB");
    expect(rowValue("Limits", "When idle")).toHaveTextContent("Stops after 60 minutes");
    // A key the policy does not set has no row: no "None" or "Standard limit" filler.
    for (const label of ["Request types", "Hold for review", "Pushes", "Processes", "Traffic checks", "UI apps"]) {
      expect(screen.queryByText(label)).not.toBeInTheDocument();
    }
    expect(screen.queryByRole("heading", { name: "Apps" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Azure DevOps access" })).not.toBeInTheDocument();
  });

  it("describes allow-all in block-list terms, and draws no rows for what the policy does not set", async () => {
    show(
      view({
        spec: {
          allowed_domains: null,
          allow_all_egress: true,
          first_use_approval: "always_deny",
          min_confinement_class: "CC1",
          allowed_methods: ["GET", "POST"],
        },
      }),
    );
    await ready();
    expect(rowValue("Network", "Allowed hosts")).toHaveTextContent("Allow-all egress (block-list only)");
    expect(rowValue("Network", "Any other host")).toHaveTextContent("Refused");
    expect(rowValue("Network", "Request types")).toHaveTextContent("GET, POST");
    expect(rowValue("Barrier", "Minimum")).toHaveTextContent("Fence");
    expect(screen.queryByText("Blocked hosts")).not.toBeInTheDocument();
    for (const title of ["Credentials", "Files and code", "Tools and pushes", "Apps", "Limits"]) {
      expect(screen.queryByRole("heading", { name: title })).not.toBeInTheDocument();
    }
    expect(screen.queryByText("None")).not.toBeInTheDocument();
    expect(screen.queryByText("Standard limit")).not.toBeInTheDocument();
  });

  it("This run used is the run's actual barrier, not the policy's minimum", async () => {
    show(view(), { run: { ...RUN, confinement_class: "CC3" } as RunDetail });
    await ready();
    expect(rowValue("Barrier", "Minimum")).toHaveTextContent("Wall");
    expect(rowValue("Barrier", "This run used")).toHaveTextContent("Vault");
    expect(screen.queryByText("This run requests")).not.toBeInTheDocument();
  });

  it("says how long a held connection waits, and shows apps, refs, any-branch pushes and traffic checks On", async () => {
    show(
      view({
        spec: {
          ...SPEC,
          first_use_approval: "wait_for_review",
          first_use_hold_seconds: 45,
          git_push_any_branch: true,
          ui_apps: [{ name: "vscode", port: 8080, path: "/" }],
          workspace_repos: [{ repo: "acme/api", ref: "main", target: "work/api" }],
          llm_inspection: { mode: "alert" },
        },
      }),
    );
    await ready();
    expect(rowValue("Network", "Any other host")).toHaveTextContent("Held for up to 45 seconds while someone decides");
    expect(rowValue("Tools and pushes", "Pushes")).toHaveTextContent("Any branch");
    expect(rowValue("Apps", "UI apps")).toHaveTextContent("vscode → localhost:8080/");
    expect(rowValue("Files and code", "Repositories")).toHaveTextContent("acme/api at main → work/api");
    expect(rowValue("Network", "Traffic checks")).toHaveTextContent("On");
  });

  it("shows a git access token's narrowing: host, chips, and the repositories or every repository", async () => {
    const grants = [
      {
        kind: "git_pat",
        scope: { host: "gitlab.example.com", secret_name: "s", forge: "gitlab", repos: ["group/app", "group/libs/*"], access: "read", api: true },
        requires_approval: false,
      },
      { kind: "git_pat", scope: { host: "git.example.com", secret_name: "t" }, requires_approval: false },
      { kind: "git_pat", scope: { host: "none.example.com", secret_name: "u", repos: [] }, requires_approval: false },
    ];
    show(view({ spec: { ...SPEC, eligible_grants: grants } }));
    await ready();
    // One "Git access token" title; each grant is its host line, then what it is narrowed to.
    expect(within(sectionFor("Credentials")).getAllByText("Git access token")).toHaveLength(1);
    const rows = within(rowValue("Credentials", "Git access token")).getAllByRole("listitem");
    expect(rows).toHaveLength(6);

    expect(rows[0]).toHaveTextContent("gitlab.example.com");
    expect(within(rows[0]).getByText("Read-only")).toBeInTheDocument();
    expect(within(rows[0]).getByText(GIT_PAT_SCOPE.RUN_API)).toBeInTheDocument();
    expect(rows[1]).toHaveTextContent("group/app, group/libs/*");
    expect(rows[1]).not.toHaveTextContent(GIT_PAT_SCOPE.RUN_REPOS_ALL);
    expect(within(rows[0]).getByText("Read-only").closest("[title]")).toHaveAttribute("title", GIT_PAT_SCOPE.HONESTY_TOKEN);

    expect(rows[2]).toHaveTextContent("git.example.com");
    expect(rows[3]).toHaveTextContent(GIT_PAT_SCOPE.RUN_REPOS_ALL);
    expect(within(rows[2]).queryByText("Read-only")).not.toBeInTheDocument();
    expect(within(rows[2]).queryByText(GIT_PAT_SCOPE.RUN_API)).not.toBeInTheDocument();

    expect(rows[4]).toHaveTextContent("none.example.com");
    expect(rows[5]).toHaveTextContent(GIT_PAT_SCOPE.REPOS_NONE);
  });

  it("shows Azure DevOps access only when the policy set capabilities", async () => {
    show(view({ spec: { ...SPEC, azure_devops_capabilities: ["work_items.read"] } }));
    await ready();
    expect(screen.getByRole("heading", { name: "Azure DevOps access" })).toBeInTheDocument();
  });
});

describe("PolicyTab — hidden values", () => {
  const redactedSpec: RunPolicySpec = {
    ...SPEC,
    workspace_mounts: [{ source: "<redacted>", target: "/home/agent/work/shared", read_only: true }],
  };

  it("a member sees Hidden, with the reason on hover, in place of the folder source", async () => {
    show(view({ spec: redactedSpec, redacted: true }));
    await ready();
    const hidden = within(sectionFor("Files and code")).getByRole("note", { name: "Hidden. Only a super admin can see this." });
    expect(hidden).toHaveTextContent("Hidden");
    expect(hidden).toHaveAttribute("title", "Only a super admin can see this.");
    expect(sectionFor("Files and code")).not.toHaveTextContent("<redacted>");
    expect(sectionFor("Files and code")).toHaveTextContent("/home/agent/work/shared");
  });

  it("a blanked source reads Hidden too", async () => {
    show(view({ spec: { ...SPEC, workspace_mounts: [{ source: "", target: "/t" }] }, redacted: true }));
    await ready();
    expect(within(sectionFor("Files and code")).getByText("Hidden")).toBeInTheDocument();
  });

  it("an admin sees the folder, and no Hidden marker", async () => {
    show(view());
    await ready();
    expect(within(sectionFor("Files and code")).queryByText("Hidden")).not.toBeInTheDocument();
    expect(within(sectionFor("Files and code")).getByText(/← \/srv\/shared/)).toBeInTheDocument();
  });

  it("S-33 sits above the YAML only when values are hidden", async () => {
    const user = userEvent.setup();
    show(view({ spec: redactedSpec, redacted: true }));
    await ready();
    expect(screen.queryByText(POLICY_TAB.redacted)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "YAML" }));
    expect(screen.getByText("Values shown as <redacted> are hidden from you. Fill them in before using this as a policy.")).toBeInTheDocument();
    expect(screen.getByText(/<redacted>/, { selector: "code *" })).toBeInTheDocument();
  });

  it("no S-33 for a reader who sees everything", async () => {
    const user = userEvent.setup();
    show(view());
    await ready();
    await user.click(screen.getByRole("button", { name: "YAML" }));
    expect(screen.queryByText(POLICY_TAB.redacted)).not.toBeInTheDocument();
  });
});

describe("PolicyTab — Summary / YAML switch and Copy YAML", () => {
  it("opens on Summary, and the switch swaps it for the YAML block", async () => {
    const user = userEvent.setup();
    show(view());
    await ready();
    expect(screen.getByRole("button", { name: "Summary" })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("heading", { name: "Network", level: 4 })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "YAML" }));
    expect(screen.getByRole("button", { name: "YAML" })).toHaveAttribute("aria-pressed", "true");
    expect(screen.queryByRole("heading", { name: "Network", level: 4 })).not.toBeInTheDocument();
    // The block renders one div per line; joined back they are the document.
    const lines = Array.from(document.querySelectorAll("pre code > div"), (d) => d.textContent);
    expect(lines.join("\n")).toBe(toYaml(SPEC));
    await user.click(screen.getByRole("button", { name: "Summary" }));
    expect(screen.getByRole("heading", { name: "Network", level: 4 })).toBeInTheDocument();
  });

  it("the JSON view shows the same policy, with its own copy, and S-33 above it when values are hidden", async () => {
    const user = userEvent.setup();
    show(view({ redacted: true }));
    await ready();
    await user.click(screen.getByRole("button", { name: "JSON" }));
    expect(screen.getByRole("button", { name: "JSON" })).toHaveAttribute("aria-pressed", "true");
    const lines = Array.from(document.querySelectorAll("pre code > div"), (d) => d.textContent);
    expect(lines.join("\n")).toBe(JSON.stringify(SPEC, null, 2));
    expect(screen.getByRole("button", { name: "Copy JSON" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Copy YAML" })).not.toBeInTheDocument();
    expect(screen.getByText(POLICY_TAB.redacted)).toBeInTheDocument();
  });

  it("Copy YAML writes exactly toYaml(spec), from either view, and confirms it", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    // userEvent.setup() (earlier tests) leaves a getter-only clipboard stub behind.
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    show(view());
    await ready();
    fireEvent.click(screen.getByRole("button", { name: "Copy YAML" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    expect(writeText).toHaveBeenCalledWith(toYaml(SPEC));
    expect(await screen.findByText("Copied")).toHaveAttribute("aria-live", "polite");
  });

  it("the scope sentence (S-32) foots both views", async () => {
    const user = userEvent.setup();
    show(view());
    await ready();
    expect(screen.getByText(POLICY_TAB.scope)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "YAML" }));
    expect(screen.getByText(POLICY_TAB.scope)).toBeInTheDocument();
  });
});

describe("PolicyTab: the run's wall preset line", () => {
  const withPreset = (wall_preset: RunDetail["wall_preset"]) => ({ ...RUN, wall_preset }) as RunDetail;

  it("names the preset, its audience and version under the source line", async () => {
    show(view(), { run: withPreset({ id: "sealed", name: "Sealed", scope: "builtin", version: 1 }) });
    await ready();
    expect(screen.getByTestId("wall-preset-run-line")).toHaveTextContent("Wall preset: Sealed (built in, version 1).");
  });

  it("says a personal wall preset, naming nothing, when the run read carries its scope alone", async () => {
    show(view(), { run: withPreset({ scope: "person" }) });
    await ready();
    const line = screen.getByTestId("wall-preset-run-line");
    expect(line).toHaveTextContent("Wall preset: a personal wall preset.");
    expect(line).not.toHaveTextContent("version");
  });

  it("draws no line for a run launched without a wall preset", async () => {
    show(view());
    await ready();
    expect(screen.queryByTestId("wall-preset-run-line")).toBeNull();
  });
});

describe("PolicyTab: a wall preset's changes sit under their own heading", () => {
  const mixed = view({
    changes: [
      change({ cause: "walls", field: "allowed_domains", removed: ["pypi.org"] }),
      change({ cause: "wall_preset", field: "allowed_domains", removed: ["pastebin.com"] }),
    ],
  });
  const headings = () => screen.getAllByRole("heading").map((h) => h.textContent);
  const entriesOf = (name: string) => within(screen.getByRole("heading", { name }).parentElement as HTMLElement);

  it("names an organisation preset, apart from the person's walls", async () => {
    show(mixed, { run: { ...RUN, wall_preset: { id: "o1", name: "Docs triage", scope: "org", version: 4 } } as RunDetail });
    await ready();
    expect(screen.getByRole("heading", { name: "Your walls" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Wall preset: Docs triage" })).toBeInTheDocument();
    expect(entriesOf("Your walls").getByText("pypi.org")).toBeInTheDocument();
    expect(entriesOf("Wall preset: Docs triage").getByText("pastebin.com")).toBeInTheDocument();
    expect(entriesOf("Your walls").queryByText("pastebin.com")).toBeNull();
    expect(entriesOf("Wall preset: Docs triage").queryByText("pypi.org")).toBeNull();
    expect(headings().filter((h) => h === "Your walls")).toHaveLength(1);
  });

  it("names no preset to a reader who gets the scope alone", async () => {
    show(mixed, { principal: "admin@acme.example", run: { ...RUN, wall_preset: { scope: "person" } } as RunDetail });
    await ready();
    expect(screen.queryByRole("heading", { name: "A personal wall preset" })).toBeNull();
    expect(screen.getByRole("heading", { name: "dana@acme.example's walls" })).toBeInTheDocument();
    // None of the preset's change rows shows, as an entry or as a chip on the spec.
    expect(screen.queryByText("pastebin.com")).toBeNull();
    expect(headings().some((h) => /wall preset/i.test(h))).toBe(false);
  });
});

describe("PolicyTab: P-63, P-62b and the group label", () => {
  const withPreset = (wall_preset: RunDetail["wall_preset"]) => ({ ...RUN, wall_preset }) as RunDetail;
  const sealed = { id: "sealed", name: "Sealed", scope: "builtin" as const, version: 1 };
  const policy = (over: Partial<RunPolicyView> = {}) =>
    view({
      spec: { allowed_domains: ["a.example.com"], push_rules: { deny_all: true }, git_push_any_branch: false } as never,
      provenance: { allowed_domains: { layer: "wall_preset" }, push_rules: { layer: "wall_preset" }, first_use_approval: { layer: "deployment" } },
      wall_preset: { ...sealed, narrowed: ["allowed_domains", "push_rules"] },
      ...over,
    });
  it("reads Pushes can't be stopped on this install from the policy view's pushes_unstoppable", async () => {
    show(policy({ pushes_unstoppable: true, spec: { allowed_domains: ["a.example.com"], git_push_any_branch: false, github_capabilities: ["code_read"] } as never }), { run: withPreset(sealed) });
    await ready();
    expect(within(screen.getByTestId("policy-summary")).getByText("Pushes can't be stopped on this install.")).toBeInTheDocument();
  });

  it("names a group preset's audience by the group's label, not its id", async () => {
    show(view(), { run: withPreset({ id: "g1", name: "Release freeze", scope: "group", group_id: "grp-77", group_label: "Platform", version: 2 }) });
    await ready();
    expect(screen.getByTestId("wall-preset-run-line")).toHaveTextContent("Wall preset: Release freeze (Platform group, version 2).");
    cleanup();
    show(view(), { run: withPreset({ id: "g1", name: "Release freeze", scope: "group", group_id: "grp-77", version: 2 }) });
    await ready();
    expect(screen.getByTestId("wall-preset-run-line")).toHaveTextContent("(grp-77 group, version 2)");
  });

  it("under deny_all the run page never says Pushes can't be stopped", async () => {
    show(policy({ pushes_unstoppable: true }), { run: withPreset(sealed) });
    await ready();
    const summary = within(screen.getByTestId("policy-summary"));
    expect(summary.queryByText("Pushes can't be stopped on this install.")).toBeNull();
    expect(summary.getByText("Every push refused")).toBeInTheDocument();
  });
});

describe("PolicyTab: secrets that went in as their value", () => {
  const row = (over: Partial<NonNullable<RunPolicyView["secrets_as_value"]>[number]> = {}) => ({
    kind: "env_secret",
    secret_name: "DEPLOY_TOKEN",
    host: "api.example.com",
    cause: "host_not_allowlisted",
    reason: "the host is not an exact entry of the run's allowlist",
    ...over,
  });

  it("draws nothing without rows", async () => {
    show(view());
    await ready();
    expect(screen.queryByTestId("policy-as-value")).toBeNull();
    expect(screen.queryByText(AS_VALUE.heading)).toBeNull();
  });

  it("shows each row with its kind, name, host and the board's sentence for the cause", async () => {
    show(view({ secrets_as_value: [row(), row({ kind: "file_secret", secret_name: "SIGNING_CERT", host: "build.example.com", cause: "value_multiline" })] }));
    await ready();
    const block = within(screen.getByTestId("policy-as-value"));
    expect(block.getByText("Went in as their value")).toBeInTheDocument();
    expect(block.getByText(AS_VALUE.lede)).toBeInTheDocument();
    expect(block.getByText("Environment secret")).toBeInTheDocument();
    expect(block.getByText("File secret")).toBeInTheDocument();
    expect(block.getByText("DEPLOY_TOKEN")).toBeInTheDocument();
    expect(block.getByText("api.example.com")).toBeInTheDocument();
    expect(block.getByText(AS_VALUE_CAUSE.host_not_allowlisted)).toBeInTheDocument();
    expect(block.getByText("The value runs over more than one line, so it can't go in a request header.")).toBeInTheDocument();
    expect(block.queryByText(AS_VALUE.toRunner)).toBeNull();
  });

  it("falls back to the row's own sentence for a row with no known cause", async () => {
    show(view({ secrets_as_value: [row({ cause: undefined }), row({ cause: "something_new", reason: "a newer reason" })] }));
    await ready();
    const block = within(screen.getByTestId("policy-as-value"));
    expect(block.getByText("the host is not an exact entry of the run's allowlist")).toBeInTheDocument();
    expect(block.getByText("a newer reason")).toBeInTheDocument();
  });

  it("marks a value the runner got", async () => {
    show(view({ secrets_as_value: [row({ delivery: "runner_resident", cause: "grant_unrecorded" })] }));
    await ready();
    expect(within(screen.getByTestId("policy-as-value")).getByText("Sent to the runner")).toBeInTheDocument();
  });

  it("the hidden name renders the moved HiddenChip, never inline text", async () => {
    show(view({ secrets_as_value: [row({ secret_name: undefined })] }));
    await ready();
    const block = within(screen.getByTestId("policy-as-value"));
    const chip = block.getByRole("note", { name: "Hidden. Only admins can see this." });
    expect(chip).toHaveAttribute("tabindex", "0");
    expect(chip).toHaveTextContent("Hidden");
    expect(block.queryByText("DEPLOY_TOKEN")).toBeNull();
  });

  it('shows "Showing the first 50." when truncated', async () => {
    show(view({ secrets_as_value: [row()], secrets_as_value_truncated: true }));
    await ready();
    expect(within(screen.getByTestId("policy-as-value")).getByText("Showing the first 50.")).toBeInTheDocument();
  });

  it('does not show "Showing the first 50." when the list is whole', async () => {
    show(view({ secrets_as_value: [row()] }));
    await ready();
    expect(screen.queryByText("Showing the first 50.")).toBeNull();
  });
});

describe("PolicyTab — folders from your computer", () => {
  it("gives the summary each wall's layer from the run's sync view", async () => {
    const run = { ...RUN, sync: { open: [], max_pull_bytes: 256 * 1024 * 1024, wall_layers: { max_pull_mib: { layer: "boundary" } } } } as RunDetail;
    show(view({ spec: { ...SPEC, local_folders: { max_pull_mib: 256 } } }), { run });
    const summary = within(await screen.findByTestId("policy-summary"));
    expect(summary.getByText("Folders from your computer")).toBeInTheDocument();
    expect(summary.getByText("Wardyn boundary").closest("li")).toHaveTextContent("Brings back up to 256.0 MB per session");
  });

  it("a run whose sync view names no layer shows the walls with no chip", async () => {
    show(view({ spec: { ...SPEC, local_folders: { deny_pull: true } } }));
    const summary = within(await screen.findByTestId("policy-summary"));
    expect(summary.getByText("Changes in the sandbox don't sync back to your computer")).toBeInTheDocument();
    expect(summary.queryByText("Wardyn boundary")).toBeNull();
  });
});

describe("PolicyTab: an agent's rules sit under their own heading", () => {
  const rules = view({
    changes: [
      change({ cause: "walls", field: "allowed_domains", removed: ["pypi.org"] }),
      change({ cause: "agent_rules", agent: "claude-code", field: "denied_domains", added: ["pastebin.com"] }),
      change({ cause: "agent_rules", agent: "codex", field: "allowed_domains", removed: ["npm.example"] }),
    ],
  });

  it("names each agent, apart from the person's walls", async () => {
    shell.harnesses = [{ id: "claude-code", display: "Claude Code" }];
    try {
      show(rules);
      await ready();
      const entriesOf = (name: string) => within(screen.getByRole("heading", { name }).parentElement as HTMLElement);
      expect(entriesOf("Your organisation's rules for Claude Code").getByText("pastebin.com")).toBeInTheDocument();
      expect(entriesOf("Your organisation's rules for codex").getByText("npm.example")).toBeInTheDocument();
      expect(entriesOf("Your walls").queryByText("pastebin.com")).toBeNull();
    } finally {
      shell.harnesses = null;
    }
  });
});
