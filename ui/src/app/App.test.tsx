/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// FirstRunLanding (Phase 5) now waits for BOTH the setup-status fetch AND the
// real role to resolve before it ever navigates — a member landed here under
// the role context's fail-open "admin" default would be routed by the wrong
// rule (App.tsx's own comment on the component explains why). This suite
// drives it directly with a stub RoleProvider rather than the whole App, since
// App's own auth/health polling has nothing to do with this decision.
import { describe, it, expect, vi, afterEach, beforeEach, type Mock } from "vitest";
import { act, render, screen, cleanup, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import App, { FirstRunLanding } from "./App";
import { roleCanReach } from "./components/wardyn/reauth-layer";
import { notifyAuthChange, SESSION_ENDED_REASON } from "./lib/api/core";
import { SESSION_ENDED } from "./lib/session-continuity-copy";
import { RoleProvider, type Role } from "./components/wardyn/operator-context";
import { baseStatus } from "./lib/test-fixtures";
import type { SetupStatus } from "./lib/types";
import { setField } from "../test/set-field";
import { COMPOSER_PATH, composerHref } from "./lib/composer-url";
import { ASSISTANT } from "./components/wardyn/copy/assistant";
import { NR_START } from "./components/wardyn/copy/new-run/start";
import { PAGE_NOT_FOUND } from "./components/wardyn/copy/refusal";

// H1/H2/M2 — full App mount, real onUnauthorized wiring, mocked fetch. The
// board itself (RunsScreen) is stubbed: these cases only care about the
// auth/SignIn swap, not the screen behind it, and RunsScreen's own fetches
// (workspaces, demos…) are out of scope here.
vi.mock("./components/screens/runs", () => ({
  RunsScreen: () => <div>runs screen stub</div>,
}));

// M-5 (#636) — the settings-split route table. Stubbed the same way
// RunsScreen is above: these cases only care WHICH screen a path mounts, not
// either screen's own internals (each has its own suite).
vi.mock("./components/screens/settings/admin-settings-screen", () => ({
  AdminSettingsScreen: () => <div>admin settings screen stub</div>,
}));
vi.mock("./components/screens/settings/your-account-screen", () => ({
  YourAccountScreen: () => <div>your account screen stub</div>,
}));

// 0.9 — the Templates routes: the same stubbed screen at both paths, which are the two views of one page.
vi.mock("./components/screens/templates/templates-screen", () => ({
  TemplatesScreen: () => <div>templates screen stub</div>,
}));

// 0.10 — Policies -> Wardyn boundary has its own path under /admin/policies.
vi.mock("./components/screens/boundary/boundary-screen", () => ({
  BoundaryScreen: () => <div>boundary screen stub</div>,
}));

function renderLanding(role: Role, roleResolved: boolean, status: SetupStatus | null) {
  return render(
    <MemoryRouter initialEntries={["/"]}>
      <RoleProvider role={role} roleResolved={roleResolved}>
        <Routes>
          <Route path="/" element={<FirstRunLanding status={status} />} />
          <Route path="/setup" element={<div>setup screen</div>} />
          <Route path="/runs" element={<div>runs screen</div>} />
        </Routes>
      </RoleProvider>
    </MemoryRouter>,
  );
}

describe("FirstRunLanding — waits for both status and role", () => {
  // Negative control: status is in, but the role hasn't resolved yet — must
  // not navigate at all (neither route's content renders).
  it("status resolved + role unresolved navigates nowhere", () => {
    renderLanding("user", false, baseStatus({ has_runs: false }));
    expect(screen.queryByText("setup screen")).toBeNull();
    expect(screen.queryByText("runs screen")).toBeNull();
  });

  it("navigates once role resolves — an unseen member lands on their own Getting Started", () => {
    renderLanding("user", true, baseStatus({ has_runs: false }));
    expect(screen.getByText("setup screen")).toBeInTheDocument();
  });

  it("admin is unaffected — the admin has_runs rule still applies once resolved", () => {
    renderLanding("admin", true, baseStatus({ has_runs: true }));
    expect(screen.getByText("runs screen")).toBeInTheDocument();
  });
});

// H1/H2/M2 — full App mount over a mocked fetch, driving the REAL wfetch ->
// onUnauthorized wiring (not a stub of core.ts) so the gating logic in
// App.tsx itself is what's under test.
function jsonResponse(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as Response;
}

const ME_ADMIN = { principal: "cj", method: "token", operator: true, security_operator: true, role: "admin", email: "" };
const SETUP_STATUS_READY = {
  ready: true,
  has_runs: true,
  checks: [],
  auth: { mode: "token", local_loopback: false },
  runner: { driver: "docker", confinement_classes: ["CC1"] },
  providers: [],
  secrets: { present: [], github_app: false },
  age_key: { durable: true },
  platform: { os: "linux", wsl: false },
};

// A promise this test file resolves by hand, rather than a timer — under a
// full parallel `--maxWorkers` run, a fixed-delay setTimeout raced against
// React's own effect scheduling is exactly the kind of "usually fine, flaky
// under load" ordering bug this suite exists to catch elsewhere; a manually
// resolved promise has no timing dependency to get wrong.
function deferred<T>(): { promise: Promise<T>; resolve: (v: T) => void } {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

// A single fetch mock covers every endpoint App.tsx + AppShell touch on
// mount: the probe (`/runs?limit=1`), `/healthz`/`/readyz` (raw fetch, no
// `/api/v1` prefix), `/setup/status`, `/me`, and the post-auth badge poll
// (`/runs?limit=1000`, `/approvals?...`). `on401` names exactly one path
// substring whose response is instead controlled by the returned `resolve401`
// — the caller decides WHEN that call settles (and with what), so the
// mid-session case can wait for the console to be genuinely authed and
// rendered before ever letting the 401 land. `probeUnauthed` (cold-mount
// case) needs no such control: nothing has rendered yet either way.
function mockFetch(opts: { probeUnauthed?: boolean; probeReason?: string; me?: typeof ME_ADMIN; on401?: string; assistant?: object }): {
  fetch: Mock;
  resolve401: () => void;
} {
  const pending = opts.on401 ? deferred<Response>() : null;
  const fetch = vi.fn((url: RequestInfo | URL) => {
    const u = String(url);
    if (pending && opts.on401 && u.includes(opts.on401)) return pending.promise;
    if (u.includes("/runs?limit=1") && !u.includes("limit=1000")) {
      if (opts.probeReason) return Promise.resolve(jsonResponse(401, { error: "your session expired — sign in again", reason: opts.probeReason }));
      return Promise.resolve(jsonResponse(opts.probeUnauthed ? 401 : 200, []));
    }
    if (u.includes("/healthz")) return Promise.resolve(jsonResponse(200, { status: "ok", sso: false }));
    if (u.includes("/readyz")) return Promise.resolve(jsonResponse(200, { status: "ok" }));
    if (u.includes("/setup/status")) return Promise.resolve(jsonResponse(200, SETUP_STATUS_READY));
    // The AI composer's two reads: whether the assistant is ready (off unless a case says otherwise) and what it would send.
    if (u.includes("/me/assistant")) return Promise.resolve(jsonResponse(200, opts.assistant ?? { state: "off" }));
    if (u.includes("/assistant/preview")) return Promise.resolve(jsonResponse(200, { provider: "Org provider", model: "model-name", sections: [], digest: "d", letters: {}, never_sent: [], tools: [] }));
    if (u.includes("/me")) return Promise.resolve(jsonResponse(200, opts.me ?? ME_ADMIN));
    if (u.includes("/approvals")) return Promise.resolve(jsonResponse(200, []));
    if (u.includes("/runs")) return Promise.resolve(jsonResponse(200, []));
    return Promise.resolve(jsonResponse(200, {}));
  });
  return {
    fetch,
    resolve401: () => pending?.resolve(jsonResponse(401, { error: "unauthorized" })),
  };
}

function renderApp(initialPath = "/") {
  return render(
    <MemoryRouter initialEntries={[initialPath]}>
      <App />
    </MemoryRouter>,
  );
}

// After this tab's own sign-out the next sign-in loads a fresh page (App.tsx setReloadTo). The load is recorded here,
// not made; reloadAsked waits for it and mounts the console again at that address, as the load would. Module state
// survives that here, which a real load clears, so nothing asserted after it is helped by it.
const realLocation = window.location;
const assign = vi.fn();
function recordLoads() {
  assign.mockReset();
  Object.defineProperty(window, "location", { value: { ...realLocation, assign }, configurable: true });
}
function restoreLocation() {
  Object.defineProperty(window, "location", { value: realLocation, configurable: true });
}
async function reloadAsked(path = "/runs") {
  await waitFor(() => expect(assign).toHaveBeenCalledWith(path));
  cleanup();
  renderApp(path);
}

describe("App — the sign-in screen's notice", () => {
  // ticket: H1, #483
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    cleanup();
  });

  // A visitor who never had a session sees the gate with nothing to explain.
  it("a cold-mount 401 with no stored token (a first visit) shows no notice", async () => {
    vi.stubGlobal("fetch", mockFetch({ probeUnauthed: true }).fetch);
    renderApp();
    await screen.findByText("Admin token", { exact: true });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText(SESSION_ENDED_REASON)).toBeNull();
  });

  // #2110: an SSO session the server named as ended (expired, cut on another device) is a session
  // this browser held too, though no token is stored; a 401 that names nothing stays a first visit.
  it("a cold-mount 401 that names an ended session shows the signed-out warning", async () => {
    vi.stubGlobal("fetch", mockFetch({ probeReason: "expired_session" }).fetch);
    renderApp();
    await screen.findByText("Admin token", { exact: true });
    expect(await screen.findByText(SESSION_ENDED.EXPIRED)).toBeInTheDocument();
    expect(screen.queryByText(SESSION_ENDED_REASON)).toBeNull();
  });

  // M12 (#1995): one sentence per reason the server sends, and a deactivated person is told so
  // rather than shown the bare gate.
  it.each([
    ["expired_session", SESSION_ENDED.EXPIRED],
    ["revoked_session", SESSION_ENDED.REVOKED],
    ["role_stamp_stale", SESSION_ENDED.ROLE_STALE],
    ["invalid_session", SESSION_ENDED.INVALID],
    ["identity_deactivated", SESSION_ENDED.DEACTIVATED],
  ])("a cold-mount 401 with reason %s names that reason", async (reason, sentence) => {
    vi.stubGlobal("fetch", mockFetch({ probeReason: reason }).fetch);
    renderApp();
    await screen.findByText("Admin token", { exact: true });
    expect(await screen.findByText(sentence)).toBeInTheDocument();
  });

  // #483: a stored token refused on load is a session this browser held — the
  // notice is an amber warning (role=status), never the error box.
  it("a cold-mount 401 for a stored token shows the signed-out warning, not an error", async () => {
    sessionStorage.setItem("wardyn_admin_token", "expired-token");
    vi.stubGlobal("fetch", mockFetch({ probeUnauthed: true }).fetch);
    renderApp();
    await screen.findByText("Admin token", { exact: true });
    expect(await screen.findByText(SESSION_ENDED_REASON)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

// The reauth dialog itself (#483) is pinned in App.reauth.test.tsx; the path a
// different person reloads to is decided by roleCanReach, pinned directly here.

function Where() {
  const l = useLocation();
  return <output data-testid="where">{l.pathname + l.search}</output>;
}

describe("App — where a token sign-in lands (#2493)", () => {
  beforeEach(recordLoads);
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
    cleanup();
    restoreLocation();
  });

  function renderAt(initialPath: string) {
    return render(
      <MemoryRouter initialEntries={[initialPath]}>
        <App />
        <Where />
      </MemoryRouter>,
    );
  }

  it("returns to the deep link the person opened, not /runs", async () => {
    const gate = { open: false };
    const base = mockFetch({}).fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
        const u = String(url);
        if (u.includes("/runs?limit=1") && !u.includes("limit=1000") && !gate.open) {
          return Promise.resolve(jsonResponse(401, { error: "unauthorized" }));
        }
        return base(url, init);
      }),
    );
    renderAt("/admin/settings?tab=people");
    await screen.findByText("Admin token", { exact: true });

    const user = userEvent.setup();
    gate.open = true;
    setField(screen.getByLabelText("Admin token"), "any-token");
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    await screen.findByText("admin settings screen stub");
    expect(screen.getByTestId("where")).toHaveTextContent("/admin/settings?tab=people");
  });

  it("after a deliberate sign-out the next person starts on a fresh page at /runs, not the last page", async () => {
    vi.stubGlobal("fetch", mockFetch({}).fetch);
    renderAt("/admin/settings");
    const user = userEvent.setup();
    const header = await screen.findByRole("banner");
    await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });

    setField(screen.getByLabelText("Admin token"), "any-token");
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    // A fresh page: nothing the previous person's page started runs on into the next person's console.
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(screen.queryByText("admin settings screen stub")).toBeNull();
  });

  it("a second Sign out while the first logout is in flight sends no second logout (#4683)", async () => {
    let releaseLogout: () => void = () => {};
    const base = mockFetch({}).fetch;
    const logout = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releaseLogout = () => resolve(jsonResponse(200, {}));
        }),
    );
    vi.stubGlobal(
      "fetch",
      vi.fn((url: RequestInfo | URL, init?: RequestInit) => (String(url).includes("/auth/logout") ? logout() : base(url, init))),
    );
    renderAt("/admin/settings");
    const user = userEvent.setup();
    const header = await screen.findByRole("banner");
    await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
    const headerButtons = within(header).getAllByRole("button");
    const signOut = async () => {
      await user.click(headerButtons[headerButtons.length - 1]);
      await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    };
    await signOut();
    await waitFor(() => expect(logout).toHaveBeenCalledTimes(1));
    // The shell stays mounted while the logout is out; the second click must be dropped.
    await signOut();
    expect(logout).toHaveBeenCalledTimes(1);

    await act(async () => releaseLogout());
    await screen.findByText("Admin token", { exact: true });
    expect(logout).toHaveBeenCalledTimes(1);
  });
});

