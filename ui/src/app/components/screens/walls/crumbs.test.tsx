/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run HUD's crumbs: the root, the run's machine and pool from the org model, then the run. The org model comes
// from the real store over a stubbed fetch, so the topology reads a render makes are counted too.

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsCounters, WallsRunItem, WallsTopology } from "../../../lib/api/walls-view";
import { queryClient } from "../../../lib/query-client";
import type { RunnerView } from "../../../lib/types/runners";
import { aheadByHours } from "../../../lib/test-clock";
import { WALLS_CITADEL as WC } from "../../wardyn/copy/walls-citadel";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { shortRunId } from "../../wardyn/run-ref";
import { useOrgNav } from "./citadel-hud";
import { HudBar } from "./hud";
import { buildRunModel, buildUnitRunModel, withBase, type RunScene } from "./walls-model";
import { WALLS_KEYS, wallsScope, type WallsPrefs } from "./walls-store";

const who = vi.hoisted(() => ({ security: true, adminOf: [] as { unit_id: string; unit_name: string }[] }));
vi.mock("../../wardyn/operator-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../wardyn/operator-context")>()),
  useSecurityOperator: () => who.security,
  useUnitAdminOf: () => who.adminOf,
}));

const RUN = "b0000001-0000-4000-8000-000000000000";
const M = "e0000001-0000-4000-8000-000000000000";
const OTHER = "e0000002-0000-4000-8000-000000000000";
const P = "pool-p";
const PLANT = { machine: "PLANTED-MACHINE-M", pool: "PLANTED-POOL-P", other: "PLANTED-MACHINE-OTHER", otherUnit: "PLANTED-OTHER-UNIT" };

const counters = (): WallsCounters => ({ allowed: 3, refused: 2, guest: 0, held: 1, fault: 0, fidelity: 0, tool_rule: 0, unclassified: 0, control: 0, config: 0, late: 0 });
const runner = (id: string, name: string) => ({ id, name, online: true, owner_kind: "org", trust_class: "org_cluster", kind: "self_hosted" }) as unknown as RunnerView;
const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: "u1",
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-2),
  counters: counters(),
  owner_kind: "org",
  runner_id: M,
  runner_pool_id: P,
  ...o,
});

// The run in pool P on machine M (or, with `pool` null, on no pool), and a second run on another machine in another
// unit.
function topology(scope: "org" | "unit_subtree", machineName = PLANT.machine, pool: string | null = P): WallsTopology {
  return {
    as_of: new Date().toISOString(),
    scope,
    window_sec: 900,
    units: [
      { id: "u1", name: "Payments", depth: 0, egress_mode: "allowlist" },
      { id: "u2", name: PLANT.otherUnit, depth: 0, egress_mode: "allowlist" },
    ],
    runs: { items: [item(pool === null ? { runner_pool_id: undefined } : {}), item({ id: "b0000002-0000-4000-8000-000000000000", unit_id: "u2", runner_id: OTHER, runner_pool_id: "pool-q" })] },
    hosts: [],
    edges: scope === "org" ? {} : { run_host: [] },
    runners: [runner(M, machineName), runner(OTHER, PLANT.other)],
    pools: [{ id: P, name: PLANT.pool, runner_ids: [M] }],
  };
}

const runBody = (): RunWalls => ({
  run: item(),
  projection: "security",
  layers: [{ layer: "member", knobs: ["allowed_domains"] }],
  paths: [],
  struck: [],
  grants: [],
  holds: [],
  doors: [],
  counters: counters(),
});
const securityScene = (): RunScene => withBase(buildRunModel(runBody()), counters(), false);
const unitScene = (): RunScene => buildUnitRunModel(item(), topology("unit_subtree").units, [], ["u1"]);

const prefs = (): WallsPrefs => ({ reducedMotion: false, quality: "high", manualQuality: false, setReducedMotion: vi.fn(), setQuality: vi.fn() });

let body: WallsTopology;
let calls: string[] = [];
const topologyReads = () => calls.filter((u) => /\/walls\/topology(\?|$)/.test(u)).length;
const tick = (ms = 0) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });

// What the org stop's route was opened with, and where useOrgNav starts there.
function OrgProbe() {
  const loc = useLocation();
  const nav = useOrgNav(null, false);
  return <pre data-testid="probe">{JSON.stringify({ path: loc.pathname, state: loc.state, stop: nav.stop, buildingKey: nav.buildingKey, poolKey: nav.poolKey })}</pre>;
}

function Bar({ scene }: { scene: RunScene }) {
  return <HudBar scene={scene} prefs={prefs()} listView={false} setListView={() => {}} />;
}

function mountOrg(state: unknown) {
  return render(
    <MemoryRouter initialEntries={[{ pathname: "/admin/walls", state }]}>
      <Routes>
        <Route path="/admin/walls" element={<OrgProbe />} />
      </Routes>
    </MemoryRouter>,
  );
}

function mount(scene: RunScene) {
  return render(
    <MemoryRouter initialEntries={[`/admin/walls/runs/${RUN}`]}>
      <Routes>
        <Route path="/admin/walls/runs/:id" element={<Bar scene={scene} />} />
        <Route path="/admin/walls" element={<OrgProbe />} />
      </Routes>
    </MemoryRouter>,
  );
}

const crumbNav = () => screen.getByRole("navigation", { name: WC.CRUMB_NAV });
const crumbTexts = () => [...crumbNav().querySelectorAll("a, span:not([aria-hidden])")].map((e) => e.textContent);
const probe = () => JSON.parse(screen.getByTestId("probe").textContent ?? "{}") as Record<string, unknown>;

