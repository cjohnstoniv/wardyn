/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { FORM_ACTIONS } from "../src/app/components/wardyn/copy/form-actions";
import { randomUUID } from "node:crypto";
import {
  test,
  expect,
  ADMIN_TOKEN,
  MEMBER_PRINCIPAL,
  asRealMember,
  ignoreMissingRunner,
  gotoConsole,
  mockMemberRole,
  mockSecurityAdminRole,
  navTo,
  navToRoute,
  sidebarLink,
  chooseFiles,
  continueNewRun,
  launchRun,
  newRunHeading,
  submitLaunch,
  fillMainDriveSize,
  mockPreflightClear,
  walkGuidedToFiles,
} from "./fixtures";
import { UNSAVED_GUARD } from "../src/app/components/wardyn/copy/shell";
import { NR_FILES } from "../src/app/components/wardyn/copy/new-run/files";
import { NR_REVIEW } from "../src/app/components/wardyn/copy/new-run/review";
import { NR_SHARED } from "../src/app/components/wardyn/copy/new-run/shared";
import { NR_START } from "../src/app/components/wardyn/copy/new-run/start";
import { NR_TOOLS } from "../src/app/components/wardyn/copy/new-run/tools";
import { DRIVE_REFUSAL } from "../src/app/lib/drive-refusals";
import { DRIVES, DRIVE_MEMBER, PEOPLE, PERM, PREVIEW } from "../src/app/lib/user-drives-copy";
import { GOVERNANCE as GOV, MEMBER } from "../src/app/lib/governance-copy";
import { OPERATOR_ONLY_REASON } from "../src/app/components/wardyn/copy";
import { VIEW_REFUSAL } from "../src/app/components/wardyn/copy/console-view";
import type { MeUserDrive } from "../src/app/lib/api/health";
import type { Locator, Page } from "@playwright/test";

// ---------------------------------------------------------------------------
// User drives e2e (0.7) — lane: drives, port 8288, db wardyn_e2e.
//
// Every expected string is IMPORTED from lib/user-drives-copy.ts (which
// re-exports the §7.1 canon it reuses — PERM/PEOPLE/PREVIEW — so this file has
// ONE import site for drive copy) plus governance-copy.ts for the two strings
// §7.1 deliberately leaves at their own home: the priority column and the
// preview's "not saved" footer, and the door's own LIMIT_DRIVE_LABEL. Nothing
// here retypes a sentence: a copy change must break this spec rather than let
// the screen drift away from docs/design/user-drives-prompt.md §7.
//
// WHAT THIS DEPLOYMENT CAN AND CANNOT MOUNT
// ----------------------------------------
// scripts/e2e-backend.sh boots wardynd with `-runner none` — it dispatches
// nothing — but with WARDYN_RUNNER_TARGET=docker, the test-harness override
// that moves the REGISTRATION boundary alone (cmd/wardynd/boot_flags.go, and
// its own boot_runner_target_test.go). So GET /api/v1/drives answers
// runner_target "docker", types.ValidateUserDrive accepts the two backends
// DriveBackend.RunnerTarget() calls docker — `docker_volume` and `host_path` —
// and the whole authoring walk is real here: a drive is registered, allocated,
// previewed and deleted through the API and the browser, against the daemon.
//
// Two ceilings remain, and both are ASSERTED rather than assumed:
//
//   THE K8S PAIR IS UNMOUNTABLE. `k8s_pvc` / `k8s_pvc_static` name the other
//   target, so validateUserDrive answers 400 for them. The editor never offers
//   them (backendsFor), which is why the runner-mismatch refusal is pinned on
//   the WIRE below rather than through the picker — exactly where drive-editor
//   .tsx says it stays: "the 400 stays on the API path, where `wardyn drive
//   apply` will meet it".
//
//   NO WARDYN_USER_DRIVE_HOST_ROOTS. The harness sets none, so
//   host_roots_configured is false and `host_path` is OFFERED WITH ITS REASON
//   and disabled. Every test that touches that option reads the flag off the
//   wire and asserts the arm this deployment is actually in, so a harness that
//   grows roots stays green for the right reason.
//
// The authoring walk still carries skipUnlessMountable() — it reads the
// SERVER's own runner_target, so the file needs no edit if the harness moves
// again. But a guard that skips is a guard that can hide a dozen tests, which
// is exactly what happened here before 814c20f6: THE FIRST TEST IN THIS FILE
// ASSERTS THE TARGET, so a daemon booted without the override is one red test
// rather than eight silent skips.
//
// What is spliced, and why, in each place:
//
//   THE THREE ROLES. mockMemberRole / mockSecurityAdminRole splice /me only,
//   so these prove RENDER behaviour — server-side authorization is pinned in
//   Go (the operatorOnly route group, authz_test.go). fixtures.ts's own
//   documented ceiling, not a shortcut taken here.
//
//   /me.user_drive. A member's allocation is resolved from an OIDC session's
//   claims, and this harness authenticates by bearer token, so the three
//   display moments are spliced onto the REAL /me response — route.fetch() +
//   patch + refulfill, the technique fixtures.ts's mockMemberRole documents,
//   so the shape around it stays genuine. The ABSENT arm needs no splice and
//   is asserted unmocked, because the real backend genuinely answers
//   user_drive:null for this caller. The resolver that fills the field is
//   pinned server-side (internal/api/user_drives_test.go,
//   internal/types/user_drive_test.go).
//
// SERIAL IS PER-BLOCK, not per-file. Only two blocks below build state across
// their own tests — the governance door (a profile one test writes and the
// next reads) and the authoring walk — and those two declare it themselves.
// Configuring it for the whole file would make the first failure cascade into
// a dozen silent skips, which is exactly how this file's first gate run hid
// twelve unrun tests behind one broken assertion.

const auth = { Authorization: `Bearer ${ADMIN_TOKEN}` };

// The authoring walk's objects. USER is a literal because there IS no seeded
// member identity in this harness: the bearer token authenticates as
// "admin-token" and isOperator reads "no session role to demote" for any
// caller with no OIDC human session, so a subject to allocate to has to be
// named rather than discovered — the same choice governance.spec.ts makes for
// its own assignment subject.
const NAME = "team-scratch";
const RENAMED = "team-scratch-2";
const USER = "contractor@corp.example";

// The member's allocation as /me would carry it. 10240 MiB is a whole multiple
// of 1024, so driveSizeLabel spells it "10 GiB" — the GIB arm of the one size
// helper, which a MiB-sized fixture would leave unexercised.
const ALLOCATED: MeUserDrive = {
  name: NAME,
  backend: "docker_volume",
  size_mib: 10240,
  writable: true,
  enforcement: "none",
  home_name: "a1b2c3d4e5",
};
const SIZE = DRIVES.SIZE_GIB(10);

// CONSOLE-RULES §6 — exactly ONE `default`-variant (teal) button on the screen
// at any moment. The default variant is `bg-primary` (ui/button.tsx), and the
// editor's Writable / the form's Enabled switches paint bg-primary too when
// checked (form-primitives.tsx), and a selected Segmented option does (aria-pressed, #2832) — excluded, because a toggle is not an action.
// Scoped to <main>: the app shell's own "New run" in the top bar is a default
// button on every screen and is not this surface's.
const tealActions = (page: Page) => page.locator("main").locator('button.bg-primary:not([role="switch"]):not([aria-pressed])');

// The screen draws TWO tables once there is anything in them — the drives
// list's Name column and the allocations list's Drive column — and a drive
// NAME is a cell in both. Every row assertion says which one it means.
const drivesTable = (page: Page) => page.getByRole("table").first();
const allocationsTable = (page: Page) => page.getByRole("table").nth(1);

// The editor's four long option labels, split the way DriveBackend.RunnerTarget()
// splits them: ONE deployment is offered its own pair and never the other's
// (drive-editor.tsx's backendsFor). The picker assertion below reads the target
// off the wire and expects exactly one of these two lists.
const DOCKER_BACKENDS: string[] = [DRIVES.BACKEND_DOCKER_VOLUME, DRIVES.BACKEND_HOST_PATH];
const K8S_BACKENDS: string[] = [DRIVES.BACKEND_K8S_PVC, DRIVES.BACKEND_K8S_PVC_STATIC];
const BACKEND_LABELS = [...DOCKER_BACKENDS, ...K8S_BACKENDS];

// Reach /drives the way the product does: it has NO nav item, and the
// Workspaces header's outline button is the one door from a nav-bearing
// screen (user-drives-prompt.md §6). Using it here means the entry point is
// exercised by every test that needs the screen, not only by the one that
// asserts it.
async function gotoDrives(page: Page): Promise<void> {
  // The Admin view: the User view's Workspaces has no door (#2887).
  await gotoConsole(page, "admin");
  await navTo(page, "Workspaces");
  await page.getByRole("button", { name: DRIVES.TITLE, exact: true }).click();
  await expect(page.getByRole("heading", { name: DRIVES.TITLE, level: 1 })).toBeVisible();
}

// The two substrates DriveBackend.RunnerTarget() can name. Anything else —
// "none", the value `-runner none` resolves without the override, above all —
// refuses every backend at validateUserDrive, and no drive can exist.
const MOUNTABLE_TARGETS = ["docker", "k8s"];

// The deployment's own answer, read off the wire rather than hard-coded, so
// nothing in this file needs an edit the day the harness moves substrate.
async function snapshot(page: Page): Promise<{ runner_target: string; host_roots_configured: boolean }> {
  const res = await page.request.get("/api/v1/drives", { headers: auth });
  expect(res.status(), "GET /api/v1/drives should answer for the admin bearer").toBe(200);
  return (await res.json()) as { runner_target: string; host_roots_configured: boolean };
}

// Skip a test that needs a drive to EXIST. It passes on this harness — see the
// header — and the first test asserts the target, so this can never again go
// back to hiding the walk behind a dozen quiet skips.
async function skipUnlessMountable(page: Page): Promise<void> {
  const { runner_target: target } = await snapshot(page);
  test.skip(
    !MOUNTABLE_TARGETS.includes(target),
    `this deployment's runner_target is "${target}", so validateUserDrive refuses every backend and no drive can be created — boot the e2e daemon with a mounting runner target to run the authoring walk`,
  );
}

