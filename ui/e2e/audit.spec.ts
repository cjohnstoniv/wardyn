/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { test, expect, gotoConsole, navTo, navToRoute } from "./fixtures";
import type { Locator, Page } from "@playwright/test";

// Audit screen e2e (src/app/components/screens/audit.tsx).
//
// The redesign replaced the old columnar table with a DAY-GROUPED event stream:
// each row renders a plain-language verb (describeEvent) rather than the raw
// dotted action, the facets are Radix <Select>s (Event kind + Actor) instead of
// pill buttons, a count badge reports the loaded window, and clicking a run's id
// chip drills into that run's authoritative trail (a DrillBanner + server re-query).
//
// The seeded backend produces a small, deterministic trail purely from the seed:
// 9 `run.create` (rendered "Created the run"), 9 `identity.mint` ("Minted a
// workload identity"), and 1 `secret.write` ("Stored a secret"). Crucially, this
// admin-token backend is NOT in local mode, so EVERY seeded event is actor_type
// = system (the creator is attributed as the non-human admin-token actor, and
// identity mints + secret writes are inherently system) — so the Human and Agent
// actor facets are empty here. Exact event COUNTS depend on backend dispatch
// details, so these specs assert relative/structural behavior, never a fixed N.

// The count badge: "<n> event(s)", shown only when status === "ready".
function eventCount(page: Page): Locator {
  return page.getByText(/^\d+ events?$/);
}

// Open one of the two facet <Select>s (labelled "Event" / "Actor") and pick an
// option by its visible label.
async function selectFacet(page: Page, facet: "Event" | "Actor", option: string) {
  await page.getByRole("combobox", { name: facet }).click();
  await page.getByRole("option", { name: option, exact: true }).click();
}

// A row's plain-language verb (substring match; each verb is followed by its
// target). Scoped to <main> so the sidebar never interferes.
function verb(page: Page, text: string): Locator {
  return page.locator("main").getByText(text);
}

test.beforeEach(async ({ page }) => {
  await gotoConsole(page, "admin");
  await navTo(page, "Audit");
  await expect(page.getByRole("heading", { name: "Audit" })).toBeVisible();
});

test("renders the seeded, day-grouped audit trail with append-only framing", async ({ page }) => {
  // Wait for the loaded window: the count badge appears once status is ready.
  await expect(eventCount(page)).toBeVisible();

  // Append-only framing + the live-tail chip.
  await expect(page.getByText(/Append-only\./i)).toBeVisible();
  await expect(page.getByText("Live · appending")).toBeVisible();

  // The three seeded action kinds render as plain-language verbs (not raw
  // dotted actions).
  await expect(verb(page, "Stored a secret")).toBeVisible();
  await expect(verb(page, "Created the run").first()).toBeVisible();
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();

  // Events are grouped by day; all seeded events are recent, so the "Today"
  // group header is present.
  await expect(page.getByText("Today")).toBeVisible();

  // Append-order regression guard: the stream renders in the server's
  // authoritative order, never client re-sorted (audit.tsx's never-resort
  // invariant). The global window is newest-first, so the FIRST verb row is
  // the LAST-appended seed event — the single secret.write.
  await expect(
    page
      .locator("main")
      .getByText(/Stored a secret|Created the run|Minted a workload identity/)
      .first(),
  ).toContainText("Stored a secret");
});

test("the truncated indicator is ABSENT below the 500-event cap", async ({ page }) => {
  await expect(eventCount(page)).toBeVisible();
  // Far under the cap, so the truncation warning must not appear.
  await expect(page.getByText(/Showing the newest 500 events/i)).toHaveCount(0);
  await expect(page.getByText(/\(truncated\)/i)).toHaveCount(0);
});

