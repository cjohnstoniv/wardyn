/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's screen with no canvas: the list's Runs table, a run's HUD and 2D tables, the tones each projection
// may carry, the Approvals link, the switches and the keys. The store is replaced by fixtures built through the real
// scene model, so what renders is what the model built.

import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { useLocation } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsCounters, WallsRunItem, WallsTopology, WallsUnitCounters } from "../../../lib/api/walls-view";
import { WALLS_CITADEL as WC } from "../../wardyn/copy/walls-citadel";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { runStateLabel } from "../../wardyn/primitives";
import { LIST_COLUMNS, LIST_HEADINGS, buildRunModel, buildUnitRunModel, withBase, type RunScene } from "./walls-model";
import { createImpactQueue, type WallsListStore, type WallsRunStore } from "./walls-store";
import { buildOrgModel } from "./org-model";
import { WallsScreen } from "./walls-screen";
import { drawnNodes } from "./legend";
import { aheadByHours } from "../../../lib/test-clock";

const store = vi.hoisted(() => ({ list: null as unknown, run: null as unknown }));
vi.mock("./walls-store", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./walls-store")>()),
  useWallsList: () => store.list,
  useWallsRun: () => store.run,
  // The org stop reads the list fixture: its model is built from the same topology, and it has no stream.
  useWallsOrg: () => {
    const l = store.list as WallsListStore | null;
    return { model: l?.topology ? buildOrgModel(l.topology, l.topology.runs.items, l.projection, "machine") : null, status: l?.status ?? { kind: "loading" }, error: null, stale: l?.stale ?? false };
  },
  useWallsOrgStream: () => ({ live: null, liveRef: { current: {} }, marksRef: { current: [] }, onBeatRef: { current: null }, baseCurrent: true }),
}));

const RUN = "r1";

const fullCounters = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 40,
  refused: 4,
  guest: 1,
  held: 2,
  fault: 1,
  fidelity: 3,
  tool_rule: 1,
  unclassified: 1,
  control: 0,
  config: 0,
  late: 0,
  ...o,
});
const unitCounters = (o: Partial<WallsUnitCounters> = {}): WallsUnitCounters => ({
  allowed: 20,
  refused: 3,
  guest: 0,
  held: 2,
  fault: 1,
  fidelity: 3,
  unclassified: 1,
  ...o,
});
const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: "u1",
  state: "FAILED",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-26),
  ...o,
});

// A security body with something in every table: two bands and a seam, a hairpin, an exit with no route, a folded
// proxy cluster, two struck rows, a hold, three grants and an app door.
const securityBody = (): RunWalls => ({
  run: item({ egress: "allowlist", runner_id: "runner-1" }),
  projection: "security",
  layers: [
    { layer: "member", knobs: ["allowed_domains"] },
    { layer: "restriction", name: "Freeze", knobs: ["allowed_domains"], locked: ["allowed_domains"] },
  ],
  paths: [
    { entry: "api.example.com", kind: "host" },
    { entry: "*.cdn.example", kind: "wildcard" },
  ],
  exits: [
    { path: "api.example.com", route: "upstream", gate: "g2", hairpin: false },
    { path: "seen.example", hairpin: false, discovered: "approval" },
    { path: "intra.example", route: "upstream", gate: "g2", inner: "i1", hairpin: true },
  ],
  gates: [
    { id: "g1", kind: "direct", ordinal: 0, source: "site" },
    { id: "g2", kind: "upstream", ordinal: 1, source: "site", ca_trusted: true, addr: "10.0.0.2:3128" },
    { id: "g3", kind: "upstream", ordinal: 2, source: "site" },
  ],
  inner: [{ id: "i1", kind: "internal_host", label: "intra.example" }],
  struck: [
    { entry: "bad.example", field: "allowed_domains", cause: "denied", removed_by: { layer: "restriction", name: "Freeze", verified: true } },
    { entry: "old.example", field: "allowed_domains", cause: "narrowed" },
  ],
  grants: [
    { id: "gr1", kind: "github_token", inside_sandbox: false },
    { id: "gr2", kind: "env_secret", inside_sandbox: true },
    { id: "gr3", kind: "api_key" },
  ],
  holds: [
    { id: "h1", kind: "egress", requested_at: aheadByHours(-26 + 5/60) },
    { id: "h2", kind: "egress", requested_at: aheadByHours(-26 + 1/60) },
  ],
  doors: [{ kind: "ui_app", name: "Preview", port: 3000, inbound: true }],
  counters: fullCounters(),
  partial: true,
  next_cursor: "1",
});

