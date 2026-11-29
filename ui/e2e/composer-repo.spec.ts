/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The AI composer's repository draft (#4435): a new draft's entry offers the repository picker, the files the server
// fetched wait on screen while the session fetches, and nothing is confirmed until Send files, which names the digest
// of the preview the person started from. The seeded backend has no assistant provider and no repository to read, so
// the assistant's reads and writes and the workspace list are answered here. The page reads the session's events by
// long-poll (no EventSource), the fallback composer-stream.ts uses, so each answer is one JSON page.
import { test, expect, gotoConsole, navToRoute } from "./fixtures";
import { ASSISTANT } from "../src/app/components/wardyn/copy/assistant";

const SESSION_ID = "5b1d2f3a-0000-4000-8000-0000000000c1";
const RUN_ID = "a1111111-1111-4111-8111-1111111111c1";
const WORKSPACE_ID = "00000000-0000-4000-8000-0000000000c1";
const REPO = "github.com/example-org/payments-ledger";
const view = { id: SESSION_ID, provider: "Org provider", model: "model-name", letters: {} };
const event = (seq: number, kind: string, payload: Record<string, unknown>) => ({ seq, kind, payload, created_at: new Date(0).toISOString() });

test("the composer offers a repository and its build files to confirm before anything is sent", async ({ page }) => {
  const sent: { create: unknown[]; confirm: unknown[] } = { create: [], confirm: [] };
  await page.addInitScript(() => {
    (window as unknown as { EventSource?: unknown }).EventSource = undefined;
  });
  await page.route(/\/api\/v1\/me\/assistant\?/, (route) => route.fulfill({ json: { state: "ready", provider_name: "Org provider", model: "model-name" } }));
  await page.route(/\/api\/v1\/assistant\/preview$/, (route) =>
    route.fulfill({ json: { provider: "Org provider", model: "model-name", sections: [{ label: "Your unit", text: "ceiling: github.com", untrusted: false }], digest: "digest-1", letters: {}, never_sent: [], tools: ["read"] } }),
  );
  await page.route(/\/api\/v1\/workspaces(\?|$)/, (route) =>
    route.request().method() === "GET"
      ? route.fulfill({ json: [{ id: WORKSPACE_ID, name: "Payments", available_to_you: true, sources: [{ type: "repo", source: REPO, admitted: true }] }] })
      : route.fallback(),
  );
  await page.route(/\/api\/v1\/assistant\/sessions$/, (route) => {
    sent.create.push(route.request().postDataJSON());
    return route.fulfill({ status: 201, json: { ...view, state: "fetching" } });
  });
  await page.route(new RegExp(`/api/v1/assistant/sessions/${SESSION_ID}/build-files/confirm$`), (route) => {
    sent.confirm.push(route.request().postDataJSON());
    return route.fulfill({ json: { ...view, state: "starting", run_id: RUN_ID, preview_digest: "digest-2" } });
  });
  await page.route(new RegExp(`/api/v1/assistant/sessions/${SESSION_ID}/events\\?`), async (route) => {
    if (new URL(route.request().url()).searchParams.get("after") === "0") {
      const files = { files: [{ name: "Dockerfile", bytes: 812 }, { name: "package.json", bytes: 1500 }], skipped: [], held_back: [] };
      return route.fulfill({ json: { events: [event(1, "state", { state: "fetching" }), event(2, "build_files", files)], state: "fetching", letters: {} } });
    }
    // A long-poll with nothing new answers after a while, as the server's does.
    await new Promise((resolve) => setTimeout(resolve, 1000));
    // The page may be gone by then: the fixture's unrouteAll ignores errors, and this answer does too.
    return route.fulfill({ json: { events: [], state: sent.confirm.length ? "starting" : "fetching", letters: {} } }).catch(() => {});
  });

  await gotoConsole(page);
  await navToRoute(page, "/compose?kind=run");

  const picker = page.getByTestId("composer-repo-picker");
  await picker.getByLabel(ASSISTANT.REPO_WORKSPACE, { exact: true }).selectOption(WORKSPACE_ID);
  await picker.getByLabel(ASSISTANT.REPO_SOURCE, { exact: true }).selectOption(REPO);
  await picker.getByRole("button", { name: ASSISTANT.FETCH_BUILD_FILES }).click();

  const confirm = page.getByTestId("composer-repo-confirm");
  await expect(confirm.getByRole("heading", { name: ASSISTANT.SEND_FILES_TITLE(2, "Org provider · model-name") })).toBeVisible();
  await expect(confirm.getByText("Dockerfile", { exact: true })).toBeVisible();
  expect(sent.create).toEqual([{ purpose: "compose", target: { kind: "run" }, preview_digest: "digest-1", expected_previous: "", workspace_id: WORKSPACE_ID, repo: REPO }]);
  expect(sent.confirm).toEqual([]);

  await confirm.getByRole("button", { name: ASSISTANT.SEND_FILES }).click();
  await expect(confirm).toBeHidden();
  expect(sent.confirm).toEqual([{ preview_digest: "digest-1" }]);
  await expect(page.getByTestId("composer-starting").getByRole("link", { name: ASSISTANT.OPEN_RUN })).toHaveAttribute("href", `/runs/${RUN_ID}`);
});
