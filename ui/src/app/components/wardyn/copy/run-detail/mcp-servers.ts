/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's MCP servers: the panel (a row per server that runs in a sandbox of its own), the Restart and Stop
// confirms, the Policy tab's section for each sandbox, the labels on its egress rows and approvals, and the
// containment line. The words are the approved copy's, byte for byte. A refusal the server answers
// (mcp_sandbox_run_ended and its kin) is shown as served and has no string here.

export const MCP_SERVERS = {
  EYEBROW: "MCP servers",
  COL_NAME: "Name",
  COL_WHERE: "Where it runs",
  COL_STATE: "State",
  COL_ACCESS: "Access",
  COL_HOSTS: "Hosts",
  COL_CALLS: "Calls",
  WHERE_OWN_SANDBOX: "Own sandbox",
  WHERE_BESIDE_VM: "Own sandbox, beside the VM",
  ACCESS_SAME: "Same as the run",
  ACCESS_NARROWER: "Narrower than the run",
  ACCESS_OWN: "Its own policy",
  calls: (allowed: number, refused: number, waiting: number) => `${allowed} allowed · ${refused} refused · ${waiting} waiting`,
  STOP: "Stop",
  STATE_RESTARTING: "Restarting",
  LINE_RESTART_LIMIT: "Stopped after 3 restarts in 10 minutes.",
  LINE_FAILED: "This MCP server's sandbox is not running.",
  // The accessible names of a row's two buttons: the visible labels stay Restart and Stop.
  restartLabel: (server: string) => `Restart ${server}`,
  stopLabel: (server: string) => `Stop ${server}`,
} as const;

export const MCP_CONFIRM = {
  restartTitle: (server: string) => `Restart ${server}?`,
  RESTART_DESCRIPTION:
    "Its sandbox starts again from the same settings. The server's session is lost. Tool calls to it fail until the agent's harness opens a new session.",
  stopTitle: (server: string) => `Stop ${server}?`,
  stopDescription: (server: string) => `The agent's calls to ${server} are refused until it is restarted.`,
} as const;

// The Policy tab: one section for each MCP sandbox.
export const MCP_POLICY = {
  heading: (server: string) => `${server}'s sandbox`,
  access: (mode: string) => `Access: ${mode}`,
  hostsValue: (count: number, hosts: readonly string[]) => `${count} hosts · ${hosts.join(", ")}`,
  SIZE: "Size",
  NARROWED_HEADING: "What the final check narrowed",
  removedByOrg: (host: string) => `Removed ${host}: your organisation denies it.`,
} as const;

// A row of the run's activity or approvals that came from a server's sandbox; the agent's own call to a server keeps its mcp_server label.
export const MCP_ROW = {
  chip: (server: string) => `MCP: ${server}`,
  refusedDown: (server: string) => `Refused: ${server}'s sandbox is not running.`,
  source: (server: string) => `from ${server}'s sandbox`,
} as const;

export const MCP_CONTAINMENT = {
  waitingToStop: (server: string) => `Waiting for ${server}'s sandbox to stop.`,
} as const;