// ONE handler, deliberately not fixtures.ts's mockMemberRole plus a second
// route: Playwright runs the most recently registered matching handler FIRST,
// and this one answers with route.fetch(), which goes to the NETWORK rather
// than to the other handler — so a second route on /me would silently drop
// whichever patch it did not itself carry. The three role fields are exactly
// mockMemberRole's; user_drive and the door ride beside them.
async function mockMemberDrive(page: Page, drive: MeUserDrive | null, deniedBy = ""): Promise<void> {
  await page.route("**/api/v1/me", async (route) => {
    const response = await route.fetch();
    const json = await response.json();
    json.role = "user";
    json.operator = false;
    json.security_operator = false;
    json.user_drive = drive;
    json.user_drive_denied_by_unit = deniedBy;
    await route.fulfill({ response, json });
  });
  // New Run's Files step reads the same allocation as a row of the person's drive catalogue.
  await mockDriveCatalogue(page, deniedBy ? { drives: [], denied_by_unit: deniedBy } : { drives: drive ? [catalogueRow(drive)] : [] });
}

// A catalogue id the real server has no drive for: an attach is then refused in the server's own words.
const DRIVE_ID = "5d111111-1111-4111-8111-111111111111";
const catalogueRow = (d: MeUserDrive) => ({
  id: DRIVE_ID, name: d.name, section: "user", source: "personal", backend: d.backend, target: "/home/agent/drive",
  writable: d.writable, size_mib: d.size_mib, enforcement: d.enforcement, legacy: true, ...(d.paused ? { unavailable_reason: "paused" } : {}),
});

async function mockDriveCatalogue(page: Page, catalogue: object): Promise<void> {
  await page.route("**/api/v1/me/drives*", (route) => route.fulfill({ json: { pool_checked: true, ...catalogue } }));
}

// The run request the console actually put on the wire. Captured and PASSED
// THROUGH (route.fallback, so a preflight answered elsewhere still is), and the
// real server still answers the create — the launch refusal below is the
// server's, not a stub's.
type LaunchBody = { drive?: object; drives?: { drive_id: string; read_only?: boolean }[]; start_folder?: object; workspaces?: object[] };

async function watchLaunch(page: Page): Promise<{ body: LaunchBody | null }> {
  const seen: { body: LaunchBody | null } = { body: null };
  await page.route("**/api/v1/runs**", async (route) => {
    if (route.request().method() === "POST") seen.body = route.request().postDataJSON() as LaunchBody;
    await route.fallback();
  });
  return seen;
}

// New Run's Files step, as a person reaches it, once its drive catalogue has answered. An agent task is
// used because an Environment run opens with the person's drive already attached when it can be (A18),
// and these cases are about what the person is offered before they choose anything.
async function openFilesStep(page: Page): Promise<void> {
  await navToRoute(page, "/runs/new");
  await expect(newRunHeading(page, NR_START.TITLE)).toBeVisible();
  const listed = page.waitForResponse((r) => new URL(r.url()).pathname === "/api/v1/me/drives");
  await walkGuidedToFiles(page, { shape: "agent_task" });
  await listed;
}

// The Files step's Add dialog on the person's own drives: Add, then the "User drive" type.
async function openUserDrives(page: Page): Promise<Locator> {
  await page.getByRole("button", { name: NR_FILES.ADD_ARIA }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: new RegExp(`^${NR_FILES.KIND_USER_DRIVE}`) }).click();
  await expect(dialog.getByRole("heading", { name: NR_FILES.ADD_USER_DRIVE_TITLE })).toBeVisible();
  return dialog;
}

const driveOption = (dialog: Locator): Locator => dialog.getByRole("radio", { name: new RegExp(`^${NAME}`) });
const driveAccess = (dialog: Locator): Locator => dialog.locator("#nr-mount-access");
const driveCard = (page: Page): Locator => page.getByTestId("nr-attach-card").filter({ hasText: NAME });

// Chooses the drive and adds it at the path Wardyn assigns, read-only for this run when asked. The first
// thing added is where the run starts.
async function addDrive(page: Page, readOnly = false): Promise<void> {
  const dialog = await openUserDrives(page);
  await driveOption(dialog).check();
  await dialog.getByRole("button", { name: NR_SHARED.CONTINUE, exact: true }).click();
  if (readOnly) await driveAccess(dialog).selectOption("read");
  await dialog.getByRole("button", { name: NR_FILES.ADD_CONFIRM, exact: true }).click();
  await expect(dialog).toBeHidden();
  await fillMainDriveSize(page);
}

// Reaches Review and runs the launch until the SERVER's refusal is on screen: either the preflight already
// carries it as a blocker, or Launch opens the Name dialog and the create answers it there.
async function launchUntilRefused(page: Page, title: string, sentence: string): Promise<void> {
  await continueNewRun(page, NR_TOOLS.TITLE);
  await continueNewRun(page, NR_REVIEW.TITLE);
  const refusal = page.getByText(sentence).first();
  const launch = page.locator("button:enabled", { hasText: NR_REVIEW.LAUNCH_RUN });
  await expect(refusal.or(launch).first()).toBeVisible();
  if (!(await refusal.isVisible())) await submitLaunch(page, title);
  await expect(refusal).toBeVisible();
}

// ---------------------------------------------------------------------------
// 1. The registry over a deployment that dispatches nowhere — unmocked.
// ---------------------------------------------------------------------------

test.describe("drives — an empty registry says what it is, not what went wrong", () => {
  test("the empty registry is the header and its empty state — no allocations, no preview, ONE teal", async ({
    page,
  }) => {
    // THE HARNESS ASSERTION (see the header). The authoring walk below is
    // guarded by skipUnlessMountable, and a daemon booted without
    // WARDYN_RUNNER_TARGET turns that guard into eight silent skips. Asserting
    // the target in the file's FIRST test makes that regression one red line.
    const { runner_target: target } = await snapshot(page);
    expect(
      MOUNTABLE_TARGETS,
      `runner_target is "${target}": scripts/e2e-backend.sh must boot wardynd with WARDYN_RUNNER_TARGET, or no drive can be registered and this file's authoring walk silently skips`,
    ).toContain(target);

    await gotoDrives(page);

    // Rendered through withMono (the mount target is a literal), so the string
    // is split across a <p> and a mono <span> — the <p> is still the smallest
    // element carrying all of it.
    await expect(page.getByText(DRIVES.LEAD)).toBeVisible();
    await expect(page.getByText(DRIVES.DRIVES_TITLE, { exact: true })).toBeVisible();
    await expect(page.getByText(/A drive is one place storage comes from/)).toHaveCount(0);

    // Empty, not unconfigured: there is deliberately no "drives not configured"
    // state (§7.4), so a fresh install reads as a feature nobody has filled in.
    await expect(page.getByText(DRIVES.EMPTY_TITLE)).toBeVisible();
    await expect(page.getByText(/Runs keep nothing between them/)).toHaveCount(0);
    await expect(page.getByText(DRIVES.FETCH_FAILED_TITLE)).toHaveCount(0);

    // AND NOTHING ELSE. Mock state 1 is the header and this empty state: the
    // allocations block gates on a drive existing (drives-screen.tsx), because
    // "No allocations yet" over a registry with no drives is a confident answer
    // to a question nobody can ask yet, and the preview travels with it. Every
    // string that block owns is absent here, not merely empty.
    for (const gone of [
      DRIVES.ALLOC_TITLE,
      DRIVES.ALLOC_LEAD,
      DRIVES.PRECEDENCE,
      DRIVES.EMPTY_ALLOC_TITLE,
      DRIVES.EMPTY_ALLOC_BODY,
      DRIVES.ADD_TITLE,
      DRIVES.EFFECT_NOTE,
      DRIVES.SIGNIN_NOTE,
      DRIVES.PREVIEW_TITLE,
      DRIVES.PREVIEW_LEAD,
      PREVIEW.FIELD_CLAIMS_HINT,
      GOV.PREVIEW_NOT_SAVED,
    ]) {
      // Substring, not exact: an absence assertion that only holds for the
      // whole-element form would pass on a screen that split the sentence.
      await expect(page.getByText(gone)).toHaveCount(0);
    }
    await expect(page.locator("#drive-preview-claims")).toHaveCount(0);

    // ONE teal, and with no drives it is the empty state's own New drive —
    // never the allocation form's Allocate, which does not exist yet.
    await expect(tealActions(page)).toHaveCount(1);
    await expect(page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true })).toHaveClass(/bg-primary/);
  });

  test("the deployment facts the console cannot derive come off the wire", async ({ page }) => {
    const res = await page.request.get("/api/v1/drives", { headers: auth });
    expect(res.status()).toBe(200);
    const snap = await res.json();

    // Both lists are present and empty — nil Go slices encode as null, and the
    // client coerces, so an empty ARRAY here is the contract the screen maps
    // over.
    expect(snap.drives).toEqual([]);
    expect(snap.grants).toEqual([]);
    // The two scalars the backend picker is built from. A boolean, never the
    // roots themselves: a host path an admin may not read is not a hint.
    expect(typeof snap.host_roots_configured).toBe("boolean");
    expect(typeof snap.runner_target).toBe("string");
  });
});

// ---------------------------------------------------------------------------
// 2. The editor over an empty registry — it offers this runner's backends and
//    nothing else, and every refusal it renders is the SERVER's.
// ---------------------------------------------------------------------------

