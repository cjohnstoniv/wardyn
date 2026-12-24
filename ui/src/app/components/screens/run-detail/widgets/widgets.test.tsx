/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import type { AgentRun, AuditEvent, CredentialGrant, EgressDecision } from "../../../../lib/types";

const getFilesMock = vi.fn();
const getResourcesMock = vi.fn();
vi.mock("../../../../lib/api/runs", () => ({
  runs: {
    getFiles: (...a: unknown[]) => getFilesMock(...a),
    getResources: (...a: unknown[]) => getResourcesMock(...a),
    getModelUsage: () => Promise.resolve({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
  },
}));

// The Sync rows ask /healthz whether SSH is on; every other suite here answers "no SSH".
const healthMock = vi.fn();
vi.mock("../../../../lib/api/health", () => ({ health: { health: (...a: unknown[]) => healthMock(...a) } }));

// The Sync rows read their audit rows by action too; every other suite here has none.
const listAuditMock = vi.fn();
vi.mock("../../../../lib/api/audit", async (importOriginal) => {
  const m = await importOriginal<Record<string, unknown>>();
  return { ...m, audit: { ...(m.audit as object), listAudit: (...a: unknown[]) => listAuditMock(...a) } };
});

import { HttpError } from "../../../../lib/api/core";
import { RUN_COCKPIT } from "../../../wardyn/copy";
import { MCP_ROW, MCP_SERVERS } from "../../../wardyn/copy/run-detail/mcp-servers";
import { EgressWidget } from "./egress";
import type { SpooledEgressDecision } from "../../../../lib/api/audit";
import { FilesChangedWidget } from "./files-changed";
import { SandboxWidget } from "./sandbox";
import { CredentialsWidget } from "./credentials";
import { IdentityWidget } from "./identity";
import { aheadByHours } from "../../../../lib/test-clock";

beforeEach(() => {
  getFilesMock.mockReset();
  getResourcesMock.mockReset();
  healthMock.mockReset().mockResolvedValue({ status: "ok" });
  listAuditMock.mockReset().mockResolvedValue([]);
});

describe("SandboxWidget", () => {
  it("renders the unavailable copy for an absent metric, never a literal 0", async () => {
    // memory_used_bytes is absent on purpose; every other metric is non-zero
    // so a stray "0" in the DOM can only have come from the memory metric.
    getResourcesMock.mockResolvedValue({
      cpu_percent: 38,
      disk_used_bytes: 2_000_000_000,
      process_count: 14,
    });
    render(<SandboxWidget runId="r1" live={true} />);

    expect(await screen.findByText(RUN_COCKPIT.metricUnavailable)).toBeInTheDocument();
    expect(screen.queryByText("0")).not.toBeInTheDocument();
    expect(screen.queryByText("0%")).not.toBeInTheDocument();
  });

  it("shows the exec-unsupported copy on a 501", async () => {
    getResourcesMock.mockRejectedValue(new HttpError(501, "no exec primitive"));
    render(<SandboxWidget runId="r1" live={true} />);
    expect(await screen.findByText(RUN_COCKPIT.execUnsupported)).toBeInTheDocument();
  });

  // The same widgets render on a run that has ended, so the sentence must not say "while it's running" (#2914).
  it("words the exec-unsupported copy for a run in any state", async () => {
    getResourcesMock.mockRejectedValue(new HttpError(501, "no exec primitive"));
    render(<SandboxWidget runId="r1" live={false} />);
    const line = await screen.findByText(RUN_COCKPIT.execUnsupported);
    expect(line.textContent).not.toMatch(/while it's running/);
  });

  // RL-13 (long-holds design rev 4 §8): "a warning at 80% where the cap is
  // enforced" — the disk_cap_bytes backend sends ONLY when a driver actually
  // enforces one.
  it("warns at >=80% of disk_cap_bytes, when the backend sent one", async () => {
    getResourcesMock.mockResolvedValue({
      disk_used_bytes: 900,
      disk_cap_bytes: 1000, // 90%
    });
    render(<SandboxWidget runId="r1" live={true} />);
    expect(await screen.findByText(RUN_COCKPIT.diskNearCap)).toBeInTheDocument();
  });

  it("does not warn below 80%, even with a cap present", async () => {
    getResourcesMock.mockResolvedValue({
      disk_used_bytes: 500,
      disk_cap_bytes: 1000, // 50%
    });
    render(<SandboxWidget runId="r1" live={true} />);
    await screen.findByText("Disk");
    expect(screen.queryByText(RUN_COCKPIT.diskNearCap)).not.toBeInTheDocument();
  });

  it("never warns with no disk_cap_bytes, however high disk_used_bytes is — an unenforced cap is not a denominator", async () => {
    getResourcesMock.mockResolvedValue({
      disk_used_bytes: 999_000_000_000,
    });
    render(<SandboxWidget runId="r1" live={true} />);
    await screen.findByText("Disk");
    expect(screen.queryByText(RUN_COCKPIT.diskNearCap)).not.toBeInTheDocument();
  });

  it("falls back to disk_written_bytes, labeled written, when disk_used_bytes is absent", async () => {
    getResourcesMock.mockResolvedValue({
      disk_written_bytes: 2_000_000_000,
      disk_cap_bytes: 1000, // never a denominator without a used reading
    });
    render(<SandboxWidget runId="r1" live={true} />);
    await screen.findByText("Disk");
    expect(screen.getByText(`1.9 GB ${RUN_COCKPIT.diskWrittenSuffix}`)).toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.diskNearCap)).not.toBeInTheDocument();
  });
});

describe("SandboxWidget on a macOS VM run (#3924)", () => {
  const GiB = 1024 ** 3;

  it("says the numbers are the guest's and shows memory in GB, in use against the allocation", async () => {
    getResourcesMock.mockResolvedValue({
      cpu_percent: 29,
      memory_used_bytes: 7.9 * GiB,
      memory_limit_bytes: 8 * GiB,
      disk_used_bytes: 2_000_000_000,
      process_count: 412,
    });
    render(<SandboxWidget runId="r1" live={true} macOS />);
    expect(await screen.findByText(RUN_COCKPIT.sandboxGuestReported)).toBeInTheDocument();
    expect(screen.getByText("7.9 GB / 8.0 GB")).toBeInTheDocument();
    expect(screen.getByText("412")).toBeInTheDocument();
  });

  it("shows a guest's disk in GB from 1 GiB, with no invented total, and leaves a small disk alone", async () => {
    getResourcesMock.mockResolvedValue({ disk_used_bytes: 27739.5 * 1024 ** 2 });
    const { unmount } = render(<SandboxWidget runId="r1" live={true} macOS />);
    expect(await screen.findByText("27.1 GB")).toBeInTheDocument();
    unmount();
    getResourcesMock.mockResolvedValue({ disk_used_bytes: 500 * 1024 ** 2 });
    render(<SandboxWidget runId="r1" live={true} macOS />);
    expect(await screen.findByText("500.0 MB")).toBeInTheDocument();
  });

  it("shows a Linux sandbox's memory and disk in GB from 1 GiB, MB below, and the written total too", async () => {
    getResourcesMock.mockResolvedValue({
      memory_used_bytes: 512 * 1024 ** 2,
      memory_limit_bytes: 2 * GiB,
      disk_used_bytes: 2.1 * GiB,
      disk_cap_bytes: 10 * GiB,
    });
    const { unmount } = render(<SandboxWidget runId="r1" live={true} />);
    expect(await screen.findByText("2.1 GB / 10.0 GB")).toBeInTheDocument();
    expect(screen.getByText("512.0 MB / 2.0 GB")).toBeInTheDocument();
    unmount();
    getResourcesMock.mockResolvedValue({ disk_written_bytes: 3 * GiB });
    render(<SandboxWidget runId="r1" live={true} />);
    expect(await screen.findByText(new RegExp(`^3\\.0 GB ${RUN_COCKPIT.diskWrittenSuffix}`))).toBeInTheDocument();
  });

  it("raises no warning from a guest's numbers, however full", async () => {
    getResourcesMock.mockResolvedValue({ memory_used_bytes: 8 * GiB, memory_limit_bytes: 8 * GiB, disk_used_bytes: 999 * GiB });
    render(<SandboxWidget runId="r1" live={true} macOS />);
    await screen.findByText(RUN_COCKPIT.sandboxGuestReported);
    expect(screen.queryByText(RUN_COCKPIT.diskNearCap)).not.toBeInTheDocument();
  });

  it("keeps the unavailable line for what the guest did not report", async () => {
    getResourcesMock.mockResolvedValue({ memory_used_bytes: GiB, memory_limit_bytes: 8 * GiB });
    render(<SandboxWidget runId="r1" live={true} macOS />);
    await screen.findByText(RUN_COCKPIT.sandboxGuestReported);
    expect(screen.getAllByText(RUN_COCKPIT.metricUnavailable)).toHaveLength(3);
    expect(screen.queryByText("0")).not.toBeInTheDocument();
  });

  it("renders an answer with no numbers as today: all unavailable, nothing to attribute", async () => {
    getResourcesMock.mockResolvedValue({});
    render(<SandboxWidget runId="r1" live={true} macOS />);
    expect(await screen.findAllByText(RUN_COCKPIT.metricUnavailable)).toHaveLength(4);
    expect(screen.queryByText(RUN_COCKPIT.sandboxGuestReported)).not.toBeInTheDocument();
  });

  it("shows memory in GB on any other run too, and still raises no guest line", async () => {
    getResourcesMock.mockResolvedValue({ memory_used_bytes: GiB, memory_limit_bytes: 8 * GiB });
    render(<SandboxWidget runId="r1" live={true} />);
    expect(await screen.findByText("1.0 GB / 8.0 GB")).toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.sandboxGuestReported)).not.toBeInTheDocument();
  });
});

