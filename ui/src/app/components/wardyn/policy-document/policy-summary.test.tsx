/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { render, screen, within } from "@testing-library/react";
import type { RunPolicySpec } from "../../../lib/types";
import { PolicySummary, specIsRedacted, type PolicyChangeMarks } from "./policy-summary";
import { SUMMARY, POLICY_TAB, IP_LITERALS } from "../../screens/run-detail/policy-tab-copy";
import { POLICY_DOCUMENT } from "../copy/policy-document";

// Every key a RunPolicySpec has, each carrying something the Summary shows.
const FULL = {
  min_confinement_class: "CC2",
  allowed_domains: ["api.example.com", "registry.example.org"],
  denied_domains: ["blocked.example.net"],
  first_use_approval: "deny_with_review",
  first_use_hold_seconds: 45,
  max_holds: 3,
  allowed_methods: ["GET", "POST"],
  llm_inspection: { mode: "block" },
  eligible_grants: [
    { kind: "github_token", scope: { repos: ["acme/api"] }, requires_approval: false },
    { kind: "github_token", scope: { repos: ["acme/web"] }, requires_approval: true },
    { kind: "git_pat", scope: { host: "git.example.com", access: "read", repos: ["team/app"] }, requires_approval: false },
    { kind: "env_secret", scope: { secret_name: "registry-token" }, requires_approval: false },
  ],
  azure_devops_capabilities: ["code_read"],
  workspace_mounts: [
    { source: "/srv/shared", target: "/mnt/shared", read_only: true },
    { source: "/srv/out", target: "/mnt/out", read_only: false },
  ],
  workspace_repos: [{ repo: "acme/api", ref: "main", target: "work/api" }],
  tool_rules: [
    { tool: "Bash", effect: "hold" },
    { tool: "Read", effect: "allow" },
    { tool: "*", effect: "deny" },
  ],
  push_rules: { deny_paths: [".github/**"], require_review_paths: ["payments/**"] },
  git_push_any_branch: false,
  ui_apps: [{ name: "web", port: 3000, path: "/app" }],
  resources: { cpu_millis: 2000, memory_mib: 4096, pids_limit: 512, disk_mib: 10240 },
  auto_stop_after_sec: 3600,
} as unknown as RunPolicySpec;

function section(heading: string): HTMLElement {
  return screen.getByRole("heading", { name: heading, level: 3 }).parentElement!;
}

// The value cell beside a label, found by the label's <dt>.
function row(heading: string, label: string): HTMLElement {
  const dt = within(section(heading)).getAllByText(label).find((el) => el.tagName === "DT");
  if (!dt) throw new Error(`no row "${label}" under "${heading}"`);
  return dt.nextElementSibling as HTMLElement;
}

