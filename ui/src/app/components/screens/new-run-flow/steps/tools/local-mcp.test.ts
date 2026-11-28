/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { CLAUDE_UNGATED, CODEX, MCP_LOCAL, MCP_LOCAL_ENV, withFacts } from "../../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { SCENARIO_ACCESS } from "../../../../../lib/new-run-fixtures/scenarios/tools";
import type { AccessRow } from "../../../../../lib/types/new-run-access";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import type { RunIntent } from "../../draft/run-intent";
import { mcpLocalRef } from "./catalogue-edits";
import { isLocalMcp, localMcpMode, sandboxSecrets, secretNames } from "./local-mcp";
import { commandProblem, defaultName, splitCommand } from "./mcp-local-form";

const LOCAL_ROW = MCP_LOCAL;
const ENV_CREDENTIAL = MCP_LOCAL_ENV;
const REMOTE_ROW: AccessRow = { ...LOCAL_ROW, id: "inline:1", name: "issue-tracker", mcp: { server_key: "issue-tracker", transport: "http", harnesses: ["codex-cli"] }, source: { kind: "component", id: "inline:1" } };
const DRAFT: RunIntent = { components: [mcpLocalRef("docs-search", "npx -y @example/mcp-server@1.4.2", ["docs.example.com"], { secret_name: "DOCS_TOKEN", delivery: { mode: "env", var: "DOCS_TOKEN" } })] };

function repoRoot(): string {
  let dir = resolve(process.cwd());
  for (let i = 0; i < 8; i++) {
    if (existsSync(join(dir, "go.mod"))) return dir;
    dir = dirname(dir);
  }
  throw new Error("go.mod not found walking up from " + process.cwd());
}

