/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The org stop's HUD and 2D tables with no canvas: what each projection may show, the key, the stops, the search, the
// pool picker and the inspector's actions. The fixtures go through the real org model, so what renders is what it built.

import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { WallsCounters, WallsRunItem, WallsTopology } from "../../../lib/api/walls-view";
import type { RunnerView } from "../../../lib/types/runners";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { CitadelHud, orgStreamOn, useOrgNav, type OrgNav } from "./citadel-hud";
import { CitadelTable } from "./citadel-table";
import { buildOrgModel, type OrgModel } from "./org-model";
import type { WallsPrefs, WallsQuality } from "./walls-store";

const R_A = "aaaaaaaa-1111-0000-0000-000000000001";
const R_B = "bbbbbbbb-1111-0000-0000-000000000002";
const R_IDLE = "cccccccc-1111-0000-0000-000000000003";
const P_1 = "p1111111-0000-0000-0000-000000000001";
const P_9 = "p9999999-0000-0000-0000-000000000009";
const PLANT = { runnerA: "PLANTED-RUNNER-A", runnerIdle: "PLANTED-RUNNER-IDLE", pool: "PLANTED-POOL-ONE" };

const full = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 1, refused: 0, guest: 0, held: 0, fault: 0, fidelity: 0, tool_rule: 0, unclassified: 0, control: 0, config: 0, late: 0, ...o,
});
const runner = (id: string, name: string, online: boolean) => ({ id, name, online, owner_kind: "org", trust_class: "org_cluster", kind: "self_hosted" }) as unknown as RunnerView;

let seq = 0;
const run = (o: Partial<WallsRunItem> = {}): WallsRunItem => {
  seq++;
  return {
    id: `10000000-0000-0000-0000-${String(seq).padStart(12, "0")}`,
    unit_id: "u1",
    state: "RUNNING",
    confinement_class: "CC2",
    placement: "remote",
    created_by: "dev@example.com",
    created_at: new Date(Date.UTC(2026, 10, 26, 10, seq)).toISOString(),
    counters: full({ allowed: 3, refused: 2, held: 1 }),
    owner_kind: "org",
    ...o,
  };
};

// 14 runs on one floor (a fold chip), a failed one, a queue on the floor, a queue with no machine, a second machine on
// the same pool, an idle runner and (unit) an elsewhere count.
function topology(scope: "org" | "unit_subtree"): WallsTopology {
  seq = 0;
  const items = [
    ...Array.from({ length: 14 }, () => run({ runner_id: R_A, runner_pool_id: P_1 })),
    run({ runner_id: R_A, runner_pool_id: P_1, state: "FAILED" }),
    run({ runner_id: R_A, runner_pool_id: P_1, state: "QUEUED" }),
    run({ runner_id: R_B, runner_pool_id: P_1 }),
    run({ runner_pool_id: P_9, state: "QUEUED" }),
  ];
  return {
    as_of: "2026-11-26T10:30:00Z",
    scope,
    window_sec: 900,
    partial: true,
    units: [{ id: "u1", name: "Payments", depth: 0, egress_mode: "allowlist" }],
    runs: { items },
    hosts: [],
    edges: {},
    elsewhere: { runs: "<5", live: "<5", held: "<5", not_allowed: "<5", allowed: "<5" },
    runners: [runner(R_A, PLANT.runnerA, true), runner(R_B, "PLANTED-RUNNER-B", true), runner(R_IDLE, PLANT.runnerIdle, false)],
    devices: { count: 2, online: 1, runs: 0 },
    pools: [{ id: P_1, name: PLANT.pool, runner_ids: [R_A, R_B] }],
  };
}
const build = (projection: "security" | "unit"): OrgModel => {
  const t = topology(projection === "security" ? "org" : "unit_subtree");
  return buildOrgModel(t, t.runs.items, projection, "machine");
};

// Item 3's rows: buildings, floors, rooms, chips, the unplaced queue when set, and idle machines.
const rowsOf = (m: OrgModel): number =>
  m.buildings.reduce((n, b) => n + 1 + b.floors.reduce((k, f) => k + 1 + f.rooms.length + (f.folded ? 1 : 0), 0), 0) + (m.unplacedQueue > 0 ? 1 : 0) + (m.idle?.machines.length ?? 0);
const firstRoom = (m: OrgModel) => m.buildings.flatMap((b) => b.floors.flatMap((f) => f.rooms))[0];
const poolKey = (m: OrgModel) => m.buildings[0].floors[0].key;

const PREFS: WallsPrefs = { reducedMotion: false, quality: "high", manualQuality: false, setReducedMotion: vi.fn(), setQuality: vi.fn() };
let nav: OrgNav;