test.describe("drives — the editor offers what this deployment can mount, and only that", () => {
  test("it opens IN PLACE, under the list it edits — and Save is the screen's one teal", async ({ page }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();

    // Under the list it edits — not a dialog.
    const editor = page.getByTestId("drives-drive-editor");
    await expect(editor).toBeVisible();
    await expect(page.getByRole("alertdialog")).toHaveCount(0);
    await expect(editor.getByRole("heading", { name: DRIVES.EDITOR_TITLE_NEW })).toBeVisible();
    await expect(editor.getByText(DRIVES.NAME_HINT)).toBeVisible();
    await expect(editor.getByText(DRIVES.BACKEND_HINT)).toBeVisible();
    await expect(editor.getByText(DRIVES.HOME_HINT)).toBeVisible();
    // The rule renders under the directory field for EVERY option, because it
    // is what a claim is measured against whichever template names it.
    await expect(editor.getByText(DRIVES.HOME_RULE)).toBeVisible();
    await expect(editor.getByText(DRIVES.WRITABLE_HINT)).toBeVisible();
    await expect(editor.getByText(DRIVES.RECLAIM_HINT)).toBeVisible();

    // With no drives there is no allocations block to collapse — the block
    // gates on a drive existing, so opening the editor cannot summon one. The
    // collapse itself is pinned in the authoring walk, where a drive exists.
    await expect(page.getByTestId("drives-add-allocation-collapsed")).toHaveCount(0);
    await expect(page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true })).toHaveCount(0);

    // ONE default-weight action on the surface, and it is Save drive — the
    // editor opens in the empty state's place, so its New drive is gone (#3052).
    await expect(tealActions(page)).toHaveCount(1);
    await expect(page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true })).toHaveClass(/bg-primary/);
    await expect(page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true })).toHaveCount(0);
    // Save waits for the one field that has no default.
    await expect(page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true })).toBeDisabled();

    // The shared form bar: the count appears with the first edit, and Save is the bar's.
    const bar = editor.getByTestId("form-actions");
    await expect(bar.getByTestId("form-actions-unsaved")).toHaveText("");
    await page.locator("#drive-name").fill("pinned-unsaved");
    await expect(bar.getByTestId("form-actions-unsaved")).toHaveText(FORM_ACTIONS.UNSAVED(1));

    await page.getByRole("button", { name: PEOPLE.CANCEL, exact: true }).click();
    await expect(page.getByTestId("drives-drive-editor")).toHaveCount(0);
  });

  test("the picker is this runner's two backends — never the other target's, and never one it cannot bind", async ({
    page,
  }) => {
    const { runner_target: target, host_roots_configured: roots } = await snapshot(page);
    await gotoDrives(page);
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();
    const editor = page.getByTestId("drives-drive-editor");

    // backendsFor() answers with the pair THIS runner can mount and nothing
    // else, so the picker never shows a pair whose every save would meet a 400
    // (Q3). The offered/absent split is derived from the wire, not hard-coded:
    // the SAME inversion of DriveBackend.RunnerTarget() the console makes.
    await expect(editor.getByText(DRIVES.FIELD_BACKEND, { exact: true })).toBeVisible();
    const offered = target === "k8s" ? K8S_BACKENDS : DOCKER_BACKENDS;
    for (const label of BACKEND_LABELS) {
      await expect(editor.getByRole("button", { name: label })).toHaveCount(offered.includes(label) ? 1 : 0);
    }

    // A share this deployment cannot bind is OFFERED WITH ITS REASON, never
    // offered and refused: with no WARDYN_USER_DRIVE_HOST_ROOTS set, the option
    // is disabled and the reason IS its hint.
    if (target === "docker") {
      const share = editor.getByRole("button", { name: DRIVES.BACKEND_HOST_PATH });
      if (roots) {
        await expect(share).toBeEnabled();
        await expect(editor.getByText(DRIVES.BACKEND_UNAVAILABLE_DOCKER_ROOTS)).toHaveCount(0);
      } else {
        await expect(share).toBeDisabled();
        await expect(editor.getByText(DRIVES.BACKEND_UNAVAILABLE_DOCKER_ROOTS)).toBeVisible();
      }
    }

    // The backend-specific fields follow the SELECTION, not the screen: the
    // editor opens on the first offered backend, and neither of the other two
    // backends' fields is drawn beside it.
    await expect(page.locator("#drive-storage-class")).toHaveCount(target === "k8s" ? 1 : 0);
    await expect(page.locator("#drive-host-root")).toHaveCount(0);
  });

  test("Save renders the SERVER's own refusal under the console's heading, and writes nothing", async ({
    page,
  }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();
    const editor = page.getByTestId("drives-drive-editor");

    // A name of nothing but punctuation. The backend/runner mismatch cannot be
    // AUTHORED here — the picker offers only backends this runner can mount,
    // which is the point of the test above — so the refusal exercised through
    // the editor is one it can actually meet: driveSlug() empties this name,
    // and a drive whose slug names no storage object is refused at the write.
    // What is pinned is the RENDERING contract, and it is the same for every
    // 400 the server composes.
    await page.locator("#drive-name").fill("---");
    await expect(page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true })).toBeEnabled();
    await page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true }).click();

    // The heading is the console's; the body is the SERVER's prose, which names
    // the field and the reason — both of which a frozen sentence would have had
    // to drop (§7.1's "deliberately absent" table). PLAIN, not mono: it is
    // prose that quotes a wire fact, not a literal.
    await expect(editor.getByText(DRIVES.SAVE_REFUSED_TITLE)).toBeVisible();
    const refusal = editor.getByText(/must contain at least one letter or digit/);
    await expect(refusal).toBeVisible();
    await expect(refusal).not.toHaveClass(/font-mono/);
    // SAVE_ERROR is the unreachable-server arm, not a refusal — a 400 must
    // never render it.
    await expect(editor.getByText(DRIVES.SAVE_ERROR)).toHaveCount(0);

    // Nothing was written: the editor stays open over the refusal and the list
    // behind it is still empty.
    await expect(editor).toBeVisible();
    await page.getByRole("button", { name: PEOPLE.CANCEL, exact: true }).click();
    await expect(page.getByText(DRIVES.EMPTY_TITLE)).toBeVisible();
  });

  test("the OTHER target's backend is refused on the WIRE, where `wardyn drive set` meets it", async ({
    page,
  }) => {
    const { runner_target: target } = await snapshot(page);
    // The pair this runner CANNOT mount, named on the API path the picker
    // deliberately does not offer. Otherwise a valid row — a share names its
    // homes from a claim, so `sub`, not `hash` — which makes the backend the
    // only thing wrong with it.
    const foreign = target === "k8s" ? "docker_volume" : "k8s_pvc_static";
    const res = await page.request.post("/api/v1/drives", {
      headers: auth,
      data: { name: "refused-on-the-wire", backend: foreign, home_template: "sub", reclaim: "retain" },
    });
    // A statement about THIS deployment's substrate, so a 400 at the write
    // rather than a 422 on somebody's run three days later.
    expect(res.status()).toBe(400);
    const { error } = await res.json();
    expect(error).toMatch(/cannot be mounted by this deployment's runner/);
    // It names the runner it could not be mounted by — the half of the sentence
    // that tells an admin which deployment they are on.
    expect(error).toContain(`(${target})`);

    // And the registry is still empty — the refusal is not a partial write.
    const snap = await (await page.request.get("/api/v1/drives", { headers: auth })).json();
    expect(snap.drives).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// 3. The door. A security admin's whole authority over drives is this row —
//    /drives itself is SUPER — so it lives in the governance profile editor
//    and its two strings live in governance-copy.ts, never in the drives
//    module (user-drives-prompt.md §5 #5).
// ---------------------------------------------------------------------------

test.describe("drives — the door is a governance limit, not a drives control", () => {
  // The second test reads the profile the first one writes.
  test.describe.configure({ mode: "serial" });
  const DOOR = "no-drives-here";

  test("the profile editor's third limit shuts it, and the profiles table chips it", async ({ page }) => {
    await gotoConsole(page, "admin");
    await navTo(page, "Governance");
    await page.getByRole("button", { name: GOV.NEW_CTA, exact: true }).click();

    const editor = page.getByTestId("governance-profile-editor");
    await expect(editor.getByText(GOV.LIMITS_LEAD)).toBeVisible();
    await page.locator("#governance-profile-name").fill(DOOR);

    // The third LimitRow, beside the two launch modes — and its hint says what
    // it overrides: an allocation the admin already made.
    const door = editor.getByRole("switch", { name: GOV.LIMIT_DRIVE_LABEL });
    await expect(door).toHaveAttribute("aria-checked", "false");
    await expect(editor.getByText(GOV.LIMIT_DRIVE_HINT)).toBeVisible();
    await door.click();
    await expect(door).toHaveAttribute("aria-checked", "true");

    await page.getByRole("button", { name: GOV.SAVE, exact: true }).click();

    // The chip, beside the other two limits' (user-drives mock, state 6).
    const row = page.getByRole("table").first().getByRole("row", { name: new RegExp(DOOR) });
    await expect(row.getByText(GOV.LIMIT_DRIVE_LABEL)).toBeVisible();
    await expect(row.getByText(GOV.LIMITS_NONE)).toHaveCount(0);

    // It was a real write, not local state.
    await page.reload();
    await expect(
      page.getByRole("table").first().getByRole("row", { name: new RegExp(DOOR) }).getByText(GOV.LIMIT_DRIVE_LABEL),
    ).toBeVisible();
  });

  test("the stored limit is the door: deny_user_drive on the profile itself", async ({ page }) => {
    const snap = await (await page.request.get("/api/v1/governance", { headers: auth })).json();
    const profile = snap.units.find((p: { name: string }) => p.name === DOOR);
    expect(profile, `profile ${DOOR} missing — did the door test run?`).toBeTruthy();
    // The limits object is the whole statement: the drive door shut, and
    // neither launch mode touched by it.
    expect(profile.limits).toEqual({ deny_user_drive: true });
  });
});

// ---------------------------------------------------------------------------
// 4. Who may reach the registry. /me is spliced for the ROLE only; server-side
//    authorization is Go's (the operatorOnly route group).
// ---------------------------------------------------------------------------

test.describe("drives — the registry is SUPER's, reached from Setup, Workspaces and Settings", () => {
  test("an admin reaches it from the Setup nav, from Workspaces and from the Settings card", async ({
    page,
  }) => {
    await gotoConsole(page, "admin");
    // rc.8 nav (owner ruling q8): a super admin's Setup lists User drives too, as a security admin's does.
    await expect(page.getByRole("link", { name: new RegExp(`^${DRIVES.TITLE}`) })).toHaveCount(1);

    await navTo(page, "Workspaces");
    // `outline`, never teal: the teal stays on Add workspace, because a drive
    // is allocated rather than onboarded.
    const door = page.getByRole("button", { name: DRIVES.TITLE, exact: true });
    await expect(door).toBeVisible();
    await expect(door).not.toHaveClass(/bg-primary/);
    await door.click();
    await expect(page).toHaveURL(/\/admin\/drives$/);

    // The second home of the same component (setup step + Settings).
    await navToRoute(page, "/admin/settings");
    const card = page.getByTestId("user-drives-card");
    await expect(card).toBeVisible();
    // A link row (#3048), not an accordion: the count rides its face.
    // It counts ALLOCATIONS, never people — and with none it says so rather
    // than rendering a zero.
    await expect(card.getByText(DRIVES.CARD_EMPTY)).toBeVisible();
    await card.getByRole("link").click();
    await expect(page).toHaveURL(/\/admin\/drives$/);
  });

  // #2827 (b): the nav item is a security admin's own, and the page behind it is
  // a read: the drives and allocations list, the preview, and no write control.
  test("a security admin is offered neither door, but reads the Drives page with no write control", async ({ page }) => {
    const name = `secadmin-read-${randomUUID().slice(0, 8)}`;
    const res = await page.request.post("/api/v1/drives", {
      headers: auth,
      data: { name, backend: "docker_volume", home_template: "hash", reclaim: "retain" },
    });
    expect(res.status(), await res.text()).toBe(201);
    const driveId = (await res.json()).id as string;
    try {
      await mockSecurityAdminRole(page);
      await gotoConsole(page, "admin");

      // The registry's two doors are the super admin's.
      await navTo(page, "Workspaces");
      await expect(page.getByRole("button", { name: DRIVES.TITLE, exact: true })).toHaveCount(0);
      await navToRoute(page, "/admin/settings");
      await expect(page.getByTestId("user-drives-card")).toHaveCount(0);

      // Their own door is the sidebar item.
      await sidebarLink(page, "User drives").click();
      await expect(page).toHaveURL(/\/admin\/drives$/);
      await expect(page.getByRole("heading", { name: DRIVES.TITLE, level: 1 })).toBeVisible();
      await expect(page.getByRole("cell", { name, exact: true })).toBeVisible();
      await expect(page.getByText(OPERATOR_ONLY_REASON)).toHaveCount(0);
      await expect(page.getByText(DRIVES.FETCH_FAILED_TITLE)).toHaveCount(0);

      // Read-only: none of the writes is on the page, disabled or otherwise.
      await expect(page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true })).toHaveCount(0);
      await expect(page.getByRole("button", { name: `${DRIVES.EDIT} ${name}` })).toHaveCount(0);
      await expect(page.getByRole("button", { name: `${DRIVES.DELETE} ${name}` })).toHaveCount(0);
      await expect(page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true })).toHaveCount(0);
      await expect(page.getByRole("button", { name: new RegExp(`^${PERM.REMOVE} `) })).toHaveCount(0);
      await expect(page.getByRole("button", { name: DRIVES.PREVIEW_CTA, exact: true })).toBeVisible();
    } finally {
      await page.request.delete(`/api/v1/drives/${driveId}`, { headers: auth });
    }
  });

  test("a member is offered neither door either", async ({ page }) => {
    await mockMemberRole(page);
    await gotoConsole(page);

    await navTo(page, "Workspaces");
    await expect(page.getByRole("button", { name: DRIVES.TITLE, exact: true })).toHaveCount(0);
    // Governance is not theirs either — the door that could shut their drive
    // is a screen they never see.
    await expect(sidebarLink(page, "Governance")).toHaveCount(0);

    // Reaching /admin/drives directly: a member is refused by VIEW, before the
    // Drives screen mounts. The tier refusal (PageHeader + OperatorOnlyHint on a
    // 403 read) is the screen's own and is pinned in drives-screen.test.tsx;
    // the member never gets that far, and nothing behind the refusal is
    // fetched. The role splice leaves the bearer the admin's, so a GET /drives
    // is routed to the real server's 403 shape and counted: it must not happen.
    let driveReads = 0;
    await page.route("**/api/v1/drives", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      driveReads++;
      await route.fulfill({
        status: 403,
        contentType: "application/json",
        body: JSON.stringify({ error: "forbidden" }),
      });
    });
    await navToRoute(page, "/admin/drives");
    await expect(page.getByRole("heading", { name: VIEW_REFUSAL.TITLE })).toBeVisible();
    await expect(page.getByText(VIEW_REFUSAL.BODY)).toBeVisible();
    await expect(page.getByRole("heading", { name: DRIVES.TITLE, level: 1 })).toHaveCount(0);
    await expect(page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true })).toHaveCount(0);
    expect(driveReads).toBe(0);
    // The refusal card's one action is the way back to the member's own Runs
    // (console-view.tsx ViewGate: navigate("/runs"), no request, no write). It
    // is named and counted; no other primary action is on the page.
    const back = page.getByRole("button", { name: VIEW_REFUSAL.CTA, exact: true });
    await expect(back).toHaveCount(1);
    await expect(tealActions(page).filter({ hasNotText: new RegExp(`^${VIEW_REFUSAL.CTA}$`) })).toHaveCount(0);
  });
});

