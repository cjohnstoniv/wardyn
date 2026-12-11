/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { createHash, generateKeyPairSync, randomBytes } from "node:crypto";
import { test, expect, ADMIN_TOKEN, asRealMember, asRealSecurityAdmin, gotoConsole, navTo, sql } from "./fixtures";

// 0.8.6 ppl-p2 (mock M12): the admin People page. A person is pre-created through POST /people and holds
// an SSH key, so the page lists them from GET /people with real counts. The e2e backend has no sign-in
// provider, so POST /sessions/revoke is not mounted on it: that one door is answered by a stub, and the
// spec asserts the request the page sends. SSH key removal is real, down to its audit row.

const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };
// A fresh ed25519 public key for each seeded person. A key's fingerprint is unique across all users, so one fixed key
// is refused (409) the second time it is registered on a backend: by the next test in this serial file, or by a retry.
function freshPublicKey(): string {
  const raw = generateKeyPairSync("ed25519").publicKey.export({ format: "der", type: "spki" }).subarray(-32);
  const blob = Buffer.concat([Buffer.from([0, 0, 0, 11]), Buffer.from("ssh-ed25519"), Buffer.from([0, 0, 0, 32]), raw]);
  return `ssh-ed25519 ${blob.toString("base64")} e2e@people`;
}

async function seedPerson(request: import("@playwright/test").APIRequestContext) {
  const raw = `wdn_${randomBytes(32).toString("hex")}`;
  const hash = createHash("sha256").update(raw).digest("hex");
  const subject = `e2e-people-${hash.slice(0, 8)}`;
  const email = `people-${hash.slice(0, 8)}@e2e.wardyn.invalid`;
  sql(
    `INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, created_at)
     VALUES (gen_random_uuid(), '${subject}', '${email}', 'user', 'standard', '[]'::jsonb, false, 'e2e', '${hash}', now())`,
  );
  const own = { Authorization: `Bearer ${raw}` };
  const created = await request.post("/api/v1/people", { headers: auth, data: { principal: subject, email } });
  expect(created.status(), await created.text()).toBeLessThan(300);
  const key = await request.post("/api/v1/me/ssh-keys", { headers: own, data: { name: "e2e-laptop", public_key: freshPublicKey() } });
  expect(key.status(), await key.text()).toBe(201);
  return { own, subject, email };
}

async function keyCount(request: import("@playwright/test").APIRequestContext, own: { Authorization: string }): Promise<number> {
  const res = await request.get("/api/v1/me/ssh-keys", { headers: own });
  expect(res.ok()).toBe(true);
  return ((await res.json()) ?? []).length;
}

test.describe.configure({ mode: "serial" });

