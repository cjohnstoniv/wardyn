/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { Page, WebSocketRoute } from "@playwright/test";
import { test, expect, gotoConsole, mockMemberRole, navToRoute } from "./fixtures";
import { attachModeFrame, stubAttachSocket, stubAttachTicket } from "./attach-stub";
import { AWS_SIGNIN, SIGNIN_PROGRESS } from "../src/app/components/screens/settings/login-pane-copy";
import { MODEL_ACCESS_BANNER } from "../src/app/components/wardyn/model-access-copy";
import { BANNER } from "../src/app/components/wardyn/copy/door";
import { AGENTS } from "../src/app/lib/workspace-providers-copy";
import { RUN_SIGN_IN } from "../src/app/components/wardyn/copy/run-sign-in";

// The AWS sign-in door (#628, the approved sign-in progress packet), every
// drawn state, opened from the model-access strip the way a person in the User
// view opens it.
//
// HERMETIC, and why: this daemon runs `-runner none` (scripts/e2e-backend.sh),
// so no login run ever starts. The launch POST, the login run's reads, its
// kill, the attach ticket and the attach socket are all stubbed — the same
// technique attach-stub.ts documents for the cockpit — and the run the stub
// serves is MUTABLE, so one case can walk the door through the substrate's own
// answers (no reason, Pulling, RUNNING) the way a cold start does. What is real
// is the pane's own machine and the browser's own popup handling.

const DEVICE_URL = "https://device.sso.us-east-1.amazonaws.com/?user_code=KHDW-PQRS";
const PULL_FAILED = "agent: ErrImagePull: rpc error: code = NotFound desc = failed to pull and unpack image";

type LoginRun = Record<string, unknown>;

const BEDROCK = {
  id: "bedrock-prod",
  name: "Bedrock (prod)",
  kind: "bedrock_sso",
  harnesses: ["claude-code"],
  default_for: ["claude-code"],
  host: "bedrock-runtime.us-east-1.amazonaws.com",
};

interface Door {
  /** What the next GET of the login run answers. */
  setRun(run: LoginRun): void;
  /** Add run.interactive.start (success) to the login run's audit rows. */
  interactiveStarted(): void;
  /** What the next GET of the login run's sign-in read answers (the run page's own read). */
  setSignIn(answer: Record<string, unknown>): void;
  /** The attach socket, once the pane has opened it. */
  socket(): Promise<WebSocketRoute>;
  /** Flip /setup/status to show this run's capture stored. */
  markCaptured(): void;
  kills: string[];
  launches: () => number;
  /** Every tab the page opened, so a case can say none did. */
  tabs: Page[];
}

async function openAwsDoor(page: Page): Promise<Door> {
  await mockMemberRole(page);
  let captured = false;
  let base: Record<string, unknown> | null = null;
  // Cached once and composed per read: the shell polls this endpoint, and a
  // real round trip per match races Playwright disposing an in-flight response
  // (model-access-banner.spec.ts's own reason).
  await page.route("**/api/v1/setup/status*", async (route) => {
    if (!base) base = (await (await route.fetch()).json()) as Record<string, unknown>;
    const access = captured
      ? { provider: BEDROCK.id, state: "live", source_run_id: runIds[runIds.length - 1] }
      : { provider: BEDROCK.id, state: "not_configured", action: AGENTS.SIGN_IN_AWS };
    await route.fulfill({ json: { ...base, model_providers: [BEDROCK], provider_access: [access] } });
  });

  const runIds: string[] = [];
  await page.route(`**/api/v1/model-providers/${BEDROCK.id}/sign-in`, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    const id = `3f1b7c26-0000-4000-8000-${String(runIds.length + 1).padStart(12, "0")}`;
    runIds.push(id);
    await stubAttachTicket(page, id);
    await route.fulfill({ json: { run_id: id, state: "PENDING" } });
  });
  let run: LoginRun = { state: "PENDING" };
  await page.route(/\/api\/v1\/runs\/3f1b7c26-0000-4000-8000-\d{12}$/, async (route) => {
    const id = new URL(route.request().url()).pathname.split("/").pop();
    await route.fulfill({ json: { id, task: "harness login", interactive: true, ...run } });
  });
  // The login run's audit rows: run.interactive.start lands when the sandbox is up.
  let audited: Record<string, unknown>[] = [];
  await page.route(/\/api\/v1\/audit\?.*run_id=3f1b7c26/, async (route) => {
    await route.fulfill({ json: audited });
  });
  let signIn: Record<string, unknown> = { state: "not_waiting" };
  await page.route(/\/api\/v1\/runs\/3f1b7c26-0000-4000-8000-\d{12}\/sign-in$/, async (route) => {
    await route.fulfill({ json: signIn });
  });
  const kills: string[] = [];
  await page.route(/\/api\/v1\/runs\/3f1b7c26-0000-4000-8000-\d{12}\/kill$/, async (route) => {
    kills.push(new URL(route.request().url()).pathname.split("/").at(-2) ?? "");
    await route.fulfill({ status: 202, json: {} });
  });
  let resolveSocket: (ws: WebSocketRoute) => void = () => {};
  const socketP = new Promise<WebSocketRoute>((r) => (resolveSocket = r));
  await stubAttachSocket(page, (_n, ws) => {
    ws.send(attachModeFrame(false));
    resolveSocket(ws);
  });

  const tabs: Page[] = [];
  page.context().on("page", (p) => tabs.push(p));

  await gotoConsole(page);
  await navToRoute(page, "/runs");
  await page.getByRole("button", { name: AGENTS.SIGN_IN_AWS }).click();
  await expect(page.getByRole("heading", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).toBeVisible();

  return {
    setRun: (r) => (run = r),
    setSignIn: (a) => (signIn = a),
    interactiveStarted: () => (audited = [{ id: "a1", time: new Date().toISOString(), actor_type: "system", actor: "wardynd", action: "run.interactive.start", outcome: "success" }]),
    socket: () => socketP,
    markCaptured: () => (captured = true),
    kills,
    launches: () => runIds.length,
    tabs,
  };
}

