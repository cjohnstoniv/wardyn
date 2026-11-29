/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's organisation scene strings: the city of machines (buildings), pools (floors) and runs (rooms).
// Imported directly by the lazy Walls screen and its org model, never through copy.ts, whose barrel is in the eager
// entry chunk. The run kinds and trust words are the Runners screens'; the counter, gate and exit words are the run
// scene's.

import { RUNNER_KIND, RUNNER_TRUST } from "./runner-pools";
import { WALLS_VIEW } from "./walls-view";

export const WALLS_CITADEL = {
  // The first-visit key.
  KEY_INTRO: "This map shows where runs are running and have run. Building = a machine (cluster, server, laptop), Floor = a pool on that machine, Room = one run.", // PROPOSED
  KEY_CITY: "City", // PROPOSED
  KEY_CITY_WHAT: "your organisation", // PROPOSED
  KEY_BUILDING: "Building", // PROPOSED
  KEY_BUILDING_WHAT: "a machine; its shape is its type", // PROPOSED
  KEY_BUILDING_WHAT_UNIT: "a machine", // PROPOSED
  KEY_TOWER: "Tower", // PROPOSED
  KEY_TOWER_WHAT: "the control plane's own machine", // PROPOSED
  KEY_CAMPUS: "Campus", // PROPOSED
  KEY_CAMPUS_WHAT: RUNNER_TRUST.ORG,
  KEY_HOUSE: "House", // PROPOSED
  KEY_HOUSE_WHAT: "a person's computer", // PROPOSED
  KEY_UNLISTED: "Grey block", // PROPOSED
  KEY_UNLISTED_WHAT: "a runner not listed", // PROPOSED
  KEY_FLOOR: "Floor", // PROPOSED
  KEY_FLOOR_WHAT: "a pool on that machine", // PROPOSED
  KEY_ROOM: "Room", // PROPOSED
  KEY_ROOM_WHAT: "one run", // PROPOSED

  // Buildings: one per machine.
  HOME_SECURITY: RUNNER_KIND.REMOTE,
  HOME_UNIT: "Home machine", // PROPOSED
  DEVICE: (id: string) => `Personal device · ${id}`, // PROPOSED
  UNLISTED: (id: string) => `Runner not listed · ${id}`, // PROPOSED
  MACHINE: (n: number) => `A machine · Machine ${n}`, // PROPOSED
  ONLINE: "Online", // PROPOSED
  OFFLINE: "Offline", // PROPOSED

  // Floors: one per pool on a machine.
  POOL_PERSONAL: "Personal pool", // PROPOSED
  POOL_NOT_LISTED: "Pool not listed", // PROPOSED
  POOL_NONE: "No pool", // PROPOSED
  POOL_N: (n: number) => `Pool ${n}`, // PROPOSED

  // Rooms past the fold, queues and marks.
  FOLDED: (n: number) => `+${n}`, // PROPOSED
  QUEUE: (n: number) => `Queue ×${n}`, // PROPOSED
  QUEUE_WAITING: "waiting at the stair", // PROPOSED
  QUEUE_UNPLACED: (n: number) => `Queued, no machine yet ×${n}`, // PROPOSED
  MARK_MORE: (word: string, n: number) => `${word} ×${n}`, // PROPOSED

  // Gates in the org wall.
  DIRECT: WALLS_VIEW.DIRECT,
  CORPORATE_PROXY: WALLS_VIEW.CORPORATE_PROXY,
  MORE_PROXIES: (n: number) => `+${n} ${n === 1 ? "corporate proxy" : "corporate proxies"}`, // PROPOSED
  ORG_EXIT: WALLS_VIEW.ORG_EXIT,
  ROUTE_NOT_REPORTED: WALLS_VIEW.ROUTE_NOT_REPORTED,

  // The hover line: "This is <kind>: <name>".
  DESCRIBE: (kind: string, name: string) => `This is ${kind}: ${name}`, // PROPOSED
  KIND_BUILDING: "a building (a machine)", // PROPOSED
  KIND_FLOOR: "a floor (a pool)", // PROPOSED
  KIND_ROOM: "a room (one run)", // PROPOSED
  KIND_GATE: "an org gate", // PROPOSED
  KIND_ORG_EXIT: "the org exit", // PROPOSED
  KIND_KEEP: "the control plane", // PROPOSED
  KIND_ROAD: "a road", // PROPOSED
  KIND_QUEUE: "a queue", // PROPOSED
  KIND_CHIP: "earlier runs", // PROPOSED
  KEEP_NAME: "approvals · keys · recordings · audit", // PROPOSED

  // The inspector: what this is, its state, what you can do here.
  WHAT_ORG: "This is your organisation, drawn as a city inside its wall: every building, run and way out of it is here.", // PROPOSED
  WHAT_ORG_UNIT: "This is your organisation, drawn as a city inside its wall. You see your own unit only.", // PROPOSED
  WHAT_BUILDING: "This is a building: one machine that runs sandboxes. Each floor is one pool.", // PROPOSED
  WHAT_FLOOR: "This is a floor: one pool on this machine. The same pool on another machine is a floor there.", // PROPOSED
  WHAT_ROOM: "This is a room: one run, an agent working in its own sandbox with its own network rules.", // PROPOSED
  WHAT_GATE: "This is an org gate: every request that leaves through this gate follows its line.", // PROPOSED
  WHAT_ORG_EXIT: "This is the org exit: every request of yours leaves here.", // PROPOSED
  WHAT_KEEP: "This is the control plane: it holds approvals, keys, recordings and the audit ledger. No traffic passes through it.", // PROPOSED
  WHAT_QUEUE: "This is a queue: runs waiting for a free runner in this pool.", // PROPOSED
  WHAT_CHIP: "These are earlier runs on this floor, folded so the newest stay in view.", // PROPOSED
  WHAT_ROAD: "This is a road: where this machine's traffic goes to leave the organisation.", // PROPOSED
  F_BUILDINGS: "Buildings", // PROPOSED
  F_RUNS: "Runs", // PROPOSED
  F_RUNS_VALUE: (live: number, ended: number) => `${live} live · ${ended} ended`, // PROPOSED
  F_IDLE_MACHINES: "Machines with no runs", // PROPOSED
  F_IDLE_DEVICES: "Devices with no runs", // PROPOSED
  F_HOSTS: "Busiest hosts", // PROPOSED
  F_KIND: "Machine", // PROPOSED
  F_FLOORS: "Floors (pools)", // PROPOSED
  F_RUNNER: "Runner", // PROPOSED
  F_GATE: "Gate", // PROPOSED
  F_POOL: "Pool", // PROPOSED
  F_SPANS: "Spans", // PROPOSED
  F_SPANS_VALUE: (n: number, names: string) => `${n} ${n === 1 ? "machine" : "machines"}: ${names}`, // PROPOSED
  F_QUEUED: "Queued", // PROPOSED
  F_RUNNERS: "Runners", // PROPOSED
  F_STATE: "State", // PROPOSED
  F_CONFINEMENT: "Confinement", // PROPOSED
  F_MACHINE: "Machine", // PROPOSED
  F_UNIT: "Unit", // PROPOSED
  F_STARTED_BY: "Started by", // PROPOSED
  F_STARTED: "Started", // PROPOSED
  F_LAST_15: "Last 15 min", // PROPOSED
  F_ADDR: "Address", // PROPOSED
  F_CA: "Corporate CA", // PROPOSED
  F_ROUTE: "Route", // PROPOSED
  F_ROUTE_OUT: (gate: string) => `${gate} → outside`, // PROPOSED
  F_ROUTE_UNIT: "org exit → outside (route not shown)", // PROPOSED
  F_USED_BY: "Machines using it", // PROPOSED
  F_EARLIER: "Earlier runs", // PROPOSED
  F_LIVE: "Live", // PROPOSED
  F_HOLDS: "Holds", // PROPOSED
  F_TRAFFIC: "Traffic", // PROPOSED
  F_NO_TRAFFIC: "no traffic passes through it", // PROPOSED
  F_NO_MACHINE: "no machine yet", // PROPOSED
  MORE_NAMES: (n: number) => `+${n}`, // PROPOSED
  VIEW_AUDIT: "View audit", // PROPOSED
  VIEW_RUNNERS: "View runners", // PROPOSED
  VIEW_POOL: "View pool", // PROPOSED
  SHOW_POOL: "Show this pool everywhere", // PROPOSED
  FLY_IN: "Fly in", // PROPOSED
  OPEN_RUN: "Open run", // PROPOSED
  NOTHING_TO_DO: "Nothing to do here for your role.", // PROPOSED

  // The org stop's HUD: where you are, the stops, search, the pool picker, the key and the panel sheet.
  CRUMB_NAV: "Where you are", // PROPOSED
  CRUMB_ORG: "Organisation", // PROPOSED
  STOPS: "Stops", // PROPOSED
  STOP_ORG: "Org", // PROPOSED
  STOP_BUILDING: "Building", // PROPOSED
  STOP_RUN: "Run", // PROPOSED
  SEARCH_PLACEHOLDER: "Search a building, pool, run or runner", // PROPOSED
  SEARCH_PLACEHOLDER_UNIT: "Search a machine, pool, run or unit", // PROPOSED
  POOL_PICKER: "Pool", // PROPOSED
  ALL_POOLS: "All pools", // PROPOSED
  KEYS_HINT: "Pick a building to go in · H home · / search · Esc back", // PROPOSED
  KEY_TITLE: "Key", // PROPOSED
  KEY_HIDE: "Hide key", // PROPOSED
  INSPECT_WHAT: "What this is", // PROPOSED
  INSPECT_STATE: "State", // PROPOSED
  INSPECT_CAN: "What you can do here", // PROPOSED
  SHEET_GRIP: "Collapse or expand the panel sheet", // PROPOSED

  // The org stop's 2D tables.
  TABLE_ORG: "Machines, pools and runs", // PROPOSED
  COL_MACHINE: "Machine", // PROPOSED
  COL_KIND: "Kind", // PROPOSED
  COL_FLOORS: "Floors", // PROPOSED
  COL_LIVE_RUNS: "Live runs", // PROPOSED
  COL_ENDED_RUNS: "Ended runs", // PROPOSED
  COL_GATE: "Gate", // PROPOSED
  COL_POOL: "Pool", // PROPOSED
  COL_RUNS: "Runs", // PROPOSED
  COL_QUEUED: "Queued", // PROPOSED
} as const;