describe("App — the nav badges across a sign-out (#2492)", () => {
  beforeEach(recordLoads);
  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
    restoreLocation();
  });

  it("drops the previous person's counts, so the next sign-in's first paint shows none of them", async () => {
    let answering = true;
    const base = mockFetch({}).fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
        if (String(url).includes("/me/attention")) {
          return answering ? Promise.resolve(jsonResponse(200, { pending_approvals: 7, needs_you: 3 })) : new Promise<Response>(() => {});
        }
        return base(url, init);
      }),
    );
    renderApp("/admin/settings");
    const approvals = () => screen.getByRole("link", { name: /Approvals/ });
    await waitFor(() => expect(approvals()).toHaveTextContent("7"));

    answering = false;
    const user = userEvent.setup();
    const header = await screen.findByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });

    setField(screen.getByLabelText("Admin token"), "any-token");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await reloadAsked();
    await screen.findByRole("banner");
    await waitFor(() => expect(approvals()).toBeInTheDocument());
    expect(approvals()).not.toHaveTextContent("7");
  });

  // A /me/attention read that started under one session may answer under another (#2492): the counts
  // it carries are the previous person's, whether they land at the gate or on the next sign-in's shell.
  function stubAttention(answer: (n: number) => Promise<Response>) {
    const base = mockFetch({}).fetch;
    let n = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: RequestInfo | URL, init?: RequestInit) => (String(url).includes("/me/attention") ? answer(n++) : base(url, init))),
    );
    return () => n;
  }
  const approvalsLink = () => screen.getByRole("link", { name: /Approvals/ });
  const runsLink = () => screen.getByRole("link", { name: /Runs/ });
  async function signOutAndBackIn() {
    const user = userEvent.setup();
    const header = await screen.findByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });
    return async () => {
      setField(screen.getByLabelText("Admin token"), "any-token");
      await user.click(screen.getByRole("button", { name: "Sign in" }));
      await reloadAsked();
      await screen.findByRole("banner");
    };
  }

  it("a 200 held open across the sign-out and resolved after it leaves both counts at zero", async () => {
    const first = deferred<Response>();
    const asked = stubAttention((n) => (n === 0 ? first.promise : new Promise<Response>(() => {})));
    renderApp("/admin/settings");
    await waitFor(() => expect(asked()).toBe(1));
    const signIn = await signOutAndBackIn();
    await act(async () => {
      first.resolve(jsonResponse(200, { pending_approvals: 9, needs_you: 8 }));
    });
    await signIn();
    await waitFor(() => expect(approvalsLink()).toBeInTheDocument());
    expect(approvalsLink()).not.toHaveTextContent("9");
    expect(runsLink()).not.toHaveTextContent("8");
  });

  it("a 200 that resolves after the next sign-in's own answer does not overwrite it", async () => {
    const first = deferred<Response>();
    const asked = stubAttention((n) => (n === 0 ? first.promise : Promise.resolve(jsonResponse(200, { pending_approvals: 2, needs_you: 1 }))));
    renderApp("/admin/settings");
    await waitFor(() => expect(asked()).toBe(1));
    const signIn = await signOutAndBackIn();
    await signIn();
    await waitFor(() => expect(approvalsLink()).toHaveTextContent("2"));
    await waitFor(() => expect(runsLink()).toHaveTextContent("1"));
    await act(async () => {
      first.resolve(jsonResponse(200, { pending_approvals: 9, needs_you: 8 }));
    });
    expect(approvalsLink()).toHaveTextContent("2");
    expect(approvalsLink()).not.toHaveTextContent("9");
    expect(runsLink()).toHaveTextContent("1");
    expect(runsLink()).not.toHaveTextContent("8");
  });

  it("an answer within the same session still commits both counts", async () => {
    stubAttention(() => Promise.resolve(jsonResponse(200, { pending_approvals: 7, needs_you: 3 })));
    renderApp("/admin/settings");
    await waitFor(() => expect(approvalsLink()).toHaveTextContent("7"));
    await waitFor(() => expect(runsLink()).toHaveTextContent("3"));
  });
});

