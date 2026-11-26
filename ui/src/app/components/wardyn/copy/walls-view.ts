/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's strings (/admin/walls and a run's walls). Imported directly by the lazy Walls screen and its scene
// model, never through copy.ts, whose barrel is in the eager entry chunk. Shape names are New Run's.

import { NR_SHARED } from "./new-run/shared";

export const WALLS_VIEW = {
  SHAPE: { fence: NR_SHARED.BARRIER_FENCE, wall: NR_SHARED.BARRIER_WALL, vault: NR_SHARED.BARRIER_VAULT },
  PLINTH_VM: "VM", // PROPOSED
  PLINTH_MACOS: "macOS", // PROPOSED
  EXIT_DOOR: "Exit door", // PROPOSED

  // Wall strata, by policy layer. A layer this console predates shows its raw name.
  LAYER: {
    MEMBER: "Member", // PROPOSED
    OPERATOR: "Operator", // PROPOSED
    BOUNDARY: "Wardyn boundary", // PROPOSED
    DEPLOYMENT: "Deployment", // PROPOSED
    UNIT: "Unit", // PROPOSED
    RESTRICTION: "Restriction", // PROPOSED
    PERSONAL: "Personal walls", // PROPOSED
    WALL_PRESET: "Wall preset", // PROPOSED
    AGENT_RULES: "Agent rules", // PROPOSED
    POLICY: "Policy", // PROPOSED
  },
  KNOBS: (list: string) => `sets ${list}`, // PROPOSED
  LOCKED: (list: string) => `locked: ${list}`, // PROPOSED
  NARROWED_BY_POLICY: "narrowed by policy", // PROPOSED
  REMOVED_BY: (layer: string) => `removed by ${layer}`, // PROPOSED

  // Paths, exits, gates and inner nodes.
  MAY_GO_HERE: "may go here", // PROPOSED
  ROUTE_NOT_REPORTED: "route not reported", // PROPOSED
  HAIRPIN: "Hairpin", // PROPOSED
  DISCOVERED: (how: string) => `discovered · ${how}`, // PROPOSED
  DISCOVERED_BY: {
    APPROVAL: "approval", // PROPOSED
    WILDCARD: "wildcard", // PROPOSED
    ALLOW_ALL: "allow-all", // PROPOSED
  },
  DIRECT: "Direct", // PROPOSED
  CORPORATE_PROXY: (n: number) => `Corporate proxy ${n}`, // PROPOSED
  CORPORATE_PROXIES: (n: number) => `Corporate proxies · ${n}`, // PROPOSED
  CA_TRUSTED: "corporate CA trusted", // PROPOSED
  ORG_EXIT: "Org exit", // PROPOSED
  BADGE: (known: number, discovered: number) => `${known} known · ${discovered} discovered`, // PROPOSED

  // Credentials, holds and doors in.
  ADDED_AT_DOOR: "added at the door; the agent holds none", // PROPOSED
  COPIED_IN: "copied in at dispatch", // PROPOSED
  CANNOT_BE_SAID: "cannot be said", // PROPOSED
  HELD_FOR_APPROVAL: "Held for approval", // PROPOSED
  HELD_SINCE: (ago: string) => `held since ${ago}`, // PROPOSED
  DOOR_APP: "App", // PROPOSED
  PORT: (port: number) => `port ${port}`, // PROPOSED
  INBOUND: "inbound", // PROPOSED

  // Counters (the last 15 minutes) and the impact labels, one per class.
  ALLOWED: "Allowed", // PROPOSED
  REFUSED: "Refused", // PROPOSED
  FAILED: "Failed", // PROPOSED
  HELD: "Held", // PROPOSED
  TOOL: "Tool", // PROPOSED
  NOT_RECORDED: "Not recorded", // PROPOSED
  UNCLASSIFIED: "Unclassified", // PROPOSED
  GUEST_OS: (n: number) => `of which guest OS: ${n}`, // PROPOSED

  // Banners.
  LIVE_UNAVAILABLE: "Live traffic unavailable", // PROPOSED
  DECISIONS_NOT_RECORDED: (n: number) => `${n} decisions not recorded`, // PROPOSED
  PARTIAL: "Partial: some rows were not read", // PROPOSED
  MORE_STRUCK: "More struck entries not shown", // PROPOSED
  COUNTS_STALE: "Counts may be out of date", // PROPOSED
  LIVE_RECONNECTING: "Live traffic reconnecting", // PROPOSED

  // The screen's states before there is a scene to draw.
  LOADING: "Loading the walls", // PROPOSED
  NOT_FOUND: "This run is not there, or its walls are not yours to see", // PROPOSED
  VIEW_UNAVAILABLE: "This server cannot show the Walls view", // PROPOSED
  SNAPSHOT_GONE: "The list changed while it was read; reading it again", // PROPOSED
  QUERY_INVALID: "The Walls view refused this request", // PROPOSED
  READ_FAILED: "The walls could not be read", // PROPOSED

  // The list view's Runs table.
  COL_RUN: "Run", // PROPOSED
  COL_UNIT: "Unit", // PROPOSED
  COL_RUNNER: "Runner", // PROPOSED
  COL_STATE: "State", // PROPOSED
  REMOTE_HOSTED: "remote-hosted", // PROPOSED
  NO_VALUE: "—", // PROPOSED
  ELSEWHERE: "Outside your units", // PROPOSED
  ELSEWHERE_RUNS: (n: number | string) => `${n} runs`, // PROPOSED
  ELSEWHERE_LIVE: (n: number | string) => `${n} live`, // PROPOSED
  ELSEWHERE_HELD_RUNS: (n: number | string) => `${n} runs held`, // PROPOSED
  ELSEWHERE_NOT_ALLOWED: (n: number | string) => `${n} denied, kinds not told apart`, // PROPOSED
  ELSEWHERE_ALLOWED: (n: number | string) => `${n} allowed, not comparable with your runs`, // PROPOSED

  // Where a node's data came from, for the inspector's "Source" line.
  SOURCE_RUN: (field: string) => `GET /api/v1/runs/{id}/walls · ${field}`, // PROPOSED
  SOURCE_TOPOLOGY: (field: string) => `GET /api/v1/walls/topology · ${field}`, // PROPOSED
  SOURCE_STREAM: (field: string) => `GET /api/v1/runs/{id}/walls/stream · ${field}`, // PROPOSED
} as const;
