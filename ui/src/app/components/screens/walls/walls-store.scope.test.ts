/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's store against a mocked fetch and a fake live stream: which routes each projection calls, the
// floors and Retry-After between calls, the stream's reconnect and reopen, the stop after a refused read, the
// impact queue's cap and the viewer's starting picks.

import * as React from "react";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "../../../lib/query-client";
import { wallsView, type RunWalls, type WallsCounters, type WallsFrame, type WallsNotice, type WallsRunItem, type WallsStreamHandlers, type WallsTopology, type WallsUnitCounters } from "../../../lib/api/walls-view";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { WALLS_BASE_MS, WALLS_KEYS, useWallsList, useWallsPrefs, useWallsRun, wallsScope, type WallsRunStore } from "./walls-store";
import { WallsScreen } from "./walls-screen";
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
// The org stop is the default at /admin/walls; the list it replaced is one click on List view away.
const showList = () => act(() => [...document.querySelectorAll("button")].find((b) => b.textContent === C.LIST_VIEW)?.click());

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
