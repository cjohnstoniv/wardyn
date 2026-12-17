/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// E2E coverage for the admin "Credentials" page (design F-1/F-2,
// packet F §4) and its erase flow (F-5/F-6, packet F §5) —
// src/app/components/screens/credentials.tsx.
//
// Real backend, no stubbed routes: a genuine model-provider config (PUT
// /model-providers as the admin bearer), a genuine per-person credential (PUT
// /model-providers/{id}/credential as that person's own api_tokens row — the
// #698 pattern model-provider-cases.spec.ts already uses), then the actual
// security_admin session (asRealSecurityAdmin) reading GET
// /model-providers/credentials and erasing with DELETE
// /people/{principal}/credentials — CS-5/CS-6, already shipped; this spec pins
// the console built on top of them.
import { createHash, randomBytes } from "node:crypto";
import type { APIRequestContext, Locator, Page } from "@playwright/test";
import { ERASE, ERASE_DATA, INVENTORY } from "../src/app/components/wardyn/copy/credentials";
import { test, expect, ADMIN_TOKEN, asRealMember, asRealSecurityAdmin, consoleAPI, gotoConsole, navTo, sql } from "./fixtures";

const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };

async function putModelProviders(ctx: APIRequestContext, providers: unknown[]): Promise<void> {
  const cur = await ctx.get("/api/v1/model-providers", { headers: auth });
  const etag = cur.headers()["etag"] ?? null;
  const headers: Record<string, string> = { ...auth };
  if (etag) headers["If-Match"] = etag;
  const res = await ctx.put("/api/v1/model-providers", { headers, data: { providers } });
  expect(res.status(), await res.text()).toBe(200);
}

// A genuine per-person caller with a DISTINCT subject and email — the same
// api_tokens shape e2e-backend.sh seeds e2e-member/e2e-security-admin with —
// so the inventory row's person (subject) and email (design F-2) are two
// different strings a reader could tell apart, not one string doing both jobs.
function seedPerson(): { auth: { Authorization: string }; subject: string; email: string } {
  const raw = `wdn_${randomBytes(32).toString("hex")}`;
  const hash = createHash("sha256").update(raw).digest("hex");
  const subject = `e2e-cred-subject-${hash.slice(0, 8)}`;
  const email = `cred-owner-${hash.slice(0, 8)}@e2e.wardyn.invalid`;
  sql(
    `INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, created_at)
     VALUES (gen_random_uuid(), '${subject}', '${email}', 'user', 'standard', '[]'::jsonb, false, 'e2e', '${hash}', now())`,
  );
  return { auth: { Authorization: `Bearer ${raw}` }, subject, email };
}

// Removes every key-domain assignment, as the signed-in security admin. The assignments are site-wide
// state, so one a failed attempt left behind would reach its retries and every later spec in the shard.
async function clearKeyDomainAssignments(page: Page): Promise<void> {
  const list = await consoleAPI(page, "GET", "/api/v1/key-domains");
  expect(list.status, list.text).toBe(200);
  const { assignments } = JSON.parse(list.text) as { assignments: { subject_type: string; subject: string }[] };
  for (const a of assignments) {
    const subject = a.subject_type === "all" ? "all" : encodeURIComponent(a.subject);
    const res = await consoleAPI(page, "DELETE", `/api/v1/key-domains/assignments/${a.subject_type}/${subject}`);
    expect(res.status, res.text).toBe(204);
  }
}

async function openCredentials(page: Page): Promise<void> {
  await gotoConsole(page, "admin");
  await navTo(page, "Credentials");
  await expect(page.getByRole("heading", { name: "Credentials", exact: true })).toBeVisible();
}

// The header's one More menu opens the one erase dialog with the search; a security admin is offered the data erase.
async function openEraseFromMore(page: Page): Promise<Locator> {
  await page.getByRole("button", { name: INVENTORY.MORE }).click();
  await page.getByRole("menuitem", { name: INVENTORY.ERASE_MENU_DATA }).click();
  const dialog = page.getByRole("dialog", { name: ERASE_DATA.BY_EMAIL_TITLE });
  await expect(dialog).toBeVisible();
  return dialog;
}

