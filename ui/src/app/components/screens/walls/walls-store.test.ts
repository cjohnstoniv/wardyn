/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's store against a mocked fetch and a fake EventSource: which routes each projection calls, the
// floors and Retry-After between calls, the stream's reconnect and reopen, the stop after a refused read, the
// impact queue's cap and the viewer's starting picks.

import * as React from "react";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "../../../lib/query-client";
import type { RunWalls, WallsCounters, WallsFrame, WallsRunItem, WallsTopology, WallsUnitCounters } from "../../../lib/api/walls-view";
import { MemoryRouter, Route, Routes, useNavigate } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { WALLS_BASE_MS, WALLS_KEYS, useWallsList, useWallsPrefs, useWallsRun, wallsScope, type WallsListStore, type WallsRunStore } from "./walls-store";
import { WallsScreen } from "./walls-screen";
import { aheadByHours } from "../../../lib/test-clock";
import { useWallsOrg, useWallsOrgStream } from "./walls-store";
import { applyOrgFrame, buildOrgModel } from "./org-model";

const who = vi.hoisted(() => ({ security: true, adminOf: [] as { unit_id: string; unit_name: string }[] }));
vi.mock("../../wardyn/operator-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../wardyn/operator-context")>()),
  useSecurityOperator: () => who.security,
  useUnitAdminOf: () => who.adminOf,
}));

class FakeSource {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  static all: FakeSource[] = [];
  readyState = FakeSource.CONNECTING;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  private handlers = new Map<string, ((m: { data: string }) => void)[]>();
  constructor(public url: string) {
    FakeSource.all.push(this);
  }
  addEventListener(kind: string, fn: (m: { data: string }) => void) {
    this.handlers.set(kind, [...(this.handlers.get(kind) ?? []), fn]);
  }
  close() {
    this.closed = true;
    this.readyState = FakeSource.CLOSED;
  }
  emit(kind: string, data: unknown) {
    act(() => {
      for (const fn of this.handlers.get(kind) ?? []) fn({ data: JSON.stringify(data) });
    });
  }
  open() {
    act(() => {
      this.readyState = FakeSource.OPEN;
      this.onopen?.();
    });
  }
  fail(state: number) {
    act(() => {
      this.readyState = state;
      this.onerror?.();
    });
  }
}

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
  vi.stubGlobal("EventSource", FakeSource);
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
});

const asUnitAdmin = () => {
  who.security = false;
  who.adminOf = [{ unit_id: "u1", unit_name: "Payments" }];
};
/** The topology key asUnitAdmin's reads sit under. */
const UNIT_SCOPE = wallsScope(false, ["u1"]);
// The org stop is the default at /admin/walls; the list it replaced is one click on List view away.
const showList = () => act(() => [...document.querySelectorAll("button")].find((b) => b.textContent === C.LIST_VIEW)?.click());