describe("PolicySummary — plain names for every key", () => {
  it("shows every known key under its display name, in headed sections", () => {
    render(<PolicySummary spec={FULL} />);
    expect(screen.getAllByRole("heading", { level: 3 }).map((h) => h.textContent)).toEqual([
      "Barrier",
      "Network",
      "Credentials",
      "Azure DevOps access",
      SUMMARY.files,
      SUMMARY.tools,
      "Apps",
      "Limits",
    ]);
    expect(row("Barrier", "Minimum")).toHaveTextContent("Wall");
    expect(row("Network", "Allowed hosts")).toHaveTextContent("api.example.comregistry.example.org");
    expect(row("Network", "Blocked hosts")).toHaveTextContent("blocked.example.net");
    expect(row("Network", "Any other host")).toHaveTextContent(
      SUMMARY.refusedThenApproval + "Held for up to 45 seconds while someone decides",
    );
    expect(row("Network", "Holds at once")).toHaveTextContent("3");
    expect(row("Network", "Request types")).toHaveTextContent("GET, POST");
    expect(row("Network", SUMMARY.traffic)).toHaveTextContent("On");
    expect(row("Credentials", "Environment secret")).toHaveTextContent("registry-token");
    expect(row(SUMMARY.files, "Folders from the host")).toHaveTextContent(
      "/mnt/shared ← /srv/shared · Read-only" + "/mnt/out ← /srv/out",
    );
    expect(row(SUMMARY.files, "Repositories")).toHaveTextContent("acme/api at main → work/api");
    expect(row(SUMMARY.tools, "Tool rules")).toHaveTextContent("Bash — held" + "Read — allowed" + "Anything else is denied.");
    expect(row(SUMMARY.tools, "Deny")).toHaveTextContent(".github/**");
    expect(row(SUMMARY.tools, "Hold for review")).toHaveTextContent("payments/**");
    // The fixture's one capability list holds no code_write: that forge only is named, the other keeps its branch line.
    expect(row(SUMMARY.tools, "Pushes")).toHaveTextContent(/no pushes \(no write access\)/);
    expect(row("Apps", "UI apps")).toHaveTextContent("web → localhost:3000/app");
    expect(row("Limits", "CPU")).toHaveTextContent("2 CPU");
    expect(row("Limits", "Memory")).toHaveTextContent("4096 MiB");
    expect(row("Limits", "Processes")).toHaveTextContent("512");
    expect(row("Limits", "Disk")).toHaveTextContent("10240 MiB");
    expect(row("Limits", "When idle")).toHaveTextContent("Stops after 60 minutes");
    // The real one-line summary, under its one title.
    expect(within(section("Azure DevOps access")).getByTestId("ado-access-summary")).toBeInTheDocument();
  });

  it("never prints a raw key for a key it knows", () => {
    const { container } = render(<PolicySummary spec={FULL} />);
    for (const key of Object.keys(FULL)) expect(container).not.toHaveTextContent(key);
    expect(screen.queryByRole("heading", { name: POLICY_DOCUMENT.OTHER_SETTINGS })).toBeNull();
  });


  it("marks a desktop app declared by kind, and leaves an app of no kind unmarked", () => {
    const apps = [{ name: "desk", port: 6080, path: "/", kind: "desktop" }, { name: "web", port: 3000, path: "/app" }];
    render(<PolicySummary spec={{ ui_apps: apps } as unknown as RunPolicySpec} />);
    expect(row("Apps", "UI apps")).toHaveTextContent("desk (desktop) → localhost:6080/");
    expect(row("Apps", "UI apps")).toHaveTextContent("web → localhost:3000/app");
    expect(row("Apps", "UI apps")).not.toHaveTextContent("web (desktop)");
  });
  it("an unknown key shows under its raw name in Other settings, never hidden", () => {
    render(<PolicySummary spec={{ allowed_domains: [], future_knob: { level: 2 } } as unknown as RunPolicySpec} />);
    expect(row(POLICY_DOCUMENT.OTHER_SETTINGS, "future_knob")).toHaveTextContent('{"level":2}');
  });

  it("a known key holding the wrong shape is shown raw, not read as something else", () => {
    render(<PolicySummary spec={{ allowed_domains: "api.example.com", tool_rules: "all" } as unknown as RunPolicySpec} />);
    expect(row(POLICY_DOCUMENT.OTHER_SETTINGS, "allowed_domains")).toHaveTextContent('"api.example.com"');
    expect(row(POLICY_DOCUMENT.OTHER_SETTINGS, "tool_rules")).toHaveTextContent('"all"');
    expect(screen.queryByRole("heading", { name: "Network" })).toBeNull();
  });

  it("uses the body text size for labels and values", () => {
    render(<PolicySummary spec={FULL} />);
    const value = row("Barrier", "Minimum");
    expect(value.previousElementSibling).toHaveClass("text-sm");
    expect(within(value).getByText("Wall").closest("li")).toHaveClass("text-sm");
  });
});

