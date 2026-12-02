/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Locator, Page } from "@playwright/test";
import { test, expect, expandCard, gotoConsole, navToRoute } from "./fixtures";
import { MODEL_PROVIDERS, PROVIDER_EDITOR } from "../src/app/lib/model-providers-copy";
import { PROVIDER_DEPLOYMENTS as T, PROVIDER_MODELS } from "../src/app/lib/provider-models-copy";

// A custom endpoint that lists models maps its gateway's deployment ids to listed models and declares the
// gateway's own routes that name one. The first test stubs the save route, so the shared backend's providers are
// left as they were found; the refusals come from the real server, which stores nothing it refuses.

type Doc = { providers?: Array<Record<string, unknown>> };

async function stubProviders(page: Page) {
  let stored: Doc = {};
  const puts: Doc[] = [];
  await page.route("**/api/v1/model-providers", async (route) => {
    const req = route.request();
    if (req.method() === "PUT") {
      puts.push(req.postDataJSON());
      stored = puts[puts.length - 1];
    }
    await route.fulfill({
      status: 200,
      headers: { ETag: '"p1"' },
      json: req.method() === "PUT" ? stored : { ...stored, connected_people: {} },
    });
  });
  return puts;
}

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
    const puts = await stubProviders(page);
    const dialog = await openNewEndpoint(page);
    await dialog.getByRole("button", { name: T.ADD_DEPLOYMENT }).click();
    await dialog.getByRole("textbox", { name: T.ID_LABEL(1) }).fill("dep-1");
    await dialog.getByRole("combobox", { name: T.MODEL_LABEL(1) }).selectOption("big-1");
    await dialog.getByRole("button", { name: T.ADD_ROUTE }).click();
    await dialog.getByRole("textbox", { name: T.PATH_LABEL(1) }).fill("/deployments/{id}/infer");
    await dialog.getByRole("combobox", { name: T.FORMAT_LABEL(1) }).selectOption("openai_chat");
    await save(dialog);
    await expect.poll(() => puts.length).toBe(1);
    expect(puts[0].providers![0].deployments).toEqual([{ id: "dep-1", model: "big-1" }]);
    expect(puts[0].providers![0].deployment_routes).toEqual([{ path: "/deployments/{id}/infer", shape: "openai_chat" }]);

    await page.reload();
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: /^Corp gateway/ }).click();
    const edit = page.getByRole("dialog");
    await expect(edit.getByRole("textbox", { name: T.ID_LABEL(1) })).toHaveValue("dep-1");
    await expect(edit.getByRole("combobox", { name: T.MODEL_LABEL(1) })).toHaveValue("big-1");
    await expect(edit.getByRole("textbox", { name: T.PATH_LABEL(1) })).toHaveValue("/deployments/{id}/infer");
    await expect(edit.getByRole("combobox", { name: T.FORMAT_LABEL(1) })).toHaveValue("openai_chat");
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
    await dialog.getByRole("textbox", { name: T.PATH_LABEL(1) }).fill("/deployments/{id}/chat/completions");
    await save(dialog);
    const group = dialog.getByRole("group", { name: T.ROUTES_LABEL, exact: true });
    await expect(group).toHaveAttribute("aria-invalid", "true");
    await expect(group).toContainText(
      'deployment_routes[0] "/deployments/{id}/chat/completions" is a model or batch route the gate already reads, for some deployment id; list only the gateway\'s own operations',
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
