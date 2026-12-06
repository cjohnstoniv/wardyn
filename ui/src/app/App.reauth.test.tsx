/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #483 — a session that ends mid-page. Full App mount over a mocked fetch,
// driving the REAL wfetch -> onUnauthorized -> reauth layer wiring. The page
// behind it is a stub screen with a typed-but-unsaved draft, a Save that
// PUTs, and a poll — the three things the dialog must leave alone.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { toast } from "sonner";
import { accountToast, signInGeneration } from "./lib/account-toasts";
import App from "./App";
import { IDENTITY_CHECK_WAIT_MS, identityCheckSettled, SESSION_ENDED_REASON, setToken, wfetch } from "./lib/api/core";
import { REAUTH_BAR, REAUTH_DIALOG, REAUTH_EXTRA } from "./lib/reauth-copy";
import { PROVIDERS_EXTRA } from "./lib/workspace-providers-copy";
import { SHELL } from "./components/wardyn/copy";
import { UNSAVED } from "./lib/unsaved-copy";
import { SESSION_ENDED } from "./lib/session-continuity-copy";
import { setField } from "../test/set-field";
import { FakeBroadcastChannel } from "../test/fake-broadcast-channel";
import { AUTH_CHANNEL, COALESCE_MS, resetAuthSyncForTest } from "./lib/api/auth-sync";

const mockState = vi.hoisted(() => ({ claim: true }));
// The stub's slow person action settles when a test resolves this.
const personAction = vi.hoisted(() => {
  const o = { promise: Promise.resolve(), resolve: () => {}, reset: () => {} };
  o.reset = () => {
    o.promise = new Promise<void>((r) => (o.resolve = r));
  };
  o.reset();
  return o;
});

// One stub for /runs and /admin/providers: a draft, a Save, a poll, and where it is.
vi.mock("./components/screens/runs", async () => {
  const React = await import("react");
  const { useLocation } = await import("react-router-dom");
  const core = await import("./lib/api/core");
  const { usePoll } = await import("./lib/use-poll");
  const { useRegisterUnsaved } = await import("./lib/unsaved-registry");
  const { useWriteDropped } = await import("./lib/use-write-dropped");
  const copy = await import("./lib/reauth-copy");
  const { accountToast, signInGeneration } = await import("./lib/account-toasts");
  function Dropped() {
    const [dropped] = useWriteDropped("note");
    return dropped ? <p>{copy.REAUTH_DIALOG.WRITE_DROPPED}</p> : null;
  }
  function RunsScreen() {
    const [text, setText] = React.useState("");
    const { pathname } = useLocation();
    useRegisterUnsaved("note", text !== "", () => `note: ${text}`);
    usePoll(() => core.wfetch("/stub-poll").catch(() => {}), 1000, false);
    return (
      <div>
        <p>at {pathname}</p>
        <input aria-label="Note" value={text} onChange={(e) => setText(e.target.value)} />
        <button
          type="button"
          onClick={() => void core.wfetch("/stub-save", { method: "PUT", body: "{}", save: "note" }).catch(() => {})}
        >
          Save note
        </button>
        {/* A person-naming action: one that finishes at once, and one that finishes when the test says. */}
        <button type="button" onClick={() => accountToast("success", "Signed dana@example.org out everywhere.", signInGeneration())}>
          Post person toast
        </button>
        <button
          type="button"
          onClick={() => {
            const startedUnder = signInGeneration();
            void personAction.promise.then(() => accountToast("success", "Removed keys for late@example.org.", startedUnder));
          }}
        >
          Start slow person action
        </button>
        {/* A notification the old account posts straight to the shared store, bypassing the helper. */}
        <button type="button" onClick={() => toast.success("Direct notice naming eve@example.org.")}>
          Post direct toast
        </button>
        {/* A write that is not a Save (a background grade, say). */}
        <button type="button" onClick={() => void core.wfetch("/stub-grade", { method: "POST", body: "{}" }).catch(() => {})}>
          Grade note
        </button>
        {mockState.claim && <Dropped />}
      </div>
    );
  }
  return { RunsScreen };
});
vi.mock("./components/screens/providers/providers-screen", async () => {
  const { RunsScreen } = await import("./components/screens/runs");
  return { ProvidersScreen: RunsScreen };
});

const ME = { principal: "cj", method: "token", operator: true, security_operator: true, role: "admin", email: "" };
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

function json(status: number, body: unknown): Response {
  return { ok: status >= 200 && status < 300, status, json: async () => body, text: async () => JSON.stringify(body) } as Response;
}