test("the Event facet narrows by kind (Credentials vs Lifecycle)", async ({ page }) => {
  await expect(eventCount(page)).toBeVisible();

  // Credentials bucket = identity.mint + secret.write; run.create is lifecycle.
  await selectFacet(page, "Event", "Credentials");
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();
  await expect(verb(page, "Stored a secret")).toBeVisible();
  await expect(verb(page, "Created the run")).toHaveCount(0);

  // Lifecycle keeps run.create and drops the credential-family events.
  await selectFacet(page, "Event", "Lifecycle");
  await expect(verb(page, "Created the run").first()).toBeVisible();
  await expect(verb(page, "Minted a workload identity")).toHaveCount(0);

  // Restore the full window.
  await selectFacet(page, "Event", "All events");
  await expect(verb(page, "Created the run").first()).toBeVisible();
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();
});

test("the Actor facet narrows: seeded events are all system; human/agent are empty", async ({ page }) => {
  await expect(eventCount(page)).toBeVisible();
  const fullCount = await eventCount(page).innerText();

  // Every seeded event is actor_type=system, so System keeps them all.
  await selectFacet(page, "Actor", "System");
  await expect(eventCount(page)).toHaveText(fullCount);
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();
  await expect(verb(page, "Created the run").first()).toBeVisible();

  // No human-attributed events were seeded → empty state.
  await selectFacet(page, "Actor", "Human");
  await expect(page.getByText("No events match these filters.")).toBeVisible();
  await expect(eventCount(page)).toHaveText("0 events");

  // No agent-attributed events either.
  await selectFacet(page, "Actor", "Agent");
  await expect(page.getByText("No events match these filters.")).toBeVisible();
  await expect(eventCount(page)).toHaveText("0 events");

  // 'All actors' restores the full window.
  await selectFacet(page, "Actor", "All actors");
  await expect(eventCount(page)).toHaveText(fullCount);
});

test("search filters by action / actor / target text", async ({ page }) => {
  await expect(eventCount(page)).toBeVisible();
  const search = page.getByPlaceholder("Search events, domains, run IDs…");

  // "identity.mint" matches the raw action of the mint events only (the rows
  // render the verb, but search reads the underlying action field).
  await search.fill("identity.mint");
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();
  await expect(verb(page, "Created the run")).toHaveCount(0);

  // "secret" matches the single secret.write event.
  await search.fill("secret");
  await expect(verb(page, "Stored a secret")).toBeVisible();

  // A term that matches nothing → empty state.
  await search.fill("zzz-no-such-event");
  await expect(page.getByText("No events match these filters.")).toBeVisible();
  await expect(eventCount(page)).toHaveText("0 events");

  await search.fill("");
  await expect(verb(page, "Stored a secret")).toBeVisible();
});

// #3036: the run.create sentence no longer prints the run's long id; the reference beside it names the run.
test("a run.create row names the run once, by reference, not by its 36-character id", async ({ page }) => {
  const row = page.locator("main div.flex.flex-wrap").filter({ hasText: "Created the run" }).filter({ has: page.getByTestId("run-ref") }).last();
  await expect(row.getByText(/^Created the run$/)).toBeVisible();
  await expect(row).not.toContainText(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/);
  await expect(row.getByTestId("run-ref").getByRole("button").last()).toHaveAttribute("title", /^[0-9a-f-]{36}\s+Click to copy$/);
});