const unitItem = () => item({ counters: unitCounters() });
const securityScene = (): RunScene => {
  const b = securityBody();
  return withBase(buildRunModel(b), b.counters, !!b.partial);
};
const unitScene = (): RunScene =>
  withBase(
    buildUnitRunModel(
      unitItem(),
      [
        { id: "u0", name: "Payments", depth: 0, egress_mode: "allowlist" },
        { id: "u1", name: "Cards", parent_id: "u0", depth: 1, egress_mode: "allowlist" },
      ],
      [
        { run_id: RUN, host: "a.example", port: 443, counters: unitCounters() },
        { run_id: RUN, host: "b.example", port: 8443, counters: unitCounters() },
      ],
      ["u0"],
    ),
    unitCounters(),
    true,
  );

const securityTopology = (): WallsTopology => ({
  as_of: aheadByHours(-26 + 10/60),
  scope: "org",
  window_sec: 900,
  partial: true,
  units: [{ id: "u1", name: "Cards", depth: 0, egress_mode: "allowlist" }],
  runs: { items: [item({ runner_id: "runner-1", counters: fullCounters() }), item({ id: "r2", state: "RUNNING", counters: fullCounters({ refused: 0 }) })] },
  hosts: [],
  edges: {},
});
const unitTopology = (): WallsTopology => ({
  as_of: aheadByHours(-26 + 10/60),
  scope: "unit_subtree",
  window_sec: 900,
  partial: true,
  units: [{ id: "u1", name: "Cards", depth: 0, egress_mode: "allowlist" }],
  runs: { items: [unitItem(), item({ id: "r2", state: "RUNNING", counters: unitCounters({ fidelity: 0 }) })] },
  hosts: [],
  edges: { run_host: [] },
  elsewhere: { runs: 7, live: "<5", held: 0, not_allowed: 3, allowed: 12 },
});

const ready = { kind: "ready" } as const;
const unavailable = { kind: "error", reason: "walls_view_unavailable" } as const;
const setList = (l: Omit<WallsListStore, "stale"> & { stale?: boolean }) => (store.list = { stale: false, ...l });
const setRun = (projection: "security" | "unit", scene: RunScene | null, status: WallsRunStore["status"] = ready) =>
  (store.run = { projection, sceneKey: `${projection}:${RUN}`, status, scene, live: "open", impactsRef: { current: createImpactQueue() } } satisfies WallsRunStore);

function renderAt(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/admin/walls" element={<WallsScreen />} />
        <Route path="/admin/walls/runs/:id" element={<WallsScreen />} />
      </Routes>
    </MemoryRouter>,
  );
}

// The model's labelled nodes, read straight off the scene.
const labelled = (s: RunScene): number =>
  [s.strata, s.paths, s.exits, s.gates, s.inner, s.struck, s.holds, s.grants, s.doors].flat().filter((n) => n.label !== "").length;
const toned = (root: HTMLElement) => root.querySelectorAll('[class*="danger"],[class*="warning"]');
const headings = (root: HTMLElement) => [...root.querySelectorAll("thead th")].map((th) => th.textContent);

afterEach(() => {
  cleanup();
  store.list = null;
  store.run = null;
});