// The daemon: `dead` 401s every /api/v1 call; `down` refuses the connection;
// /healthz answers regardless, with `sso` deciding the dialog's doors.
// `meFails` 500s GET /me alone: the shell mounts not knowing who is signed in.
const daemon = { dead: false, down: false, sso: false, meFails: false, me: ME as Record<string, unknown> };
const calls: string[] = [];
// Set to hold POST /auth/logout open, so the sign-out round trip can be caught mid-flight.
let heldLogout: Promise<Response> | null = null;
// Set to hold the shell's mount GET /me open (only the first one), so the
// identity is still unresolved when the session lapses.
let heldMe: Promise<Response> | null = null;
// Set to hold the next session probe (GET /runs?limit=1) open.
let heldProbe: Promise<Response> | null = null;
const fetchMock = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
  const u = String(url);
  calls.push(`${init?.method ?? "GET"} ${u}`);
  if (u.includes("/healthz")) return Promise.resolve(json(200, { status: "ok", sso: daemon.sso, token_login: true }));
  if (u.includes("/readyz")) return Promise.resolve(json(200, { status: "ok" }));
  if (heldLogout && u.includes("/auth/logout")) return heldLogout;
  if (heldProbe && u.includes("/runs?limit=1")) {
    const held = heldProbe;
    heldProbe = null;
    return held;
  }
  if (heldMe && u.endsWith("/api/v1/me")) {
    const held = heldMe;
    heldMe = null;
    return held;
  }
  if (daemon.down) return Promise.reject(new TypeError("Failed to fetch"));
  if (daemon.dead) return Promise.resolve(json(401, { error: "unauthorized" }));
  if (u.includes("/setup/status")) return Promise.resolve(json(200, SETUP_STATUS_READY));
  if (u.includes("/me")) return Promise.resolve(daemon.meFails ? json(500, { error: "boom" }) : json(200, daemon.me));
  if (u.includes("/approvals") || u.includes("/runs")) return Promise.resolve(json(200, []));
  return Promise.resolve(json(200, {}));
});
const count = (needle: string) => calls.filter((c) => c.includes(needle)).length;

let user: ReturnType<typeof userEvent.setup>;
const realLocation = window.location;
const assign = vi.fn();

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
  Object.assign(daemon, { dead: false, down: false, sso: false, meFails: false, me: ME });
  mockState.claim = true;
  heldLogout = null;
  heldMe = null;
  heldProbe = null;
  calls.length = 0;
  sessionStorage.setItem("wardyn_admin_token", "good-token");
  vi.stubGlobal("fetch", fetchMock);
  Object.defineProperty(window, "location", { value: { ...realLocation, assign }, configurable: true });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  assign.mockReset();
  sessionStorage.clear();
  Object.defineProperty(window, "location", { value: realLocation, configurable: true });
});

/** Mounted at `path`, typed "hello" into the draft, then the session died
 *  under a Save — the dialog is up over the page. */
async function lapseMidPage(path = "/runs") {
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  );
  setField(await screen.findByLabelText("Note"), "hello");
  daemon.dead = true;
  await user.click(screen.getByRole("button", { name: "Save note" }));
  await screen.findByRole("dialog");
}

async function signInWithToken() {
  daemon.dead = false;
  const dialog = screen.getByRole("dialog");
  setField(within(dialog).getByLabelText("Admin token"), "good-token");
  await user.click(within(dialog).getByRole("button", { name: REAUTH_BAR.CTA }));
}

