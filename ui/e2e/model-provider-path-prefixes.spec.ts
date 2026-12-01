/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Page } from "@playwright/test";
import { test, expect, expandCard, gotoConsole, navToRoute } from "./fixtures";
import { PROVIDER_EDITOR } from "../src/app/lib/model-providers-copy";

// A Your own endpoint provider lists more paths on its base URL's host for the same sign-in: each row says
// inline what the server would refuse, and the save carries the list normalised. The save route is stubbed,
// so the shared backend's providers are left as they were found.

type Doc = { providers?: Array<Record<string, unknown>> };

async function stubProviders(page: Page) {
  const puts: Doc[] = [];
  await page.route("**/api/v1/model-providers", async (route) => {
    const req = route.request();
    if (req.method() === "PUT") puts.push(req.postDataJSON());
    await route.fulfill({
      status: 200,
      headers: { ETag: '"p1"' },
      json: req.method() === "PUT" ? puts[puts.length - 1] : { connected_people: {} },
    });
  });
  return puts;
}

test.describe("Settings — path prefixes on a custom endpoint", () => {
  test("a bad row says why inline, and the save carries the list normalised", async ({ page }) => {
    const puts = await stubProviders(page);
    await gotoConsole(page);
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: "Add model provider" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "Your own endpoint" }).click();
    await dialog.getByLabel("Base URL").fill("https://gateway.corp.example/inference");
    const paths = dialog.getByLabel("Path", { exact: true });
    await paths.nth(0).fill("/anthropic");
    await paths.nth(1).fill("/v1");

    await dialog.getByRole("button", { name: PROVIDER_EDITOR.PREFIXES_ADD }).click();
    const row = dialog.getByRole("textbox", { name: "Path 1" });
    await row.fill("/inference/v2");
    await expect(dialog.getByText(PROVIDER_EDITOR.PREFIX_IN_BASE)).toBeVisible();
    await expect(row).toHaveAttribute("aria-invalid", "true");
    await row.fill("/deployments/");
    await expect(dialog.getByText(PROVIDER_EDITOR.PREFIX_IN_BASE)).toHaveCount(0);

    await dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();
    await expect.poll(() => puts.length).toBe(1);
    expect(puts[0].providers![0].path_prefixes).toEqual(["/deployments/"]); // sent as typed, trimmed: the server normalises
  });

  test("an Anthropic API key provider shows no path rows", async ({ page }) => {
    await stubProviders(page);
    await gotoConsole(page);
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: "Add model provider" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "Anthropic API key" }).click();
    await expect(dialog.getByRole("button", { name: PROVIDER_EDITOR.PREFIXES_ADD })).toHaveCount(0);
  });
});
