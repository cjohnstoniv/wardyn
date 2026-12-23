/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { AdminRestartResult, RunState } from "./runs";

export interface RunAttention {
  kind: "approval" | "reauth" | "ado_consent" | "lost" | "takeover";
  by: "you" | "owner" | "admin" | "none";
  pending: number;
}

// POST /runs/{id}/revive's response (internal/api/run_revive.go's
// reviveResult, RL-10/RL-11): denied_added lists the host/egress denies the
// owner's CURRENT profile added over the run's frozen policy (empty when
// nothing new was blocked); agent_started is true only for a reboot/outage
// revive that also started the agent again (a proxy-only revive of a live
// run omits it).
export interface ReviveResult {
  run_id: string;
  denied_added: string[];
  proxy_release: string;
  agent_started?: boolean;
}

// GET /admin/runs/proxy-window's one row (internal/store's RunProxyRelease,
// F2/#580, PR #1317 review) — one live run whose proxy started on a release
// outside the supported N/N-1 window.
export interface RunProxyRelease {
  run_id: string;
  created_by: string;
  state: RunState;
  lost_reason?: "ended" | "reboot" | "outage" | "gone";
  proxy_release: string;
}

// GET /admin/runs/proxy-window (internal/api/run_revive.go's
// handleAdminProxyWindow, RL-10, F2/#580): release is this daemon's own
// version; window names the supported minors, newest first; outside is every
// live run outside it — these are the runs "Restart with current limits"
// bulk-restarts.
export interface AdminProxyWindowResult {
  release: string;
  window: string[];
  outside: RunProxyRelease[];
}

export interface AdminRestartResponse {
  results: AdminRestartResult[];
}
