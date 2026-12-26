/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's organisation stop against a mocked fetch and a fake live stream: its merged pages, the floors
// and Retry-After it shares with the list, its stream, and the scope a unit admin's model is built under.

import * as React from "react";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "../../../lib/query-client";
import { wallsView, type RunWalls, type WallsCounters, type WallsFrame, type WallsNotice, type WallsRunItem, type WallsStreamHandlers, type WallsTopology, type WallsUnitCounters } from "../../../lib/api/walls-view";
import { WALLS_BASE_MS, WALLS_KEYS, useWallsList, useWallsRun, wallsScope, type WallsRunStore } from "./walls-store";
import { useWallsOrg, useWallsOrgStream } from "./walls-store";
import { applyOrgFrame, buildOrgModel } from "./org-model";
import { aheadByHours } from "../../../lib/test-clock";

const who = vi.hoisted(() => ({ security: true, adminOf: [] as { unit_id: string; unit_name: string }[] }));
vi.mock("../../wardyn/operator-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../wardyn/operator-context")>()),
  useSecurityOperator: () => who.security,
  useUnitAdminOf: () => who.adminOf,
}));

// A stand-in for one live stream: the store opens it through wallsView, and the test drives its handlers.
class FakeSource {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  static all: FakeSource[] = [];
  readyState = FakeSource.CONNECTING;
  closed = false;
  constructor(
    public url: string,
    private on: WallsStreamHandlers,
  ) {
    FakeSource.all.push(this);
  }
  close() {
    this.closed = true;
    this.readyState = FakeSource.CLOSED;
  }
  emit(kind: "frame" | "notice" | "gap", data: unknown) {
    act(() => {
      if (kind === "frame") this.on.frame(data as WallsFrame);
      else if (kind === "notice") this.on.notice(data as WallsNotice);
      else this.on.gap();
    });
  }
  open() {
    act(() => {
      this.readyState = FakeSource.OPEN;
      this.on.open();
    });
  }
  fail(state: number) {
    act(() => {
      this.readyState = state;
      this.on.error(state === FakeSource.CLOSED);
    });
  }
}
const stubStreams = () => {
  vi.spyOn(wallsView, "openRunStream").mockImplementation((id, on) => {
    const f = new FakeSource(`/api/v1/runs/${encodeURIComponent(id)}/walls/stream`, on);
    return () => f.close();
  });
  vi.spyOn(wallsView, "openOrgStream").mockImplementation((on) => {
    const f = new FakeSource("/api/v1/walls/stream", on);
    return () => f.close();
  });
};

const RUN = "r1";
const ROUTE_B = /\/runs\/[^/]+\/walls$/;
const isTopology = (u: string) => /\/walls\/topology(\?|$)/.test(u) && !u.includes("cursor=");
const isPage = (u: string) => /\/walls\/topology\?/.test(u) && u.includes("cursor=");

const fullCounters = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 7,
  refused: 2,
  guest: 0,
  held: 1,
  fault: 0,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 0,
  control: 0,
  config: 0,
  late: 0,
  ...o,
});
const unitCounters = (o: Partial<WallsUnitCounters> = {}): WallsUnitCounters => ({
  allowed: 5,
  refused: 1,
  guest: 0,
  held: 0,
  fault: 0,
  fidelity: 0,
  unclassified: 0,
  ...o,
});
const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: "u1",
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-26),
  ...o,
});
const runBody = (): RunWalls => ({
  run: item({ egress: "allowlist" }),
  projection: "security",
  layers: [],
  paths: [],
  struck: [],
  grants: [],
  holds: [],
  doors: [],
  counters: fullCounters(),
});
const topology = (o: Partial<WallsTopology> = {}): WallsTopology => ({
  as_of: new Date().toISOString(),
  scope: "unit_subtree",
  window_sec: 900,
  units: [{ id: "u1", name: "Payments", depth: 0, egress_mode: "allowlist" }],
  runs: { items: [item({ counters: unitCounters() })] },
  hosts: [],
  edges: { run_host: [{ run_id: RUN, host: "a.example", port: 443, counters: unitCounters() }] },
  ...o,
});
const frame = (o: Partial<WallsFrame["runs"][number]> = {}): WallsFrame => ({
  t: new Date().toISOString(),
  window_ms: 1000,
  runs: [{ run_id: RUN, counters: unitCounters({ allowed: 3 }), hosts: [], samples: [], ...o }],
});

