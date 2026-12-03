/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// New Run and agent config from a drive (approved frames 1 to 3): the Load agent config box in a drive's Edit dialog
// reaches the request and puts a chip on the card; Review names the drive and who marked it; and with the
// organisation's switch off Review holds Launch with the server's refusal and offers Don't load it.
//
// The seeded backend runs no runner and holds no pool, so the workspace list, the drive catalogue and the preflight
// are stubbed, as new-run-files.spec.ts does. The preflight is computed from the body it was sent.
import type { Page } from "@playwright/test";
import { test, expect, continueNewRun, gotoConsole, navToRoute } from "./fixtures";
import { AGENT_CONFIG } from "../src/app/components/wardyn/copy/agent-config";
import { NR_FILES } from "../src/app/components/wardyn/copy/new-run/files";
import { NR_REVIEW } from "../src/app/components/wardyn/copy/new-run/review";
import { NR_SHAPE } from "../src/app/components/wardyn/copy/new-run/shape";
import { NR_SHARED } from "../src/app/components/wardyn/copy/new-run/shared";
import { NR_START } from "../src/app/components/wardyn/copy/new-run/start";
import { NR_TOOLS } from "../src/app/components/wardyn/copy/new-run/tools";

const POOL = { id: "f2222222-2222-4222-8222-222222222222", name: "General", scope: "organization" };
const DRIVE = {
  id: "f3333333-3333-4333-8333-333333333333", name: "Scratch", section: "user", source: "personal", backend: "docker_volume",
  target: "/home/agent/drive", writable: true, enforcement: "filesystem", legacy: true, owned: true, team: false,
};
type Body = { drives?: { drive_id: string; read_only?: boolean; agent_config?: boolean }[]; start_folder?: { drive_id?: string }; experience?: string };

const unlimited = { default: { value: 0, unlimited: true }, cap: { value: 0, unlimited: true } };
const limits = (run_type: string) => ({
  run_type, cpu_millis: unlimited, memory_mib: unlimited,
  disk_mib: { default: { value: 10240 }, cap: { value: 20480 }, default_source: "pool", cap_source: "pool" },
  lifetime_sec: unlimited, lifetime_span_sec: unlimited, lifetime_lease_sec: unlimited, no_end_allowed: true, concurrency: [],
});

/** The preflight the server would answer for `body`; with `off` the organisation's switch refuses a marked drive. */
async function stub(page: Page, off = false): Promise<Body[]> {
  const sent: Body[] = [];
  await page.route("**/api/v1/workspaces*", (route) => route.fulfill({ json: [] }));
  await page.route("**/api/v1/runner-pools*", (route) =>
    route.fulfill({
      json: {
        pools: [{ ...POOL, availability: "available", run_types: ["background", "interactive"], run_types_source: "pool", barrier_options: [{ class: "CC1", available: true, default: true, default_source: "server" }] }],
        default: { pool_id: POOL.id, selection: "organisation_default" },
      },
    }),
  );
  await page.route("**/api/v1/runs/preflight", (route) => {
    const body = route.request().postDataJSON() as Body;
    sent.push(body);
    if (off && body.drives?.some((d) => d.agent_config)) {
      return route.fulfill({ status: 422, json: { error: "This organisation does not let a run take agent config from a drive.", reason: "drive_agent_config_off" } });
    }
    return route.fulfill({
      json: {
        setup_items: [], enforced_confinement_class: "CC2",
        runner_pool: { ...POOL, revision: 1, selection: "organisation_default" },
        runner_pools: [{ ...POOL, availability: "available", main_drive: { enforcement: "filesystem", basis: "substrate", keep: { supported: false }, drive_mounts: true } }],
        limits: limits(body.experience ?? "interactive"),
        attachments: (body.drives ?? []).map((d) => ({
          kind: "drive", drive_id: d.drive_id, name: DRIVE.name, target: DRIVE.target, read_only: d.read_only === true,
          starts_here: body.start_folder?.drive_id === d.drive_id, ...(d.agent_config ? { agent_config: true } : {}),
        })),
      },
    });
  });
  await page.route("**/api/v1/me/drives*", (route) => route.fulfill({ json: { drives: [DRIVE], pool_checked: true } }));
  return sent;
}

