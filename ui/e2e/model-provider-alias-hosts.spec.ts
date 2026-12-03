/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { test, expect, ADMIN_TOKEN, expandCard, gotoConsole, navToRoute } from "./fixtures";
import { MODEL_PROVIDERS, PROVIDER_EDITOR } from "../src/app/lib/model-providers-copy";

// A Your own endpoint provider lists other host names of its gateway, each getting the same credential. Every case
// runs against the real backend: the ones that save put the stored block back, the others are refused by the real
// server, which stores nothing it refuses.
test.describe.configure({ mode: "serial" });

const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };

async function storedProviders(page: Page): Promise<unknown[]> {
  const cur = await page.request.get("/api/v1/model-providers", { headers: auth });
  expect(cur.status()).toBe(200);
  return (await cur.json()).providers ?? [];
}

async function putProviders(page: Page, providers: unknown[]) {
  const cur = await page.request.get("/api/v1/model-providers", { headers: auth });
  const headers: Record<string, string> = { ...auth };
  const etag = cur.headers()["etag"];
  if (etag) headers["If-Match"] = etag;
  const res = await page.request.put("/api/v1/model-providers", { headers, data: { providers } });
  expect(res.status(), await res.text()).toBe(200);
}

// A new custom endpoint with a base URL and each agent's path, the dialog left open.
async function openNewEndpoint(page: Page): Promise<Locator> {
  await gotoConsole(page);
  await navToRoute(page, "/admin/settings");
  await expandCard(page, "Model providers");
  await page.getByRole("button", { name: "Add model provider" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }).click();
  await dialog.getByLabel("Name", { exact: true }).fill("Corp gateway");
  await expect(dialog.getByRole("group", { name: PROVIDER_EDITOR.ALIAS_LABEL })).toHaveCount(0); // hidden until a Base URL is set
  await dialog.getByLabel("Base URL").fill("https://gateway.corp.example/v1");
  const paths = dialog.getByLabel("Path", { exact: true });
  await paths.nth(0).fill("/anthropic");
  await paths.nth(1).fill("/v1");
  return dialog;
}

async function addHost(dialog: Locator, n: number, name: string) {
  await dialog.getByRole("button", { name: PROVIDER_EDITOR.ALIAS_ADD }).click();
  await dialog.getByRole("textbox", { name: `Host name ${n}` }).fill(name);
}

const save = (dialog: Locator) => dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();

test.describe("Settings: other host names on a custom endpoint", () => {
  test("an admin adds a host name, saves, and the reload shows it stored", async ({ page }) => {
    const before = await storedProviders(page);
    try {
      const dialog = await openNewEndpoint(page);
      await addHost(dialog, 1, "gw-apps.corp.example");
      const put = page.waitForRequest((r) => r.method() === "PUT" && r.url().endsWith("/api/v1/model-providers"));
      await save(dialog);
      const sent = (await put).postDataJSON() as { providers: Array<Record<string, unknown>> };
      expect(sent.providers.find((p) => p.id === "corp-gateway")!.alias_hosts).toEqual(["gw-apps.corp.example"]);
      await expect(page.getByText("Provider saved.")).toBeVisible();

      await page.reload();
      await navToRoute(page, "/admin/settings");
      await expandCard(page, "Model providers");
      await page.getByRole("button", { name: /^Corp gateway/ }).click();
      await expect(page.getByRole("dialog").getByRole("textbox", { name: "Host name 1" })).toHaveValue("gw-apps.corp.example");
    } finally {
      await putProviders(page, before);
    }
  });

  test("a wildcard is refused by the real server, with its sentence under the row", async ({ page }) => {
    const dialog = await openNewEndpoint(page);
    await addHost(dialog, 1, "*.corp.example");
    await save(dialog);
    const row = dialog.getByRole("textbox", { name: "Host name 1" });
    await expect(row).toHaveAttribute("aria-invalid", "true");
    await expect(dialog.getByRole("group", { name: PROVIDER_EDITOR.ALIAS_LABEL })).toContainText('alias_hosts[0] "*.corp.example" is not a host name');
    await expect(page.getByText("Provider saved.")).toHaveCount(0);
  });

  test("another provider's host is refused, naming that provider", async ({ page }) => {
    const before = await storedProviders(page);
    try {
      await putProviders(page, [
        ...before,
        {
          id: "other-gateway",
          name: "Other gateway",
          kind: "custom_endpoint",
          base_url: "https://gw.other.example",
          harnesses: [
            { harness: "claude-code", path: "/anthropic" },
            { harness: "codex-cli", path: "/v1", model: "gpt-5-codex" },
          ],
        },
      ]);
      const dialog = await openNewEndpoint(page);
      await addHost(dialog, 1, "gw.other.example");
      await save(dialog);
      await expect(dialog.getByRole("textbox", { name: "Host name 1" })).toHaveAttribute("aria-invalid", "true");
      await expect(dialog.getByRole("group", { name: PROVIDER_EDITOR.ALIAS_LABEL })).toContainText(
        `alias_hosts[0] "gw.other.example" is also model provider "other-gateway"'s host; a host carries one provider's credential`,
      );
    } finally {
      await putProviders(page, before);
    }
  });

  test("at 8 host names Add host name is disabled, and the cap says so", async ({ page }) => {
    const dialog = await openNewEndpoint(page);
    for (let i = 1; i <= 8; i++) await addHost(dialog, i, `gw-${i}.corp.example`);
    await expect(dialog.getByRole("button", { name: PROVIDER_EDITOR.ALIAS_ADD })).toBeDisabled();
    await expect(dialog.getByText(PROVIDER_EDITOR.ALIAS_CAP)).toBeVisible();
  });

  test("an OpenAI API key provider shows no host name editor", async ({ page }) => {
    await gotoConsole(page);
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: "Add model provider" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: MODEL_PROVIDERS.KIND.openai_api_key }).click();
    await expect(dialog.getByRole("button", { name: PROVIDER_EDITOR.ALIAS_ADD })).toHaveCount(0);
    await expect(dialog.getByRole("group", { name: PROVIDER_EDITOR.ALIAS_LABEL })).toHaveCount(0);
  });
});
