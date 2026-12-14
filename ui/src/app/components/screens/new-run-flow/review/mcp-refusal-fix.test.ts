/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { MCP_LOCAL } from "../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { SCENARIO_ACCESS } from "../../../../lib/new-run-fixtures/scenarios/tools";
import type { AccessFacts, AccessRow } from "../../../../lib/types/new-run-access";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import type { RunIntent } from "../draft/run-intent";
import { mcpLocalRef } from "../steps/tools/catalogue-edits";
import { localServers, mcpRefusalFixes, namedServer } from "./mcp-refusal-fix";

const REMOTE: NonNullable<RunIntent["components"]> = [{ name: "Linear", inline: { hosts: ["mcp.linear.app"], mcp: { url: "https://mcp.linear.app/mcp", transport: "http" } } }];
const local = (name: string) => mcpLocalRef(name, "npx -y @example/mcp-server@1.4.2", ["docs.example.com"]);
const row = (name: string, at: number): AccessRow => ({ ...MCP_LOCAL, id: `inline:${at}`, name, mcp: { ...MCP_LOCAL.mcp!, server_key: name }, source: { kind: "component", id: `inline:${at}`, name } });
const access = (...rows: AccessRow[]): AccessFacts => ({ ...SCENARIO_ACCESS.member, rows });

const OFF = "MCP servers that start from a command are turned off here. Remove docs-search, or ask an administrator.";
const RUNNER = "build-host-1 can't start an MCP server in its own sandbox. Choose a runner that can, or remove docs-search.";
const MAC = "A macOS VM run can't start an MCP server in its own sandbox. Choose another machine, or remove docs-search.";
const VM = "Local MCP servers can't run beside a Linux VM yet. Choose a container machine, use a remote (HTTPS) MCP server, or remove docs-search.";
const LIMIT = "A run can have at most 4 MCP servers in their own sandboxes. Remove one, then launch again.";
const NARROWER = "mcp.sandbox.policy.overlay.allowed_domains: Narrower than the run can only remove access. Edit docs-search to remove the extra hosts.";
const PROXY = "MCP servers that start from a command can't run here yet: this organisation sends traffic through its own proxy. Use a remote (HTTPS) MCP server, or remove docs-search.";
const DRAFT: RunIntent = { components: [local("docs-search")] };
const labels = (r: { reason: string; text: string } | null, intent: RunIntent = DRAFT, a: AccessFacts | undefined = access(row("docs-search", 0))) =>
  mcpRefusalFixes(r, a, intent).map((f) => f.label);

