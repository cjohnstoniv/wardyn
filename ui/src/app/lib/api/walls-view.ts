/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's client: GET /walls/topology (and its continuation pages), GET /runs/{id}/walls and the run's
// live stream, GET /runs/{id}/walls/stream. The types mirror internal/api's WallsTopology … RunWallsInner and
// WallsFrame … WallsNotice, json tag for json tag; walls-view.wire.test.ts reads the Go source and keeps them equal.
// The personal walls client (/me/walls) is walls.ts, a different surface.

import type { ConfinementClass, RunAttention, RunPlacement, RunState } from "../types/runs";
import type { MachineKind } from "../types/machine-kind";
import type { GrantKind } from "../types/policy";
import type { RunnerOwnerKind, RunnerView } from "../types/runners";
import type { CapabilitySubjectType } from "../types/permissions";
import type { BoundaryMode } from "./boundary";
import { asJson, HttpError, wfetch } from "./core";
import { readEventStream } from "./run-events";

/** A counters value on the wire: the full counts for the security tier and a run's owner, the unit counts for a
 *  unit admin. The projection, never the shape, decides how a screen reads one. */
export type WallsAnyCounters = WallsCounters | WallsUnitCounters;

export interface WallsTopology {
  as_of: string;
  scope: "org" | "unit_subtree";
  window_sec: number;
  partial?: boolean;
  units: WallsUnit[];
  runs: WallsRuns;
  hosts: WallsHost[];
  edges: WallsEdges;
  elsewhere?: WallsElsewhere;
  boundary?: WallsBoundary;
  restrictions?: WallsRestrictionRef[];
  runners?: RunnerView[];
  devices?: WallsDevices;
  pools?: WallsPool[];
  sites?: WallsSite[];
  gates?: WallsGate[];
}

export interface WallsTopologyPage {
  as_of: string;
  scope: "org" | "unit_subtree";
  window_sec: number;
  partial?: boolean;
  runs: WallsRuns;
  edges: WallsEdges;
}

export interface WallsRuns {
  items: WallsRunItem[];
  next_cursor?: string;
}

export interface WallsEdges {
  unit_host?: WallsEdge[];
  run_host?: WallsEdge[];
  next_cursor?: string;
}

export interface WallsEdge {
  unit_id?: string;
  run_id?: string;
  host: string;
  port: number;
  counters: WallsAnyCounters;
}

export interface WallsHost {
  host: string;
  port: number;
  counters: WallsAnyCounters;
}

export interface WallsUnit {
  id: string;
  name: string;
  parent_id?: string;
  kind?: string;
  mode?: string;
  depth: number;
  subjects?: WallsSubject[];
  egress_mode: "allowlist" | "allow_all" | "sealed" | "unknown";
  error?: string;
  runs?: WallsUnitRuns;
  egress?: WallsAnyCounters;
  candidate?: WallsUnitCandidate;
}

/** A unit's candidate allowlist: the verdict counts of its runs' allowed requests under its current revision.
 *  listed and would_deny are the requests the host check allowed that the list does and does not match; brokered
 *  went through a Wardyn broker, which no allowlist decides. Weighted for a security caller, one per row otherwise. */
export interface WallsUnitCandidate {
  revision: string;
  listed: number;
  would_deny: number;
  brokered: number;
}

export interface WallsSubject {
  subject_type: CapabilitySubjectType;
  subject: string;
}

export interface WallsUnitRuns {
  live: number;
  held: number;
  by_state: Partial<Record<RunState, number>>;
}

export interface WallsRunItem {
  id: string;
  unit_id?: string;
  state: RunState;
  confinement_class: ConfinementClass;
  placement: RunPlacement;
  runner_id?: string;
  runner_pool_id?: string;
  machine_kind?: MachineKind;
  created_by: string;
  created_at: string;
  counters?: WallsAnyCounters;
  restriction_ids?: string[];
  attention?: RunAttention;
  owner_kind?: RunnerOwnerKind;
  egress?: "sealed" | "allowlist" | "open";
}

export interface WallsCounters {
  allowed: number;
  refused: number;
  guest: number;
  held: number;
  fault: number;
  fidelity: number;
  tool_rule: number;
  unclassified: number;
  control: number;
  config: number;
  late: number;
}

export interface WallsUnitCounters {
  allowed: number;
  refused: number;
  guest: number;
  held: number;
  fault: number;
  fidelity: number;
  unclassified: number;
}

/** Under 5 runs, every field reads "<5". */
export interface WallsElsewhere {
  runs: number | "<5";
  live: number | "<5";
  held: number | "<5";
  not_allowed: number | "<5";
  allowed: number | "<5";
}

export interface WallsBoundary {
  mode: BoundaryMode;
}

export interface WallsRestrictionRef {
  id: string;
  name: string;
}

export interface WallsDevices {
  count: number;
  online: number;
  runs: number;
}

export interface WallsPool {
  id: string;
  name: string;
  runner_ids: string[];
  site_id?: string;
}

