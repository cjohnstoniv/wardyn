/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { describe, it, expect, vi, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";

import { AppShell, useFocusMode } from "./app-shell";
import { ThemeProvider } from "../wardyn/theme-provider";
import { aheadByHours } from "../../lib/test-clock";
import { ReauthContext, useReauthController } from "../../lib/reauth";
import { REAUTH_DIALOG, REAUTH_RENEW } from "../../lib/reauth-copy";
import { RENEW_STRIP_SLOT } from "../../lib/use-session-renew";

// Every background poll in the console keeps its last-good data on failure, so
// this banner is the ONLY thing separating a quiet fleet from a dead daemon —
// and the readiness chip must not report the outage as an unfinished setup.
describe("AppShell (control plane unreachable)", () => {
  afterEach(() => vi.unstubAllGlobals());

  function renderShell(unreachable: boolean) {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockRejectedValue(new Error("connection refused")),
    );
    return render(
      <MemoryRouter>
        <ThemeProvider>
          <AppShell
            pendingApprovals={0}
            attentionCount={0}
            onSignOut={() => {}}
            unreachable={unreachable}
            lastOkAt={null}
          />
        </ThemeProvider>
      </MemoryRouter>,
    );
  }

  it("stays silent while the daemon answers", () => {
    renderShell(false);
    expect(screen.queryByText(/Control plane not available/)).toBeNull();
  });

  it("banners the outage", () => {
    renderShell(true);
    expect(screen.getByText(/Control plane not available/)).toBeInTheDocument();
  });
});

// The SSO session dies outright at its expiry with no refresh —
// this is the warning that never existed, pinned against /me's
// session_expires_at (an admin-token/local session, absent here, must never
// warn: it has nothing to expire).
describe("AppShell — session-expiry warning", () => {
  // ticket: W31-S1-7
  afterEach(() => vi.unstubAllGlobals());

  function renderWithMe(sessionExpiresAt: string | undefined) {
    const fetchMock = vi.fn((url: RequestInfo | URL) => {
      const u = String(url);
      if (u.endsWith("/healthz")) {
        return Promise.resolve({
          ok: true,
          json: async () => ({
            trust_domain: "wardyn.local",
            identity_provider: "embedded",
          }),
        });
      }
      if (u.endsWith("/api/v1/me")) {
        return Promise.resolve({
          ok: true,
          json: async () => ({
            principal: "cj@example.test",
            method: "sso",
            operator: true,
            role: "admin",
            email: "cj@example.test",
            session_expires_at: sessionExpiresAt,
          }),
        });
      }
      return Promise.resolve({ ok: true, json: async () => ({}) });
    });
    vi.stubGlobal("fetch", fetchMock as unknown as typeof fetch);
    return render(
      <MemoryRouter>
        <ThemeProvider>
          <WithReauth>
            <AppShell
              pendingApprovals={0}
              attentionCount={0}
              onSignOut={() => {}}
            />
          </WithReauth>
        </ThemeProvider>
      </MemoryRouter>,
    );
  }
  // The real reauth state, as App.tsx provides it: the banner's button starts
  // a renewal in it, and the shell's lazy layer draws the strip from it.
  function WithReauth({ children }: { children: React.ReactNode }) {
    const { reauth } = useReauthController(() => {});
    return <ReauthContext.Provider value={reauth}>{children}</ReauthContext.Provider>;
  }

  it("warns when the session is about to die, and Sign in again renews in place instead of leaving the page", async () => {
    const popup = { closed: false, close: vi.fn(), opener: window as unknown, location: { href: "" } };
    const open = vi.fn(() => popup);
    vi.stubGlobal("open", open);
    const user = userEvent.setup();
    renderWithMe(aheadByHours(2 / 60)); // 2 minutes
    expect(
      await screen.findByText(/session is expiring soon/i),
    ).toBeInTheDocument();
    // A button, not a link: nothing here navigates the tab away.
    expect(screen.queryByRole("link", { name: /sign in again/i })).toBeNull();
    const again = screen.getByRole("button", { name: REAUTH_RENEW.CTA });
    expect(again).toHaveAttribute("type", "button");

    // The click itself opens the sign-in window, severed from this page.
    await user.click(again);
    expect(open).toHaveBeenCalledWith("about:blank", "wardyn-reauth", expect.any(String));
    expect(popup.opener).toBeNull();
    expect(popup.location.href).toBe("/auth/login");

    // The renewal strip stands in the banner's place while it waits…
    const waiting = await screen.findByText(REAUTH_DIALOG.WAITING);
    expect(document.getElementById(RENEW_STRIP_SLOT)).toContainElement(waiting);
    expect(screen.queryByText(/session is expiring soon/i)).toBeNull();

    // …and Cancel closes the window and brings the banner back.
    await user.click(screen.getByRole("button", { name: REAUTH_RENEW.CANCEL }));
    expect(await screen.findByText(/session is expiring soon/i)).toBeInTheDocument();
    expect(screen.queryByText(REAUTH_DIALOG.WAITING)).toBeNull();
    expect(popup.close).toHaveBeenCalled();
  });

  it("stays silent while the session has plenty of time left", async () => {
    renderWithMe(aheadByHours(1));
    await screen.findByText("cj"); // let /me resolve
    expect(screen.queryByText(/session is expiring soon/i)).toBeNull();
  });

  it("never warns for a session-less caller (admin token / local mode)", async () => {
    renderWithMe(undefined);
    await screen.findByText("cj");
    expect(screen.queryByText(/session is expiring soon/i)).toBeNull();
  });

  // A session already past its expiry must read "has expired", not
  // "expiring soon" forever — a one-sided predicate would never resolve to
  // the third state.
  it("a session already past its expiry reads 'has expired', not 'expiring soon'", async () => {
    // ticket: F3-F11
    renderWithMe(new Date(Date.now() - 60 * 1000).toISOString());
    expect(await screen.findByText(/session has expired/i)).toBeInTheDocument();
    expect(screen.queryByText(/expiring soon/i)).toBeNull();
  });

  // `new Date("not-a-date")` parses to an Invalid Date, not null — any
  // arithmetic read off it is NaN, so the banner must guard against that
  // rather than disabling itself silently.
  it("an unparseable session_expires_at never warns (guarded, not NaN'd into silence)", async () => {
    // ticket: F3-F11
    renderWithMe("not-a-real-date");
    await screen.findByText("cj");
    expect(screen.queryByText(/session is expiring soon/i)).toBeNull();
    expect(screen.queryByText(/session has expired/i)).toBeNull();
  });
});

