/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The policy stamp on a held host request, against the real backend (rows seeded through SQL, as approvals.spec.ts does,
// since the console cannot raise a proxy hold):
//   (a) a PENDING row raised under a policy that is no longer in force: the list says policy_changed and not
//       decidable, the card wears the banner and its buttons are off, and a decide through the API answers 409
//       approval_policy_changed and closes the row.
//   (b) an exact host row on the current policy (generation 1): the card shows the origin and the fingerprints, never
//       the query or body text, and Approve posts decision_scope "once". The decide route is stubbed in the browser, so
//       this pins what the console sends, not what the server does with it.
//   (c) the rule editor on a custom component offers "Approve each", and a saved rule shows it after a reload.
// Serial, one backend: the component-rules switch is put back as it was found, and every row and component made here is
// deleted, whatever failed.
import { createHash, randomUUID } from "node:crypto";
import type { APIRequestContext, Page } from "@playwright/test";
import { test, expect, ADMIN_TOKEN, consoleAPI, gotoConsole, navTo, navToRoute, sql } from "./fixtures";
import { APPROVAL_HOST_EXACT as EX, APPROVAL_MCP_CALL, APPROVAL_POLICY } from "../src/app/components/wardyn/copy/approvals";
import { HOST_CALL_CARD } from "../src/app/components/wardyn/copy/files-review";
import { COMPONENTS_ADMIN } from "../src/app/components/wardyn/copy/components-admin";
import { REQUEST_RULES } from "../src/app/components/screens/components/request-rules-field";
import { SERVER_OWNED_SITE_CONFIG_KEYS } from "../src/app/lib/types/site";
import type { HostExactCall } from "../src/app/lib/types";

test.describe.configure({ mode: "serial" });

const admin = { Authorization: `Bearer ${ADMIN_TOKEN}` };
const HOST = "stamp-e2e.example.test";
const suffix = randomUUID().slice(0, 8);
const hex = (seed: string): string => createHash("sha256").update(seed).digest("hex");

// The run the seeded rows belong to, forced into RUNNING: a card draws no buttons once its run has ended.
function runningRunId(): string {
  const id = sql("SELECT id FROM agent_runs ORDER BY created_at LIMIT 1");
  if (!id) throw new Error("no seeded runs found; is the backend up and seeded?");
  sql(`UPDATE agent_runs SET state = 'RUNNING' WHERE id = '${id}'`);
  return id;
}

// Go's types.HostExactKey: the SHA-256 of the length-prefixed tag, host, method, path and the eleven exact values.
function exactKey(host: string, method: string, path: string, e: HostExactCall): string {
  const h = createHash("sha256");
  for (const part of [
    "wardyn.host-call.exact.v1", host, method, path,
    e.scheme, String(e.port), e.instance, e.query_sha256, String(e.query_bytes), e.media_type,
    e.content_type_sha256, String(e.content_type_bytes), e.content_encoding, e.body_sha256, String(e.body_bytes),
  ]) {
    h.update(`${Buffer.byteLength(part)}:`);
    h.update(part);
    h.update("\n");
  }
  return h.digest("hex");
}

const seeded: string[] = [];

// Insert a PENDING tool_call host row under the given policy stamp and return its id.
function seedHostRow(opts: { path: string; scope: Record<string, unknown>; generation: number; digest: string }): string {
  const id = randomUUID();
  const scope = JSON.stringify(opts.scope).replace(/'/g, "''");
  sql(
    `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, policy_generation, policy_digest)
     VALUES ('${id}', '${runningRunId()}', 'tool_call', '${scope}'::jsonb, 'PENDING', now(), ${opts.generation}, '${opts.digest}')`,
  );
  seeded.push(id);
  return id;
}

interface ListedApproval {
  id: string;
  state: string;
  policy_changed?: boolean;
  decidable?: boolean;
}

async function listed(page: Page, id: string): Promise<ListedApproval | undefined> {
  const res = await consoleAPI(page, "GET", "/api/v1/approvals?state=PENDING");
  expect(res.status, res.text).toBe(200);
  return (JSON.parse(res.text) as ListedApproval[]).find((a) => a.id === id);
}

test.afterEach(() => {
  for (const id of seeded.splice(0)) sql(`DELETE FROM approvals WHERE id = '${id}'`);
});

test("a row raised under a policy no longer in force wears the banner, has its buttons off, and answers 409 to a decide", async ({ page }) => {
  const path = `/v1/stale-${suffix}`;
  const digest = hex(`stale-${suffix}`);
  // Generation 7 is never the seeded run's current one, so the row is stale from the start.
  const id = seedHostRow({
    path,
    generation: 7,
    digest,
    scope: { host: HOST, method: "POST", path, call_sha256: hex(`stale-key-${suffix}`), hold_seconds: 90 },
  });

  await gotoConsole(page);
  const row = await listed(page, id);
  expect(row, "the seeded row is in the pending list").toBeTruthy();
  expect(row?.policy_changed).toBe(true);
  expect(row?.decidable).toBe(false);

  await navTo(page, "Approvals");
  const card = page.getByTestId("host-call-card").filter({ hasText: path });
  await expect(card).toBeVisible();
  await expect(card.getByTestId("policy-stamp")).toContainText(APPROVAL_POLICY.STAMP_RUN(7, digest.slice(0, 12)));
  await expect(card.getByTestId("policy-changed-banner")).toHaveText(APPROVAL_POLICY.BANNER);
  await expect(card.getByRole("button", { name: HOST_CALL_CARD.APPROVE })).toBeDisabled();
  await expect(card.getByRole("button", { name: APPROVAL_MCP_CALL.DENY })).toBeDisabled();

  // The API refuses the decision too, with the reason the console matches on, and closes the row.
  const decide = await consoleAPI(page, "POST", `/api/v1/approvals/${id}/approve`, { reason: "e2e stale decide" });
  expect(decide.status, decide.text).toBe(409);
  expect(JSON.parse(decide.text)).toMatchObject({ reason: "approval_policy_changed", error: APPROVAL_POLICY.TOAST_CHANGED });
  expect(sql(`SELECT state FROM approvals WHERE id = '${id}'`)).toBe("CANCELLED");
});

test("an exact host row shows its origin and fingerprints, and Approve posts decision_scope once", async ({ page }) => {
  const path = `/v1/exact-${suffix}`;
  const digest = hex(`current-${suffix}`);
  const exact: HostExactCall = {
    scheme: "https",
    port: 443,
    instance: hex(`instance-${suffix}`).slice(0, 32),
    query_sha256: hex(`query-${suffix}`),
    query_bytes: 18,
    media_type: "application/json",
    content_type_sha256: hex(`content-type-${suffix}`),
    content_type_bytes: 16,
    content_encoding: "",
    body_sha256: hex(`body-${suffix}`),
    body_bytes: 512,
  };
  const id = seedHostRow({
    path,
    generation: 1,
    digest,
    scope: { host: HOST, method: "POST", path, call_sha256: exactKey(HOST, "POST", path, exact), hold_seconds: 90, exact },
  });

  // Stub the decide route: this pins the request body the console sends.
  let posted: Record<string, unknown> | undefined;
  await page.route(`**/api/v1/approvals/${id}/approve`, async (route) => {
    posted = route.request().postDataJSON() as Record<string, unknown>;
    await route.fulfill({ body: JSON.stringify({ id, state: "APPROVED" }), contentType: "application/json" });
  });

  await gotoConsole(page);
  expect((await listed(page, id))?.policy_changed ?? false).toBe(false);
  await navTo(page, "Approvals");
  const card = page.getByTestId("host-call-card").filter({ hasText: path });
  await expect(card).toBeVisible();
  await expect(card).toContainText(EX.TITLE);
  await expect(card).toContainText(EX.BADGE);
  await expect(card).toContainText(`https://${HOST}:443 · POST ${path}`);
  await expect(card.getByTestId("policy-stamp")).toContainText(APPROVAL_POLICY.STAMP_RUN(1, digest.slice(0, 12)));
  await expect(card.getByTestId("policy-changed-banner")).toHaveCount(0);

  const fingerprints = card.getByTestId("host-call-exact");
  await expect(fingerprints).toContainText(EX.INSTANCE(exact.instance.slice(0, 12)));
  await expect(fingerprints).toContainText(EX.QUERY("18", exact.query_sha256.slice(0, 12)));
  await expect(fingerprints).toContainText(EX.BODY("512", "", "application/json", exact.body_sha256.slice(0, 12)));
  await expect(fingerprints).toContainText(EX.CONTENT_TYPE("16", exact.content_type_sha256.slice(0, 12)));
  await expect(fingerprints).toContainText(EX.ENCODING(""));
  await expect(card).toContainText(EX.BLAST);
  // The card has one approve button, and no run choice.
  await expect(card.getByRole("button", { name: HOST_CALL_CARD.APPROVE })).toHaveCount(0);
  await expect(card.getByRole("button", { name: HOST_CALL_CARD.APPROVE_ONCE })).toHaveCount(0);

  await card.getByRole("button", { name: EX.APPROVE }).click();
  await expect.poll(() => posted).toBeTruthy();
  expect(posted).toMatchObject({ decision_scope: "once" });
  expect(posted).not.toHaveProperty("decision_expires_at");
});

// ---- (c) the rule editor ---------------------------------------------------------------------------------------------

interface StoredComponent {
  id: string;
  name: string;
  definition: { request_rules?: { host: string; effect: string }[] };
}

const RULES_HOST = "approve-each-e2e.example";
const COMPONENT = `e2e approve each ${suffix}`;
let switchWasOn = false;

async function readSwitch(request: APIRequestContext): Promise<{ on: boolean; body: Record<string, unknown>; etag: string }> {
  const res = await request.get("/api/v1/site-config", { headers: admin });
  expect(res.status(), await res.text()).toBe(200);
  const body = (await res.json()) as Record<string, unknown>;
  const features = body.features as { component_request_rules?: { enabled?: boolean } } | undefined;
  return { on: features?.component_request_rules?.enabled === true, body, etag: res.headers()["etag"] ?? "" };
}

async function setSwitch(request: APIRequestContext, enabled: boolean): Promise<void> {
  const { body, etag } = await readSwitch(request);
  for (const k of SERVER_OWNED_SITE_CONFIG_KEYS) delete body[k];
  const put = await request.put("/api/v1/site-config", {
    headers: { ...admin, "If-Match": etag },
    data: { ...body, features: { component_request_rules: { enabled } } },
  });
  expect(put.status(), await put.text()).toBe(200);
  expect((await readSwitch(request)).on).toBe(enabled);
}

async function orgComponent(request: APIRequestContext, name: string): Promise<StoredComponent | undefined> {
  const res = await request.get("/api/v1/components", { headers: admin });
  expect(res.status(), await res.text()).toBe(200);
  return ((await res.json()) as StoredComponent[]).find((c) => c.name === name);
}

test("the rule editor offers Approve each, and a saved rule shows it after a reload", async ({ page, request }) => {
  switchWasOn = (await readSwitch(request)).on;
  try {
    await setSwitch(request, true);
    await gotoConsole(page, "admin");
    await navToRoute(page, "/admin/components");
    await page.getByRole("button", { name: COMPONENTS_ADMIN.ADD }).click();
    const create = page.getByRole("dialog", { name: COMPONENTS_ADMIN.EDITOR_NEW });
    await create.locator("#component-name").fill(COMPONENT);
    await create.locator("#component-hosts").fill(RULES_HOST);
    await create.getByRole("button", { name: REQUEST_RULES.ADD }).click();
    await create.getByRole("combobox", { name: REQUEST_RULES.HOST_OF(1) }).click();
    await page.getByRole("option", { name: RULES_HOST, exact: true }).click();

    const effect = create.getByRole("group", { name: REQUEST_RULES.EFFECT_OF(1) });
    for (const label of [REQUEST_RULES.ALLOW, REQUEST_RULES.HOLD, REQUEST_RULES.APPROVE_EACH, REQUEST_RULES.DENY]) {
      await expect(effect.getByRole("button", { name: label, exact: true })).toBeVisible();
    }
    await effect.getByRole("button", { name: REQUEST_RULES.APPROVE_EACH, exact: true }).click();
    await expect(effect.getByRole("button", { name: REQUEST_RULES.APPROVE_EACH, exact: true })).toHaveAttribute("aria-pressed", "true");
    await expect(create.getByText(REQUEST_RULES.APPROVE_EACH_HINT)).toBeVisible();
    await create.getByRole("textbox", { name: REQUEST_RULES.METHODS_OF(1) }).fill("POST");
    await create.getByRole("textbox", { name: REQUEST_RULES.PATHS_OF(1) }).fill("/v1");
    await create.getByRole("button", { name: COMPONENTS_ADMIN.SAVE, exact: true }).click();
    await expect(page.getByText(COMPONENTS_ADMIN.SAVED_TOAST)).toBeVisible();
    await expect
      .poll(async () => (await orgComponent(request, COMPONENT))?.definition.request_rules)
      .toMatchObject([{ host: RULES_HOST, effect: "approve_each" }]);

    await page.reload();
    await page.getByRole("button", { name: COMPONENTS_ADMIN.EDIT_ARIA(COMPONENT) }).click();
    const edit = page.getByRole("dialog", { name: COMPONENTS_ADMIN.EDITOR_EDIT });
    await expect(edit.getByTestId("request-rule")).toHaveCount(1);
    const saved = edit.getByRole("group", { name: REQUEST_RULES.EFFECT_OF(1) });
    await expect(saved.getByRole("button", { name: REQUEST_RULES.APPROVE_EACH, exact: true })).toHaveAttribute("aria-pressed", "true");
    await expect(saved.getByRole("button", { name: REQUEST_RULES.HOLD, exact: true })).toHaveAttribute("aria-pressed", "false");
    await expect(edit.getByText(REQUEST_RULES.APPROVE_EACH_HINT)).toBeVisible();
  } finally {
    const made = await orgComponent(request, COMPONENT);
    if (made) await request.delete(`/api/v1/components/${made.id}`, { headers: admin });
    await setSwitch(request, switchWasOn);
  }
});
