/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run HUD's keys and its legend: ] and [ step the strata, L and M flip the switches, ? opens the keys and legend
// help, a field or an open help swallows the keys, and the legend's glyphs carry red and amber only on refused and held.

import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsCounters, WallsRunItem, WallsUnitCounters } from "../../../lib/api/walls-view";
import { aheadByHours } from "../../../lib/test-clock";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { buildRunModel, buildUnitRunModel, withBase, type RunScene } from "./walls-model";
import { buildOrgModel } from "./org-model";
import { createImpactQueue, type WallsListStore, type WallsRunStore } from "./walls-store";
import { WallsScreen } from "./walls-screen";

const store = vi.hoisted(() => ({ list: null as unknown, run: null as unknown }));
vi.mock("./walls-store", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./walls-store")>()),
  useWallsRun: () => store.run,
  useWallsOrg: () => {
    const l = store.list as WallsListStore | null;
    return { model: l?.topology ? buildOrgModel(l.topology, l.topology.runs.items, l.projection, "machine") : null, status: l?.status ?? { kind: "loading" }, error: null };
  },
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

const setRun = (projection: "security" | "unit", scene: RunScene) =>
  (store.run = {
    projection,
    sceneKey: `${projection}:${RUN}`,
    status: { kind: "ready" },
    scene,
    live: "open",
    impactsRef: { current: createImpactQueue() },
  } satisfies WallsRunStore);

function renderRun() {
  return render(
    <MemoryRouter initialEntries={[`/admin/walls/runs/${RUN}`]}>
      <Routes>
        <Route path="/admin/walls" element={<WallsScreen />} />
        <Route path="/admin/walls/runs/:id" element={<WallsScreen />} />
      </Routes>
    </MemoryRouter>,
  );
}

const press = (key: string, target: Element | Window = window) => fireEvent.keyDown(target, { key });
// The picked node's label, read off the inspector's first line; null while the inspector is empty.
const inspected = (): string | null => {
  const insp = screen.getByTestId("walls-inspector");
  return insp.textContent?.includes(C.INSPECTOR_EMPTY) ? null : (insp.querySelector("p")?.firstChild?.textContent ?? null);
};

// jsdom has no showModal or close: the stubs set and clear `open`, and are removed after the test.
const proto = HTMLDialogElement.prototype as unknown as Record<string, unknown>;
const had = { showModal: "showModal" in proto, close: "close" in proto };
const saved = { showModal: proto.showModal, close: proto.close };
beforeEach(() => {
  proto.showModal = function (this: HTMLDialogElement) {
    this.setAttribute("open", "");
  };
  proto.close = function (this: HTMLDialogElement) {
    this.removeAttribute("open");
  };
});
afterEach(() => {
  cleanup();
  store.run = null;
  for (const k of ["showModal", "close"] as const) {
    if (had[k]) proto[k] = saved[k];
    else delete proto[k];
  }
});

describe("hud keys", () => {
  it("hud keys 1: ] steps the strata in model order and [ wraps from the first to the last", () => {
    const scene = securityScene();
    setRun("security", scene);
    renderRun();
    const labels = scene.strata.map((n) => n.label);
    expect(labels.length).toBeGreaterThanOrEqual(3);
    expect(new Set(labels).size).toBe(labels.length);
    for (let i = 0; i < 3; i++) {
      press("]");
      expect(inspected()).toBe(labels[i]);
    }
    const last = labels.length - 1;
    press("]");
    expect(inspected()).toBe(labels[(3 % labels.length)]);
    for (let i = 0; i < labels.length && inspected() !== labels[0]; i++) press("]");
    expect(inspected()).toBe(labels[0]);
    press("[");
    expect(inspected()).toBe(labels[last]);
    press("[");
    expect(inspected()).toBe(labels[last - 1]);
  });

  it("hud keys 2: L shows the List view and M flips reduced motion", () => {
    setRun("security", securityScene());
    renderRun();
    const slot = screen.getByTestId("walls-slot");
    const motion = screen.getByRole("button", { name: C.REDUCED_MOTION });
    expect(slot.getAttribute("data-list-view")).toBe("false");
    press("L");
    expect(slot.getAttribute("data-list-view")).toBe("true");
    press("l");
    expect(slot.getAttribute("data-list-view")).toBe("false");
    const was = motion.getAttribute("aria-pressed");
    press("M");
    expect(motion.getAttribute("aria-pressed")).not.toBe(was);
    press("m");
    expect(motion.getAttribute("aria-pressed")).toBe(was);
  });

  it("hud keys 3: ? opens the help with a name, Esc closes it, focus returns to the opener and the route stays", async () => {
    setRun("security", securityScene());
    renderRun();
    const user = userEvent.setup();
    const opener = screen.getByRole("button", { name: C.LIST_VIEW });
    const showModal = vi.spyOn(HTMLDialogElement.prototype, "showModal");
    opener.focus();
    await user.keyboard("?");
    const dialog = screen.getByRole("dialog", { name: P.helpTitle });
    expect(showModal).toHaveBeenCalledTimes(1);
    expect(dialog.hasAttribute("open")).toBe(true);
    expect(within(dialog).getByText(P.keysApprovals)).toBeTruthy();
    expect(within(dialog).getByText(P.keysStep)).toBeTruthy();
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(opener);
    expect(screen.getByTestId("walls-inspector")).toBeTruthy();
    expect(screen.queryByTestId("walls-run-state")).toBeTruthy();
  });

  it("hud keys 4: a field swallows ], L and M, and an open help swallows L", async () => {
    setRun("security", securityScene());
    renderRun();
    const slot = screen.getByTestId("walls-slot");
    const motion = screen.getByRole("button", { name: C.REDUCED_MOTION });
    const was = motion.getAttribute("aria-pressed");
    const input = document.body.appendChild(document.createElement("input"));
    input.focus();
    for (const k of ["]", "L", "M"]) press(k, input);
    expect(inspected()).toBeNull();
    expect(slot.getAttribute("data-list-view")).toBe("false");
    expect(motion.getAttribute("aria-pressed")).toBe(was);
    input.remove();

    const user = userEvent.setup();
    screen.getByRole("button", { name: C.LIST_VIEW }).focus();
    await user.keyboard("?");
    const dialog = screen.getByRole("dialog", { name: P.helpTitle });
    await user.keyboard("L");
    press("L", dialog);
    press("M", dialog);
    expect(slot.getAttribute("data-list-view")).toBe("false");
    expect(motion.getAttribute("aria-pressed")).toBe(was);
  });

  it("hud keys 5: the unit HUD and legend carry no red or amber class", () => {
    setRun("unit", unitScene());
    const { container } = renderRun();
    expect(container.querySelectorAll('[class*="danger"],[class*="warning"]')).toHaveLength(0);
  });

  it("hud keys 6: on a security run, red and amber, glyphs included, sit inside a refused or held row", () => {
    setRun("security", securityScene());
    const { container } = renderRun();
    const hits = [...container.querySelectorAll('[class*="danger"],[class*="warning"]')];
    expect(hits.length).toBeGreaterThan(0);
    expect(hits.some((el) => el.tagName.toLowerCase() === "svg")).toBe(true);
    const unclassified = container.querySelector('[data-traffic="unclassified"] path');
    expect(unclassified?.getAttribute("d")).toBe("M3 6h18");
    for (const el of hits) {
      const traffic = el.closest("[data-traffic]")?.getAttribute("data-traffic");
      expect(["refused", "held"], el.outerHTML).toContain(traffic);
    }
  });
});