// The role chip must not render unconditionally (fail-open "admin") — that
// would flash ADMIN in the account menu next to a still-"unknown" principal
// before /me resolves, or forever if /me never resolves at all. Gated on
// meta.method, same as its sibling line just below it.
describe("AppShell — account-menu role chip gating", () => {
  // ticket: L1
  afterEach(() => vi.unstubAllGlobals());

  it("never shows the role chip while /me hasn't resolved (a permanently failing fetch)", async () => {
    const fetchMock = vi.fn().mockRejectedValue(new Error("network down"));
    vi.stubGlobal("fetch", fetchMock);
    const user = userEvent.setup();
    render(
      <MemoryRouter>
        <ThemeProvider>
          <AppShell
            pendingApprovals={0}
            attentionCount={0}
            onSignOut={() => {}}
          />
        </ThemeProvider>
      </MemoryRouter>,
    );
    await waitFor(() => expect(fetchMock).toHaveBeenCalled());

    // The account-menu trigger is the last button in the header (after "New
    // run" and "Toggle theme" — see TopBar).
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);

    const menu = screen.getByRole("menu");
    expect(within(menu).queryByText("Admin", { exact: true })).toBeNull();
    expect(within(menu).queryByText("User", { exact: true })).toBeNull();
  });
});

// Local-mode installs bypass auth entirely server-side
// (internal/api/http.go humanOrAdminAuth), so "Sign out" is a no-op that only
// drops the user onto a SignIn screen whose admin-token field is unchecked
// (probeAuth trivially re-succeeds against the auth-bypassed API on whatever's
// typed). The account menu must hide Sign out — and say why — whenever /me
// reports method:"local", while a real session (sso/token) keeps it.
describe("AppShell — Sign out hidden in local mode", () => {
  // ticket: W31-S1-1
  afterEach(() => vi.unstubAllGlobals());

  function renderShellAs(method: "local" | "sso" | "token") {
    const fetchMock = vi.fn((url: RequestInfo | URL) => {
      const u = String(url);
      if (u.endsWith("/healthz")) {
        return Promise.resolve({
          ok: true,
          json: async () => ({
            trust_domain: "wardyn.local",
            identity_provider: "embedded",
          }),
        });
      }
      if (u.endsWith("/api/v1/me")) {
        return Promise.resolve({
          ok: true,
          json: async () => ({
            principal: "local:operator",
            method,
            operator: true,
            role: "admin",
            email: "",
          }),
        });
      }
      return Promise.resolve({ ok: true, json: async () => ({}) });
    });
    vi.stubGlobal("fetch", fetchMock as unknown as typeof fetch);
    render(
      <MemoryRouter>
        <ThemeProvider>
          <AppShell
            pendingApprovals={0}
            attentionCount={0}
            onSignOut={() => {}}
          />
        </ThemeProvider>
      </MemoryRouter>,
    );
  }

  async function openAccountMenu() {
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    const user = userEvent.setup();
    await user.click(headerButtons[headerButtons.length - 1]);
    return screen.findByRole("menu");
  }

  it("hides Sign out and explains local mode when meta.method is local", async () => {
    renderShellAs("local");
    const menu = await openAccountMenu();
    await waitFor(() =>
      expect(within(menu).getByText(/local mode/i)).toBeInTheDocument(),
    );
    expect(within(menu).queryByText("Sign out")).toBeNull();
  });

  it("still offers Sign out for a real SSO session", async () => {
    renderShellAs("sso");
    const menu = await openAccountMenu();
    await waitFor(() =>
      expect(within(menu).getByText("Sign out")).toBeInTheDocument(),
    );
  });
});