describe("roleCanReach — pure", () => {
  // ticket: M2
  it("a member cannot reach an operator-only route", () => {
    expect(roleCanReach("/admin/drives", "user")).toBe(false);
    expect(roleCanReach("/admin/providers", "user")).toBe(false);
  });

  it("an admin can reach an operator-only route; a security admin cannot", () => {
    expect(roleCanReach("/admin/providers", "admin")).toBe(true);
    expect(roleCanReach("/admin/providers", "security_admin")).toBe(false);
  });

  it("a security admin's return path to Drives is honoured (its grants are theirs)", () => {
    expect(roleCanReach("/admin/drives", "security_admin")).toBe(true);
    expect(roleCanReach("/admin/images", "security_admin")).toBe(true);
  });

  it("a user reaches their own account page but nothing in the Admin view", () => {
    expect(roleCanReach("/account", "user")).toBe(true);
    expect(roleCanReach("/admin/audit", "user")).toBe(false);
    expect(roleCanReach("/admin/runs", "user")).toBe(false);
  });

  it("a member reaches their own three-screen surface, including sub-routes", () => {
    expect(roleCanReach("/runs/abc-123", "user")).toBe(true);
    expect(roleCanReach("/workspaces", "user")).toBe(true);
  });

  // M3: MEMBER_REACHABLE_PREFIXES must be the member REACHABLE set, not
  // merely the member NAV set — /secrets (self-service WRITE/DELETE since
  // migration 0050) and /account (rendered in the account menu for every
  // role) have no sidebar entry but ARE reachable, or a member's own
  // mid-session 401 on either would read as "no longer yours" and send them
  // to /runs instead of carrying on. M-1b: /settings is deleted; /account is
  // its member-side twin. M-5 (#636) deleted /ssh-keys the same way, with no
  // alias — SshKeysPane is mounted once now, in /account.
  it("a member reaches the self-service routes with no sidebar entry", () => {
    // ticket: M3
    expect(roleCanReach("/secrets", "user")).toBe(true);
    expect(roleCanReach("/account", "user")).toBe(true);
  });

  it("a member reaches Compose, their workloads and their previews", () => {
    expect(roleCanReach("/compose", "user")).toBe(true);
    expect(roleCanReach("/workloads", "user")).toBe(true);
    expect(roleCanReach("/previews/run-1/3000", "user")).toBe(true);
    expect(roleCanReach("/admin/workloads", "user")).toBe(false);
  });

  // #2607: Getting started and the first-run landing are in a member's own nav; without them a member
  // renewing or re-signing in on /setup was told the page was no longer theirs.
  it("a member reaches Getting started and the first-run landing", () => {
    expect(roleCanReach("/setup", "user")).toBe(true);
    expect(roleCanReach("/", "user")).toBe(true);
    expect(roleCanReach("/demos", "user")).toBe(true);
    expect(roleCanReach("/admin/setup", "user")).toBe(false);
  });

  // Negative control: a route with no special tier (neither member-scoped
  // nor operator-only) is reachable by any non-member role.
  it("neg: an ungated route is reachable by admin and security_admin alike", () => {
    expect(roleCanReach("/admin/policies", "admin")).toBe(true);
    expect(roleCanReach("/admin/policies", "security_admin")).toBe(true);
  });
});