describe("FilesChangedWidget", () => {
  it("renders a binary file as 'binary' — never a +0/−0 stat", async () => {
    getFilesMock.mockResolvedValue({
      vcs: "git",
      files: [{ path: "assets/logo.png", status: "M", binary: true }],
      truncated: false,
    });
    render(<FilesChangedWidget runId="r1" live={true} />);

    expect(await screen.findByText("binary")).toBeInTheDocument();
    expect(screen.queryByText(/\+0/)).not.toBeInTheDocument();
    expect(screen.queryByText(/−0/)).not.toBeInTheDocument();
  });

  it("shows the no-VCS copy when the workspace isn't a git repo", async () => {
    getFilesMock.mockResolvedValue({ vcs: "none", files: [], truncated: false });
    render(<FilesChangedWidget runId="r1" live={true} />);
    expect(await screen.findByText(RUN_COCKPIT.noVcs(undefined))).toBeInTheDocument();
  });

  // The mount target is configurable per workspace source, so "not a git
  // repository" alone cannot be told apart from "we looked in the wrong
  // directory" — and that mistake would otherwise be completely silent. When
  // the daemon reports which path it inspected, the widget must NAME it.
  it("names the inspected directory when the daemon reports one", async () => {
    getFilesMock.mockResolvedValue({
      vcs: "none",
      files: [],
      truncated: false,
      path: "/srv/custom-target",
    });
    render(<FilesChangedWidget runId="r1" live={true} />);
    expect(await screen.findByText(/\/srv\/custom-target/)).toBeInTheDocument();
  });

  it("shows the exec-unsupported copy on a 501", async () => {
    getFilesMock.mockRejectedValue(new HttpError(501, "no exec primitive"));
    render(<FilesChangedWidget runId="r1" live={true} />);
    expect(await screen.findByText(RUN_COCKPIT.execUnsupported)).toBeInTheDocument();
  });

  it("surfaces a server-truncated list instead of rendering it as complete", async () => {
    getFilesMock.mockResolvedValue({
      vcs: "git",
      files: [{ path: "a.go", status: "M", added: 3, deleted: 1 }],
      truncated: true,
    });
    render(<FilesChangedWidget runId="r1" live={true} />);
    expect(await screen.findByText(/partial/i)).toBeInTheDocument();
  });
});