describe("walls store: what each projection calls", () => {
  it("a unit admin never calls GET /runs/{id}/walls, after notice, gap and reopen too", async () => {
    asUnitAdmin();
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    expect(result.current.status).toEqual({ kind: "ready" });
    expect(result.current.projection).toBe("unit");
    source().open();
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    await tick(25_000);
    source().emit("gap", {});
    await tick(25_000);
    source().fail(FakeSource.CLOSED);
    await tick(31_000);
    expect(FakeSource.all).toHaveLength(2);
    source(1).open();
    await tick(25_000);
    expect(count(isTopology)).toBeGreaterThanOrEqual(4);
    expect(calls.filter((u) => ROUTE_B.test(u))).toEqual([]);
  });

  it("the unit list and the unit run make one topology request between them", async () => {
    asUnitAdmin();
    const seen: { list?: WallsListStore; run?: WallsRunStore } = {};
    const ListProbe = () => {
      seen.list = useWallsList();
      return null;
    };
    const RunProbe = ({ id }: { id: string }) => {
      seen.run = useWallsRun(id);
      return null;
    };
    const Probe = ({ id }: { id?: string }) => (id ? React.createElement(RunProbe, { id }) : React.createElement(ListProbe));
    const view = render(React.createElement(Probe));
    await tick(0);
    expect(seen.list?.status).toEqual({ kind: "ready" });
    view.rerender(React.createElement(Probe, { id: RUN }));
    await tick(5_000);
    expect(seen.run?.status).toEqual({ kind: "ready" });
    expect(seen.run?.scene?.paths.map((p) => p.id)).toEqual(["path:a.example:443"]);
    expect(calls).toHaveLength(1);
    expect(count(isTopology)).toBe(1);
  });

  it("a unit admin's run on a later page is found with continuation pages only", async () => {
    asUnitAdmin();
    respond = (url) =>
      isPage(url)
        ? json({ as_of: "x", scope: "unit_subtree", window_sec: 900, runs: { items: [item()] }, edges: { run_host: [] } })
        : json(topology({ runs: { items: [item({ id: "r0" })], next_cursor: "c2" } }));
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    expect(result.current.status).toEqual({ kind: "ready" });
    expect(result.current.scene?.run.id).toBe(RUN);
    expect([count(isTopology), count(isPage), calls.filter((u) => ROUTE_B.test(u)).length]).toEqual([1, 1, 0]);
  });
});

describe("walls store: refetches and floors", () => {
  it("notice, gap and open after an error refetch route B, one at a time and 2 s apart", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    expect(count((u) => ROUTE_B.test(u))).toBe(1);
    source().open();
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    await tick(1_900);
    expect(count((u) => ROUTE_B.test(u))).toBe(1);
    await tick(200);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    source().emit("gap", {});
    await tick(1_800);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    await tick(300);
    expect(count((u) => ROUTE_B.test(u))).toBe(3);
    source().fail(FakeSource.CONNECTING);
    expect(result.current.live).toBe("reconnecting");
    source().open();
    expect(result.current.live).toBe("open");
    await tick(2_100);
    expect(count((u) => ROUTE_B.test(u))).toBe(4);
  });

  it("a unit admin's notice refetches the topology no sooner than 20 s after the last", async () => {
    asUnitAdmin();
    renderHook(() => useWallsRun(RUN));
    await tick(0);
    source().open();
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    await tick(19_000);
    expect(count(isTopology)).toBe(1);
    await tick(1_100);
    expect(count(isTopology)).toBe(2);
  });

  it("a 429 with Retry-After 10 holds the next call for 10 s", async () => {
    renderHook(() => useWallsRun(RUN));
    await tick(0);
    respond = (url) => (ROUTE_B.test(url) ? json({ error: "Too many requests", reason: "walls_rate_limited" }, 429, { "Retry-After": "10" }) : defaultRespond(url));
    source().emit("notice", { action: "approval.decided", run_id: RUN });
    await tick(2_100);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    respond = defaultRespond;
    source().emit("gap", {});
    await tick(9_700);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    await tick(300);
    expect(count((u) => ROUTE_B.test(u))).toBe(3);
  });
});