describe("walls screen: the list", () => {
  it("renders the security rows with the mock's columns", () => {
    setList({ projection: "security", status: ready, topology: securityTopology() });
    const { container } = renderAt("/admin/walls");
    fireEvent.click(screen.getByText(C.LIST_VIEW));
    const slot = screen.getByTestId("walls-slot");
    expect(headings(slot)).toEqual(LIST_COLUMNS.security.map((k) => LIST_HEADINGS[k]));
    const rows = slot.querySelectorAll('tr[data-row="run"]');
    expect(rows).toHaveLength(2);
    expect(within(rows[0] as HTMLElement).getByText(runStateLabel("FAILED"))).toBeTruthy();
    expect(rows[0].querySelector("a")?.getAttribute("href")).toBe(`/admin/walls/runs/${RUN}`);
    expect(screen.getByText(C.PARTIAL)).toBeTruthy();
    expect(container.querySelector(".dark")).not.toBeNull();
  });

  it("renders the unit rows with the unit columns, the elsewhere line, and no red or amber", () => {
    setList({ projection: "unit", status: ready, topology: unitTopology() });
    const { container } = renderAt("/admin/walls");
    fireEvent.click(screen.getByText(C.LIST_VIEW));
    const slot = screen.getByTestId("walls-slot");
    expect(headings(slot)).toEqual(LIST_COLUMNS.unit.map((k) => LIST_HEADINGS[k]));
    expect(slot.querySelectorAll('tr[data-row="run"]')).toHaveLength(2);
    expect(slot.querySelectorAll('tr[data-row="elsewhere"]')).toHaveLength(1);
    expect(screen.getByText(C.NOT_SHOWN_ELSEWHERE(7))).toBeTruthy();
    expect(within(slot.querySelector('tr[data-row="run"]') as HTMLElement).getByText(runStateLabel("FAILED"))).toBeTruthy();
    expect(toned(container)).toHaveLength(0);
  });

  it.each([["security" as const], ["unit" as const]])("shows walls_view_unavailable as info text (%s)", (projection) => {
    setList({ projection, status: unavailable, topology: null });
    renderAt("/admin/walls");
    expect(screen.getByText(C.VIEW_UNAVAILABLE).className).toContain("text-info");
    expect(screen.queryByTestId("walls-slot")).toBeNull();
  });
});

describe("walls screen: the organisation stop", () => {
  const Where = () => <output data-testid="where">{useLocation().pathname}</output>;

  it("Fly in from the list view goes to the Walls run page", () => {
    setList({ projection: "security", status: ready, topology: securityTopology() });
    const model = buildOrgModel(securityTopology(), securityTopology().runs.items, "security", "machine");
    const room = model.buildings.flatMap((b) => b.floors.flatMap((f) => f.rooms))[0];
    const { container } = render(
      <MemoryRouter initialEntries={["/admin/walls"]}>
        <Routes>
          <Route path="/admin/walls" element={<WallsScreen />} />
          <Route path="/admin/walls/runs/:id" element={<Where />} />
        </Routes>
      </MemoryRouter>,
    );
    fireEvent.click(container.querySelector<HTMLElement>('[data-citadel-row="room"]')!);
    fireEvent.click(screen.getByText(C.LIST_VIEW));
    fireEvent.click(screen.getByText(WC.FLY_IN));
    expect(screen.getByTestId("where").textContent).toBe(`/admin/walls/runs/${room.runId}`);
  });

  // The screen asks once whether the browser has WebGL 2, so this test loads a fresh copy of everything with a context stubbed in.
  it("the stream stays off while the organisation read is not ready", async () => {
    vi.resetModules();
    const getContext = vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue({} as unknown as RenderingContext);
    try {
      const [React2, RTL, Router] = await Promise.all([import("react"), import("@testing-library/react"), import("react-router-dom")]);
      const freshStore = await import("./walls-store");
      const fresh = await import("./walls-screen");
      const spy = vi.spyOn(freshStore, "useWallsOrgStream");
      setList({ projection: "security", status: unavailable, topology: null });
      RTL.render(
        React2.createElement(Router.MemoryRouter, { initialEntries: ["/admin/walls"] }, React2.createElement(Router.Routes, null, React2.createElement(Router.Route, { path: "/admin/walls", element: React2.createElement(fresh.WallsScreen) }))),
      );
      expect(spy.mock.calls.length).toBeGreaterThan(0);
      expect(spy.mock.calls.map(([on]) => on)).toEqual(spy.mock.calls.map(() => false));
      RTL.cleanup();
    } finally {
      getContext.mockRestore();
    }
  });
});

