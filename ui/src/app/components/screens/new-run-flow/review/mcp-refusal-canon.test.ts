/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The server's refusal sentences for an MCP server that starts from a command are the approved templates, byte for byte
// (internal/api/reasons_mcp_sandbox.go). The console never retypes one, so this test is the only place the two meet:
// the templates below are the approved copy, with <server> and <runner> where the server fills a name in.

import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { describe, expect, it } from "vitest";

function repoRoot(): string {
  let dir = resolve(process.cwd());
  for (let i = 0; i < 8; i++) {
    if (existsSync(join(dir, "go.mod"))) return dir;
    dir = dirname(dir);
  }
  throw new Error("go.mod not found walking up from " + process.cwd());
}

/** The string constants of a Go source file: `name = "text"` with a plain or escaped literal. */
function goConsts(src: string): Map<string, string> {
  const out = new Map<string, string>();
  for (const m of src.matchAll(/^\s*(\w+)\s+=\s+("(?:[^"\\\n]|\\.)*")/gm)) out.set(m[1], JSON.parse(m[2]) as string);
  return out;
}

const CANON: readonly [frame: string, constant: string, template: string][] = [
  ["off", "mcpOwnSandboxOffSentence", "MCP servers that start from a command are turned off here. Remove <server>, or ask an administrator."],
  ["unsupported-runner", "mcpOwnSandboxUnsupportedSentence", "<runner> can't start an MCP server in its own sandbox. Choose a runner that can, or remove <server>."],
  ["unsupported-macos-vm", "mcpOwnSandboxMacSentence", "A macOS VM run can't start an MCP server in its own sandbox. Choose another machine, or remove <server>."],
  ["unsupported-linux-vm", "mcpOwnSandboxLinuxVMSentence", "Local MCP servers can't run beside a Linux VM yet. Choose a container machine, use a remote (HTTPS) MCP server, or remove <server>."],
  ["limit", "mcpSandboxLimitSentence", "A run can have at most 4 MCP servers in their own sandboxes. Remove one, then launch again."],
  // The validator puts the field path first ("mcp.sandbox.policy.overlay.<field>: "); the const is what follows it.
  ["narrower-widens", "mcpNarrowerWidensSentence", "Narrower than the run can only remove access. Edit <server> to remove the extra hosts."],
  ["revive-off", "mcpReviveOffSentence", "<server> was not restarted: MCP servers that start from a command are turned off here. End the run, or ask an administrator."],
  ["revive-legacy", "mcpReviveLegacySentence", "<server> was not restarted: it ran inside the agent's sandbox, which this version no longer allows. End the run, then start a new one."],
];

describe("the server's MCP refusal sentences", () => {
  const consts = goConsts(readFileSync(join(repoRoot(), "internal/api/reasons_mcp_sandbox.go"), "utf8"));

  it.each(CANON)("%s is %s", (_frame, constant, template) => {
    expect(consts.get(constant)).toBe(template);
  });

  it("names the server and the runner by the same two placeholders", () => {
    for (const [, constant] of CANON) expect(consts.get(constant)).toMatch(/<server>|<runner>|^A run can have at most 4/);
  });
});
