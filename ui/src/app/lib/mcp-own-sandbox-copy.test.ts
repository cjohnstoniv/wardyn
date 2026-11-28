/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { COMPONENTS_ADMIN } from "../components/wardyn/copy/components-admin";
import { MCP_CONFIRM, MCP_CONTAINMENT, MCP_POLICY, MCP_ROW, MCP_SERVERS } from "../components/wardyn/copy/run-detail/mcp-servers";
import { NR_TOOLS } from "../components/wardyn/copy/new-run/tools";
import { parseFrozenTables } from "./copy-doc-parity";

// The mock round froze the console's strings for an MCP server that starts from a command, in a sandbox of
// its own (docs/design/mcp-own-sandbox-canon.md). This suite PARSES that doc's "## Frozen strings" table back
// out and renders every key from its copy module: a reworded string, or a key with no module, fails here.
const DOC = resolve(process.cwd(), "../docs/design/mcp-own-sandbox-canon.md");
const doc = parseFrozenTables(DOC, /^## Frozen strings/);
const proposed = parseFrozenTables(DOC, /^## Proposed strings/);

const own = NR_TOOLS.MCP_OWN_CHIP;
const runPage: Record<string, string> = {
  "MCP_SERVERS.EYEBROW": MCP_SERVERS.EYEBROW,
  "MCP_SERVERS.COL_NAME": MCP_SERVERS.COL_NAME,
  "MCP_SERVERS.COL_WHERE": MCP_SERVERS.COL_WHERE,
  "MCP_SERVERS.COL_STATE": MCP_SERVERS.COL_STATE,
  "MCP_SERVERS.COL_ACCESS": MCP_SERVERS.COL_ACCESS,
  "MCP_SERVERS.COL_HOSTS": MCP_SERVERS.COL_HOSTS,
  "MCP_SERVERS.COL_CALLS": MCP_SERVERS.COL_CALLS,
  "MCP_SERVERS.WHERE_OWN_SANDBOX": MCP_SERVERS.WHERE_OWN_SANDBOX,
  "MCP_SERVERS.WHERE_BESIDE_VM": MCP_SERVERS.WHERE_BESIDE_VM,
  "MCP_SERVERS.ACCESS_SAME": MCP_SERVERS.ACCESS_SAME,
  "MCP_SERVERS.ACCESS_NARROWER": MCP_SERVERS.ACCESS_NARROWER,
  "MCP_SERVERS.ACCESS_OWN": MCP_SERVERS.ACCESS_OWN,
  "MCP_SERVERS.calls(12, 1, 0)": MCP_SERVERS.calls(12, 1, 0),
  "MCP_SERVERS.STOP": MCP_SERVERS.STOP,
  "MCP_SERVERS.STATE_RESTARTING": MCP_SERVERS.STATE_RESTARTING,
  "MCP_SERVERS.LINE_RESTART_LIMIT": MCP_SERVERS.LINE_RESTART_LIMIT,
  "MCP_SERVERS.LINE_FAILED": MCP_SERVERS.LINE_FAILED,
  'MCP_SERVERS.restartLabel("docs-search")': MCP_SERVERS.restartLabel("docs-search"),
  'MCP_SERVERS.stopLabel("docs-search")': MCP_SERVERS.stopLabel("docs-search"),
  'MCP_CONFIRM.restartTitle("docs-search")': MCP_CONFIRM.restartTitle("docs-search"),
  "MCP_CONFIRM.RESTART_DESCRIPTION": MCP_CONFIRM.RESTART_DESCRIPTION,
  'MCP_CONFIRM.stopTitle("docs-search")': MCP_CONFIRM.stopTitle("docs-search"),
  'MCP_CONFIRM.stopDescription("docs-search")': MCP_CONFIRM.stopDescription("docs-search"),
  'MCP_POLICY.heading("docs-search")': MCP_POLICY.heading("docs-search"),
  'MCP_POLICY.access("Same as the run")': MCP_POLICY.access("Same as the run"),
  'MCP_POLICY.hostsValue(2, ["github.com", "docs.example.com"])': MCP_POLICY.hostsValue(2, ["github.com", "docs.example.com"]),
  "MCP_POLICY.SIZE": MCP_POLICY.SIZE,
  "MCP_POLICY.NARROWED_HEADING": MCP_POLICY.NARROWED_HEADING,
  'MCP_POLICY.removedByOrg("api.example.com")': MCP_POLICY.removedByOrg("api.example.com"),
  'MCP_ROW.chip("docs-search")': MCP_ROW.chip("docs-search"),
  'MCP_ROW.refusedDown("docs-search")': MCP_ROW.refusedDown("docs-search"),
  'MCP_ROW.source("docs-search")': MCP_ROW.source("docs-search"),
  'MCP_CONTAINMENT.waitingToStop("docs-search")': MCP_CONTAINMENT.waitingToStop("docs-search"),
};
const rendered: Record<string, string> = {
  ...runPage,
  ...Object.fromEntries(Object.entries(COMPONENTS_ADMIN).filter(([k]) => k.startsWith("LOCAL_MCP_")).map(([k, v]) => [`COMPONENTS_ADMIN.${k}`, String(v)])),
  ...Object.fromEntries(
    Object.entries(NR_TOOLS)
      .filter(([k, v]) => k.startsWith("MCP_") && typeof v === "string")
      .map(([k, v]) => [`NR_TOOLS.${k}`, v as string]),
  ),
  'NR_TOOLS.MCP_CLAMP_HOST("api.other.example.com")': NR_TOOLS.MCP_CLAMP_HOST("api.other.example.com"),
  'NR_TOOLS.MCP_CLAMP_CPU("0.25")': NR_TOOLS.MCP_CLAMP_CPU("0.25"),
  "NR_TOOLS.MCP_CLAMP_MEMORY(256)": NR_TOOLS.MCP_CLAMP_MEMORY(256),
  "NR_TOOLS.MCP_SUMMARY(own sandbox, same, 2 hosts declared, 0.5 CPU 512 MiB)": NR_TOOLS.MCP_SUMMARY([own, NR_TOOLS.MCP_POLICY_SAME, NR_TOOLS.MCP_SUMMARY_DECLARED(2), NR_TOOLS.MCP_SUMMARY_RESOURCES("0.5", 512)]),
  "NR_TOOLS.MCP_SUMMARY(own sandbox, narrower, 0.5 CPU 512 MiB)": NR_TOOLS.MCP_SUMMARY([own, NR_TOOLS.MCP_POLICY_NARROWER, NR_TOOLS.MCP_SUMMARY_RESOURCES("0.5", 512)]),
  'NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com"])': NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com"]),
  "NR_TOOLS.MCP_SUMMARY_DECLARED(1)": NR_TOOLS.MCP_SUMMARY_DECLARED(1),
  'NR_TOOLS.MCP_DECLARES_NONE("docs-search")': NR_TOOLS.MCP_DECLARES_NONE("docs-search"),
  'NR_TOOLS.MCP_HOLDS_REFUSED("docs-search")': NR_TOOLS.MCP_HOLDS_REFUSED("docs-search"),
  'NR_TOOLS.MCP_NPX_REGISTRY("docs-search")': NR_TOOLS.MCP_NPX_REGISTRY("docs-search"),
  'NR_TOOLS.MCP_REGISTRY_REFUSED("docs-search")': NR_TOOLS.MCP_REGISTRY_REFUSED("docs-search"),
  'NR_TOOLS.MCP_CRED_HEADING("docs-search")': NR_TOOLS.MCP_CRED_HEADING("docs-search"),
  'NR_TOOLS.MCP_FIX_REMOVE("docs-search")': NR_TOOLS.MCP_FIX_REMOVE("docs-search"),
  'NR_TOOLS.MCP_FIX_EDIT("docs-search")': NR_TOOLS.MCP_FIX_EDIT("docs-search"),
};

describe("MCP servers in their own sandbox: the frozen copy", () => {
  it("has the doc's table", () => {
    expect(doc.size).toBeGreaterThan(40);
  });

  it.each([...proposed])("renders the proposed string %s byte for byte, and no approved row repeats it", (key, text) => {
    expect(rendered[key], `no copy module renders ${key}`).toBe(text);
    expect(doc.has(key)).toBe(false);
  });

  it.each([...doc])("renders %s byte for byte", (key, text) => {
    expect(rendered[key], `no copy module renders ${key}`).toBe(text);
  });

  it("freezes each new constant of the dialog, the picker and the Review lines", () => {
    const fresh = [
      "MCP_LOCAL_SOON", "MCP_LOCAL_OFF", "MCP_CARD_BODY_LOCAL", "MCP_COMMAND_HELP", "MCP_DELIVERY_NOTE", "MCP_PROXY_CHECKS", "MCP_OWN_CHIP", "MCP_REMOTE_CHIP",
      "MCP_POLICY_LEGEND", "MCP_POLICY_SAME", "MCP_POLICY_SAME_HINT", "MCP_POLICY_NARROWER", "MCP_POLICY_NARROWER_HINT", "MCP_POLICY_OWN", "MCP_POLICY_OWN_HINT",
      "MCP_NARROW_HOSTS", "MCP_NARROW_ANY", "MCP_NARROW_ANY_HINT", "MCP_NARROW_WIDENS", "MCP_METHODS", "MCP_SIZE", "MCP_FIX_RUNNER", "MCP_FIX_MACHINE", "MCP_FIX_REVIEW",
    ];
    for (const name of fresh) expect(doc.has(`NR_TOOLS.${name}`), `NR_TOOLS.${name} is not in the canon doc`).toBe(true);
  });
});

// Pinned above, but drawn by a frame that waits on a field the run-page route does not serve yet (the server's access mode,
// its hosts and its call counts), or on the VM placement. They stay in the copy module so the words are frozen when the frames land;
// each name is checked to exist, so the list cannot drift from the module.
describe("copy pinned but not yet rendered (frames deferred)", () => {
  const DEFERRED: [Record<string, unknown>, string][] = [
    [MCP_SERVERS, "COL_ACCESS"], [MCP_SERVERS, "COL_HOSTS"], [MCP_SERVERS, "COL_CALLS"], [MCP_SERVERS, "calls"],
    [MCP_SERVERS, "ACCESS_SAME"], [MCP_SERVERS, "ACCESS_NARROWER"], [MCP_SERVERS, "ACCESS_OWN"],
    [MCP_SERVERS, "WHERE_BESIDE_VM"],
    [MCP_POLICY, "heading"], [MCP_POLICY, "access"], [MCP_POLICY, "hostsValue"], [MCP_POLICY, "NARROWED_HEADING"], [MCP_POLICY, "removedByOrg"],
  ];
  it.each(DEFERRED)("%#: the named key exists", (ns, key) => {
    expect(key in ns).toBe(true);
  });
});