/** The step row holding `label`, for its data-state. */
function step(page: Page, label: string) {
  return page.getByTestId("signin-progress").getByRole("listitem").filter({ hasText: label });
}

/** Up to the ready state: the sandbox is RUNNING and has printed its link. */
async function reachReady(page: Page, door: Door): Promise<void> {
  door.setRun({ state: "RUNNING" });
  const ws = await door.socket();
  ws.send(Buffer.from(`Open the following URL in a browser:\r\n${DEVICE_URL}\r\n`));
  await expect(page.getByTestId("signin-ready")).toBeVisible();
}

test.describe("the AWS sign-in door (#628)", () => {
  test("states 1, 2b, 3 and 4: the door walks the cold start, and Start opens no tab", async ({ page }) => {
    const door = await openAwsDoor(page);

    // 1 · Starting the sandbox — no hint, only the step.
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "active");
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD)).toHaveAttribute("data-state", "pending");
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "pending");

    // 2b · Downloading, progress unknown: no runner reports pull progress, so
    // the plain sentence stands in for a number the door does not have.
    door.setRun({ state: "STARTING", status_detail: "image: Pulling: wardyn/agent-aws-sso:local", status_reason: "Pulling" });
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD_ACTIVE)).toHaveAttribute("data-state", "active");
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "done");
    await expect(page.getByText(SIGNIN_PROGRESS.DOWNLOAD_HINT)).toBeVisible();

    // 3 · Waiting for AWS.
    door.setRun({ state: "RUNNING" });
    await door.socket();
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "active");
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD)).toHaveAttribute("data-state", "done");
    await expect(page.getByText(SIGNIN_PROGRESS.WAIT_HINT("AWS"))).toBeVisible();

    // 4 · Ready: the button, the code beside it, and the copy-link fallback.
    (await door.socket()).send(Buffer.from(`${DEVICE_URL}\r\n`));
    const ready = page.getByTestId("signin-ready");
    await expect(ready.getByRole("button", { name: SIGNIN_PROGRESS.OPEN("AWS") })).toBeVisible();
    await expect(page.getByTestId("signin-device-code")).toHaveText("KHDW-PQRS");
    await expect(ready).toContainText(`${SIGNIN_PROGRESS.COPY_LEAD} ${SIGNIN_PROGRESS.COPY_LINK}`);
    await expect(ready).toContainText(DEVICE_URL);
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "done");

    // No about:blank tab, at any point of the wait.
    expect(door.tabs).toHaveLength(0);
  });

  test("#3180: run.interactive.start moves the step list past step 1 while the run still reads as starting", async ({ page }) => {
    const door = await openAwsDoor(page);
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "active");
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "pending");

    // The run's own read is stale (still PENDING); only its audit row says the sandbox is up.
    door.interactiveStarted();
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "done");
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD)).toHaveAttribute("data-state", "done");
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "active");
    await expect(page.getByText(SIGNIN_PROGRESS.WAIT_HINT("AWS"))).toBeVisible();
  });

  test("#3235: a device code moves the step list to Waiting for AWS while the audit read has no row and the run reads as starting", async ({ page }) => {
    const door = await openAwsDoor(page);
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "active");

    // The run's own read stays stale (PENDING) and the audit read has no run.interactive.start row;
    // only the sign-in read says the sandbox is up, with a device code.
    door.setSignIn({ state: "waiting", user_code: "KHDW-PQRS", verification_url: DEVICE_URL });
    const strip = page.getByTestId("harness-login-pane").getByTestId("run-sign-in-strip");
    await expect(strip.getByTestId("signin-device-code")).toHaveText("KHDW-PQRS", { timeout: 15_000 });
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "done");
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD)).toHaveAttribute("data-state", "done");
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "active");

    // The step never goes back: the sign-in read stops waiting, the list stays where it got to.
    door.setSignIn({ state: "not_waiting" });
    await expect(page.getByText(RUN_SIGN_IN.NO_LONGER)).toBeVisible({ timeout: 15_000 });
    await expect(step(page, SIGNIN_PROGRESS.STEP_WAIT("AWS"))).toHaveAttribute("data-state", "active");
  });

  test("#3181: the device code and its verification URL show in the dialog before the terminal attaches", async ({ page }) => {
    const door = await openAwsDoor(page);
    // The run is still not RUNNING as far as the pane has read, but the sign-in read already has a code.
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "active");
    await expect(page.getByTestId("run-sign-in-strip")).toHaveCount(0);

    door.setSignIn({ state: "waiting", user_code: "KHDW-PQRS", verification_url: DEVICE_URL });
    const strip = page.getByTestId("harness-login-pane").getByTestId("run-sign-in-strip");
    await expect(strip).toBeVisible({ timeout: 15_000 });
    await expect(strip.getByTestId("signin-device-code")).toHaveText("KHDW-PQRS");
    await expect(strip.getByRole("link", { name: RUN_SIGN_IN.OPEN })).toHaveAttribute("href", DEVICE_URL);
    await expect(strip).toContainText("device.sso.us-east-1.amazonaws.com");
    expect(door.tabs).toHaveLength(0);

    // Once the terminal attaches, the door's own ready state takes over: one code, not two.
    door.setRun({ state: "RUNNING" });
    (await door.socket()).send(Buffer.from(`${DEVICE_URL}\r\n`));
    await expect(page.getByTestId("signin-ready")).toBeVisible();
    await expect(page.getByTestId("run-sign-in-strip")).toHaveCount(0);
  });

  test("state 5: Open opens one tab at AWS's page with no opener, then Reopen opens it again", async ({ page, context }) => {
    await context.route("https://device.sso.us-east-1.amazonaws.com/**", (route) =>
      route.fulfill({ contentType: "text/html", body: "<title>AWS device sign-in</title>" }),
    );
    const door = await openAwsDoor(page);
    await reachReady(page, door);
    expect(door.tabs).toHaveLength(0);

    const popup = page.waitForEvent("popup");
    await page.getByRole("button", { name: SIGNIN_PROGRESS.OPEN("AWS") }).click();
    const tab = await popup;
    await expect(tab).toHaveURL(DEVICE_URL);
    // Finding 7a: the provider's page holds no reference back into the console.
    expect(await tab.evaluate(() => window.opener)).toBeNull();

    const opened = page.getByTestId("signin-tab-open");
    await expect(opened).toContainText(SIGNIN_PROGRESS.TAB_OPEN("AWS"));
    await expect(page.getByTestId("signin-device-code")).toHaveText("KHDW-PQRS");
    await expect(page.getByTestId("signin-progress")).toHaveCount(0);

    const again = page.waitForEvent("popup");
    await opened.getByRole("button", { name: SIGNIN_PROGRESS.REOPEN }).click();
    await expect(await again).toHaveURL(DEVICE_URL);
    expect(door.tabs).toHaveLength(2);
  });

  test("a browser that blocks the popup keeps the ready state and its copy-link fallback", async ({ page }) => {
    await page.addInitScript(() => {
      window.open = () => null;
    });
    const door = await openAwsDoor(page);
    await reachReady(page, door);
    await page.getByRole("button", { name: SIGNIN_PROGRESS.OPEN("AWS") }).click();
    await expect(page.getByTestId("signin-tab-open")).toHaveCount(0);
    await expect(page.getByTestId("signin-ready").getByRole("button", { name: SIGNIN_PROGRESS.COPY_LINK })).toBeVisible();
  });

  test("state 6: a stored sign-in closes the door with the existing toast", async ({ page }) => {
    const door = await openAwsDoor(page);
    await reachReady(page, door);
    door.markCaptured();
    (await door.socket()).send(Buffer.from("wardyn: aws sso credential captured\r\n"));
    await expect(page.getByText(MODEL_ACCESS_BANNER.SIGNED_IN_TOAST)).toBeVisible();
    await expect(page.getByRole("heading", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).toHaveCount(0);
    expect(door.tabs).toHaveLength(0);
  });

  test("state 7: a failed image pull shows the server's reason verbatim, and Retry starts a fresh sandbox", async ({ page }) => {
    const door = await openAwsDoor(page);
    door.setRun({ state: "STARTING", status_detail: PULL_FAILED, status_reason: "ErrImagePull" });

    await expect(page.getByTestId("harness-login-pane").getByRole("alert")).toHaveText(PULL_FAILED);
    await expect(step(page, SIGNIN_PROGRESS.STEP_DOWNLOAD_FAILED)).toHaveAttribute("data-state", "failed");
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "done");
    await expect(page.getByTestId("signin-progress").getByRole("listitem")).toHaveCount(2);

    door.setRun({ state: "PENDING" });
    await page.getByRole("button", { name: SIGNIN_PROGRESS.RETRY }).click();
    await expect.poll(() => door.launches()).toBe(2);
    // The stuck sandbox is still STARTING; Retry stops it rather than leaving it behind.
    expect(door.kills).toContain("3f1b7c26-0000-4000-8000-000000000001");
    await expect(page.getByTestId("harness-login-pane").getByRole("alert")).toHaveCount(0);
    await expect(step(page, SIGNIN_PROGRESS.STEP_START)).toHaveAttribute("data-state", "active");
  });

  test("state 8: Cancel stops the sandbox and the strip goes back to what it showed", async ({ page }) => {
    const door = await openAwsDoor(page);
    await expect(page.getByTestId("signin-progress")).toBeVisible();
    await page.getByTestId("login-sandbox-starting").getByRole("button", { name: SIGNIN_PROGRESS.CANCEL }).click();

    await expect(page.getByRole("heading", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).toHaveCount(0);
    await expect.poll(() => door.kills.length).toBeGreaterThanOrEqual(1);
    await expect(page.getByText(BANNER.B1("Claude Code", BEDROCK.name))).toBeVisible();
    await expect(page.getByRole("button", { name: AGENTS.SIGN_IN_AWS })).toBeVisible();
    await expect(page.getByRole("button", { name: MODEL_ACCESS_BANNER.NOT_NOW })).toBeVisible();
    expect(door.tabs).toHaveLength(0);
  });
});