test.describe("People (Admin view)", () => {
  test("an admin finds a person, signs them out everywhere and removes their SSH keys, each after a confirm", async ({ page }) => {
    const person = await seedPerson(page.request);
    await gotoConsole(page, "admin");
    await navTo(page, "People");
    await expect(page).toHaveURL(/\/admin\/people$/);
    await expect(page.getByRole("heading", { name: "People", level: 1 })).toBeVisible();
    await expect(page.getByText("Everyone who can reach this deployment, and what each person holds.")).toBeVisible();
    await expect(page.getByRole("heading", { name: "Who can sign in" })).toBeVisible();
    // The SCIM card is mounted here too (Settings keeps its own).
    await expect(page.getByRole("heading", { name: "SCIM provisioning" })).toBeVisible();

    await page.getByRole("textbox", { name: "Search people" }).fill(person.email.slice(0, 14));
    const row = page.getByRole("row").filter({ hasText: person.email });
    await expect(row).toBeVisible();
    await expect(row.getByText("Never signed in")).toBeVisible();
    await expect(row.getByText("1 SSH key")).toBeVisible();
    await row.getByRole("button", { name: person.email }).click();

    const drawer = page.getByRole("dialog");
    await expect(drawer.getByRole("heading", { name: new RegExp(`^${person.email}`) })).toBeVisible();
    // The token list stays; minting for another person is refused server-side (#1477), so no control offers it.
    await expect(drawer.getByText("API tokens")).toBeVisible();
    await expect(drawer.getByRole("listitem").filter({ hasText: "e2e" })).toBeVisible();
    await expect(drawer.getByRole("button", { name: /mint/i })).toHaveCount(0);

    // Sign out everywhere: asks first, then sends exactly this person.
    let revoked: unknown = null;
    await page.route("**/api/v1/sessions/revoke", async (route) => {
      revoked = route.request().postDataJSON();
      await route.fulfill({ status: 204 });
    });
    await drawer.getByRole("button", { name: "Sign out everywhere" }).click();
    const confirm = page.getByRole("alertdialog");
    await expect(
      confirm.getByText(`Sign ${person.email} out of every browser and CLI session? Their personal API tokens and SSH keys keep working; revoke those from Tokens or Remove all. They can sign in again unless their access is removed.`),
    ).toBeVisible();
    expect(revoked).toBeNull();
    await confirm.getByRole("button", { name: "Sign out everywhere" }).click();
    await expect(confirm).toHaveCount(0);
    // Only the sessions go, as the confirm says: the route would otherwise revoke their tokens (the CLI's
    // included) and delete their SSH keys too.
    expect(revoked).toEqual({ sub: person.subject, sessions_only: true });

    // Remove all SSH keys: the confirm changes nothing until it is accepted.
    await drawer.getByRole("button", { name: "Remove all" }).click();
    await expect(
      page.getByRole("alertdialog").getByText(`Remove every SSH key ${person.email} has added? Their open SSH sessions end.`),
    ).toBeVisible();
    await page.getByRole("alertdialog").getByRole("button", { name: "Cancel" }).click();
    expect(await keyCount(page.request, person.own)).toBe(1);

    await drawer.getByRole("button", { name: "Remove all" }).click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Remove all" }).click();
    await expect(page.getByRole("alertdialog")).toHaveCount(0);
    await expect.poll(() => keyCount(page.request, person.own)).toBe(0);
    await expect(drawer.getByRole("button", { name: "Remove all" })).toBeDisabled();

    const audit = await page.request.get(`/api/v1/audit?action=ssh_key.delete`, { headers: auth });
    expect(audit.ok()).toBe(true);
    const events = (await audit.json()) as { action: string; target?: string; resource?: string }[];
    expect(events.some((e) => e.action === "ssh_key.delete")).toBe(true);
  });

  // The e2e backend has no sign-in provider, so it answers every service identity route 409 needs_sso, and
  // POST /sessions/revoke is not mounted: the three doors the sign-out dialog uses are answered by one stateful
  // stub, and the spec asserts the requests the dialog sends and the state they leave.
  async function stubSponsoredServices(page: import("@playwright/test").Page, sponsor: string, names: string[]) {
    const state = new Map(names.map((n) => [n, "active"]));
    const calls: string[] = [];
    const row = (name: string) => ({
      name, description: `${name} job`, sponsor, sponsor_since: new Date(Date.now() - 86_400_000).toISOString(), user_type: "standard",
      created_by: "e2e-ops", created_at: new Date(Date.now() - 86_400_000).toISOString(), state: state.get(name),
    });
    await page.route("**/api/v1/sessions/revoke", (route) => {
      calls.push("sign-out");
      return route.fulfill({ status: 204 });
    });
    await page.route("**/api/v1/service-identities**", (route) => {
      const req = route.request();
      const url = new URL(req.url());
      const name = decodeURIComponent(url.pathname.split("/service-identities/")[1] ?? "");
      if (!name) {
        expect(url.searchParams.get("sponsor")).toBe(sponsor);
        return route.fulfill({ json: names.map(row) });
      }
      if (req.method() === "PATCH") {
        expect(req.postDataJSON()).toEqual({ suspended: true });
        calls.push(`suspend ${name}`);
        state.set(name, "suspended");
      }
      return route.fulfill({ json: row(name) });
    });
    return { state, calls };
  }

  async function openSignOut(page: import("@playwright/test").Page, email: string) {
    await gotoConsole(page, "admin");
    await navTo(page, "People");
    await page.getByRole("textbox", { name: "Search people" }).fill(email.slice(0, 14));
    await page.getByRole("button", { name: email }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Sign out everywhere" }).click();
    return page.getByRole("alertdialog");
  }

  test("ticking Also suspend these services signs the person out, then suspends each service they sponsor", async ({ page }) => {
    const person = await seedPerson(page.request);
    const names = ["e2e-nightly-build", "e2e-release-bot"];
    const stub = await stubSponsoredServices(page, person.subject, names);
    const confirm = await openSignOut(page, person.email);

    await expect(confirm.getByRole("heading", { name: `Service identities ${person.email} sponsors (2)` })).toBeVisible();
    const box = confirm.getByRole("checkbox", { name: "Also suspend these services" });
    await expect(box).not.toBeChecked();
    await box.check();
    await expect(confirm.getByText(/^Each will be suspended: its tokens are refused/)).toBeVisible();
    await confirm.getByRole("button", { name: "Sign out and suspend 2" }).click();

    await expect(confirm).toHaveCount(0);
    await expect(
      page.getByText(
        `Signed ${person.email} out of every browser and CLI session and suspended 2 service identities: ${names.join(", ")}. Resume one with wardyn service-identity update <name> --resume.`,
      ),
    ).toBeVisible();
    // The sign-out goes first, then one suspend per service, each once.
    expect(stub.calls).toEqual(["sign-out", ...names.map((n) => `suspend ${n}`)]);
    expect([...stub.state.values()]).toEqual(["suspended", "suspended"]);
  });

  test("leaving the box unticked signs the person out and suspends nothing", async ({ page }) => {
    const person = await seedPerson(page.request);
    const names = ["e2e-nightly-build", "e2e-release-bot"];
    const stub = await stubSponsoredServices(page, person.subject, names);
    const confirm = await openSignOut(page, person.email);

    await expect(confirm.getByRole("checkbox", { name: "Also suspend these services" })).not.toBeChecked();
    await confirm.getByRole("button", { name: "Sign out everywhere" }).click();

    await expect(confirm).toHaveCount(0);
    await expect(page.getByText(`Signed ${person.email} out of every browser and CLI session.`)).toBeVisible();
    expect(stub.calls).toEqual(["sign-out"]);
    expect([...stub.state.values()]).toEqual(["active", "active"]);
  });

  test("a security admin sees who-can-sign-in as super-admin only, and still runs the per-person actions", async ({ page }) => {
    const person = await seedPerson(page.request);
    await asRealSecurityAdmin(page);
    await page.goto("/admin/people");
    await expect(page.getByRole("heading", { name: "People", level: 1 })).toBeVisible();
    await expect(sidebarPeople(page)).toBeVisible();
    await expect(page.getByText("Only people with the Admin role can see and change who can sign in.")).toBeVisible();
    await page.getByRole("textbox", { name: "Search people" }).fill(person.email.slice(0, 14));
    await page.getByRole("button", { name: person.email }).click();
    await expect(page.getByRole("dialog").getByRole("button", { name: "Remove all" })).toBeEnabled();
    await expect(page.getByRole("dialog").getByRole("button", { name: "Sign out everywhere" })).toBeEnabled();
  });

  test("a member is refused at the route and has no People entry", async ({ page }) => {
    await asRealMember(page);
    await page.goto("/admin/people");
    await expect(page.getByText(/This page is part of the admin view/i)).toBeVisible();
    await expect(sidebarPeople(page)).toHaveCount(0);
  });
});

function sidebarPeople(page: import("@playwright/test").Page) {
  return page.getByRole("link", { name: /^People/ });
}