// ---------------------------------------------------------------------------
// 5. The member's four states. Three are spliced onto the real /me (see the
//    header); the fourth — no allocation — is the real answer and is unmocked.
// ---------------------------------------------------------------------------

test.describe("drives — what the member is told at New run", () => {
  test("NO allocation and an open door: no drive is offered, and nothing explains one", async ({ page }) => {
    // Unspliced: the absent-row doctrine. The real backend genuinely answers
    // an empty catalogue for this caller, so this arm needs no mock.
    await mockMemberRole(page);
    await gotoConsole(page);
    await openFilesStep(page);
    const dialog = await openUserDrives(page);
    await expect(dialog.getByRole("radio")).toHaveCount(0);
    // Not even an "ask an admin" line: with no door shut there is nothing to
    // explain (§2.5's absent-row rule — the canon has no string for it).
    await expect(dialog.getByTestId("nr-drive-reason")).toHaveCount(0);
  });

  test("a WRITABLE allocation: offered, attached as Can edit, and narrowed only by choice", async ({ page }) => {
    await mockMemberDrive(page, ALLOCATED);
    await gotoConsole(page);
    await openFilesStep(page);

    // Off by default: attaching is a choice per run, never a default for an agent task.
    await expect(driveCard(page)).toHaveCount(0);
    const dialog = await openUserDrives(page);
    await expect(driveOption(dialog)).toBeEnabled();
    await driveOption(dialog).check();
    await dialog.getByRole("button", { name: NR_SHARED.CONTINUE, exact: true }).click();

    // Only a writable allocation can be narrowed, and the choice opens on Can edit (Q5) — a run may
    // narrow what an admin granted, never widen it.
    await expect(driveAccess(dialog)).toHaveValue("edit");
    await driveAccess(dialog).selectOption("read");
    await dialog.getByRole("button", { name: NR_FILES.ADD_CONFIRM, exact: true }).click();
    await expect(driveCard(page)).toContainText(NR_FILES.ACCESS_READ);
    await expect(driveCard(page)).toContainText(NR_FILES.STARTS_HERE);
  });

  test("a READ-ONLY allocation has no access choice — there is nothing to narrow", async ({ page }) => {
    await mockMemberDrive(page, { ...ALLOCATED, writable: false });
    await gotoConsole(page);
    await openFilesStep(page);
    const dialog = await openUserDrives(page);
    await driveOption(dialog).check();
    await dialog.getByRole("button", { name: NR_SHARED.CONTINUE, exact: true }).click();
    // Absent, not disabled: the admin's read-only is stated, with no control to park.
    await expect(driveAccess(dialog)).toHaveCount(0);
    await expect(dialog.getByTestId("nr-dialog-locked")).toContainText(NR_FILES.ACCESS_READ);
  });

  test("a PAUSED allocation stays listed, cannot be chosen, and says why", async ({ page }) => {
    await mockMemberDrive(page, { ...ALLOCATED, paused: true });
    await gotoConsole(page);
    await openFilesStep(page);
    const dialog = await openUserDrives(page);
    await expect(driveOption(dialog)).toBeDisabled();
    await expect(dialog.getByText(DRIVE_MEMBER.NR_PAUSED)).toBeVisible();
  });

  test("the DOOR outranks the allocation, and names the profile that shut it", async ({ page }) => {
    // Denied AND allocated: the door is checked first and independently, so
    // "ask an admin for an allocation" — the obvious advice — is never given
    // to someone whose profile is the actual reason.
    await mockMemberDrive(page, ALLOCATED, "walled");
    await gotoConsole(page);
    await openFilesStep(page);
    const dialog = await openUserDrives(page);
    await expect(dialog.getByTestId("nr-drive-reason")).toHaveText(DRIVE_MEMBER.NR_DENIED("walled"));
    await expect(dialog.getByRole("radio")).toHaveCount(0);
  });

  // R1-F139 == R4-F052: the catalogue's four closed `unavailable` tokens (three here, the fourth just
  // below; user_drives_resolve.go), spliced the same way ALLOCATED/paused/denied are above — a display
  // fact this harness cannot genuinely produce (it would need a truncated groups snapshot or a
  // governance-resolution failure), so the RENDER contract is what this pins: file-sources.ts maps each
  // token to its own sentence, one line where the drives would be, same shape as NR_DENIED.
  async function mockMemberDriveUnavailable(page: Page, token: string): Promise<void> {
    await mockMemberRole(page);
    await mockDriveCatalogue(page, { drives: [], unavailable: token });
  }

  test("unavailable:governance_unavailable renders NR_GOVERNANCE_UNAVAILABLE", async ({ page }) => {
    await mockMemberDriveUnavailable(page, "governance_unavailable");
    await gotoConsole(page);
    await openFilesStep(page);
    await expect((await openUserDrives(page)).getByTestId("nr-drive-reason")).toHaveText(DRIVE_MEMBER.NR_GOVERNANCE_UNAVAILABLE);
  });

  test("unavailable:unavailable and :unmountable both render NR_UNAVAILABLE", async ({ page }) => {
    for (const token of ["unavailable", "unmountable"]) {
      await mockMemberDriveUnavailable(page, token);
      await gotoConsole(page);
      await openFilesStep(page);
      await expect((await openUserDrives(page)).getByTestId("nr-drive-reason")).toHaveText(DRIVE_MEMBER.NR_UNAVAILABLE);
    }
  });

  // The fourth closed token has its own line: the launch path's stale-groups
  // sentence, reused verbatim by the dialog (file-sources.ts).
  test("unavailable:groups_snapshot_stale renders MEMBER.DENIED_STALE_GROUPS", async ({ page }) => {
    await mockMemberDriveUnavailable(page, "groups_snapshot_stale");
    await gotoConsole(page);
    await openFilesStep(page);
    await expect((await openUserDrives(page)).getByTestId("nr-drive-reason")).toHaveText(MEMBER.DENIED_STALE_GROUPS);
  });

  test("Getting Started carries the chip and the sentence that a drive is not a workspace", async ({ page }) => {
    await mockMemberDrive(page, ALLOCATED);
    await gotoConsole(page);
    await navToRoute(page, "/setup");

    await expect(page.getByRole("heading", { name: "What's set up for you" })).toBeVisible();
    await expect(page.getByText(DRIVE_MEMBER.GS_DRIVE_CHIP(NAME, SIZE, DRIVES.MODE_RW_INLINE))).toBeVisible();
    // Placed in the workspace card because that is the one place a drive and a
    // workspace get conflated — and the sentence says a drive is not one.
    await expect(page.getByText(DRIVE_MEMBER.GS_DRIVE_BODY)).toBeVisible();
  });

  test("…and with no allocation, Getting Started grows no chip and no placeholder", async ({ page }) => {
    await mockMemberRole(page);
    await gotoConsole(page);
    await navToRoute(page, "/setup");

    await expect(page.getByRole("heading", { name: "What's set up for you" })).toBeVisible();
    await expect(page.getByText(/^Drive · /)).toHaveCount(0);
    await expect(page.getByText(DRIVE_MEMBER.GS_DRIVE_BODY)).toHaveCount(0);
  });
});

// ---------------------------------------------------------------------------
// 6. The request reaches the server. THE strongest leg this harness can prove:
//    the console's wire shape is asserted on the way past, and the REAL server
//    answers its own drives[] refusal — which it could only raise if the entry
//    was actually on the request.
// ---------------------------------------------------------------------------

