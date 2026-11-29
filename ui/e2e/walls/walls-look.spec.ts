/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Page } from "@playwright/test";
import { expect, gotoConsole, navToRoute, test } from "../fixtures";
import { WALLS_VIEW as C } from "../../src/app/components/wardyn/copy/walls-view";
import { WALLS_RUN_ID, mockWalls } from "../walls-fixtures";

// Pixel stills of the run scene, against baselines kept outside the repository (look.config.ts). Time is frozen
// by reduced motion, so each frame is still.

test.skip(!process.env.WARDYN_WALLS_BASELINES, "local baselines only");
test.use({ viewport: { width: 1440, height: 900 }, contextOptions: { reducedMotion: "reduce" } });

const RUN_PATH = `/admin/walls/runs/${WALLS_RUN_ID}`;

async function ready(page: Page, tier: "high" | "low", above: number): Promise<void> {
  const slot = page.getByTestId("walls-slot");
  await expect(slot.locator("canvas")).toBeVisible();
  await page.getByRole("radio", { name: tier === "high" ? C.QUALITY_HIGH : C.QUALITY_LOW, exact: true }).click();
  await expect
    .poll(
      () =>
        slot.evaluate((root, want) => {
          const el = root.querySelector("[data-walls-calls]");
          const calls = el?.getAttribute("data-walls-calls") ?? null;
          return calls !== null && el?.getAttribute("data-walls-calls-quality") === want ? Number(calls) : -1;
        }, tier),
      { timeout: 15_000 },
    )
    .toBeGreaterThan(above);
}

test.describe("walls: look stills", () => {
  test("s4 security at High", async ({ page }) => {
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await ready(page, "high", 14);
    await expect(page.getByTestId("walls-slot")).toHaveScreenshot("s4-security-high.png", { maxDiffPixelRatio: 0.01 });
  });

  test("s4 unit at High", async ({ page }) => {
    await gotoConsole(page, "admin");
    await mockWalls(page, { projection: "unit", runId: WALLS_RUN_ID });
    await page.goto(RUN_PATH);
    await ready(page, "high", 14);
    await expect(page.getByTestId("walls-slot")).toHaveScreenshot("s4-unit-high.png", { maxDiffPixelRatio: 0.01 });
  });

  test("s4 security at Low", async ({ page }) => {
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await ready(page, "low", 0);
    await expect(page.getByTestId("walls-slot")).toHaveScreenshot("s4-security-low.png", { maxDiffPixelRatio: 0.01 });
  });
});