describe("CredentialsWidget", () => {
  it("does NOT render a denied credential.mint as brokered", async () => {
    const grants: CredentialGrant[] = [];
    const audit: AuditEvent[] = [
      {
        id: "e1",
        time: aheadByHours(-1),
        actor_type: "system",
        actor: "broker",
        action: "credential.mint",
        outcome: "denied",
        target: "api_key:api.anthropic.com",
      },
    ];
    render(<CredentialsWidget grants={grants} audit={audit} />);

    expect(screen.queryByText("brokered")).not.toBeInTheDocument();
    expect(await screen.findByText(/0 eligible · 0 minted/)).toBeInTheDocument();
  });

  it("renders a successful credential.mint as brokered", async () => {
    const grants: CredentialGrant[] = [];
    const audit: AuditEvent[] = [
      {
        id: "e2",
        time: aheadByHours(-1),
        actor_type: "system",
        actor: "broker",
        action: "credential.mint",
        outcome: "success",
        target: "api_key:api.anthropic.com",
      },
    ];
    render(<CredentialsWidget grants={grants} audit={audit} />);
    expect(await screen.findByText("brokered")).toBeInTheDocument();
  });

  // #3037: a grant reads as a sentence; the API's JSON is only behind Details.
  it("reads a GitHub token grant as a sentence, with the JSON only under Details", async () => {
    const grants: CredentialGrant[] = [
      {
        id: "g2",
        scope: 'github_token {"repos":[],"permissions":{"contents":"read"}}',
        audience: "github_token",
        state: "active",
        scopeData: { repos: [], permissions: { contents: "read" } },
      },
    ];
    render(<CredentialsWidget grants={grants} audit={[]} />);
    const row = await screen.findByTestId("credential-grant");
    expect(within(row).getByText("GitHub token · read contents · no repositories listed")).toBeInTheDocument();
    const details = row.querySelector("details")!;
    expect(details).not.toHaveAttribute("open");
    expect(within(details).getByText(RUN_COCKPIT.credentialDetails)).toBeInTheDocument();
    expect(details.querySelector("pre")).toHaveTextContent('"contents": "read"');
    // The visible line outside Details carries no braces.
    expect(row.querySelector("span.truncate")).not.toHaveTextContent(/[{}]/);
  });

  // A GitHub CLI grant carries capabilities, not permissions; a writing capability shows the amber chip.
  it("flags a GitHub CLI grant that may write", async () => {
    const grants: CredentialGrant[] = [
      {
        id: "g3",
        scope: "github_token",
        audience: "github_token",
        state: "active",
        scopeData: { repos: ["acme/api"], api: true, capabilities: ["code_read", "pr"] },
      },
      {
        id: "g4",
        scope: "github_token",
        audience: "github_token",
        state: "active",
        scopeData: { repos: ["acme/web"], api: true, capabilities: ["code_read"] },
      },
    ];
    render(<CredentialsWidget grants={grants} audit={[]} />);
    const rows = await screen.findAllByTestId("credential-grant");
    expect(within(rows[0]).getByText("grants write")).toBeInTheDocument();
    expect(within(rows[1]).queryByText("grants write")).not.toBeInTheDocument();
  });

  it("the lede says what the run may request and that the kind decides whether a credential enters the sandbox", async () => {
    render(<CredentialsWidget grants={[]} audit={[]} />);
    expect(await screen.findByText(RUN_COCKPIT.credentialsEligibility)).toBeInTheDocument();
    expect(RUN_COCKPIT.credentialsEligibility).toMatch(/readable inside the sandbox/);
    expect(RUN_COCKPIT.credentialsEligibility).not.toMatch(/never/i);
  });

  it("claims no delivery for an ssh_key grant, whose key the sandbox can read", async () => {
    const grants: CredentialGrant[] = [
      { id: "g1", scope: "ssh_key:git.example.com", audience: "git.example.com", state: "active" },
    ];
    render(<CredentialsWidget grants={grants} audit={[]} />);
    expect(await screen.findByText(RUN_COCKPIT.credentialsEligibility)).toBeInTheDocument();
    expect(screen.queryByText(/mints a short-lived|never sees your real keys/)).not.toBeInTheDocument();
  });
});

