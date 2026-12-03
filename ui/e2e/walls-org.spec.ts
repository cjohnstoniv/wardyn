/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { expect, gotoConsole, navToRoute, test } from "./fixtures";
import { WALLS_CITADEL as C } from "../src/app/components/wardyn/copy/walls-citadel";
import { WALLS_VIEW as V } from "../src/app/components/wardyn/copy/walls-view";
import { type BudgetCheck, type CallSample, type DrawTier, budgetStep, sampleInBudget } from "../src/app/components/screens/walls/canvas/draw-calls";
import { WALLS_RUN_ID, recordRequests } from "./walls-fixtures";
import { ORG_BUILDING_LABELS, ORG_FLY_RUN_ID, ORG_NEXT_CURSOR, ORG_POOLS, ORG_RUNNERS, ORG_SECURITY_ONLY_NAMES, ORG_TOPOLOGY_PATH, mockWallsOrg } from "./walls-org-fixtures";

// The Walls view's organisation stop against fixed walls bodies: the city draws (its pixels differ from the slot with
// the canvas hidden), its draw calls stay in budget at Low and High, the topology is read in two pages, the Building
// stop, the pool highlight and the fly-in work, and a unit admin sees no red, amber or runner name. The 2D tier, the
// key and the phone layout hold. A building's label is in the overlay and in the `sr-only` table, so every locator
// is scoped to the overlay, the inspector, the crumb, the search hits or the table.

// The scene's latest draw-call sample and the tier that drew it, both attributes read in one browser call so a frame
// between two reads can never pair one tier's count with the other's label. The same reading as walls-run.spec.ts.
function sampleOf(slot: Locator): Promise<CallSample | null> {
  return slot.evaluate((root): CallSample | null => {
    const el = root.querySelector("[data-walls-calls]");
    const calls = el?.getAttribute("data-walls-calls") ?? null;
    const quality = el?.getAttribute("data-walls-calls-quality");
    return calls === null || (quality !== "high" && quality !== "low") ? null : { calls: Number(calls), quality };
  });
}

// Reads one sample per poll until budgetStep decides, then holds that same sample to the budget.
async function expectSampleInBudget(slot: Locator, quality: DrawTier, above: number, atMost: number): Promise<void> {
  let c: BudgetCheck = { verdict: "wait", sample: null };
  await expect
    .poll(
      async () => {
        c = budgetStep(c, await sampleOf(slot), quality, above, atMost);
        return c.verdict;
      },
      { timeout: 10_000 },
    )
    .not.toBe("wait");
  const msg = `draw calls at ${quality}: ${JSON.stringify(c)}`;
  expect(c.verdict, msg).toBe("pass");
  expect(sampleInBudget(c.sample, quality, above, atMost), msg).toBe(true);
}

const pickQuality = (page: Page, name: string): Promise<void> => page.getByRole("radio", { name, exact: true }).click();
const inspector = (page: Page): Locator => page.getByTestId("walls-inspector");
const crumb = (page: Page): Locator => page.getByRole("navigation", { name: C.CRUMB_NAV });
const table = (page: Page): Locator => page.getByRole("region", { name: C.TABLE_ORG });

// Signs in as the security tier, opens the org stop and waits for its canvas. A quality click is the viewer's own
// pick, so no automatic drop follows it.
async function openOrg(page: Page): Promise<Locator> {
  await mockWallsOrg(page, { projection: "security" });
  await gotoConsole(page, "admin");
  await navToRoute(page, "/admin/walls");
  const slot = page.getByTestId("walls-slot");
  await expect(slot.locator("canvas")).toBeVisible();
  return slot;
}

// Types a search and returns the hits' list.
async function search(page: Page, query: string): Promise<Locator> {
  await page.getByRole("searchbox", { name: C.SEARCH_PLACEHOLDER }).fill(query);
  return page.getByRole("list", { name: C.SEARCH_PLACEHOLDER });
}