describe("walls store: the run stream", () => {
  it("an error while CONNECTING neither closes the stream nor marks it unavailable", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    source().fail(FakeSource.CONNECTING);
    expect(source().closed).toBe(false);
    expect(result.current.live).toBe("reconnecting");
    await tick(60_000);
    expect(FakeSource.all).toHaveLength(1);
  });

  it("an error at CLOSED marks it unavailable, refetches once and reopens after 30 s", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(3_000);
    source().fail(FakeSource.CLOSED);
    expect(result.current.live).toBe("unavailable");
    await tick(10);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    await tick(26_000);
    expect(count((u) => ROUTE_B.test(u))).toBe(2);
    expect(FakeSource.all).toHaveLength(1);
    await tick(4_100);
    expect(FakeSource.all).toHaveLength(2);
    expect(source(1).closed).toBe(false);
  });

  it("a frame never changes the base counters", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    const before = result.current.scene!.counters;
    source().open();
    source().emit("frame", frame({ counters: fullCounters({ allowed: 99, refused: 40 }) }));
    expect(result.current.scene!.live?.allowedPerSec).toBe(99);
    expect(result.current.scene!.counters).toEqual(before);
  });

  it("a unit admin's frame-added host and live survive the 30 s rebuild", async () => {
    asUnitAdmin();
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    source().open();
    source().emit("frame", frame({ hosts: [{ host: "x.example", port: 443, count: 2 }] }));
    const ids = () => result.current.scene!.paths.map((p) => p.id);
    expect(ids()).toContain("path:x.example:443");
    const liveBefore = result.current.scene!.live;
    respond = () => json(topology({ runs: { items: [item({ counters: unitCounters({ allowed: 6 }) })] } }));
    await tick(30_100);
    expect(count(isTopology)).toBe(2);
    expect(result.current.scene!.counters.find((c) => c.key === "allowed")?.value).toBe(6);
    expect(ids()).toEqual(["path:a.example:443", "path:x.example:443"]);
    expect(result.current.scene!.live).toEqual(liveBefore);
    expect(result.current.live).toBe("open");
  });
});

/** Every render of a run hook, each with the run count of the shared topology snapshot it rendered from, so a test
 *  can find the first render that held a snapshot without the run. */
function withSnapshot() {
  const all: (WallsRunStore & { items: number | undefined })[] = [];
  return {
    all,
    useProbe: () => {
      const r = useWallsRun(RUN);
      all.push({ ...r, items: queryClient.getQueryData<WallsTopology>(WALLS_KEYS.full(UNIT_SCOPE))?.runs.items.length });
      return r;
    },
    firstEmpty: () => {
      const i = all.findIndex((r) => r.items === 0);
      expect(i, "no render held the empty snapshot").toBeGreaterThanOrEqual(0);
      return all[i];
    },
  };
}

describe("walls store: the stop after a refused read", () => {
  it("a 404 on the CLOSED-branch refetch stops every call and stream open for 10 minutes", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(3_000);
    respond = () => json({ error: "Not found", reason: "not_found" }, 404);
    source().fail(FakeSource.CLOSED);
    await tick(100);
    expect(result.current.status).toEqual({ kind: "notFound" });
    const [n, opens] = [calls.length, FakeSource.all.length];
    await tick(600_000);
    expect([calls.length, FakeSource.all.length]).toEqual([n, opens]);
  });

  it("a unit admin's run gone from the topology stops every call and stream open for 10 minutes", async () => {
    asUnitAdmin();
    const seen = withSnapshot();
    const { result } = renderHook(seen.useProbe);
    await tick(25_000);
    expect(result.current.status).toEqual({ kind: "ready" });
    respond = () => json(topology({ runs: { items: [] } }));
    source().fail(FakeSource.CLOSED);
    await tick(100);
    // The render that first holds the snapshot without the run is already not found, with no scene.
    const first = seen.firstEmpty();
    expect([first.status, first.scene]).toEqual([{ kind: "notFound" }, null]);
    expect(result.current.status).toEqual({ kind: "notFound" });
    const [n, opens] = [calls.length, FakeSource.all.length];
    await tick(600_000);
    expect([calls.length, FakeSource.all.length]).toEqual([n, opens]);
    expect(calls.filter((u) => ROUTE_B.test(u))).toEqual([]);
  });
});