describe("EgressWidget", () => {
  it("surfaces a pending decision as held, in the header count and the row", () => {
    const egress: EgressDecision[] = [
      { id: "e1", time: new Date().toISOString(), domain: "api.github.com", decision: "pending" },
      { id: "e2", time: new Date().toISOString(), domain: "api.anthropic.com", decision: "allow" },
    ];
    render(<EgressWidget egress={egress} heldCount={1} />);

    expect(screen.getByText(RUN_COCKPIT.held(1))).toBeInTheDocument();
    expect(screen.getByText("pending")).toBeInTheDocument();
    expect(screen.getByText("api.github.com")).toBeInTheDocument();
  });

  it("claims no absence of connections while part of the audit trail is missing", () => {
    const { rerender } = render(<EgressWidget egress={[]} incomplete heldCount={1} />);
    expect(screen.getByText(RUN_COCKPIT.egressIncomplete)).toBeInTheDocument();
    expect(screen.getByTitle("1 held now · at least 0 decisions recorded")).toBeInTheDocument();
    rerender(<EgressWidget egress={[]} />);
    expect(screen.getByText("No outbound connections recorded yet.")).toBeInTheDocument();
  });

  it("labels a row a server's sandbox made, and only that row", () => {
    const egress: SpooledEgressDecision[] = [
      { id: "e1", time: new Date().toISOString(), domain: "docs.example.com", decision: "allow", mcp_sandbox: "docs-search" },
      { id: "e2", time: new Date().toISOString(), domain: "api.anthropic.com", decision: "allow" },
    ];
    render(<EgressWidget egress={egress} />);
    expect(screen.getAllByText(/^MCP: /)).toHaveLength(1);
    expect(screen.getByText(MCP_ROW.chip("docs-search"))).toBeInTheDocument();
  });

  it("says a call to a server's stopped sandbox was refused, naming the server when the row does, and in the server's own words when it does not", () => {
    const egress: SpooledEgressDecision[] = [
      { id: "e1", time: new Date().toISOString(), domain: "docs.example.com", decision: "deny", mcp_relay_down: "docs-search" },
      { id: "e2", time: new Date().toISOString(), domain: "files.example.com", decision: "deny", mcp_relay_down: "" },
      { id: "e3", time: new Date().toISOString(), domain: "api.anthropic.com", decision: "allow" },
    ];
    render(<EgressWidget egress={egress} />);
    expect(screen.getByText(MCP_ROW.refusedDown("docs-search"))).toBeInTheDocument();
    expect(screen.getByText(MCP_SERVERS.LINE_FAILED)).toBeInTheDocument();
  });

  // B3 — the finding, written as the case that used to fail. The audit trail is
  // APPEND-ONLY (0001_init.sql, chained by 0047), so an egress.hold row is a
  // historical EVENT and never stops being one: deriving the chip from those
  // rows counted a request approved an hour ago, forever, on the one surface
  // whose entire job is to be the alarm. The row still renders as history; only
  // the NUMBER moved to the live derivation (isHeld, live-approvals.tsx).
  it("does not count an egress.hold ROW whose approval has since been APPROVED", () => {
    const egress: EgressDecision[] = [
      {
        id: "e1",
        time: new Date().toISOString(),
        domain: "api.github.com",
        decision: "pending",
        approval_id: "apr_1",
      },
    ];
    // The run's live approvals hold nothing — apr_1 came back APPROVED.
    render(<EgressWidget egress={egress} heldCount={0} />);

    // No chip at all, and in particular not a "1 held" derived from the row.
    expect(screen.queryByText(/held/)).not.toBeInTheDocument();
    // The history itself is untouched — the row and its decision still render.
    expect(screen.getByText("pending")).toBeInTheDocument();
    expect(screen.getByText("api.github.com")).toBeInTheDocument();
  });

  // Absent reads as ZERO, never as "fall back to counting the rows" — that
  // fallback IS the bug, and a widget mounted without the cockpit above it
  // (the catalog preview) must not resurrect it.
  it("an unpassed heldCount is no chip, even with pending rows in the trail", () => {
    const egress: EgressDecision[] = [
      { id: "e1", time: new Date().toISOString(), domain: "api.github.com", decision: "pending" },
    ];
    render(<EgressWidget egress={egress} />);
    expect(screen.queryByText(/held/)).not.toBeInTheDocument();
  });

  // A decision that came through the spool shows its own time; only a row that reached Wardyn 60 s or more later
  // says so. The refusal a full offline log forces says so.
  it("marks a row that reached Wardyn later, and keeps the full-log reason", () => {
    const now = new Date().toISOString();
    const observed = aheadByHours(-5);
    const egress: SpooledEgressDecision[] = [
      { id: "e1", time: now, domain: "api.example.com", decision: "allow", spooled_at: observed },
      { id: "e2", time: now, domain: "blocked.example.com", decision: "deny", spooled_at: observed, spool_full: true },
      { id: "e3", time: now, domain: "plain.example.com", decision: "allow" },
      { id: "e4", time: now, domain: "quick.example.com", decision: "allow", spooled_at: new Date(Date.now() - 30_000).toISOString() },
      { id: "e5", time: now, domain: "bad.example.com", decision: "allow", spooled_at: "not a time" },
    ];
    render(<EgressWidget egress={egress} />);
    expect(screen.getAllByText(/^Reached Wardyn later/)).toHaveLength(2);
    expect(screen.queryByText(/offline at/)).not.toBeInTheDocument();
    expect(screen.getAllByText(/^Reached Wardyn later/)[0]).toHaveAttribute("title", expect.stringMatching(/^Decided on the runner at .+\. Recorded here at .+\.$/));
    expect(screen.getByText("Refused — the runner's offline log was full")).toBeInTheDocument();
    expect(screen.getByText("plain.example.com").parentElement).toHaveTextContent("just now");
    expect(screen.getByText("quick.example.com").parentElement).not.toHaveTextContent("Reached");
    expect(screen.getByText("bad.example.com").parentElement).not.toHaveTextContent("Reached");
  });
});