function Harness({ model, canvas = false }: { model: OrgModel; canvas?: boolean }) {
  nav = useOrgNav(model, canvas);
  return (
    <>
      <output data-testid="nav">{JSON.stringify({ stop: nav.stop, pool: nav.poolKey, selected: nav.selectedId })}</output>
      <CitadelHud model={model} nav={nav} prefs={PREFS} live={null} baseCurrent>
        <CitadelTable model={model} selectedId={nav.selectedId} onSelect={nav.onPick} visible />
      </CitadelHud>
    </>
  );
}
const RunPage = () => (
  <>
    <p>RUN PAGE</p>
    <output data-testid="where">{useLocation().pathname}</output>
  </>
);
const mount = (model: OrgModel, canvas = false) =>
  render(
    <MemoryRouter initialEntries={["/admin/walls"]}>
      <Routes>
        <Route path="/admin/walls" element={<Harness model={model} canvas={canvas} />} />
        <Route path="/admin/walls/runs/:id" element={<RunPage />} />
      </Routes>
    </MemoryRouter>,
  );
const navState = () => JSON.parse(screen.getByTestId("nav").textContent ?? "{}") as { stop: string; pool: string | null; selected: string | null };
const row = (container: HTMLElement, kind: string) => container.querySelector<HTMLElement>(`[data-citadel-row="${kind}"]`)!;
const toned = (root: HTMLElement) => root.querySelectorAll('[class*="danger"],[class*="warning"]');

