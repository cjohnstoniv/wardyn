/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { END_RUN } from "../src/app/components/wardyn/copy/run-lifetime";
import { randomUUID } from "node:crypto";
import type { Locator, Page } from "@playwright/test";
import { test, expect, MEMBER_PRINCIPAL, asRealMember, asRealSecurityAdmin, consoleAPI, gotoConsole, sql } from "./fixtures";
import { APPROVAL, RUN_COCKPIT, SECURITY_ONLY_REASON, UNTIL_PAST } from "../src/app/components/wardyn/copy";
import { APPROVALS } from "../src/app/lib/approvals-copy";
import { RUN_REF } from "../src/app/components/wardyn/copy/run-ref";
import { APPROVALS_TAB } from "../src/app/components/wardyn/copy/approvals";
import { DENIED } from "../src/app/lib/permissions-copy";
import { REAUTH_ROW, REAUTH_TITLE } from "../src/app/components/wardyn/model-access-copy";
import { toDatetimeLocalValue } from "../src/app/lib/datetime-local";
import { aheadByHours } from "../src/app/lib/test-clock";

// ---------------------------------------------------------------------------
// Approvals screen e2e (lane: approvals, port 8088, db wardyn_e2e).
//
// The shared seed (scripts/e2e-backend.sh) does NOT create approvals, so this
// lane seeds its own approval fixtures directly via SQL (the backend exposes no
// admin-token endpoint to *create* an approval — `POST /internal/approvals`
// requires a run-scoped token), through the shared `sql` helper in fixtures.ts.
//
// Redesign invariants covered (see approvals.tsx + wardyn/copy.ts):
//   * every pending card gets a per-kind BLAST-RADIUS banner ("What you're
//     approving:" / "Blast radius:") derived from the real requested_scope, plus
//     a RunContextRow that fetches the gating run and links to /runs/:id.
//   * credential blast copy is the HONEST broker line (the agent works through a
//     short-lived scoped credential; the stored key stays in Wardyn) — approval
//     only AUTHORIZES a later mint, never mints on the spot.
//   * the decision dialog/button says "Approve" — NOT "Approve & mint".
//   * the Decided view surfaces EXPIRED approvals, and a DENIED verdict renders
//     in the danger/red tone, never green.
//   * deny requires a reason; approve does not.
//   * decision-scope (once/this run/until/always — copy.ts's APPROVAL_SCOPE_*):
//     the ReasonDialog segmented control on this page, the decided-row scope
//     badge (approvalScopeBadge), and — via the run-cockpit describe block
//     below — the LiveApprovals split button's caret menu. The confirm button
//     stays exactly "Approve" no matter which scope is picked.
// ---------------------------------------------------------------------------

// Every test in this file mutates / reads the SAME shared backend (one wardynd +
// one Postgres). Force the whole file to run sequentially in a single worker so
// backend state is deterministic (a mutating test can't yank the pending queue
// out from under a read-only assertion).
test.describe.configure({ mode: "serial" });

// A run id to bind seeded approvals to (FK approvals.run_id -> agent_runs.id).
function anyRunId(): string {
  const id = sql("SELECT id FROM agent_runs ORDER BY created_at LIMIT 1");
  if (!id) throw new Error("no seeded runs found — is the backend up and seeded?");
  return id;
}

// Same run as anyRunId(), forced into RUNNING. LiveApprovals — the split-button
// decision surface — only mounts when run.state === "RUNNING"
// (run-detail.tsx:442, inside Cockpit's terminalPane), so the split-button spec
// needs a run pinned there. The shared seed's non-terminal states aren't stable
// enough to rely on as-is: runs.spec.ts notes the `none` runner's reconciler
// can legitimately advance a run away from its seeded state before a spec's
// tests reach it. Force it directly instead — the same one-column SQL UPDATE
// technique e2e-backend.sh's own seeder uses to produce its RUNNING fixture.
function runningRunId(): string {
  const id = anyRunId();
  sql(`UPDATE agent_runs SET state = 'RUNNING' WHERE id = '${id}'`);
  return id;
}

