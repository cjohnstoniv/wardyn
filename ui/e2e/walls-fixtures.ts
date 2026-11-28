/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Walls view fixtures for the walls specs: every walls route answered from fixed bodies, the unit admin's /me, and a
// recorder of requests and workers. Not a test file, so both specs may import it.
import type { Page, Request } from "@playwright/test";
import type { RunWalls, WallsCounters, WallsFrame, WallsRunItem, WallsTopology, WallsUnitCounters } from "../src/app/lib/api/walls-view";

export const WALLS_RUN_ID = "11111111-2222-3333-4444-555555555555";
const OTHER_RUN_ID = "66666666-7777-8888-9999-000000000000";
export const WALLS_UNIT = { unit_id: "aaaaaaaa-0000-0000-0000-000000000001", unit_name: "Payments" };

/** The security run's path hosts: each is a row of the 2D tables. */
export const WALLS_PATH_HOSTS = ["api.github.com", "registry.npmjs.org", "git.corp.example"];
/** The unit run's hosts, from its topology edges. */
export const WALLS_UNIT_HOSTS = ["a.example", "b.example"];

const fullCounters = (): WallsCounters => ({
  allowed: 12,
  refused: 3,
  guest: 0,
  held: 1,
  fault: 1,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 1,
  control: 0,
  config: 0,
  late: 0,
});
const unitCounters = (): WallsUnitCounters => ({ allowed: 12, refused: 3, guest: 0, held: 1, fault: 1, fidelity: 0, unclassified: 1 });

const item = (id: string, o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id,
  unit_id: WALLS_UNIT.unit_id,
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: new Date(Date.now() - 600_000).toISOString(),
  ...o,
});

function runBody(): RunWalls {
  return {
    run: item(WALLS_RUN_ID, { egress: "allowlist", counters: fullCounters() }),
    projection: "security",
    layers: [
      { layer: "unit", name: "Payments", knobs: ["allowed_domains"] },
      { layer: "restriction", name: "No paste sites", knobs: ["denied_domains"], locked: ["allow_all_egress"] },
    ],
    paths: WALLS_PATH_HOSTS.map((entry) => ({ entry, kind: "host" as const })),
    struck: [{ entry: "pastebin.example", field: "allowed_domains", cause: "narrowed", removed_by: { layer: "restriction", name: "No paste sites", verified: true } }],
    exits: [
      { path: "api.github.com", route: "upstream", gate: "up1", hairpin: false },
      { path: "registry.npmjs.org", route: "direct", gate: "direct", hairpin: false },
      { path: "git.corp.example", route: "internal", gate: "up1", inner: "forge", hairpin: true },
    ],
    gates: [
      { id: "direct", kind: "direct", ordinal: 0, source: "site" },
      { id: "up1", kind: "upstream", ordinal: 1, source: "site" },
    ],
    inner: [{ id: "forge", kind: "internal_host", label: "git.corp.example" }],
    grants: [],
    holds: [{ id: "ap-1", kind: "egress", requested_at: new Date(Date.now() - 60_000).toISOString() }],
    doors: [],
    counters: fullCounters(),
  };
}

function topology(projection: "security" | "unit"): WallsTopology {
  const unit = projection === "unit";
  const counters = unit ? unitCounters() : fullCounters();
  return {
    as_of: new Date().toISOString(),
    scope: unit ? "unit_subtree" : "org",
    window_sec: 900,
    units: [{ id: WALLS_UNIT.unit_id, name: WALLS_UNIT.unit_name, depth: 0, egress_mode: "allowlist" }],
    runs: { items: [item(WALLS_RUN_ID, { counters }), item(OTHER_RUN_ID, { state: "SUCCEEDED", counters })] },
    hosts: [],
    edges: { run_host: WALLS_UNIT_HOSTS.map((host) => ({ run_id: WALLS_RUN_ID, host, port: 443, counters })) },
  };
}

/** The run ids the list fixture holds. */
export const WALLS_LIST_RUN_IDS = [WALLS_RUN_ID, OTHER_RUN_ID];

// One beat: allowed traffic, and one refused and one held decision at the door.
function frame(runId: string, projection: "security" | "unit"): WallsFrame {
  return {
    t: new Date().toISOString(),
    window_ms: 1000,
    runs: [
      {
        run_id: runId,
        counters: projection === "unit" ? { ...unitCounters(), allowed: 5 } : { ...fullCounters(), allowed: 5 },
        hosts: projection === "unit" ? [{ host: "a.example", port: 443, count: 5 }] : [],
        samples: [
          { id: "s-1", class: "refused", host: "pastebin.example", port: 443 },
          { id: "s-2", class: "held", host: "api.github.com", port: 443 },
        ],
      },
    ],
  };
}

/**
 * Answers every walls call for one run from fixed bodies, and for a unit admin also /me, with the unit their run
 * belongs to. The stream answers a long retry and one frame, so the browser's EventSource waits instead of spinning.
 */
export async function mockWalls(page: Page, { projection, runId = WALLS_RUN_ID }: { projection: "security" | "unit"; runId?: string }): Promise<void> {
  await page.route(/\/api\/v1\/walls\/topology(\?|$)/, (route) => route.fulfill({ json: topology(projection) }));
  await page.route(/\/api\/v1\/runs\/[^/]+\/walls(\?|$)/, (route) => route.fulfill({ json: runBody() }));
  await page.route(/\/api\/v1\/runs\/[^/]+\/walls\/stream(\?|$)/, (route) =>
    route.fulfill({
      status: 200,
      headers: { "content-type": "text/event-stream", "cache-control": "no-cache" },
      body: `retry: 600000\n\nid: n.1\nevent: frame\ndata: ${JSON.stringify(frame(runId, projection))}\n\n`,
    }),
  );
  if (projection === "unit") {
    let base: Record<string, unknown> | null = null;
    await page.route("**/api/v1/me", async (route) => {
      base ??= (await (await route.fetch()).json()) as Record<string, unknown>;
      await route.fulfill({ json: { ...base, role: "admin", operator: false, security_operator: false, unit_admin_of: [WALLS_UNIT] } });
    });
  }
}

/** Records every request URL and counts workers from now until `stop()`. */
export function recordRequests(page: Page): { requests: string[]; workers: () => number; stop: () => void } {
  const requests: string[] = [];
  const onRequest = (request: Request) => requests.push(request.url());
  let workers = 0;
  page.on("request", onRequest);
  page.on("worker", () => {
    workers += 1;
  });
  return { requests, workers: () => workers, stop: () => page.off("request", onRequest) };
}