// The same door when the daemon runs the AWS sign-in itself (WARDYN_AWS_SIGNIN=server, the default since 0.12.0):
// the POST answers the link and code as JSON, so no run is created and no terminal is mounted. Hermetic, as above:
// the POST, the poll and the choice are stubbed, and every call is counted.
const SERVER_START = {
  flow: "server",
  sign_in_id: "si-1",
  state: "waiting",
  verification_url: "https://d-9067a1b2c3.awsapps.com/start/#/device?user_code=WDJB-MJHT",
  user_code: "WDJB-MJHT",
  expires_at: new Date(Date.now() + 10 * 60_000).toISOString(),
  interval_seconds: 1,
};

async function openServerDoor(page: Page, post: Record<string, unknown> | { status: number; json: unknown }) {
  await mockMemberRole(page);
  let base: Record<string, unknown> | null = null;
  await page.route("**/api/v1/setup/status*", async (route) => {
    if (!base) base = (await (await route.fetch()).json()) as Record<string, unknown>;
    const access = { provider: BEDROCK.id, state: "not_configured", action: AGENTS.SIGN_IN_AWS };
    await route.fulfill({ json: { ...base, model_providers: [BEDROCK], provider_access: [access] } });
  });
  const calls = { posts: 0, polls: 0, choices: [] as Record<string, string>[], runReads: 0 };
  let poll: Record<string, unknown> = { flow: "server", state: "waiting", sign_in_id: "si-1", interval_seconds: 1 };
  await page.route(`**/api/v1/model-providers/${BEDROCK.id}/sign-in**`, async (route) => {
    const req = route.request();
    if (req.method() === "POST" && req.url().endsWith("/choice")) {
      calls.choices.push(req.postDataJSON());
      return route.fulfill({ status: 204 });
    }
    if (req.method() === "POST") {
      calls.posts++;
      return "status" in post ? route.fulfill({ status: post.status as number, json: post.json }) : route.fulfill({ json: post });
    }
    if (req.method() === "GET") {
      calls.polls++;
      return route.fulfill({ json: poll });
    }
    return route.fallback();
  });
  // A run is the sandbox's: nothing in the server flow may read or kill one.
  await page.route(/\/api\/v1\/runs\/3f1b7c26/, async (route) => {
    calls.runReads++;
    await route.fulfill({ json: {} });
  });
  await gotoConsole(page);
  await navToRoute(page, "/runs");
  await page.getByRole("button", { name: AGENTS.SIGN_IN_AWS }).click();
  await expect(page.getByRole("heading", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).toBeVisible();
  return { calls, setPoll: (p: Record<string, unknown>) => (poll = p) };
}

test.describe("the AWS sign-in door, server flow (WARDYN_AWS_SIGNIN=server)", () => {
  test("shows the link and code from the POST and creates no run", async ({ page }) => {
    const tabs: Page[] = [];
    page.context().on("page", (p) => tabs.push(p));
    const door = await openServerDoor(page, SERVER_START);

    await expect(page.getByTestId("aws-signin-code")).toHaveText("WDJB-MJHT");
    await expect(page.getByTestId("aws-signin-link")).toHaveText(SERVER_START.verification_url);
    await expect(page.getByTestId("harness-login-pane")).toHaveCount(0);
    await expect(page.getByTestId("signin-progress")).toHaveCount(0);
    // No sandbox, so no sandbox note.
    await expect(page.getByRole("dialog", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).not.toContainText(MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE);
    expect(door.calls.posts).toBe(1);
    expect(door.calls.runReads).toBe(0);
    expect(tabs).toHaveLength(0);
  });

  test("an approved sign-in that pins no account lists them, posts the choice and ends signed in", async ({ page }) => {
    const door = await openServerDoor(page, SERVER_START);
    door.setPoll({
      flow: "server",
      state: "choose",
      sign_in_id: "si-1",
      accounts: [{ account_id: "482109371156", account_name: "ml-platform-prod", roles: ["BedrockInvoke", "ReadOnly"] }],
    });

    await page.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }).click();
    await page.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }).click();
    await expect(page.getByTestId("aws-signin-done")).toBeVisible();
    await expect(page.getByTestId("aws-signin-done")).toContainText("ReadOnly");
    expect(door.calls.choices).toEqual([{ sign_in_id: "si-1", account_id: "482109371156", role_name: "ReadOnly" }]);
    expect(door.calls.runReads).toBe(0);
  });

  test("an expired code and a denied one each say nothing was signed in, and Try again asks again", async ({ page }) => {
    const door = await openServerDoor(page, SERVER_START);
    door.setPoll({ flow: "server", state: "expired", sign_in_id: "si-1", reason: "device_code_expired" });
    await expect(page.getByText(AWS_SIGNIN.EXPIRED_TITLE)).toBeVisible();
    door.setPoll({ flow: "server", state: "denied", sign_in_id: "si-1", reason: "device_denied" });
    await page.getByRole("button", { name: AWS_SIGNIN.TRY_AGAIN }).click();
    await expect.poll(() => door.calls.posts).toBe(2);
    await expect(page.getByText(AWS_SIGNIN.DENIED_TITLE)).toBeVisible();
  });

  test("a POST AWS refused shows 4c", async ({ page }) => {
    await openServerDoor(page, { status: 422, json: { error: "AWS IAM Identity Center refused the sign-in", reason: "aws_refused" } });
    await expect(page.getByText(AWS_SIGNIN.REFUSED_TITLE)).toBeVisible();
  });

  test("a POST that cannot reach AWS shows 4d", async ({ page }) => {
    await openServerDoor(page, { status: 503, json: { error: "could not reach AWS", reason: "aws_signin_unreachable" } });
    await expect(page.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
  });
});