// Insert a PENDING approval and return its id. The unique marker travels in the
// requested_scope JSON so the card it produces is unambiguously locatable on
// screen (the derived title + banner render the marker as visible text).
function seedPending(opts: {
  kind: "credential" | "egress_domain" | "tool_call";
  scope: Record<string, unknown>;
  runId?: string;
}): string {
  const id = randomUUID();
  const runId = opts.runId ?? anyRunId();
  const scopeJson = JSON.stringify(opts.scope).replace(/'/g, "''");
  sql(
    `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, policy_generation)
     VALUES ('${id}', '${runId}', '${opts.kind}', '${scopeJson}'::jsonb, 'PENDING', now(), 1)`,
  );
  return id;
}

// Delete every PENDING approval so a mutating test starts from a known-empty
// pending queue. Idempotent and re-seed tolerant.
function clearPending(): void {
  sql("DELETE FROM approvals WHERE state = 'PENDING'");
}

function deleteApproval(id: string): void {
  sql(`DELETE FROM approvals WHERE id = '${id}'`);
}

// A per-test-run-unique domain marker. Decided approvals accumulate across runs,
// so a fixed marker would eventually match multiple cards; a unique one keeps
// each flow test's card unambiguous regardless of leftover history.
function uniqueMarker(prefix: string): string {
  return `${prefix}-${randomUUID().slice(0, 8)}.example.test`;
}

// Build a literal regex that matches a marker string anywhere on screen.
function markerRe(marker: string): RegExp {
  return new RegExp(marker.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
}

// The sidebar entry is a react-router <NavLink> (role="link"). Once the
// pending-count badge appears its accessible name becomes "Approvals 2", so
// match it tolerantly, then wait for the screen to land by its page heading.
async function gotoApprovals(page: Page): Promise<void> {
  await page.getByRole("link", { name: /^Approvals(\s+\d+)?$/ }).click();
  await expect(page.getByRole("heading", { name: "Approvals", level: 1 })).toBeVisible();
}

// Seed the standing read-only fixtures the assertion specs rely on: two pending
// (one credential, one egress) plus one each of APPROVED / DENIED / EXPIRED in
// the decided view. Tolerant of pre-existing rows (ON CONFLICT DO NOTHING).
function seedReadOnlyFixtures(): void {
  const runId = anyRunId();
  const rows = [
    `('a0000000-0000-0000-0000-000000000001','${runId}','credential','{"audience":"github.com","scopes":["repo:read"],"ttl":"15m"}'::jsonb,'PENDING',now(),NULL,'','','','', 1),`,
    `('a0000000-0000-0000-0000-000000000002','${runId}','egress_domain','{"domain":"ro-pending.example.com","port":443}'::jsonb,'PENDING',now(),NULL,'','','','', 1),`,
    `('a0000000-0000-0000-0000-000000000003','${runId}','credential','{"audience":"ro-approved.example"}'::jsonb,'APPROVED',now()-interval '1 hour',now()-interval '50 min','admin@wardyn','jti-ro-approved','Verified scope is minimal','run', 1),`,
    `('a0000000-0000-0000-0000-000000000004','${runId}','egress_domain','{"domain":"ro-denied.example.org"}'::jsonb,'DENIED',now()-interval '2 hour',now()-interval '110 min','admin@wardyn','','Domain not on allowlist','run', 1),`,
    `('a0000000-0000-0000-0000-000000000005','${runId}','tool_call','{"tool":"ro-expired.exec"}'::jsonb,'EXPIRED',now()-interval '3 hour',now()-interval '2 hour','','','','', 1)`,
  ].join("\n");
  sql(
    // decision_scope (migration 0039) MUST be listed explicitly: an omitted
    // column defaults to '' for every row (NOT NULL DEFAULT ''), which makes
    // copy.ts's approvalScopeBadge() return undefined for every decided row —
    // any scope-badge assertion would then pass vacuously against a blank.
    // Row 4 (ro-denied.example.org — the only DECIDED egress_domain fixture
    // here) carries a real 'run' scope so the badge has something to render.
    // Row 3 (credential) also carries a realistic 'run' even though its kind
    // means the badge never shows it (approvalScopeBadge is egress_domain-only
    // by design). Row 5 (EXPIRED) stays '' on purpose, matching ExpireStale's
    // own deliberate zero-scope write — an expiry is a sweep nobody decided.
    `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, decided_at, decided_by, minted_jti, reason, decision_scope, policy_generation)
     VALUES ${rows}
     ON CONFLICT (id) DO NOTHING`,
  );
}

test.describe("Approvals screen", () => {
  test.beforeEach(async ({ page }) => {
    seedReadOnlyFixtures();
    await gotoConsole(page);
    await gotoApprovals(page);
  });

  test("renders the approvals page header and HITL copy", async ({ page }) => {
    await expect(page.getByRole("heading", { name: "Approvals", level: 1 })).toBeVisible();
    // The page description says each card states exactly what approving grants.
    await expect(
      page.getByText(/Each card says exactly what approving grants/i),
    ).toBeVisible();
    // Both tabs exist.
    await expect(page.getByRole("tab", { name: /Pending/ })).toBeVisible();
    await expect(page.getByRole("tab", { name: "Decided" })).toBeVisible();
  });

  test("Pending tab lists cards with kind, blast-radius banner, run context and actions", async ({ page }) => {
    // Default tab is Pending. The credential kind chip renders its human copy
    // ("Credential"), not the raw wire token (ui-approvals-2, copy.ts's
    // APPROVAL_KIND_LABEL via WIRE_TO_COPY).
    await expect(page.getByText("Credential", { exact: true }).first()).toBeVisible();
    // #3031: a card in the Pending tab does not wear a Pending chip; only the tab itself reads "Pending".
    await expect(page.getByText("What you're approving:").first()).toBeVisible();
    const pendingChips = await page.getByText("Pending", { exact: true }).evaluateAll((els) => els.filter((e) => e.getAttribute("role") !== "tab").length);
    expect(pendingChips).toBe(0);
    // The egress pending card's derived title carries its unique scope domain.
    await expect(page.getByText(markerRe("ro-pending.example.com")).first()).toBeVisible();

    // Every pending card gets a two-line blast-radius banner (D1).
    await expect(page.getByText("What you're approving:").first()).toBeVisible();
    await expect(page.getByText("Blast radius:").first()).toBeVisible();

    // The RunContextRow links each card to the gating run.
    await expect(page.getByText("Open run").first()).toBeVisible();

    // Per-card Approve / Deny actions.
    await expect(page.getByRole("button", { name: "Approve" }).first()).toBeVisible();
    await expect(page.getByRole("button", { name: "Deny" }).first()).toBeVisible();
  });

  test("credential pending card carries the honest broker blast copy (mint is authorized, not immediate)", async ({ page }) => {
    // The credential card's blast banner uses the broker line verbatim — the
    // run works through a short-lived scoped credential; the stored key stays
    // in Wardyn — and never claims a token is minted on approval. ("The run",
    // not "The agent", since the platform-first reframe — see wardyn/copy.ts.)
    await expect(
      page.getByText(/The run works through a short-lived, scoped credential/i),
    ).toBeVisible();
    await expect(
      page.getByText(/Wardyn mints a credential bound to this run's identity/i),
    ).toBeVisible();
  });

  test("Approve dialog says \"Approve\" — NOT \"Approve & mint\" (over-claim fix)", async ({ page }) => {
    await page.getByRole("button", { name: "Approve" }).first().click();

    const dialog = page.getByRole("dialog");
    await expect(dialog).toBeVisible();
    await expect(dialog.getByRole("heading", { name: "Approve request" })).toBeVisible();

    // The confirm button reads exactly "Approve" — it must NOT over-claim with
    // "Approve & mint" / any "mint" verb.
    await expect(dialog.getByRole("button", { name: "Approve", exact: true })).toBeVisible();
    await expect(dialog.getByRole("button", { name: /mint/i })).toHaveCount(0);
    // Reason is optional for approvals.
    await expect(dialog.getByText(/\(optional\)/i)).toBeVisible();

    // Cancel without deciding — no mutation.
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByRole("dialog")).toHaveCount(0);
  });

  test("Deny dialog requires a reason and is labelled \"Confirm deny\"", async ({ page }) => {
    await page.getByRole("button", { name: "Deny" }).first().click();

    const dialog = page.getByRole("dialog");
    await expect(dialog).toBeVisible();
    await expect(dialog.getByRole("heading", { name: "Deny request" })).toBeVisible();

    // The confirm button reads "Confirm deny" and is disabled until a reason is
    // supplied (deny requires an audit reason; approve does not).
    const confirm = dialog.getByRole("button", { name: "Confirm deny" });
    await expect(confirm).toBeVisible();
    await expect(confirm).toBeDisabled();

    await dialog.getByLabel(/Reason/).fill("Domain not on allowlist");
    await expect(confirm).toBeEnabled();

    await dialog.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByRole("dialog")).toHaveCount(0);
  });

  test("the reason stops at 512 characters, the length the server accepts (FUG-L725, FUG-L699)", async ({ page }) => {
    await page.getByRole("button", { name: "Deny" }).first().click();
    const reason = page.getByRole("dialog").getByLabel(/Reason/);
    await expect(reason).toHaveAttribute("maxlength", "512");
    await reason.pressSequentially("x".repeat(520));
    expect((await reason.inputValue()).length).toBe(512);
  });

  test("a typed reason makes the browser ask before the tab is left (DR-0021)", async ({ page }) => {
    await page.getByRole("button", { name: "Deny" }).first().click();
    await page.getByRole("dialog").getByLabel(/Reason/).fill("Domain not on allowlist");
    const asked = page.waitForEvent("dialog");
    await page.close({ runBeforeUnload: true });
    const prompt = await asked;
    expect(prompt.type()).toBe("beforeunload");
    await prompt.dismiss();
  });

  test("Decided tab surfaces APPROVED, DENIED and EXPIRED, with DENIED in the danger tone", async ({ page }) => {
    await page.getByRole("tab", { name: "Decided" }).click();

    // State badges render capitalized. EXPIRED being present is the fix: a
    // timed-out request must still appear in the decided view.
    await expect(page.getByText("Approved", { exact: true }).first()).toBeVisible();
    await expect(page.getByText("Denied", { exact: true }).first()).toBeVisible();
    await expect(page.getByText("Expired", { exact: true }).first()).toBeVisible();

    // The decided rows carry their derived titles.
    await expect(page.getByText(markerRe("ro-denied.example.org")).first()).toBeVisible();
    await expect(page.getByText(markerRe("ro-expired.exec")).first()).toBeVisible();

    // Decided-row scope badge (Phase 0 §6, copy.ts's approvalScopeBadge) — only
    // rendered for a DECIDED egress_domain row that carries a decision_scope.
    // ro-denied.example.org is seeded DENIED + decision_scope 'run' above; the
    // badge renders "this run" (APPROVAL_SCOPE_LABEL.run, lowercased) beside
    // the state chip. This is the assertion the column-list omission bug made
    // impossible: before decision_scope was added to the seed, every decided
    // row's scope was '', so approvalScopeBadge always returned undefined and
    // no badge ever rendered — this would have passed vacuously either way.
    await expect(page.getByText("this run", { exact: true })).toBeVisible();

    // Honesty: a DENIED verdict renders in the danger/red tone, never a green ✓.
    await expect(page.getByText("Denied", { exact: true }).first()).toHaveClass(/text-danger/);

    // #3036: a decided row names its run through RunRef (title, then the short id that copies), never the bare id link.
    const ref = page.getByTestId("run-ref").filter({ has: page.locator(`button[title^="${anyRunId()}"]`) }).first();
    await expect(ref).toContainText(anyRunId().replace(/^run_/, "").slice(0, 8));
    await expect(ref.getByRole("button", { name: /^Copy run id [0-9a-f]{8}/ })).toHaveAttribute("title", new RegExp(RUN_REF.CLICK_TO_COPY));

    // Decided cards are terminal — no Approve/Deny actions.
    await expect(page.getByRole("button", { name: "Approve" })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Deny" })).toHaveCount(0);
  });
});

test.describe("Approvals — decision flows (mutating, self-seeded)", () => {
  test("the credential Approve dialog frames approval as authorizing a later broker mint", async ({ page }) => {
    clearPending();
    const id = seedPending({ kind: "credential", scope: { audience: "flow.example.test" } });
    try {
      await gotoConsole(page);
      await gotoApprovals(page);

      // Exactly one (credential) pending card — its Approve opens the dialog with
      // the credential-specific description.
      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      await expect(dialog).toBeVisible();
      await expect(
        dialog.getByText(/authorizes the broker to mint a short-lived scoped token/i),
      ).toBeVisible();
      // Still "Approve" (not "& mint"), reason still optional.
      await expect(dialog.getByRole("button", { name: "Approve", exact: true })).toBeVisible();
      await expect(dialog.getByRole("button", { name: /mint/i })).toHaveCount(0);

      await dialog.getByRole("button", { name: "Cancel" }).click();
      await expect(page.getByRole("dialog")).toHaveCount(0);
    } finally {
      deleteApproval(id);
    }
  });

  test("approve commits and shows a success toast", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("approve-flow");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker, port: 443 } });

    try {
      await gotoConsole(page);
      await gotoApprovals(page);

      // The one pending card's unique scope marker is on screen.
      await expect(page.getByText(markerRe(marker)).first()).toBeVisible();

      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      await dialog.getByLabel(/Reason/).fill("Verified scope is minimal and time-boxed");
      await dialog.getByRole("button", { name: "Approve", exact: true }).click();

      // Success toast, dialog closes, and the now-decided request leaves Pending.
      await expect(page.getByText(APPROVALS.TOAST_APPROVED)).toBeVisible();
      await expect(page.getByRole("dialog")).toHaveCount(0);
      await expect(page.getByText(markerRe(marker))).toHaveCount(0);

      // It re-surfaces in the Decided view as Approved (exactly once — the decided
      // row shows only the derived title, so the marker appears a single time).
      await page.getByRole("tab", { name: "Decided" }).click();
      await expect(page.getByText(markerRe(marker))).toHaveCount(1);
      await expect(page.getByText("Approved", { exact: true }).first()).toBeVisible();
    } finally {
      deleteApproval(id);
    }
  });

  test("picking a non-default decision scope keeps the confirm button honestly labelled \"Approve\", and the decided row picks up that scope's badge", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("scope-flow");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker, port: 443 } });

    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      await expect(page.getByText(markerRe(marker)).first()).toBeVisible();

      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      await expect(dialog).toBeVisible();

      // The decision-scope segmented control (reason-dialog.tsx) — rendered
      // for egress_domain only, all four options present together.
      const scopeGroup = dialog.getByRole("radiogroup", { name: "Decision scope" });
      await expect(scopeGroup).toBeVisible();
      await expect(scopeGroup.getByRole("radio", { name: /^Once\b/ })).toBeVisible();
      await expect(scopeGroup.getByRole("radio", { name: /^This run\b/ })).toBeVisible();
      await expect(scopeGroup.getByRole("radio", { name: /^Until…/ })).toBeVisible();
      await expect(scopeGroup.getByRole("radio", { name: /^Always\b/ })).toBeVisible();

      // Pick "Until…" + a preset (not the default "This run") — this is also
      // the one scope whose badge depends on decision_expires_at reaching the
      // row, so picking it proves that field round-trips too, not just
      // decision_scope.
      const untilOption = scopeGroup.getByRole("radio", { name: /^Until…/ });
      await untilOption.click();
      await expect(untilOption).toHaveAttribute("aria-checked", "true");
      await dialog.getByRole("button", { name: "15 minutes" }).click();

      // Honesty guard (pre-existing, unrelated to this feature, and NOT to be
      // weakened by it): no matter which scope is selected, the confirm button
      // stays exactly "Approve" — reason-dialog.tsx never folds the scope into
      // the label.
      await expect(dialog.getByRole("button", { name: "Approve", exact: true })).toBeVisible();
      await expect(dialog.getByRole("button", { name: /mint/i })).toHaveCount(0);

      await dialog.getByRole("button", { name: "Approve", exact: true }).click();

      await expect(page.getByText(APPROVALS.TOAST_APPROVED)).toBeVisible();
      await expect(page.getByRole("dialog")).toHaveCount(0);

      // It re-surfaces in Decided as Approved, carrying an "until <time>"
      // badge — the live round-trip proof that decision_scope AND
      // decision_expires_at reach the row (copy.ts's approvalScopeBadge), not
      // just that the SQL-seeded fixture in the test above can render one.
      // Not asserting the exact clock text: shortTime() formats via
      // toLocaleTimeString with no fixed locale/timezone, which is exactly the
      // kind of thing that is stable on one machine and flaky on another.
      await page.getByRole("tab", { name: "Decided" }).click();
      await expect(page.getByText(markerRe(marker))).toHaveCount(1);
      await expect(page.getByText("Approved", { exact: true }).first()).toBeVisible();
      await expect(page.getByText(/^until\s/i).first()).toBeVisible();
    } finally {
      deleteApproval(id);
    }
  });

  test("the decision scope is one Tab stop the arrow keys move, and an Until preset shows as chosen in the date field", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("scope-keys");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker, port: 443 } });

    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      await expect(page.getByText(markerRe(marker)).first()).toBeVisible();
      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      const scopeGroup = dialog.getByRole("radiogroup", { name: "Decision scope" });
      const run = scopeGroup.getByRole("radio", { name: /^This run\b/ });
      const until = scopeGroup.getByRole("radio", { name: /^Until…/ });

      // Roving tabindex: one Tab stop, the focused radio; arrows move and check. Held until the move lands, because
      // Radix moves focus on a timer and only checks while the key is still down.
      const hold = async (key: string, to: Locator) => {
        await page.keyboard.down(key);
        await expect(to).toBeFocused();
        await page.keyboard.up(key);
      };
      await run.focus();
      await expect(run).toHaveAttribute("tabindex", "0");
      await expect(scopeGroup.getByRole("radio", { name: /^Once\b/ })).toHaveAttribute("tabindex", "-1");
      await hold("ArrowRight", until);
      await expect(until).toHaveAttribute("aria-checked", "true");
      await hold("Home", scopeGroup.getByRole("radio", { name: /^Once\b/ }));
      await hold("ArrowRight", scopeGroup.getByRole("radio", { name: /^This run\b/ }));
      await hold("ArrowRight", until);

      // A preset reads as chosen and its time shows in the one date field; picking another moves both.
      const field = dialog.getByLabel("Pick a time");
      await expect(field).toHaveValue("");
      const hour = dialog.getByRole("button", { name: "1 hour" });
      await expect(hour).toHaveAttribute("aria-pressed", "false");
      await hour.click();
      await expect(hour).toHaveAttribute("aria-pressed", "true");
      const first = await field.inputValue();
      expect(first).not.toBe("");
      await dialog.getByRole("button", { name: "24 hours" }).click();
      await expect(hour).toHaveAttribute("aria-pressed", "false");
      await expect(dialog.getByRole("button", { name: "24 hours" })).toHaveAttribute("aria-pressed", "true");
      expect(await field.inputValue()).not.toBe(first);
    } finally {
      deleteApproval(id);
    }
  });

  test("deny commits with a reason and shows a success toast", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("deny-flow");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker } });

    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      await expect(page.getByText(markerRe(marker)).first()).toBeVisible();

      await page.getByRole("button", { name: "Deny" }).first().click();
      const dialog = page.getByRole("dialog");
      await dialog.getByLabel(/Reason/).fill("Domain not on the egress allowlist");
      await dialog.getByRole("button", { name: "Confirm deny" }).click();

      await expect(page.getByText(APPROVALS.TOAST_DENIED)).toBeVisible();
      await expect(page.getByRole("dialog")).toHaveCount(0);
      await expect(page.getByText(markerRe(marker))).toHaveCount(0);

      // It re-surfaces in the Decided view as Denied (exactly once).
      await page.getByRole("tab", { name: "Decided" }).click();
      await expect(page.getByText(markerRe(marker))).toHaveCount(1);
      await expect(page.getByText("Denied", { exact: true }).first()).toBeVisible();
    } finally {
      deleteApproval(id);
    }
  });

  test("a decision that can no longer commit surfaces an error toast (no infinite spinner)", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("vanishing-flow");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker } });

    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      await expect(page.getByText(markerRe(marker)).first()).toBeVisible();

      // Open the approve dialog, then delete the row out from under the UI so the
      // POST fails. The dialog must report the failure via a toast and reset, not
      // hang on a spinner.
      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      await expect(dialog).toBeVisible();

      deleteApproval(id);

      await dialog.getByRole("button", { name: "Approve", exact: true }).click();

      await expect(page.getByText(APPROVALS.TOAST_APPROVE_FAILED)).toBeVisible();
      // Dialog stays open and the confirm button is interactive again (not a
      // permanently-disabled spinner) so the operator can cancel/retry.
      await expect(dialog).toBeVisible();
      await expect(dialog.getByRole("button", { name: "Approve", exact: true })).toBeEnabled();

      await dialog.getByRole("button", { name: "Cancel" }).click();
      await expect(page.getByRole("dialog")).toHaveCount(0);
    } finally {
      deleteApproval(id);
    }
  });

  test("empty pending queue renders the caught-up empty state", async ({ page }) => {
    clearPending();

    await gotoConsole(page);
    await gotoApprovals(page);

    // #3047: a noun-phrase title (no period, no congratulation) over the existing sentence.
    await expect(page.getByRole("heading", { name: "No pending approvals" })).toBeVisible();
    await expect(page.getByText("You're all caught up")).toHaveCount(0);
    await expect(
      page.getByText(/New credential, egress, and tool-call requests appear here the moment an agent needs you/i),
    ).toBeVisible();

    // Restore standing fixtures so subsequent runs of the read-only specs pass.
    seedReadOnlyFixtures();
  });
});