describe("walls store: each run view has its own read", () => {
  it("after a run that is not found, an in-app move to a run the viewer can see reads it and draws it", async () => {
    const GONE = "r-gone";
    respond = (url) => (url.includes(`/runs/${GONE}/`) ? json({ error: "Not found", reason: "not_found" }, 404) : defaultRespond(url));
    const nav: { go?: (to: string) => void } = {};
    const Nav = () => {
      const go = useNavigate();
      nav.go = go;
      return null;
    };
    render(
      React.createElement(
        MemoryRouter,
        { initialEntries: [`/admin/walls/runs/${GONE}`] },
        React.createElement(Nav),
        React.createElement(Routes, null, React.createElement(Route, { path: "/admin/walls/runs/:id", element: React.createElement(WallsScreen) })),
      ),
    );
    await tick(0);
    expect(document.body.textContent).toContain(C.NOT_FOUND);
    expect(document.querySelector('[data-testid="walls-slot"]')).toBeNull();

    act(() => nav.go!(`/admin/walls/runs/${RUN}`));
    await tick(5_000);
    expect(calls.filter((u) => u.includes(`/runs/${RUN}/walls`)).length).toBeGreaterThan(0);
    expect(document.body.textContent).not.toContain(C.NOT_FOUND);
    expect(document.querySelector('[data-testid="walls-slot"]')).not.toBeNull();
  });
});

describe("walls store: a list refused after it was read", () => {
  it("a 403 after a good read hides every run row from the first refused render and drops the snapshot", async () => {
    asUnitAdmin();
    const seen: { kind: string; rows: number }[] = [];
    let refusedFrom = -1;
    const Probe = () => {
      const s = useWallsList();
      seen.push({ kind: s.status.kind, rows: s.topology?.runs.items.length ?? 0 });
      return null;
    };
    render(
      React.createElement(
        MemoryRouter,
        { initialEntries: ["/admin/walls"] },
        React.createElement(Probe),
        React.createElement(Routes, null, React.createElement(Route, { path: "/admin/walls", element: React.createElement(WallsScreen) })),
      ),
    );
    await tick(0);
    showList();
    expect(seen.at(-1)).toEqual({ kind: "ready", rows: 1 });
    expect(document.querySelectorAll('[data-row="run"]')).toHaveLength(1);
    respond = () => {
      refusedFrom = seen.length;
      return json({ error: "Forbidden", reason: "forbidden" }, 403);
    };
    await tick(WALLS_BASE_MS + 1_000);
    expect(refusedFrom).toBeGreaterThanOrEqual(0);
    const after = seen.slice(refusedFrom);
    expect(after.length).toBeGreaterThan(0);
    expect(after.filter((s) => s.kind === "ready" || s.rows > 0)).toEqual([]);
    expect(seen.at(-1)).toEqual({ kind: "error", rows: 0 });
    expect(document.querySelectorAll('[data-row="run"]')).toHaveLength(0);
    expect(document.body.textContent).toContain(C.READ_FAILED);
    expect(queryClient.getQueryData(WALLS_KEYS.full(UNIT_SCOPE))).toBeUndefined();
    const n = calls.length;
    await tick(600_000);
    expect(calls).toHaveLength(n);
  });
});