// Leaves only Credentials ticked, so the erase goes through the credentials route these tests hold or read.
async function credentialsOnly(dialog: Locator): Promise<void> {
  for (const box of await dialog.getByRole("checkbox").all()) {
    if ((await box.getAttribute("id")) !== "erase-scope-credentials") await box.uncheck();
  }
}

test.describe.configure({ mode: "serial" });

test.describe("Credentials (Admin view)", () => {
  test.beforeEach(async ({ page }) => {
    // Reset the model-providers block so this spec's fixture is the only
    // provider on it, whatever an earlier spec file left behind.
    await putModelProviders(page.request, []);
  });

  test.afterAll(async ({ request }) => {
    await putModelProviders(request, []);
  });

  // Set once the key-domain test is signed in and has cleared the assignments; it leaves them cleared even when it fails.
  let clearKeyDomainsAfter = false;
  test.afterEach(async ({ page }) => {
    if (!clearKeyDomainsAfter) return;
    clearKeyDomainsAfter = false;
    await clearKeyDomainAssignments(page);
  });

  test("a security admin sees the row's email and provider name, and erases it with the typed confirm", async ({
    page,
  }) => {
    await putModelProviders(page.request, [
      {
        id: "corp-gateway",
        name: "Corp gateway",
        kind: "custom_endpoint",
        base_url: "https://gateway.corp.example",
        harnesses: [{ harness: "claude-code", path: "/anthropic" }],
      },
    ]);
    const person = seedPerson();
    const put = await page.request.put("/api/v1/model-providers/corp-gateway/credential", {
      headers: person.auth,
      data: { value: "e2e-cred-owner-token-0123456789" },
    });
    expect(put.status(), await put.text()).toBe(204);

    // K5-A: a security admin — not just a super admin — reads this page.
    await asRealSecurityAdmin(page);
    await openCredentials(page);

    const row = page.getByRole("row").filter({ hasText: person.email });
    await expect(row).toBeVisible();
    await expect(row).toHaveText(new RegExp(person.subject));
    await expect(row).toHaveText(/Corp gateway/);
    await expect(row).toHaveText(/Stored/);

    // The value itself never appears anywhere on the page.
    await expect(page.locator("body")).not.toContainText("e2e-cred-owner-token-0123456789");

    await row.getByRole("button", { name: "Erase credentials" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByRole("heading", { name: ERASE_DATA.BY_EMAIL_TITLE })).toBeVisible();
    await expect(dialog.getByText(`Erase every credential ${person.email} has stored?`)).toBeVisible();
    await expect(dialog.getByRole("checkbox", { name: /^Credentials/ })).toBeChecked();
    await expect(dialog.getByRole("checkbox", { name: /^Run tasks/ })).not.toBeChecked();

    const confirmBtn = dialog.getByRole("button", { name: ERASE_DATA.CONFIRM });
    await expect(confirmBtn).toBeDisabled();

    // Case-insensitive typed-email confirm (design F-5).
    const field = dialog.getByLabel(`Type ${person.email} to confirm`);
    await field.fill(person.email.toUpperCase());
    await expect(confirmBtn).toBeEnabled();
    await confirmBtn.click();

    await expect(dialog.getByText(`Erased 1 credential for ${person.email}.`)).toBeVisible();
    await expect(dialog.getByText("Recorded in the Audit log as credential.erase.")).toBeVisible();
    await dialog.getByRole("button", { name: "Close" }).first().click();

    // The erased person's row is gone once the inventory reloads.
    await expect(page.getByRole("row").filter({ hasText: person.email })).toHaveCount(0);

    // The erase actually landed server-side: the person now has no credential.
    const relist = await page.request.get("/api/v1/model-providers/credentials", { headers: auth });
    expect(relist.ok()).toBeTruthy();
    const body = (await relist.json()) as { credentials: { person: string }[] };
    expect(body.credentials.some((c) => c.person === person.subject)).toBe(false);
  });

  // Key custody (M5 S2/S3): a security admin sees the declared domains (the e2e backend declares
  // none, so only default), assigns everyone to a domain, sees the Key domain column say so, and
  // removes the assignment. A refused write keeps its dialog open with the server's sentence.
  test("a security admin manages key-domain assignments and sees each person's key domain", async ({ page }) => {
    await putModelProviders(page.request, [
      {
        id: "corp-gateway",
        name: "Corp gateway",
        kind: "custom_endpoint",
        base_url: "https://gateway.corp.example",
        harnesses: [{ harness: "claude-code", path: "/anthropic" }],
      },
    ]);
    const person = seedPerson();
    const put = await page.request.put("/api/v1/model-providers/corp-gateway/credential", {
      headers: person.auth,
      data: { value: "e2e-key-domain-token-0123456789" },
    });
    expect(put.status(), await put.text()).toBe(204);

    await asRealSecurityAdmin(page);
    await clearKeyDomainAssignments(page);
    clearKeyDomainsAfter = true;
    await openCredentials(page);
    const card = page.locator("section").filter({ has: page.getByRole("heading", { name: "Key domains", exact: true }) });
    await expect(card).toBeVisible();
    await expect(card.getByRole("row").filter({ hasText: "default" }).first()).toContainText("Proven");

    // Nothing assigned: the person's next key is in default.
    const personRow = page.getByRole("row").filter({ hasText: person.email });
    await expect(personRow).toContainText("default · default");

    // A domain the file does not declare is not offered; assign everyone to default.
    await card.getByRole("button", { name: "Assign a domain" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByLabel("Domain").locator("option")).toHaveText(["default"]);
    // #2888: the radios are the design system's own, not the browser's default blue.
    await expect(dialog.getByRole("radio", { name: "Everyone" })).toHaveAttribute("data-slot", "radio-group-item");
    await dialog.getByRole("radio", { name: "Everyone" }).check();
    await dialog.getByRole("button", { name: "Assign a domain" }).click();
    await expect(dialog).toHaveCount(0);
    const assignmentRow = card.getByRole("row").filter({ hasText: "everyone" });
    await expect(assignmentRow).toContainText("default");
    await expect(card.getByText("Submitted for approval")).toHaveCount(0);

    // The column now says why.
    await page.reload();
    await expect(page.getByRole("row").filter({ hasText: person.email })).toContainText("default · everyone");

    // Hold the DELETE for a second so the order below is forced, not luck: it must be over before the reload.
    await page.route("**/key-domains/assignments/all/**", async (route) => {
      await new Promise((resolve) => setTimeout(resolve, 1000));
      await route.continue();
    });
    await card.getByRole("row").filter({ hasText: "everyone" }).getByRole("button", { name: "Remove" }).click();
    const confirm = page.getByRole("alertdialog");
    await expect(confirm).toContainText('Remove the domain assignment for "everyone"?');
    // The open dialog hides the page behind it from the accessibility tree, so a row count read now is
    // vacuously 0. Wait for the DELETE itself, then for the dialog to close, before trusting the card or reloading.
    const removed = page.waitForResponse((r) => r.request().method() === "DELETE" && r.url().includes("/key-domains/assignments/all/"));
    await confirm.getByRole("button", { name: "Remove" }).click();
    expect((await removed).status()).toBe(204);
    await expect(confirm).toHaveCount(0);
    await expect(card.getByRole("row").filter({ hasText: "everyone" })).toHaveCount(0);
    await page.reload();
    await expect(page.getByRole("row").filter({ hasText: person.email })).toContainText("default · default");
  });

  test("erasing by email reaches someone not on the list, and refuses an unknown address", async ({ page }) => {
    await putModelProviders(page.request, [
      {
        id: "corp-gateway",
        name: "Corp gateway",
        kind: "custom_endpoint",
        base_url: "https://gateway.corp.example",
        harnesses: [{ harness: "claude-code", path: "/anthropic" }],
      },
    ]);
    const person = seedPerson();
    // This person holds a SECRET, not a model-provider credential, so they
    // never appear in the inventory rows — exactly the case F-5 built
    // "Erase someone's credentials" for.
    const put = await page.request.put(`/api/v1/secrets/e2e-cred-secret`, {
      headers: { ...person.auth, "Content-Type": "application/json" },
      data: { value: "e2e-cred-secret-value-0123456789" },
    });
    expect(put.status(), await put.text()).toBe(204);

    await asRealSecurityAdmin(page);
    await openCredentials(page);
    await expect(page.getByRole("row").filter({ hasText: person.email })).toHaveCount(0);

    const dialog = await openEraseFromMore(page);
    await dialog.getByLabel("Email or subject").fill(person.email);
    await expect(dialog.getByText(ERASE_DATA.PICK_USE(person.email))).toBeVisible();
    await credentialsOnly(dialog);
    await dialog.getByRole("button", { name: ERASE_DATA.CONFIRM }).click();
    await expect(dialog.getByText(`Erased 1 credential for ${person.email}.`)).toBeVisible();
    await dialog.getByRole("button", { name: "Close" }).first().click();

    // An address nobody signs in as is refused with the server's own
    // sentence, and the dialog stays open to retry.
    const retryDialog = await openEraseFromMore(page);
    await retryDialog.getByLabel("Email or subject").fill("nobody-at-all@e2e.wardyn.invalid");
    await credentialsOnly(retryDialog);
    await retryDialog.getByRole("button", { name: ERASE_DATA.CONFIRM }).click();
    await expect(retryDialog.getByText(/doesn't match anyone this deployment knows/i)).toBeVisible();
    await expect(retryDialog).toBeVisible();
  });

  test("a multi-scope erasure receipt shows the recovery period", async ({ page }) => {
    await page.route("**/api/v1/people/*/erasure", async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      await route.fulfill({
        status: 200,
        json: {
          person: "recovery-period@e2e.wardyn.invalid",
          scopes: ["credentials", "audit_personal_fields"],
          outcome: {},
          detail: { credentials: { count: 2, store: "azurekv", purged: false, recoverable_days: 7 } },
        },
      });
    });
    await asRealSecurityAdmin(page);
    await openCredentials(page);

    const dialog = await openEraseFromMore(page);
    await dialog.getByLabel("Email or subject").fill("recovery-period@e2e.wardyn.invalid");
    await dialog.getByRole("button", { name: ERASE_DATA.CONFIRM }).click();
    await expect(dialog.getByText(ERASE.KEY_VAULT_RECOVERABLE(7))).toBeVisible();
  });

  test("Escape while an erase is in flight keeps the dialog open so the result is seen", async ({ page }) => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => { release = resolve; });
    await page.route("**/api/v1/people/*/credentials", async (route) => {
      if (route.request().method() !== "DELETE") return route.fallback();
      await held;
      await route.fulfill({ status: 200, json: { count: 3, deleted: 3 } });
    });
    await asRealSecurityAdmin(page);
    await openCredentials(page);

    const dialog = await openEraseFromMore(page);
    await dialog.getByLabel("Email or subject").fill("held-erase@e2e.wardyn.invalid");
    await credentialsOnly(dialog);
    await dialog.getByRole("button", { name: ERASE_DATA.CONFIRM }).click();

    await page.keyboard.press("Escape");
    await expect(dialog).toBeVisible();
    release();
    await expect(dialog.getByText("Erased 3 credentials for held-erase@e2e.wardyn.invalid.")).toBeVisible();
  });

  test("a member is refused at the route", async ({ page }) => {
    await asRealMember(page);
    await page.goto("/admin/credentials");
    await expect(page.getByText(/This page is part of the admin view/i)).toBeVisible();
  });
});

// #1477: no one can create a token that acts as another person (the mint route
// is refused), so the console lists the admin-created tokens that already exist
// — metadata only — and revokes them. Real backend: legacy rows are seeded the
// way an older release left them (a minter that is not the owner), and the list
// and the revoke are the daemon's own GET /tokens?minted_for_others=true and
// DELETE /tokens/{id}.
test.describe("Tokens an admin created for someone else (Admin view, #1477)", () => {
  function seedMinted(name: string, minter: string): { email: string; id: string } {
    const sfx = randomBytes(4).toString("hex");
    const email = `minted-${sfx}@e2e.wardyn.invalid`;
    const id = sql(
      `INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, created_at, minted_by)
       VALUES (gen_random_uuid(), 'e2e-minted-${sfx}', '${email}', 'user', 'standard', '[]'::jsonb, false, '${name}', '${createHash("sha256").update(sfx).digest("hex")}', now(), '${minter}')
       RETURNING id`,
    )
      .split("\n")[0]
      .trim();
    return { email, id };
  }

  test("nothing to list: the empty line and the rule", async ({ page }) => {
    await openCredentials(page);
    const section = page.getByRole("region", { name: "Tokens an admin created for someone else" });
    await expect(section.getByText("No admin has created a token for someone else.")).toBeVisible();
    // #2893: the heading is the eyebrow style the Key domains card carries, not a one-off semibold sentence.
    await expect(section.getByRole("heading", { name: "Tokens an admin created for someone else" })).toHaveCSS("text-transform", "uppercase");
    await expect(
      section.getByText("No one can create a token that acts as another person. They sign in and create their own."),
    ).toBeVisible();
    await expect(section.getByRole("table")).toHaveCount(0);
  });

  test("lists a legacy token without its value, and Revoke asks first, then ends it", async ({ page }) => {
    const t = seedMinted("ci-e2e", "e2e-admin@e2e.wardyn.invalid");
    await openCredentials(page);
    const section = page.getByRole("region", { name: "Tokens an admin created for someone else" });
    const row = section.getByRole("row").filter({ hasText: t.email });
    await expect(row).toBeVisible();
    await expect(row).toContainText("ci-e2e");
    await expect(row).toContainText("e2e-admin@e2e.wardyn.invalid");
    await expect(section.getByText("1 still works")).toBeVisible();
    await expect(page.locator("body")).not.toContainText("wdn_");

    await row.getByRole("button", { name: "Revoke" }).click();
    const dialog = page.getByRole("alertdialog");
    await expect(dialog.getByText(`Revoke ci-e2e for ${t.email}?`)).toBeVisible();
    await expect(dialog.getByText(`It stops working now. ${t.email} can create their own after signing in.`)).toBeVisible();
    expect(sql(`SELECT revoked_at IS NULL FROM api_tokens WHERE id = '${t.id}'`)).toBe("t");
    await dialog.getByRole("button", { name: "Revoke token" }).click();
    await expect(page.getByText("Token revoked.")).toBeVisible();
    await expect(section.getByText("No admin has created a token for someone else.")).toBeVisible();
    expect(sql(`SELECT revoked_at IS NULL FROM api_tokens WHERE id = '${t.id}'`)).toBe("f");
  });

  test("a self-minted token is never listed as admin-created", async ({ page }) => {
    const sfx = randomBytes(4).toString("hex");
    const email = `selfmint-${sfx}@e2e.wardyn.invalid`;
    sql(
      `INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, created_at)
       VALUES (gen_random_uuid(), 'e2e-self-${sfx}', '${email}', 'user', 'standard', '[]'::jsonb, false, 'mine', '${createHash("sha256").update(`self${sfx}`).digest("hex")}', now())`,
    );
    await openCredentials(page);
    const section = page.getByRole("region", { name: "Tokens an admin created for someone else" });
    await expect(section.getByText("No admin has created a token for someone else.")).toBeVisible();
    await expect(section.getByText(email)).toHaveCount(0);
  });
});

