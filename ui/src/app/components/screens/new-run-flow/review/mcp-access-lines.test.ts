/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { MCP_LOCAL } from "../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { SCENARIO_ACCESS } from "../../../../lib/new-run-fixtures/scenarios/tools";
import type { AccessMCP, AccessRow } from "../../../../lib/types/new-run-access";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import type { RunIntent } from "../draft/run-intent";
import { mcpLocalRef } from "../steps/tools/catalogue-edits";
import { mcpServerLines } from "./mcp-access-lines";

const DOT = " · ";
const row = (over: Partial<AccessRow> = {}, mcp: Partial<AccessMCP> = {}): AccessRow => ({
  ...MCP_LOCAL, hosts: ["docs.example.com", "api.example.com"], credentials: [], mcp: { ...MCP_LOCAL.mcp!, policy_mode: "same", ...mcp }, ...over,
});
const facts = (...rows: AccessRow[]) => ({ ...SCENARIO_ACCESS.member, rows });
const DRAFT: RunIntent = { components: [mcpLocalRef("docs-search", "npx -y @example/mcp-server@1.4.2", ["docs.example.com", "api.example.com"])] };
const lines = (r: AccessRow, intent: RunIntent = DRAFT, warnings?: string[]) => mcpServerLines(facts(r), intent, warnings)[0];

