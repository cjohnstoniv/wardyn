/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The AI composer's template draft saved twice in one session: the second save names the revision the first one made,
// so it does not conflict with the session's own save, and a new template's second save updates the template the first
// one made instead of making another, with its checks on that template. The seeded backend has no assistant provider,
// so the assistant's reads and writes and the template routes are answered here. The page reads the session's events
// by long-poll (no EventSource), the fallback composer-stream.ts uses, so each answer is one JSON page.
import type { Page, Request } from "@playwright/test";
import { test, expect, gotoConsole, navToRoute } from "./fixtures";
import { ASSISTANT } from "../src/app/components/wardyn/copy/assistant";
import { NR_SAVE } from "../src/app/components/wardyn/copy/new-run/save";

const SESSION_ID = "5b1d2f3a-0000-4000-8000-0000000000d1";
const TEMPLATE_ID = "7c2e3f4a-0000-4000-8000-0000000000d1";
const MADE_ID = "7c2e3f4a-0000-4000-8000-0000000000d2";
const view = { id: SESSION_ID, provider: "Org provider", model: "model-name", letters: {} };
const event = (seq: number, kind: string, payload: Record<string, unknown>) => ({ seq, kind, payload, created_at: new Date(0).toISOString() });
const DOC = { api_version: "wardyn/v1", kind: "RunTemplate", name: "Frontend", coverage: "full", intent: { interactive: true, no_repositories_or_drives: true } };
const NEW_DOC = { ...DOC, name: "Frontend 2", intent: { ...DOC.intent, image: "node:22" } };
const PROPOSAL = { parts: [{ section: "name", value: "Frontend 2" }, { section: "document", value: NEW_DOC }], dropped: [] };
const VALID = { valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] };

type Save = { method: string; url: string; body: Record<string, unknown> };
type Stubbed = { saves: Save[]; checked: (string | undefined)[] };

/** The assistant and the template routes; each template save is kept and answered with the next revision. */
async function stub(page: Page, stored: number | null): Promise<Stubbed> {
  const saves: Save[] = [];
  const checked: (string | undefined)[] = [];
  let revision = stored ?? 0;
  await page.addInitScript(() => {
    (window as unknown as { EventSource?: unknown }).EventSource = undefined;
  });
  await page.route(/\/api\/v1\/me\/assistant\?/, (route) => route.fulfill({ json: { state: "ready", provider_name: "Org provider", model: "model-name" } }));
  await page.route(/\/api\/v1\/assistant\/preview$/, (route) =>
    route.fulfill({ json: { provider: "Org provider", model: "model-name", sections: [], digest: "digest-1", letters: {}, never_sent: [], tools: ["read"] } }),
  );
  await page.route(/\/api\/v1\/assistant\/sessions$/, (route) => route.fulfill({ status: 201, json: { ...view, state: "starting" } }));
  await page.route(new RegExp(`/api/v1/assistant/sessions/${SESSION_ID}/edits$`), (route) => route.fulfill({ status: 202, json: { seq: 3 } }));
  await page.route(/\/api\/v1\/assistant\/checks$/, (route) => {
    checked.push((route.request().postDataJSON() as { target?: string }).target);
    return route.fulfill({ json: VALID });
  });
  await page.route(new RegExp(`/api/v1/assistant/sessions/${SESSION_ID}/events\\?`), async (route) => {
    if (new URL(route.request().url()).searchParams.get("after") === "0") {
      return route.fulfill({ json: { events: [event(1, "state", { state: "ready" }), event(2, "proposal", PROPOSAL)], state: "ready", letters: {} } });
    }
    // A long-poll with nothing new answers after a while, as the server's does.
    await new Promise((resolve) => setTimeout(resolve, 1000));
    // The page may be gone by then: the fixture's unrouteAll ignores errors, and this answer does too.
    return route.fulfill({ json: { events: [], state: "ready", letters: {} } }).catch(() => {});
  });
  const summary = { id: TEMPLATE_ID, revision, scope: "person", name: "Frontend", kind: "template" };
  await page.route(/\/api\/v1\/templates(\/[^?]*)?(\?.*)?$/, (route, req: Request) => {
    const path = new URL(req.url()).pathname;
    if (req.method() === "GET" && path.endsWith("/templates")) return route.fulfill({ json: { templates: stored === null ? [] : [{ ...summary, revision: stored }], publish: {} } });
    if (req.method() === "GET" && path.includes("/revisions/")) return route.fulfill({ json: { ...summary, document: DOC } });
    if (req.method() === "PUT" || req.method() === "POST") {
      const body = req.postDataJSON() as Record<string, unknown>;
      saves.push({ method: req.method(), url: path, body });
      revision += 1;
      const id = req.method() === "POST" ? MADE_ID : path.split("/").pop();
      return route.fulfill({ status: req.method() === "POST" ? 201 : 200, json: { ...summary, ...body, id, revision, coverage: "full", writable: true } });
    }
    return route.fallback();
  });
  return { saves, checked };
}

/** Start the session, accept the name, save; then accept the document and save again. */
async function saveTwice(page: Page) {
  await page.getByRole("button", { name: ASSISTANT.START, exact: true }).click();
  const part = (section: string) => page.locator(`[data-section=${section}]`).getByRole("button", { name: ASSISTANT.PART_ACCEPT, exact: true });
  const save = page.getByTestId("composer-save").getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE });
  await part("name").click();
  await expect(save).toBeEnabled();
  await save.click();
  await expect(page.getByTestId("composer-save").getByText(ASSISTANT.SAVED)).toBeVisible();
  await part("document").click();
  await expect(save).toBeEnabled();
  await save.click();
  await expect(page.getByTestId("composer-save").getByText(ASSISTANT.SAVED)).toBeVisible();
}

test("a stored template saved twice in one session names the revision its first save made", async ({ page }) => {
  const { saves } = await stub(page, 7);
  await gotoConsole(page);
  await navToRoute(page, `/compose?kind=template&id=${TEMPLATE_ID}`);
  await saveTwice(page);
  expect(saves.map((s) => [s.method, s.url, s.body.expected_revision])).toEqual([
    ["PUT", `/api/v1/templates/${TEMPLATE_ID}`, 7],
    ["PUT", `/api/v1/templates/${TEMPLATE_ID}`, 8],
  ]);
});

test("a new template saved twice in one session updates the template its first save made", async ({ page }) => {
  const { saves, checked } = await stub(page, null);
  await gotoConsole(page);
  await navToRoute(page, "/compose?kind=template");
  await saveTwice(page);
  expect(saves.map((s) => [s.method, s.url, s.body.expected_revision])).toEqual([
    ["POST", "/api/v1/templates", undefined],
    ["PUT", `/api/v1/templates/${MADE_ID}`, 1],
  ]);
  // The checks of the second edit judge the template the first save made.
  expect(checked[0]).toBeUndefined();
  expect(checked.at(-1)).toBe(MADE_ID);
});