describe("walls screen: a run", () => {
  it.each([
    ["security", securityScene],
    ["unit", unitScene],
  ] as const)("renders the HUD and one table row per labelled node (%s)", (projection, make) => {
    const scene = make();
    setRun(projection, scene);
    renderAt(`/admin/walls/runs/${RUN}`);
    expect(screen.getByRole("navigation", { name: WC.CRUMB_NAV }).textContent).toContain(C.BREADCRUMB_ROOT);
    const state = screen.getByTestId("walls-run-state");
    expect(state.textContent).toBe(runStateLabel("FAILED"));
    expect(state.className).toContain("text-muted-foreground");
    expect(screen.getByRole("region", { name: C.LAST_15_MIN }).querySelectorAll("li")).toHaveLength(scene.counters.length);
    expect(screen.getByText(C.PARTIAL)).toBeTruthy();
    expect(screen.getByText(C.DECISIONS_NOT_RECORDED(3))).toBeTruthy();
    const nodes = screen.getByTestId("walls-slot").querySelectorAll("[data-node]");
    expect(labelled(scene)).toBeGreaterThan(0);
    expect(nodes).toHaveLength(labelled(scene));
  });

  it("a unit run carries no red or amber, and its legend has no gates, credentials or doors", () => {
    setRun("unit", unitScene());
    const { container } = renderAt(`/admin/walls/runs/${RUN}`);
    expect(toned(container)).toHaveLength(0);
    const legend = [...container.querySelectorAll("[data-legend]")].map((e) => e.getAttribute("data-legend") ?? "");
    expect(legend.length).toBeGreaterThan(0);
    expect(legend.filter((k) => /^(gate|gate_cluster|inner|credential|copied_in|grant_unknown|door_in|hold):/.test(k))).toEqual([]);
    expect(screen.queryByText(C.TABLE_CREDENTIALS)).toBeNull();
    expect(screen.queryByText(C.TABLE_DOORS)).toBeNull();
  });

  it("a security run's red is only refused traffic and its amber only held", () => {
    setRun("security", securityScene());
    const { container } = renderAt(`/admin/walls/runs/${RUN}`);
    const hits = [...toned(container)];
    expect(hits.length).toBeGreaterThan(0);
    for (const el of hits) {
      const traffic = el.closest("[data-traffic]")?.getAttribute("data-traffic");
      expect(traffic, el.outerHTML).toBe(/danger/.test(el.getAttribute("class") ?? "") ? "refused" : "held");
    }
    expect(screen.getByText(C.MORE_STRUCK)).toBeTruthy();
  });

  it("links the hold to the run's Approvals tab", () => {
    setRun("security", securityScene());
    renderAt(`/admin/walls/runs/${RUN}`);
    expect(screen.getByTestId("walls-approvals-link").getAttribute("href")).toBe(`/admin/runs/${RUN}?tab=approvals`);
  });

  it("switches are native and not portalled; picking a quality and reduced motion takes", () => {
    setRun("security", securityScene());
    const { container } = renderAt(`/admin/walls/runs/${RUN}`);
    expect(document.querySelectorAll("[data-radix-portal]")).toHaveLength(0);
    const root = container.querySelector(".dark") as HTMLElement;
    const low = within(root).getByRole("radio", { name: C.QUALITY_LOW });
    const motion = within(root).getByRole("button", { name: C.REDUCED_MOTION });
    expect(low.tagName).toBe("BUTTON");
    fireEvent.click(low);
    expect(low.getAttribute("aria-checked")).toBe("true");
    expect(within(root).getByRole("radio", { name: C.QUALITY_HIGH }).getAttribute("aria-checked")).toBe("false");
    const was = motion.getAttribute("aria-pressed");
    fireEvent.click(motion);
    expect(motion.getAttribute("aria-pressed")).not.toBe(was);
  });

  it.each([["security" as const], ["unit" as const]])("shows walls_view_unavailable as info text (%s)", (projection) => {
    setRun(projection, null, unavailable);
    renderAt(`/admin/walls/runs/${RUN}`);
    expect(screen.getByText(C.VIEW_UNAVAILABLE).className).toContain("text-info");
  });
});

