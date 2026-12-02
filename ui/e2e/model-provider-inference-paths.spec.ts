/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Page } from "@playwright/test";
import { test, expect, expandCard, gotoConsole, navToRoute } from "./fixtures";
import { PROVIDER_EDITOR } from "../src/app/lib/model-providers-copy";

// A provider with a base URL lists inference paths: model routes on its host whose answers the meter reads, each
// with a usage format. The save carries them, a reload shows them stored, a server refusal marks the group and
// shows the server's sentence once, and renaming the provider keeps them. The save route is stubbed, so the
// shared backend's providers are left as they were found. Labels are matched exactly: "Inference path 1" is not
// "Inference paths".

type Doc = { providers?: Array<Record<string, unknown>> };

async function stubProviders(page: Page, opts: { refuse?: string } = {}) {
  let stored: Doc = {};
  const puts: Doc[] = [];
  await page.route("**/api/v1/model-providers", async (route) => {
    const req = route.request();
    if (req.method() === "PUT") {
      if (opts.refuse) {
        await route.fulfill({
          status: 400,
          json: { message: opts.refuse, reason: "model_provider_inference_path_invalid", field: "inference_paths" },
        });
        return;
      }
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

async function openNewEndpoint(page: Page) {
  await gotoConsole(page);
  await navToRoute(page, "/admin/settings");
  await expandCard(page, "Model providers");
  await page.getByRole("button", { name: "Add model provider" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: "Your own endpoint" }).click();
  await dialog.getByLabel("Name", { exact: true }).fill("Corp gateway");
  await dialog.getByLabel("Base URL").fill("https://gateway.corp.example/v1");
  const paths = dialog.getByLabel("Path", { exact: true });
  await paths.nth(0).fill("/anthropic");
  await paths.nth(1).fill("/v1");
  return dialog;
}

test.describe("Settings: inference paths on a provider", () => {
  test("an admin adds a path and a format, saves, and the reload shows it stored", async ({ page }) => {
    const puts = await stubProviders(page);
    const dialog = await openNewEndpoint(page);
    await dialog.getByRole("button", { name: PROVIDER_EDITOR.INFERENCE_ADD }).click();
    await dialog.getByLabel(PROVIDER_EDITOR.INFERENCE_PATH_NAME(1), { exact: true }).fill("/inference/{deployment}/infer");
    await dialog.getByLabel(PROVIDER_EDITOR.INFERENCE_SHAPE_NAME(1), { exact: true }).selectOption("ollama");
    await dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();
    await expect.poll(() => puts.length).toBe(1);
    expect(puts[0].providers![0].inference_paths).toEqual([{ path: "/inference/{deployment}/infer", shape: "ollama" }]);

    await page.reload();
    await navToRoute(page, "/admin/settings");
    await expandCard(page, "Model providers");
    await page.getByRole("button", { name: /^Corp gateway/ }).click();
    const edit = page.getByRole("dialog");
    await expect(edit.getByLabel(PROVIDER_EDITOR.INFERENCE_PATH_NAME(1), { exact: true })).toHaveValue("/inference/{deployment}/infer");
    await expect(edit.getByLabel(PROVIDER_EDITOR.INFERENCE_SHAPE_NAME(1), { exact: true })).toHaveValue("ollama");
  });

  test("a path the server refuses shows its sentence once and marks the group", async ({ page }) => {
    const sentence =
      'invalid model providers: model_providers: "corp-gateway": inference_paths[1] "/inference/{deployment}/infer" matches the same paths as inference_paths[0] "/inference/prod/infer"';
    await stubProviders(page, { refuse: sentence });
    const dialog = await openNewEndpoint(page);
    for (const [n, path] of [
      [1, "/inference/prod/infer"],
      [2, "/inference/{deployment}/infer"],
    ] as const) {
      await dialog.getByRole("button", { name: PROVIDER_EDITOR.INFERENCE_ADD }).click();
      await dialog.getByLabel(PROVIDER_EDITOR.INFERENCE_PATH_NAME(n), { exact: true }).fill(path);
    }
    await dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();
    await expect(dialog.getByText(sentence)).toHaveCount(1);
    await expect(dialog.getByRole("group", { name: PROVIDER_EDITOR.INFERENCE_LABEL, exact: true })).toHaveAttribute("aria-invalid", "true");
    await expect(dialog.getByLabel(PROVIDER_EDITOR.INFERENCE_PATH_NAME(1), { exact: true })).not.toHaveAttribute("aria-invalid", "true");
  });

  test("editing the provider's name keeps the stored inference paths", async ({ page }) => {
    const puts = await stubProviders(page);
    const dialog = await openNewEndpoint(page);
    await dialog.getByRole("button", { name: PROVIDER_EDITOR.INFERENCE_ADD }).click();
    await dialog.getByLabel(PROVIDER_EDITOR.INFERENCE_PATH_NAME(1), { exact: true }).fill("/inference/{deployment}/infer");
    await dialog.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();
    await expect.poll(() => puts.length).toBe(1);

    await page.getByRole("button", { name: /^Corp gateway/ }).click();
    const edit = page.getByRole("dialog");
    await edit.getByLabel("Name", { exact: true }).fill("Corp gateway two");
    await edit.getByRole("button", { name: PROVIDER_EDITOR.SAVE, exact: true }).click();
    await expect.poll(() => puts.length).toBe(2);
    expect(puts[1].providers![0].name).toBe("Corp gateway two");
    expect(puts[1].providers![0].inference_paths).toEqual([{ path: "/inference/{deployment}/infer", shape: "openai_chat" }]);
  });
});