export interface WallsSite {
  id: string;
  name: string;
}

export interface WallsGate {
  id: string;
  kind: "direct" | "upstream";
  ordinal: number;
  source: "site" | "runner";
  runner_id?: string;
  ca_trusted?: boolean;
  addr?: string;
}

export interface RunWalls {
  run: WallsRunItem;
  projection: "security" | "owner";
  layers: RunWallsLayer[];
  paths: RunWallsPath[];
  struck: RunWallsStruck[];
  grants: RunWallsGrant[];
  holds: RunWallsHold[];
  doors: RunWallsDoor[];
  counters: WallsCounters;
  partial?: boolean;
  next_cursor?: string;
  exits?: RunWallsExit[];
  gates?: WallsGate[];
  inner?: RunWallsInner[];
}

/** `layer` stays a string: the server adds layers, and the owner reads a restriction layer as "policy". */
export interface RunWallsLayer {
  layer: string;
  name?: string;
  knobs: string[];
  locked?: string[];
}

export interface RunWallsPath {
  entry: string;
  kind: "host" | "wildcard" | "allow_all";
  /** Security projection only: the entry needed a written reason when the run started. */
  reason_required?: boolean;
  /** Each layer's reason recorded when the run started; empty or absent with reason_required is none recorded. */
  reasons?: RunWallsPathReason[];
}

export interface RunWallsPathReason {
  layer: string;
  unit_id?: string;
  reason: string;
}

export interface RunWallsStruck {
  entry: string;
  field: "allowed_domains" | "denied_domains";
  cause: string;
  removed_by?: RunWallsRemovedBy;
}

export interface RunWallsRemovedBy {
  layer: string;
  name?: string;
  verified: boolean;
}

export interface RunWallsGrant {
  id: string;
  kind: GrantKind;
  inside_sandbox?: boolean;
}

export interface RunWallsHold {
  id: string;
  kind: string;
  requested_at: string;
}

export interface RunWallsDoor {
  kind: "ui_app";
  name?: string;
  port?: number;
  inbound?: boolean;
}

export interface RunWallsExit {
  path: string;
  route?: "upstream" | "direct" | "internal";
  gate?: string;
  inner?: string;
  hairpin: boolean;
  discovered?: "approval" | "wildcard" | "allow_all";
}

export interface RunWallsInner {
  id: string;
  kind: "internal_host" | "redirect" | "control_plane" | "secret_store";
  label: string;
  suffix?: string;
}

/** One beat (one second) for one caller. `stale`: the beat's reads failed, so nothing in it is known. */
export interface WallsFrame {
  t: string;
  window_ms: number;
  stale?: boolean;
  runs: WallsFrameRun[];
  overflow?: WallsFrameOverflow;
  fidelity?: WallsFrameFidelity;
}

export interface WallsFrameRun {
  run_id: string;
  counters: WallsAnyCounters;
  hosts: WallsFrameHost[];
  samples: WallsFrameSample[];
}

export interface WallsFrameHost {
  host: string;
  port?: number;
  count: number;
}

/** `refusal_reason`, `policy_contact` and `matched_rule` are the full view's only. */
export interface WallsFrameSample {
  id: string;
  class: string;
  host?: string;
  port?: number;
  refusal_reason?: string;
  policy_contact?: string;
  matched_rule?: string;
  approval_id?: string;
}

export interface WallsFrameOverflow {
  runs: number;
  counters: WallsAnyCounters;
}

export interface WallsFrameFidelity {
  not_recorded: number;
}

export interface WallsNotice {
  action: string;
  run_id: string;
  approval_id?: string;
}

export interface WallsTopologyQuery {
  window?: string;
  edges?: "summary" | "full";
  limit?: number;
}

/** What the run stream tells its caller. `error(closed)`: closed is true when the server refused the stream and it
 *  will not reopen on its own; false while it waits to reopen. */
export interface WallsStreamHandlers {
  frame(f: WallsFrame): void;
  notice(n: WallsNotice): void;
  gap(): void;
  open(): void;
  error(closed: boolean): void;
}

/** The reason a walls read refused for its rate limit (internal/api reasons_walls.go). */
export const WALLS_RATE_LIMITED = "walls_rate_limited";

// One GET: a refusal keeps its Retry-After, which wallsRateLimited reads.
async function getJSON<T>(path: string): Promise<T> {
  const res = await wfetch(path, { method: "GET" });
  try {
    return await asJson<T>(res);
  } catch (e) {
    if (e instanceof HttpError) e.retryAfter = res.headers.get("Retry-After") ?? undefined;
    throw e;
  }
}

const withQuery = (path: string, q: URLSearchParams): string => {
  const s = q.toString();
  return s ? `${path}?${s}` : path;
};

/** The deadline of one stream request; longer than the server's own hold, so the server ends a quiet stream. The
 *  stream then reopens from the last event id. */
const WALLS_STREAM_MS = 6 * 60_000;
/** The wait before a dropped stream reopens, until the server names one in a `retry` field. */
const WALLS_STREAM_RETRY_MS = 3_000;

