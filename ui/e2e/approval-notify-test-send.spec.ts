/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { test, expect, expandCard, gotoConsole, navToRoute } from "./fixtures";

// #4675: the Approval notifications card's "Send test" button. The e2e backend has no WARDYN_APPROVAL_NOTIFY, so the
// status read and the test POST are stubbed. A click POSTs that channel's id and shows the result on its own row; a
// refused test shows the server's sentence; and the health columns do not change.
test.describe("Admin Settings — Approval notifications: Send test (#4675)", () => {
  test("a test shows its result on its own row, then a 429 shows the server's sentence", async ({ page }) => {
    const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
    await page.route("**/api/v1/approval-notify/status", (route) =>
      route.fulfill({
        json: {
          channels: [
            { id: "sec-oncall", type: "slack", destination_host: "hooks.slack.com", last_success_at: ago(4 * 60_000), failed_last_hour: 0 },
            { id: "platform", type: "webhook", destination_host: "hooks.example.com", failed_last_hour: 0 },
          ],
        },
      }),
    );
    const posted: string[] = [];
    await page.route("**/api/v1/approval-notify/channels/*/test", (route) => {
      posted.push(new URL(route.request().url()).pathname);
      if (posted.length === 1) {
        return route.fulfill({ json: { channel: "sec-oncall", accepted: true, at: new Date().toISOString() } });
      }
      return route.fulfill({
        status: 429,
        json: {
          error: "This channel was tested a moment ago. Try again in a few minutes.",
          reason: "approval_notify_test_rate_limited",
        },
      });
    });
    await gotoConsole(page, "admin");
    await navToRoute(page, "/admin/settings");
    const card = page
      .locator("section")
      .filter({ has: page.getByRole("heading", { name: /^Approval notifications/ }) });
    await expandCard(page, "Approval notifications");

    const first = card.getByRole("row").filter({ hasText: "sec-oncall" });
    const second = card.getByRole("row").filter({ hasText: "platform" });
    await first.getByRole("button", { name: "Send test to sec-oncall" }).click();
    await expect(first.getByText(/^Test accepted · /)).toBeVisible();
    expect(posted).toEqual(["/api/v1/approval-notify/channels/sec-oncall/test"]);
    // The health columns are the status read's, so a test moves neither, and the other row stays quiet.
    await expect(first.getByText(/^\dm ago$/)).toBeVisible();
    await expect(second.getByText(/Test (accepted|failed)/)).toHaveCount(0);

    await second.getByRole("button", { name: "Send test to platform" }).click();
    await expect(second.getByText("This channel was tested a moment ago. Try again in a few minutes.")).toBeVisible();
    await expect(second.getByText(/Test failed/)).toHaveCount(0);
    await expect(first.getByText(/^Test accepted · /)).toBeVisible();
    expect(posted[1]).toBe("/api/v1/approval-notify/channels/platform/test");
  });
});