test.describe("drives — adding the drive puts `drives` on the wire", () => {
  test("an added drive is sent by its catalogue id, and the server answers its refusal verbatim", async ({ page }) => {
    await mockMemberDrive(page, ALLOCATED);
    const seen = await watchLaunch(page);
    await gotoConsole(page);
    await openFilesStep(page);
    await addDrive(page);

    // The refusal is the SERVER's own sentence, rendered verbatim (a blocker
    // on Review, or the Name dialog's error) — and this backend can only have
    // raised it by reading the entry off the request: it holds no such drive.
    await launchUntilRefused(page, "e2e drive mount", DRIVE_REFUSAL.NOT_FOUND(DRIVE_ID));

    // …and the shape the console put there: the catalogue id, nothing else.
    // No path and no directory — the server resolves where the drive mounts
    // (pkg/client.DriveAttachment) — and never beside the older flag.
    expect(seen.body?.drives).toEqual([{ drive_id: DRIVE_ID }]);
    expect(seen.body?.drive).toBeUndefined();
  });

  test("narrowing to read-only rides the same entry, as read_only", async ({ page }) => {
    await mockMemberDrive(page, ALLOCATED);
    const seen = await watchLaunch(page);
    await gotoConsole(page);
    await openFilesStep(page);
    await addDrive(page, true);

    await launchUntilRefused(page, "e2e drive mount ro", DRIVE_REFUSAL.NOT_FOUND(DRIVE_ID));
    expect(seen.body?.drives).toEqual([{ drive_id: DRIVE_ID, read_only: true }]);
  });

  test("untouched, both keys are ABSENT — and the run launches, exactly as it did before 0.7", async ({ page }) => {
    // The negative control, and the absent-row doctrine on the wire: a request
    // with no `drive` and no `drives` is "mount nothing", byte for byte what
    // every run sent before this feature existed. Unmocked ADMIN session,
    // which genuinely has no allocation and therefore no drive to leave alone.
    // The hermetic backend builds no barrier, so the check that would hold
    // Launch for that is answered clear; the create is the real server's.
    await mockPreflightClear(page);
    const seen = await watchLaunch(page);
    await gotoConsole(page);
    // On the STEP THAT OFFERS IT — asserted before the launch, not from /runs,
    // where its absence would be true of every screen in the app.
    await openFilesStep(page);
    const dialog = await openUserDrives(page);
    await expect(dialog.getByRole("radio")).toHaveCount(0);
    await dialog.getByRole("button", { name: NR_SHARED.CANCEL, exact: true }).click();

    // The launch itself: an agent task with no extra files.
    await chooseFiles(page);
    await continueNewRun(page, NR_TOOLS.TITLE);
    await continueNewRun(page, NR_REVIEW.TITLE);
    await launchRun(page, "e2e no drive");
    expect(seen.body).not.toBeNull();
    expect(seen.body?.drive).toBeUndefined();
    expect(seen.body?.drives).toBeUndefined();
  });
});

// ---------------------------------------------------------------------------
// 7. The negative control: the member-only strings belong to the member.
// ---------------------------------------------------------------------------

test.describe("drives — an admin's New run says none of the member's sentences", () => {
  test("no drive, no reason line — the admin's own catalogue has no allocation", async ({ page }) => {
    await gotoConsole(page);
    await openFilesStep(page);

    // Without this the member assertions above would pass just as well on
    // a dialog that offers the drive to everybody.
    const dialog = await openUserDrives(page);
    await expect(dialog.getByRole("radio")).toHaveCount(0);
    await expect(dialog.getByTestId("nr-drive-reason")).toHaveCount(0);
    for (const s of [DRIVE_MEMBER.NR_PAUSED, DRIVE_MEMBER.NR_UNAVAILABLE, DRIVE_MEMBER.NR_GOVERNANCE_UNAVAILABLE]) {
      await expect(page.getByText(s)).toHaveCount(0);
    }
    await dialog.getByRole("button", { name: NR_SHARED.CANCEL, exact: true }).click();

    // …and this User-view session offers no door to the admin's drive registry (#2887). The draft has a shape
    // by now, so leaving it is confirmed.
    await navTo(page, "Workspaces");
    await page.getByRole("alertdialog", { name: UNSAVED_GUARD.TITLE }).getByRole("button", { name: UNSAVED_GUARD.LEAVE }).click();
    // The User view's Workspaces has no door to /admin/drives (#2887); the Admin view keeps it.
    await expect(page.getByRole("button", { name: DRIVES.TITLE, exact: true })).toHaveCount(0);
  });
});

// ---------------------------------------------------------------------------
// 8. The authoring walk — GUARDED. See the header: no drive can exist on a
//    deployment whose runner mounts nothing, so every test below skips on this
//    harness and runs UNMODIFIED once the e2e daemon boots with a mounting
//    runner target. Seeding is through the API and the browser, never the DB.
// ---------------------------------------------------------------------------