const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json", ...headers } });

let calls: string[] = [];
let respond: (url: string) => Response | Promise<Response>;
const defaultRespond = (url: string): Response => (ROUTE_B.test(url) ? json(runBody()) : json(topology()));
const count = (pred: (u: string) => boolean) => calls.filter(pred).length;
const tick = (ms: number) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
const source = (n = 0) => FakeSource.all[n];

// Each test starts a day after the last, so the store's module-wide call floors and holds are long past.
let clock = Date.now();
beforeEach(() => {
  vi.useFakeTimers();
  clock += 86_400_000;
  vi.setSystemTime(clock);
  queryClient.clear();
  FakeSource.all = [];
  calls = [];
  respond = defaultRespond;
  who.security = true;
  who.adminOf = [];
  stubStreams();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      calls.push(String(url));
      return respond(String(url));
    }),
  );
});
afterEach(() => {
  cleanup();
  queryClient.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const asUnitAdmin = () => {
  who.security = false;
  who.adminOf = [{ unit_id: "u1", unit_name: "Payments" }];
};
/** The topology key asUnitAdmin's reads sit under. */
const UNIT_SCOPE = wallsScope(false, ["u1"]);
// ---- the organisation stop
const ORG_SCOPE = wallsScope(true, []);
const cursorOf = (u: string) => new URL(u, "http://x").searchParams.get("cursor");
const pageOf = (n: number, last: number, o: Partial<WallsTopology> = {}): WallsTopology =>
  topology({ scope: "org", runs: { items: [item({ id: n === 3 ? RUN : `p${n}`, counters: fullCounters() })], ...(n < last ? { next_cursor: `c${n + 1}` } : {}) }, edges: { run_host: [] }, ...o });
const paged = (last: number, o: Partial<WallsTopology> = {}) => (u: string) => json(pageOf(Number(cursorOf(u)?.slice(1) ?? 1), last, o));
const limited = (s: string) => json({ error: "slow down", reason: "walls_rate_limited" }, 429, { "Retry-After": s });
const mountOrg = (r: (u: string) => Response | Promise<Response> = paged(1)) => {
  respond = r;
  return renderHook(() => ((org) => ({ org, st: useWallsOrgStream(org.status.kind === "ready", org.model) }))(useWallsOrg()));
};
const fresh = () => (cleanup(), queryClient.clear(), (calls = []));
const readKey = () => queryClient.getQueryData<WallsTopology>(WALLS_KEYS.summary(ORG_SCOPE));
const samples = (id: string, n: number, cls = "refused") => Array.from({ length: n }, (_, i) => ({ id: `${id}${i}`, class: cls }));
const orgFrame = (run_id: string, s: { id: string; class: string }[] = [], o: Partial<WallsFrame> = {}): WallsFrame => ({ ...frame({ run_id, counters: fullCounters({ allowed: 9 }), samples: s }), ...o });

describe("walls store: the organisation stop", () => {
  it("org store: three pages merge: one first-page call, two with cursor=, all items, no next_cursor", async () => {
    const { result } = mountOrg(paged(3));
    await tick(0);
    expect([count(isTopology), calls.filter(isPage).map((u) => cursorOf(u))]).toEqual([1, ["c2", "c3"]]);
    expect([readKey()?.runs.items.map((r) => r.id), readKey()?.runs.next_cursor, result.current.org.status]).toEqual([["p1", "p2", RUN], undefined, { kind: "ready" }]);
  });
  it("org store: the security list and the org stop make one first-page request between them", async () => {
    respond = paged(1);
    renderHook(() => [useWallsList(), useWallsOrg()]);
    await tick(5_000);
    expect([count(isTopology), count(isPage)]).toEqual([1, 0]);
  });
  it("org store: a unit admin's org model leaves out a run whose unit chain reaches none of their units: no room, no count", async () => {
    const units = [{ id: "u1", name: "Payments", depth: 0, egress_mode: "allowlist" as const }, { id: "u2", name: "Other", depth: 0, egress_mode: "allowlist" as const }];
    const inside = item({ id: "in1", unit_id: "u1", counters: unitCounters() });
    const outside = item({ id: "out1", unit_id: "u2", counters: unitCounters({ allowed: 90, refused: 40 }) });
    const topo = topology({ units, runs: { items: [inside, outside] }, edges: { run_host: [] } });
    asUnitAdmin();
    const { result } = mountOrg(() => json(topo));
    await tick(0);
    const both = result.current.org.model!;
    const only = buildOrgModel(topo, [inside], "unit", "machine");
    expect(Object.keys(both.runIndex)).toEqual(["in1"]);
    expect(both.buildings.flatMap((b) => b.floors.flatMap((f) => [...f.rooms.map((r) => r.runId), ...(f.folded ? ["folded"] : [])]))).toEqual(["in1"]);
    expect(both.counters).toEqual(only.counters);
  });
  it("org store: a unit run whose item is on page 3 opens with no request after the merge", async () => {
    asUnitAdmin();
    respond = paged(3);
    const seen: { run?: WallsRunStore } = {};
    const [Org, Run] = [() => (useWallsOrg(), null), () => ((seen.run = useWallsRun(RUN)), null)];
    const view = render(React.createElement(Org));
    await tick(0);
    expect(calls).toHaveLength(3);
    view.rerender(React.createElement(Run));
    await tick(5_000);
    expect([seen.run?.status, seen.run?.scene?.run.id, calls.length]).toEqual([{ kind: "ready" }, RUN, 3]);
  });
  it("org store: the stream opens at /walls/stream only while enabled; it closes on disable and unmount; a 30 s refetch does not reopen it", async () => {
    respond = paged(1);
    const { result, rerender, unmount } = renderHook(({ on }) => useWallsOrgStream(on, useWallsOrg().model), { initialProps: { on: false } });
    await tick(0);
    expect([FakeSource.all.length, result.current.live]).toEqual([0, null]);
    rerender({ on: true });
    expect(FakeSource.all.map((f) => f.url.endsWith("/walls/stream"))).toEqual([true]);
    await tick(WALLS_BASE_MS + 1_000);
    expect([count(isTopology), FakeSource.all.length]).toEqual([2, 1]);
    rerender({ on: false });
    expect([source().closed, result.current.live]).toEqual([true, null]);
    rerender({ on: true });
    unmount();
    expect([FakeSource.all.length, source(1).closed]).toEqual([2, true]);
  });
  it("org store: an error at CONNECTING neither closes nor sets unavailable; at CLOSED it sets unavailable, refetches once, reopens after 30 s then 60 s", async () => {
    const { result } = mountOrg(); await tick(0); source().open();
    source().fail(FakeSource.CONNECTING);
    expect([source().closed, result.current.st.live]).toEqual([false, "reconnecting"]);
    source().fail(FakeSource.CLOSED);
    expect(result.current.st.live).toBe("unavailable");
    await tick(21_000);
    expect([count(isTopology), FakeSource.all.length]).toEqual([2, 1]);
    await tick(10_000);
    expect(FakeSource.all).toHaveLength(2);
    source(1).fail(FakeSource.CLOSED);
    await tick(59_000);
    expect(FakeSource.all).toHaveLength(2);
    await tick(2_000);
    expect(FakeSource.all).toHaveLength(3);
  });
  it("org store: after a 403 on the CLOSED refetch there is no stream open and no topology call for 10 minutes", async () => {
    const { result } = mountOrg(); await tick(0); source().open();
    respond = () => json({ error: "no", reason: "forbidden" }, 403);
    source().fail(FakeSource.CLOSED);
    await tick(25_000);
    const [n, opened] = [count(isTopology), FakeSource.all.length];
    expect(result.current.org.status.kind).toBe("error");
    await tick(600_000);
    expect([count(isTopology), count(isPage), FakeSource.all.length, FakeSource.all.filter((f) => !f.closed)]).toEqual([n, 0, opened, []]);
  });
  it("org store: a frame changes liveRef, not the model's counters; a stale frame nulls every value and baseCurrent until the next base read", async () => {
    const { result } = mountOrg(); await tick(0); source().open();
    const model = result.current.org.model!;
    const before = JSON.stringify(model);
    source().emit("frame", orgFrame("p1"));
    expect(Object.values(result.current.st.liveRef.current)).toContain(9);
    expect([result.current.st.live, result.current.org.model, JSON.stringify(model)]).toEqual(["open", model, before]);
    source().emit("frame", orgFrame("p1", [], { stale: true, runs: [] }));
    const nulls = model.buildings.map((b) => result.current.st.liveRef.current[b.key]);
    expect([nulls.length > 0, nulls.every((v) => v === null), result.current.st.baseCurrent]).toEqual([true, true, false]);
    await tick(WALLS_BASE_MS + 1_000);
    expect(result.current.st.baseCurrent).toBe(true);
  });
  it("org store: the cap holds across frames: 64 refused, then 10, then 10 leave 64 danger marks, the newest, and a held mark stays", async () => {
    const { result } = mountOrg(() => json(pageOf(1, 1, { runs: { items: ["pA", "pB", "pC"].map((id) => item({ id, counters: fullCounters() })) } })));
    await tick(0);
    source().open();
    const frames = [orgFrame("pA", samples("h", 1, "held")), orgFrame("pA", samples("a", 64)), orgFrame("pB", samples("b", 10)), orgFrame("pC", samples("c", 10))];
    frames.forEach((f) => source().emit("frame", f));
    const model = result.current.org.model!;
    const made = frames.flatMap((f) => applyOrgFrame(model, f, 0).marks);
    const of = (tone: string) => (m: { tone: string }) => m.tone === tone;
    const got = result.current.st.marksRef.current;
    const ids = (ms: typeof got) => ms.map((m) => [m.nodeId, m.label]);
    expect(ids(got.filter(of("danger")))).toEqual(ids(made.filter(of("danger")).slice(-64)));
    const at = (id: string) => got.filter((m) => m.tone === "danger" && m.nodeId === model.runIndex[id].nodeId).length;
    expect([at("pA"), at("pB"), at("pC"), got.filter(of("warning")).length]).toEqual([44, 10, 10, 1]);
  });
  it("org store: a unit admin's org stop never calls GET /runs/{id}/walls", async () => {
    asUnitAdmin();
    const { result } = mountOrg(defaultRespond);
    await tick(0);
    source().open();
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    await tick(70_000);
    expect([result.current.org.model?.projection, count(isTopology) > 1, calls.filter((u) => /\/runs\/[^/]+\/walls$/.test(u))]).toEqual(["unit", true, []]);
  });
  it("org store: one notice every 3 s for 60 s makes one first-page call beyond the interval's", async () => {
    mountOrg();
    await tick(0);
    source().open();
    const at: Record<number, number> = {};
    for (let t = 3; t <= 63; t += 3) {
      await tick(3_000);
      if ([24, 39, 45, 57, 63].includes(t)) at[t] = count(isTopology);
      source().emit("notice", { action: "approval.decided", run_id: RUN });
    }
    expect(at).toEqual({ 24: 2, 39: 2, 45: 2, 57: 3, 63: 3 });
  });
  it("org store: a 429 holds every topology call and continuation for its Retry-After, whichever read it came on", async () => {
    mountOrg((u) => (isPage(u) ? limited("40") : paged(2)(u)));
    await tick(38_000);
    expect([count(isTopology), count(isPage)]).toEqual([1, 1]);
    respond = paged(2);
    await tick(3_000);
    expect([count(isTopology), count(isPage)]).toEqual([2, 2]);
    // A cached page with a cursor is searched by a second reader; a 429 on page 1 holds that continuation too.
    fresh();
    asUnitAdmin();
    queryClient.setQueryData(WALLS_KEYS.full(UNIT_SCOPE), topology({ runs: { items: [item({ id: "r0" })], next_cursor: "c2" } }));
    respond = (u) => (isTopology(u) ? limited("40") : json({ ...topology(), edges: { run_host: [] } }));
    const [Org, Both] = [() => (useWallsOrg(), null), () => (useWallsOrg(), useWallsRun(RUN), null)];
    const view = render(React.createElement(Org));
    await tick(31_000);
    expect(count(isTopology)).toBe(1);
    view.rerender(React.createElement(Both));
    await tick(30_000);
    expect([count(isTopology), count(isPage)]).toEqual([1, 0]);
    respond = (u) => (isPage(u) ? json({ ...topology(), edges: { run_host: [] } }) : json(topology()));
    await tick(11_000);
    expect([count(isTopology), count(isPage) > 0]).toEqual([2, true]);
  });
  it("org store: onBeatRef is called once for a frame that adds a mark, not for one that adds none, and a null ref throws nothing", async () => {
    const { result } = mountOrg(); await tick(0); source().open();
    const spy = vi.fn();
    result.current.st.onBeatRef.current = spy;
    source().emit("frame", orgFrame("p1", samples("a", 3)));
    source().emit("frame", orgFrame("p1"));
    expect(spy).toHaveBeenCalledTimes(1);
    result.current.st.onBeatRef.current = null;
    expect(() => source().emit("frame", orgFrame("p1", samples("b", 2)))).not.toThrow();
  });
  it("org store: a stream opened under scope A+B is closed when the scope becomes B alone, and a new one opens", () => {
    Object.assign(who, { security: false, adminOf: [{ unit_id: "u1", unit_name: "Payments" }, { unit_id: "u2", unit_name: "Bravo" }] });
    const { rerender } = renderHook(() => useWallsOrgStream(true, null));
    expect(FakeSource.all).toHaveLength(1);
    who.adminOf = [{ unit_id: "u2", unit_name: "Bravo" }];
    rerender();
    expect([FakeSource.all.length, source(0).closed, source(1).closed]).toEqual([2, true, false]);
  });
  it("org store: a page 2 that is partial makes the result partial; five pages with a cursor left are partial, with no sixth call", async () => {
    mountOrg((u) => json(pageOf(Number(cursorOf(u)?.slice(1) ?? 1), 2, cursorOf(u) === "c2" ? { partial: true } : {})));
    await tick(0);
    expect([readKey()?.partial, readKey()?.runs.next_cursor]).toEqual([true, undefined]);
    fresh();
    mountOrg(paged(99));
    await tick(25_000);
    expect([readKey()?.partial, readKey()?.runs.items.length, count(isPage)]).toEqual([true, 5, 4]);
  });
  it("org store: a 409 snapshot_gone on a continuation shows no merged page, and page 1 is read again at the floor, not at 30 s", async () => {
    let expired = true;
    const { result } = mountOrg((u) => (isPage(u) && expired ? json({ error: "gone", reason: "walls_snapshot_gone" }, 409) : paged(2)(u)));
    await tick(0);
    expect([result.current.org.status.kind, result.current.org.model, readKey()]).toEqual(["loading", null, undefined]);
    expired = false;
    await tick(19_000);
    expect(count(isTopology)).toBe(1);
    await tick(2_000);
    expect([count(isTopology), result.current.org.status]).toEqual([2, { kind: "ready" }]);
  });
  it("org store: a page another replica refused is asked again, and page 1 is not", async () => {
    let asks = 0;
    mountOrg((u) => (isPage(u) && ++asks % 2 === 1 ? json({ error: "gone", reason: "walls_snapshot_gone" }, 409) : paged(3)(u)));
    await tick(0);
    expect([count(isTopology), count(isPage), readKey()?.runs.items.length]).toEqual([1, 4, 3]);
  });
  it("walls store: a unit run whose topology read finds its snapshot gone reads page 1 again at the floor, not at 30 s", async () => {
    asUnitAdmin();
    let expired = true;
    respond = (u) => (isPage(u) ? (expired ? json({ error: "gone", reason: "walls_snapshot_gone" }, 409) : json({ ...topology(), edges: { run_host: [] } })) : json(topology({ runs: { items: [item({ id: "r0" })], next_cursor: "c2" } })));
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    expired = false;
    await tick(19_000);
    expect(count(isTopology)).toBe(1);
    await tick(2_000);
    expect([count(isTopology), result.current.status]).toEqual([2, { kind: "ready" }]);
  });
});

describe("walls store: a failed refresh after a read", () => {
  const failures: [string, () => Response | Promise<Response>][] = [
    ["a 500", () => json({ error: "broke", reason: "internal" }, 500)],
    ["a 429", () => limited("5")],
    ["a network rejection", () => Promise.reject(new TypeError("Failed to fetch"))],
  ];
  const both = () => renderHook(() => ({ list: useWallsList(), org: useWallsOrg() }));
  const allowedOf = (t: WallsTopology | null | undefined) => t?.runs.items[0]?.counters;
  it.each(failures)("walls store: %s keeps the last numbers and marks them stale; the next good read clears it", async (_name, fail) => {
    const { result } = both();
    await tick(0);
    expect([result.current.list.stale, result.current.org.stale, result.current.list.status]).toEqual([false, false, { kind: "ready" }]);
    const before = allowedOf(result.current.list.topology);
    respond = fail;
    await tick(WALLS_BASE_MS + 1_000);
    expect(count(isTopology)).toBeGreaterThan(1);
    expect([result.current.list.stale, result.current.org.stale, result.current.list.status, result.current.org.status]).toEqual([true, true, { kind: "ready" }, { kind: "ready" }]);
    expect([allowedOf(result.current.list.topology), result.current.org.model === null]).toEqual([before, false]);
    respond = defaultRespond;
    await tick(WALLS_BASE_MS + 1_000);
    expect([result.current.list.stale, result.current.org.stale, result.current.org.error]).toEqual([false, false, null]);
  });
  it("walls store: a first read that fails is an error with nothing to keep, so it is not stale", async () => {
    respond = () => json({ error: "broke", reason: "internal" }, 500);
    const { result } = both();
    await tick(0);
    expect([result.current.list.status.kind, result.current.list.topology, result.current.list.stale]).toEqual(["error", null, false]);
  });
  it("walls store: a refused read still hides the rows and is not stale", async () => {
    const { result } = both();
    await tick(0);
    respond = () => json({ error: "no", reason: "forbidden" }, 403);
    await tick(WALLS_BASE_MS + 1_000);
    expect([result.current.list.status.kind, result.current.list.topology, result.current.org.model, result.current.list.stale, result.current.org.stale]).toEqual(["error", null, null, false, false]);
  });
  it("walls store: an expired snapshot marks the numbers stale until a read succeeds", async () => {
    const { result } = both();
    await tick(0);
    respond = (u) => (isPage(u) ? json({ error: "gone", reason: "walls_snapshot_gone" }, 409) : paged(2)(u));
    await tick(WALLS_BASE_MS + 1_000);
    expect([result.current.list.stale, result.current.org.stale, result.current.list.status]).toEqual([true, true, { kind: "ready" }]);
    respond = paged(2);
    await tick(WALLS_BASE_MS + 1_000);
    expect([result.current.list.stale, result.current.org.stale]).toEqual([false, false]);
  });
});