beforeEach(() => localStorage.clear());
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("citadel hud", () => {
  it.each([["security" as const], ["unit" as const]])("citadel hud 1: the table has one row per building, floor, room, chip, queue and idle machine (%s)", (projection) => {
    const model = build(projection);
    expect(model.buildings.some((b) => b.floors.some((f) => f.folded)) && model.unplacedQueue > 0).toBe(true);
    const { container } = mount(model);
    expect(container.querySelectorAll("[data-citadel-row]")).toHaveLength(rowsOf(model));
    expect(container.querySelectorAll("[data-row]")).toHaveLength(0);
  });

  it("citadel hud 2: a unit admin sees no red or amber, no runner name and no pool name", () => {
    const { container } = mount(build("unit"));
    expect(toned(container)).toHaveLength(0);
    for (const name of Object.values(PLANT)) expect(container.textContent).not.toContain(name);
  });

  it("citadel hud 3: a security view's red is only refused traffic and its amber only held", () => {
    const { container } = mount(build("security"));
    const hits = [...toned(container)];
    expect(hits.some((e) => /danger/.test(e.getAttribute("class") ?? ""))).toBe(true);
    expect(hits.some((e) => /warning/.test(e.getAttribute("class") ?? ""))).toBe(true);
    for (const el of hits) expect(el.closest("[data-traffic]")?.getAttribute("data-traffic"), el.outerHTML).toBe(/danger/.test(el.getAttribute("class") ?? "") ? "refused" : "held");
  });

  it("citadel hud 4: the key shows, hides on Hide key and stays hidden on remount; blocked storage shows it and throws nothing", () => {
    const first = mount(build("security"));
    expect(screen.getByTestId("walls-key")).toBeTruthy();
    fireEvent.click(screen.getByText(C.KEY_HIDE));
    expect(screen.queryByTestId("walls-key")).toBeNull();
    first.unmount();
    mount(build("security"));
    expect(screen.queryByTestId("walls-key")).toBeNull();
    cleanup();
    localStorage.clear();
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    mount(build("security"));
    expect(screen.getByTestId("walls-key")).toBeTruthy();
    expect(() => fireEvent.click(screen.getByText(C.KEY_HIDE))).not.toThrow();
  });

  it("citadel hud 5: Esc clears the pool, then returns from Building to Org", () => {
    const model = build("security");
    const { container } = mount(model);
    fireEvent.click(row(container, "building"));
    fireEvent.change(screen.getByLabelText(C.POOL_PICKER), { target: { value: poolKey(model) } });
    expect(navState()).toMatchObject({ stop: "building", pool: poolKey(model) });
    fireEvent.keyDown(document.body, { key: "Escape" });
    expect(navState()).toMatchObject({ stop: "building", pool: null });
    fireEvent.keyDown(document.body, { key: "Escape" });
    expect(navState().stop).toBe("org");
  });

  it("citadel hud 6: run:<id> selects that room, and runner: gives no hits to a unit admin", () => {
    const model = build("security");
    mount(model);
    const input = screen.getByPlaceholderText(C.SEARCH_PLACEHOLDER);
    fireEvent.change(input, { target: { value: `run:${firstRoom(model).runId}` } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(navState().selected).toBe(firstRoom(model).nodeId);
    cleanup();
    mount(build("unit"));
    fireEvent.change(screen.getByPlaceholderText(C.SEARCH_PLACEHOLDER_UNIT), { target: { value: "runner:aaaa" } });
    expect(document.querySelectorAll("[data-hit]")).toHaveLength(0);
  });

  it("citadel hud 6b: the hit list is labelled with the filters the viewer's search accepts", () => {
    const security = build("security");
    mount(security);
    fireEvent.change(screen.getByPlaceholderText(C.SEARCH_PLACEHOLDER), { target: { value: `run:${firstRoom(security).runId}` } });
    expect(screen.getByRole("list", { name: C.SEARCH_PLACEHOLDER })).toBeTruthy();
    cleanup();
    const unit = build("unit");
    mount(unit);
    fireEvent.change(screen.getByPlaceholderText(C.SEARCH_PLACEHOLDER_UNIT), { target: { value: `run:${firstRoom(unit).runId}` } });
    expect(screen.getByRole("list", { name: C.SEARCH_PLACEHOLDER_UNIT })).toBeTruthy();
    expect(screen.queryByRole("list", { name: C.SEARCH_PLACEHOLDER })).toBeNull();
  });

  it("citadel hud 7: a security room can be flown in to or opened; a unit room can only be flown in to, and Fly in with no canvas goes to the run", () => {
    const security = build("security");
    const { container } = mount(security);
    fireEvent.click(row(container, "room"));
    expect(screen.getByText(C.OPEN_RUN).closest("a")?.getAttribute("href")).toBe(`/admin/runs/${firstRoom(security).runId}`);
    cleanup();
    const unit = build("unit");
    const again = mount(unit);
    fireEvent.click(row(again.container, "room"));
    expect(screen.queryByText(C.OPEN_RUN)).toBeNull();
    fireEvent.click(screen.getByText(C.FLY_IN));
    expect(screen.getByText("RUN PAGE")).toBeTruthy();
    expect(screen.getByTestId("where").textContent).toBe(`/admin/walls/runs/${firstRoom(unit).runId}`);
  });

  it("citadel hud 8: nothing is portalled and no string says district", () => {
    const { container } = mount(build("security"));
    expect(document.querySelectorAll("[data-radix-portal]")).toHaveLength(0);
    expect(/district/i.test(container.textContent ?? "")).toBe(false);
  });

  it("citadel hud 9: a building enters the Building stop, a floor sets the pool, and ground clears the pool and the selection", () => {
    const model = build("security");
    const { container } = mount(model);
    fireEvent.click(row(container, "building"));
    expect(navState()).toMatchObject({ stop: "building", selected: model.buildings[0].nodeId });
    fireEvent.click(row(container, "floor"));
    expect(navState()).toMatchObject({ pool: model.buildings[0].floors[0].key, selected: model.buildings[0].floors[0].nodeId });
    act(() => nav.onPick("ground"));
    expect(navState()).toMatchObject({ pool: null, selected: null });
  });

  it("citadel hud 10: a unit admin sees the elsewhere count as <5", () => {
    mount(build("unit"));
    expect(screen.getByText(V.NOT_SHOWN_ELSEWHERE("<5"))).toBeTruthy();
  });

  it("citadel hud 11: the pool picker selects the pool's first floor, and the inspector shows its Spans row", () => {
    const model = build("security");
    mount(model);
    fireEvent.change(screen.getByLabelText(C.POOL_PICKER), { target: { value: poolKey(model) } });
    expect(navState()).toMatchObject({ pool: poolKey(model), selected: model.buildings[0].floors[0].nodeId });
    expect(within(screen.getByTestId("walls-inspector")).getByText(C.F_SPANS)).toBeTruthy();
  });

  it("citadel hud 12: the org stream opens only when a canvas can draw", () => {
    const opens: string[] = [];
    for (const list of [false, true]) {
      for (const q of ["high", "low", "2d"] as WallsQuality[]) {
        for (const gl of [false, true]) if (orgStreamOn(list, q, gl)) opens.push(`${list}/${q}/${gl}`);
      }
    }
    expect(opens).toEqual(["false/high/true", "false/low/true"]);
  });

  it("citadel hud 13: the orbit and drag hint shows only where a 3D scene is drawn", () => {
    mount(build("security"), true);
    expect(screen.getByText(C.KEYS_HINT)).toBeTruthy();
    cleanup();
    const flat = mount(build("security"));
    expect(screen.getByText(C.KEYS_HINT_FLAT)).toBeTruthy();
    expect(screen.queryByText(C.KEYS_HINT)).toBeNull();
    expect(/orbit/i.test(flat.container.textContent ?? "")).toBe(false);
    expect(C.KEYS_HINT_FLAT).not.toMatch(/\bH\b/);
  });

  it("citadel hud 14: H flies home only where a canvas is drawn, so a flat view neither offers nor takes it", () => {
    mount(build("security"));
    expect(nav.canvasOn).toBe(false);
    fireEvent.keyDown(window, { key: "h" });
    fireEvent.keyDown(window, { key: "H" });
    expect(nav.homeSignal).toBe(0);
    cleanup();
    mount(build("security"), true);
    fireEvent.keyDown(window, { key: "h" });
    expect(nav.homeSignal).toBe(1);
  });
});
