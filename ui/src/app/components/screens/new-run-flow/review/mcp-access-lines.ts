/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What Review's Access group says about each MCP server that starts from a command: its chip, the one summary line, and
// the access lines under it. Everything here is read from the server's access rows and the draft's own component.

import type { AccessFacts, AccessRow } from "../../../../lib/types/new-run-access";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import type { RunIntent } from "../draft/run-intent";
import { isLocalMcp } from "../steps/tools/local-mcp";
import { droppedHosts } from "./drop-warnings";
import { cpuNumber } from "./format";

/** The size of a server's sandbox when nothing sets one (mcpSandboxDefaultCPUMillis and MemoryMiB in internal/api/run_mcp_policy.go). */
const DEFAULT_CPU_MILLIS = 500;
const DEFAULT_MEMORY_MIB = 512;

/** The package registry the npm ecosystem uses (ecosystemPublicHosts in internal/hostrules/hostrules.go); an npx server needs it. */
const NPM_REGISTRY = "registry.npmjs.org";

const MODE_LABEL: Record<string, string> = {
  same: NR_TOOLS.MCP_POLICY_SAME,
  narrower: NR_TOOLS.MCP_POLICY_NARROWER,
  own: NR_TOOLS.MCP_POLICY_OWN,
};

export interface McpServerLines {
  /** The access row's id. */
  id: string;
  name: string;
  chip: string;
  summary: string;
  /** The access lines in order: the proxy check, the reach line, the held-request line. */
  lines: string[];
  /** The warning that an npx server's sandbox cannot reach the package registry, when it cannot. */
  npxWarning?: string;
}

/** The host name of a key of AccessRow.hosts: a key may carry a port. */
const hostOf = (key: string): string => key.replace(/:\d+$/, "");

/** How the server matches a host against the organisation's allowlist (composer.ClampMember): trimmed and lower-cased. */
const norm = (host: string): string => host.trim().toLowerCase();

/** The draft's own inline definition of the server a row stands for, when the row is an inline one. */
function inlineOf(row: AccessRow, intent: RunIntent) {
  const at = /^inline:(\d+)$/.exec(row.source.id ?? "");
  return at ? intent.components?.[Number(at[1])]?.inline : undefined;
}

/** The row's launch program is npx, by the file name of the draft's own command (a stored server's launch is not in the draft). */
const startsWithNpx = (command: string | undefined): boolean => command?.split("/").pop() === "npx";

export function mcpServerLines(access: AccessFacts | undefined, intent: RunIntent, warnings: readonly string[] | undefined): McpServerLines[] {
  const dropped = new Set([...droppedHosts(warnings)].map(norm));
  return (access?.rows ?? []).filter(isLocalMcp).map((row) => {
    const inline = inlineOf(row, intent);
    const policy = inline?.mcp?.sandbox?.policy;
    const mode = row.mcp?.policy_mode ?? policy?.mode ?? "same";
    const declared = row.hosts.map(hostOf);
    const own = mode === "own" ? policy?.spec?.resources : undefined;
    const cpu = own?.cpu_millis || DEFAULT_CPU_MILLIS;
    const memory = own?.memory_mib || DEFAULT_MEMORY_MIB;
    const name = row.name;
    // The hosts the run will reach beyond its own: what the draft declares less what the organisation's allowlist removed.
    const reachable = [...new Map(declared.map((h) => [norm(h), h])).values()].filter((h) => !dropped.has(norm(h)));
    const lines: string[] = [NR_TOOLS.MCP_PROXY_CHECKS];
    // The run's hosts plus the server's own are what a server reaches under "Same as the run" only.
    if (mode === "same") lines.push(reachable.length ? NR_TOOLS.MCP_REACH_RUN_AND(name, reachable) : NR_TOOLS.MCP_REACH_RUN_ONLY(name));
    if (row.mcp?.holds_refused === true) lines.push(NR_TOOLS.MCP_HOLDS_REFUSED(name));
    const npx = startsWithNpx(inline?.mcp?.launch?.command) && !declared.includes(NPM_REGISTRY);
    return {
      id: row.id,
      name,
      chip: NR_TOOLS.MCP_OWN_CHIP,
      summary: NR_TOOLS.MCP_SUMMARY([
        NR_TOOLS.MCP_OWN_CHIP,
        ...(MODE_LABEL[mode] ? [MODE_LABEL[mode]] : []),
        ...(mode === "same" && reachable.length > 0 ? [NR_TOOLS.MCP_SUMMARY_MORE_HOSTS(reachable.length)] : []),
        NR_TOOLS.MCP_SUMMARY_RESOURCES(cpuNumber(cpu), memory),
      ]),
      lines,
      ...(npx && { npxWarning: NR_TOOLS.MCP_NPX_REGISTRY(name) }),
    };
  });
}
