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
import { test, expect, gotoConsole, navToRoute, sidewaysScroll } from "./fixtures";
import { NR_DOCUMENT } from "../src/app/components/wardyn/copy/new-run/document";
import { NR_REVIEW } from "../src/app/components/wardyn/copy/new-run/review";
import { NR_START } from "../src/app/components/wardyn/copy/new-run/start";
import { NR_RUN } from "../src/app/components/wardyn/copy/new-run/run";
import { NR_TOOLS } from "../src/app/components/wardyn/copy/new-run/tools";
import { preview } from "../src/app/lib/new-run-fixtures/base";
import { SCENARIO_HARNESSES, SCENARIO_HARNESS_SETS } from "../src/app/lib/new-run-fixtures/scenarios/harnesses";
import { SCENARIO_PREFLIGHT } from "../src/app/lib/new-run-fixtures/scenarios/preflight";
import { MY_COMPONENTS } from "../src/app/lib/new-run-fixtures/scenarios/catalogue";
import { SCENARIO_ACCESS } from "../src/app/lib/new-run-fixtures/scenarios/tools";
import { CLAUDE_UNGATED, CODEX, MCP_LOCAL, MCP_LOCAL_ENV } from "../src/app/lib/new-run-fixtures/scenarios/tools-harness";

const INTENT = ["shape: environment", "experience: interactive", "no_repositories_or_drives: true", "tools:", "  - id: claude-code", "    kind: harness", "  - id: codex-cli", "    kind: harness"];
const DOCUMENT = ["api_version: wardyn/v1", "kind: Run", "intent:", ...INTENT.map((l) => `  ${l}`), ""].join("\n");
const COMMAND = "npx -y @example/mcp-server@1.4.2";

const press = (page: Page, name: string) => page.getByRole("button", { name, exact: true }).click();
const card = (page: Page, name: string) => page.getByRole("region", { name, exact: true });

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


const FEATURES_ON = { mcp_own_sandbox: true, local_mcp_servers: true };