describe("walls store: a run view's scene belongs to its viewer", () => {
  // A security scene is ready; then the same viewer becomes a unit admin on the same route.
  async function securityThenUnit(unitRead: () => Response | Promise<Response>) {
    const seen: WallsRunStore[] = [];
    const view = renderHook(() => {
      const r = useWallsRun(RUN);
      seen.push(r);
      return r;
    });
    await tick(3_000);
    expect(view.result.current.status).toEqual({ kind: "ready" });
    expect(view.result.current.scene?.projection).toBe("security");
    respond = (url) => (isTopology(url) ? unitRead() : defaultRespond(url));
    asUnitAdmin();
    const from = seen.length;
    view.rerender();
    return { seen, from, view };
  }
  const noSecurityScene = (r: WallsRunStore) => r.status.kind !== "ready" && r.scene === null;

  it("a delayed unit read after a security scene: the first render is not ready and shows no security node", async () => {
    const { seen, from } = await securityThenUnit(() => new Promise<Response>(() => {}));
    expect(seen.length).toBeGreaterThan(from);
    expect(noSecurityScene(seen[from]), JSON.stringify(seen[from].status)).toBe(true);
    await tick(30_000);
    expect(seen.slice(from).filter((r) => !noSecurityScene(r))).toEqual([]);
    expect(seen.at(-1)!.sceneKey).toMatch(/^unit:/);
  });

  it("a failed unit read after a security scene: the first render is not ready and shows no security node", async () => {
    const { seen, from } = await securityThenUnit(() => json({ error: "boom", reason: "internal" }, 500));
    expect(noSecurityScene(seen[from]), JSON.stringify(seen[from].status)).toBe(true);
    await tick(30_000);
    expect(seen.slice(from).filter((r) => !noSecurityScene(r))).toEqual([]);
  });

  it("an empty successful snapshot: the run is absent and not ready on its first render", async () => {
    asUnitAdmin();
    respond = () => json(topology({ runs: { items: [] } }));
    const seen = withSnapshot();
    renderHook(seen.useProbe);
    await tick(100);
    expect(count(isTopology)).toBe(1);
    // The render that first holds the snapshot is already not found, and no render is ever ready.
    const first = seen.firstEmpty();
    expect([first.status, first.scene]).toEqual([{ kind: "notFound" }, null]);
    expect(seen.all.filter((r) => r.status.kind === "ready")).toEqual([]);
  });
});

describe("walls store: a unit admin who loses one of two units on the same route", () => {
  const RUN_A = "a1a1a1a1-0000-0000-0000-00000000000a";
  const RUN_B = "b2b2b2b2-0000-0000-0000-00000000000b";
  // A response read while the viewer administered units A and B: one run and one host in each.
  const both = (): WallsTopology =>
    topology({
      units: [
        { id: "ua", name: "Alpha", depth: 0, egress_mode: "allowlist" },
        { id: "ub", name: "Bravo", depth: 0, egress_mode: "allowlist" },
      ],
      runs: { items: [item({ id: RUN_A, unit_id: "ua", counters: unitCounters() }), item({ id: RUN_B, unit_id: "ub", counters: unitCounters() })] },
      edges: {
        run_host: [
          { run_id: RUN_A, host: "a-host.example", port: 443, counters: unitCounters() },
          { run_id: RUN_B, host: "b-host.example", port: 443, counters: unitCounters() },
        ],
      },
    });
  // Unit A's run id, unit name and host.
  const OF_A = /a1a1a1a1|Alpha|a-host\.example/;
  const reads = {
    stalled: () => new Promise<Response>(() => {}),
    refused: () => json({ error: "Forbidden", reason: "forbidden" }, 403),
  };

  it("the scope key changes with the tier or the set of units, never with their order", () => {
    const ab = wallsScope(false, ["ua", "ub"]);
    expect([wallsScope(false, ["ub", "ua"]), wallsScope(false, ["ua", "ub", "ua"])]).toEqual([ab, ab]);
    const others = [wallsScope(false, ["ub"]), wallsScope(false, ["ua", "ub", "uc"]), wallsScope(false, ["uc"]), wallsScope(false, []), wallsScope(true, ["ua", "ub"])];
    expect(new Set([ab, ...others]).size).toBe(6);
  });

  it.each([
    ["the list", "/admin/walls", "stalled"],
    ["the list", "/admin/walls", "refused"],
    // The security tier's list reads the summary key; this person's summary came back for their units.
    ["the security list", "/admin/walls", "stalled"],
    ["the security list", "/admin/walls", "refused"],
    ["the run view", `/admin/walls/runs/${RUN_A}`, "stalled"],
    ["the run view", `/admin/walls/runs/${RUN_A}`, "refused"],
  ] as const)("%s at %s, with the replacement read %s, never shows unit A", async (view, path, read) => {
    who.security = view === "the security list";
    who.adminOf = [
      { unit_id: "ua", unit_name: "Alpha" },
      { unit_id: "ub", unit_name: "Bravo" },
    ];
    respond = () => json(both());
    const seen: { kind: string; text: string }[] = [];
    const ListProbe = () => {
      const s = useWallsList();
      seen.push({ kind: s.status.kind, text: JSON.stringify(s.topology) });
      return null;
    };
    const RunProbe = () => {
      const s = useWallsRun(RUN_A);
      seen.push({ kind: s.status.kind, text: JSON.stringify(s.scene) });
      return null;
    };
    const tree = () =>
      React.createElement(
        MemoryRouter,
        { initialEntries: [path] },
        React.createElement(view === "the run view" ? RunProbe : ListProbe),
        React.createElement(
          Routes,
          null,
          React.createElement(Route, { path: "/admin/walls", element: React.createElement(WallsScreen) }),
          React.createElement(Route, { path: "/admin/walls/runs/:id", element: React.createElement(WallsScreen) }),
        ),
      );
    const screen = render(tree());
    await tick(0);
    if (view !== "the run view") showList();
    // The A+B response is in the cache and on the screen.
    expect(seen.at(-1)!.kind).toBe("ready");
    expect(document.body.textContent).toMatch(OF_A);
    const opened = FakeSource.all.length;

    respond = (url) => (isTopology(url) ? reads[read]() : defaultRespond(url));
    who.adminOf = [{ unit_id: "ub", unit_name: "Bravo" }];
    const from = seen.length;
    screen.rerender(tree());
    expect(seen.length).toBeGreaterThan(from);
    expect(seen[from].kind).not.toBe("ready");
    expect(seen[from].text).not.toMatch(OF_A);
    expect(document.body.textContent).not.toMatch(OF_A);
    await tick(WALLS_BASE_MS * 2);
    expect(count(isTopology)).toBeGreaterThanOrEqual(2);
    expect(seen.slice(from).filter((s) => s.kind === "ready" || OF_A.test(s.text))).toEqual([]);
    expect(document.body.textContent).not.toMatch(OF_A);
    expect(seen.at(-1)!.kind).toBe(read === "stalled" ? "loading" : view === "the run view" ? "notFound" : "error");
    // The streams opened for the A+B scope are closed.
    expect(FakeSource.all.slice(0, opened).filter((s) => !s.closed)).toEqual([]);
  });
});

