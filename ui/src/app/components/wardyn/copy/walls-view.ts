/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's strings (/admin/walls and a run's walls). Imported directly by the lazy Walls screen and its scene
// model, never through copy.ts, whose barrel is in the eager entry chunk. Shape names are New Run's.

import { NR_SHARED } from "./new-run/shared";

export const WALLS_VIEW = {
  SHAPE: { fence: NR_SHARED.BARRIER_FENCE, wall: NR_SHARED.BARRIER_WALL, vault: NR_SHARED.BARRIER_VAULT },
  PLINTH_VM: (vm: string) => `VM plinth · ${vm}`,
  PLINTH_MACOS: "macOS VM",
  EXIT_DOOR: { gate: "Exit door · a gate", arch: "Exit door · open arch", closed: "Exit door · closed", none: "No door · sealed" },
  // Marks the scene draws: an impact's count, an unclassified impact, and the hold at the door with its count.
  IMPACT_TIMES: (n: number) => `×${n}`,
  IMPACT_UNKNOWN: "?",
  HOLD_MARK: (mmss: string, extra: number) => `held · ${mmss}${extra > 0 ? ` · +${extra}` : ""}`,

  // Wall strata, by policy layer. A layer this console predates shows its raw name.
  LAYER: {
    MEMBER: "Member",
    OPERATOR: "Operator",
    BOUNDARY: "Wardyn boundary",
    DEPLOYMENT: "Deployment",
    UNIT: "Unit",
    RESTRICTION: "Restriction",
    PERSONAL: "Personal walls",
    WALL_PRESET: "Wall preset",
    AGENT_RULES: "Agent rules",
    POLICY: "Policy",
  },
  KNOBS: (list: string) => `sets ${list}`,
  LOCKED: (list: string) => `locked: ${list}`,
  NARROWED_BY_POLICY: "narrowed by policy",
  REMOVED_BY: (layer: string) => `removed by ${layer} · verified`,

  // Paths, exits, gates and inner nodes.
  MAY_GO_HERE: "may go here · a wildcard rule",
  MAY_GO_HERE_ALLOW_ALL: "may go here · an allow-all rule",
  // The written reason for a broad entry, security view only: each layer's reason, or none recorded.
  PATH_REASON: (layer: string, reason: string) => `Reason (${layer}): ${reason}`,
  PATH_NO_REASON: "No reason recorded",
  ROUTE_NOT_REPORTED: "route not reported",
  HAIRPIN: "Hairpin",
  DISCOVERED: (how: string) => `discovered · ${how}`,
  DISCOVERED_BY: {
    APPROVAL: "approval",
    WILDCARD: "wildcard",
    ALLOW_ALL: "allow-all",
  },
  DIRECT: "Direct",
  CORPORATE_PROXY: (n: number) => `Corporate proxy ${n}`,
  CORPORATE_PROXIES: (n: number) => `Corporate proxies · ${n}`,
  CA_TRUSTED: "trusted",
  ORG_EXIT: "Org exit",
  BADGE: (known: number, discovered: number) => `${known} known · ${discovered} discovered`,

  // Credentials, holds and doors in.
  ADDED_AT_DOOR: "added at the door; the agent holds none",
  COPIED_IN: "copied in at dispatch",
  CANNOT_BE_SAID: "cannot be said",
  HELD_FOR_APPROVAL: "Held for approval",
  HELD_SINCE: (ago: string) => `held since ${ago}`,
  DOOR_APP: "App",
  PORT: (port: number) => `port ${port}`,
  INBOUND: "inbound",

  // Counters (the last 15 minutes) and the impact labels, one per class.
  ALLOWED: "Allowed",
  REFUSED: "Refused",
  FAILED: "Failed",
  HELD: "Held",
  TOOL: "Tool",
  NOT_RECORDED: "Not recorded",
  UNCLASSIFIED: "Unclassified",
  GUEST_OS: (n: number) => `of which guest OS: ${n}`,

  // Banners.
  LIVE_UNAVAILABLE: "Live traffic unavailable",
  DECISIONS_NOT_RECORDED: (n: number) => `${n} decisions not recorded`,
  PARTIAL: "Partial: some rows were not read",
  MORE_STRUCK: "More struck entries not shown",
  COUNTS_STALE: "Counts may be out of date",
  LIVE_RECONNECTING: "Live traffic reconnecting",

  // The screen's states before there is a scene to draw.
  LOADING: "Loading the walls",
  NOT_FOUND: "This run is not there, or its walls are not yours to see",
  VIEW_UNAVAILABLE: "This server cannot show the Walls view",
  SNAPSHOT_GONE: "The list changed while it was read; reading it again",
  RUN_LIST_CUT: "Too many runs to read them all, and this run is not among those read. It may still be there; the list is read again on its own",
  QUERY_INVALID: "The Walls view refused this request",
  READ_FAILED: "The walls could not be read",

  // The list view's Runs table.
  COL_RUN: "Run",
  COL_UNIT: "Unit",
  COL_RUNNER: "Runner",
  COL_STATE: "State",
  REMOTE_HOSTED: "remote-hosted",
  NO_VALUE: "—",
  ELSEWHERE: "Outside your units",
  ELSEWHERE_RUNS: (n: number | string) => `${n} runs`,
  ELSEWHERE_LIVE: (n: number | string) => `${n} live`,
  ELSEWHERE_HELD_RUNS: (n: number | string) => `${n} runs held`,
  ELSEWHERE_NOT_ALLOWED: (n: number | string) => `${n} denied, kinds not told apart`,
  ELSEWHERE_ALLOWED: (n: number | string) => `${n} allowed, not comparable with your runs`,

  // Where a node's data came from, for the inspector's "Source" line.
  SOURCE_RUN: (field: string) => `GET /api/v1/runs/{id}/walls · ${field}`,
  SOURCE_TOPOLOGY: (field: string) => `GET /api/v1/walls/topology · ${field}`,
  SOURCE_STREAM: (field: string) => `GET /api/v1/runs/{id}/walls/stream · ${field}`,

  // The list view.
  TABLE_RUNS: "Runs",
  LIST_EMPTY: "No runs in this window",
  NOT_SHOWN_ELSEWHERE: (n: number | string) => `Not shown: ${n} runs elsewhere`,

  // The run's HUD: breadcrumb, panels, switches and keys.
  BREADCRUMB_ROOT: "Organisation",
  LAST_15_MIN: "Last 15 min",
  COUNTERS: "Counters",
  INSPECTOR: "Inspector",
  INSPECTOR_EMPTY: "Pick a node, or focus the scene and press Tab",
  SOURCE: (source: string) => `Source: ${source}`,
  IDN_NOTE: "Name not verified: it holds punycode, non-ASCII or stripped characters",
  APPROVALS_LINK: "Open approvals",
  REDUCED_MOTION: "Reduced motion",
  QUALITY: "Quality",
  QUALITY_HIGH: "High",
  QUALITY_LOW: "Low",
  QUALITY_2D: "2D",
  LIST_VIEW: "List view",
  SCENE_REGION: "Run scene",
  SCENE_REGION_ORG: "3D city view of your organisation",
  NEEDS_WEBGL2: "WebGL is not available here. The list view carries the same data.",
  MAP: "Map",
  MAP_ROOM: "Agent room",

  // The run's 2D tables.
  TABLE_PATHS: "Paths",
  TABLE_GATES: "Gates and inner hosts",
  TABLE_STRUCK: "Struck",
  TABLE_HOLDS: "Holds",
  TABLE_CREDENTIALS: "Credentials",
  TABLE_DOORS: "Doors in",
  TABLE_STRATA: "Wall layers",
  COL_HOST: "Host or entry",
  COL_KIND: "Kind",
  COL_ROUTE: "Route",
  COL_GATE: "Gate or inner",
  COL_DISCOVERED: "Discovered",
  COL_NAME: "Name",
  COL_DETAIL: "Detail",
  COL_STRUCK_AT: "Struck at",
  COL_COUNT: "Count",
  COL_WHERE: "Where",
  COL_COUNTER: "Counter",
  KIND: {
    HOST: "Host",
    WILDCARD: "Wildcard",
    ALLOW_ALL: "Allow all",
    EXIT: "Exit",
    GATE: "Gate",
    GATE_CLUSTER: "Proxy cluster",
    INTERNAL_HOST: "Internal host",
    REDIRECT: "Redirect",
    CONTROL_PLANE: "Wardyn control plane",
    SECRET_STORE: "Secret store",
  },
  INNER_LINE: (kind: string) => `inner node · ${kind}`,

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
  LEGEND_TITLE: "Legend",
  LEGEND: {
    STRATUM: "Wall layer · a policy layer that set this run's walls",
    RESTRICTION: "Restriction · a layer that narrows the walls",
    STRATUM_UNIT: "Unit · the run's unit, up to the units you administer",
    SEAM: "Seam · narrowed by policy, by a layer not shown",
    STRUCK: "Grey mark · a struck entry, removed by a wall layer",
    PATH: "Egress · room → exit door → one line per proxy path",
    PATH_UNIT: "Egress · a host the run reached, out through the org exit",
    FAN: "Faint fan · may go here (wildcard or allow-all)",
    EXIT: "Path end · where one line stops: Direct, a corporate proxy, or an inner node",
    HAIRPIN: "Hairpin · a path via a proxy that comes back in to an inner node, drawn on the proxy's line",
    ORG_EXIT: "Org exit · one exit; the route past it is not shown to unit admins",
    GATE: "Gate · Direct, or one corporate proxy",
    GATE_CLUSTER: "Proxy cluster · the corporate proxies, folded; G unfolds them",
    INNER: "Inner node · a host inside the organisation",
    CREDENTIAL: "Credential · added at the door; the agent holds none",
    COPIED_IN: "Copied in · a secret placed at dispatch",
    GRANT_UNKNOWN: "Credential · where it is held cannot be said",
    HOLD: "Held for approval · at the door, with the oldest wait",
    DOOR_IN: "Doors in · an app the run serves, through the floor, never the exit door",
    ALLOWED: "Comet · sampled allowed traffic",
    REFUSED: "Red spark on the exit door · refused by Wardyn",
    HELD: "Amber spark on the exit door · held for approval",
    FAULT: "Broken ring · failed, drawn where the line ends",
    UNCLASSIFIED: "Grey spark on the exit door · unclassified",
    UNIT_REFUSED: "Grey spark on the exit door · refused",
    UNIT_HELD: "Grey at the door · held for approval",
  },
} as const;