// 0.7.6 — /setup/status is now POLLED (the model-access door rides it), so the
// three things a poll can get wrong are pinned here: how often it asks, what a
// failure does to the last good answer, and what happens to an answer that
// arrives for a person who has since signed out.
describe("App — the setup-status poll behind the model-access door", () => {
  beforeEach(recordLoads);
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    window.history.pushState({}, "", "/");
    cleanup();
    restoreLocation();
  });

  /** mockFetch, with /setup/status counted and — once `hold` is armed — held
   *  open, so a tick that lands mid-flight can be observed being dropped. */
  function statusFetch(): {
    fetch: Mock;
    calls: () => number;
    hold: () => { resolve: (v: Response) => void };
    fail: (on: boolean) => void;
  } {
    const base = mockFetch({}).fetch;
    let count = 0;
    let held: { promise: Promise<Response>; resolve: (v: Response) => void } | null = null;
    let failing = false;
    const fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
      const u = String(url);
      if (u.includes("/setup/status")) {
        count += 1;
        if (held) return held.promise;
        if (failing) return Promise.reject(new Error("control plane unreachable"));
      }
      return base(url, init);
    });
    return {
      fetch,
      calls: () => count,
      hold: () => {
        held = deferred<Response>();
        return held;
      },
      fail: (on: boolean) => {
        failing = on;
      },
    };
  }

  it("asks once at sign-in, again on the interval and on returning to the tab — and never twice at once", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const s = statusFetch();
    vi.stubGlobal("fetch", s.fetch);
    renderApp();
    await screen.findByText("runs screen stub");
    expect(s.calls()).toBe(1);

    // The interval (MODEL_ACCESS_POLL_MS, 5 min).
    await act(async () => {
      vi.advanceTimersByTime(300_000);
    });
    expect(s.calls()).toBe(2);

    // Returning to the tab refreshes NOW rather than up to five minutes later.
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(s.calls()).toBe(3);

    // …and a tick that lands while a read is still in flight is DROPPED, not
    // queued: usePoll's guard is promise-based, which only works because
    // refreshSetupStatus RETURNS its chain.
    const held = s.hold();
    await act(async () => {
      vi.advanceTimersByTime(300_000);
    });
    expect(s.calls()).toBe(4);
    await act(async () => {
      vi.advanceTimersByTime(300_000);
      vi.advanceTimersByTime(300_000);
    });
    expect(s.calls()).toBe(4);
    held.resolve(jsonResponse(200, SETUP_STATUS_READY));
  });

  it("keeps the last known answer when a refresh fails", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const s = statusFetch();
    vi.stubGlobal("fetch", s.fetch);
    renderApp();
    await screen.findByText("runs screen stub");

    s.fail(true);
    await act(async () => {
      vi.advanceTimersByTime(300_000);
    });
    expect(s.calls()).toBe(2);
    // Still on the screen the last good status routed to — a failed probe must
    // never trap the console behind an empty snapshot.
    expect(screen.getByText("runs screen stub")).toBeInTheDocument();
  });

  it("drops the previous person's snapshot on sign-out, and ignores a read that lands after it", async () => {
    // The mount read is held open, so nothing has been stored yet when the
    // person signs out; it then answers for someone who is no longer here.
    const landingRead = deferred<Response>();
    const secondRead = deferred<Response>();
    let statusCalls = 0;
    const base = mockFetch({}).fetch;
    const fetchMock = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
      const u = String(url);
      if (u.includes("/setup/status")) {
        statusCalls += 1;
        return statusCalls === 1 ? landingRead.promise : secondRead.promise;
      }
      return base(url, init);
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp();

    // Signed in, landing still waiting on its status read — sign out.
    const user = userEvent.setup();
    const header = await screen.findByRole("banner");
    await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });

    // The stale completion: the first person's snapshot arrives after they are
    // gone. It must not be stored.
    await act(async () => {
      landingRead.resolve(jsonResponse(200, SETUP_STATUS_READY));
    });

    setField(screen.getByLabelText("Admin token"), "any-token");
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    // The next person's console is a fresh page, which asks for its own status: this page asks nothing more for
    // anyone and routes nowhere off the stale body.
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(statusCalls).toBe(1);
    expect(screen.queryByText("runs screen stub")).toBeNull();
    secondRead.resolve(jsonResponse(200, SETUP_STATUS_READY));
  });

  it("a read that answers after an auth event on this page neither lands nor holds the landing: it is read again", async () => {
    // The read is still out when an auth event (another tab's, a renewal) moves the generation on; its answer
    // describes whoever was signed in when it started.
    const landingRead = deferred<Response>();
    const ownRead = deferred<void>();
    let statusCalls = 0;
    const base = mockFetch({}).fetch;
    const fetchMock = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
      if (!String(url).includes("/setup/status")) return base(url, init);
      statusCalls += 1;
      return statusCalls === 1 ? landingRead.promise : ownRead.promise.then(() => jsonResponse(200, SETUP_STATUS_READY));
    });
    vi.stubGlobal("fetch", fetchMock);
    renderApp();

    const header = await screen.findByRole("banner");
    await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
    expect(statusCalls).toBe(1);
    act(() => notifyAuthChange());

    await act(async () => {
      landingRead.resolve(jsonResponse(200, SETUP_STATUS_READY));
    });
    expect(screen.queryByText("runs screen stub")).toBeNull();
    // Dropped, it asks again for the person signed in now.
    await waitFor(() => expect(statusCalls).toBe(2));

    ownRead.resolve();
    await screen.findByText("runs screen stub");
  });
});