describe("App — a session that ends mid-page (#483)", () => {
  it("opens the dialog over the page and keeps the tree mounted", async () => {
    await lapseMidPage();
    expect(within(screen.getByRole("dialog")).getByText(REAUTH_DIALOG.TITLE)).toBeInTheDocument();
    expect(screen.getByText(REAUTH_DIALOG.BODY)).toBeInTheDocument();
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
    expect(screen.queryByText(SESSION_ENDED_REASON)).toBeNull();
  });

  it("opens ONE dialog however many requests 401", async () => {
    await lapseMidPage();
    await act(async () => {
      await Promise.allSettled([wfetch("/a"), wfetch("/b", { method: "POST" }), wfetch("/c")]);
    });
    expect(screen.getAllByRole("dialog")).toHaveLength(1);
  });

  it("pauses the page's polls while the dialog is up", async () => {
    await lapseMidPage();
    const before = count("/stub-poll");
    await act(async () => {
      vi.advanceTimersByTime(10_000);
    });
    expect(count("/stub-poll")).toBe(before);
  });

  it("same person back: closes, carries on, never re-sends the refused save, and says so beside Save", async () => {
    await lapseMidPage();
    expect(count("PUT /api/v1/stub-save")).toBe(1);
    await signInWithToken();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
    expect(screen.getByText(REAUTH_DIALOG.WRITE_DROPPED)).toBeInTheDocument();
    await act(async () => {
      vi.advanceTimersByTime(5_000);
    });
    expect(count("PUT /api/v1/stub-save")).toBe(1);
    expect(assign).not.toHaveBeenCalled();
    // …and the polls are running again.
    const before = count("/stub-poll");
    await act(async () => {
      vi.advanceTimersByTime(3_000);
    });
    expect(count("/stub-poll")).toBeGreaterThan(before);
  });

  it("a screen that does not show it inline gets the write-dropped sentence as a toast", async () => {
    mockState.claim = false;
    const warning = vi.spyOn(toast, "warning").mockImplementation(() => "id");
    await lapseMidPage();
    await signInWithToken();
    await waitFor(() => expect(warning).toHaveBeenCalledWith(REAUTH_DIALOG.WRITE_DROPPED));
  });

  it("someone else signs in: the page reloads fresh as them — no dialog, no copy offer", async () => {
    await lapseMidPage("/admin/providers");
    daemon.me = { ...ME, principal: "someone-else" };
    await signInWithToken();
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/admin/providers"));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByLabelText("Note")).toBeNull();
    expect(screen.queryByText(PROVIDERS_EXTRA.CONFLICT_COPY)).toBeNull();
  });

  it("someone else who cannot open this page reloads onto Runs", async () => {
    await lapseMidPage("/admin/providers");
    daemon.me = { ...ME, principal: "someone-else", role: "user", operator: false, security_operator: false };
    await signInWithToken();
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
  });

  it("same person, narrower role: says so, offers the copy, and continues to Runs", async () => {
    await lapseMidPage("/admin/providers");
    daemon.me = { ...ME, role: "user", operator: false, security_operator: false };
    await signInWithToken();
    const dialog = screen.getByRole("dialog");
    expect(await within(dialog).findByText(REAUTH_DIALOG.ROLE_CHANGED_BODY)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: PROVIDERS_EXTRA.CONFLICT_COPY })).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: REAUTH_EXTRA.GO_TO_RUNS }));
    await screen.findByText("at /runs");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(assign).not.toHaveBeenCalled();
  });

  it("a role-change acknowledgement cannot confirm a token change that happened after its identity read", async () => {
    await lapseMidPage("/admin/providers");
    daemon.me = { ...ME, role: "user", operator: false, security_operator: false };
    await signInWithToken();
    const dialog = screen.getByRole("dialog");
    await within(dialog).findByText(REAUTH_DIALOG.ROLE_CHANGED_BODY);
    daemon.me = { ...daemon.me, principal: "someone-else" };
    act(() => setToken("another-current-token"));
    await user.click(within(dialog).getByRole("button", { name: REAUTH_EXTRA.GO_TO_RUNS }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(screen.queryByLabelText("Note")).toBeNull();
    expect(count("PUT /api/v1/stub-save")).toBe(1);
  });

  it("the same person signing back in: the shell takes the whole /me the dialog read", async () => {
    await lapseMidPage();
    // Hidden from the accessibility tree while the dialog is up.
    const header = screen.getByRole("banner", { hidden: true });
    expect(within(header).getByText("cj")).toBeInTheDocument();
    daemon.me = { ...ME, name: "Casey Jones" };
    await signInWithToken();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(assign).not.toHaveBeenCalled();
    expect(await within(header).findByText("Casey Jones")).toBeInTheDocument();
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
  });

  it("Not now: a read-only bar with Copy and Sign in; a later read's 401 keeps the bar, not the dialog", async () => {
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByText(REAUTH_BAR.BODY)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: PROVIDERS_EXTRA.CONFLICT_COPY })).toBeInTheDocument();
    await act(async () => {
      await wfetch("/again").catch(() => {});
    });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByText(REAUTH_BAR.BODY)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: REAUTH_BAR.CTA }));
    await screen.findByRole("dialog");
  });

  it("under the bar a Save sends nothing and asks again", async () => {
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const before = count("PUT /api/v1/stub-save");
    await user.click(screen.getByRole("button", { name: "Save note" }));
    await screen.findByRole("dialog");
    expect(count("PUT /api/v1/stub-save")).toBe(before);
  });

  it("another tab signed in as someone else: the bar's Save submits nothing, and signing in reloads", async () => {
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // The shared cookie / remembered token now answers as B.
    Object.assign(daemon, { dead: false, me: { ...ME, principal: "someone-else" } });
    const puts = count("PUT /api/v1/stub-save");
    await user.click(screen.getByRole("button", { name: "Save note" }));
    await screen.findByRole("dialog");
    expect(count("PUT /api/v1/stub-save")).toBe(puts);
    // A read that answers 200 as B does not resume the page either.
    await act(async () => {
      await wfetch("/runs");
    });
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    await signInWithToken();
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(count("PUT /api/v1/stub-save")).toBe(puts);
  });

  it("a Save clicked while the sign-out is in flight sends nothing", async () => {
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    Object.assign(daemon, { dead: false, me: { ...ME, principal: "someone-else" } });
    let endLogout!: (r: Response) => void;
    heldLogout = new Promise<Response>((r) => (endLogout = r));
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await waitFor(() => expect(count("POST /api/v1/auth/logout")).toBe(1));
    const puts = count("PUT /api/v1/stub-save");
    await user.click(screen.getByRole("button", { name: "Save note" }));
    expect(count("PUT /api/v1/stub-save")).toBe(puts);
    endLogout(json(200, {}));
    await screen.findByText("Admin token", { exact: true });
    expect(count("PUT /api/v1/stub-save")).toBe(puts);
  });

  it("a refused write that was not a Save never claims one was dropped", async () => {
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    setField(await screen.findByLabelText("Note"), "hello");
    daemon.dead = true;
    await user.click(screen.getByRole("button", { name: "Grade note" }));
    await screen.findByRole("dialog");
    const warning = vi.spyOn(toast, "warning").mockImplementation(() => "id");
    await signInWithToken();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.queryByText(REAUTH_DIALOG.WRITE_DROPPED)).toBeNull();
    expect(warning).not.toHaveBeenCalled();
  });

  it("a dropped save is forgotten when its screen goes away — no other screen shows it", async () => {
    const warning = vi.spyOn(toast, "warning").mockImplementation(() => "id");
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getByRole("link", { name: /^Approvals/ }));
    // Leaving a dirty screen asks first (#460); the draft is let go on purpose.
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: UNSAVED.DISCARD }));
    await waitFor(() => expect(screen.queryByLabelText("Note")).toBeNull());
    await user.click(screen.getByRole("button", { name: REAUTH_BAR.CTA }));
    await screen.findByRole("dialog");
    await signInWithToken();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getByRole("link", { name: /^Runs/ }));
    await screen.findByLabelText("Note");
    expect(screen.queryByText(REAUTH_DIALOG.WRITE_DROPPED)).toBeNull();
    expect(warning).not.toHaveBeenCalled();
  });

  it("an outage while signing in is not a sign-out", async () => {
    await lapseMidPage();
    const dialog = screen.getByRole("dialog");
    daemon.down = true;
    setField(within(dialog).getByLabelText("Admin token"), "good-token");
    await user.click(within(dialog).getByRole("button", { name: REAUTH_BAR.CTA }));
    expect(await within(dialog).findByText(REAUTH_DIALOG.UNREACHABLE)).toBeInTheDocument();
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
  });
});

