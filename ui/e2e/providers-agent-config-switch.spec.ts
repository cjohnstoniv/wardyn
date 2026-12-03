/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { test, expect, gotoConsole, sidebarLink } from "./fixtures";
import { AGENT_CONFIG } from "../src/app/components/wardyn/copy/agent-config";
import { PROVIDERS } from "../src/app/lib/workspace-providers-copy";

// Settings > Workspace providers > Storage: "Let runs load agent config from drives" sits in Drive ceiling, is on
// when storage.user_drive.no_agent_config is unset, and writes that field inverted. The providers read and write are
// spliced: the hermetic backend's site config is shared by every spec.
test("the Storage tab's agent config switch is on by default and saving it off writes no_agent_config", async ({ page }) => {
  let sent: { storage?: { user_drive?: Record<string, unknown> } } | undefined;
  await page.route("**/api/v1/workspace-providers", async (route) => {
    const req = route.request();
    if (req.method() === "GET") return route.fulfill({ json: {}, headers: { etag: '"e2e-agent-config-1"' } });
    if (req.method() !== "PUT") return route.fallback();
    sent = req.postDataJSON();
    return route.fulfill({ json: { ...sent, sources_no_longer_admitted: 0 }, headers: { etag: '"e2e-agent-config-2"' } });
  });
  await gotoConsole(page, "admin");
  await sidebarLink(page, "Settings").click();
  await page.getByTestId("providers-card").getByRole("link").click();
  await page.getByRole("tab", { name: PROVIDERS.STORAGE_TAB }).click();

  const sw = page.getByRole("switch", { name: AGENT_CONFIG.SWITCH });
  await expect(sw).toBeChecked();
  await expect(page.getByText(AGENT_CONFIG.SWITCH_HINT)).toBeVisible();
  await sw.click();
  await expect(sw).not.toBeChecked();
  await page.getByRole("button", { name: PROVIDERS.SAVE_CTA }).click();
  await expect(page.getByText(PROVIDERS.SAVED_TOAST)).toBeVisible();
  expect(sent?.storage?.user_drive?.no_agent_config).toBe(true);

  // User drives off greys it out: there are no drives to load from.
  await sw.click();
  await expect(sw).toBeChecked();
  await page.getByRole("switch", { name: PROVIDERS.FIELD_DRIVES_ENABLED }).click();
  await expect(sw).toBeDisabled();
});
