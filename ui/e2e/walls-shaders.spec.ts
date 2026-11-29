/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { expect, gotoConsole, navToRoute, test } from "./fixtures";
import { WALLS_VIEW as C } from "../src/app/components/wardyn/copy/walls-view";
import { WALLS_RUN_ID, mockWalls } from "./walls-fixtures";
import { mockWallsOrg } from "./walls-org-fixtures";

// Every shader the run scene and the org city build compiles and links: three logs a failed compile or link as a
// console error ("THREE.WebGLProgram: Shader Error ..."). The runs cover the security and unit scenes at High and
// Low, the reduced-motion path, and the security city at High. Materials these fixtures never draw, and real GPU drivers, are outside what this proves.

const RUN_PATH = `/admin/walls/runs/${WALLS_RUN_ID}`;
const SHADER_ERROR = /THREE\.WebGL(Program|Shader)/;

function collectShaderErrors(page: Page): string[] {
  const errs: string[] = [];
  page.on("console", (m) => {
    if (m.type() === "error" && SHADER_ERROR.test(m.text())) errs.push(m.text());
  });
  return errs;
}

// The draw-call count the scene reports for the given tier, or -1 until a sample tagged with that tier exists.
async function callsAt(slot: Locator, tier: "high" | "low"): Promise<number> {
  return slot.evaluate((root, want) => {
    const el = root.querySelector("[data-walls-calls]");
    const calls = el?.getAttribute("data-walls-calls") ?? null;
    return calls !== null && el?.getAttribute("data-walls-calls-quality") === want ? Number(calls) : -1;
  }, tier);
}

async function drawn(page: Page, tier: "high" | "low", above: number): Promise<void> {
  const slot = page.getByTestId("walls-slot");
  await expect(slot.locator("canvas")).toBeVisible();
  await page.getByRole("radio", { name: tier === "high" ? C.QUALITY_HIGH : C.QUALITY_LOW, exact: true }).click();
  await expect.poll(() => callsAt(slot, tier), { timeout: 15_000 }).toBeGreaterThan(above);
}

test.describe("walls: shaders compile", () => {
  test("the security run at High", async ({ page }) => {
    const errs = collectShaderErrors(page);
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await drawn(page, "high", 14);
    expect(errs).toEqual([]);
  });

  test("the security run at Low", async ({ page }) => {
    const errs = collectShaderErrors(page);
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await drawn(page, "low", 0);
    expect(errs).toEqual([]);
  });

  test("the unit run at High", async ({ page }) => {
    const errs = collectShaderErrors(page);
    await gotoConsole(page, "admin");
    await mockWalls(page, { projection: "unit", runId: WALLS_RUN_ID });
    // A full load, so /me is read again as the unit admin's.
    await page.goto(RUN_PATH);
    await expect(page.getByText(C.ORG_EXIT, { exact: true }).first()).toBeVisible();
    await drawn(page, "high", 14);
    expect(errs).toEqual([]);
  });

  test("the security run at High under reduced motion", async ({ page }) => {
    const errs = collectShaderErrors(page);
    // The scene reads reduced motion from matchMedia once, so it is set before the route opens.
    await page.emulateMedia({ reducedMotion: "reduce" });
    await mockWalls(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, RUN_PATH);
    await drawn(page, "high", 14);
    expect(errs).toEqual([]);
  });

  test("the Citadel at High", async ({ page }) => {
    const errs = collectShaderErrors(page);
    await mockWallsOrg(page, { projection: "security" });
    await gotoConsole(page, "admin");
    await navToRoute(page, "/admin/walls");
    await drawn(page, "high", 14);
    expect(errs).toEqual([]);
  });
});
