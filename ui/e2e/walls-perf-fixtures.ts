/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The walls fixtures at the scale caps: the security run at 500 paths and a 5000-run org, answered over the same routes
// as mockWalls. Not a test file, so a spec may import it.
import type { Page } from "@playwright/test";
import { scaleFrame, scaleIds, scaleRunWalls, scaleTopology } from "../src/app/components/screens/walls/fixtures/scale";
import { mockWalls } from "./walls-fixtures";

/** One stream body: a long retry so the browser's EventSource waits, and one scale frame. */
function streamBody(runId: string): string {
  return `retry: 600000\n\nid: n.1\nevent: frame\ndata: ${JSON.stringify(scaleFrame(0, [runId]))}\n\n`;
}

/** The run id the page opens: the security body's run, or run 0 of the topology for the unit projection. */
export function perfRunId(projection: "security" | "unit"): string {
  const ids = scaleIds();
  return projection === "security" ? ids.runId : ids.unitRunId;
}

/** mockWalls first, then routes that win over it and answer from the scale fixtures. */
export async function mockWallsPerf(page: Page, { projection }: { projection: "security" | "unit" }): Promise<void> {
  const runId = perfRunId(projection);
  await mockWalls(page, { projection, runId });
  const topo = scaleTopology();
  const stream = (route: { fulfill(o: { status: number; headers: Record<string, string>; body: string }): Promise<void> }) =>
    route.fulfill({ status: 200, headers: { "content-type": "text/event-stream", "cache-control": "no-cache" }, body: streamBody(runId) });
  await page.route(/\/api\/v1\/runs\/[^/]+\/walls(\?|$)/, (route) => route.fulfill({ json: scaleRunWalls() }));
  await page.route(/\/api\/v1\/walls\/topology(\?|$)/, (route) => {
    const cursor = new URL(route.request().url()).searchParams.get("cursor");
    const k = cursor ? Number(cursor.replace(/^c/, "")) : 1;
    return route.fulfill({ json: k <= 1 ? topo.first : topo.pages[k - 2] });
  });
  await page.route(/\/api\/v1\/runs\/[^/]+\/walls\/stream(\?|$)/, stream);
  await page.route(/\/api\/v1\/walls\/stream(\?|$)/, stream);
}