describe("walls store: a unit run on a continuation page when the viewer loses a unit", () => {
  const RUN_A = "a1a1a1a1-0000-0000-0000-00000000000a";
  const RUN_B = "b2b2b2b2-0000-0000-0000-00000000000b";
  const AS_OF = aheadByHours(-1);
  const OF_A = /a1a1a1a1|Alpha|a-host\.example/;
  const unitB = { id: "ub", name: "Bravo", depth: 0, egress_mode: "allowlist" } as const;
  // Page 1 holds unit B's run and points on; page 2 holds unit A's.
  const page1 = (units: WallsTopology["units"]): WallsTopology =>
    topology({
      as_of: AS_OF,
      units,
      runs: { items: [item({ id: RUN_B, unit_id: "ub", counters: unitCounters() })], next_cursor: "c2" },
      edges: { run_host: [{ run_id: RUN_B, host: "b-host.example", port: 443, counters: unitCounters() }] },
    });
  const page2 = (): WallsTopology =>
    topology({
      as_of: AS_OF,
      runs: { items: [item({ id: RUN_A, unit_id: "ua", counters: unitCounters() })] },
      edges: { run_host: [{ run_id: RUN_A, host: "a-host.example", port: 443, counters: unitCounters() }] },
    });

  it("the search for the run under the narrower scope reads its pages again, and never shows unit A", async () => {
    who.security = false;
    who.adminOf = [
      { unit_id: "ua", unit_name: "Alpha" },
      { unit_id: "ub", unit_name: "Bravo" },
    ];
    respond = (url) => (isPage(url) ? json(page2()) : json(page1([{ id: "ua", name: "Alpha", depth: 0, egress_mode: "allowlist" }, unitB])));
    const seen: { kind: string; text: string }[] = [];
    const RunProbe = () => {
      const s = useWallsRun(RUN_A);
      seen.push({ kind: s.status.kind, text: JSON.stringify(s.scene) });
      return null;
    };
    const tree = () =>
      React.createElement(
        MemoryRouter,
        { initialEntries: [`/admin/walls/runs/${RUN_A}`] },
        React.createElement(RunProbe),
        React.createElement(Routes, null, React.createElement(Route, { path: "/admin/walls/runs/:id", element: React.createElement(WallsScreen) })),
      );
    const screen = render(tree());
    await tick(0);
    expect(seen.at(-1)!.kind).toBe("ready");
    expect(document.body.textContent).toMatch(OF_A);

    // The same snapshot read for unit B alone is already in hand: page 1 without unit A. Its continuation pages stall.
    respond = (url) => (isPage(url) ? new Promise<Response>(() => {}) : json(page1([unitB])));
    queryClient.setQueryData(WALLS_KEYS.full(wallsScope(false, ["ub"])), page1([unitB]));
    who.adminOf = [{ unit_id: "ub", unit_name: "Bravo" }];
    const [from, pages] = [seen.length, count(isPage)];
    screen.rerender(tree());
    await tick(WALLS_BASE_MS * 2);
    expect(count(isPage)).toBeGreaterThan(pages);
    expect(seen.slice(from).filter((s) => s.kind !== "loading" || OF_A.test(s.text))).toEqual([]);
    expect(document.body.textContent).not.toMatch(OF_A);
  });
});