// ---------------------------------------------------------------------------
// The OTHER decision surface: LiveApprovals' split button, mounted on the run
// cockpit (/runs/:id), not the standalone /approvals page above. Unreachable
// from that page (it uses PendingCard + ReasonDialog's segmented control, not
// LiveApprovals) — this is the surface the queue tests above cannot exercise,
// so it gets its own describe block and its own navigation.
// ---------------------------------------------------------------------------
test.describe("Approvals — decision-scope split button (run cockpit)", () => {
  test("the LiveApprovals split button offers all four scopes via its caret, with Always disabled for a workspace-less run", async ({ page }) => {
    clearPending();
    const runId = runningRunId();
    // live-approvals.tsx reads requested_scope.host (NOT .domain, unlike the
    // standalone page's deriveTitle, which checks both) — the key must be
    // "host" or the row renders "unknown host" instead of this marker.
    const marker = uniqueMarker("split-button");
    const id = seedPending({ kind: "egress_domain", scope: { host: marker, port: 443 } });

    try {
      await page.goto(`/runs/${runId}`);
      // Sanity: runningRunId()'s forced SQL state actually took, and the
      // cockpit rendered (LiveApprovals only mounts when run.state ===
      // "RUNNING" — run-detail.tsx:442).
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();

      const row = page.getByTestId("live-approval-row");
      await expect(row).toBeVisible();
      await expect(row.getByText(markerRe(marker))).toBeVisible();
      // #3030: the strip row reads the Approvals card's human title, not the bare host.
      await expect(row.getByText(`Reach ${marker}`, { exact: true })).toBeVisible();

      // The split button's bare halves stay named "Approve"/"Deny" — same
      // unanchored match the card buttons above use (not exact:true: that's
      // reserved in this file for disambiguating a dialog's CONFIRM button
      // from an "Approve & mint" over-claim, not for these plain row buttons).
      const approveBtn = row.getByRole("button", { name: "Approve" });
      const denyBtn = row.getByRole("button", { name: "Deny" });
      await expect(approveBtn).toBeVisible();
      await expect(approveBtn).toBeEnabled();
      await expect(denyBtn).toBeVisible();
      await expect(denyBtn).toBeEnabled();

      // Two carets on the row (approve's and deny's ScopeMenu instances) share
      // the same aria-label by design — the component comment is explicit
      // that neither may say "approve"/"deny" in its accessible name, or an
      // unanchored /approve/i query upstream would match two buttons. DOM
      // order is deterministic (approve button, approve caret, deny button,
      // deny caret), so .first()/.last() disambiguate them here.
      const approveCaret = row.getByRole("button", { name: "More options" }).first();
      const denyCaret = row.getByRole("button", { name: "More options" }).last();

      // review finding F3: the caret's content moved from a Radix
      // DropdownMenu (role="menu") to a Popover holding the same real
      // <button>s — a DropdownMenuContent's own focus manager swallowed Tab,
      // so a keyboard-only user could open the menu but never reach a scope
      // option (see ado-capability-card.test.tsx / live-approvals.test.tsx's
      // F3 tests for the keyboard-reachability proof). A Popover has no
      // "menu" role; its content is found by its data-slot instead.
      await approveCaret.click();
      const approveMenu = page.locator('[data-slot="popover-content"]');
      await expect(approveMenu).toBeVisible();
      // All four approve-flavor options render together (ScopeMenu's default,
      // pre-"Until…"-picked view).
      await expect(approveMenu.getByRole("button", { name: /^Once\b/ })).toBeVisible();
      await expect(approveMenu.getByRole("button", { name: /^This run\b/ })).toBeVisible();
      await expect(approveMenu.getByRole("button", { name: /^Until…/ })).toBeVisible();
      const alwaysBtn = approveMenu.getByRole("button", { name: /^Always\b/ });
      await expect(alwaysBtn).toBeVisible();
      // hasWorkspace is derived from run.workspace_ids, which this seeded run
      // has none of — Always must be a REAL disabled attribute (not
      // aria-disabled; the component comment is explicit Playwright would
      // happily "click" that), with the no-workspace reason shown in its place.
      await expect(alwaysBtn).toBeDisabled();
      await expect(
        approveMenu.getByText("Always needs a workspace — this run isn't attached to one."),
      ).toBeVisible();
      // Close without picking — this approval stays undecided for cleanup.
      await page.keyboard.press("Escape");
      await expect(page.locator('[data-slot="popover-content"]')).toHaveCount(0);

      // The deny-flavor menu carries its OWN label set (DENY_SCOPE_LABEL) —
      // spot-check one to prove the verb swap actually renders different copy
      // rather than reusing the approve labels.
      await denyCaret.click();
      const denyMenu = page.locator('[data-slot="popover-content"]');
      await expect(denyMenu).toBeVisible();
      await expect(denyMenu.getByRole("button", { name: /^Deny always\b/ })).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(page.locator('[data-slot="popover-content"]')).toHaveCount(0);
    } finally {
      deleteApproval(id);
    }
  });
});