// The account-menu trigger must render via the shared Button
// component (like every sibling header control) so keyboard focus gets the
// app's focus-visible ring instead of falling back to a raw <button>'s bare
// unthemed browser-default outline.
describe("AppShell — account-menu trigger uses the shared Button (ui-shellAuth-4)", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("carries the shared Button's focus-visible ring classes", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockRejectedValue(new Error("network down")),
    );
    render(
      <MemoryRouter>
        <ThemeProvider>
          <AppShell
            pendingApprovals={0}
            attentionCount={0}
            onSignOut={() => {}}
          />
        </ThemeProvider>
      </MemoryRouter>,
    );
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    const accountTrigger = headerButtons[headerButtons.length - 1];
    expect(accountTrigger).toHaveClass("focus-visible:ring-ring");
  });
});

// Focus mode (design board 2c): the run cockpit can ask the shell to get out of
// the way. The shell's half of that contract — and, just as load-bearing, that
// it is OPT-IN: every other screen renders the header and sidebar exactly as
// before. Driven through the real context rather than a prop, because that is
// how the canvas reaches it.
describe("AppShell — focus mode hides the shell's own chrome", () => {
  afterEach(() => vi.unstubAllGlobals());

  function renderShellWithRoute(child: React.ReactNode) {
    // A /me that ANSWERS. This describe is about focus mode, not identity, and a
    // rejecting fetch now also means "settled but unknown" — which paints no
    // route at all (V1-D3), so the screen under test would never mount.
    vi.stubGlobal(
      "fetch",
      vi.fn((url: RequestInfo | URL) =>
        String(url).endsWith("/api/v1/me")
          ? Promise.resolve({
              ok: true,
              json: async () => ({
                principal: "root@wardyn.local",
                method: "token",
                role: "admin",
              }),
            })
          : Promise.resolve({ ok: true, json: async () => ({}) }),
      ) as unknown as typeof fetch,
    );
    render(
      <MemoryRouter initialEntries={["/x"]}>
        <ThemeProvider>
          <Routes>
            <Route
              element={
                <AppShell
                  pendingApprovals={0}
                  attentionCount={0}
                  onSignOut={() => {}}
                />
              }
            >
              <Route path="/x" element={child} />
            </Route>
          </Routes>
        </ThemeProvider>
      </MemoryRouter>,
    );
  }

  function FocusingScreen() {
    const { setFocus } = useFocusMode();
    React.useEffect(() => setFocus(true), [setFocus]);
    return <p>the cockpit</p>;
  }

  it("renders header and sidebar normally for a screen that never asks", async () => {
    renderShellWithRoute(<p>an ordinary screen</p>);
    expect(await screen.findByText("an ordinary screen")).toBeInTheDocument();
    expect(screen.getByRole("banner")).toBeInTheDocument();
    expect(screen.getByRole("complementary")).toBeInTheDocument();
  });

  it("drops both once a screen sets focus", async () => {
    renderShellWithRoute(<FocusingScreen />);
    await waitFor(() => expect(screen.queryByRole("banner")).toBeNull());
    expect(screen.queryByRole("complementary")).toBeNull();
    // The screen itself is untouched — only the shell's chrome went away.
    expect(screen.getByText("the cockpit")).toBeInTheDocument();
  });
});