test.describe("drives — the admin's authoring walk (needs a runner that can mount)", () => {
  // One drive, carried the length of the walk.
  test.describe.configure({ mode: "serial" });

  test.beforeEach(async ({ page }) => {
    await skipUnlessMountable(page);
  });

  test("registering a drive: it lands in the table, allocated to nobody", async ({ page }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();
    const editor = page.getByTestId("drives-drive-editor");

    await page.locator("#drive-name").fill(NAME);
    // The managed volume this runner can mount. Selected explicitly rather
    // than trusted to be the default, because the default is whatever the
    // deployment offers first.
    await editor.getByRole("button", { name: DRIVES.BACKEND_DOCKER_VOLUME }).click();
    await page.locator("#drive-size").fill("10240");
    await editor.getByRole("switch", { name: DRIVES.FIELD_WRITABLE }).click();
    await page.locator("#drive-reclaim-retain").click();
    await page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true }).click();

    // The row, in the table's own vocabulary: the kind chip over the wire
    // value, the size with its enforcement gloss, the mode as a WORD.
    const row = drivesTable(page).getByRole("row", { name: new RegExp(NAME) });
    await expect(row.getByRole("cell", { name: NAME, exact: true })).toBeVisible();
    await expect(row.getByText(DRIVES.KIND_MANAGED)).toBeVisible();
    await expect(row.getByText(SIZE)).toBeVisible();
    // A Docker managed volume has no byte cap, and the row says so on the
    // number rather than only in the note below the table.
    await expect(row.getByText(DRIVES.ENFORCEMENT_NONE)).toBeVisible();
    await expect(row.getByText(DRIVES.MODE_RW, { exact: true })).toBeVisible();
    await expect(row.getByText(DRIVES.RECLAIM_RETAIN)).toBeVisible();
    // Allocated to NOBODY — the zero state is a sentence, not a count.
    await expect(row.getByText(DRIVES.ALLOCATED_NONE)).toBeVisible();

    // The honesty note appears with the first row and is said ONCE.
    await expect(page.getByText(DRIVES.HONESTY)).toBeVisible();
    await expect(page.getByText(DRIVES.EMPTY_TITLE)).toHaveCount(0);

    // It was a real write.
    await page.reload();
    await expect(drivesTable(page).getByRole("cell", { name: NAME, exact: true })).toBeVisible();
  });

  test("with a drive to allocate, the add form takes the teal — and hands it back to the editor", async ({
    page,
  }) => {
    await gotoDrives(page);

    // At rest the allocations block is drawn, and ITS Allocate is the screen's
    // one default-weight action: the drives table's New drive is `outline`
    // beside it.
    await expect(page.getByText(DRIVES.ALLOC_TITLE, { exact: true })).toBeVisible();
    await expect(page.getByText(DRIVES.PRECEDENCE)).toBeVisible();
    // Two halves of ONE fact, and they render together: an allocation binds at
    // the next RUN, a group membership only at the next SIGN-IN.
    await expect(page.getByText(DRIVES.EFFECT_NOTE)).toBeVisible();
    await expect(page.getByText(DRIVES.SIGNIN_NOTE)).toBeVisible();
    await expect(page.getByText(DRIVES.EMPTY_ALLOC_TITLE)).toBeVisible();
    await expect(page.getByText(DRIVES.EMPTY_ALLOC_BODY)).toBeVisible();
    await expect(tealActions(page)).toHaveCount(1);
    await expect(page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true })).toHaveClass(/bg-primary/);

    // Open the editor and the form COLLAPSES to its disabled summary row —
    // disabled, not removed (§7's "a busy control is disabled, not removed") —
    // and the teal moves to Save for exactly that span.
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();
    await expect(page.getByTestId("drives-add-allocation-collapsed")).toBeVisible();
    const allocate = page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true });
    await expect(allocate).toBeDisabled();
    await expect(allocate).not.toHaveClass(/bg-primary/);
    await expect(tealActions(page)).toHaveCount(1);
    await expect(page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true })).toHaveClass(/bg-primary/);

    // …and hands it back on cancel. Nothing was written.
    await page.getByRole("button", { name: PEOPLE.CANCEL, exact: true }).click();
    await expect(page.getByTestId("drives-add-allocation-collapsed")).toHaveCount(0);
    await expect(page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true })).toHaveClass(/bg-primary/);
    await expect(drivesTable(page).getByRole("row")).toHaveCount(2);
  });

  test("the preview is OFFERED with nothing allocated, and answers the honest none", async ({ page }) => {
    await gotoDrives(page);

    await expect(page.getByText(DRIVES.PREVIEW_TITLE, { exact: true })).toBeVisible();
    await expect(page.getByText(DRIVES.PREVIEW_LEAD)).toBeVisible();
    // The People step's own field and hint, verbatim — one accepted shape.
    await expect(page.getByText(PREVIEW.FIELD_CLAIMS, { exact: true })).toBeVisible();
    await expect(page.getByText(PREVIEW.FIELD_CLAIMS_HINT)).toBeVisible();
    // The footer is governance's, reused rather than re-frozen (§7.1).
    await expect(page.getByText(GOV.PREVIEW_NOT_SAVED)).toBeVisible();

    // Parked on EMPTY CLAIMS only — there is nothing to resolve without them.
    const preview = page.getByRole("button", { name: DRIVES.PREVIEW_CTA, exact: true });
    await expect(preview).toBeDisabled();

    // With claims it is LIVE even though nothing is allocated: the server's
    // honest "no drive is allocated to these claims" is the answer an admin
    // checking their work came here for, and withholding it behind a disabled
    // button would have taught them nothing.
    await page.locator("#drive-preview-claims").fill("eng-contractors");
    await expect(preview).toBeEnabled();
    await preview.click();
    await expect(page.getByText(DRIVES.PREVIEW_NONE)).toBeVisible();
    await expect(page.getByTestId("drives-preview-result")).toHaveCount(0);
  });

  test("the editor reopens on the SAVED drive, and a rename persists", async ({ page }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: `${DRIVES.EDIT} ${NAME}`, exact: true }).click();

    const editor = page.getByTestId("drives-drive-editor");
    await expect(editor.getByRole("heading", { name: DRIVES.EDITOR_TITLE_EDIT(NAME) })).toBeVisible();
    // Opened on what was stored, not on a fresh starter.
    await expect(page.locator("#drive-name")).toHaveValue(NAME);
    await expect(page.locator("#drive-size")).toHaveValue("10240");
    await expect(editor.getByRole("switch", { name: DRIVES.FIELD_WRITABLE })).toHaveAttribute("aria-checked", "true");

    await page.locator("#drive-name").fill(RENAMED);
    await page.getByRole("button", { name: DRIVES.SAVE_CTA, exact: true }).click();
    await expect(drivesTable(page).getByRole("cell", { name: RENAMED, exact: true })).toBeVisible();
  });

  test("a share cannot use the derived directory name — the refusal is avoided, not met", async ({ page }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true }).click();
    const editor = page.getByTestId("drives-drive-editor");

    // The derived id is offered for a MANAGED drive…
    await expect(editor.getByRole("button", { name: DRIVES.HOME_HASH })).toBeEnabled();

    // …and a host share, if this deployment sets no roots, is offered with its
    // REASON rather than offered and refused. Whichever half this deployment
    // is in, the option and its explanation travel together.
    const share = editor.getByRole("button", { name: DRIVES.BACKEND_HOST_PATH });
    if (await share.isDisabled()) {
      await expect(editor.getByText(DRIVES.BACKEND_UNAVAILABLE_DOCKER_ROOTS)).toBeVisible();
    } else {
      await share.click();
      // A share's directories are named by the corporation's own directory,
      // so the derived id cannot name one: disabled here, refused on the API.
      await expect(editor.getByRole("button", { name: DRIVES.HOME_HASH })).toBeDisabled();
      await expect(page.locator("#drive-host-root")).toBeVisible();
      await expect(editor.getByText(DRIVES.HOST_ROOT_HINT)).toBeVisible();
    }
  });

  test("allocating it to a person lands the row and the drive's new count", async ({ page }) => {
    await gotoDrives(page);

    // A person's own row, which beats their group's — and the only tier that
    // may name a directory.
    await page.getByRole("button", { name: PERM.SUBJECT_USER, exact: true }).click();
    await expect(page.getByText(PERM.HINT_USER)).toBeVisible();
    await page.getByRole("textbox", { name: PERM.FIELD_WHO, exact: true }).fill(USER);
    await page.locator("#drive-allocation-drive").click();
    await page.getByRole("option", { name: RENAMED, exact: true }).click();
    // Priority is meaningful only inside the group tier, so a person's row
    // parks it rather than accepting a number that would never be read.
    await expect(page.locator("#drive-allocation-priority")).toBeDisabled();
    await expect(page.getByText(DRIVES.HOME_OVERRIDE_HINT)).toBeVisible();

    // At rest, with a drive to bind, Allocate is the surface's one teal.
    await expect(tealActions(page)).toHaveCount(1);
    const allocate = page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true });
    await expect(allocate).toHaveClass(/bg-primary/);
    await allocate.click();

    const row = allocationsTable(page).getByRole("row", { name: new RegExp(USER) });
    await expect(row.getByText(PERM.SUBJECT_USER, { exact: true })).toBeVisible();
    await expect(row.getByRole("cell", { name: RENAMED, exact: true })).toBeVisible();
    await expect(row.getByText(GOV.PRIORITY_NA)).toBeVisible();
    await expect(row.getByText(DRIVES.OVERRIDES_NONE)).toBeVisible();
    await expect(page.getByText(DRIVES.EMPTY_ALLOC_TITLE)).toHaveCount(0);

    // The drives table above re-reads the same snapshot: one subject now.
    await expect(page.getByText(DRIVES.ALLOCATED_COUNT(1), { exact: true })).toBeVisible();
    await expect(page.getByText(DRIVES.ALLOCATED_NONE)).toHaveCount(0);
  });

  test("delete is REFUSED while allocated: pre-filled from the count, confirm never enables", async ({ page }) => {
    await gotoDrives(page);
    await page.getByRole("button", { name: `${DRIVES.DELETE} ${RENAMED}`, exact: true }).click();

    const dialog = page.getByRole("alertdialog");
    await expect(dialog.getByRole("heading", { name: `Delete "${RENAMED}"?` })).toBeVisible();
    await expect(dialog.getByText(DRIVES.DELETE_RESTRICT_TITLE)).toBeVisible();
    await expect(dialog.getByText(DRIVES.DELETE_RESTRICT_BODY(RENAMED, 1))).toBeVisible();
    // The unallocated consequence would be a false claim here.
    await expect(dialog.getByText(DRIVES.DELETE_CONFIRM(RENAMED))).toHaveCount(0);
    // There is nothing to attempt: the list already knows the count (§2.4).
    await expect(dialog.getByRole("button", { name: DRIVES.DELETE, exact: true })).toBeDisabled();

    await dialog.getByRole("button", { name: PEOPLE.CANCEL, exact: true }).click();
    await expect(drivesTable(page).getByRole("cell", { name: RENAMED, exact: true })).toBeVisible();
  });

  test("the preview asks the SERVER, and its answer names the tier and the object to reclaim", async ({ page }) => {
    await gotoDrives(page);

    await page.locator("#drive-preview-claims").fill(USER);
    await page.getByRole("button", { name: DRIVES.PREVIEW_CTA, exact: true }).click();

    // THE same resolveUserDriveFor the enforcement path takes — there is no
    // client-side precedence at all, so the tier in this sentence could only
    // have come from the server.
    await expect(page.getByText(DRIVES.PREVIEW_RESULT(RENAMED, DRIVES.PREVIEW_TIER_USER))).toBeVisible();
    const answer = page.getByTestId("drives-preview-result");
    await expect(answer).toBeVisible();
    // The object name is what an offboarding command needs, and this is the
    // ONLY surface that prints it — no member-facing string ever does.
    await expect(answer.getByText(DRIVES.PREVIEW_OBJECT_LABEL)).toBeVisible();
    await expect(answer.getByText(DRIVES.PREVIEW_OBJECT_HINT)).toBeVisible();
    await expect(answer.getByText(DRIVES.FIELD_HOME, { exact: true })).toBeVisible();
    await expect(answer.getByText(SIZE)).toBeVisible();
    await expect(answer.getByText(DRIVES.ENFORCEMENT_NONE)).toBeVisible();
    // Nothing was saved, and the screen says so.
    await expect(page.getByText(GOV.PREVIEW_NOT_SAVED)).toBeVisible();
  });

  test("claims nothing matches get the empty answer, not a guess", async ({ page }) => {
    await gotoDrives(page);
    await page.locator("#drive-preview-claims").fill("nobody@corp.example\nno-such-group");
    await page.getByRole("button", { name: DRIVES.PREVIEW_CTA, exact: true }).click();

    // An empty object is "no allocation matched" — the absent-key doctrine.
    await expect(page.getByText(DRIVES.PREVIEW_NONE)).toBeVisible();
    await expect(page.getByTestId("drives-preview-result")).toHaveCount(0);
  });

  test("Remove the allocation, and only then does the drive delete", async ({ page }) => {
    await gotoDrives(page);

    await page.getByRole("button", { name: `${PERM.REMOVE} ${USER}`, exact: true }).click();
    const confirm = page.getByRole("alertdialog");
    // Unallocating is reversible and deletes nothing — the directory stays
    // until the admin reclaims it, and the confirm says so.
    await expect(confirm.getByText(/Nothing on the drive is deleted/)).toBeVisible();

    // The real DELETE is held, so the dialog is the thing under test: Escape must not dismiss it mid-request,
    // and the confirm and Cancel are disabled so a second click cannot send a second delete.
    let release!: () => void;
    const held = new Promise<void>((resolve) => { release = resolve; });
    let deletes = 0;
    await page.route("**/api/v1/drives/grants/*", async (route) => {
      if (route.request().method() !== "DELETE") return route.fallback();
      deletes += 1;
      await held;
      await route.continue();
    });
    const remove = confirm.getByRole("button", { name: PERM.REMOVE, exact: true });
    await remove.click();
    await expect(remove).toBeDisabled();
    await expect(confirm.getByRole("button", { name: "Cancel" })).toBeDisabled();
    await page.keyboard.press("Escape");
    await expect(confirm).toBeVisible();
    release();

    await expect(page.getByText(DRIVES.EMPTY_ALLOC_TITLE)).toBeVisible();
    expect(deletes).toBe(1);
    await expect(page.getByText(DRIVES.ALLOCATED_NONE)).toBeVisible();

    // Now the supported way out: the dialog carries the plain consequence and
    // the confirm is live.
    await page.getByRole("button", { name: `${DRIVES.DELETE} ${RENAMED}`, exact: true }).click();
    const del = page.getByRole("alertdialog");
    await expect(del.getByText(DRIVES.DELETE_RESTRICT_TITLE)).toHaveCount(0);
    const confirmDelete = del.getByRole("button", { name: DRIVES.DELETE, exact: true });
    await expect(confirmDelete).toBeEnabled();
    await confirmDelete.click();

    await expect(page.getByText(DRIVES.EMPTY_TITLE)).toBeVisible();
    await expect(drivesTable(page).getByRole("cell", { name: RENAMED, exact: true })).toHaveCount(0);
  });
});