describe("Review's lines for a server that starts from a command", () => {
  it("draws B11: the chip, the summary, the proxy line and the reach line", () => {
    const s = lines(row({}, {}), DRAFT, ['dropped 1 egress domain(s) not in operator allowlist: api.example.com']);
    expect(s).toMatchObject({
      name: "docs-search",
      chip: "Own sandbox",
      summary: "Own sandbox · Same as the run · 1 more host · 0.5 CPU, 512 MiB",
      lines: ["Wardyn's proxy checks every call to this server's tools against your rules.", "Data the agent sends to docs-search can reach: this run's hosts and docs.example.com."],
      npxWarning: "docs-search starts with npx, and its sandbox can't reach the package registry. Add the registry to its hosts, or it won't start.",
    });
  });

  const summaryAndReach = (warnings: string[] | undefined) => {
    const s = lines(row(), DRAFT, warnings);
    return [s.summary, s.lines[1]];
  };

  it.each([
    ["none removed", undefined, "Own sandbox · Same as the run · 2 more hosts · 0.5 CPU, 512 MiB", NR_TOOLS.MCP_REACH_RUN_AND("docs-search", ["docs.example.com", "api.example.com"])],
    ["one of two removed", ["dropped 1 egress domain(s) not in operator allowlist: api.example.com"], "Own sandbox · Same as the run · 1 more host · 0.5 CPU, 512 MiB", NR_TOOLS.MCP_REACH_RUN_AND("docs-search", ["docs.example.com"])],
    ["both removed", ["dropped 2 egress domain(s) not in operator allowlist: docs.example.com,api.example.com"], "Own sandbox · Same as the run · 0.5 CPU, 512 MiB", NR_TOOLS.MCP_REACH_RUN_ONLY("docs-search")],
    ["one removed, named in other case", ["dropped 1 egress domain(s) not in operator allowlist: API.Example.com"], "Own sandbox · Same as the run · 1 more host · 0.5 CPU, 512 MiB", NR_TOOLS.MCP_REACH_RUN_AND("docs-search", ["docs.example.com"])],
  ])("counts the hosts the run will reach after the organisation's allowlist: %s", (_case, warnings, summary, reach) => {
    expect(summaryAndReach(warnings)).toEqual([summary, reach]);
  });

  it("says no count when the server declares none, and counts one host in the singular", () => {
    expect(lines(row({ hosts: [] })).summary).toBe(["Own sandbox", "Same as the run", "0.5 CPU, 512 MiB"].join(DOT));
    expect(lines(row({ hosts: ["docs.example.com"] })).summary).toContain("1 more host" + DOT);
  });

  it("draws neither a host count nor a reach line under Narrower than the run", () => {
    const s = lines(row({}, { policy_mode: "narrower" }));
    expect(s.summary).toBe("Own sandbox · Narrower than the run · 0.5 CPU, 512 MiB");
    expect(s.lines).toEqual([NR_TOOLS.MCP_PROXY_CHECKS]);
  });

  it("says Its own policy with the size the draft's own component sets", () => {
    const intent: RunIntent = { components: [{ name: "docs-search", inline: { hosts: [], mcp: { transport: "stdio", launch: { command: "npx" }, sandbox: { policy: { mode: "own", spec: { resources: { cpu_millis: 1500, memory_mib: 2048 } } as never } } } } }] };
    expect(lines(row({}, { policy_mode: "own" }), intent).summary).toBe("Own sandbox · Its own policy · 1.5 CPU, 2048 MiB");
    expect(lines(row({}, { policy_mode: "own" })).summary).toBe("Own sandbox · Its own policy · 0.5 CPU, 512 MiB");
  });

  it("reads the mode from the server first, then the draft's, then takes Same as the run", () => {
    const own: RunIntent = { components: [{ name: "docs-search", inline: { hosts: [], mcp: { transport: "stdio", launch: { command: "npx" }, sandbox: { policy: { mode: "narrower" } } } } }] };
    expect(lines(row({}, { policy_mode: undefined }), own).summary).toContain("Narrower than the run");
    expect(lines(row({}, { policy_mode: "own" }), own).summary).toContain("Its own policy");
    expect(lines(row({}, { policy_mode: undefined })).summary).toContain("Same as the run");
    expect(lines(row({}, { policy_mode: "future" })).summary).toBe("Own sandbox · 0.5 CPU, 512 MiB");
  });

  describe("the npx warning", () => {
    const withCommand = (command: string): RunIntent => ({ components: [{ name: "docs-search", inline: { hosts: [], mcp: { transport: "stdio", launch: { command } } } }] });
    it.each([
      ["npx, no registry among the hosts", "npx", ["docs.example.com"], true],
      ["a path to npx, no registry", "/usr/local/bin/npx", [], true],
      ["npx, the registry among the hosts", "npx", ["docs.example.com", "registry.npmjs.org"], false],
      ["npx, the registry with a port", "npx", ["registry.npmjs.org:443"], false],
      ["another program", "/usr/local/bin/docs-mcp", [], false],
    ])("%s: %s", (_name, command, hosts, warns) => {
      const s = lines(row({ hosts }), withCommand(command));
      expect(s.npxWarning !== undefined).toBe(warns);
    });

    it("says nothing for a server whose launch the draft does not hold (a stored one)", () => {
      expect(lines(row({ source: { kind: "component", id: "c-7" } }), { components: [{ id: "c-7" }] }).npxWarning).toBeUndefined();
    });
  });

  describe("the held-request line (S-hold)", () => {
    it.each([
      ["same", true, true],
      ["narrower", true, true],
      ["own", true, true],
      [undefined, true, true],
      ["same", false, false],
      ["narrower", undefined, false],
      ["own", false, false],
    ])("mode %s, holds_refused %s: shown %s", (mode, holds, shown) => {
      const s = lines(row({}, { policy_mode: mode, holds_refused: holds }));
      const line = NR_TOOLS.MCP_HOLDS_REFUSED("docs-search");
      expect(s.lines.filter((l) => l === line)).toHaveLength(shown ? 1 : 0);
    });

    it("comes after the reach line, once per server", () => {
      const s = lines(row({}, { holds_refused: true }));
      expect(s.lines).toEqual([NR_TOOLS.MCP_PROXY_CHECKS, NR_TOOLS.MCP_REACH_RUN_AND("docs-search", ["docs.example.com", "api.example.com"]), NR_TOOLS.MCP_HOLDS_REFUSED("docs-search")]);
    });
  });

  it("gives a remote server no line: only a server that starts from a command is in its own sandbox", () => {
    const remote = row({ id: "inline:1", name: "issue-tracker", mcp: { server_key: "issue-tracker", transport: "http", harnesses: [] } });
    expect(mcpServerLines(facts(remote), DRAFT, undefined)).toEqual([]);
  });
});
