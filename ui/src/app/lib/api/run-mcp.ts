/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's MCP servers: the ones a run starts from a command, each in a sandbox of its own
// (internal/api/run_mcp_sandbox_routes.go). Restart and Stop answer the run's list as it reads afterwards.
// A refusal (mcp_sandbox_run_ended, mcp_sandbox_starting, mcp_sandbox_unavailable, mcp_sandbox_unknown) throws an
// HttpError whose message is the server's own sentence, which the page shows as it is.
import { asJson, errEnvelope, HttpError, wfetch } from "./core";

// The states of a run's MCP sandbox row (internal/store/store_run_mcp_sandboxes.go).
export type RunMCPState = "starting" | "ready" | "restarting" | "stopped" | "failed";

export interface RunMCPServer {
  key: string;
  state: RunMCPState | (string & {});
  last_cause?: string;
  restarts: number;
  cpu_millis?: number;
  memory_mib?: number;
  updated_at: string;
  stopped_at?: string;
}

interface RunMCPServers {
  mcp_servers: RunMCPServer[];
}

const base = (runId: string) => `/runs/${encodeURIComponent(runId)}/mcp-servers`;

async function post(url: string): Promise<RunMCPServer[]> {
  const res = await wfetch(url, { method: "POST", asPerson: true });
  if (!res.ok) {
    const env = await errEnvelope(res);
    throw new HttpError(res.status, env.message, env.reason);
  }
  return (await asJson<RunMCPServers>(res)).mcp_servers ?? [];
}

/** The MCP server a row of the run's activity or approvals came from: the `mcp_sandbox` datum or scope key; "" for the agent's own row. */
export function mcpSandboxOf(source: unknown): string {
  const key = source && typeof source === "object" ? (source as Record<string, unknown>).mcp_sandbox : undefined;
  return typeof key === "string" ? key : "";
}

export const runMcp = {
  // GET /api/v1/runs/{id}/mcp-servers: the owner or an admin. Empty for a run with no server in a sandbox of its own.
  async list(runId: string): Promise<RunMCPServer[]> {
    const res = await wfetch(base(runId), { method: "GET" });
    return (await asJson<RunMCPServers>(res)).mcp_servers ?? [];
  },

  // POST .../{key}/restart: the run's owner or a super admin, on a live run.
  restart(runId: string, key: string): Promise<RunMCPServer[]> {
    return post(`${base(runId)}/${encodeURIComponent(key)}/restart`);
  },

  // POST .../{key}/stop: the run's owner or a security admin, on a live run.
  stop(runId: string, key: string): Promise<RunMCPServer[]> {
    return post(`${base(runId)}/${encodeURIComponent(key)}/stop`);
  },
};