describe("PolicySummary — each repeated key is one title with a list", () => {
  it("lists hosts, grants of one kind, folders and tool rules under a single title each", () => {
    render(<PolicySummary spec={FULL} />);
    for (const [heading, label, n] of [
      ["Network", "Allowed hosts", 2],
      ["Credentials", "GitHub access", 2],
      [SUMMARY.files, "Folders from the host", 2],
      [SUMMARY.tools, "Tool rules", 3],
    ] as const) {
      expect(within(section(heading)).getAllByText(label)).toHaveLength(1);
      expect(within(row(heading, label)).getAllByRole("listitem")).toHaveLength(n);
    }
  });

  it("keeps what narrows a git access token and what needs approval", () => {
    render(<PolicySummary spec={FULL} />);
    const pat = row("Credentials", "Git access token");
    expect(pat).toHaveTextContent("git.example.com");
    expect(pat).toHaveTextContent("Read-only");
    expect(pat).toHaveTextContent("team/app");
    expect(row("Credentials", "GitHub access")).toHaveTextContent("acme/web" + "Needs approval");
  });

  it("an empty allow-list reads None, and allow-all reads in block-list terms", () => {
    const { unmount } = render(<PolicySummary spec={{ allowed_domains: [] } as unknown as RunPolicySpec} />);
    expect(row("Network", "Allowed hosts")).toHaveTextContent("None");
    unmount();
    render(<PolicySummary spec={{ allowed_domains: ["a.example"], allow_all_egress: true } as unknown as RunPolicySpec} />);
    expect(row("Network", "Allowed hosts")).toHaveTextContent(POLICY_DOCUMENT.ALLOW_ALL);
    expect(row("Network", "Allowed hosts")).not.toHaveTextContent("a.example");
  });

  it("the * default shows only where the policy spells it out", () => {
    render(<PolicySummary spec={{ tool_rules: [{ tool: "Bash", effect: "deny" }] } as unknown as RunPolicySpec} />);
    expect(within(row(SUMMARY.tools, "Tool rules")).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "Bash — denied",
    ]);
  });

  it("reads the legacy boolean first_use_approval the way the wire does", () => {
    const { unmount } = render(<PolicySummary spec={{ first_use_approval: true } as unknown as RunPolicySpec} />);
    expect(row("Network", "Any other host")).toHaveTextContent(SUMMARY.refusedThenApproval);
    unmount();
    render(<PolicySummary spec={{ first_use_approval: false } as unknown as RunPolicySpec} />);
    expect(row("Network", "Any other host")).toHaveTextContent("Refused");
    expect(screen.queryByRole("heading", { name: POLICY_DOCUMENT.OTHER_SETTINGS })).toBeNull();
  });

  // The hold has a display name of its own; without a mode it must not fall to its raw key.
  it("shows a hold with no first-use mode under Any other host, not under its raw key", () => {
    const { container } = render(<PolicySummary spec={{ first_use_hold_seconds: 45 } as unknown as RunPolicySpec} />);
    expect(within(row("Network", "Any other host")).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "Held for up to 45 seconds while someone decides",
    ]);
    expect(container).not.toHaveTextContent("first_use_hold_seconds");
    expect(screen.queryByRole("heading", { name: POLICY_DOCUMENT.OTHER_SETTINGS })).toBeNull();
  });

  it("a held connection states its own wait once", () => {
    render(
      <PolicySummary
        spec={{ first_use_approval: "wait_for_review", first_use_hold_seconds: 20 } as unknown as RunPolicySpec}
      />,
    );
    expect(within(row("Network", "Any other host")).getAllByRole("listitem")).toHaveLength(1);
    expect(row("Network", "Any other host")).toHaveTextContent("Held for up to 20 seconds while someone decides");
  });

  it("an empty policy says None rather than drawing empty sections", () => {
    render(<PolicySummary spec={{} as RunPolicySpec} />);
    expect(screen.getByText("None")).toBeInTheDocument();
    expect(screen.queryByRole("heading")).toBeNull();
  });
});

describe("PolicySummary — facts, launch checks, marks and hidden values", () => {
  it("a run's used class and a draft's requested class are separate rows", () => {
    const { unmount } = render(<PolicySummary spec={FULL} facts={{ usedClass: "CC3" }} />);
    expect(row("Barrier", "This run used")).toHaveTextContent("Vault");
    expect(within(section("Barrier")).queryByText(POLICY_DOCUMENT.REQUESTED_CLASS)).toBeNull();
    unmount();
    render(<PolicySummary spec={FULL} facts={{ requestedClass: "CC1" }} />);
    expect(row("Barrier", POLICY_DOCUMENT.REQUESTED_CLASS)).toHaveTextContent("Fence");
    expect(within(section("Barrier")).queryByText("This run used")).toBeNull();
  });

  it("launch-only checks are one list under Checked at launch", () => {
    render(
      <PolicySummary
        spec={FULL}
        pending={[
          "task",
          "model_provider_selection",
          "credential_liveness",
          "autonomy",
          "tool_approvals",
          "runner_confinement",
          "drive_readiness",
          "dispatch_egress",
        ]}
      />,
    );
    const checks = section("Checked at launch");
    expect(within(checks).getAllByText("Not checked in this preview.")).toHaveLength(1);
    expect(within(checks).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "Task",
      "Model provider",
      "Credentials still valid",
      "Autonomy",
      "Tool approvals",
      "Barrier on the runner",
      "Drive ready",
      "Hosts added at dispatch",
    ]);
  });

  it("flags what launch added, and lists what it removed from the host lists", () => {
    const marks: PolicyChangeMarks = {
      of: (field, entry) => (field === "allowed_domains" && entry === "registry.example.org" ? "added" : undefined),
      removed: (field) => (field === "allowed_domains" ? ["packages.example.net"] : []),
    };
    render(<PolicySummary spec={FULL} marks={marks} />);
    const hosts = row("Network", "Allowed hosts");
    expect(within(hosts).getByText("registry.example.org").closest("li")).toHaveTextContent(POLICY_TAB.chipAdded);
    expect(within(hosts).getByText("api.example.com").closest("li")).not.toHaveTextContent(POLICY_TAB.chipAdded);
    expect(within(hosts).getByText("packages.example.net").closest("li")).toHaveTextContent(POLICY_TAB.chipRemoved);
  });

  it("a hidden folder source and a hidden secret read Hidden, with the reason reachable by keyboard", () => {
    const spec = {
      workspace_mounts: [{ source: "<redacted>", target: "/mnt/shared", read_only: true }],
      eligible_grants: [{ kind: "env_secret", scope: { secret_name: "<redacted>" }, requires_approval: false }],
    } as unknown as RunPolicySpec;
    const { container } = render(<PolicySummary spec={spec} />);
    const folder = row(SUMMARY.files, "Folders from the host");
    expect(folder).toHaveTextContent("/mnt/shared · Read-only" + "Hidden");
    // A host path is the super admin's alone; a secret name is hidden only below the security tier.
    const mount = within(folder).getByRole("note", { name: "Hidden. Only a super admin can see this." });
    expect(mount).toHaveAttribute("title", POLICY_TAB.mountHiddenTip);
    expect(mount).toHaveAttribute("tabindex", "0");
    const notes = screen.getAllByRole("note", { name: "Hidden. Only admins can see this." });
    expect(notes).toHaveLength(1);
    expect(notes[0]).toHaveAttribute("title", "Only admins can see this.");
    expect(notes[0]).toHaveAttribute("tabindex", "0");
    expect(container).not.toHaveTextContent("<redacted>");
    expect(specIsRedacted(spec)).toBe(true);
    expect(specIsRedacted(FULL)).toBe(false);
  });

  it("takes its heading level from where the document sits", () => {
    render(<PolicySummary spec={FULL} headingLevel={4} />);
    expect(screen.getByRole("heading", { name: "Network", level: 4 })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { level: 3 })).toBeNull();
  });
});

