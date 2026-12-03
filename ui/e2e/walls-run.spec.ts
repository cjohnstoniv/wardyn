/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator } from "@playwright/test";
import { expect, gotoConsole, navToRoute, test } from "./fixtures";
import { WALLS_VIEW as C } from "../src/app/components/wardyn/copy/walls-view";
import { type BudgetCheck, type CallSample, type DrawTier, budgetStep, sampleInBudget } from "../src/app/components/screens/walls/canvas/draw-calls";
import { WALLS_LIST_RUN_IDS, WALLS_PATH_HOSTS, WALLS_RUN_ID, mockWalls, recordRequests } from "./walls-fixtures";

// The Walls view's run scene and list against fixed walls bodies: the canvas draws (its pixels differ from the slot
// with the canvas hidden), its draw calls stay in budget at Low and High, the 2D tables hold every path, the unit
// admin never reads the run's walls route and sees no red or amber, and the list opens a run. The shared fixture
// fails a test on any CSP violation or page error.

const RUN_PATH = `/admin/walls/runs/${WALLS_RUN_ID}`;

// The scene's latest draw-call sample and the tier that drew it, both attributes read in one browser call so a frame
// between two reads can never pair one tier's count with the other's label. A tier change starts a fresh sample, so
// waiting for one tagged with the tier under test never reads the last tier's frames.
function sampleOf(slot: Locator): Promise<CallSample | null> {
  return slot.evaluate((root): CallSample | null => {
    const el = root.querySelector("[data-walls-calls]");
    const calls = el?.getAttribute("data-walls-calls") ?? null;
    const quality = el?.getAttribute("data-walls-calls-quality");
    return calls === null || (quality !== "high" && quality !== "low") ? null : { calls: Number(calls), quality };
  });
}

// Reads one sample per poll until budgetStep decides, then holds that same sample to the budget: a sample of the
// tier under test over `atMost` fails at once rather than being waited out.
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

test.describe("walls: the run scene", () => {
  test("the security run draws, keeps its draw calls in budget at Low and High, and names its sources", async ({ page }) => {
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    const slot = page.getByTestId("walls-slot");
    const canvas = slot.locator("canvas");
    await expect(canvas).toBeVisible();

    // A quality click is the viewer's own pick, so no automatic drop follows it.
    await page.getByRole("radio", { name: C.QUALITY_LOW, exact: true }).click();
    await page.locator("[data-walls-labels]").evaluate((el) => {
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

    await page.getByRole("radio", { name: C.QUALITY_HIGH, exact: true }).click();
    await expectSampleInBudget(slot, "high", 14, 150);

    await slot.focus();
    await page.keyboard.press("Tab");
    await expect(page.getByTestId("walls-inspector")).toContainText("Source:");
  });

  test("2D parity: every path host in the fixture is a table row", async ({ page }) => {
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await page.getByRole("radio", { name: C.QUALITY_2D, exact: true }).click();
    const slot = page.getByTestId("walls-slot");
    await expect(slot.locator("canvas")).toHaveCount(0);
    for (const host of WALLS_PATH_HOSTS) await expect(slot.locator(`tr[data-node="path:${host}"]`), host).toHaveCount(1);
  });

  test("a unit admin never reads the run's walls route, sees no red or amber, and sees the org exit", async ({ page }) => {
    await gotoConsole(page, "admin");
    await mockWalls(page, { projection: "unit" });
    const rec = recordRequests(page);
    // A full load, so /me is read again as the unit admin's.
    await page.goto(RUN_PATH);
    await expect(page.getByTestId("walls-slot")).toBeVisible();
    await expect(page.getByText(C.ORG_EXIT, { exact: true }).first()).toBeVisible();
    // The Walls view is everything in <main>: the live line, the HUD, the scene and its side panels (it portals
    // nothing). The shell around it, its host banners and the nav's count badges, is not the Walls view.
    await expect(page.getByRole("main").locator('[class*="danger"],[class*="warning"]')).toHaveCount(0);
    rec.stop();
    const routeB = rec.requests.filter((u) => /\/runs\/[^/]+\/walls$/.test(new URL(u).pathname));
    expect(routeB, "the unit admin read GET /runs/{id}/walls").toEqual([]);
  });
});

test.describe("walls: the list view", () => {
  test("lists the fixture's runs, and a row opens its run", async ({ page }) => {
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, "/admin/walls");
    // The org stop opens first; the run list is one click away.
    await page.getByRole("button", { name: C.LIST_VIEW, exact: true }).click();
    const rows = page.locator('tr[data-row="run"]');
    await expect(rows).toHaveCount(WALLS_LIST_RUN_IDS.length);
    await rows.locator(`a[href$="/admin/walls/runs/${WALLS_RUN_ID}"]`).click();
    await expect(page).toHaveURL(new RegExp(`/admin/walls/runs/${WALLS_RUN_ID}$`));
    await expect(page.getByTestId("walls-slot")).toBeVisible();
  });
});