describe("walls screen: a failed refresh after a read", () => {
  const stale = () => screen.queryByText(C.COUNTS_STALE);
  const showing = () => screen.getAllByTestId("walls-slot")[0].querySelectorAll('tr[data-row="run"]');
  // 2D quality and the list view both draw tables, with no stream; the default path has no WebGL 2 here, so it does too.
  const views: [string, () => void][] = [
    ["the default 2D tables", () => {}],
    ["2D quality", () => void fireEvent.click(screen.getByRole("radio", { name: C.QUALITY_2D }))],
    ["the list view", () => void fireEvent.click(screen.getByText(C.LIST_VIEW))],
  ];
  it.each(views)("keeps the numbers and shows the stale line on %s, then clears it when a read succeeds", (_name, pick) => {
    setList({ projection: "security", status: ready, topology: securityTopology(), stale: true });
    const { rerender } = renderAt("/admin/walls");
    pick();
    expect(stale()).not.toBeNull();
    expect(screen.getAllByText(runStateLabel("FAILED")).length).toBeGreaterThan(0);
    setList({ projection: "security", status: ready, topology: securityTopology(), stale: false });
    rerender(
      <MemoryRouter initialEntries={["/admin/walls"]}>
        <Routes>
          <Route path="/admin/walls" element={<WallsScreen />} />
        </Routes>
      </MemoryRouter>,
    );
    expect(stale()).toBeNull();
  });
  it("shows no stale line while every read is current", () => {
    setList({ projection: "security", status: ready, topology: securityTopology() });
    renderAt("/admin/walls");
    fireEvent.click(screen.getByText(C.LIST_VIEW));
    expect(stale()).toBeNull();
    expect(showing()).toHaveLength(2);
  });
  it("a refused read hides the rows: the error shows and no stale line", () => {
    setList({ projection: "security", status: unavailable, topology: null });
    renderAt("/admin/walls");
    expect(stale()).toBeNull();
    expect(screen.queryByTestId("walls-slot")).toBeNull();
    expect(screen.getByText(C.VIEW_UNAVAILABLE)).toBeTruthy();
  });
});