test("clicking a run drills into that run's trail, and 'Show all events' restores the window", async ({ page }) => {
  await expect(eventCount(page)).toBeVisible();
  const fullCount = await eventCount(page).innerText();

  // Each event that belongs to a run renders a run reference (#3036): the run's title, then a short mono id that
  // copies. The title is the way in; clicking it re-queries the server for that run's authoritative trail.
  const ref = page.locator('main [data-testid="run-ref"]').first();
  await expect(ref.getByRole("button").last()).toHaveText(/^[0-9a-f]{8}$/);
  await ref.getByRole("button").first().click();

  // The DrillBanner appears (its "Show all events" clear action + "Open run"
  // link are unique to it) and the window narrows below the full trail.
  await expect(page.getByRole("button", { name: "Show all events" })).toBeVisible();
  await expect(page.getByRole("link", { name: /Open run/ })).toBeVisible();
  await expect(eventCount(page)).not.toHaveText(fullCount);

  // The run's own trail carries its create + identity mint; the run-less
  // secret.write is not part of any single run's trail — its absence is the
  // cross-run no-leak guarantee.
  await expect(verb(page, "Created the run").first()).toBeVisible();
  await expect(verb(page, "Minted a workload identity").first()).toBeVisible();
  await expect(verb(page, "Stored a secret")).toHaveCount(0);

  // Clearing the drill re-queries the global window and the full trail returns.
  await page.getByRole("button", { name: "Show all events" }).click();
  await expect(page.getByRole("button", { name: "Show all events" })).toHaveCount(0);
  await expect(eventCount(page)).toHaveText(fullCount);
});

// #1878: on a failed-connection row (builtin:tunnel-failed) the rule-source chip
// and a long cause sat beside the sentence and squeezed it to zero width. The
// text stayed in the DOM and the tooltip, so only a measured box shows it.
test("a failed-connection row keeps its sentence visible beside a long cause", async ({ page }) => {
  await page.route(/\/api\/v1\/audit(\?|$)/, (route) =>
    route.fulfill({
      json: [
        {
          id: "e2e-tunnel-failed",
          time: new Date().toISOString(),
          actor_type: "agent",
          actor: "spiffe://wardyn/agent",
          action: "egress.deny",
          target: "flaky.example.com:443",
          outcome: "denied",
          run_id: "run_e2etunnelfailed",
          data: {
            rule_source: "builtin:tunnel-failed",
            cause: `upstream connection reset after the tunnel opened ${"while relaying the response body ".repeat(8)}`,
          },
        },
      ],
    }),
  );
  for (const width of [1280, 1500, 1920]) {
    await page.setViewportSize({ width, height: 900 });
    await page.reload();
    const sentence = page.locator("main").getByText("Failed egress to flaky.example.com:443");
    await expect(sentence).toBeVisible();
    const box = await sentence.boundingBox();
    expect(box?.width ?? 0, `sentence width at ${width}`).toBeGreaterThan(100);
  }
});

// A run.build row the image cache answered says the image was reused; a real build still says built.
test("a cache-hit image row reads reused, a build reads built", async ({ page }) => {
  const row = (id: string, data: Record<string, unknown>) => ({
    id,
    time: new Date().toISOString(),
    actor_type: "system",
    actor: "wardynd",
    action: "run.build",
    target: `ws-${id}`,
    outcome: "success",
    run_id: "run_e2eimagecache",
    data,
  });
  await page.route(/\/api\/v1\/audit(\?|$)/, (route) =>
    route.fulfill({ json: [row("hit", { cache_hit: true }), row("miss", { cache_hit: false })] }),
  );
  await page.reload();
  await expect(verb(page, "Reused the cached sandbox image — ws-hit")).toBeVisible();
  await expect(verb(page, "Built the sandbox image — ws-miss")).toBeVisible();
});