const dialog = (page: Page) => page.getByRole("dialog");
const cards = (page: Page) => page.getByTestId("nr-attach-card");
const last = (sent: Body[]): Body => sent.at(-1) ?? {};
const press = (page: Page, name: string) => page.getByRole("button", { name, exact: true }).click();

/** An Environment opens with the person's own drive attached and starting there. */
async function toFiles(page: Page) {
  await gotoConsole(page);
  await navToRoute(page, "/runs/new");
  await page.getByRole("button", { name: NR_START.GUIDED_FOOT }).click();
  await press(page, NR_SHAPE.ENV_TITLE);
  await press(page, NR_SHARED.CONTINUE_TO(NR_SHARED.STEP_HARNESSES));
  await press(page, NR_SHARED.CONTINUE_TO(NR_SHARED.STEP_FILES));
  await expect(page.getByRole("heading", { name: NR_FILES.TITLE })).toBeVisible();
  await expect(cards(page).filter({ hasText: DRIVE.name })).toBeVisible();
}

async function markDrive(page: Page) {
  await page.getByRole("button", { name: NR_FILES.EDIT_NAMED(DRIVE.name) }).click();
  await dialog(page).getByRole("checkbox", { name: new RegExp(AGENT_CONFIG.LABEL) }).check();
  await dialog(page).getByRole("button", { name: NR_FILES.SAVE, exact: true }).click();
  await expect(dialog(page)).toBeHidden();
}

async function toReview(page: Page) {
  await page.locator("#nr-main-drive-size").fill("10");
  await page.locator("#nr-main-drive-size").blur();
  await continueNewRun(page, NR_TOOLS.TITLE);
  await continueNewRun(page, NR_REVIEW.TITLE);
}

test.describe("New Run: Load agent config on a drive", () => {
  test("is off by default; ticking it in Edit marks the drive in the request and puts the chip on its card", async ({ page }) => {
    const sent = await stub(page);
    await toFiles(page);
    await expect.poll(() => last(sent).drives).toEqual([{ drive_id: DRIVE.id }]);
    await expect(cards(page).getByText(AGENT_CONFIG.CHIP)).toHaveCount(0);

    await markDrive(page);
    await expect.poll(() => last(sent).drives).toEqual([{ drive_id: DRIVE.id, agent_config: true }]);
    await expect(cards(page).filter({ hasText: DRIVE.name })).toContainText(AGENT_CONFIG.CHIP);
  });

  test("Review says which drive loads agent config and that the person added it", async ({ page }) => {
    await stub(page);
    await toFiles(page);
    await markDrive(page);
    await toReview(page);
    const line = page.getByTestId("agent-config-line");
    await expect(line).toContainText(`${AGENT_CONFIG.REVIEW_LEAD(1)} ${DRIVE.name}, ${AGENT_CONFIG.REVIEW_ADDED}.`);
    await expect(line.getByRole("button", { name: AGENT_CONFIG.REVIEW_CHANGE })).toBeVisible();
    await expect(page.locator("[data-review-group=work]").getByText(AGENT_CONFIG.REVIEW_CHIP)).toBeVisible();
  });

  test("with the organisation's switch off, Review holds Launch, and Don't load it unmarks the drive and lets it go", async ({ page }) => {
    const sent = await stub(page, true);
    await toFiles(page);
    await markDrive(page);
    await toReview(page);
    const blockers = page.locator("#nr-blockers");
    await expect(blockers).toContainText(AGENT_CONFIG.REFUSED([DRIVE.name]));
    await expect(page.getByRole("button", { name: NR_REVIEW.LAUNCH_RUN })).toBeDisabled();

    await blockers.getByRole("button", { name: AGENT_CONFIG.REFUSED_FIX(1) }).click();
    await expect.poll(() => last(sent).drives).toEqual([{ drive_id: DRIVE.id }]);
    await expect(blockers).not.toContainText(AGENT_CONFIG.ORG_OFF);
    await expect(page.getByTestId("agent-config-line")).toHaveCount(0);
  });
});