describe("walls screen: the keys and the minimap", () => {
  it("Tab steps the inspector in model order, G folds, H homes and Esc goes back", () => {
    const scene = securityScene();
    setRun("security", scene);
    setList({ projection: "security", status: ready, topology: securityTopology() });
    renderAt(`/admin/walls/runs/${RUN}`);
    const slot = screen.getByTestId("walls-slot");
    const inspector = screen.getByTestId("walls-inspector");
    expect(inspector.textContent).toContain(C.INSPECTOR_EMPTY);
    slot.focus();
    fireEvent.keyDown(slot, { key: "Tab" });
    expect(inspector.textContent).toContain(scene.strata[0].label);
    fireEvent.keyDown(slot, { key: "Tab" });
    expect(inspector.textContent).toContain(scene.strata[1].label);
    fireEvent.keyDown(slot, { key: "Tab", shiftKey: true });
    expect(inspector.textContent).toContain(scene.strata[0].label);
    expect(slot.getAttribute("data-folded")).toBe("true");
    fireEvent.keyDown(slot, { key: "g" });
    expect(slot.getAttribute("data-folded")).toBe("false");
    fireEvent.keyDown(slot, { key: "h" });
    expect(slot.getAttribute("data-home")).toBe("1");
    fireEvent.keyDown(slot, { key: "Escape" });
    fireEvent.click(screen.getByText(C.LIST_VIEW));
    expect(screen.getByTestId("walls-slot").querySelectorAll('tr[data-row="run"]')).toHaveLength(2);
  });

  it("a minimap click puts the node in the inspector, and a folded cluster hides its proxies", () => {
    const scene = securityScene();
    setRun("security", scene);
    const { container } = renderAt(`/admin/walls/runs/${RUN}`);
    const grouped = scene.gates.filter((g) => g.group).map((g) => g.id);
    expect(grouped.length).toBeGreaterThan(0);
    for (const id of grouped) expect(container.querySelector(`[data-map-node="${id}"]`)).toBeNull();
    const inner = scene.inner[0];
    fireEvent.click(container.querySelector(`[data-map-node="${inner.id}"]`) as Element);
    expect(screen.getByTestId("walls-inspector").textContent).toContain(C.SOURCE(inner.source));
    expect(screen.getByTestId("walls-inspector").textContent).toContain(C.INNER_LINE(C.KIND.INTERNAL_HOST));
    fireEvent.keyDown(window, { key: "G" });
    for (const id of grouped) expect(container.querySelector(`[data-map-node="${id}"]`)).not.toBeNull();
    expect(container.querySelector("svg image, img")).toBeNull();
  });

  it("Enter on a selected hold moves focus to its Approvals link, and Tab still reaches the next node", () => {
    const scene = securityScene();
    setRun("security", scene);
    renderAt(`/admin/walls/runs/${RUN}`);
    const slot = screen.getByTestId("walls-slot");
    const inspector = screen.getByTestId("walls-inspector");
    const nodes = drawnNodes(scene, true);
    const at = nodes.findIndex((n) => n.id === scene.holds[0].id);
    expect(nodes[at + 1].id).toBe(scene.grants[0].id);
    slot.focus();
    fireEvent.keyDown(slot, { key: "Enter" });
    expect(document.activeElement).toBe(slot);
    for (let i = 0; i <= at; i++) fireEvent.keyDown(slot, { key: "Tab" });
    expect(inspector.textContent).toContain(scene.holds[0].label);
    fireEvent.keyDown(slot, { key: "Enter" });
    const link = within(inspector).getByTestId("walls-inspector-approvals");
    expect(document.activeElement).toBe(link);
    expect(link.getAttribute("href")).toBe(`/admin/runs/${RUN}?tab=approvals`);
    slot.focus();
    fireEvent.keyDown(slot, { key: "Tab" });
    expect(inspector.textContent).toContain(scene.grants[0].label);
    expect(within(inspector).queryByTestId("walls-inspector-approvals")).toBeNull();
  });

  it("the minimap's marks take keyboard focus, and Enter or Space picks the node", async () => {
    const scene = securityScene();
    setRun("security", scene);
    const { container } = renderAt(`/admin/walls/runs/${RUN}`);
    const user = userEvent.setup();
    const marks = [...container.querySelectorAll<SVGElement>("[data-map-node]")];
    expect(marks.length).toBeGreaterThan(1);
    for (const m of marks) expect(m.getAttribute("tabindex")).toBe("0");
    const inspector = screen.getByTestId("walls-inspector");
    marks[0].focus();
    await user.keyboard("{Enter}");
    expect(marks[0].getAttribute("aria-pressed")).toBe("true");
    await user.tab();
    expect(document.activeElement).toBe(marks[1]);
    await user.keyboard(" ");
    expect(marks[1].getAttribute("aria-pressed")).toBe("true");
    expect(inspector.textContent).toContain(marks[1].getAttribute("aria-label"));
    await user.tab({ shift: true });
    await user.tab({ shift: true });
    expect(container.querySelector("svg")?.contains(document.activeElement)).toBe(false);
  });
});