// R4/F092 — the allocations table is ONE PAGE of a HEADCOUNT-sized list.
//
// handleGetUserDrives bounds the grants read at maxListLimit and ships
// `grant_total` beside the page so a client can tell "this is all of them" from
// "this is the first page" (internal/api/user_drives.go:99-104). The console
// typed the key, dropped it in getDrives' projection, and rendered the window as
// the whole set — and the Who search on this screen filters CLIENT-SIDE over
// that window, so past the cap "no matches" can be a lie about a person who
// does hold a drive.
//
// DRIVEN THROUGH THE WIRE, and deliberately: reaching the cap for real needs
// 1,001 allocations, which is a headcount no fixture database here has. What is
// under test is what the console DOES with the server's own disclosure, so each
// test takes the daemon's real GET /drives answer — runner_target,
// host_roots_configured and all — and replaces only the three keys the
// disclosure is made of. No registry state is created, so these tests are
// order-independent and leave nothing behind.
//
// DEFERRED (Docker down for the R4 fix wave — never run, never skipped):
//   DOCKER_HOST=unix:///var/run/docker.sock WARDYN_E2E_ADDR=:8288 \
//   WARDYN_E2E_UI_ADDR=:8289 WARDYN_E2E_PG_CONTAINER=wardyn-profiles-pg \
//   WARDYN_E2E_PG_HOSTPORT=localhost:55434 ./scripts/run-ui-e2e.sh e2e/drives.spec.ts
test.describe("allocations: a bounded page says so", () => {
  // ticket: R4/F092
  const TRUNCATED = /Showing the first 1000 \(truncated\)/;

  const DRIVE = {
    id: "f092-drive",
    name: "F092 homes",
    backend: "docker_volume",
    home_template: "sub",
    reclaim: "retain",
    grant_count: 1,
    created_at: "2026-09-01T00:00:00Z",
    updated_at: "2026-09-01T00:00:00Z",
  };
  const GRANT = {
    id: "f092-grant",
    subject_type: "user",
    subject: "alice@corp.example",
    drive_id: DRIVE.id,
    priority: 0,
    enabled: true,
    created_at: "2026-09-01T00:00:00Z",
  };

  /** Serve the daemon's own GET /drives with exactly the page + total this test
   *  is about. `total === null` is a pre-0.7 daemon: the key is absent. */
  async function servePage(page: Page, total: number | null): Promise<void> {
    await page.route("**/api/v1/drives", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      const res = await route.fetch();
      const body = (await res.json()) as Record<string, unknown>;
      body.drives = [DRIVE];
      body.grants = [GRANT];
      if (total === null) delete body.grant_total;
      else body.grant_total = total;
      await route.fulfill({ response: res, body: JSON.stringify(body) });
    });
  }

  test("more allocations exist than this page carries: the table says it is a window", async ({
    page,
  }) => {
    await servePage(page, 4000);
    await gotoDrives(page);
    await expect(page.getByText(DRIVES.ALLOC_TITLE)).toBeVisible();
    await expect(page.getByText(TRUNCATED)).toBeVisible();
  });

  test("a total that IS the page is not a truncation claim", async ({ page }) => {
    // grant_total === grants.length: one page, all of them. A note here would be
    // the same defect pointing the other way.
    await servePage(page, 1);
    await gotoDrives(page);
    await expect(page.getByText(DRIVES.ALLOC_TITLE)).toBeVisible();
    await expect(page.getByText(TRUNCATED)).toHaveCount(0);
  });

  test("a pre-0.7 daemon that never sends grant_total claims nothing", async ({ page }) => {
    // Absent is UNKNOWN — the console must not invent a disclosure the server
    // never made, nor withhold the table over a key it did not get.
    await servePage(page, null);
    await gotoDrives(page);
    await expect(page.getByText(DRIVES.ALLOC_TITLE)).toBeVisible();
    await expect(page.getByText(TRUNCATED)).toHaveCount(0);
  });
});

// An allocation the page does not show is still the subject's. Allocate never consults the loaded page, so a pause is
// sent as `additional` (the server changes that one row and removes nothing), and leaving the subject one drive is its
// own action that asks before it writes. GET /drives serves an empty page of a two-row total; POST /drives/grants is answered here, so nothing is written.
test.describe("allocations: saving one never removes the subject's others", () => {
  const STAMP = new Date().toISOString();
  const DRIVE = {
    id: "held-drive",
    name: "Held homes",
    backend: "docker_volume",
    home_template: "sub",
    reclaim: "retain",
    grant_count: 2,
    created_at: STAMP,
    updated_at: STAMP,
  };

  test("a pause of a pair the page does not show is additional, and the replacement asks first", async ({ page }) => {
    await page.route("**/api/v1/drives", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      const res = await route.fetch();
      const body = (await res.json()) as Record<string, unknown>;
      body.drives = [DRIVE];
      body.grants = [];
      body.grant_total = 2;
      await route.fulfill({ response: res, body: JSON.stringify(body) });
    });
    const posts: Record<string, unknown>[] = [];
    await page.route("**/api/v1/drives/grants", async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      const sent = route.request().postDataJSON() as Record<string, unknown>;
      posts.push(sent);
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ ...sent, id: "held-grant", created_at: STAMP }),
      });
    });
    await gotoDrives(page);
    await page.getByRole("button", { name: PERM.SUBJECT_USER, exact: true }).click();
    await page.getByRole("textbox", { name: PERM.FIELD_WHO, exact: true }).fill("alice@corp.example");
    await page.locator("#drive-allocation-drive").click();
    await page.getByRole("option", { name: DRIVE.name, exact: true }).click();
    await page.getByRole("switch", { name: DRIVES.FIELD_ENABLED, exact: true }).click();

    // The replacement is offered and asks first: Cancel writes nothing.
    await page.getByRole("button", { name: DRIVES.REPLACE_CTA, exact: true }).click();
    const confirm = page.getByRole("alertdialog");
    await expect(confirm.getByText(/including any this page doesn't show/)).toBeVisible();
    await confirm.getByRole("button", { name: PEOPLE.CANCEL, exact: true }).click();
    await expect(confirm).toHaveCount(0);
    expect(posts).toHaveLength(0);

    await page.getByRole("button", { name: DRIVES.ADD_CTA, exact: true }).click();
    await expect.poll(() => posts.length).toBe(1);
    expect(posts[0]).toMatchObject({
      subject_type: "user",
      subject: "alice@corp.example",
      drive_id: DRIVE.id,
      enabled: false,
      additional: true,
    });
    await expect(page.getByText(DRIVES.ALLOC_REPLACED)).toHaveCount(0);
  });
});

// ---------------------------------------------------------------------------
// D9 / R4-F106-followup — the six §7.7 write refusals (user-drives-copy.ts's
// own header: "the six REFUSED_NO_GRANT..REFUSED_BACKEND keys are 422s").
//
// FINDING (harness ceiling, not a product defect — verified live, not
// assumed): only REFUSED_NO_GRANT is reachable through a genuine launch in
// THIS e2e harness, and it is reachable for a reason that also BOUNDS every
// other one. capabilitySubjects (internal/api/capabilities.go) — the one
// chokepoint resolveUserDrive calls before it ever looks at a grant row —
// derives `users` from the OIDC human context alone (oidcHumanFromContext /
// oidcEmailFromContext). This harness authenticates with a bare admin bearer
// token and stands up no IdP at all (this file's own header note: "there is
// no IdP in this harness"), so for every request `users` is EMPTY and
// resolveUserDrive returns nil before it ever queries user_drive_grants —
// REGARDLESS of what is allocated to the literal string "admin-token".
// REFUSED_PAUSED / REFUSED_WRITABLE / REFUSED_HOME_INVALID / REFUSED_BACKEND
// / REFUSED_HOME_MISSING all require the resolver to first MATCH a row, so
// none of them can be produced by any wire request this harness can send —
// verified by writing a real drive + a real PAUSED grant for that exact
// subject and confirming the launch still answers REFUSED_NO_GRANT (below),
// not REFUSED_PAUSED. Real coverage for all five already exists at the Go
// level (internal/api/user_drives_resolve_test.go,
// internal/api/user_drives_run_test.go, both grep-confirmed), which is where
// it has to live until this harness can mint a real OIDC session (a bigger
// e2e-infra change, out of this lane's scope).
test.describe("drives — the launch-refusal resolver needs a real OIDC subject this harness has none of", () => {
  // ticket: D9 R4-F106 (follow-up)
  test("a real PAUSED allocation for 'admin-token' still answers REFUSED_NO_GRANT — pinning the ceiling above, not a gap", async ({
    page,
  }) => {
    const driveRes = await page.request.post("/api/v1/drives", {
      headers: auth,
      data: { name: `refusal-ceiling-${randomUUID().slice(0, 8)}`, backend: "docker_volume", home_template: "hash", reclaim: "retain" },
    });
    expect(driveRes.status(), await driveRes.text()).toBe(201);
    const driveId = (await driveRes.json()).id as string;
    const grantRes = await page.request.post("/api/v1/drives/grants", {
      headers: auth,
      data: { subject_type: "user", subject: "admin-token", drive_id: driveId, enabled: false },
    });
    expect([200, 201]).toContain(grantRes.status());

    try {
      const res = await page.request.post("/api/v1/runs", {
        headers: auth,
        data: {
          agent: "claude-code",
          repo: "acme/widgets",
          title: "refusal ceiling check",
          task: "e2e refusal ceiling",
          drive: { enabled: true },
        },
      });
      expect(res.status()).toBe(422);
      const { error } = await res.json();
      // NOT REFUSED_PAUSED, even though the row is genuinely paused — the
      // resolver never reached it.
      expect(error).toBe(DRIVE_MEMBER.REFUSED_NO_GRANT);
    } finally {
      const snap = await (await page.request.get("/api/v1/drives", { headers: auth })).json();
      const grant = (snap.grants ?? []).find(
        (g: { subject: string; drive_id: string; id: string }) => g.subject === "admin-token" && g.drive_id === driveId,
      );
      if (grant) await page.request.delete(`/api/v1/drives/grants/${grant.id}`, { headers: auth });
      await page.request.delete(`/api/v1/drives/${driveId}`, { headers: auth });
    }
  });
});

// ---------------------------------------------------------------------------
// §6.4 — the deployment drive ceiling (Storage tab's FIELD_MAX_DRIVE) refuses
// an over-limit write with the driveCeilingMsg 422 — the providers-side twin
// of the door test above (a governance LIMIT vs. a deployment CEILING).
// ---------------------------------------------------------------------------
test.describe("drives — the deployment drive ceiling refuses an over-limit write (§6.4)", () => {
  async function getProviders(page: Page): Promise<{ providers: Record<string, unknown>; etag: string | null }> {
    const res = await page.request.get("/api/v1/workspace-providers", { headers: auth });
    return { providers: await res.json(), etag: res.headers()["etag"] ?? null };
  }
  async function putProviders(
    page: Page,
    next: Record<string, unknown>,
    etag: string | null,
  ): Promise<string | null> {
    const headers: Record<string, string> = { ...auth };
    if (etag) headers["If-Match"] = etag;
    const res = await page.request.put("/api/v1/workspace-providers", { headers, data: next });
    expect(res.status(), await res.text()).toBe(200);
    return res.headers()["etag"] ?? null;
  }

  test("size_mib over storage.user_drive.max_size_mib is a 422 naming both numbers", async ({ page }) => {
    const before = await getProviders(page);
    const storage = (before.providers.storage as Record<string, unknown>) ?? {};
    const afterEtag = await putProviders(
      page,
      { ...before.providers, storage: { ...storage, user_drive: { ...(storage.user_drive as object), max_size_mib: 1024 } } },
      before.etag,
    );
    try {
      const res = await page.request.post("/api/v1/drives", {
        headers: auth,
        data: { name: `over-ceiling-${randomUUID().slice(0, 8)}`, backend: "docker_volume", size_mib: 4096, reclaim: "retain" },
      });
      expect(res.status()).toBe(422);
      const { error } = await res.json();
      expect(error).toBe("size_mib 4096 exceeds this deployment's drive ceiling (1024 MiB)");
    } finally {
      // Restore exactly what was there before — never leave the ceiling set
      // for the rest of the file's own drive-creation tests.
      await putProviders(page, before.providers, afterEtag);
    }
  });
});