// Owner ruling Q457-12 when the shell never learned who was signed in (/me
// failed at mount): nothing proves whoever signs back in is the same person,
// so it fails closed — a fresh reload, with the write hold kept until then.
describe("App — a lapse on an unknown identity", () => {
  it("signing in reloads fresh, even as the same principal, and no write leaves meanwhile", async () => {
    daemon.meFails = true;
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByText(SHELL.UNKNOWN_BODY);
    daemon.dead = true;
    await act(async () => {
      await wfetch("/lapse").catch(() => {});
    });
    await screen.findByRole("dialog");
    daemon.meFails = false;
    await signInWithToken();
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    await act(async () => {
      await expect(wfetch("/stub-save", { method: "PUT", body: "{}" })).rejects.toMatchObject({ status: 401 });
    });
    expect(count("PUT /api/v1/stub-save")).toBe(0);
  });

  // H2: the reload is a real navigation, and before the mount /me settles no
  // route has normalised the pathname yet — a protocol-relative `//host`
  // must never become the reload target.
  it("a reload never leaves the origin, even from a //host pathname", async () => {
    heldMe = new Promise<Response>(() => {});
    render(
      <MemoryRouter initialEntries={["//evil.com"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByRole("banner");
    daemon.dead = true;
    await act(async () => {
      await wfetch("/lapse").catch(() => {});
    });
    await screen.findByRole("dialog");
    await signInWithToken();
    await waitFor(() => expect(assign).toHaveBeenCalled());
    expect(assign.mock.calls).toEqual([["/runs"]]);
  });
});

describe("App — the SSO door in the dialog (#483)", () => {
  // On an SSO install the admin token is the Admin view's only
  // (console-view.tsx viewAccess), so the page lives under /admin.
  beforeEach(() => {
    daemon.sso = true;
  });

  it("a blocked popup offers the sign-in page in a new tab", async () => {
    vi.spyOn(window, "open").mockReturnValue(null);
    await lapseMidPage("/admin/runs");
    const dialog = screen.getByRole("dialog");
    await user.click(await within(dialog).findByRole("button", { name: "Sign in with SSO" }));
    expect(await within(dialog).findByText(REAUTH_DIALOG.POPUP_BLOCKED)).toBeInTheDocument();
    const link = within(dialog).getByRole("link", { name: REAUTH_DIALOG.POPUP_FALLBACK });
    expect(link).toHaveAttribute("href", "/auth/login");
    expect(link).toHaveAttribute("target", "_blank");
  });

  it("a popup closed before signing in says so", async () => {
    const popup = { closed: false, opener: {} as unknown, location: { href: "" }, close: vi.fn() };
    const open = vi.spyOn(window, "open").mockReturnValue(popup as unknown as Window);
    await lapseMidPage("/admin/runs");
    const dialog = screen.getByRole("dialog");
    await user.click(await within(dialog).findByRole("button", { name: "Sign in with SSO" }));
    expect(open).toHaveBeenCalledWith("about:blank", expect.any(String), expect.any(String));
    expect(popup.opener).toBeNull();
    expect(popup.location.href).toBe("/auth/login");
    expect(await within(dialog).findByText(REAUTH_DIALOG.WAITING)).toBeInTheDocument();
    popup.closed = true;
    await act(async () => {
      vi.advanceTimersByTime(1_600);
    });
    expect(await within(dialog).findByText(REAUTH_DIALOG.CLOSED_WITHOUT)).toBeInTheDocument();
  });

  it("signing in through the popup closes it and carries on — writing nothing to browser storage", async () => {
    const popup = { closed: false, opener: {} as unknown, location: { href: "" }, close: vi.fn() };
    vi.spyOn(window, "open").mockReturnValue(popup as unknown as Window);
    const setItem = vi.spyOn(Storage.prototype, "setItem");
    await lapseMidPage("/admin/runs");
    await user.click(await within(screen.getByRole("dialog")).findByRole("button", { name: "Sign in with SSO" }));
    daemon.dead = false;
    await act(async () => {
      vi.advanceTimersByTime(1_600);
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(popup.close).toHaveBeenCalled();
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
    // The theme toggle's own preference is the one write the console makes on
    // mount; nothing about the page, its draft or the lapse may follow it.
    expect(setItem.mock.calls.filter(([key]) => key !== "wardyn-theme")).toEqual([]);
  });
});

describe("App — a deliberate sign-out (#483)", () => {
  it("shows no notice and no dialog, even when the logout itself 401s", async () => {
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByLabelText("Note");
    const header = screen.getByRole("banner");
    await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
    daemon.dead = true;
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByText(SESSION_ENDED_REASON)).toBeNull();
  });

  // #2100, M12: signing out ends the Wardyn session only; an SSO person is told, on the sign-in screen,
  // to leave the work account too, once the server has confirmed the sign-out.
  describe("notifications that name a person", () => {
    async function openConsole() {
      personAction.reset();
      render(
        <MemoryRouter initialEntries={["/runs"]}>
          <App />
        </MemoryRouter>,
      );
      await screen.findByLabelText("Note");
      const header = screen.getByRole("banner");
      await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
      return header;
    }
    async function signOutFrom(header: HTMLElement) {
      const headerButtons = within(header).getAllByRole("button");
      await user.click(headerButtons[headerButtons.length - 1]);
      await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
      await screen.findByText("Admin token", { exact: true });
    }

    it("a displayed person notification is gone on the signed-out screen", async () => {
      const header = await openConsole();
      await user.click(screen.getByRole("button", { name: "Post person toast" }));
      await screen.findByText("Signed dana@example.org out everywhere.");
      await signOutFrom(header);
      await waitFor(() => expect(screen.queryByText("Signed dana@example.org out everywhere.")).toBeNull());
    });

    it("an action that finishes after the sign-out posts nothing", async () => {
      const header = await openConsole();
      await user.click(screen.getByRole("button", { name: "Start slow person action" }));
      await signOutFrom(header);
      await act(async () => {
        personAction.resolve();
        await Promise.resolve();
      });
      await act(async () => {
        vi.advanceTimersByTime(500);
      });
      expect(screen.queryByText("Removed keys for late@example.org.")).toBeNull();
    });

    // The old account's screen is still on and interactive while the logout is out, so what it starts then
    // samples the current generation: nothing it posts may show, then or on the gate.
    describe("while the logout is still out", () => {
      async function startSignOut(header: HTMLElement) {
        let endLogout!: (r: Response) => void;
        heldLogout = new Promise<Response>((r) => (endLogout = r));
        const headerButtons = within(header).getAllByRole("button");
        await user.click(headerButtons[headerButtons.length - 1]);
        await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
        await waitFor(() => expect(count("POST /api/v1/auth/logout")).toBe(1));
        return endLogout;
      }

      it("an action started in that window posts nothing, in it or after the gate is up, and nothing from the old account is on the gate", async () => {
        const header = await openConsole();
        await user.click(screen.getByRole("button", { name: "Post direct toast" }));
        await screen.findByText("Direct notice naming eve@example.org.");
        const endLogout = await startSignOut(header);
        await user.click(screen.getByRole("button", { name: "Post person toast" }));
        // Started while the logout is out: it takes the generation as it stands in that window.
        await user.click(screen.getByRole("button", { name: "Start slow person action" }));
        expect(screen.queryByText("Signed dana@example.org out everywhere.")).toBeNull();
        endLogout(json(200, {}));
        await screen.findByText("Admin token", { exact: true });
        // Its answer lands only now, with the gate up and the sign-out over.
        await act(async () => {
          personAction.resolve();
          await Promise.resolve();
        });
        await act(async () => {
          vi.advanceTimersByTime(500);
        });
        for (const text of ["Direct notice naming eve@example.org.", "Signed dana@example.org out everywhere.", "Removed keys for late@example.org."]) {
          await waitFor(() => expect(screen.queryByText(text)).toBeNull());
        }
      });

      it("a person notification posts again once the next person has signed in", async () => {
        const header = await openConsole();
        const endLogout = await startSignOut(header);
        endLogout(json(200, {}));
        await screen.findByText("Admin token", { exact: true });
        setField(screen.getByLabelText("Admin token"), "good-token");
        await user.click(screen.getByRole("button", { name: "Sign in" }));
        await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
        accountToast("success", "Next sign-in notice.", signInGeneration());
        expect(await screen.findByText("Next sign-in notice.")).toBeInTheDocument();
      });
    });

    it("the sign-out failure notice, which names no one, still shows on the gate", async () => {
      const header = await openConsole();
      await user.click(screen.getByRole("button", { name: "Post person toast" }));
      await screen.findByText("Signed dana@example.org out everywhere.");
      daemon.dead = true;
      await signOutFrom(header);
      expect((await screen.findAllByText(SHELL.SIGN_OUT_FAILED_TITLE)).length).toBeGreaterThan(0);
      await waitFor(() => expect(screen.queryByText("Signed dana@example.org out everywhere.")).toBeNull());
    });
  });

  describe("the identity-provider reminder", () => {
    async function signOut(over: Partial<typeof ME> = {}) {
      daemon.me = { ...ME, ...over };
      render(
        <MemoryRouter initialEntries={["/runs"]}>
          <App />
        </MemoryRouter>,
      );
      await screen.findByLabelText("Note");
      const header = screen.getByRole("banner");
      await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
      const headerButtons = within(header).getAllByRole("button");
      await user.click(headerButtons[headerButtons.length - 1]);
      await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
      await screen.findByText("Admin token", { exact: true });
    }

    it("an SSO sign-out says on the sign-in screen to sign out of the work account too", async () => {
      await signOut({ method: "sso" });
      expect(screen.getByText(SESSION_ENDED.OWN)).toBeInTheDocument();
      expect(screen.getByText(SESSION_ENDED.OWN_SHARED)).toBeInTheDocument();
    });

    it("an admin-token sign-out says nothing about a work account", async () => {
      await signOut();
      expect(screen.queryByText(SESSION_ENDED.OWN)).toBeNull();
      expect(screen.queryByText(SESSION_ENDED.OWN_SHARED)).toBeNull();
    });

    it("an SSO sign-out the server did not confirm shows the failure, not the reminder", async () => {
      const error = vi.spyOn(toast, "error").mockImplementation(() => "id");
      daemon.me = { ...ME, method: "sso" };
      render(
        <MemoryRouter initialEntries={["/runs"]}>
          <App />
        </MemoryRouter>,
      );
      await screen.findByLabelText("Note");
      const header = screen.getByRole("banner");
      await waitFor(() => expect(within(header).getByText("cj")).toBeInTheDocument());
      daemon.dead = true;
      const headerButtons = within(header).getAllByRole("button");
      await user.click(headerButtons[headerButtons.length - 1]);
      await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
      await screen.findByText("Admin token", { exact: true });
      expect(error).toHaveBeenCalledWith(SHELL.SIGN_OUT_FAILED_TITLE, expect.anything());
      expect(screen.queryByText(SESSION_ENDED.OWN)).toBeNull();
    });
  });

  it("a read that 401s while the logout is still in flight opens no dialog", async () => {
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByLabelText("Note");
    let endLogout!: (r: Response) => void;
    heldLogout = new Promise<Response>((r) => (endLogout = r));
    const headerButtons = within(screen.getByRole("banner")).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await waitFor(() => expect(count("POST /api/v1/auth/logout")).toBe(1));
    daemon.dead = true;
    await act(async () => {
      await wfetch("/in-flight-read").catch(() => {});
    });
    await expect(screen.findByRole("dialog", undefined, { timeout: 1000 })).rejects.toThrow();
    endLogout(json(200, {}));
    await screen.findByText("Admin token", { exact: true });
  });
});

// DR-0020 / DR-0007: the other tabs of this browser. What they announce is only a prompt to ask /me again.
describe("App — the other tabs of this browser (DR-0020)", () => {
  let seq = 0;
  const fromAnotherTab = async (kind: "changed" | "signed_out") => {
    FakeBroadcastChannel.deliver(AUTH_CHANNEL, { v: 1, tab: "other-tab", seq: ++seq, at: Date.now(), kind });
    await act(async () => {
      vi.advanceTimersByTime(COALESCE_MS + 1);
    });
  };
  const posted = () => FakeBroadcastChannel.posted.map((p) => (p.data as { kind: string }).kind);

  beforeEach(() => {
    vi.stubGlobal("BroadcastChannel", FakeBroadcastChannel);
    FakeBroadcastChannel.reset();
    resetAuthSyncForTest();
    seq = 0;
  });
  afterEach(() => {
    // A write held for an identity check must not outlive the test that held it.
    identityCheckSettled();
    resetAuthSyncForTest();
  });

  async function mountWithDraft() {
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    setField(await screen.findByLabelText("Note"), "hello");
  }

  it("signed out in another tab: this tab asks, says so, keeps the draft and sends nothing", async () => {
    await mountWithDraft();
    daemon.dead = true;
    await fromAnotherTab("signed_out");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(REAUTH_EXTRA.SIGNED_OUT_ELSEWHERE)).toBeInTheDocument();
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
    await user.click(within(dialog).getByRole("button", { name: "Not now" }));
    await user.click(screen.getByRole("button", { name: "Save note" }));
    expect(count("PUT /api/v1/stub-save")).toBe(0);
  });

  // M12 (#1995): the sign-in screen names another tab's sign-out; this tab's own stays what it was.
  async function signOutHere(over: Record<string, unknown> = {}) {
    daemon.me = { ...ME, ...over };
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByLabelText("Note");
    const headerButtons = within(screen.getByRole("banner")).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });
  }

  it("the sign-in screen says so when another tab signs out", async () => {
    await signOutHere();
    daemon.dead = true;
    await fromAnotherTab("signed_out");
    expect(await screen.findByText(SESSION_ENDED.ELSEWHERE)).toBeInTheDocument();
  });

  it("neg: another tab's sign-out does not replace this tab's own sign-out notice", async () => {
    await signOutHere({ method: "sso" });
    daemon.dead = true;
    await fromAnotherTab("signed_out");
    await act(async () => {});
    expect(screen.getByText(SESSION_ENDED.OWN)).toBeInTheDocument();
    expect(screen.queryByText(SESSION_ENDED.ELSEWHERE)).toBeNull();
  });

  it("a sign-out heard in an earlier lapse is forgotten once that lapse ends", async () => {
    await mountWithDraft();
    daemon.dead = true;
    await fromAnotherTab("signed_out");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(REAUTH_EXTRA.SIGNED_OUT_ELSEWHERE)).toBeInTheDocument();
    await signInWithToken();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // This tab's own session ends a moment later: that is not the other tab's sign-out.
    daemon.dead = true;
    await user.click(screen.getByRole("button", { name: "Save note" }));
    const again = await screen.findByRole("dialog");
    expect(within(again).queryByText(REAUTH_EXTRA.SIGNED_OUT_ELSEWHERE)).toBeNull();
    expect(within(again).getByText(REAUTH_DIALOG.BODY)).toBeInTheDocument();
  });

  it("a lapse that was not another tab's sign-out keeps the ordinary sentence", async () => {
    await lapseMidPage();
    expect(within(screen.getByRole("dialog")).queryByText(REAUTH_EXTRA.SIGNED_OUT_ELSEWHERE)).toBeNull();
    expect(within(screen.getByRole("dialog")).getByText(REAUTH_DIALOG.BODY)).toBeInTheDocument();
  });

  it("the same person signed back in elsewhere: the dialog closes at once, with no token typed here", async () => {
    await lapseMidPage();
    daemon.dead = false;
    await fromAnotherTab("changed");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
    expect(assign).not.toHaveBeenCalled();
  });

  it("someone else signed in elsewhere: the read-only bar's tab reloads as them and sends nothing as them", async () => {
    await lapseMidPage();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Not now" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    Object.assign(daemon, { dead: false, me: { ...ME, principal: "someone-else" } });
    const puts = count("PUT /api/v1/stub-save");
    await fromAnotherTab("changed");
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(count("PUT /api/v1/stub-save")).toBe(puts);
  });

  it("a signed-in tab hearing a sign-in elsewhere as someone else reloads as them", async () => {
    await mountWithDraft();
    daemon.me = { ...ME, principal: "someone-else" };
    await fromAnotherTab("changed");
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
  });

  it("a Save pressed while the identity check is out sends nothing as the person who just signed in", async () => {
    await mountWithDraft();
    let answer!: (r: Response) => void;
    heldMe = new Promise<Response>((r) => (answer = r));
    daemon.me = { ...ME, principal: "someone-else" };
    await fromAnotherTab("changed");
    await user.click(screen.getByRole("button", { name: "Save note" }));
    expect(count("PUT /api/v1/stub-save")).toBe(0);
    answer(json(200, daemon.me));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    await act(async () => {
      vi.advanceTimersByTime(500);
    });
    expect(count("PUT /api/v1/stub-save")).toBe(0);
  });

  it("a check that never answers refuses the Save at the bound and asks to sign in, draft kept", async () => {
    await mountWithDraft();
    daemon.meFails = true;
    await fromAnotherTab("changed");
    await user.click(screen.getByRole("button", { name: "Save note" }));
    await act(async () => {
      vi.advanceTimersByTime(IDENTITY_CHECK_WAIT_MS + 100);
    });
    await screen.findByRole("dialog");
    expect(count("PUT /api/v1/stub-save")).toBe(0);
    expect(screen.getByLabelText("Note")).toHaveValue("hello");
  });

  it("a tab on the sign-in screen enters the console when another tab signed in", async () => {
    sessionStorage.clear();
    daemon.dead = true;
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByText("Admin token", { exact: true });
    daemon.dead = false;
    await fromAnotherTab("changed");
    expect(await screen.findByLabelText("Note")).toBeInTheDocument();
  });

  // #3368: a focus probe that is already in flight when another tab announces its sign-in was sent before that
  // sign-in, so it answers 401. The announcement still has to start its own probe.
  it("another tab's sign-in is heard while a focus probe is in flight", async () => {
    sessionStorage.clear();
    daemon.dead = true;
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <App />
      </MemoryRouter>,
    );
    await screen.findByText("Admin token", { exact: true });
    let answerStale!: (r: Response) => void;
    heldProbe = new Promise<Response>((resolve) => (answerStale = resolve));
    await act(async () => {
      window.dispatchEvent(new Event("focus"));
    });
    daemon.dead = false;
    await fromAnotherTab("changed");
    expect(await screen.findByLabelText("Note")).toBeInTheDocument();
    // The probe sent before the other tab signed in answers 401 late. It is nobody's to act on: no "session ended" dialog.
    answerStale(json(401, { error: "unauthorized" }));
    for (let i = 0; i < 30; i++) {
      await act(async () => {
        await Promise.resolve();
      });
    }
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByLabelText("Note")).toBeInTheDocument();
  });

  // #2489: the tab that signed out deliberately is a signed-out tab like any other once it shows the gate.
  // A fresh page: nothing the person who signed out here started runs on into the console of whoever signed in.
  it("a tab that signed out itself loads a fresh console when another tab signs in", async () => {
    await mountWithDraft();
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });
    await fromAnotherTab("changed");
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(screen.queryByLabelText("Note")).toBeNull();
  });

  // The deliberate-sign-out hold is per sign-out: entering again through another tab's sign-in (a fresh page, mounted
  // again here) and signing out a second time holds focus out again, and the second return works the same way.
  it("a second deliberate sign-out after re-entering through another tab is held and heard the same way", async () => {
    await mountWithDraft();
    const signOut = async () => {
      const headerButtons = within(screen.getByRole("banner")).getAllByRole("button");
      await user.click(headerButtons[headerButtons.length - 1]);
      await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
      await screen.findByText("Admin token", { exact: true });
    };
    await signOut();
    await fromAnotherTab("changed");
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    cleanup();
    assign.mockReset();
    await mountWithDraft();

    await signOut();
    act(() => void window.dispatchEvent(new Event("focus")));
    await act(async () => {
      vi.advanceTimersByTime(3000);
    });
    expect(screen.getByText("Admin token", { exact: true })).toBeInTheDocument();
    expect(assign).not.toHaveBeenCalled();
    await fromAnotherTab("changed");
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
  });

  it("announces this tab's own sign-out and sign-in to the others", async () => {
    await mountWithDraft();
    const header = screen.getByRole("banner");
    const headerButtons = within(header).getAllByRole("button");
    await user.click(headerButtons[headerButtons.length - 1]);
    await user.click(within(await screen.findByRole("menu")).getByText("Sign out"));
    await screen.findByText("Admin token", { exact: true });
    expect(posted()).toContain("signed_out");
    setField(screen.getByLabelText("Admin token"), "good-token");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("/runs"));
    expect(posted().at(-1)).toBe("changed");
  });
});