// The call id on an egress row that went to a gateway: a line under the sentence, copied whole. It is text from the wire, so
// a value that is not a UUID is not shown. A row without it has the sentence alone.
test("an egress row shows its gateway call id with a copy button; a row without one is unchanged", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  const callId = "3f2a1c70-8e4b-4d19-a6f2-5b0c7de19a44";
  const row = (id: string, action: string, target: string, data: Record<string, unknown>) => ({
    id,
    time: new Date().toISOString(),
    actor_type: "agent",
    actor: "spiffe://wardyn/agent",
    action,
    target,
    outcome: action === "egress.deny" ? "denied" : "success",
    run_id: "run_e2ecallid",
    data,
  });
  await page.route(/\/api\/v1\/audit(\?|$)/, (route) =>
    route.fulfill({
      json: [
        row("with", "egress.allow", "gateway.example.com", { gateway_call_id: callId }),
        row("without", "egress.allow", "registry.example.com", {}),
        row("hostile", "egress.allow", "evil.example.com", { gateway_call_id: "<b>x</b>" }),
      ],
    }),
  );
  await page.reload();
  await expect(verb(page, "Allowed egress to gateway.example.com")).toBeVisible();
  const lines = page.getByTestId("audit-call-id");
  await expect(lines).toHaveCount(1);
  await expect(lines).toHaveText(`Call id ${callId}`);
  await expect(verb(page, "Allowed egress to registry.example.com")).toBeVisible();
  await expect(verb(page, "Allowed egress to evil.example.com")).toBeVisible();
  await lines.getByRole("button", { name: "Copy call id" }).click();
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(callId);
});

// A long run's trail is served oldest-first, so the drill-in asks for its NEWEST page (order=desc): the events an
// operator investigates are at the end, and the note names the cut as the start of the trail.
test("a run drill-in over the page cap shows the newest events and says the earliest are cut", async ({ page }) => {
  const asked: string[] = [];
  const row = (n: number) => ({
    id: `e2e-long-${n}`,
    time: new Date(Date.now() - (2000 - n) * 1000).toISOString(),
    actor_type: "system",
    actor: "wardynd",
    action: n === 1999 ? "run.kill" : "egress.allow",
    target: n === 1999 ? "run_e2elong" : `host${n}.example.com:443`,
    outcome: "success",
    run_id: "run_e2elong",
    data: {},
  });
  await page.route(/\/api\/v1\/audit(\?|$)/, (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get("run_id") !== "run_e2elong") return route.fallback();
    asked.push(url.searchParams.get("order") ?? "");
    // The server's newest window, newest first.
    return route.fulfill({ headers: { "X-Wardyn-Truncated": "true" }, json: Array.from({ length: 1000 }, (_, i) => row(1999 - i)) });
  });
  await navToRoute(page, "/admin/audit?run_id=run_e2elong");
  await expect(page.getByText(/Showing the newest 1000 events for this run/)).toBeVisible();
  await expect(verb(page, "host1998.example.com:443")).toBeVisible();
  expect(asked.length).toBeGreaterThan(0);
  expect(asked.every((o) => o === "desc")).toBe(true);
});

// A read still in flight for the run filter the operator just left must not repaint that run's trail over the
// all-events list (the next poll tick used to be the only thing that corrected it).
test("a slow read for a cleared run filter does not repaint that run's trail", async ({ page }) => {
  const event = (id: string, target: string, run_id: string) => ({
    id,
    time: new Date().toISOString(),
    actor_type: "system",
    actor: "wardynd",
    action: "run.build",
    target,
    outcome: "success",
    run_id,
    data: { cache_hit: false },
  });
  let release!: () => void;
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route(/\/api\/v1\/audit(\?|$)/, async (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get("run_id") === "run_e2eslow") {
      await held;
      return route.fulfill({ json: [event("slow-1", "ws-slow", "run_e2eslow")] });
    }
    return route.fulfill({ json: [event("all-1", "ws-all", "run_e2eother")] });
  });
  await navToRoute(page, "/admin/audit?run_id=run_e2eslow");
  await page.getByRole("button", { name: "Show all events" }).click();
  await expect(verb(page, "Built the sandbox image — ws-all")).toBeVisible();

  const answered = page.waitForResponse((r) => r.url().includes("run_id=run_e2eslow"));
  release();
  await answered;
  // Two frames: the stale answer, if it were applied, has repainted by then.
  await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
  await expect(verb(page, "Built the sandbox image — ws-slow")).toHaveCount(0);
  await expect(verb(page, "Built the sandbox image — ws-all")).toBeVisible();
});