// ---------------------------------------------------------------------------
// The org switch (GET /drives's `disabled`, S2/0.7.2) — set from the
// providers Storage tab's own FIELD_DRIVES_ENABLED switch, read here on
// /drives: one notice above a table that still renders in full (RTL already
// pins the render in drives-screen.test.tsx; this proves the real wire flag
// a real providers write produces).
// ---------------------------------------------------------------------------
test.describe("drives — the org-switch banner (storage.user_drive.disabled)", () => {
  async function getProviders(page: Page): Promise<{ providers: Record<string, unknown>; etag: string | null }> {
    const res = await page.request.get("/api/v1/workspace-providers", { headers: auth });
    return { providers: await res.json(), etag: res.headers()["etag"] ?? null };
  }
  async function putProviders(
    page: Page,
    next: Record<string, unknown>,
    etag: string | null,
  ): Promise<string | null> {
    const headers: Record<string, string> = { ...auth };
    if (etag) headers["If-Match"] = etag;
    const res = await page.request.put("/api/v1/workspace-providers", { headers, data: next });
    expect(res.status(), await res.text()).toBe(200);
    return res.headers()["etag"] ?? null;
  }

  test("disabling drives deployment-wide renders DRIVES_OFF_BANNER over an otherwise-unchanged screen", async ({
    page,
  }) => {
    const before = await getProviders(page);
    const storage = (before.providers.storage as Record<string, unknown>) ?? {};
    const afterEtag = await putProviders(
      page,
      { ...before.providers, storage: { ...storage, user_drive: { ...(storage.user_drive as object), disabled: true } } },
      before.etag,
    );
    try {
      const snap = await (await page.request.get("/api/v1/drives", { headers: auth })).json();
      expect(snap.disabled).toBe(true);

      await gotoDrives(page);
      await expect(page.getByText(DRIVES.DRIVES_OFF_BANNER)).toBeVisible();
      // Nothing else moved: the New drive CTA is still there and still the
      // screen's one teal — "off" withholds nothing, S2/§6.1's own rule.
      await expect(page.getByRole("button", { name: DRIVES.NEW_CTA, exact: true })).toBeVisible();
    } finally {
      await putProviders(page, before.providers, afterEtag);
    }
  });
});

// ---------------------------------------------------------------------------
// R4-F129 — "Attach from your terminal" (run-detail-ssh.tsx)'s owner-only
// gate had no test: the vitest canvas suite mounts run-detail against fake
// grants/egress/audit but never a non-owner/non-admin identity, and this
// spec's own file header notes there is no OIDC in this harness to produce a
// genuine third-party session — so the negative is proved the same way the
// member fixtures elsewhere in this file are, splicing /me's principal past
// the operator flag alone (mockMemberRole leaves `principal` — the real
// "admin-token" — untouched, which would still match every seeded run's
// created_by and pass the gate vacuously; the point of this test is a caller
// who is BOTH not an operator AND not the run's creator).
// ---------------------------------------------------------------------------
test.describe("run-detail — the SSH/CLI/UI-apps card is owner-or-admin, and nothing else", () => {
  // ticket: R4-F129
  async function mockOtherPrincipal(page: Page, principal: string): Promise<void> {
    await page.route("**/api/v1/me", async (route) => {
      const response = await route.fetch();
      const json = await response.json();
      json.role = "user";
      json.operator = false;
      json.security_operator = false;
      json.principal = principal;
      await route.fulfill({ response, json });
    });
  }

  test("a caller who neither owns the run nor is an operator sees no attach card at all", async ({ page }) => {
    const auth2 = { Authorization: `Bearer ${ADMIN_TOKEN}` };
    const runs = await (await page.request.get("/api/v1/runs?limit=1000", { headers: auth2 })).json();
    // A RUNNING seeded run — the gate's second half (`running`) must not be
    // what hides the card here.
    const target = runs.find((r: { task: string; state: string }) => r.task === "e2e fixture 2" && r.state === "RUNNING");
    expect(target, "seeded RUNNING fixture 2 not found").toBeTruthy();

    await mockOtherPrincipal(page, `not-${target.created_by}@corp.example`);
    await gotoConsole(page);
    await navToRoute(page, `/runs/${target.id}`);
    await expect(page.getByRole("heading", { name: "e2e fixture 2", level: 1 })).toBeVisible();

    await expect(page.getByText("Attach from your terminal")).toHaveCount(0);
  });

  test("the run's own creator sees the card even without operator rights", async ({ page }) => {
    const auth2 = { Authorization: `Bearer ${ADMIN_TOKEN}` };
    const runs = await (await page.request.get("/api/v1/runs?limit=1000", { headers: auth2 })).json();
    const target = runs.find((r: { task: string; state: string }) => r.task === "e2e fixture 2" && r.state === "RUNNING");
    expect(target, "seeded RUNNING fixture 2 not found").toBeTruthy();

    // Same non-operator role, but the principal now MATCHES created_by — the
    // owner half of the gate alone must be enough.
    await mockOtherPrincipal(page, target.created_by);
    await gotoConsole(page);
    await navToRoute(page, `/runs/${target.id}`);
    await expect(page.getByRole("heading", { name: "e2e fixture 2", level: 1 })).toBeVisible();

    await expect(page.getByText("Attach from your terminal")).toBeVisible();
  });

  test("an admin sees the card on a run they did not create", async ({ page }) => {
    const auth2 = { Authorization: `Bearer ${ADMIN_TOKEN}` };
    const runs = await (await page.request.get("/api/v1/runs?limit=1000", { headers: auth2 })).json();
    const target = runs.find((r: { task: string; state: string }) => r.task === "e2e fixture 2" && r.state === "RUNNING");
    expect(target, "seeded RUNNING fixture 2 not found").toBeTruthy();

    // operator:true (the unspliced default) with a mismatched principal — an
    // admin who is not the owner. One route, not layered over
    // mockOtherPrincipal: Playwright checks the LAST-registered route first,
    // so a second registration would simply replace the first rather than
    // compose with it.
    await page.route("**/api/v1/me", async (route) => {
      const response = await route.fetch();
      const json = await response.json();
      json.principal = `not-${target.created_by}@corp.example`;
      await route.fulfill({ response, json });
    });
    await gotoConsole(page);
    await navToRoute(page, `/runs/${target.id}`);
    await expect(page.getByRole("heading", { name: "e2e fixture 2", level: 1 })).toBeVisible();

    await expect(page.getByText("Attach from your terminal")).toBeVisible();
  });
});

// ---------------------------------------------------------------------------
// The whole flow against the real server: a person with a REAL allocation (a
// person token, which the resolver can match, unlike the admin bearer above)
// launches an Environment run with their drive and a workspace's folder
// attached. Only the hermetic backend's missing runner is taken out of the
// check; the catalogue, the workspace list, the check and the create are the
// server's own. Last in the file: the backend is reseeded per spec, so the
// drive, its grant and the workspace are left for that reset.
// ---------------------------------------------------------------------------

test.describe("drives — a whole launch with a real drive and a folder", () => {
  test("an Environment run starts in the person's own drive, takes a folder too, and the server creates it", async ({ page }) => {
    await skipUnlessMountable(page);
    const suffix = randomUUID().slice(0, 8);
    const driveName = `e2e-flow-drive-${suffix}`;
    const folder = `e2e-flow-folder-${suffix}`;
    const drive = await page.request.post("/api/v1/drives", {
      headers: auth,
      data: { name: driveName, backend: "docker_volume", home_template: "hash", reclaim: "retain" },
    });
    expect(drive.status(), await drive.text()).toBe(201);
    const driveId = (await drive.json()).id as string;
    const grant = await page.request.post("/api/v1/drives/grants", {
      headers: auth,
      data: { subject_type: "user", subject: MEMBER_PRINCIPAL, drive_id: driveId, enabled: true },
    });
    expect([200, 201]).toContain(grant.status());
    const workspace = await page.request.post("/api/v1/workspaces", {
      headers: auth,
      data: { name: folder, sources: [{ type: "local_dir", path: `/tmp/${folder}` }] },
    });
    expect(workspace.status(), await workspace.text()).toBe(201);
    const workspaceId = (await workspace.json()).id as string;

    await ignoreMissingRunner(page);
    const seen = await watchLaunch(page);
    await asRealMember(page);
    await gotoConsole(page);
    await navToRoute(page, "/runs/new");
    await expect(newRunHeading(page, NR_START.TITLE)).toBeVisible();
    await walkGuidedToFiles(page, { shape: "environment" });

    // An Environment opens with the person's own drive attached and starting there (A18).
    await expect(page.getByTestId("nr-attach-card").filter({ hasText: driveName })).toContainText(NR_FILES.STARTS_HERE);
    await page.getByRole("button", { name: NR_FILES.ADD_ARIA }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: new RegExp(`^${NR_FILES.FOLDER_TITLE}`) }).click();
    await dialog.getByRole("radio", { name: new RegExp(`^${folder}`) }).check();
    await dialog.getByRole("button", { name: NR_SHARED.CONTINUE, exact: true }).click();
    await dialog.getByRole("button", { name: NR_FILES.ADD_CONFIRM, exact: true }).click();
    await expect(dialog).toBeHidden();
    await fillMainDriveSize(page);

    await continueNewRun(page, NR_TOOLS.TITLE);
    await continueNewRun(page, NR_REVIEW.TITLE);
    const created = page.waitForResponse((r) => new URL(r.url()).pathname === "/api/v1/runs" && r.request().method() === "POST");
    await submitLaunch(page, "e2e drive and folder");
    const response = await created;
    expect(response.status(), await response.text()).toBe(201);
    const run = (await response.json()) as { id: string; workspace_ids?: string[] };
    expect(run.workspace_ids).toEqual([workspaceId]);
    await expect(page).toHaveURL(new RegExp(`launched=${run.id}`));

    // The drive by its catalogue id, the folder as its workspace with no repository, the start in the drive.
    expect(seen.body?.drives).toEqual([{ drive_id: driveId }]);
    expect(seen.body).toMatchObject({
      start_folder: { kind: "attachment", drive_id: driveId },
      workspaces: [{ workspace_id: workspaceId, repos: [] }],
    });
  });
});