// One walls stream on its path, read through wfetch so it carries a stored token as well as the session cookie (an
// EventSource sends only the cookie), and never carries a token in its URL. It behaves as an EventSource did: `open`
// when the answer arrives, `error(false)` while it waits to reopen from the last event id after a drop or the end of the
// stream, `error(true)` when the server refuses it (any non-stream answer, a 401 too), and nothing once closed.
function openStream(path: string, on: WallsStreamHandlers): () => void {
  const ctrl = new AbortController();
  void (async () => {
    let lastId = "";
    let retryMs = WALLS_STREAM_RETRY_MS;
    const parsed = <T>(data: string, handle: (v: T) => void) => {
      let v: T;
      try {
        v = JSON.parse(data) as T;
      } catch {
        return;
      }
      handle(v);
    };
    // A handler that throws is reported and the stream carries on, as an EventSource listener's throw did.
    const safe = (call: () => void) => {
      try {
        call();
      } catch (err) {
        console.error("walls stream handler", err);
      }
    };
    while (!ctrl.signal.aborted) {
      try {
        const headers: Record<string, string> = { Accept: "text/event-stream" };
        if (lastId) headers["Last-Event-ID"] = lastId;
        const res = await wfetch(path, { method: "GET", headers, signal: ctrl.signal }, WALLS_STREAM_MS);
        if (!res.ok || !res.body || !(res.headers.get("Content-Type") ?? "").startsWith("text/event-stream")) {
          await res.body?.cancel();
          if (!ctrl.signal.aborted) safe(() => on.error(true));
          return;
        }
        safe(() => on.open());
        await readEventStream(res.body, (e) => {
          if (ctrl.signal.aborted) return true;
          if (e.id) lastId = e.id;
          if (e.retry !== null) retryMs = e.retry;
          if (e.type === "frame") parsed<WallsFrame>(e.data, (f) => safe(() => on.frame(f)));
          else if (e.type === "notice") parsed<WallsNotice>(e.data, (n) => safe(() => on.notice(n)));
          else if (e.type === "gap") safe(() => on.gap());
          return false;
        });
      } catch (e) {
        if (ctrl.signal.aborted) return;
        if (e instanceof HttpError && e.status === 401) return void safe(() => on.error(true));
      }
      if (ctrl.signal.aborted) return;
      safe(() => on.error(false));
      await new Promise<void>((resolve) => {
        const stop = () => {
          clearTimeout(t);
          resolve();
        };
        const t = setTimeout(() => {
          ctrl.signal.removeEventListener("abort", stop);
          resolve();
        }, retryMs);
        ctrl.signal.addEventListener("abort", stop, { once: true });
      });
    }
  })();
  return () => ctrl.abort();
}

export const wallsView = {
  // GET /api/v1/walls/topology: the first page of one snapshot.
  topology(q: WallsTopologyQuery = {}): Promise<WallsTopology> {
    const p = new URLSearchParams();
    if (q.window) p.set("window", q.window);
    if (q.edges) p.set("edges", q.edges);
    if (q.limit !== undefined) p.set("limit", String(q.limit));
    return getJSON<WallsTopology>(withQuery("/walls/topology", p));
  },

  // GET /api/v1/walls/topology?cursor=…: a continuation page of the same snapshot.
  topologyPage(cursor: string, edges?: "summary" | "full"): Promise<WallsTopologyPage> {
    const p = new URLSearchParams({ cursor });
    if (edges) p.set("edges", edges);
    return getJSON<WallsTopologyPage>(withQuery("/walls/topology", p));
  },

  // GET /api/v1/runs/{id}/walls: one run's walls; cursor pages its struck rows.
  run(id: string, cursor?: string): Promise<RunWalls> {
    const p = new URLSearchParams();
    if (cursor) p.set("cursor", cursor);
    return getJSON<RunWalls>(withQuery(`/runs/${encodeURIComponent(id)}/walls`, p));
  },

  // GET /api/v1/runs/{id}/walls/stream as server-sent events, read through wfetch: it carries the session cookie and a
  // stored token's Authorization header, and its URL never carries a token. After a drop it reopens by itself and
  // resends Last-Event-ID; only the returned function ends it.
  openRunStream(id: string, on: WallsStreamHandlers): () => void {
    return openStream(`/runs/${encodeURIComponent(id)}/walls/stream`, on);
  },

  // GET /api/v1/walls/stream: the organisation's stream, read and closed as a run's stream is.
  openOrgStream(on: WallsStreamHandlers): () => void {
    return openStream("/walls/stream", on);
  },
};

/** The seconds to wait before a walls read is retried, when `e` is its rate-limit refusal; null for anything else.
 *  An absent or unreadable Retry-After waits 60 seconds. */
export function wallsRateLimited(e: unknown): number | null {
  if (!(e instanceof HttpError) || e.reason !== WALLS_RATE_LIMITED) return null;
  const s = Number(e.retryAfter);
  return Number.isFinite(s) && s >= 1 ? s : 60;
}
