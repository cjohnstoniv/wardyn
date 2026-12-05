/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// One entry of GET /runs/{id}'s agent_config_load (pkg/client.RunAgentConfigLoad). path is the drive's path in the
// sandbox, the same as its RunAttachment's target. The counts are the sandbox's own report, never proof of an install.
export interface RunAgentConfigLoad {
  path: string;
  // pending until the report is read; then the installer's outcome; not_reported when the run ended with no report or
  // the report left this drive out.
  state: "pending" | "loaded" | "partial" | "refused" | "none" | "not_reported";
  // On refused: path, link, limit, deadline, changed, unreadable or stage. On not_reported: missing, invalid,
  // unreachable or not_read.
  reason?: string;
  installed: number;
  kept: number;
  skipped: number;
  failed: number;
}
