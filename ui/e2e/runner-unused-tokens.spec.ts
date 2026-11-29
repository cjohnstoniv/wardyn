/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Admin > Runners > Unused registration tokens: the notice after a revoke names the token's owner, so signing out
// takes it down. The runner routes are answered here (no runner is registered on this backend); the sign-out is real.
import { test, expect } from "./fixtures";
import { RUNNERS } from "../src/app/components/wardyn/copy/runners";
import { aheadByHours } from "../src/app/lib/test-clock";

const OWNER = "dana@example.com";

test("the notice after revoking an unused registration token is gone at the sign-in screen", async ({ page }) => {
  let listed = [
    {
      id: "00000000-0000-4000-8000-0000000000c3",
      owner: OWNER,
      owner_kind: "person",
      minted_by: "e2e-admin",
      minted_by_kind: "human",
      break_glass: false,
      created_at: aheadByHours(-2),
      expires_at: aheadByHours(22),
    },
  ];
  await page.route("**/api/v1/runners/settings", (route) => route.fulfill({ json: { enabled: true } }));
  await page.route("**/api/v1/remote-runners", (route) => route.fulfill({ json: [] }));
  await page.route(/\/api\/v1\/runners\?/, (route) => route.fulfill({ json: [] }));
  await page.route("**/api/v1/runners/tokens/*", (route) => {
    if (route.request().method() !== "DELETE") return route.fallback();
    listed = [];
    return route.fulfill({ status: 204 });
  });
  // The list is read with ?limit=&offset= (runners.ts readAll), so a pattern that ends at /tokens never matches it.
  await page.route(/\/api\/v1\/runners\/tokens\?/, (route) => (route.request().method() === "GET" ? route.fulfill({ json: listed }) : route.fallback()));

  await page.goto("/admin/runners");
  await page.getByRole("button", { name: RUNNERS.REVOKE_TOKEN }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: RUNNERS.REVOKE_TOKEN }).click();
  const notice = page.getByText(`${RUNNERS.REVOKE_TOKEN}: ${OWNER}`);
  await expect(notice).toBeVisible();

  await page.locator('header button[aria-haspopup="menu"]').click();
  await page.getByRole("menuitem", { name: "Sign out" }).click();
  await expect(page.locator("#token")).toBeVisible();
  await expect(notice).toHaveCount(0);
});