// M-5 (#636) — the settings split's route table: /admin/settings and
// /account each mount their OWN screen now, not the same unsplit one.
// DONE WHEN: a test fails if either path is wired to the other's screen.
describe("App — the settings-split route table", () => {
  it("mounts AdminSettingsScreen at /admin/settings", async () => {
    const { fetch } = mockFetch({});
    vi.stubGlobal("fetch", fetch);
    renderApp("/admin/settings");
    expect(await screen.findByText("admin settings screen stub")).toBeInTheDocument();
    expect(screen.queryByText("your account screen stub")).toBeNull();
  });

  it("mounts YourAccountScreen at /account", async () => {
    const { fetch } = mockFetch({});
    vi.stubGlobal("fetch", fetch);
    renderApp("/account");
    expect(await screen.findByText("your account screen stub")).toBeInTheDocument();
    expect(screen.queryByText("admin settings screen stub")).toBeNull();
  });
});

describe("App — the Wardyn boundary route", () => {
  it("mounts BoundaryScreen at /admin/policies/boundary", async () => {
    const { fetch } = mockFetch({});
    vi.stubGlobal("fetch", fetch);
    renderApp("/admin/policies/boundary");
    expect(await screen.findByText("boundary screen stub")).toBeInTheDocument();
  });
});

