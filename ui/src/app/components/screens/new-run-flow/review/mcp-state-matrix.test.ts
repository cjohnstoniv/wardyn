/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The state matrix of an MCP server that starts from a command, in the rows of internal/api's TestMCPSandboxGate: the
// deployment's switch, the organisation's setting, the run's machine kind, what its runner can start and the count of
// servers. Each row says what the Add an MCP server dialog offers and, for the refusal the server gives that row, the
// buttons beside the sentence. The sentences are the server's; this table holds the ones its gate answers.

import { describe, expect, it } from "vitest";
import { MCP_LOCAL } from "../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { SCENARIO_ACCESS } from "../../../../lib/new-run-fixtures/scenarios/tools";
import type { MachineKind } from "../../../../lib/types/machine-kind";
import type { SetupStatus } from "../../../../lib/types/setup";
import type { RunIntent } from "../draft/run-intent";
import { mcpLocalRef } from "../steps/tools/catalogue-edits";
import { localMcpMode, type LocalMcpMode } from "../steps/tools/local-mcp";
import { mcpRefusalFixes } from "./mcp-refusal-fix";

type Setting = "unset" | "off" | "on" | "read error";
/** What the run's runner can start: a container runner (a remote one that advertises containers), or none (a local runner, or a pool whose executors share no kind). */
type Runner = "container runner" | "no capable runner";

const OFF = "MCP servers that start from a command are turned off here. Remove docs-search, or ask an administrator.";
const UNSUPPORTED = "This runner can't start an MCP server in its own sandbox. Choose a runner that can, or remove docs-search.";
const MAC = "A macOS VM run can't start an MCP server in its own sandbox. Choose another machine, or remove docs-search.";
const VM = "Local MCP servers can't run beside a Linux VM yet. Choose a container machine, use a remote (HTTPS) MCP server, or remove docs-search.";
const LIMIT = "A run can have at most 4 MCP servers in their own sandboxes. Remove one, then launch again.";

interface Facts { off: boolean; kind: MachineKind; runner: Runner; count: number }
/** The gate's steps in order (mcpGateSteps in run_mcp_sandbox_gate.go): the first one that refuses answers. */
const STEPS: { reason: string; text: string; refuses: (f: Facts) => boolean }[] = [
  { reason: "mcp_own_sandbox_off", text: OFF, refuses: (f) => f.off },
  { reason: "mcp_own_sandbox_unsupported", text: MAC, refuses: (f) => f.kind === "macos_vm" },
  { reason: "mcp_own_sandbox_unsupported", text: VM, refuses: (f) => f.kind === "linux_vm" },
  { reason: "mcp_own_sandbox_unsupported", text: UNSUPPORTED, refuses: (f) => f.runner === "no capable runner" },
  { reason: "mcp_sandbox_limit", text: LIMIT, refuses: (f) => f.count > 4 },
];

const features = (flag: boolean, setting: Setting): NonNullable<SetupStatus["features"]> => ({
  ...(flag && { mcp_own_sandbox: true }),
  // features.local_mcp_servers is the switch, a site config that could be read and the setting on (unset reads as on).
  ...(flag && (setting === "unset" || setting === "on") && { local_mcp_servers: true }),
}) as NonNullable<SetupStatus["features"]>;

const DRAFT: RunIntent = { components: [mcpLocalRef("docs-search", "npx -y @example/mcp-server@1.4.2", ["docs.example.com"])] };
const FACTS = { ...SCENARIO_ACCESS.member, rows: [MCP_LOCAL] };

const ROWS = ([false, true] as const).flatMap((flag) =>
  (["unset", "off", "on", "read error"] as const).flatMap((setting) =>
    (["container", "linux_vm", "macos_vm"] as const).flatMap((kind) =>
      (["container runner", "no capable runner"] as const).flatMap((runner) =>
        [4, 5].map((count) => ({ flag, setting, kind, runner, count })),
      ),
    ),
  ),
);

/** What the dialog offers: the server that starts from a command only with the switch and the setting both on; else a remote server alone. */
const offered = (flag: boolean, setting: Setting): LocalMcpMode => (!flag ? "soon" : setting === "off" || setting === "read error" ? "org_off" : "on");

describe("the MCP sandbox state matrix", () => {
  it("covers every row of the server's gate matrix", () => {
    // Go: 2 flags x 4 settings x 4 machine kinds (omitted and container are one) x 5 placements x 2 counts = 320; the five placements are two runner capabilities here.
    expect(ROWS).toHaveLength(2 * 4 * 3 * 2 * 2);
  });

  it.each(ROWS)("flag=$flag setting=$setting kind=$kind runner=$runner count=$count", ({ flag, setting, kind, runner, count }) => {
    const f = features(flag, setting);
    expect(localMcpMode(f)).toBe(offered(flag, setting));

    // The server answers the first step that refuses; the buttons follow its reason and sentence.
    const off = !flag || setting === "off" || setting === "read error";
    const step = STEPS.find((s) => s.refuses({ off, kind, runner, count }));
    const fixes = mcpRefusalFixes(step && { reason: step.reason, text: step.text }, FACTS, { ...DRAFT, machine_kind: kind }).map((x) => x.label);
    const expected = !step ? []
      : step.reason === "mcp_own_sandbox_off" ? ["Remove docs-search"]
      : step.reason === "mcp_sandbox_limit" ? ["Review MCP servers"]
      : [kind === "container" ? "Choose another runner" : "Choose another machine", "Remove docs-search"];
    expect(fixes).toEqual(expected);
  });
});
