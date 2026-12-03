/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's Files tile says what the sandbox reported for each drive that asked for agent config (approved frame
// 4, option A): the state, the counts as reported, and for a refusal the plain reason. The hermetic backend has no
// sandbox to report, so GET /runs/{id} is spliced with the report.
import { test, expect, ADMIN_TOKEN, gotoConsole } from "./fixtures";
import type { Page } from "@playwright/test";
import { AGENT_CONFIG } from "../src/app/components/wardyn/copy/agent-config";

async function fixtureRunId(page: Page, task: string): Promise<string> {
  const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };
  const list = (await (await page.request.get("api/v1/runs?limit=1000", { headers: auth })).json()) as { id: string; task: string }[];
  return list.find((r) => r.task === task)!.id;
}

test("the Files tile lists each drive that asked, with its state and counts as the sandbox reported them", async ({ page }) => {
  const id = await fixtureRunId(page, "e2e fixture 7");
  await page.route(new RegExp(`/api/v1/runs/${id}(\\?.*)?$`), async (route) => {
    const body = (await (await route.fetch()).json()) as Record<string, unknown>;
    body.agent_config_load = [
      { path: "/home/agent/drive", state: "loaded", installed: 4, kept: 0, skipped: 1, failed: 0 },
      { path: "/home/agent/drives/platform-skills", state: "partial", installed: 2, kept: 0, skipped: 0, failed: 1 },
      { path: "/home/agent/drives/old-notes", state: "refused", reason: "link", installed: 0, kept: 0, skipped: 0, failed: 0 },
    ];
    await route.fulfill({ json: body });
  });
  await gotoConsole(page);
  await page.goto(`runs/${id}`);

  const section = page.getByTestId("run-agent-config");
  await expect(section).toBeVisible();
  const rows = section.getByTestId("run-agent-config-drive");
  await expect(rows).toHaveCount(3);
  await expect(rows.nth(0)).toContainText("Loaded");
  await expect(rows.nth(0)).toContainText("Agent config: 4 installed, 1 already there.");
  await expect(rows.nth(1)).toContainText("Partial");
  await expect(rows.nth(1)).toContainText("2 installed, 1 could not be installed. What was installed stays.");
  await expect(rows.nth(2)).toContainText("Not loaded");
  await expect(rows.nth(2)).toContainText("Nothing from this drive was installed: it holds a link or special file.");
  await expect(section).toContainText(AGENT_CONFIG.RUN_NOTE);
});
