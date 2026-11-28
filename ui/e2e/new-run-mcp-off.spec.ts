/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// New Run, step 5 to Review: an MCP server that starts from a command, in a sandbox of its own
// (features.mcp_own_sandbox and features.local_mcp_servers on /setup/status). Add an MCP server gets its
// two tabs and the policy picker, the added server says where it runs, the harness cards chip it as an
// own sandbox, and a rule that blocks one of its tools is no Review blocker: the proxy applies it.
//
// The policy preview is stubbed from the fixtures with an `access` block built from the body it was
// sent, so the rows are those of the component the person just added.
import type { Page } from "@playwright/test";
import { test, expect, gotoConsole, navToRoute } from "./fixtures";
import { NR_DOCUMENT } from "../src/app/components/wardyn/copy/new-run/document";
import { NR_REVIEW } from "../src/app/components/wardyn/copy/new-run/review";
import { NR_START } from "../src/app/components/wardyn/copy/new-run/start";
import { NR_TOOLS } from "../src/app/components/wardyn/copy/new-run/tools";
import { preview } from "../src/app/lib/new-run-fixtures/base";
import { SCENARIO_HARNESSES, SCENARIO_HARNESS_SETS } from "../src/app/lib/new-run-fixtures/scenarios/harnesses";
import { SCENARIO_PREFLIGHT } from "../src/app/lib/new-run-fixtures/scenarios/preflight";
import { MY_COMPONENTS } from "../src/app/lib/new-run-fixtures/scenarios/catalogue";
import { SCENARIO_ACCESS } from "../src/app/lib/new-run-fixtures/scenarios/tools";
import { CLAUDE_UNGATED, CODEX, MCP_LOCAL, MCP_LOCAL_ENV } from "../src/app/lib/new-run-fixtures/scenarios/tools-harness";

const INTENT = ["shape: environment", "experience: interactive", "no_repositories_or_drives: true", "tools:", "  - id: claude-code", "    kind: harness", "  - id: codex-cli", "    kind: harness"];
const DOCUMENT = ["api_version: wardyn/v1", "kind: Run", "intent:", ...INTENT.map((l) => `  ${l}`), ""].join("\n");

const press = (page: Page, name: string) => page.getByRole("button", { name, exact: true }).click();

type Sent = { components?: { name?: string; mcp_harnesses?: string[]; inline?: { hosts?: string[]; secrets?: unknown[]; mcp?: { transport?: string; launch?: { command: string; args?: string[] }; sandbox?: { policy: { mode: string } } } } }[] };

/** The access block of a body: the base run, plus the local server it carries with the harnesses it is on for. */
function accessFor(raw: string | null) {
  const body = JSON.parse(raw ?? "{}") as Sent;
  const base = { ...SCENARIO_ACCESS.app, setup: [], harnesses: [CLAUDE_UNGATED, CODEX] };
  const at = body.components?.findIndex((c) => c.inline?.mcp?.transport === "stdio") ?? -1;
  const comp = body.components?.[at];
  if (!comp) return base;
  const id = `inline:${at}`;
  const secret = !!comp.inline?.secrets?.length;
  const row = {
    ...MCP_LOCAL, id, name: comp.name ?? "", hosts: comp.inline?.hosts ?? [], credentials: secret ? [`${id}:secret:0`] : [],
    source: { kind: "component" as const, id, name: comp.name },
    mcp: { ...MCP_LOCAL.mcp!, policy_mode: comp.inline?.mcp?.sandbox?.policy.mode ?? "same", harnesses: comp.mcp_harnesses ?? ["claude-code", "codex-cli"] },
  };
  return { ...base, rows: [...base.rows, row], credentials: secret ? [{ ...MCP_LOCAL_ENV, id: `${id}:secret:0`, row: id }] : [] };
}