// Each test starts a day after the last, so the store's module-wide call floors are long past.
let clock = Date.now();
beforeEach(() => {
  vi.useFakeTimers();
  clock += 86_400_000;
  vi.setSystemTime(clock);
  queryClient.clear();
  calls = [];
  who.security = true;
  who.adminOf = [];
  body = topology("org");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      calls.push(String(url));
      return new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });
    }),
  );
});
afterEach(() => {
  cleanup();
  queryClient.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("walls run HUD: the crumbs", () => {
  it("crumbs 1: a security run in pool P on machine M reads root, M, P, run; renders do not read the topology again", async () => {
    const scene = securityScene();
    const { rerender } = mount(scene);
    await tick();
    expect(crumbTexts()).toEqual([C.BREADCRUMB_ROOT, PLANT.machine, PLANT.pool, shortRunId(RUN)]);
    const reads = topologyReads();
    expect(reads).toBe(1);
    for (let i = 0; i < 5; i++) {
      rerender(
        <MemoryRouter initialEntries={[`/admin/walls/runs/${RUN}`]}>
          <Routes>
            <Route path="/admin/walls/runs/:id" element={<Bar scene={scene} />} />
            <Route path="/admin/walls" element={<OrgProbe />} />
          </Routes>
        </MemoryRouter>,
      );
      await tick();
    }
    expect(crumbTexts()).toEqual([C.BREADCRUMB_ROOT, PLANT.machine, PLANT.pool, shortRunId(RUN)]);
    expect(topologyReads()).toBe(reads);
  });

  it("crumbs 2: the M crumb opens the org stop at building M, and the P crumb at pool P", async () => {
    mount(securityScene());
    await tick();
    fireEvent.click(screen.getByRole("link", { name: PLANT.machine }));
    expect(probe()).toEqual({ path: "/admin/walls", state: { buildingKey: `runner:${M}` }, stop: "building", buildingKey: `runner:${M}`, poolKey: null });
    cleanup();
    mount(securityScene());
    await tick();
    fireEvent.click(screen.getByRole("link", { name: PLANT.pool }));
    expect(probe()).toEqual({ path: "/admin/walls", state: { poolKey: `pool:${P}` }, stop: "org", buildingKey: null, poolKey: `pool:${P}` });
  });

  it.each([
    ["a number", 7],
    ["an empty string", ""],
    ["an object of wrong types", { buildingKey: 7, poolKey: "" }],
    ["an array", [`runner:${M}`]],
    ["a string", `runner:${M}`],
    ["null", null],
  ])("crumbs 2: router state that is %s opens the org stop at the city", (_, state) => {
    mountOrg(state);
    expect(probe()).toMatchObject({ stop: "org", buildingKey: null, poolKey: null });
  });

  it("crumbs 3: a unit admin's crumbs come from their own unit's model: no other unit's names, no red or amber", async () => {
    who.security = false;
    who.adminOf = [{ unit_id: "u1", unit_name: "Payments" }];
    body = topology("unit_subtree");
    const { container } = mount(unitScene());
    await tick();
    expect(crumbTexts()).toHaveLength(4);
    // The model's labels are already safe: "·" in a machine's name is not an unverified name.
    for (const a of crumbNav().querySelectorAll("a")) {
      expect(a.className).not.toContain("italic");
      expect(a.getAttribute("title")).toBeNull();
    }
    const text = container.textContent ?? "";
    for (const name of Object.values(PLANT)) expect(text, name).not.toContain(name);
    expect(container.querySelectorAll('[class*="danger"],[class*="warning"]')).toHaveLength(0);
  });

  it("crumbs 4: an IDN-like machine name renders as unverified text", async () => {
    body = topology("org", "xn--bcher-kva");
    mount(securityScene());
    await tick();
    const link = screen.getByRole("link", { name: "xn--bcher-kva" });
    expect(link.className).toContain("italic");
    expect(link.getAttribute("title")).toBe(C.IDN_NOTE);
  });

  it("crumbs 5: a model of another projection gives only the root and the run; a run on no pool has no pool crumb", async () => {
    // A unit scene over the security tier's model.
    mount(unitScene());
    await tick();
    // The model is in hand, so the crumbs are left out by the guard, not by a missing read.
    expect(queryClient.getQueryData(WALLS_KEYS.summary(wallsScope(true, [])))).toBeDefined();
    expect(crumbTexts()).toEqual([C.BREADCRUMB_ROOT, shortRunId(RUN)]);
    cleanup();
    // A security scene over a unit admin's model.
    who.security = false;
    who.adminOf = [{ unit_id: "u1", unit_name: "Payments" }];
    body = topology("unit_subtree");
    mount(securityScene());
    // Past the store's floor between two topology reads.
    await tick(21_000);
    expect(queryClient.getQueryData(WALLS_KEYS.full(wallsScope(false, ["u1"])))).toBeDefined();
    expect(crumbTexts()).toEqual([C.BREADCRUMB_ROOT, shortRunId(RUN)]);
    cleanup();
    queryClient.clear();
    who.security = true;
    who.adminOf = [];
    body = topology("org", PLANT.machine, null);
    mount(securityScene());
    await tick(21_000);
    expect(crumbTexts()).toEqual([C.BREADCRUMB_ROOT, PLANT.machine, shortRunId(RUN)]);
  });
});
