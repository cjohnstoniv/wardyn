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
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { RunDetail, RunPolicySpec, RunPolicyView } from "../../../lib/types";

const getPolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { getPolicy: (...a: unknown[]) => getPolicyMock(...a) },
}));

// The shell's setup status names the agents; null (the default) is a console that has not read it, so the chip says the id.
const shell = vi.hoisted(() => ({ harnesses: null as { id: string; display: string }[] | null }));
vi.mock("../../wardyn/model-access-context", () => ({
  useShellSetupStatus: () => ({ status: shell.harnesses ? { harnesses: shell.harnesses } : null, refresh: () => undefined }),
}));

import { toYaml } from "../../wardyn/yaml-block";
import { OperatorProvider } from "../../wardyn/operator-context";
import { PolicyTab } from "./policy-tab";
import { POLICY_TAB } from "./policy-tab-copy";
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

async function ready() {
  await screen.findByTestId("run-policy-tab");
}

beforeEach(() => {
  cleanup();
  getPolicyMock.mockReset();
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