describe("the fix beside a refused MCP server", () => {
  it("the off sentence offers only Remove, named as the sentence names the server", () => {
    expect(labels({ reason: "mcp_own_sandbox_off", text: OFF })).toEqual(["Remove docs-search"]);
  });

  it("the runner sentence offers Choose another runner, then Remove; the choice goes to the Run step", () => {
    const fixes = mcpRefusalFixes({ reason: "mcp_own_sandbox_unsupported", text: RUNNER }, access(row("docs-search", 0)), DRAFT);
    expect(fixes.map((f) => f.label)).toEqual(["Choose another runner", "Remove docs-search"]);
    expect(fixes[0].to).toEqual({ screen: "step", step: "run" });
  });

  it("the macOS VM and Linux VM sentences offer Choose another machine, then Remove, by the draft's machine kind", () => {
    expect(labels({ reason: "mcp_own_sandbox_unsupported", text: MAC }, { ...DRAFT, machine_kind: "macos_vm" })).toEqual(["Choose another machine", "Remove docs-search"]);
    expect(labels({ reason: "mcp_own_sandbox_unsupported", text: VM }, { ...DRAFT, machine_kind: "linux_vm" })).toEqual(["Choose another machine", "Remove docs-search"]);
  });

  it("offers only Remove when an unsupported sentence does not tell the person to choose (the site's proxy)", () => {
    expect(labels({ reason: "mcp_own_sandbox_unsupported", text: PROXY })).toEqual(["Remove docs-search"]);
  });

  it("the limit sentence offers Review MCP servers on the Tools step and no removal", () => {
    const [fix, ...rest] = mcpRefusalFixes({ reason: "mcp_sandbox_limit", text: LIMIT }, access(row("docs-search", 0)), DRAFT);
    expect(fix).toEqual({ label: "Review MCP servers", to: { screen: "step", step: "tools" } });
    expect(rest).toEqual([]);
  });

  it("the narrower sentence offers Edit on the Tools step only for a sandbox policy field", () => {
    expect(mcpRefusalFixes({ reason: "component_definition_invalid", text: NARROWER }, access(row("docs-search", 0)), DRAFT)).toEqual([{ label: "Edit docs-search", to: { screen: "step", step: "tools" } }]);
    expect(labels({ reason: "component_definition_invalid", text: "mcp.launch.command: must be npx or an absolute path." })).toEqual([]);
  });

  it("offers nothing for another reason or no refusal", () => {
    expect(labels(null)).toEqual([]);
    expect(labels({ reason: "runner_offline", text: "None of your runners is online." })).toEqual([]);
    expect(labels({ reason: "mcp_sandbox_host_reachable", text: "This runner can't keep docs-search off its host: its Docker Engine is older than 28.0.0." })).toEqual([]);
  });

  it("names the server the sentence names among several, else the first", () => {
    const intent: RunIntent = { components: [local("docs-index"), local("docs-search")] };
    const a = access(row("docs-index", 0), row("docs-search", 1));
    expect(labels({ reason: "mcp_own_sandbox_off", text: OFF }, intent, a)).toEqual(["Remove docs-search"]);
    expect(labels({ reason: "mcp_sandbox_limit", text: LIMIT }, intent, a)).toEqual(["Review MCP servers"]);
    expect(namedServer("Remove one.", localServers(a, intent))?.key).toBe("docs-index");
    // "docs" alone is not "docs-search".
    expect(namedServer(OFF, localServers(access(row("docs", 0), row("docs-search", 1)), intent))?.key).toBe("docs-search");
  });

  it("Remove takes out that server's component wherever it now stands, and nothing when it is gone", () => {
    const intent: RunIntent = { components: [...REMOTE, local("docs-search")] };
    // The answer numbered it inline:0; the draft has since gained a component before it.
    const [remove] = mcpRefusalFixes({ reason: "mcp_own_sandbox_off", text: OFF }, access(row("docs-search", 0)), intent);
    expect(remove.remove?.(intent).components?.map((c) => c.name)).toEqual(["Linear"]);
    const gone = remove.remove?.(remove.remove(intent));
    expect(gone?.components?.map((c) => c.name)).toEqual(["Linear"]);
  });

  it("Remove takes a stored server out by its id", () => {
    const stored: AccessRow = { ...row("docs-search", 0), source: { kind: "component", id: "c-7", name: "docs-search" } };
    const intent: RunIntent = { components: [{ id: "c-7" }, { id: "c-8" }] };
    const [remove] = mcpRefusalFixes({ reason: "mcp_own_sandbox_off", text: OFF }, access(stored), intent);
    expect(remove.remove?.(intent).components).toEqual([{ id: "c-8" }]);
  });

  it("before the server has answered, names the draft's own server by its own key", () => {
    const intent: RunIntent = { components: [local("Docs Search"), local(`Docs ${"x".repeat(30)}`)] };
    const servers = localServers(undefined, intent);
    expect(servers.map((s) => s.key)).toEqual(["own-docs-search", `own-docs-${"x".repeat(19)}`]);
    const ownOff = OFF.replace("docs-search", "own-docs-search");
    expect(mcpRefusalFixes({ reason: "mcp_own_sandbox_off", text: ownOff }, undefined, intent).map((f) => f.label)).toEqual(["Remove own-docs-search"]);
  });

  // Go's strings.ToLower (run in a scratch program) gives "istanbul" for "İstanbul"; JS's own gives "i" + a combining dot.
  it("keys a name with U+0130 as the server does, one code point at a time", () => {
    const servers = localServers(undefined, { components: [local("İstanbul")] });
    expect(servers.map((s) => s.key)).toEqual(["own-istanbul"]);
  });

  it("Remove finds a renamed draft server by its own key", () => {
    const intent: RunIntent = { components: [...REMOTE, local("Docs Search")] };
    const answered: AccessRow = { ...row("Docs Search", 0), name: "Renamed", mcp: { ...MCP_LOCAL.mcp!, server_key: "own-docs-search" } };
    const [remove] = mcpRefusalFixes({ reason: "mcp_own_sandbox_off", text: OFF.replace("docs-search", "own-docs-search") }, access(answered), intent);
    expect(remove.remove?.(intent).components?.map((c) => c.name)).toEqual(["Linear"]);
  });

  it("uses the label strings the copy holds", () => {
    expect([NR_TOOLS.MCP_FIX_RUNNER, NR_TOOLS.MCP_FIX_MACHINE, NR_TOOLS.MCP_FIX_REVIEW]).toEqual(["Choose another runner", "Choose another machine", "Review MCP servers"]);
  });
});
