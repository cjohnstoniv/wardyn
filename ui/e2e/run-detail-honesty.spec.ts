/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page says only what it read. Run again falls back to the audit-trail copy of a run only when the run
// kept no setup; a killed run's block claims no revoke it did not read; and a failed read of the kill's
// confirmation rows says the stop is not confirmed, not that no row exists. The setup and the audit rows are
// spliced: the hermetic backend has no run that kept a setup it cannot read, and no pod that outlives its kill.
import { test, expect, ADMIN_TOKEN, gotoConsole } from "./fixtures";
import type { Page } from "@playwright/test";

test.describe.configure({ mode: "serial" });

async function fixtureRunId(page: Page, task: string): Promise<string> {
  const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };
  const list = (await (await page.request.get("api/v1/runs?limit=1000", { headers: auth })).json()) as { id: string; task: string }[];
  return list.find((r) => r.task === task)!.id;
}

test.describe("Run detail: Run again when the saved setup cannot be read", () => {
  test("stays on the run page and says so, never opening the audit-trail copy", async ({ page }) => {
    const id = await fixtureRunId(page, "e2e fixture 7");
    await page.route("**/api/v1/runs/*/launch-intent", (route) =>
      route.fulfill({ status: 503, contentType: "application/json", body: '{"error":"unavailable"}' }),
    );
    await gotoConsole(page);
    await page.goto(`runs/${id}`);
    await page.getByRole("button", { name: "Start a run like this one" }).click();
    await expect(page.getByText("Couldn't read this run's saved setup, so Run again was not opened. Try again.")).toBeVisible();
    await expect(page).toHaveURL(new RegExp(`/runs/${id}$`));
  });
});

test.describe("Run detail: a kill whose sandbox stop is still being confirmed", () => {
  async function open(page: Page, confirmStatus: number) {
    const id = await fixtureRunId(page, "e2e fixture 7");
    const at = new Date().toISOString();
    await page.clock.install();
    await page.route(/\/api\/v1\/audit\?/, async (route) => {
      const action = new URL(route.request().url()).searchParams.get("action");
      if (action === "run.kill") {
        return route.fulfill({ json: [{ id: "k1", time: at, actor_type: "human", actor: "alice", action: "run.kill", outcome: "success", data: { sandbox_stop: "confirming" } }] });
      }
      if (action === "run.kill.confirm") {
        return confirmStatus === 200 ? route.fulfill({ json: [] }) : route.fulfill({ status: confirmStatus, json: { error: "boom" } });
      }
      return route.fallback();
    });
    await page.goto(`runs/${id}`);
    return page.getByTestId("run-failure-block");
  }

  test("never says its credentials are revoked", async ({ page }) => {
    const block = await open(page, 200);
    await expect(block).toHaveAttribute("data-evidence", "confirming");
    await expect(block).toContainText("Wardyn is confirming the stop");
    await expect(block).not.toContainText("credentials are revoked");
    await page.clock.fastForward(125_000);
    await page.waitForTimeout(500);
    await page.clock.fastForward(5_000);
    await expect(block).toHaveAttribute("data-evidence", "unconfirmed");
    await expect(block).not.toContainText("credentials are revoked");
  });

  test("a failed read of the confirmation rows says the stop is not confirmed, not that no row exists", async ({ page }) => {
    const block = await open(page, 500);
    // The page's two-minute kill wait starts when it first draws the block: jump the clock only after that.
    await expect(block).toHaveAttribute("data-evidence", "confirming");
    await page.clock.fastForward(125_000);
    await page.waitForTimeout(500);
    await page.clock.fastForward(5_000);
    await expect(block).toHaveAttribute("data-evidence", "unconfirmed");
    await expect(block).toContainText("this page could not read whether Wardyn recorded the sandbox stop");
    await expect(block).toContainText("This page has not confirmed that the sandbox stopped.");
    await expect(block).not.toContainText("no run.kill.confirm row records a result");
  });
});