// The command bar's h1 is the run's TITLE now, and it truncates in the
// bar's 52px single row at xl and up (wraps below — review R-16) — so the
// task (the prompt the agent was actually given) and the description have
// nowhere else to live on the page. Overview is the canvas cockpit; this
// widget is the only prose surface left.
describe("IdentityWidget", () => {
  const run: AgentRun = {
    id: "run-1",
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
    created_by: "me",
    agent: "claude-code",
    repo: "acme/widgets",
    task: "Fix the flaky auth tests",
    confinement_class: "CC2",
    state: "RUNNING",
    spiffe_id: "spiffe://x",
    runner_target: "docker",
    placement: "",
  };

  it("carries the full task and the description when the run has them", () => {
    render(<IdentityWidget run={{ ...run, title: "Refund flow", description: "ticket 4412" }} onGoPolicy={() => {}} />);
    expect(screen.getByText("Fix the flaky auth tests")).toBeInTheDocument();
    expect(screen.getByText("ticket 4412")).toBeInTheDocument();
  });

  // #3036: the Run row is the reference — title, then the short id that copies the whole one.
  it("shows the Run row as the title and a short, copyable id", () => {
    const id = "3f9c1e2a-7b44-4d0e-9c1a-5e8b2d6f4a10";
    render(<IdentityWidget run={{ ...run, id, title: "payments deps bump" }} onGoPolicy={() => {}} />);
    expect(screen.getByText("payments deps bump")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Copy run id 3f9c1e2a" })).toHaveAttribute("title", `${id}\nClick to copy`);
    expect(screen.queryByText(id)).not.toBeInTheDocument();
  });

  it("names an untitled run by its task in the Run row", () => {
    render(<IdentityWidget run={{ ...run, id: "3f9c1e2a-7b44-4d0e-9c1a-5e8b2d6f4a10" }} onGoPolicy={() => {}} />);
    expect(screen.getAllByText("Fix the flaky auth tests")).toHaveLength(2);
  });

  // An interactive run has no task at all and most runs have no description —
  // empty labelled rows would be worse than none.
  it("shows neither label when there is nothing to say", () => {
    render(<IdentityWidget run={{ ...run, task: "", description: "" }} onGoPolicy={() => {}} />);
    expect(screen.queryByText("Task")).not.toBeInTheDocument();
    expect(screen.queryByText("Why")).not.toBeInTheDocument();
  });

  // UT-7a — "Ran as {type}", named by GET /runs/{id}'s user_type_name.
  it("shows Ran as with the type's name when the run carries one", () => {
    render(<IdentityWidget run={{ ...run, user_type: "portfolio-manager", user_type_name: "Portfolio manager" }} onGoPolicy={() => {}} />);
    expect(screen.getByText("Portfolio manager")).toBeInTheDocument();
    expect(screen.getByText("Ran as")).toBeInTheDocument();
  });

  // #1425: every run has a policy, so the row is unconditional. It opens the
  // Policy tab; the saved policy's id moves to the hover title.
  it("always shows a Policy row whose View link opens the Policy tab", () => {
    const onGoPolicy = vi.fn();
    render(<IdentityWidget run={run} onGoPolicy={onGoPolicy} />);
    expect(screen.getByText("Policy")).toBeInTheDocument();
    const view = screen.getByRole("button", { name: "View" });
    expect(view).not.toHaveAttribute("title");
    fireEvent.click(view);
    expect(onGoPolicy).toHaveBeenCalledTimes(1);
  });

  it("keeps the saved policy's id on the View link's title, never as visible text", () => {
    render(<IdentityWidget run={{ ...run, policy_id: "3f1c9a2e-7d44-4b1e-9a0c-52e8b6d1f0a7" }} onGoPolicy={() => {}} />);
    expect(screen.getByRole("button", { name: "View" })).toHaveAttribute("title", "3f1c9a2e-7d44-4b1e-9a0c-52e8b6d1f0a7");
    expect(screen.queryByText("3f1c9a2e-7d44-4b1e-9a0c-52e8b6d1f0a7")).not.toBeInTheDocument();
  });

  it("renders no row for a run with no stamped type", () => {
    render(<IdentityWidget run={run} onGoPolicy={() => {}} />);
    expect(screen.queryByText("Ran as")).not.toBeInTheDocument();
  });

  it("renders no row for a type the server could not name (deleted) — never the raw id", () => {
    render(<IdentityWidget run={{ ...run, user_type: "deleted-type" }} onGoPolicy={() => {}} />);
    expect(screen.queryByText("Ran as")).not.toBeInTheDocument();
    expect(screen.queryByText("deleted-type")).not.toBeInTheDocument();
  });

  // GET /user-types is securityOps: a user-tier owner's run page asking for it
  // is a 403 and an authz.denied audit row on every visit.
  it("issues no /user-types request", () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal("fetch", fetchSpy);
    try {
      render(<IdentityWidget run={{ ...run, user_type: "portfolio-manager", user_type_name: "Portfolio manager" }} onGoPolicy={() => {}} />);
      expect(fetchSpy.mock.calls.filter(([u]) => String(u).includes("/user-types"))).toEqual([]);
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
