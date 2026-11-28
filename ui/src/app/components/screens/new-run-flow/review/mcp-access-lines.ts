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
  /** The notice that an npx server's own host list lacks the package registry, when it does and the run does not already allow it. */
  npxWarning?: string;
}

/** How the server compares hosts when it unions them into a policy (unionDomains): the whole entry, port included, trimmed and lower-cased. */
const norm = (host: string): string => host.trim().toLowerCase();

/** The draft's own inline definition of the server a row stands for, when the row is an inline one. */
function inlineOf(row: AccessRow, intent: RunIntent) {
  const at = /^inline:(\d+)$/.exec(row.source.id ?? "");
  return at ? intent.components?.[Number(at[1])]?.inline : undefined;
}

/** The row's launch program is npx, by the file name of the draft's own command (a stored server's launch is not in the draft). */
const startsWithNpx = (command: string | undefined): boolean => command?.split("/").pop() === "npx";

/**
 * What the run's own policy says of a host a server declares: the access block's entry for it. Hosts are keyed as
 * spelled, port included, and the verdict is the proxy's own matcher's (a bare entry covers every port).
 */
const entryOf = (access: AccessFacts | undefined, host: string) => access?.hosts.find((h) => norm(h.host) === norm(host));

/** A host the run's deny lists refuse: the sandbox's policy takes the run's denies and the organisation's final ones. */
const refused = (access: AccessFacts | undefined, host: string): boolean => {
  const e = entryOf(access, host);
  return e?.verdict === "not_allowed" && e.reason === "denied_list";
};

/**
 * Whether a host a server declares is an addition under "Same as the run": the run's own policy does not already allow
 * it (the policy union adds nothing then), and a deny does not refuse it. A host the run's allowlist or a clamp left
 * out still counts: the server's hosts never join the run's list.
 */
const adds = (access: AccessFacts | undefined, host: string): boolean => entryOf(access, host)?.verdict !== "allowed" && !refused(access, host);

/**
 * Whether the sandbox reaches the package registry on the draft's and the run's facts: the server declares it (on any
 * port 443 spelling) and a deny does not refuse it, or, under "Same as the run", the run's own policy allows it.
 */
function reachesRegistry(access: AccessFacts | undefined, own: string[], mode: string): boolean {
  if (own.some((h) => [NPM_REGISTRY, NPM_REGISTRY + ":443"].includes(norm(h)) && !refused(access, h))) return true;
  if (mode !== "same") return false;
  const e = entryOf(access, NPM_REGISTRY);
  return e ? e.verdict === "allowed" : access?.unlisted?.allow_all === true;
}

export function mcpServerLines(access: AccessFacts | undefined, intent: RunIntent): McpServerLines[] {
  return (access?.rows ?? []).filter(isLocalMcp).map((row) => {
    const inline = inlineOf(row, intent);
    const policy = inline?.mcp?.sandbox?.policy;
    const mode = row.mcp?.policy_mode ?? policy?.mode ?? "same";
    const declared = row.hosts;
    const authored = mode === "own" ? policy?.spec?.resources : undefined;
    const cpu = authored?.cpu_millis || DEFAULT_CPU_MILLIS;
    const memory = authored?.memory_mib || DEFAULT_MEMORY_MIB;
    const name = row.name;
    // The hosts the sandbox reaches beyond the run's: those declared, once each, less the ones the run already allows and
    // the ones a deny refuses. The run's own allowlist drops are not subtracted: the server's hosts never join that list.
    const own = [...new Map(declared.map((h) => [norm(h), h])).values()];
    const reachable = own.filter((h) => adds(access, h));
    const lines: string[] = [NR_TOOLS.MCP_PROXY_CHECKS];
    // The run's hosts plus the server's own are what a server reaches under "Same as the run" only.
    if (mode === "same") lines.push(reachable.length ? NR_TOOLS.MCP_REACH_RUN_AND(name, reachable) : NR_TOOLS.MCP_REACH_RUN_ONLY(name));
    if (row.mcp?.holds_refused === true) lines.push(NR_TOOLS.MCP_HOLDS_REFUSED(name));
    // Only the draft's own fact: the server's host list lacks the registry, and the run does not already allow it
    // (under "Same as the run" the run's hosts are the server's too).
    const npx = startsWithNpx(inline?.mcp?.launch?.command) && !reachesRegistry(access, own, mode);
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
