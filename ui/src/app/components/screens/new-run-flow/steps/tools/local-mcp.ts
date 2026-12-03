/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */
// MCP servers that start from a command, each in a sandbox of its own (features.mcp_own_sandbox): which access
// rows are one, and what the deployment and the organisation allow.

import * as React from "react";
import type { AccessFacts, AccessRow } from "../../../../../lib/types/new-run-access";
import type { SetupStatus } from "../../../../../lib/types/setup";
import { useShellSetupStatus } from "../../../../wardyn/model-access-context";
import type { RunIntent } from "../../draft/run-intent";

/**
 * What the Add an MCP server dialog offers: "on" the server that starts from a command, "soon" a remote server alone with
 * the Coming soon note (the deployment has the feature off), "org_off" a remote server alone with the organisation's note
 * (its Local MCP servers setting is Off). features.local_mcp_servers is the switch and the setting both on; both are
 * absent when off, so an older daemon reads as "soon".
 */
export type LocalMcpMode = "on" | "soon" | "org_off";

export function localMcpMode(features: SetupStatus["features"] | undefined): LocalMcpMode {
  if (features?.local_mcp_servers) return "on";
  return features?.mcp_own_sandbox ? "org_off" : "soon";
}

export const useLocalMcpMode = (): LocalMcpMode => localMcpMode(useShellSetupStatus().status?.features);

export const isLocalMcp = (row: AccessRow): boolean => row.kind === "mcp" && row.mcp?.transport === "stdio";

/** The names of the secrets the draft's own components carry, by credential id: the access block never names one. */
export function secretNames(access: AccessFacts | undefined, intent: RunIntent): Map<string, string> {
  const out = new Map<string, string>();
  for (const row of access?.rows ?? []) {
    const at = /^inline:(\d+)$/.exec(row.source.id ?? "");
    const secrets = at ? intent.components?.[Number(at[1])]?.inline?.secrets : undefined;
    for (const c of access?.credentials ?? []) {
      const name = c.row === row.id ? secrets?.[Number(c.id.split(":secret:")[1])]?.secret_name : undefined;
      if (name) out.set(c.id, name);
    }
  }
  return out;
}

/** A secret a local server has in the sandbox: its name when the draft's own component says it, else the credential's label. */
export interface SandboxSecret {
  server: string;
  secret?: string;
}

export function sandboxSecrets(access: AccessFacts | undefined, intent: RunIntent): SandboxSecret[] {
  const names = secretNames(access, intent);
  return (access?.rows ?? []).filter(isLocalMcp).flatMap((row) =>
    (access?.credentials ?? [])
      .filter((c) => c.row === row.id && (c.delivery === "sandbox_env" || c.delivery === "sandbox_file"))
      .map((c) => ({ server: row.name, secret: names.get(c.id) || c.label || undefined })),
  );
}

/** harness id -> display name, from the shell's setup status. */
export function useHarnessNames(): ReadonlyMap<string, string> {
  const { status } = useShellSetupStatus();
  return React.useMemo(() => new Map((status?.harnesses ?? []).map((h) => [h.id, h.display])), [status]);
}