describe("walls store: a unit run outside the viewer's units", () => {
  const HOSTS = /a\.example|x\.example|Payments/;
  const SCOPE = wallsScope(false, ["u9"]);
  const asOutsideAdmin = () => {
    who.security = false;
    who.adminOf = [{ unit_id: "u9", unit_name: "Elsewhere" }];
  };
  function mount() {
    const seen: { kind: string; text: string }[] = [];
    const RunProbe = () => {
      const s = useWallsRun(RUN);
      seen.push({ kind: s.status.kind, text: JSON.stringify(s.scene) });
      return null;
    };
    render(
      React.createElement(
        MemoryRouter,
        { initialEntries: [`/admin/walls/runs/${RUN}`] },
        React.createElement(RunProbe),
        React.createElement(Routes, null, React.createElement(Route, { path: "/admin/walls/runs/:id", element: React.createElement(WallsScreen) })),
      ),
    );
    return seen;
  }
  const frameWithHosts = () => frame({ hosts: [{ host: "x.example", port: 443, count: 2 }] });

  it("from a read already in hand: not found on the first render, and no stream opens", async () => {
    asOutsideAdmin();
    queryClient.setQueryData(WALLS_KEYS.full(SCOPE), topology());
    const seen = mount();
    expect(seen[0].kind).toBe("notFound");
    await tick(200_000);
    expect(FakeSource.all).toHaveLength(0);
    expect(seen.filter((s) => s.kind !== "notFound" || s.text !== "null")).toEqual([]);
    expect(document.body.textContent).not.toMatch(HOSTS);
  });

  it("from a read that arrives after the stream opened: not found, the stream closes and a frame with hosts draws nothing", async () => {
    asOutsideAdmin();
    const seen = mount();
    const opened = FakeSource.all.length;
    expect(opened).toBeGreaterThan(0);
    await tick(0);
    const from = seen.findIndex((s) => s.kind !== "loading");
    expect(seen.slice(from).map((s) => s.kind)).toEqual(seen.slice(from).map(() => "notFound"));
    expect(FakeSource.all.filter((s) => !s.closed)).toEqual([]);
    for (const s of FakeSource.all) s.emit("frame", frameWithHosts());
    await tick(200_000);
    expect(FakeSource.all).toHaveLength(opened);
    expect(seen.filter((s) => (s.kind !== "notFound" && s.kind !== "loading") || s.text !== "null")).toEqual([]);
    expect(seen.at(-1)!.kind).toBe("notFound");
    expect(document.body.textContent).not.toMatch(HOSTS);
  });
});