test.describe("New Run: an MCP server that starts from a command, in a sandbox of its own", () => {
  test("with the deployment's switch off the dialog is the remote form, and the local server is Coming soon", async ({ page }) => {
    await stub(page, {});
    await openTools(page);
    const door = page.getByRole("heading", { name: NR_TOOLS.MCP_CARD_TITLE }).locator("xpath=ancestor::li[1]");
    await expect(door).toContainText(NR_TOOLS.MCP_CARD_BODY);
    await press(page, NR_TOOLS.MCP_CARD_BUTTON);
    const dialog = page.getByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE });
    await expect(dialog.getByText(NR_TOOLS.MCP_LOCAL_SOON)).toBeVisible();
    await expect(dialog.getByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL })).toHaveCount(0);
  });

  test("with both switches on, nothing in the dialog scrolls sideways at 320, 375, 412 or 430", async ({ page }) => {
    await stub(page, FEATURES_ON);
    await openTools(page);
    await press(page, NR_TOOLS.MCP_CARD_BUTTON);
    const dialog = page.getByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE });
    await press(page, NR_TOOLS.MCP_TAB_LOCAL);
    for (const width of [320, 375, 412, 430]) {
      await page.setViewportSize({ width, height: 800 });
      await expect.poll(() => sidewaysScroll(dialog), { message: `${width}px` }).toEqual([]);
    }
  });

  test("adds a server, says it runs in its own sandbox, and a rule that blocks one of its tools is no blocker", async ({ page }) => {
    const previews = await stub(page, FEATURES_ON);
    await openTools(page);
    const door = page.getByRole("heading", { name: NR_TOOLS.MCP_CARD_TITLE }).locator("xpath=ancestor::li[1]");
    await expect(door).toContainText(NR_TOOLS.MCP_CARD_BODY_LOCAL);

    await press(page, NR_TOOLS.MCP_CARD_BUTTON);
    const dialog = page.getByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE });
    await press(page, NR_TOOLS.MCP_TAB_LOCAL);
    await expect(dialog.getByText(NR_TOOLS.MCP_WHERE_OWN, { exact: true })).toBeVisible();
    await expect(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_SAME })).toBeChecked();
    for (const text of [NR_TOOLS.MCP_COMMAND_HELP, NR_TOOLS.MCP_HOSTS_HELP, NR_TOOLS.MCP_DELIVERY_NOTE, NR_TOOLS.MCP_PROXY_CHECKS]) {
      await expect(dialog.getByText(text)).toBeVisible();
    }

    // An unpinned package is refused on the field, and nothing is added.
    await dialog.getByLabel(NR_TOOLS.MCP_NAME).fill("docs-search");
    await dialog.getByLabel(NR_RUN.COMMAND_LABEL).fill("npx -y @example/mcp-server");
    await dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }).click();
    await expect(dialog.getByRole("alert")).toHaveText(NR_TOOLS.MCP_ERR_PIN);
    await dialog.getByLabel(NR_RUN.COMMAND_LABEL).fill(COMMAND);
    await dialog.getByLabel(NR_TOOLS.CC_HOSTS).fill("docs.example.com, api.example.com");

    // Under Narrower, Any host is the attempt to reach more than the run, and nothing is added.
    await dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_NARROWER }).check();
    await dialog.getByRole("switch", { name: NR_TOOLS.MCP_NARROW_ANY }).click();
    await expect(dialog.getByRole("alert")).toHaveText(NR_TOOLS.MCP_NARROW_WIDENS);
    await dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }).click();
    await expect(dialog).toBeVisible();
    await dialog.getByRole("switch", { name: NR_TOOLS.MCP_NARROW_ANY }).click();
    // No method ticked would save as every method: the editor asks for one, and nothing is added.
    for (const m of ["GET", "POST", "PUT", "PATCH", "DELETE"]) await dialog.getByRole("checkbox", { name: m, exact: true }).uncheck();
    await expect(dialog.getByRole("alert")).toHaveText(NR_TOOLS.MCP_METHODS_NONE);
    await dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }).click();
    await expect(dialog).toBeVisible();
    await dialog.getByRole("checkbox", { name: "GET", exact: true }).check();
    await expect(dialog.getByText(NR_TOOLS.MCP_METHODS_NONE)).toHaveCount(0);
    await dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_SAME }).check();

    await dialog.getByLabel(NR_TOOLS.SECRET_LABEL).selectOption("DOCS_TOKEN");
    await dialog.getByLabel(NR_TOOLS.SECRET_HOST_LABEL, { exact: true }).fill("docs.example.com");
    await dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }).click();
    await expect(dialog).toHaveCount(0);

    // The body the preview was sent is the server's: stdio, a launch, no url, and its sandbox's policy.
    await expect.poll(() => previews.at(-1)).toContain('"transport":"stdio"');
    expect((JSON.parse(previews.at(-1) ?? "{}") as Sent).components?.[0]?.inline?.mcp).toEqual({
      transport: "stdio",
      launch: { command: "npx", args: ["-y", "@example/mcp-server@1.4.2"] },
      sandbox: { policy: { mode: "same" } },
    });

    // The harness cards chip the server as an own sandbox.
    const claude = card(page, "Claude Code");
    await expect(claude.getByText(NR_TOOLS.MCP_OWN_CHIP)).toBeVisible();

    // A rule that blocks one of its tools is applied by the proxy: the card carries no refusal and Review no blocker.
    const codex = card(page, "Codex CLI");
    await codex.getByRole("button", { name: NR_TOOLS.ADD_RULE, exact: true }).click();
    const rule = page.getByRole("dialog", { name: NR_TOOLS.RULE_TITLE("Codex CLI") });
    await rule.getByLabel(NR_TOOLS.RULE_TOOL).fill("mcp__docs-search__write_page");
    // The radios are sr-only; the label is the target.
    await rule.locator("label", { hasText: NR_TOOLS.EFFECT_DENY }).click();
    await rule.getByRole("button", { name: NR_TOOLS.RULE_CONFIRM }).click();
    await expect(codex.getByRole("alert")).toHaveCount(0);

    await press(page, NR_TOOLS.REVIEW_RUN);
    await expect(page.locator("#nr-blockers").getByRole("listitem")).toHaveCount(0);
    await expect(page.getByRole("button", { name: NR_REVIEW.LAUNCH_RUN })).toBeEnabled();
    await expect(page.getByText(NR_TOOLS.MCP_PROXY_CHECKS)).toBeVisible();
    await expect(page.getByText(NR_TOOLS.MCP_CRED_HEADING("docs-search"))).toBeVisible();
    await expect(page.getByText(NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com", "api.example.com"]))).toBeVisible();
  });
});
