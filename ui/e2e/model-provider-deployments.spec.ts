/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { test, expect, ADMIN_TOKEN, expandCard, gotoConsole, navToRoute } from "./fixtures";
import { MODEL_PROVIDERS, PROVIDER_EDITOR } from "../src/app/lib/model-providers-copy";
import { PROVIDER_DEPLOYMENTS as T, PROVIDER_MODELS } from "../src/app/lib/provider-models-copy";

// A custom endpoint that lists models maps its gateway's deployment ids to listed models and declares the
// gateway's own routes that name one. Every case runs against the real backend: the first saves a valid provider and
// puts the stored block back, the others are refused by the real server, which stores nothing it refuses.
test.describe.configure({ mode: "serial" });

const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };

// The stored block as it is, and a way to put it back: the first test writes through the real backend and leaves it
// as it found it.
async function storedProviders(page: Page): Promise<unknown[]> {
  const cur = await page.request.get("/api/v1/model-providers", { headers: auth });
  expect(cur.status()).toBe(200);
  return (await cur.json()).providers ?? [];
}

async function restoreProviders(page: Page, providers: unknown[]) {
  const cur = await page.request.get("/api/v1/model-providers", { headers: auth });
  const headers: Record<string, string> = { ...auth };
  const etag = cur.headers()["etag"];
  if (etag) headers["If-Match"] = etag;
  const res = await page.request.put("/api/v1/model-providers", { headers, data: { providers } });
  expect(res.status(), await res.text()).toBe(200);
}

// A route is the gateway's full path, base_url's path included.
const INFER = "/v1/deployments/{id}/infer";

// An endpoint with two listed models and each agent's default on the list, the dialog left open.
async function openNewEndpoint(page: Page): Promise<Locator> {
  await gotoConsole(page);
  await navToRoute(page, "/admin/settings");
  await expandCard(page, "Model providers");
  await page.getByRole("button", { name: "Add model provider" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }).click();
  await dialog.getByLabel("Name", { exact: true }).fill("Corp gateway");
  await dialog.getByLabel("Base URL").fill("https://gateway.corp.example/v1");
  const paths = dialog.getByLabel("Path", { exact: true });
  await paths.nth(0).fill("/anthropic");
  await paths.nth(1).fill("/v1");
  await dialog.getByRole("button", { name: PROVIDER_MODELS.ADD }).click();
  await dialog.getByRole("textbox", { name: PROVIDER_MODELS.ID_LABEL(1) }).fill("big-1");
  await dialog.getByRole("button", { name: PROVIDER_MODELS.ADD }).click();
  await dialog.getByRole("textbox", { name: PROVIDER_MODELS.ID_LABEL(2) }).fill("small-1");
  const agentModels = dialog.getByLabel(PROVIDER_EDITOR.MODEL, { exact: true });
  await agentModels.nth(0).fill("small-1");
  await agentModels.nth(1).fill("small-1");
  return dialog;
}

const save = (dialog: Locator) => dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();

