/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { expect, gotoConsole, navToRoute, test } from "./fixtures";
import { WALLS_VIEW as C } from "../src/app/components/wardyn/copy/walls-view";
import { mockWallsPerf, perfRunId } from "./walls-perf-fixtures";

// The run scene at the scale caps, on the software GL the CI runner has: the canvas draws, its draw calls stay in
// budget at Low and High, and no context is lost. It never asserts a frame rate: that is the GPU pass's.

test.describe.configure({ timeout: 180_000 });

const FIRST_CALLS_MS = 30_000;

// Counts webglcontextlost events from before the first script runs.
async function countContextLoss(page: Page): Promise<() => Promise<number>> {
  await page.addInitScript(() => {
    (window as unknown as { __perfLost: number }).__perfLost = 0;
    window.addEventListener("webglcontextlost", () => void ((window as unknown as { __perfLost: number }).__perfLost += 1), true);
  });
  return () => page.evaluate(() => (window as unknown as { __perfLost: number }).__perfLost);
}

const callsOf = (slot: Locator): Promise<number> =>
  slot.evaluate((root) => Number(root.querySelector("[data-walls-calls]")?.getAttribute("data-walls-calls") ?? 0));

async function expectCalls(slot: Locator, above: number): Promise<void> {
  await expect.poll(() => callsOf(slot), { timeout: FIRST_CALLS_MS }).toBeGreaterThan(above);
  expect(await callsOf(slot)).toBeLessThanOrEqual(150);
}

async function runSteps(page: Page, projection: "security" | "unit"): Promise<void> {
  const lost = await countContextLoss(page);
  await mockWallsPerf(page, { projection });
  await gotoConsole(page, "admin");
  const started = Date.now();
  await navToRoute(page, `/admin/walls/runs/${perfRunId(projection)}`);
  const slot = page.getByTestId("walls-slot");
  const canvas = slot.locator("canvas");
  await expect(canvas).toBeVisible();

  // A quality click is the viewer's own pick, so no automatic drop follows it.
  await page.getByRole("radio", { name: C.QUALITY_LOW, exact: true }).click();
  await page.locator("[data-walls-labels]").evaluate((el) => {
    (el as HTMLElement).style.visibility = "hidden";
  });
  await expectCalls(slot, 0);
  test.info().annotations.push({ type: "first-calls-ms", description: String(Date.now() - started) });
  const a = await slot.screenshot();
  await canvas.evaluate((el) => {
    (el as HTMLElement).style.visibility = "hidden";
  });
  const b = await slot.screenshot();
  expect(a.equals(b), "the canvas drew nothing").toBe(false);
  await canvas.evaluate((el) => {
    (el as HTMLElement).style.visibility = "";
  });

  await page.getByRole("radio", { name: C.QUALITY_HIGH, exact: true }).click();
  await expectCalls(slot, 14);
  expect(await lost(), "WebGL contexts lost").toBe(0);
}

test.describe("walls: the run scene at scale", () => {
  test("perf e2e 1: the security run at 500 paths draws within its call budget", async ({ page }) => {
    await runSteps(page, "security");
  });

  test("perf e2e 2: the unit run at 8 hosts draws within its call budget, with no red or amber", async ({ page }) => {
    await runSteps(page, "unit");
    await expect(page.getByRole("main").locator('[class*="danger"],[class*="warning"]')).toHaveCount(0);
  });
});