async function stub(page: Page, features: Record<string, boolean>, refusal?: { reason: string; error: string }): Promise<string[]> {
  const previews: string[] = [];
  await page.route("**/api/v1/runs/policy-preview", (route) => {
    previews.push(route.request().postData() ?? "");
    return route.fulfill({ json: preview({ access: accessFor(route.request().postData()) }) });
  });
  await page.route("**/api/v1/runs/preflight", (route) =>
    refusal ? route.fulfill({ status: 422, json: refusal }) : route.fulfill({ json: SCENARIO_PREFLIGHT.member }),
  );
  await page.route("**/api/v1/secrets*", (route) => route.fulfill({ json: { names: ["DOCS_TOKEN"], mine: [] } }));
  await page.route("**/api/v1/me/components", (route) =>
    route.request().method() === "GET" ? route.fulfill({ json: { ...MY_COMPONENTS, may_define: true, resident_delivery_allowed: true } }) : route.fallback(),
  );
  let status: Record<string, unknown> | null = null;
  await page.route("**/api/v1/setup/status*", async (route) => {
    status ??= {
      ...((await (await route.fetch()).json()) as Record<string, unknown>),
      harnesses: SCENARIO_HARNESSES.full,
      harness_sets: SCENARIO_HARNESS_SETS.full,
      features,
    };
    await route.fulfill({ json: status });
  });
  return previews;
}

/** Start, the document path to Review with a complete application draft, then Access's own way back to step 5. */
async function openTools(page: Page) {
  await gotoConsole(page);
  await navToRoute(page, "/runs/new");
  await press(page, NR_START.DOC_YAML);
  await page.getByRole("textbox", { name: NR_DOCUMENT.EDITOR_ARIA("YAML") }).fill(DOCUMENT);
  await press(page, NR_DOCUMENT.CONTINUE_REVIEW);
  await expect(page.getByRole("heading", { name: NR_REVIEW.TITLE })).toBeVisible();
  await press(page, `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_ACCESS}`);
  await press(page, NR_REVIEW.EDIT_TOOLS_ACCESS);
  await expect(page.getByRole("heading", { name: NR_TOOLS.TITLE })).toBeVisible();
}


const OFF = "MCP servers that start from a command are turned off here. Remove docs-search, or ask an administrator.";

// A draft that already carries a server that starts from a command, and a deployment whose switch or setting is off.
const WITH_SERVER = [...DOCUMENT.split("\n").slice(0, -1), "  components:", "    - name: docs-search", "      inline:", "        hosts: [docs.example.com]", "        mcp:", "          transport: stdio", "          launch:", "            command: npx", "            args: [-y, \"@example/mcp-server@1.4.2\"]", ""].join("\n");

test.describe("New Run: MCP servers that start from a command are turned off", () => {
  test("the organisation's setting Off leaves the remote form and the organisation's line", async ({ page }) => {
    await stub(page, { mcp_own_sandbox: true });
    await openTools(page);
    await press(page, NR_TOOLS.MCP_CARD_BUTTON);
    const dialog = page.getByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE });
    await expect(dialog.getByText(NR_TOOLS.MCP_LOCAL_OFF)).toBeVisible();
    await expect(dialog.getByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL })).toHaveCount(0);
  });

  test("Review holds Launch with the server's own sentence, and offers Remove docs-search", async ({ page }) => {
    await stub(page, { mcp_own_sandbox: true }, { reason: "mcp_own_sandbox_off", error: OFF });
    await gotoConsole(page);
    await navToRoute(page, "/runs/new");
    await press(page, NR_START.DOC_YAML);
    await page.getByRole("textbox", { name: NR_DOCUMENT.EDITOR_ARIA("YAML") }).fill(WITH_SERVER);
    await press(page, NR_DOCUMENT.CONTINUE_REVIEW);
    const blockers = page.locator("#nr-blockers");
    await expect(blockers.getByText(OFF)).toBeVisible();
    await expect(page.getByRole("button", { name: NR_REVIEW.LAUNCH_RUN })).toBeDisabled();
    await expect(blockers.getByRole("button", { name: NR_TOOLS.MCP_FIX_REMOVE("docs-search") })).toBeVisible();
  });
});