test.describe("Settings: deployments on a provider", () => {
  test("an admin maps a deployment and declares a route, saves, and the reload shows both stored", async ({ page }) => {
    const before = await storedProviders(page);
    try {
      const dialog = await openNewEndpoint(page);
      await dialog.getByRole("button", { name: T.ADD_DEPLOYMENT }).click();
      await dialog.getByRole("textbox", { name: T.ID_LABEL(1) }).fill("dep-1");
      await dialog.getByRole("combobox", { name: T.MODEL_LABEL(1) }).selectOption("big-1");
      await dialog.getByRole("button", { name: T.ADD_ROUTE }).click();
      await dialog.getByRole("textbox", { name: T.PATH_LABEL(1) }).fill(INFER);
      await dialog.getByRole("combobox", { name: T.FORMAT_LABEL(1) }).selectOption("openai_chat");
      const put = page.waitForRequest((r) => r.method() === "PUT" && r.url().endsWith("/api/v1/model-providers"));
      await save(dialog);
      const sent = (await put).postDataJSON() as { providers: Array<Record<string, unknown>> };
      const gateway = sent.providers.find((p) => p.id === "corp-gateway")!;
      expect(gateway.deployments).toEqual([{ id: "dep-1", model: "big-1" }]);
      expect(gateway.deployment_routes).toEqual([{ path: INFER, shape: "openai_chat" }]);
      await expect(page.getByText("Provider saved.")).toBeVisible();

      await page.reload();
      await navToRoute(page, "/admin/settings");
      await expandCard(page, "Model providers");
      await page.getByRole("button", { name: /^Corp gateway/ }).click();
      const edit = page.getByRole("dialog");
      await expect(edit.getByRole("textbox", { name: T.ID_LABEL(1) })).toHaveValue("dep-1");
      await expect(edit.getByRole("combobox", { name: T.MODEL_LABEL(1) })).toHaveValue("big-1");
      await expect(edit.getByRole("textbox", { name: T.PATH_LABEL(1) })).toHaveValue(INFER);
      await expect(edit.getByRole("combobox", { name: T.FORMAT_LABEL(1) })).toHaveValue("openai_chat");
    } finally {
      await restoreProviders(page, before);
    }
  });

  test("a deployment whose model left the list is refused by the real server, and its row is marked", async ({ page }) => {
    const dialog = await openNewEndpoint(page);
    await dialog.getByRole("button", { name: T.ADD_DEPLOYMENT }).click();
    await dialog.getByRole("textbox", { name: T.ID_LABEL(1) }).fill("dep-1");
    await dialog.getByRole("combobox", { name: T.MODEL_LABEL(1) }).selectOption("big-1");
    await dialog.getByRole("button", { name: PROVIDER_MODELS.REMOVE(1) }).click();
    await save(dialog);
    const group = dialog.getByRole("group", { name: T.DEPLOYMENTS_LABEL, exact: true });
    await expect(group).toHaveAttribute("aria-invalid", "true");
    await expect(group).toContainText('deployments[0] "dep-1": model "big-1" is not one of models');
    await expect(dialog.getByRole("combobox", { name: T.MODEL_LABEL(1) })).toHaveAttribute("aria-invalid", "true");
    await expect(page.getByText("Provider saved.")).toHaveCount(0);
  });

  test("a route the gate already reads is refused by the real server, with its sentence and its row marked", async ({ page }) => {
    const dialog = await openNewEndpoint(page);
    await dialog.getByRole("button", { name: T.ADD_DEPLOYMENT }).click();
    await dialog.getByRole("textbox", { name: T.ID_LABEL(1) }).fill("dep-1");
    await dialog.getByRole("button", { name: T.ADD_ROUTE }).click();
    await dialog.getByRole("textbox", { name: T.PATH_LABEL(1) }).fill("/v1/deployments/{id}/chat/completions");
    await save(dialog);
    const group = dialog.getByRole("group", { name: T.ROUTES_LABEL, exact: true });
    await expect(group).toHaveAttribute("aria-invalid", "true");
    await expect(group).toContainText(
      'deployment_routes[0] "/v1/deployments/{id}/chat/completions" is a model or batch route the gate already reads, for some deployment id; list only the gateway\'s own operations',
    );
    await expect(dialog.getByRole("textbox", { name: T.PATH_LABEL(1) })).toHaveAttribute("aria-invalid", "true");
    await expect(dialog.getByRole("group", { name: T.DEPLOYMENTS_LABEL, exact: true })).not.toHaveAttribute("aria-invalid", "true");
  });

  test("at 64 deployments and at 4 routes Add is disabled, and the cap says so", async ({ page }) => {
    const dialog = await openNewEndpoint(page);
    const addDeployment = dialog.getByRole("button", { name: T.ADD_DEPLOYMENT });
    for (let i = 0; i < 64; i++) await addDeployment.click();
    await expect(addDeployment).toBeDisabled();
    await expect(dialog.getByText(T.DEPLOYMENTS_CAP, { exact: true })).toHaveCount(1);
    const addRoute = dialog.getByRole("button", { name: T.ADD_ROUTE });
    for (let i = 0; i < 4; i++) await addRoute.click();
    await expect(addRoute).toBeDisabled();
    await expect(dialog.getByText(T.ROUTES_CAP, { exact: true })).toHaveCount(1);
  });

  test("an Anthropic API key provider shows no deployments section", async ({ page }) => {
    await gotoConsole(page);
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: "Add model provider" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }).click();
    await dialog.getByRole("button", { name: PROVIDER_MODELS.ADD }).click();
    await expect(dialog.getByRole("textbox", { name: PROVIDER_MODELS.ID_LABEL(1) })).toBeVisible();
    await expect(dialog.getByText(T.DEPLOYMENTS_LABEL, { exact: true })).toHaveCount(0);
    await expect(dialog.getByText(T.ROUTES_LABEL, { exact: true })).toHaveCount(0);
  });
});
