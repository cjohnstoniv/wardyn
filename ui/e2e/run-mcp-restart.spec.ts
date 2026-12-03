/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's MCP servers panel: a server that starts from a command, in a sandbox of its own, with its
// Restart and Stop, on the run page's Output tab. The run itself is a real one launched on the hermetic backend; the panel's three routes are
// stubbed, because the hermetic backend starts no MCP sandbox. Each row's buttons are found by role and
// accessible name ("Restart docs-index"), never by position.
import { test, expect, gotoConsole, launchRun, mockPreflightClear, openNewRun, walkGuidedToReview } from "./fixtures";
import { aheadByHours } from "../src/app/lib/test-clock";
import { RUN_OUTPUT } from "../src/app/components/wardyn/copy";
import { MCP_CONFIRM, MCP_SERVERS } from "../src/app/components/wardyn/copy/run-detail/mcp-servers";

const NOW = aheadByHours(-2);
const row = (key: string, state: string, extra: Record<string, unknown> = {}) => ({ key, state, restarts: 0, updated_at: NOW, ...extra });

test.describe("Run page: MCP servers in their own sandbox", () => {
  test("a ready server is restarted from its row after a confirm, and a stopped one offers Restart only", async ({ page }) => {
    let rows = [row("docs-index", "ready"), row("status-feed", "stopped", { stopped_at: NOW })];
    const posts: string[] = [];
    await page.route("**/api/v1/runs/*/mcp-servers", (route) => route.fulfill({ json: { mcp_servers: rows } }));
    await page.route("**/api/v1/runs/*/mcp-servers/*/restart", (route) => {
      posts.push(new URL(route.request().url()).pathname);
      rows = rows.map((r) => (r.key === "docs-index" ? row("docs-index", "restarting", { restarts: 1 }) : r));
      return route.fulfill({ json: { mcp_servers: rows } });
    });

    await mockPreflightClear(page);
    await gotoConsole(page);
    await openNewRun(page);
    await walkGuidedToReview(page);
    await launchRun(page, "e2e mcp restart");

    // The panel leads the Output tab, which is not the page's first tab.
    await page.getByRole("tab", { name: RUN_OUTPUT.tab }).click();
    const panel = page.getByTestId("mcp-servers-panel");
    await expect(panel.getByText(MCP_SERVERS.EYEBROW)).toBeVisible();

    // The stopped row has Restart and no Stop; the ready row has both.
    const stopped = page.getByTestId("mcp-server-row-status-feed");
    await expect(stopped.getByRole("button", { name: MCP_SERVERS.restartLabel("status-feed") })).toBeVisible();
    await expect(stopped.getByRole("button", { name: MCP_SERVERS.stopLabel("status-feed") })).toHaveCount(0);
    await expect(page.getByRole("button", { name: MCP_SERVERS.stopLabel("docs-index") })).toBeVisible();

    await page.getByRole("button", { name: MCP_SERVERS.restartLabel("docs-index") }).click();
    const confirm = page.getByRole("dialog", { name: MCP_CONFIRM.restartTitle("docs-index") });
    await expect(confirm.getByText(MCP_CONFIRM.RESTART_DESCRIPTION)).toBeVisible();
    await confirm.getByRole("button", { name: "Restart", exact: true }).click();

    await expect(confirm).toHaveCount(0);
    expect(posts).toHaveLength(1);
    expect(posts[0]).toMatch(/\/mcp-servers\/docs-index\/restart$/);
    await expect(page.getByTestId("mcp-server-row-docs-index").getByText(MCP_SERVERS.STATE_RESTARTING)).toBeVisible();
  });
});
