/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation's editor for an MCP server that starts from a command. The editor shows part of the server's
// sandbox policy, so saving an unrelated edit (the description) sends the stored policy back exactly, with the
// denied domains, host rules, class and narrower host set written through the API; removing a declared host never
// grants one Its own policy left out; and a policy with no method ticked, or a stored empty Narrower list, does not save. The component list and the save are answered here, so the body sent is read as it left.
import type { Page } from "@playwright/test";
import { test, expect, gotoConsole, navToRoute } from "./fixtures";
import { COMPONENTS_ADMIN } from "../src/app/components/wardyn/copy/components-admin";
import { NR_TOOLS } from "../src/app/components/wardyn/copy/new-run/tools";
import { aheadByHours } from "../src/app/lib/test-clock";

const OWN = {
  mode: "own",
  spec: {
    allowed_domains: ["docs.contoso.example"],
    denied_domains: ["evil.contoso.example"],
    first_use_approval: "always_deny",
    min_confinement_class: "CC3",
    allowed_methods: ["GET", "POST"],
    host_rules: [{ rules: [{ host: "docs.contoso.example", methods: ["POST"], paths: ["/admin"], effect: "deny" }] }],
    resources: { cpu_millis: 250, memory_mib: 256 },
  },
};
const NARROWER = {
  mode: "narrower",
  overlay: {
    allowed_domains: ["docs.contoso.example"],
    allow_all_egress: false,
    denied_domains: ["evil.contoso.example"],
    host_rules: [{ rules: [{ host: "docs.contoso.example", methods: ["DELETE"], effect: "deny" }] }],
    min_confinement_class: "CC3",
  },
};

const stdio = (policy: object) => ({
  id: "44444444-4444-4444-8444-444444444444",
  name: "Docs search e2e",
  version: 3,
  created_at: aheadByHours(-24),
  updated_at: aheadByHours(-24),
  definition: {
    description: "Searches the docs",
    hosts: ["docs.contoso.example", "api.contoso.example"],
    mcp: { transport: "stdio", launch: { command: "npx", args: ["-y", "@contoso/docs-search@1.4.2"] }, sandbox: { policy } },
  },
});

/** The list holds the one component; each save's body is kept and answered as saved. */
async function openEditor(page: Page, component: ReturnType<typeof stdio>) {
  const sent: Record<string, unknown>[] = [];
  await page.route("**/api/v1/components", (route) => (route.request().method() === "GET" ? route.fulfill({ json: [component] }) : route.fallback()));
  await page.route(`**/api/v1/components/${component.id}`, (route) => {
    if (route.request().method() !== "PUT") return route.fallback();
    const body = route.request().postDataJSON() as Record<string, unknown>;
    sent.push(body);
    return route.fulfill({ json: { ...component, ...body, version: component.version + 1, warnings: [] } });
  });
  await gotoConsole(page, "admin");
  await navToRoute(page, "/admin/components");
  await page.getByRole("button", { name: COMPONENTS_ADMIN.EDIT_ARIA(component.name) }).click();
  return { dialog: page.getByRole("dialog", { name: COMPONENTS_ADMIN.EDITOR_EDIT }), sent };
}

for (const [mode, policy] of [["own", OWN], ["narrower", NARROWER]] as const) {
  test(`a description-only save keeps the stored ${mode} sandbox policy exactly`, async ({ page }) => {
    const { dialog, sent } = await openEditor(page, stdio(policy));
    await dialog.locator("#component-description").fill("Searches the internal docs");
    await dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true }).click();
    await expect(page.getByText(COMPONENTS_ADMIN.SAVED_TOAST)).toBeVisible();
    expect(sent).toHaveLength(1);
    expect((sent[0].definition as { mcp: { sandbox: { policy: unknown } } }).mcp.sandbox.policy).toEqual(policy);
  });

  test(`under ${mode}, no method ticked shows its error and Save stays off`, async ({ page }) => {
    const { dialog, sent } = await openEditor(page, stdio(policy));
    for (const m of ["GET", "POST", "PUT", "PATCH", "DELETE"]) await dialog.getByRole("checkbox", { name: m, exact: true }).uncheck();
    await expect(dialog.getByRole("alert")).toHaveText(NR_TOOLS.MCP_METHODS_NONE);
    await expect(dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true })).toBeDisabled();
    await dialog.getByRole("checkbox", { name: "GET", exact: true }).check();
    await expect(dialog.getByText(NR_TOOLS.MCP_METHODS_NONE)).toHaveCount(0);
    await expect(dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true })).toBeEnabled();
    expect(sent).toHaveLength(0);
  });
}

test("under Its own policy with a strict subset of the hosts, removing the kept host never grants the excluded one", async ({ page }) => {
  const { dialog, sent } = await openEditor(page, stdio(OWN));
  await dialog.locator("#component-hosts").fill("api.contoso.example");
  await dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true }).click();
  await expect(page.getByText(COMPONENTS_ADMIN.SAVED_TOAST)).toBeVisible();
  expect((sent[0].definition as { mcp: { sandbox: { policy: unknown } } }).mcp.sandbox.policy).toEqual({ ...OWN, spec: { ...OWN.spec, allowed_domains: [] } });
});

test("a stored empty Narrower method list opens as needing a method, and Save stays off until one is ticked", async ({ page }) => {
  const { dialog, sent } = await openEditor(page, stdio({ ...NARROWER, overlay: { ...NARROWER.overlay, allowed_methods: [] } }));
  await expect(dialog.getByRole("alert")).toHaveText(NR_TOOLS.MCP_METHODS_NONE);
  await expect(dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true })).toBeDisabled();
  await dialog.getByRole("checkbox", { name: "GET", exact: true }).check();
  await dialog.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true }).click();
  await expect(page.getByText(COMPONENTS_ADMIN.SAVED_TOAST)).toBeVisible();
  expect((sent[0].definition as { mcp: { sandbox: { policy: unknown } } }).mcp.sandbox.policy).toEqual({ ...NARROWER, overlay: { ...NARROWER.overlay, allowed_methods: ["GET"] } });
});