test.describe("Approvals — keyboard focus stays in the live strip (run cockpit)", () => {
  test("a decided middle row hands focus to the next row, and cancelling a Deny confirmation returns it to the caret", async ({ page }) => {
    clearPending();
    const runId = runningRunId();
    const markers = [uniqueMarker("focus-a"), uniqueMarker("focus-b"), uniqueMarker("focus-c")];
    const ids = markers.map((host) => seedPending({ kind: "egress_domain", scope: { host, port: 443 } }));
    try {
      await page.goto(`/runs/${runId}`);
      // The strip shows two rows until it is opened out.
      await page.getByTestId("live-approvals-show-all").click();
      const rows = page.getByTestId("live-approval-row");
      await expect(rows).toHaveCount(3);
      // The strip's order is the server's, so the middle and last rows are read from the page, not assumed.
      const texts = await rows.allTextContents();
      const nameOf = (i: number) => markers.find((m) => texts[i].includes(m)) as string;
      const [middle, last] = [nameOf(1), nameOf(2)];

      // Approve the middle row with the keyboard's own focus on its button: the row that follows it gets focus, not the first.
      await rows.nth(1).getByRole("button", { name: "Approve" }).focus();
      await page.keyboard.press("Enter");
      await expect(page.getByTestId("live-approval-row").filter({ hasText: markerRe(middle) })).toHaveCount(0, { timeout: 10_000 });
      await expect(page.getByTestId("live-approval-row").filter({ hasText: markerRe(last) })).toBeFocused();

      // Deny, from the caret beside it: Cancel returns focus to that caret.
      const first = page.getByTestId("live-approval-row").first();
      const denyCaret = first.getByRole("button", { name: "More options" }).last();
      await denyCaret.click();
      await page.locator('[data-slot="popover-content"]').getByRole("button", { name: /^Deny once\b/ }).click();
      await page.getByRole("alertdialog").getByRole("button", { name: "Cancel" }).click();
      await expect(page.getByRole("alertdialog")).toHaveCount(0);
      await expect(denyCaret).toBeFocused();
    } finally {
      for (const id of ids) deleteApproval(id);
    }
  });
});