describe("PolicySummary — push limits (#2601)", () => {
  it("shows an enforced file-size limit, hold wait and inspected-pack size with no path rules", () => {
    const spec = { push_rules: { max_file_size_mib: 5, hold_seconds: 300, max_inspect_pack_mib: 32 } } as unknown as RunPolicySpec;
    render(<PolicySummary spec={spec} />);
    expect(row(SUMMARY.tools, "Largest file")).toHaveTextContent("5 MiB");
    expect(row(SUMMARY.tools, "Hold waits")).toHaveTextContent("300 seconds");
    expect(row(SUMMARY.tools, SUMMARY.pushInspectPack)).toHaveTextContent("32 MiB");
  });
});

describe("PolicySummary — the IP-address switch", () => {
  const ON = IP_LITERALS.on;
  const OFF = "This setting adds no IP-address restriction.";
  const withIp = (v: unknown) => ({ ...FULL, refuse_ip_literals: v }) as unknown as RunPolicySpec;

  it("reads a present true and a present false as a Network row, not as an Other setting", () => {
    const { unmount } = render(<PolicySummary spec={withIp(true)} />);
    expect(row("Network", "IP addresses")).toHaveTextContent(ON);
    expect(screen.queryByText("refuse_ip_literals")).toBeNull();
    unmount();
    render(<PolicySummary spec={withIp(false)} />);
    expect(row("Network", "IP addresses")).toHaveTextContent(OFF);
    expect(screen.queryByText("refuse_ip_literals")).toBeNull();
  });

  it("shows no row when the document omits it, and never invents an off value", () => {
    render(<PolicySummary spec={FULL} />);
    expect(screen.queryByText("IP addresses")).toBeNull();
    expect(screen.queryByText(OFF)).toBeNull();
    expect(screen.queryByText("refuse_ip_literals")).toBeNull();
  });

  it("flags an addition, and lists a removed value as a struck entry that makes no claim about the policy now", () => {
    const marks: PolicyChangeMarks = {
      of: (field, entry) => (field === "refuse_ip_literals" && entry === "false" ? "added" : undefined),
      removed: (field) => (field === "refuse_ip_literals" ? ["true"] : []),
    };
    render(<PolicySummary spec={withIp(false)} marks={marks} />);
    const r = row("Network", "IP addresses");
    expect(within(r).getByText(OFF).closest("li")).toHaveTextContent(POLICY_TAB.chipAdded);
    expect(within(r).getByText(ON).closest("li")).toHaveTextContent(POLICY_TAB.chipRemoved);
  });

  it("shows a switch turned off that the wire omits as its struck removed value, and claims no current value", () => {
    const marks: PolicyChangeMarks = { of: () => undefined, removed: (field) => (field === "refuse_ip_literals" ? ["true"] : []) };
    render(<PolicySummary spec={FULL} marks={marks} />);
    const r = row("Network", "IP addresses");
    expect(within(r).getByText(ON).closest("li")).toHaveTextContent(POLICY_TAB.chipRemoved);
    expect(within(r).queryByText(OFF)).toBeNull();
  });
});
