/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Ultra pick reaches the run's canvas and the org city's. Each canvas is replaced by a stub that shows the quality
// it was given, and the browser is given a WebGL 2 context before the screen first asks for one.
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsTopology } from "../../../lib/api/walls-view";
import { aheadByHours } from "../../../lib/test-clock";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { buildOrgModel } from "./org-model";
import { buildRunModel, withBase } from "./walls-model";
import { createImpactQueue, type WallsOrgStore, type WallsRunStore } from "./walls-store";
import { WallsScreen } from "./walls-screen";

const store = vi.hoisted(() => ({ run: null as unknown, org: { model: null, status: { kind: "loading" }, error: null } as unknown }));
vi.mock("./walls-store", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./walls-store")>()),
  useWallsRun: () => store.run,
  useWallsOrg: () => store.org,
  useWallsOrgStream: () => ({ live: null, liveRef: { current: {} }, marksRef: { current: [] }, onBeatRef: { current: null }, baseCurrent: true }),
}));
vi.mock("./canvas/run-scene", () => ({
  default: ({ quality }: { quality: string }) => <div data-testid="run-canvas" data-quality={quality} />,
}));
vi.mock("./canvas/citadel-scene", () => ({
  default: ({ quality }: { quality: string }) => <div data-testid="citadel-canvas" data-quality={quality} />,
}));

const RUN = "r1";

const body = (): RunWalls => ({
  run: { id: RUN, state: "FAILED", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: aheadByHours(-26) },
  projection: "security",
  layers: [{ layer: "member", knobs: ["allowed_domains"] }],
  paths: [{ entry: "api.example.com", kind: "host" }],
  struck: [],
  grants: [],
  holds: [],
  doors: [],
  counters: { allowed: 4, refused: 1, guest: 0, held: 0, fault: 0, fidelity: 0, tool_rule: 0, unclassified: 0, control: 0, config: 0, late: 0 },
});

let getContext: ReturnType<typeof vi.spyOn>;
beforeAll(() => {
  getContext = vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue({} as unknown as RenderingContext);
});
afterAll(() => getContext.mockRestore());
afterEach(cleanup);

describe("walls screen: the Ultra quality", () => {
  it("gives the run's canvas quality ultra once the viewer picks Ultra", async () => {
    const b = body();
    store.run = {
      projection: "security",
      sceneKey: `security:${RUN}`,
      status: { kind: "ready" },
      scene: withBase(buildRunModel(b), b.counters, false),
      live: "open",
      impactsRef: { current: createImpactQueue() },
    } satisfies WallsRunStore;
    render(
      <MemoryRouter initialEntries={[`/admin/walls/runs/${RUN}`]}>
        <Routes>
          <Route path="/admin/walls/runs/:id" element={<WallsScreen />} />
        </Routes>
      </MemoryRouter>,
    );
    expect((await screen.findByTestId("run-canvas")).getAttribute("data-quality")).toBe("high");
    const ultra = screen.getByRole("radio", { name: P.qualityUltra });
    fireEvent.click(ultra);
    expect(ultra.getAttribute("aria-checked")).toBe("true");
    expect(screen.getByRole("radio", { name: C.QUALITY_HIGH }).getAttribute("aria-checked")).toBe("false");
    expect(screen.getByTestId("run-canvas").getAttribute("data-quality")).toBe("ultra");
  });

  it("gives the org city's canvas quality ultra once the viewer picks Ultra", async () => {
    const topo: WallsTopology = {
      as_of: aheadByHours(-1),
      scope: "org",
      window_sec: 900,
      units: [{ id: "u1", name: "Payments", depth: 0, egress_mode: "allowlist" }],
      runs: { items: [{ id: RUN, unit_id: "u1", state: "RUNNING", confinement_class: "CC2", placement: "remote", created_by: "dev@example.com", created_at: aheadByHours(-2), owner_kind: "org" }] },
      hosts: [],
      edges: {},
    };
    store.org = { model: buildOrgModel(topo, topo.runs.items, "security", "machine"), status: { kind: "ready" }, error: null, stale: false } satisfies WallsOrgStore;
    render(
      <MemoryRouter initialEntries={["/admin/walls"]}>
        <Routes>
          <Route path="/admin/walls" element={<WallsScreen />} />
        </Routes>
      </MemoryRouter>,
    );
    expect((await screen.findByTestId("citadel-canvas")).getAttribute("data-quality")).toBe("high");
    const ultra = screen.getByRole("radio", { name: P.qualityUltra });
    fireEvent.click(ultra);
    expect(ultra.getAttribute("aria-checked")).toBe("true");
    expect(screen.getByTestId("citadel-canvas").getAttribute("data-quality")).toBe("ultra");
  });
});