test.describe("Approvals — a deny confirmation whose request vanishes (run cockpit)", () => {
  test("the dialog does not come back for the vanished request when the next row arrives", async ({ page }) => {
    clearPending();
    const runId = runningRunId();
    const first = uniqueMarker("vanish-a");
    const second = uniqueMarker("vanish-b");
    const firstId = seedPending({ kind: "egress_domain", scope: { host: first, port: 443 } });
    let secondId = "";
    try {
      await page.goto(`/runs/${runId}`);
      const row = page.getByTestId("live-approval-row");
      await expect(row.getByText(markerRe(first))).toBeVisible();
      await row.getByRole("button", { name: "Deny" }).first().click();
      await expect(page.getByRole("alertdialog")).toBeVisible();

      // The request leaves PENDING elsewhere; the strip empties and the dialog goes with it.
      deleteApproval(firstId);
      await expect(page.getByRole("alertdialog")).toHaveCount(0, { timeout: 10_000 });

      secondId = seedPending({ kind: "egress_domain", scope: { host: second, port: 443 } });
      await expect(page.getByTestId("live-approval-row").getByText(markerRe(second))).toBeVisible({ timeout: 10_000 });
      await expect(page.getByRole("alertdialog")).toHaveCount(0);
    } finally {
      deleteApproval(firstId);
      if (secondId) deleteApproval(secondId);
    }
  });
});

// ---------------------------------------------------------------------------
// B3 + B4 — the "held" count is now LIVE STATE (isHeld over the run's own
// pending rows), never a count of historical audit events; and killing a run
// cancels its still-PENDING approvals rather than stranding them until
// ExpireStale's 24h sweep.
// ---------------------------------------------------------------------------
test.describe("the egress widget's held chip and the Approvals tab badge count LIVE holds", () => {
  // ticket: B3
  test("1 PENDING + 1 APPROVED on the same run reads '1 held', never 2", async ({ page }) => {
    clearPending();
    const runId = runningRunId();
    // tool_call is ALWAYS held (isHeld is true for any PENDING tool_call) — the
    // cleanest way to seed a guaranteed hold without also depending on
    // requested_scope.mode/timing (the egress_domain wait_for_review arm).
    const heldId = randomUUID();
    sql(
      `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, policy_generation)
       VALUES ('${heldId}','${runId}','tool_call','{"tool":"b3-held.exec"}'::jsonb,'PENDING',now(), 1)`,
    );
    const decidedId = randomUUID();
    sql(
      `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, decided_at, decided_by, minted_jti, reason, decision_scope, policy_generation)
       VALUES ('${decidedId}','${runId}','credential','{"audience":"b3-decided.example"}'::jsonb,'APPROVED',now()-interval '5 min',now()-interval '4 min','admin@wardyn','jti-b3','ok','run', 1)`,
    );

    try {
      await page.goto(`/runs/${runId}`);
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();

      // The Egress widget's chip: exactly "1 held" — a stale audit-count
      // implementation would read "2" here (one row per decision recorded),
      // or would count the APPROVED row's own historical egress.hold audit
      // entry as still "held" forever. "N held" is this widget's own phrase
      // (RUN_COCKPIT.held) and appears only in the Egress widget and the Egress status tile (#3038), which
      // read the same live count.
      await expect(page.getByText(RUN_COCKPIT.held(1), { exact: true })).toHaveCount(2);
      await expect(
        page.getByRole("group", { name: RUN_COCKPIT.tilesLabel }).getByText(RUN_COCKPIT.held(1), { exact: true }),
      ).toBeVisible();
      await expect(page.getByText(RUN_COCKPIT.held(2), { exact: true })).toHaveCount(0);

      // The Approvals tab badge: pending.length, so also 1 — the decided row
      // never inflates it.
      const tab = page.getByRole("tab", { name: /^Approvals/ });
      await expect(tab.getByText("1", { exact: true })).toBeVisible();
    } finally {
      deleteApproval(heldId);
      deleteApproval(decidedId);
    }
  });
});

