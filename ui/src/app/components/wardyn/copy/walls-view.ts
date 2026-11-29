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
  // Marks the scene draws: an impact's count, an unclassified impact, and the hold at the door with its count.
  IMPACT_TIMES: (n: number) => `×${n}`, // PROPOSED
  IMPACT_UNKNOWN: "?", // PROPOSED
  HOLD_MARK: (label: string, n: number) => `${label} · +${n}`, // PROPOSED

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
  // The written reason for a broad entry, security view only: each layer's reason, or none recorded.
  PATH_REASON: (layer: string, reason: string) => `Reason (${layer}): ${reason}`, // PROPOSED
  PATH_NO_REASON: "No reason recorded", // PROPOSED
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

  // The list view.
  TABLE_RUNS: "Runs", // PROPOSED
  LIST_EMPTY: "No runs in this window", // PROPOSED
  NOT_SHOWN_ELSEWHERE: (n: number | string) => `Not shown: ${n} runs elsewhere`, // PROPOSED

  // The run's HUD: breadcrumb, panels, switches and keys.
  BREADCRUMB_ROOT: "Walls", // PROPOSED
  LAST_15_MIN: "Last 15 min", // PROPOSED
  COUNTERS: "Counters", // PROPOSED
  INSPECTOR: "Inspector", // PROPOSED
  INSPECTOR_EMPTY: "Pick a node, or focus the scene and press Tab", // PROPOSED
  SOURCE: (source: string) => `Source: ${source}`, // PROPOSED
  IDN_NOTE: "Name not verified: it holds punycode, non-ASCII or stripped characters", // PROPOSED
  APPROVALS_LINK: "Open approvals", // PROPOSED
  REDUCED_MOTION: "Reduced motion", // PROPOSED
  QUALITY: "Quality", // PROPOSED
  QUALITY_HIGH: "High", // PROPOSED
  QUALITY_LOW: "Low", // PROPOSED
  QUALITY_2D: "2D", // PROPOSED
  LIST_VIEW: "List view", // PROPOSED
  KEYS_HINT: "Tab next node · Enter jump to the approvals link · H home · G fold or unfold proxies · Esc back to the list", // PROPOSED
  SCENE_REGION: "Run scene", // PROPOSED
  NEEDS_WEBGL2: "3D view needs WebGL 2", // PROPOSED
  MAP: "Map", // PROPOSED
  MAP_ROOM: "Agent room", // PROPOSED

  // The run's 2D tables.
  TABLE_PATHS: "Paths", // PROPOSED
  TABLE_GATES: "Gates and inner hosts", // PROPOSED
  TABLE_STRUCK: "Struck", // PROPOSED
  TABLE_HOLDS: "Holds", // PROPOSED
  TABLE_CREDENTIALS: "Credentials", // PROPOSED
  TABLE_DOORS: "Doors in", // PROPOSED
  TABLE_STRATA: "Wall layers", // PROPOSED
  COL_HOST: "Host or entry", // PROPOSED
  COL_KIND: "Kind", // PROPOSED
  COL_ROUTE: "Route", // PROPOSED
  COL_GATE: "Gate or inner", // PROPOSED
  COL_DISCOVERED: "Discovered", // PROPOSED
  COL_NAME: "Name", // PROPOSED
  COL_DETAIL: "Detail", // PROPOSED
  COL_STRUCK_AT: "Struck at", // PROPOSED
  COL_COUNT: "Count", // PROPOSED
  COL_WHERE: "Where", // PROPOSED
  COL_COUNTER: "Counter", // PROPOSED
  KIND: {
    HOST: "Host", // PROPOSED
    WILDCARD: "Wildcard", // PROPOSED
    ALLOW_ALL: "Allow all", // PROPOSED
    EXIT: "Exit", // PROPOSED
    GATE: "Gate", // PROPOSED
    GATE_CLUSTER: "Proxy cluster", // PROPOSED
    INTERNAL_HOST: "Internal host", // PROPOSED
    REDIRECT: "Redirect", // PROPOSED
    CONTROL_PLANE: "Wardyn control plane", // PROPOSED
    SECRET_STORE: "Secret store", // PROPOSED
  },

  // A unit's candidate allowlist (a dry run), under the list: the counts of its current revision. `checked` is
  // listed plus would deny.
  CANDIDATE_LIST: (rev: string) => `Candidate list · revision ${rev}`,
  CANDIDATE_NONE: "No allowed requests seen under this candidate list yet",
  CANDIDATE_CHECKED_LABEL: "Checked",
  CANDIDATE_CHECKED: (wouldDeny: number, checked: number) => `${wouldDeny} of ${checked} requests the host check allowed are not on the candidate list`,
  CANDIDATE_CHECKED_SUB: (listed: string, wouldDeny: string) => `listed ×${listed} · would deny ×${wouldDeny}`,
  CANDIDATE_BROKERED_LABEL: "Not decided by the list",
  CANDIDATE_BROKERED: (brokered: number) => `${brokered} more went through Wardyn's model, git and other brokers, which the list does not decide`,
  CANDIDATE_BROKERED_SUB: "brokered",
  CANDIDATE_NOTE: "A candidate list changes nothing. Allowed requests are checked against it and counted in Walls.",

  // The legend: one row per kind and tone the scene holds, then the traffic.
  LEGEND_TITLE: "Legend", // PROPOSED
  LEGEND: {
    STRATUM: "Wall layer · a policy layer that set this run's walls", // PROPOSED
    RESTRICTION: "Restriction · a layer that narrows the walls", // PROPOSED
    STRATUM_UNIT: "Unit · the run's unit, up to the units you administer", // PROPOSED
    SEAM: "Seam · narrowed by policy, by a layer not shown", // PROPOSED
    STRUCK: "Grey mark · a struck entry, removed by a wall layer", // PROPOSED
    PATH: "Egress · room → exit door → one line per proxy path", // PROPOSED
    PATH_UNIT: "Egress · a host the run reached, out through the org exit", // PROPOSED
    FAN: "Faint fan · may go here (wildcard or allow-all)", // PROPOSED
    EXIT: "Path end · where one line stops: Direct, a corporate proxy, or an inner node", // PROPOSED
    HAIRPIN: "Hairpin · a path via a proxy that comes back in to an inner node, drawn on the proxy's line", // PROPOSED
    ORG_EXIT: "Org exit · one exit; the route past it is not shown to unit admins", // PROPOSED
    GATE: "Gate · Direct, or one corporate proxy", // PROPOSED
    GATE_CLUSTER: "Proxy cluster · the corporate proxies, folded; G unfolds them", // PROPOSED
    INNER: "Inner node · a host inside the organisation", // PROPOSED
    CREDENTIAL: "Credential · added at the door; the agent holds none", // PROPOSED
    COPIED_IN: "Copied in · a secret placed at dispatch", // PROPOSED
    GRANT_UNKNOWN: "Credential · where it is held cannot be said", // PROPOSED
    HOLD: "Held for approval · at the door, with the oldest wait", // PROPOSED
    DOOR_IN: "Doors in · an app the run serves, through the floor, never the exit door", // PROPOSED
    ALLOWED: "Moving light · allowed traffic, out through the exit door", // PROPOSED
    REFUSED: "Red spark on the exit door · refused by Wardyn", // PROPOSED
    HELD: "Amber spark on the exit door · held for approval", // PROPOSED
    FAULT: "Broken ring · failed, drawn where the line ends", // PROPOSED
    UNCLASSIFIED: "Grey spark on the exit door · unclassified", // PROPOSED
    UNIT_REFUSED: "Grey spark on the exit door · refused", // PROPOSED
    UNIT_HELD: "Grey at the door · held for approval", // PROPOSED
  },
} as const;