describe("walls store: a run's base read after a good one", () => {
  it("the render that first sees a route B 403 shows the stop, never the scene built before it", async () => {
    const seen: (WallsRunStore & { errored: boolean })[] = [];
    renderHook(() => {
      const r = useWallsRun(RUN);
      seen.push({ ...r, errored: !!queryClient.getQueryState(WALLS_KEYS.run(RUN))?.error });
      return r;
    });
    await tick(3_000);
    expect(seen.at(-1)!.status).toEqual({ kind: "ready" });
    respond = (url) => (ROUTE_B.test(url) ? json({ error: "Forbidden", reason: "forbidden" }, 403) : defaultRespond(url));
    await tick(WALLS_BASE_MS + 1_000);
    const first = seen.findIndex((r) => r.errored);
    expect(first, "no render saw the refusal").toBeGreaterThanOrEqual(0);
    expect([seen[first].status, seen[first].scene]).toEqual([{ kind: "notFound" }, null]);
    expect(seen.slice(first).filter((r) => r.status.kind === "ready")).toEqual([]);
  });

  it.each([
    ["a 500", () => json({ error: "boom", reason: "internal" }, 500)],
    ["a 429", () => json({ error: "slow down", reason: "walls_rate_limited" }, 429, { "Retry-After": "1" })],
    ["a network error", () => Promise.reject(new TypeError("Failed to fetch"))],
  ] as const)("%s keeps the scene but marks its counts out of date until a read succeeds", async (_, fail) => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(3_000);
    expect(result.current.scene?.baseCurrent).toBe(true);
    respond = (url) => (ROUTE_B.test(url) ? fail() : defaultRespond(url));
    await tick(WALLS_BASE_MS + 1_000);
    expect(result.current.status).toEqual({ kind: "ready" });
    expect(result.current.scene?.baseCurrent).toBe(false);
    respond = defaultRespond;
    await tick(WALLS_BASE_MS + 1_000);
    expect(result.current.scene?.baseCurrent).toBe(true);
  });
});

describe("walls store: impacts and picks", () => {
  it("100 refused impacts with no consumer leave at most 64 entries whose counts sum to 100", async () => {
    const { result } = renderHook(() => useWallsRun(RUN));
    await tick(0);
    source().open();
    const samples = Array.from({ length: 100 }, (_, i) => ({ id: `s${i}`, class: "refused", host: "evil.example" }));
    source().emit("frame", frame({ counters: fullCounters(), samples }));
    const queued = result.current.impactsRef.current.drain().filter((i) => i.class === "refused");
    expect(queued.length).toBeLessThanOrEqual(64);
    expect(queued.reduce((n, i) => n + i.count, 0)).toBe(100);
    expect(new Set(queued.map((i) => i.tone))).toEqual(new Set(["danger"]));
  });

  it("reduced motion starts from prefers-reduced-motion; a quality pick is the viewer's", () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((q: string) => ({ matches: q === "(prefers-reduced-motion: reduce)", media: q, addEventListener() {}, removeEventListener() {} })),
    );
    const { result } = renderHook(() => useWallsPrefs());
    expect([result.current.reducedMotion, result.current.quality, result.current.manualQuality]).toEqual([true, "high", false]);
    act(() => result.current.setQuality("low", "auto"));
    expect([result.current.quality, result.current.manualQuality]).toEqual(["low", false]);
    act(() => result.current.setQuality("high"));
    expect([result.current.quality, result.current.manualQuality]).toEqual(["high", true]);
  });
});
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