test.describe("killing a run cancels its still-PENDING approvals", () => {
  // ticket: B4
  test("kill ⇒ the PENDING approval becomes CANCELLED with no decision buttons, and the nav badge returns to 0", async ({
    page,
  }) => {
    clearPending();
    const runId = runningRunId();
    const heldId = randomUUID();
    sql(
      `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, policy_generation)
       VALUES ('${heldId}','${runId}','tool_call','{"tool":"b4-kill.exec"}'::jsonb,'PENDING',now(), 1)`,
    );

    try {
      await gotoConsole(page);
      // The sidebar badge reflects the one PENDING row this test just seeded —
      // the poll may take up to ATTENTION_POLL_MS (5s) to pick it up.
      await expect(page.getByRole("link", { name: /^Approvals\s+1$/ })).toBeVisible({ timeout: 10_000 });

      await page.goto(`/runs/${runId}`);
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();

      const killBtn = page.getByRole("button", { name: END_RUN, exact: true });
      await expect(killBtn).toBeEnabled();
      await killBtn.click();
      const confirm = page.getByRole("alertdialog");
      await expect(confirm).toBeVisible();
      await confirm.getByRole("button", { name: "End run" }).click();
      await expect(page.getByText(/Ending |Couldn't end /).first()).toBeVisible({ timeout: 10_000 });

      // The run's own Approvals tab: CANCELLED, no Approve/Deny — `pending &&`
      // gates those buttons on a.state === "PENDING", so a CANCELLED row
      // renders none. Poll: finalizeRunTail/handleKillRun's cascade and this
      // tab's own fetch both need the terminal transition to have landed.
      const tab = page.getByRole("tab", { name: /^Approvals/ });
      await tab.click();
      await expect(page.getByText(APPROVAL.STATE_CANCELLED, { exact: true })).toBeVisible({ timeout: 15_000 });
      await expect(page.getByRole("button", { name: "Approve" })).toHaveCount(0);
      await expect(page.getByRole("button", { name: "Deny" })).toHaveCount(0);

      // The nav badge: back to 0 (no number rendered at all) — the cancelled
      // row is no longer PENDING, so refreshBadges' next tick counts nothing.
      await expect(page.getByRole("link", { name: "Approvals", exact: true })).toBeVisible({ timeout: 10_000 });
    } finally {
      deleteApproval(heldId);
    }
  });
});

// T-68 — a mid-run AWS re-auth request, seeded directly (the live version of
// this same story is sso-reauth-hold.spec.ts:781, against a real kind SSO
// cluster; this proves the same card/kill contract against the hermetic
// seeded backend, which every PR actually runs).
test.describe("T-68 — a seeded PENDING credential_reauth row on /approvals", () => {
  test("shows the reauth title and its one sign-in door, never Approve/Deny — and killing the run cancels it", async ({
    page,
  }) => {
    clearPending();
    const runId = runningRunId();
    // credential_source: "shared" — reauthAudience grants the SHARED lane to
    // any operator (model-access-copy.ts), and this harness's bearer token is
    // always an operator server-side (fixtures.ts's mockMemberRole doc),
    // so the door renders for this viewer without a second, per_user fixture.
    const reauthId = randomUUID();
    sql(
      `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, policy_generation)
       VALUES ('${reauthId}','${runId}','credential_reauth','{"credential_source":"shared"}'::jsonb,'PENDING',now(), 0)`,
    );

    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      // The reauth title (B3 ruling: a sign-in request is not a mint, so it
      // is never titled "Mint a scoped credential"), its own single-button
      // door — and never the ordinary Approve/Deny pair: the server answers
      // 409 to either verb for this kind, so a disabled pair would still
      // claim a decision some tier could make.
      await expect(page.getByText(REAUTH_TITLE)).toBeVisible();
      await expect(page.getByRole("button", { name: REAUTH_ROW.ariaLabel })).toBeVisible();
      await expect(page.getByRole("button", { name: "Approve" })).toHaveCount(0);
      await expect(page.getByRole("button", { name: "Deny" })).toHaveCount(0);

      await page.goto(`/runs/${runId}`);
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();
      const killBtn = page.getByRole("button", { name: END_RUN, exact: true });
      await expect(killBtn).toBeEnabled();
      await killBtn.click();
      const confirm = page.getByRole("alertdialog");
      await expect(confirm).toBeVisible();
      await confirm.getByRole("button", { name: "End run" }).click();
      await expect(page.getByText(/Ending |Couldn't end /).first()).toBeVisible({ timeout: 10_000 });

      // Killing the run cancels the still-open sign-in request — the same
      // fact the live walk proves (a PENDING reauth on a dead run repairs
      // nothing) — and its door is gone, not disabled. Terminal rows live
      // under the Decided tab, not Pending.
      await gotoApprovals(page);
      await page.getByRole("tab", { name: "Decided" }).click();
      // Scoped to THIS reauth's own row — the Decided tab can hold rows from
      // other kinds/runs, and an unscoped STATE_CANCELLED text match or an
      // unscoped ariaLabel toHaveCount(0) would pass even if this row still
      // showed a live control (the ariaLabel is only ever rendered by
      // ReauthAction, which never renders for a Decided row anyway, so an
      // unscoped check there passes for a reason unrelated to this assertion).
      const reauthCard = page.getByText(REAUTH_TITLE, { exact: true }).locator("xpath=..");
      await expect(reauthCard.getByText(APPROVAL.STATE_CANCELLED, { exact: true })).toBeVisible({ timeout: 15_000 });
      await expect(reauthCard.getByRole("button", { name: REAUTH_ROW.ariaLabel })).toHaveCount(0);
    } finally {
      deleteApproval(reauthId);
    }
  });
});

// ---------------------------------------------------------------------------
// Real member authentication checks both the LiveApprovals controls and the
// server's ownership/kind boundary. The none runner needs only its state seeded.
async function memberRunningRun(page: Page): Promise<string> {
  await asRealMember(page);
  const created = await consoleAPI(page, "POST", "/api/v1/runs", { agent: "claude-code", task: "member approval" });
  expect(created.status, created.text).toBe(201);
  const runId = JSON.parse(created.text).id as string;
  expect(sql(`SELECT created_by FROM agent_runs WHERE id = '${runId}'`)).toBe(MEMBER_PRINCIPAL);
  sql(`UPDATE agent_runs SET state = 'RUNNING' WHERE id = '${runId}'`);
  return runId;
}

test.describe("F-12 — LiveApprovals row gate mirrors canDecideApproval, not a blanket operator check", () => {
  test("a member's Approve/Deny are ENABLED on their own run's egress_domain approval, and a real decide round-trips", async ({
    page,
  }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("f12-egress");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });

    try {
      await page.goto(`/runs/${runId}`);
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();

      const row = page.getByTestId("live-approval-row").filter({ hasText: markerRe(marker) });
      await expect(row).toBeVisible();
      const approveBtn = row.getByRole("button", { name: "Approve" });
      const denyBtn = row.getByRole("button", { name: "Deny" });
      // F-12: was blanket-disabled for any non-operator; now enabled for the
      // one kind a member may decide.
      await expect(approveBtn).toBeEnabled();
      await expect(denyBtn).toBeEnabled();
      // The strip must not claim "admin only" over a row the viewer can, in
      // fact, act on (live-approvals.tsx's OperatorOnlyHint gate). Scoped to
      // the strip itself — the page can carry an unrelated "blocked until an
      // admin decides it" banner elsewhere that also mentions "admin".
      const panel = page.getByTestId("live-approvals");
      await expect(panel.getByText("Requires the admin role.", { exact: true })).toHaveCount(0);

      await approveBtn.click();
      // Attribution must come from the real member token that made the decision.
      await expect(row).toHaveCount(0, { timeout: 10_000 });
      await expect(page.getByTestId("live-approvals-idle")).toBeVisible();
      expect(sql(`SELECT state || ':' || decided_by FROM approvals WHERE id = '${id}'`)).toBe(`APPROVED:${MEMBER_PRINCIPAL}`);
    } finally {
      deleteApproval(id);
    }
  });

  test("a capability_egress_host refusal turns the row's buttons off and the strip names the admin", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("f12-cap");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });
    // The grant is withheld by an admin; the refusal is the daemon's envelope, stubbed because the e2e install
    // has no capability enforcement to switch on.
    await page.route(`**/api/v1/approvals/${id}/approve`, (route) =>
      route.fulfill({
        status: 403,
        json: { error: `you are not granted egress host ${marker} — an admin decides this one, or can grant it to you`, reason: "capability_egress_host" },
      }),
    );
    try {
      await page.goto(`/runs/${runId}`);
      const row = page.getByTestId("live-approval-row").filter({ hasText: markerRe(marker) });
      const panel = page.getByTestId("live-approvals");
      await expect(row.getByRole("button", { name: "Approve" })).toBeEnabled();
      await expect(panel.getByText(SECURITY_ONLY_REASON, { exact: true })).toHaveCount(0);

      await row.getByRole("button", { name: "Approve" }).click();
      await expect(row.getByRole("button", { name: "Approve" })).toBeDisabled();
      await expect(row.getByRole("button", { name: "Deny" })).toBeDisabled();
      await expect(panel.getByText(SECURITY_ONLY_REASON, { exact: true })).toBeVisible();
    } finally {
      deleteApproval(id);
    }
  });

  test("a walls refusal keeps the row's Approve off past the next read, and Deny stays on", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("walls-strip");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });
    // The e2e install has no runner walls, so the refusal is stubbed and no read of the list marks the row.
    await page.route(`**/api/v1/approvals/${id}/approve`, (route) =>
      route.fulfill({
        status: 403,
        json: { error: `The walls of the runner this run is on block ${marker}, so no approval can admit it.`, reason: "runner_walls_host" },
      }),
    );
    try {
      await page.goto(`/runs/${runId}`);
      const row = page.getByTestId("live-approval-row").filter({ hasText: markerRe(marker) });
      await expect(row.getByRole("button", { name: "Approve" })).toBeEnabled();

      await row.getByRole("button", { name: "Approve" }).click();
      await expect(row.getByRole("button", { name: "Approve" })).toBeDisabled();
      await expect(row.getByRole("button", { name: "Deny" })).toBeEnabled();
      // Two list reads, so at least one started after the refusal.
      for (let i = 0; i < 2; i++) await page.waitForResponse((r) => r.url().includes("/api/v1/approvals?") && r.request().method() === "GET");
      await expect(row.getByRole("button", { name: "Approve" })).toBeDisabled();
      // A tab switch unmounts the strip. The run page still holds the refusal, for its Approvals tab and for the strip.
      await page.getByRole("tab", { name: /^Approvals/ }).click();
      await expect(page.getByRole("region", { name: APPROVALS_TAB.WAITING }).getByRole("button", { name: "Approve" })).toBeDisabled();
      await page.getByRole("tab", { name: /^Overview/ }).click();
      await expect(row.getByRole("button", { name: "Approve" })).toBeDisabled();
    } finally {
      deleteApproval(id);
    }
  });

  // #3438: the Approvals page card and the run's Approvals tab close on the same refusal the strip does.
  async function refuseFromDialog(page: Page, scope: ReturnType<Page["locator"]>, marker: string, id: string): Promise<void> {
    await page.route(`**/api/v1/approvals/${id}/approve`, (route) =>
      route.fulfill({
        status: 403,
        json: { error: `you are not granted egress host ${marker} — an admin decides this one, or can grant it to you`, reason: "capability_egress_host" },
      }),
    );
    await expect(scope.getByRole("button", { name: "Approve" })).toBeEnabled();
    await expect(scope.getByText(DENIED.APPROVE_CHIP, { exact: true })).toHaveCount(0);
    await scope.getByRole("button", { name: "Approve" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "Approve", exact: true }).click();
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await expect(dialog).toHaveCount(0);
    await expect(scope.getByRole("button", { name: "Approve" })).toBeDisabled();
    await expect(scope.getByRole("button", { name: "Deny" })).toBeDisabled();
    await expect(scope.getByText(DENIED.APPROVE_CHIP, { exact: true })).toBeVisible();
  }

  test("a capability_egress_host refusal turns the Approvals page card's buttons off and says why", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("3438-card");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });
    try {
      await page.goto("/approvals");
      await expect(page.getByRole("heading", { name: "Approvals", level: 1 })).toBeVisible();
      const card = page.locator("div.rounded-xl").filter({ hasText: markerRe(marker) }).filter({ has: page.getByRole("button", { name: "Approve" }) }).last();
      await refuseFromDialog(page, card, marker, id);
    } finally {
      deleteApproval(id);
    }
  });

  test("a capability_egress_host refusal turns the run Approvals tab's buttons off and says why", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("3438-tab");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });
    try {
      await page.goto(`/runs/${runId}`);
      await page.getByRole("tab", { name: /^Approvals/ }).click();
      await refuseFromDialog(page, page.getByRole("region", { name: APPROVALS_TAB.WAITING }), marker, id);
    } finally {
      deleteApproval(id);
    }
  });

  test("a boundary refusal turns the Approvals page card's Approve off, and Deny stays on", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const marker = uniqueMarker("walls-card");
    const id = seedPending({ kind: "egress_domain", runId, scope: { host: marker, port: 443 } });
    // The e2e install has no boundary that denies a host, so the refusal is stubbed.
    await page.route(`**/api/v1/approvals/${id}/approve`, (route) =>
      route.fulfill({ status: 403, json: { error: `The Wardyn boundary does not allow ${marker}.`, reason: "boundary_host" } }),
    );
    try {
      await page.goto("/approvals");
      await expect(page.getByRole("heading", { name: "Approvals", level: 1 })).toBeVisible();
      const card = page.locator("div.rounded-xl").filter({ hasText: markerRe(marker) }).filter({ has: page.getByRole("button", { name: "Approve" }) }).last();
      await expect(card.getByRole("button", { name: "Approve" })).toBeEnabled();
      await card.getByRole("button", { name: "Approve" }).click();
      const dialog = page.getByRole("dialog");
      await dialog.getByRole("button", { name: "Approve", exact: true }).click();
      await dialog.getByRole("button", { name: "Cancel" }).click();
      await expect(dialog).toHaveCount(0);
      await expect(card.getByRole("button", { name: "Approve" })).toBeDisabled();
      await expect(card.getByRole("button", { name: "Deny" })).toBeEnabled();
    } finally {
      deleteApproval(id);
    }
  });

  test("the Until picker refuses a time that has passed, and a card's hover reads as a date, not raw ISO", async ({ page }) => {
    clearPending();
    const marker = uniqueMarker("until-past");
    const id = seedPending({ kind: "egress_domain", scope: { domain: marker, port: 443 }, runId: runningRunId() });
    try {
      await gotoConsole(page);
      await gotoApprovals(page);
      const card = page.getByText(markerRe(marker)).first();
      await expect(card).toBeVisible();

      // #3173: the requested-at hover is formatted, never the wire string.
      const hovers = await page.locator("[title]").evaluateAll((els) => els.map((el) => el.getAttribute("title") ?? ""));
      expect(hovers.filter((t) => /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/.test(t))).toEqual([]);

      await page.getByRole("button", { name: "Approve" }).first().click();
      const dialog = page.getByRole("dialog");
      await dialog.getByRole("radiogroup", { name: "Decision scope" }).getByRole("radio", { name: /^Until…/ }).click();
      const field = dialog.getByLabel("Pick a time");
      const approve = dialog.getByRole("button", { name: "Approve", exact: true });
      await field.fill(toDatetimeLocalValue(new Date(aheadByHours(-9600))));
      await expect(dialog.getByRole("alert")).toHaveText(UNTIL_PAST);
      await expect(approve).toBeDisabled();
      await field.fill(toDatetimeLocalValue(new Date(aheadByHours(9600))));
      await expect(dialog.getByRole("alert")).toHaveCount(0);
      await expect(approve).toBeEnabled();
    } finally {
      deleteApproval(id);
    }
  });

  test("real member decides own egress but not foreign or tool approvals", async ({ page }) => {
    clearPending();
    await asRealSecurityAdmin(page);
    const foreignRun = await consoleAPI(page, "POST", "/api/v1/runs", { agent: "claude-code", task: "another person's approval" });
    expect(foreignRun.status, foreignRun.text).toBe(201);
    const foreignRunId = JSON.parse(foreignRun.text).id as string;
    const runId = await memberRunningRun(page);
    const ownId = seedPending({ runId, kind: "egress_domain", scope: { host: uniqueMarker("own") } });
    const foreignId = seedPending({ runId: foreignRunId, kind: "egress_domain", scope: { host: uniqueMarker("foreign") } });
    const toolId = seedPending({ runId, kind: "tool_call", scope: { tool: "bash", cmd: "pwd" } });
    try {
      const listed = await consoleAPI(page, "GET", "/api/v1/approvals");
      expect(listed.status).toBe(200);
      expect(JSON.parse(listed.text).map((row: { id: string }) => row.id).sort()).toEqual([ownId, toolId].sort());
      for (const action of ["approve", "deny"]) {
        const missing = await consoleAPI(page, "POST", `/api/v1/approvals/${randomUUID()}/${action}`, { reason: "test boundary", scope: "run" });
        expect(missing.status).toBe(404);
        for (const id of [foreignId, toolId]) {
          const refusal = await consoleAPI(page, "POST", `/api/v1/approvals/${id}/${action}`, { reason: "test boundary", scope: "run" });
          expect(refusal).toEqual(missing);
          expect(sql(`SELECT state FROM approvals WHERE id = '${id}'`)).toBe("PENDING");
        }
      }
      const decided = await consoleAPI(page, "POST", `/api/v1/approvals/${ownId}/deny`, { reason: "member refused own egress", scope: "run" });
      expect(decided.status, decided.text).toBe(200);
      expect(sql(`SELECT state || ':' || decided_by FROM approvals WHERE id = '${ownId}'`)).toBe(`DENIED:${MEMBER_PRINCIPAL}`);
    } finally {
      for (const id of [ownId, foreignId, toolId]) deleteApproval(id);
    }
  });

  test("negative: a non-egress kind (tool_call) stays disabled for a member on the SAME owned run", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const id = seedPending({ kind: "tool_call", runId, scope: { tool: "bash", cmd: "pwd" } });

    try {
      await page.goto(`/runs/${runId}`);
      await expect(page.getByText("Running", { exact: true }).first()).toBeVisible();

      const row = page.getByTestId("live-approval-row");
      await expect(row).toBeVisible();
      await expect(row.getByRole("button", { name: "Approve" })).toBeDisabled();
      await expect(row.getByRole("button", { name: "Deny" })).toBeDisabled();
      // credential/tool_call stay admin-only regardless of ownership — the
      // hint IS shown here, unlike the all-egress case above. Scoped to the
      // strip itself (see the positive test's comment for why). X3-F6: the
      // gate is !securityOperator (a security_admin passes it), so the hint
      // reads SECURITY_ONLY_REASON, not the plainer admin-only string.
      const panel = page.getByTestId("live-approvals");
      await expect(panel.getByText(SECURITY_ONLY_REASON, { exact: true })).toBeVisible();
    } finally {
      deleteApproval(id);
    }
  });
});