describe("App — the Templates route table", () => {
  it.each(["/templates", "/admin/templates"])("mounts TemplatesScreen at %s", async (path) => {
    const { fetch } = mockFetch({});
    vi.stubGlobal("fetch", fetch);
    renderApp(path);
    expect(await screen.findByText("templates screen stub")).toBeInTheDocument();
  });

  it("a member reaches /templates and nothing under /admin/templates", () => {
    expect(roleCanReach("/templates", "user")).toBe(true);
    expect(roleCanReach("/admin/templates", "user")).toBe(false);
  });
});

// The AI composer: one literal route, opened from the New run card and from the Governance and Templates doors.
describe("App — the AI composer route", () => {
  const ready = { state: "ready", provider_name: "Org provider", model: "model-name" };
  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
  });
  const expectComposer = async () => {
    expect(await screen.findByRole("heading", { level: 1, name: ASSISTANT.COMPOSER_TITLE })).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: PAGE_NOT_FOUND.TITLE })).toBeNull();
  };

  it("opens from the AI composer card on the New run start screen", async () => {
    vi.stubGlobal("fetch", mockFetch({ assistant: ready }).fetch);
    renderApp("/runs/new");
    // The card is a disabled button until the assistant read lands; the whole app's first render can take past the 1 s default.
    await userEvent.click(await screen.findByRole("link", { name: NR_START.AI_FOOT }, { timeout: 5000 }));
    await expectComposer();
  });

  it.each([composerHref({ kind: "unit" }), composerHref({ kind: "template" })])("mounts the composer at the Governance and Templates door link %s", async (href) => {
    expect(href.startsWith(COMPOSER_PATH)).toBe(true);
    vi.stubGlobal("fetch", mockFetch({ assistant: ready }).fetch);
    renderApp(href);
    await expectComposer();
  });
});

// #2884: the two catch-alls keep the address and say there is no page there, in place of a silent redirect to Runs.
describe("App — an unknown address", () => {
  it.each(["/definitely/not/a/page", "/admin/definitely-not", "/integrations"])("%s shows Page not found at that address", async (path) => {
    const { fetch } = mockFetch({});
    vi.stubGlobal("fetch", fetch);
    renderApp(path);
    expect(await screen.findByRole("region", { name: PAGE_NOT_FOUND.TITLE })).toHaveTextContent(`There's no page at ${path}.`);
  });
});

// A 503 from /readyz is an answer (the store is down), not a lost connection, so the shell's band
// must not call the control plane unreachable.
describe("App — the control-plane band on a 503 /readyz", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    cleanup();
  });

  it("says the control plane is not available, never unreachable", async () => {
    const base = mockFetch({}).fetch;
    const fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) =>
      String(url).includes("/readyz") ? Promise.resolve(jsonResponse(503, { status: "unavailable" })) : base(url, init),
    );
    vi.stubGlobal("fetch", fetch);
    renderApp();
    expect(await screen.findByText(/Control plane not available — showing the last data received\./)).toBeInTheDocument();
    expect(screen.queryByText(/unreachable/i)).toBeNull();
  });
});
