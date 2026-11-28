/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { MCP_LOCAL } from "../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { SCENARIO_ACCESS } from "../../../../lib/new-run-fixtures/scenarios/tools";
import type { AccessHost, AccessMCP, AccessRow } from "../../../../lib/types/new-run-access";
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
const lines = (r: AccessRow, intent: RunIntent = DRAFT) => mcpServerLines(facts(r), intent)[0];
const hostFact = (host: string, verdict: string, reason?: string): AccessHost => ({ host, via: "egress", rows: ["policy"], verdict, ...(reason ? { reason } : {}), source: { kind: "policy" } });
/** The access block as the server builds it for a run whose own policy has these hosts and this unlisted mode. */
const withRun = (r: AccessRow, hosts: AccessHost[], allowAll = false, intent: RunIntent = DRAFT) =>
  mcpServerLines({ ...facts(r), hosts, unlisted: { ...SCENARIO_ACCESS.member.unlisted, allow_all: allowAll } }, intent)[0];

describe("Review's lines for a server that starts from a command", () => {
  it("draws B11: the chip, the summary, the proxy line and the reach line", () => {
    const s = lines(row({}, {}));
    expect(s).toMatchObject({
      name: "docs-search",
      chip: "Own sandbox",
      summary: "Own sandbox · Same as the run · 2 more hosts declared · 0.5 CPU, 512 MiB",
      lines: ["Wardyn's proxy checks every call to this server's tools against your rules.", "docs-search declares docs.example.com, api.example.com, beyond this run's hosts."],
      npxWarning: "docs-search starts with npx, and its own host list doesn't include the package registry.",
    });
  });

  // The server's hosts never join the run's allowlist, so what the allowlist or a clamp left out of the run still counts.
  it("counts a host the run's allowlist left out, because the sandbox keeps it", () => {
    const s = withRun(row(), [hostFact("docs.example.com", "not_allowed", "clamped"), hostFact("api.example.com", "not_allowed", "always_deny")]);
    expect(s.summary).toBe("Own sandbox · Same as the run · 2 more hosts declared · 0.5 CPU, 512 MiB");
    expect(s.lines[1]).toBe(NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com", "api.example.com"]));
  });

  it("does not count a host a deny refuses, and shows no additional host when every one is refused", () => {
    const one = withRun(row(), [hostFact("api.example.com", "not_allowed", "denied_list")]);
    expect(one.summary).toBe("Own sandbox · Same as the run · 1 more host declared · 0.5 CPU, 512 MiB");
    expect(one.lines[1]).toBe(NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com"]));
    const none = withRun(row(), [hostFact("docs.example.com", "not_allowed", "denied_list"), hostFact("api.example.com", "not_allowed", "denied_list")]);
    expect(none.summary).toBe("Own sandbox · Same as the run · 0.5 CPU, 512 MiB");
    expect(none.lines[1]).toBe("No additional host is shown for this server.");
  });

  it("compares a host as the server does, the whole entry: a spelled port is its own host, and case and spaces do not matter", () => {
    const r = row({ hosts: ["docs.example.com:8443", "api.example.com"] });
    // The run allows the bare name: the access block's verdict for the port spelling is the proxy's own (a bare entry covers every port).
    expect(withRun(r, [hostFact("docs.example.com:8443", "allowed")]).summary).toContain("1 more host declared" + DOT);
    // A verdict for another spelling of the same host is not this entry.
    expect(withRun(r, [hostFact("docs.example.com", "allowed")]).summary).toContain("2 more hosts declared" + DOT);
    expect(withRun(row({ hosts: ["Docs.Example.com ", "docs.example.com"] }), []).summary).toContain("1 more host declared" + DOT);
  });

  it.each([
    ["one of two already allowed by the run", [hostFact("docs.example.com", "allowed")], "1 more host declared", NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["api.example.com"])],
    ["both already allowed, one in another case", [hostFact("Docs.Example.com", "allowed"), hostFact("api.example.com", "allowed")], undefined, NR_TOOLS.MCP_DECLARES_NONE()],
    ["a host the run holds for approval or refuses is still an addition", [hostFact("docs.example.com", "needs_approval"), hostFact("api.example.com", "not_allowed")], "2 more hosts declared", NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com", "api.example.com"])],
  ])("does not count a host the run's own policy already allows: %s", (_case, hosts, count, reach) => {
    const s = withRun(row(), hosts);
    expect(s.summary).toBe(["Own sandbox", "Same as the run", ...(count ? [count] : []), "0.5 CPU, 512 MiB"].join(DOT));
    expect(s.lines[1]).toBe(reach);
  });

  it("says no count when the server declares none, and counts one host in the singular", () => {
    expect(lines(row({ hosts: [] })).summary).toBe(["Own sandbox", "Same as the run", "0.5 CPU, 512 MiB"].join(DOT));
    expect(lines(row({ hosts: ["docs.example.com"] })).summary).toContain("1 more host declared" + DOT);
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
      ["npx, the registry with its standard port", "npx", ["registry.npmjs.org:443"], false],
      ["another program", "/usr/local/bin/docs-mcp", [], false],
    ])("%s: %s", (_name, command, hosts, warns) => {
      const s = lines(row({ hosts }), withCommand(command));
      expect(s.npxWarning !== undefined).toBe(warns);
    });

    const NPX: RunIntent = withCommand("npx");
    const REGISTRY = "registry.npmjs.org";
    const ABSENT = NR_TOOLS.MCP_NPX_REGISTRY("docs-search");
    const REFUSED = NR_TOOLS.MCP_REGISTRY_REFUSED("docs-search");
    it.each([
      // Absent from the server's own list: the approved sentence, unless the run's own policy already allows the registry.
      ["absent, and the run's policy does not name it", [], false, ["docs.example.com"], undefined, ABSENT],
      ["absent, and the run's own policy allows it", [hostFact(REGISTRY, "allowed")], false, ["docs.example.com"], undefined, undefined],
      ["absent, and the run's own policy allows its HTTPS endpoint spelling", [hostFact(`${REGISTRY}:443`, "allowed")], false, ["docs.example.com"], undefined, undefined],
      ["absent, and the run allows every host with nothing naming the registry", [], true, ["docs.example.com"], undefined, undefined],
      ["absent, and the run allows every host but denies the registry", [hostFact(REGISTRY, "not_allowed", "denied_list")], true, ["docs.example.com"], undefined, ABSENT],
      ["absent, and the run holds the registry for approval", [hostFact(REGISTRY, "needs_approval")], false, ["docs.example.com"], undefined, ABSENT],
      ["absent, the run allows it, but the server runs under Narrower than the run", [hostFact(REGISTRY, "allowed")], false, ["docs.example.com"], "narrower", ABSENT],
      // Declared: never the absence sentence; the refusal copy only when the run's policy refuses it.
      ["declared, and nothing refuses it", [], false, [REGISTRY], undefined, undefined],
      ["declared with its HTTPS endpoint spelling", [], false, [`${REGISTRY}:443`], undefined, undefined],
      ["declared, and the run's allowlist left it out", [hostFact(REGISTRY, "not_allowed", "clamped")], false, [REGISTRY], undefined, undefined],
      ["declared, and the run's policy allows it", [hostFact(REGISTRY, "allowed")], false, [REGISTRY], undefined, undefined],
      // A bare denial can be for another port, so it never establishes a refusal of the HTTPS endpoint.
      ["declared, and a bare denial is the only fact", [hostFact(REGISTRY, "not_allowed", "denied_list")], false, [REGISTRY], undefined, undefined],
      ["declared, a bare denial for another port, and the HTTPS endpoint allowed", [hostFact(REGISTRY, "not_allowed", "denied_list"), hostFact(`${REGISTRY}:443`, "allowed")], false, [REGISTRY], undefined, undefined],
      ["declared, and the HTTPS endpoint refused", [hostFact(`${REGISTRY}:443`, "not_allowed", "denied_list")], false, [REGISTRY], undefined, REFUSED],
      ["declared, the HTTPS endpoint held for approval", [hostFact(`${REGISTRY}:443`, "needs_approval")], false, [REGISTRY], undefined, undefined],
      ["absent, a bare denial for another port, and the HTTPS endpoint allowed", [hostFact(REGISTRY, "not_allowed", "denied_list"), hostFact(`${REGISTRY}:443`, "allowed")], false, ["docs.example.com"], undefined, undefined],
      ["absent, the bare name allowed but the HTTPS endpoint not: the HTTPS fact wins", [hostFact(REGISTRY, "allowed"), hostFact(`${REGISTRY}:443`, "not_allowed", "denied_list")], false, ["docs.example.com"], undefined, ABSENT],
      ["declared with its HTTPS endpoint spelling, and a deny refuses that", [hostFact(`${REGISTRY}:443`, "not_allowed", "denied_list")], false, [`${REGISTRY}:443`], undefined, REFUSED],
    ])("%s", (_case, hosts, allowAll, declared, mode, notice) => {
      const s = withRun(row({ hosts: declared }, mode ? { policy_mode: mode } : {}), hosts, allowAll, NPX);
      expect(s.npxWarning).toBe(notice);
      if (_case.startsWith("declared")) expect(s.npxWarning).not.toBe(ABSENT);
    });

    it("says only the draft's fact: the server's own host list lacks the registry", () => {
      expect(lines(row({ hosts: ["docs.example.com"] }), NPX).npxWarning).toBe("docs-search starts with npx, and its own host list doesn't include the package registry.");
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
      expect(s.lines).toEqual([NR_TOOLS.MCP_PROXY_CHECKS, NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com", "api.example.com"]), NR_TOOLS.MCP_HOLDS_REFUSED("docs-search")]);
    });
  });

  it("gives a remote server no line: only a server that starts from a command is in its own sandbox", () => {
    const remote = row({ id: "inline:1", name: "issue-tracker", mcp: { server_key: "issue-tracker", transport: "http", harnesses: [] } });
    expect(mcpServerLines(facts(remote), DRAFT)).toEqual([]);
  });
});