// ---------------------------------------------------------------------------
// notify-e4 (packet M6 S2): escalation chips on a pending card. The outbox the
// server projects them from is not seeded by this backend (no notification
// config), so the page's own GET /approvals is stubbed with rows that carry
// escalation_tier and sla_due_at; nothing is written to the database.
// ---------------------------------------------------------------------------
test.describe("Approvals screen — escalation chips", () => {
  test("a pending card shows 'Escalated · level 1' and 'Escalates in 40m', and a plain one shows neither", async ({ page }) => {
    const runId = anyRunId();
    const row = (marker: string, extra: Record<string, unknown>) => ({
      id: randomUUID(),
      run_id: runId,
      kind: "egress_domain",
      requested_scope: { host: marker },
      state: "PENDING",
      requested_at: new Date().toISOString(),
      ...extra,
    });
    const escalated = uniqueMarker("esc");
    const countdownOnly = uniqueMarker("cd");
    const plain = uniqueMarker("plain");
    const rows = [
      row(escalated, { escalation_tier: 1, sla_due_at: new Date(Date.now() + 40 * 60_000 + 30_000).toISOString() }),
      row(countdownOnly, { sla_due_at: new Date(Date.now() + 3 * 3_600_000 + 30_000).toISOString() }),
      row(plain, {}),
    ];
    await page.route(
      (url) => url.pathname === "/api/v1/approvals",
      (route) => {
        const url = new URL(route.request().url());
        if (route.request().method() !== "GET" || url.searchParams.get("state") !== "PENDING") return route.continue();
        return route.fulfill({ json: rows });
      },
    );
    await gotoConsole(page);
    await gotoApprovals(page);

    const card = (marker: string) => page.locator("div.rounded-xl").filter({ hasText: markerRe(marker) }).last();
    const first = card(escalated);
    await expect(first.getByText("Escalated · level 1")).toBeVisible();
    await expect(first.getByText("Escalates in 40m")).toBeVisible();
    const second = card(countdownOnly);
    await expect(second.getByText("Escalates in 3h")).toBeVisible();
    await expect(second.getByText(/^Escalated/)).toHaveCount(0);
    const third = card(plain);
    await expect(third).toBeVisible();
    await expect(third.getByText(/^Escalat/)).toHaveCount(0);
  });
});