test.describe("walls: the organisation stop", () => {
  test("the city draws, keeps its draw calls in budget at Low and High, and reads the topology in two pages", async ({ page }) => {
    const rec = recordRequests(page);
    const slot = await openOrg(page);
    const canvas = slot.locator("canvas");
    await pickQuality(page, V.QUALITY_LOW);
    await slot.locator("[data-walls-labels]").evaluate((el) => {
      (el as HTMLElement).style.visibility = "hidden";
    });
    await expectSampleInBudget(slot, "low", 0, 150);
    const a = await slot.screenshot();
    await canvas.evaluate((el) => {
      (el as HTMLElement).style.visibility = "hidden";
    });
    const b = await slot.screenshot();
    // Undrawn pixels are transparent over the slot's background, so a canvas that drew nothing would give a === b.
    expect(a.equals(b), "the canvas drew nothing").toBe(false);
    await canvas.evaluate((el) => {
      (el as HTMLElement).style.visibility = "";
    });

    await pickQuality(page, V.QUALITY_HIGH);
    await expectSampleInBudget(slot, "high", 14, 150);

    rec.stop();
    // The first two reads are page 1 and then its continuation; later reads are the key's own interval.
    const reads = rec.requests.map((u) => new URL(u)).filter((u) => u.pathname === ORG_TOPOLOGY_PATH);
    expect(reads.length, "topology reads").toBeGreaterThanOrEqual(2);
    expect(reads[0].searchParams.get("cursor"), "the first read is page 1").toBeNull();
    expect(reads[1].searchParams.get("cursor"), "the second read is the continuation").toBe(ORG_NEXT_CURSOR);
  });

  test("a building: search hit opens the Building stop, and Esc returns to the organisation", async ({ page }) => {
    await openOrg(page);
    await pickQuality(page, V.QUALITY_LOW);
    const name = ORG_RUNNERS.east.name;
    const hits = await search(page, `building:${name}`);
    await hits.getByRole("button", { name, exact: true }).click();
    await expect(inspector(page)).toContainText(C.WHAT_BUILDING);
    await expect(crumb(page)).toContainText(name);
    await page.keyboard.press("Escape");
    await expect(crumb(page)).not.toContainText(name);
    await expect(crumb(page)).toContainText(C.CRUMB_ORG);
  });

  test("the pool picker highlights the shared pool, which spans two machines", async ({ page }) => {
    await openOrg(page);
    await pickQuality(page, V.QUALITY_LOW);
    await page.getByRole("combobox", { name: C.POOL_PICKER, exact: true }).selectOption({ label: ORG_POOLS.shared.name });
    const row = inspector(page).locator("dl > div").filter({ hasText: C.F_SPANS });
    await expect(row).toContainText(C.F_SPANS_VALUE(2, "").trim());
  });

  test("a run: search hit and Fly in reach the run scene under reduced motion", async ({ page }) => {
    // Set before the stop mounts: the stop reads the preference once.
    await page.emulateMedia({ reducedMotion: "reduce" });
    await openOrg(page);
    await pickQuality(page, V.QUALITY_LOW);
    const hits = await search(page, `run:${ORG_FLY_RUN_ID.slice(0, 8)}`);
    await hits.getByRole("button").first().click();
    await inspector(page).getByRole("button", { name: C.FLY_IN, exact: true }).click();
    // Not toHaveURL: each of its polls runs in the page, and the run scene's first frames hold the page's thread for
    // seconds under software GL, so a poll that falls after the arrival can miss a URL that has long changed. This reads
    // the browser's own record of the URL.
    await page.waitForURL(new RegExp(`/admin/walls/runs/${WALLS_RUN_ID}$`), { timeout: 5_000, waitUntil: "commit" });
  });

  test("a unit admin sees no red or amber, no runner or pool name, the org exit, and never reads a run's walls route", async ({ page }) => {
    await gotoConsole(page, "admin");
    await mockWallsOrg(page, { projection: "unit" });
    const rec = recordRequests(page);
    // A full load, so /me is read again as the unit admin's.
    await page.goto("/admin/walls");
    await expect(page.getByTestId("walls-slot").locator("canvas")).toBeVisible();
    await pickQuality(page, V.QUALITY_LOW);
    // The city's own words: the first machine, and the one exit past the wall. They are in the table, which sits
    // `sr-only` under the canvas.
    await expect(table(page).getByText(C.MACHINE(1), { exact: true }).first()).toBeAttached();
    await expect(table(page).getByText(V.ORG_EXIT, { exact: true }).first()).toBeAttached();
    // Everything in <main> is the Walls view; the shell around it, its host banners and the nav's count badges, is not.
    const main = page.getByRole("main");
    await expect(main.locator('[class*="danger"],[class*="warning"]')).toHaveCount(0);
    for (const name of ORG_SECURITY_ONLY_NAMES) await expect(main, name).not.toContainText(name);
    rec.stop();
    const routeB = rec.requests.filter((u) => /\/runs\/[^/]+\/walls$/.test(new URL(u).pathname));
    expect(routeB, "the unit admin read GET /runs/{id}/walls").toEqual([]);
  });

  test("2D: every building label is a table row, and the idle runner is listed", async ({ page }) => {
    await openOrg(page);
    await pickQuality(page, V.QUALITY_2D);
    await expect(page.getByTestId("walls-slot").locator("canvas")).toHaveCount(0);
    const buildings = table(page).locator('tr[data-citadel-row="building"]');
    await expect(buildings).toHaveCount(ORG_BUILDING_LABELS.length);
    for (const label of ORG_BUILDING_LABELS) await expect(buildings.filter({ hasText: label }), label).toHaveCount(1);
    await expect(table(page).locator('tr[data-citadel-row="idle"]').filter({ hasText: `${C.F_IDLE_MACHINES}: ${ORG_RUNNERS.idle.name}` })).toHaveCount(1);
  });

  test("a failed refresh after a read keeps the last numbers and marks them stale until a read succeeds", async ({ page }) => {
    // The base read repeats on a 30 s interval; the fake clock jumps to it, and time still flows on its own.
    await page.clock.install();
    await mockWallsOrg(page, { projection: "security" });
    let failing = false;
    await page.route(/\/api\/v1\/walls\/topology(\?|$)/, (route) => (failing ? route.fulfill({ status: 500, json: { error: "boom" } }) : route.fallback()));
    await gotoConsole(page, "admin");
    await navToRoute(page, "/admin/walls");
    await pickQuality(page, V.QUALITY_2D);
    const buildings = table(page).locator('tr[data-citadel-row="building"]');
    await expect(buildings).toHaveCount(ORG_BUILDING_LABELS.length);
    await expect(page.getByText(V.COUNTS_STALE)).toHaveCount(0);
    const before = await buildings.allTextContents();

    failing = true;
    await page.clock.fastForward(31_000);
    await expect(page.getByText(V.COUNTS_STALE)).toBeVisible();
    expect(await buildings.allTextContents(), "the last numbers stay").toEqual(before);

    failing = false;
    await page.clock.fastForward(31_000);
    await expect(page.getByText(V.COUNTS_STALE)).toHaveCount(0);
    expect(await buildings.allTextContents()).toEqual(before);
  });

  test("the key shows on a first visit, hides on Hide key, and stays hidden after a reload", async ({ page }) => {
    await openOrg(page);
    const key = page.getByTestId("walls-key");
    await expect(key).toBeVisible();
    await page.getByRole("button", { name: C.KEY_HIDE, exact: true }).click();
    await expect(key).toHaveCount(0);
    await page.reload();
    // The HUD is up once the slot is.
    await expect(page.getByTestId("walls-slot")).toBeVisible();
    await expect(key).toHaveCount(0);
  });

  test("on a phone the panel sheet has its three tabs and its grip", async ({ page }) => {
    await openOrg(page);
    // The console's own sidebar needs the desktop width to sign in, so the viewport narrows after the stop is up.
    await page.setViewportSize({ width: 390, height: 844 });
    for (const name of [V.INSPECTOR, V.COUNTERS, C.KEY_TAB]) await expect(page.getByRole("tab", { name, exact: true }), name).toBeVisible();
    await expect(page.getByRole("button", { name: C.SHEET_GRIP })).toBeVisible();
  });
});
