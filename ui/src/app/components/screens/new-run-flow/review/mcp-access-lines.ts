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
  /** The access lines in order: the proxy check, the declared-hosts line, the held-request line. */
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

const REGISTRY_HTTPS = NPM_REGISTRY + ":443";

/**
 * The notice an npx server gets about the package registry. The registry's HTTPS fact is the access entry for its
 * ":443" spelling when there is one: the bare name is marked denied on any matching port, so a bare denial never
 * establishes that the HTTPS endpoint is refused. A bare "allowed" may hide the notice, since hiding claims nothing.
 *   declared: the refusal only when the ":443" entry is denied; nothing otherwise.
 *   absent: Narrower and Own always show the absence; "Same as the run" hides it when the ":443" entry (else the bare
 *     entry, else open egress) is allowed, and shows it otherwise, as the absence is true either way.
 */
function registryNotice(access: AccessFacts | undefined, own: string[], mode: string, name: string): string | undefined {
  const https = entryOf(access, REGISTRY_HTTPS);
  if (own.some((h) => [NPM_REGISTRY, REGISTRY_HTTPS].includes(norm(h)))) return https && refused(access, REGISTRY_HTTPS) ? NR_TOOLS.MCP_REGISTRY_REFUSED(name) : undefined;
  if (mode === "same") {
    const fact = https ?? entryOf(access, NPM_REGISTRY);
    if (fact ? fact.verdict === "allowed" : access?.unlisted?.allow_all === true) return undefined;
  }
  return NR_TOOLS.MCP_NPX_REGISTRY(name);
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
    // The hosts the server declares beyond the run's: those declared, once each, less the ones the run already allows and
    // the ones a deny refuses. This is a conservative count of what is declared, not a promise of what is reached: a
    // capability refusal and a port-qualified deny are not in the review's data. The run's own allowlist drops are not
    // subtracted: the server's hosts never join that list.
    const own = [...new Map(declared.map((h) => [norm(h), h])).values()];
    const added = own.filter((h) => adds(access, h));
    const lines: string[] = [NR_TOOLS.MCP_PROXY_CHECKS];
    // Under "Same as the run" the server's hosts are declared on top of the run's.
    if (mode === "same") lines.push(added.length ? NR_TOOLS.MCP_DECLARES_HOSTS(name, added) : NR_TOOLS.MCP_DECLARES_NONE());
    if (row.mcp?.holds_refused === true) lines.push(NR_TOOLS.MCP_HOLDS_REFUSED(name));
    // Only the draft's own fact: the server's host list lacks the registry, and the run does not already allow it
    // (under "Same as the run" the run's hosts are the server's too).
    const registry = startsWithNpx(inline?.mcp?.launch?.command) ? registryNotice(access, own, mode, name) : undefined;
    return {
      id: row.id,
      name,
      chip: NR_TOOLS.MCP_OWN_CHIP,
      summary: NR_TOOLS.MCP_SUMMARY([
        NR_TOOLS.MCP_OWN_CHIP,
        ...(MODE_LABEL[mode] ? [MODE_LABEL[mode]] : []),
        ...(mode === "same" && added.length > 0 ? [NR_TOOLS.MCP_SUMMARY_DECLARED(added.length)] : []),
        NR_TOOLS.MCP_SUMMARY_RESOURCES(cpuNumber(cpu), memory),
      ]),
      lines,
      ...(registry && { npxWarning: registry }),
    };
  });
}