// ---------------------------------------------------------------------------
// The run page says who a pending decision waits on, and where Review leads (#3030, #3032). A git credential
// mint is not on the live strip, so the Overview bar is the only prompt there, and it is an admin's to decide.
const MINT_SCOPE = { secret_name: "deploy-token", username: "ci" };

test.describe("the run page: Waiting on you, History and the Overview bar", () => {
  test("an admin sees it is their turn, Review leads to the Approvals tab sections, and so does the header chip", async ({ page }) => {
    clearPending();
    const runId = runningRunId();
    const pendingId = seedPending({ kind: "credential", runId, scope: MINT_SCOPE });
    const decidedId = randomUUID();
    sql(
      `INSERT INTO approvals (id, run_id, kind, requested_scope, state, requested_at, decided_at, decided_by, minted_jti, reason, decision_scope, policy_generation)
       VALUES ('${decidedId}','${runId}','credential','{"audience":"history.example"}'::jsonb,'APPROVED',now()-interval '5 min',now()-interval '4 min','admin@wardyn','jti-hist','ok','run', 1)`,
    );
    try {
      await gotoConsole(page);
      await page.goto(`/runs/${runId}`);
      const header = page.getByTestId("run-summary-header");
      await expect(header.getByTestId("run-status-sentence")).toHaveText("Waiting on you to decide.");

      // Overview: the bar carries what the live strip cannot, and Review lands on the Approvals tab.
      const bar = page.getByTestId("decision-bar");
      await expect(bar).toContainText("1 decision needs you");
      await bar.getByRole("button", { name: "Review" }).click();
      await expect(page.getByRole("tab", { name: /^Approvals/ })).toHaveAttribute("aria-selected", "true");
      await expect(page.getByRole("region", { name: "Waiting on you" })).toBeVisible();
      await expect(page.getByRole("region", { name: "Waiting on you" }).getByRole("button", { name: "Approve" })).toBeVisible();
      await expect(page.getByRole("region", { name: "History" })).toBeVisible();

      // The header chip is a link to the same tab.
      await page.getByRole("tab", { name: /^Overview/ }).click();
      await expect(page.getByRole("tab", { name: /^Overview/ })).toHaveAttribute("aria-selected", "true");
      await header.getByRole("button", { name: /Review/ }).click();
      await expect(page.getByRole("tab", { name: /^Approvals/ })).toHaveAttribute("aria-selected", "true");
    } finally {
      deleteApproval(pendingId);
      deleteApproval(decidedId);
    }
  });

  test("a member sees Waiting for an admin, with no Review, the way the Runs list says it", async ({ page }) => {
    clearPending();
    const runId = await memberRunningRun(page);
    const id = seedPending({ kind: "credential", runId, scope: MINT_SCOPE });
    try {
      await page.goto(`/runs/${runId}`);
      await expect(page.getByTestId("run-summary-header").getByTestId("run-status-sentence")).toHaveText("Waiting for an admin.");
      const bar = page.getByTestId("decision-bar");
      await expect(bar).toContainText("Waiting for an admin");
      await expect(bar.getByRole("button", { name: "Review" })).toHaveCount(0);
      await expect(page.getByText("Waiting on you to decide.")).toHaveCount(0);
      // The header chip offers no Review either, and the Approvals tab does not claim it is waiting on this viewer.
      await expect(page.getByTestId("run-summary-header").getByRole("button", { name: /Review/ })).toHaveCount(0);
      await page.getByRole("tab", { name: /^Approvals/ }).click();
      await expect(page.getByRole("region", { name: "Waiting for an admin" })).toBeVisible();
      await expect(page.getByRole("region", { name: "Waiting on you" })).toHaveCount(0);
    } finally {
      deleteApproval(id);
    }
  });
});