// serverCases reads the ok and bad maps of TestComponentMCP_StdioLaunch: each `"name": localMCP("cmd", "arg", ...)`
// row whose arguments are plain string literals is a command line; any other row is skipped by name.
function serverCases(): { accepts: string[]; refuses: string[]; skipped: string[] } {
  const src = readFileSync(join(repoRoot(), "internal/types/component_mcp_test.go"), "utf8");
  const body = src.slice(src.indexOf("func TestComponentMCP_StdioLaunch("));
  const out = { accepts: [] as string[], refuses: [] as string[], skipped: [] as string[] };
  for (const [key, list] of [["ok", out.accepts], ["bad", out.refuses]] as const) {
    const from = body.indexOf(`${key} := map[string]types.ComponentDefinition{`);
    const block = body.slice(from, body.indexOf("\n\t}\n", from));
    for (const m of block.matchAll(/^\t\t"([^"]+)":\s*(.*),$/gm)) {
      const call = /^localMCP\(((?:"[^"\\]*"(?:, )?)+)\)$/.exec(m[2]);
      if (call) list.push([...call[1].matchAll(/"([^"]*)"/g)].map((a) => a[1]).join(" "));
      else out.skipped.push(m[1]);
    }
  }
  out.skipped.sort();
  return out;
}

describe("the command line", () => {
  it("splits a command and its arguments, with no shell", () => {
    expect(splitCommand("  npx  -y @example/mcp-server@1.4.2 ")).toEqual({ command: "npx", args: ["-y", "@example/mcp-server@1.4.2"] });
    expect(splitCommand("")).toEqual({ command: "", args: [] });
  });

  it.each([
    ["", "empty"],
    ["npx -y @example/mcp-server", "unpinned"],
    ["npx -y @example/mcp-server@latest", "unpinned"],
    ["npx -y @example/mcp-server@^1.4.2", "unpinned"],
    ["npx", "unpinned"],
    ["npx -y @example/mcp-server@1.4.2", undefined],
    ["npx mcp-server@1.4.2-rc.1", undefined],
    ["/usr/local/bin/docs-mcp --stdio", undefined],
  ])("%j is %s", (text, problem) => {
    expect(commandProblem(text)).toBe(problem);
  });

  it("ends the server's two sentences with a period, as the overseer ruled", () => {
    expect(NR_TOOLS.MCP_ERR_PROGRAM("uvx")).toBe('"uvx" must be npx or the absolute path of a program in the image.');
    expect(NR_TOOLS.MCP_ERR_NPX_FLAG).toBe("npx takes only -y before the package here; name the package as its first argument.");
  });

  // The server's own cases, read by path from TestComponentMCP_StdioLaunch (internal/types/component_mcp_test.go), as
  // wire-parity.test.ts reads Go source. Not mirrored: a url, a missing launch, a control byte inside one argument and
  // the argument-count cap, which the command line field cannot express or has no sentence for.
  const NOT_MIRRORED = ["control byte", "no launch", "too many args", "url"];
  const server = serverCases();

  it("reads every server case it does not skip by name", () => {
    expect(server.skipped).toEqual(NOT_MIRRORED);
    expect(server.accepts.length).toBeGreaterThanOrEqual(4);
    expect(server.refuses.length).toBeGreaterThanOrEqual(9);
  });

  it.each(server.accepts)("accepts what the server accepts: %s", (text) => {
    expect(commandProblem(text)).toBeUndefined();
  });

  it.each(server.refuses)("refuses what the server refuses: %s", (text) => {
    expect(commandProblem(text)).toBeDefined();
  });

  // Not in the server's table, kept from the client's own cases.
  it.each([
    ["uvx foo", "program"],
    ["/opt/mcp/", "program"],
    ["npx --package x", "npx-flag"],
  ] as const)("refuses %s as %s", (text, problem) => {
    expect(commandProblem(text)).toBe(problem);
  });

  it("names an unnamed server for its package or program", () => {
    expect(defaultName("npx -y @example/mcp-server@1.4.2")).toBe("mcp-server");
    expect(defaultName("/opt/tools/docs-mcp --stdio")).toBe("docs-mcp");
  });

  it("builds the component the server reads: stdio and a launch, no url", () => {
    expect(mcpLocalRef("docs-search", "npx -y @example/mcp-server@1.4.2", ["docs.example.com"])).toEqual({
      name: "docs-search",
      inline: { hosts: ["docs.example.com"], mcp: { transport: "stdio", launch: { command: "npx", args: ["-y", "@example/mcp-server@1.4.2"] } } },
    });
  });
});

describe("a server that runs in the sandbox", () => {
  const facts = (...rows: AccessRow[]) => withFacts(SCENARIO_ACCESS.member, [CLAUDE_UNGATED, CODEX], rows);

  it("is an MCP row on the stdio transport", () => {
    expect(isLocalMcp(LOCAL_ROW)).toBe(true);
    expect(isLocalMcp(REMOTE_ROW)).toBe(false);
  });

  it("names the secret from the draft's own component, else says the credential's label", () => {
    const access = { ...facts(LOCAL_ROW), credentials: [ENV_CREDENTIAL] };
    expect(secretNames(access, DRAFT).get(ENV_CREDENTIAL.id)).toBe("DOCS_TOKEN");
    expect(sandboxSecrets(access, DRAFT)).toEqual([{ server: "docs-search", secret: "DOCS_TOKEN" }]);
    expect(sandboxSecrets(access, {})).toEqual([{ server: "docs-search", secret: "Your secret" }]);
    expect(sandboxSecrets({ ...access, credentials: [{ ...ENV_CREDENTIAL, delivery: "proxy" }] }, DRAFT)).toEqual([]);
    expect(sandboxSecrets({ ...access, credentials: [{ ...ENV_CREDENTIAL, label: undefined }] }, {})).toEqual([{ server: "docs-search", secret: undefined }]);
  });
});

describe("what the Add an MCP server dialog offers", () => {
  it.each([
    ["the deployment's switch off", undefined, "soon"],
    ["an older daemon with no features", {}, "soon"],
    ["the switch on, the organisation's setting Off", { mcp_own_sandbox: true }, "org_off"],
    ["the switch and the setting both on", { mcp_own_sandbox: true, local_mcp_servers: true }, "on"],
  ] as const)("is %s: %s", (_name, features, mode) => {
    expect(localMcpMode(features as never)).toBe(mode);
  });
});
