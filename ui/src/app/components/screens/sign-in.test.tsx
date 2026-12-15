/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, afterEach } from "vitest";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ThemeProvider } from "../wardyn/theme-provider";
import { getToken } from "../../lib/api/core";

// The server-side OIDC flow (GET /auth/login) ships whenever WARDYN_OIDC_* is
// set, and its session cookie authenticates the whole API — but the console used
// to hard-disable the SSO button, so an OIDC-only deployment (no admin token) had
// NO way in. The button must follow /healthz's `sso`, never a hard-coded stance.
const healthMock = vi.fn();
vi.mock("../../lib/api/health", () => ({
  health: { health: (...a: unknown[]) => healthMock(...a) },
}));

import { SignIn } from "./sign-in";
import { SIGNIN } from "../../lib/sign-in-copy";
import { STATES } from "../wardyn/states";
import { SESSION_ENDED_REASON } from "../../lib/api/core";
import { noticeView, SESSION_ENDED } from "../../lib/session-continuity-copy";

function renderSignIn() {
  return render(
    <ThemeProvider>
      <SignIn onSignIn={() => {}} />
    </ThemeProvider>,
  );
}

// #457 (docs/design/signin-first-contact-canon.md, states 1-2): before
// /healthz has answered even once, the screen makes no claim about which
// doors exist — no token field, no SSO control, just an honest "checking"
// row. After three unanswered reads it says the checking is still going.
describe("SignIn — checking state before any answer (#457)", () => {
  it("shows only the checking row — no token field, no SSO control, no claim either way", async () => {
    // ticket: Q457-1
    healthMock.mockResolvedValue({}); // never answers
    renderSignIn();
    expect(await screen.findByText(SIGNIN.CHECKING)).toBeInTheDocument();
    expect(screen.queryByText(SIGNIN.STILL_CHECKING)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/admin token/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /sign in with sso/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /sign in with sso/i })).not.toBeInTheDocument();
  });

  it("adds the still-checking line only after three unanswered reads, not before", async () => {
    // ticket: Q457-2
    vi.useFakeTimers();
    try {
      healthMock.mockReset();
      healthMock.mockResolvedValue({}); // never answers
      renderSignIn();

      // Read #1 (mount).
      await act(async () => void (await vi.advanceTimersByTimeAsync(0)));
      expect(screen.getByText(SIGNIN.CHECKING)).toBeInTheDocument();
      expect(screen.queryByText(SIGNIN.STILL_CHECKING)).not.toBeInTheDocument();

      // Read #2.
      await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
      expect(screen.queryByText(SIGNIN.STILL_CHECKING)).not.toBeInTheDocument();

      // Read #3 — the still-checking line appears, and not before.
      await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
      expect(screen.getByText(SIGNIN.STILL_CHECKING)).toBeInTheDocument();
      expect(screen.queryByText(SIGNIN.CHECKING)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("a real answer ends the checking state and renders the doors it names", async () => {
    healthMock.mockResolvedValue({ status: "ok", sso: true });
    renderSignIn();
    await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.queryByText(SIGNIN.CHECKING)).not.toBeInTheDocument();
    expect(screen.queryByText(SIGNIN.STILL_CHECKING)).not.toBeInTheDocument();
  });
});

describe("SignIn — SSO entry point", () => {
  it("links to /auth/login when the control plane reports OIDC configured", async () => {
    healthMock.mockResolvedValue({ sso: true });
    renderSignIn();
    const link = await screen.findByRole("link", { name: /sign in with sso/i });
    expect(link).toHaveAttribute("href", "/auth/login");
  });

  // #2099: off the console root the SSO link names the page the person asked for, so the sign-in
  // returns there; the server checks it again (internal/auth/oidc/return_to.go).
  it("asks the sign-in to return to the page the person was on", async () => {
    healthMock.mockResolvedValue({ sso: true });
    window.history.pushState({}, "", "/runs/abc?tab=logs");
    try {
      renderSignIn();
      const link = await screen.findByRole("link", { name: /sign in with sso/i });
      expect(link).toHaveAttribute("href", "/auth/login?return_to=%2Fruns%2Fabc%3Ftab%3Dlogs");
    } finally {
      window.history.pushState({}, "", "/");
    }
  });

  // #457: SIGNIN.ROLE_SOURCE (the "comes from your SSO role assignment"
  // caveat) is REMOVED everywhere, not just conditionally hidden — no cell
  // renders it any more, combined deployment included.
  it("#457: renders no role-source caveat under the SSO button, even with SSO and the token form both configured", async () => {
    healthMock.mockResolvedValue({ sso: true, sso_only: false, token_login: true });
    renderSignIn();
    await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.queryByText(/SSO role assignment/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/admin, security admin or member/i)).not.toBeInTheDocument();
  });

  // #457: a disabled "Sign in with SSO" stub (and its WARDYN_OIDC_* title)
  // used to render whenever OIDC wasn't configured — now nothing renders at
  // all: no disabled button, no "isn't configured" sentence naming a chart
  // value this reader cannot reach.
  it("#457: renders no SSO control at all when OIDC is not configured — no disabled stub", async () => {
    healthMock.mockResolvedValue({ status: "ok", sso: false });
    renderSignIn();
    await screen.findByLabelText(/admin token/i);
    expect(screen.queryByRole("button", { name: /sign in with sso/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /sign in with sso/i })).not.toBeInTheDocument();
  });

  // R4/F027: health() resolves the EMPTY object for a network error or ANY
  // non-2xx, and the gate read it ONCE on mount. So a daemon that was still
  // starting — the single likeliest moment for a human to be sitting on this
  // screen — made an SSO-ONLY deployment render a bare admin-token field and no
  // way in, permanently, because nothing ever asked again. "Couldn't ask" is not
  // "not configured": the gate keeps the last known answer and re-asks.
  it("an outage does not turn the SSO button off — the gate re-asks and it comes back", async () => {
    vi.useFakeTimers();
    try {
      // First answer is the outage shape, then the daemon comes up.
      healthMock.mockReset();
      healthMock.mockResolvedValueOnce({}).mockResolvedValue({ status: "ok", sso: true });
      renderSignIn();
      // The outage answer has landed and taught the gate nothing — no link, and
      // (this is the point) no permanent "not configured" verdict either.
      await act(async () => void (await vi.advanceTimersByTimeAsync(0)));
      expect(healthMock).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole("link", { name: /sign in with sso/i })).not.toBeInTheDocument();

      await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
      await vi.waitFor(() =>
        expect(screen.getByRole("link", { name: /sign in with sso/i })).toHaveAttribute(
          "href",
          "/auth/login",
        ),
      );
    } finally {
      vi.useRealTimers();
    }
  });

  // The other half of the same rule: a LATER outage must not retract an answer
  // the daemon already gave. Losing the SSO link mid-outage is the same dead end
  // as never rendering it.
  it("a later outage does not retract an SSO answer the daemon already gave", async () => {
    vi.useFakeTimers();
    try {
      healthMock.mockReset();
      healthMock.mockResolvedValueOnce({ status: "ok", sso: true }).mockResolvedValue({});
      renderSignIn();
      await vi.waitFor(() =>
        expect(screen.getByRole("link", { name: /sign in with sso/i })).toBeInTheDocument(),
      );
      await act(async () => void (await vi.advanceTimersByTimeAsync(30_000)));
      expect(healthMock.mock.calls.length).toBeGreaterThan(1);
      expect(screen.getByRole("link", { name: /sign in with sso/i })).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// /healthz sso_provider: "microsoft" (an Entra ID issuer) words the SSO button
// "Sign in with Microsoft" with a helper line; every other IdP keeps the generic
// button. No logo: the icon is a generic aria-hidden glyph.
describe("SignIn — SSO button wording by provider", () => {
  it("microsoft: the button reads 'Sign in with Microsoft' with the helper line under it", async () => {
    healthMock.mockReset();
    healthMock.mockResolvedValue({ status: "ok", sso: true, sso_provider: "microsoft" });
    renderSignIn();
    const link = await screen.findByRole("link", { name: SIGNIN.SSO_MICROSOFT });
    expect(link).toHaveAttribute("href", "/auth/login");
    expect(link.querySelector("svg")).toHaveAttribute("aria-hidden", "true");
    expect(link.querySelector("img")).toBeNull();
    expect(link.className).toContain("h-[41px]");
    expect(screen.getByText("Use your work or school account")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /sign in with sso/i })).not.toBeInTheDocument();
  });

  it("both doors: SSO button, helper line, 'or' divider, then the token form (the approved mock's order)", async () => {
    healthMock.mockReset();
    healthMock.mockResolvedValue({ status: "ok", sso: true, sso_provider: "microsoft", token_login: true });
    renderSignIn();
    const link = await screen.findByRole("link", { name: SIGNIN.SSO_MICROSOFT });
    const hint = screen.getByText(SIGNIN.SSO_MICROSOFT_HINT);
    const divider = screen.getByText("or");
    const field = screen.getByLabelText(/admin token/i);
    const before = (a: Node, b: Node) => !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
    expect(before(link, hint)).toBe(true);
    expect(before(hint, divider)).toBe(true);
    expect(before(divider, field)).toBe(true);
  });

  it("any other provider keeps 'Sign in with SSO' and no helper line", async () => {
    healthMock.mockReset();
    healthMock.mockResolvedValue({ status: "ok", sso: true, sso_provider: "" });
    renderSignIn();
    await screen.findByRole("link", { name: "Sign in with SSO" });
    expect(screen.queryByText(SIGNIN.SSO_MICROSOFT_HINT)).not.toBeInTheDocument();
  });

  it("an outage keeps the last known provider", async () => {
    vi.useFakeTimers();
    try {
      healthMock.mockReset();
      healthMock
        .mockResolvedValueOnce({ status: "ok", sso: true, sso_provider: "microsoft" })
        .mockResolvedValue({});
      renderSignIn();
      await vi.waitFor(() =>
        expect(screen.getByRole("link", { name: SIGNIN.SSO_MICROSOFT })).toBeInTheDocument(),
      );
      await act(async () => void (await vi.advanceTimersByTimeAsync(30_000)));
      expect(healthMock.mock.calls.length).toBeGreaterThan(1);
      expect(screen.getByRole("link", { name: SIGNIN.SSO_MICROSOFT })).toBeInTheDocument();
      expect(screen.getByText(SIGNIN.SSO_MICROSOFT_HINT)).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// #378/#379: the sign-in screen reads /healthz's new token_login/sso_only bits
// and renders only what can work, in every combination the posture can report.
describe("SignIn — renders only what the posture says can work (#378/#379)", () => {
  it("SSO-only: one 'Sign in with SSO' button, no admin-token field, no role-source caveat", async () => {
    healthMock.mockResolvedValue({ sso: true, sso_only: true, token_login: false });
    renderSignIn();
    await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.queryByLabelText(/admin token/i)).not.toBeInTheDocument();
    expect(
      screen.queryByText(/comes from your SSO role assignment/i),
    ).not.toBeInTheDocument();
  });

  // #457: the role-source caveat is gone from this cell too now — SIGNIN.ROLE_SOURCE
  // is removed everywhere, not conditional on sso_only any more.
  it("token + SSO both configured (today's combined deployment): both doors render, no role-source caveat", async () => {
    healthMock.mockResolvedValue({ sso: true, sso_only: false, token_login: true });
    renderSignIn();
    await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.getByLabelText(/admin token/i)).toBeInTheDocument();
    expect(
      screen.queryByText(/comes from your SSO role assignment/i),
    ).not.toBeInTheDocument();
  });

  // #457 state 5: both doors — token form, an "OR" divider, and the SSO
  // link, with the token form's submit as the ONE primary (teal) button.
  it("#457: both doors show the OR divider, and only the token submit is the primary button", async () => {
    healthMock.mockResolvedValue({ sso: true, sso_only: false, token_login: true });
    renderSignIn();
    const ssoLink = await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.getByText("or")).toBeInTheDocument();
    const submit = screen.getByRole("button", { name: "Sign in" });
    expect(submit.className).toContain("bg-primary");
    expect(ssoLink.className).not.toContain("bg-primary");
  });

  it("both bits false keeps the admin-token form (nothing says sign-in is unavailable), no SSO control at all", async () => {
    healthMock.mockResolvedValue({ sso: false, sso_only: false, token_login: false });
    renderSignIn();
    expect(await screen.findByLabelText(/admin token/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /sign in with sso/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /sign in with sso/i })).not.toBeInTheDocument();
  });

  it("local-mode cell: an older/local daemon reporting no posture bits keeps today's form, no SSO control", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    expect(await screen.findByLabelText(/admin token/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /sign in with sso/i })).not.toBeInTheDocument();
  });

  // The one cell that actually CHANGES behavior for an install that already
  // exists: an ordinary OIDC deployment with no admin token configured (or
  // member mode — either way token_login is false while sso stays true).
  // Before #378/#379 this rendered the admin-token field regardless, so
  // every submission there was refused with "admin token not configured".
  it("OIDC configured with no usable token (token_login false, sso_only false): the admin-token field disappears", async () => {
    healthMock.mockResolvedValue({ sso: true, sso_only: false, token_login: false });
    renderSignIn();
    await screen.findByRole("link", { name: /sign in with sso/i });
    expect(screen.queryByLabelText(/admin token/i)).not.toBeInTheDocument();
  });

  // R4/F027's failure shape, replayed for the two new bits: health() resolves
  // the EMPTY object on a network error or any non-2xx, and the gate must
  // leave its LAST KNOWN state alone rather than read "no answer" as "nothing
  // works". #457: while the daemon has NEVER answered, the honest read is the
  // checking state (below), not a guessed-at form — this pins the OTHER half:
  // once a real answer has landed, a LATER failed read must not blank it out.
  it("a failed /healthz AFTER a real answer does not hide the admin-token form or misreport the posture", async () => {
    vi.useFakeTimers();
    try {
      healthMock.mockReset();
      healthMock.mockResolvedValueOnce({ status: "ok" }).mockResolvedValue({});
      renderSignIn();
      await act(async () => void (await vi.advanceTimersByTimeAsync(0)));
      expect(screen.getByLabelText(/admin token/i)).toBeInTheDocument();

      // A later read that comes back empty (outage) must not blank the form
      // the daemon already answered for.
      await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
      expect(screen.getByLabelText(/admin token/i)).toBeInTheDocument();
      expect(screen.queryByRole("button", { name: /sign in with sso/i })).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

// #212 (design/first-contact-prototype): the sign-in screen used to
// advertise a working demo credential (`demo-admin-token`, in both the
// placeholder and the hint) and named the env var it reads
// (WARDYN_ADMIN_TOKEN) — internals a reader who has not authenticated has no
// business seeing. The hint now says what belongs in the field and where the
// person saw it, with neither the env var name nor the compose token.
describe("SignIn — the token field advertises no working credential or env var (#212)", () => {
  it("the hint says what belongs in the field and where it came from, naming no env var and no demo token", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    expect(await screen.findByText(SIGNIN.TOKEN_HINT)).toBeInTheDocument();
    expect(screen.queryByText(/WARDYN_ADMIN_TOKEN/)).not.toBeInTheDocument();
    expect(screen.queryByText(/demo-admin-token/)).not.toBeInTheDocument();
  });

  it("the token input's placeholder carries no working demo credential", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    const input = await screen.findByLabelText(/admin token/i);
    expect(input).not.toHaveAttribute("placeholder", "demo-admin-token");
    expect(input.getAttribute("placeholder") ?? "").toBe("");
  });
});

// #2854: the label's text was a bare text node plus a span, i.e. two flex items
// that wrapped as two side-by-side columns.
describe("SignIn — the Remember label reads as one sentence", () => {
  it("is one text element beside the checkbox", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    const box = await screen.findByRole("checkbox", { name: "Remember on this device" });
    const label = box.closest("label")!;
    // The checkbox, then ONE text element (a bare text node beside a span wrapped as two columns).
    expect(label.lastElementChild).toHaveTextContent(
      "Remember on this device (keeps the token after the browser closes)",
    );
  });
});

// Every submitToken failure used to collapse to probeAuth's plain
// boolean, so a daemon 5xx and an unreachable control plane both rendered the
// SAME "That admin token was rejected" copy as an actually-bad token — and
// cleared a token that may have been perfectly valid.
describe("SignIn — submitToken tells a rejected token apart from a reachability failure", () => {
  afterEach(() => vi.unstubAllGlobals());

  async function submit(token = "sometoken") {
    sessionStorage.clear();
    localStorage.clear();
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    await userEvent.type(await screen.findByLabelText(/admin token/i), token);
    await userEvent.click(screen.getByRole("button", { name: "Sign in" }));
  }

  it("a real 401 shows the rejected-token copy and clears the stored token", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { status: 401, statusText: "Unauthorized" })),
    );
    await submit();
    expect(await screen.findByText(/that admin token was rejected/i)).toBeInTheDocument();
    expect(getToken()).toBeNull();
  });

  it("a 500 from a live daemon shows the server's OWN message, not the rejected-token copy", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "database unavailable" }), { status: 500 }),
      ),
    );
    await submit();
    expect(await screen.findByText("database unavailable")).toBeInTheDocument();
    expect(screen.queryByText(/that admin token was rejected/i)).not.toBeInTheDocument();
    // A 5xx is not proof the token is bad — keep it.
    expect(getToken()).toBe("sometoken");
  });

  it("a network error (daemon down / unreachable) shows a reachability message naming Wardyn, not the rejected-token copy (#212)", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));
    await submit();
    expect(await screen.findByText(SIGNIN.UNREACHABLE_ERROR)).toBeInTheDocument();
    expect(screen.queryByText(/that admin token was rejected/i)).not.toBeInTheDocument();
    expect(getToken()).toBe("sometoken");
  });

  it("a timeout shows the same reachability message", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(Object.assign(new Error("timed out"), { name: "TimeoutError" })));
    await submit();
    expect(await screen.findByRole("alert")).toHaveTextContent(SIGNIN.UNREACHABLE_ERROR);
  });

  // An answer with no sentence of its own is never a blank alert, a bare status text or a raw body.
  it.each([
    ["a 503 with a markup body", new Response("<html>busy</html>", { status: 503, statusText: "Service Unavailable" }), SIGNIN.CHECK_FAILED],
    ["a 500 with an empty body", new Response("", { status: 500, statusText: "Internal Server Error" }), SIGNIN.CHECK_FAILED],
    ["a 500 that names only its handler", new Response(JSON.stringify({ error: "list runs", reason: "internal_error" }), { status: 500 }), SIGNIN.CHECK_FAILED],
    ["a 403 with an empty body and no status text", new Response("", { status: 403 }), SIGNIN.CHECK_FAILED_FINAL],
    ["a 404 with a plain-text body", new Response("404 page not found", { status: 404, statusText: "Not Found" }), SIGNIN.CHECK_FAILED_FINAL],
  ])("%s says the sign-in couldn't be checked", async (_name, res, sentence) => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(res));
    await submit();
    expect(await screen.findByRole("alert")).toHaveTextContent(new RegExp(`^${sentence}$`));
    expect(screen.queryByText(SIGNIN.UNREACHABLE_ERROR)).not.toBeInTheDocument();
    expect(getToken()).toBe("sometoken");
  });
});

// Re-fix: the OIDC callback redirects a user-actionable login
// denial to "/?auth_error=<code>" instead of a bare http.Error text page —
// but that redirect lands right back on THIS screen, so if nothing here reads
// the code the user sees a plain sign-in form with zero explanation, no
// better than the dead end it replaced. SignIn must render the mapped
// message inline.
describe("SignIn — renders the OIDC callback's ?auth_error=<code> inline", () => {
  // ticket: W31-S1-5
  afterEach(() => {
    window.history.replaceState({}, "", "/");
  });

  it("renders the no_role message and strips the param from the URL", async () => {
    window.history.pushState({}, "", "/?auth_error=no_role");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/no wardyn role assigned/i);
    // #457: name "your Wardyn admin" as who to ask, no env var — a signed-in
    // human should never be told to go set a chart value themselves.
    expect(alert).toHaveTextContent(/ask your wardyn admin/i);
    expect(alert).not.toHaveTextContent(/WARDYN_/);
    expect(window.location.search).toBe("");
  });

  it("renders the email_domain message, pointing this locked-out reader at their admin rather than an env var they cannot reach (#212)", async () => {
    window.history.pushState({}, "", "/?auth_error=email_domain");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(SIGNIN.EMAIL_DOMAIN);
    expect(alert).not.toHaveTextContent(/WARDYN_OIDC_EMAIL_DOMAINS/);
  });

  it("renders the email_unverified message", async () => {
    window.history.pushState({}, "", "/?auth_error=email_unverified");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(await screen.findByRole("alert")).toHaveTextContent(/unverified/i);
  });

  // C1: absent must render its OWN message — never conflated with
  // email_unverified (the IdP explicitly said unverified) — and must name
  // the real remedy (App Role or group), not domains, and (#457) no env var.
  it("renders the email_verified_absent message, distinct from email_unverified", async () => {
    window.history.pushState({}, "", "/?auth_error=email_verified_absent");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/doesn't send an email_verified claim/i);
    expect(alert).not.toHaveTextContent(/WARDYN_/);
    expect(alert).toHaveTextContent(/ask your wardyn admin/i);
  });

  // New arm (0.7 SSO Phase 3, §7.7): the People preview panel's own
  // "couldn't check" language, shared here for the same failure shape.
  it("renders the role_check_unavailable message", async () => {
    window.history.pushState({}, "", "/?auth_error=role_check_unavailable");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(await screen.findByRole("alert")).toHaveTextContent(/couldn't check your access/i);
  });

  // 0.8 user types: a sign-in refused over its type names the cause, never
  // the generic "Sign-in failed".
  it.each([
    ["user_type_ambiguous", SIGNIN.USER_TYPE_AMBIGUOUS],
    ["user_type_unknown", SIGNIN.USER_TYPE_UNKNOWN],
  ])("renders the %s message", async (code, text) => {
    window.history.pushState({}, "", `/?auth_error=${code}`);
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(await screen.findByRole("alert")).toHaveTextContent(text);
  });

  // claims_overage must NOT reach the generic fallback: that arm says "Try
  // again", and retrying replays the identical token. The remedy is the
  // admin's, so the copy has to name it.
  it("renders the claims_overage message and does not tell the user to retry", async () => {
    window.history.pushState({}, "", "/?auth_error=claims_overage");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/too many groups/i);
    expect(alert).toHaveTextContent(/ask your wardyn admin/i);
    expect(alert).not.toHaveTextContent(/sign-in failed/i);
    expect(alert).not.toHaveTextContent(/WARDYN_/);
  });

  it("falls back to a generic message for an unrecognized code, naming your Wardyn admin (#457)", async () => {
    window.history.pushState({}, "", "/?auth_error=something_new");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(SIGNIN.AUTH_FAILED);
    expect(alert).not.toHaveTextContent(/operator/i);
  });

  it("renders the oidc_config message, no env var, pointed at your Wardyn admin (#457)", async () => {
    window.history.pushState({}, "", "/?auth_error=oidc_config");
    healthMock.mockResolvedValue({});
    renderSignIn();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(SIGNIN.OIDC_CONFIG);
    expect(alert).not.toHaveTextContent(/WARDYN_/);
  });

  it("renders the oidc_transient message unchanged", async () => {
    window.history.pushState({}, "", "/?auth_error=oidc_transient");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(await screen.findByRole("alert")).toHaveTextContent(SIGNIN.OIDC_TRANSIENT);
  });

  // #2125: the provider's own refusal (not assigned to the app, consent declined) lands here.
  it("renders the oidc_refused message", async () => {
    window.history.pushState({}, "", "/?auth_error=oidc_refused");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(await screen.findByRole("alert")).toHaveTextContent(SIGNIN.OIDC_REFUSED);
  });

  // r11 #2775: an expired or replaced state cookie is news, not a refusal: an info notice, one way on.
  it.each([
    ["microsoft", SIGNIN.SSO_MICROSOFT_HINT],
    ["", null],
  ])("sign_in_expired (provider %j): an info notice, no alert, Sign in again, no help link", async (provider, hint) => {
    window.history.pushState({}, "", "/?auth_error=sign_in_expired");
    healthMock.mockResolvedValue({ status: "ok", sso: true, sso_provider: provider, sign_in_help_text: "Ask IT", sign_in_help_url: "https://it.example/r" });
    renderSignIn();
    const notice = await screen.findByText(SIGNIN.SIGN_IN_EXPIRED);
    expect(notice.closest("[role=status]")).not.toBeNull();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    const link = await screen.findByRole("link", { name: SIGNIN.SIGN_IN_AGAIN });
    expect(link.getAttribute("href")).toMatch(/\/auth\/login/);
    expect(screen.queryByText(SIGNIN.AUTH_FAILED)).not.toBeInTheDocument();
    expect(screen.queryByTestId("sign-in-help")).not.toBeInTheDocument();
    if (hint) expect(screen.getByText(hint)).toBeInTheDocument();
    expect(window.location.search).toBe("");
  });

  it("shows no error banner when the URL carries no auth_error", () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});

// A session this browser held that was refused on load — App.tsx hands
// SignIn a `notice`, rendered as an amber warning (role=status), not in the
// error box submitToken's own failures use.
describe("SignIn — the signed-out notice", () => {
  // ticket: #483
  it("renders the reason as a warning, not an error, on mount", async () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue({});
    render(
      <ThemeProvider>
        <SignIn onSignIn={() => {}} notice={noticeView({ kind: "fallback" })} />
      </ThemeProvider>,
    );
    // Not findByRole("status") alone: the #457 "checking" row is a status too.
    expect((await screen.findByText(SESSION_ENDED_REASON)).closest('[role="status"]')).not.toBeNull();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  // Negative control: the ordinary mount-probe gate (never signed in this tab
  // at all) passes no reason — must render exactly as it always did.
  it("neg: no reason prop means no notice on mount", () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue({});
    renderSignIn();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByText(SESSION_ENDED_REASON)).not.toBeInTheDocument();
  });
});

// M12 (#1995): the notice per reason, the shared-computer line, the quieter Sign in and the return line.
describe("SignIn — the session-ended notice (M12)", () => {
  const sso = { sso: true, sso_provider: "microsoft", status: "ok", version: "t" };
  function renderWith(notice?: ReturnType<typeof noticeView>) {
    return render(
      <ThemeProvider>
        <SignIn onSignIn={() => {}} notice={notice} />
      </ThemeProvider>,
    );
  }

  it("a lapsed session reads as a warning with the reason's sentence", async () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue(sso);
    renderWith(noticeView({ kind: "reason", reason: "expired_session" }));
    const box = (await screen.findByText(SESSION_ENDED.EXPIRED)).closest('[role="status"]');
    expect(box?.className).toContain("bg-warning-subtle");
  });

  it("a deactivated person reads as a danger, and the Sign in button is quieter", async () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue(sso);
    renderWith(noticeView({ kind: "reason", reason: "identity_deactivated" }));
    const box = (await screen.findByText(SESSION_ENDED.DEACTIVATED)).closest('[role="status"]');
    expect(box?.className).toContain("bg-danger-subtle");
    expect(screen.getByRole("link", { name: /Sign in with Microsoft/ }).className).toContain("opacity-70");
  });

  it("own Sign out on SSO names the shared-computer step; another tab's does not", async () => {
    window.history.pushState({}, "", "/");
    healthMock.mockResolvedValue(sso);
    const { unmount } = renderWith(noticeView({ kind: "own", sso: true }));
    expect(await screen.findByText(SESSION_ENDED.OWN)).toBeInTheDocument();
    expect(screen.getByText(SESSION_ENDED.OWN_SHARED)).toBeInTheDocument();
    unmount();
    renderWith(noticeView({ kind: "elsewhere" }));
    expect(await screen.findByText(SESSION_ENDED.ELSEWHERE)).toBeInTheDocument();
    expect(screen.queryByText(SESSION_ENDED.OWN_SHARED)).not.toBeInTheDocument();
  });

  it("names the run the sign-in returns to, on a run's page with SSO", async () => {
    window.history.pushState({}, "", "/runs/run_7f3c9a41-aaaa-bbbb-cccc-ddddeeeeffff");
    healthMock.mockResolvedValue(sso);
    renderWith(noticeView({ kind: "reason", reason: "revoked_session" }));
    expect(await screen.findByText(SESSION_ENDED.RETURN("7f3c9a41"))).toBeInTheDocument();
  });

  it("neg: no return line off a run's page, or without SSO", async () => {
    window.history.pushState({}, "", "/runs");
    healthMock.mockResolvedValue(sso);
    const { unmount } = renderWith(noticeView({ kind: "reason", reason: "revoked_session" }));
    await screen.findByText(SESSION_ENDED.REVOKED);
    expect(screen.queryByTestId("signin-return-line")).not.toBeInTheDocument();
    unmount();
    window.history.pushState({}, "", "/runs/run_7f3c9a41-aaaa");
    healthMock.mockResolvedValue({ sso: false, status: "ok", version: "t" });
    renderWith(noticeView({ kind: "reason", reason: "revoked_session" }));
    await screen.findByText(SESSION_ENDED.REVOKED);
    expect(screen.queryByTestId("signin-return-line")).not.toBeInTheDocument();
  });
});

// #457: no user-visible sign-in/states string names an env var (jargon this
// screen's readers — some not even signed in — cannot act on) or says
// "Please" (no other refusal in the console does).
describe("SignIn — no env var names, no 'Please' (#457)", () => {
  it("no SIGNIN string contains WARDYN_ or 'Please'", () => {
    for (const value of Object.values(SIGNIN)) {
      expect(value).not.toMatch(/WARDYN_/);
      expect(value).not.toMatch(/Please/);
    }
  });

  it("no STATES string contains WARDYN_ or 'Please'", () => {
    for (const value of Object.values(STATES)) {
      expect(value).not.toMatch(/WARDYN_/);
      expect(value).not.toMatch(/Please/);
    }
  });
});

// A failed token marks the field invalid and ties the hint and the error to it;
// the card sits in a <main> landmark.
describe("SignIn — the token field and the page landmark", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("wraps the card in a main landmark", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    renderSignIn();
    await screen.findByLabelText(/admin token/i);
    expect(screen.getByRole("main")).toContainElement(screen.getByRole("heading", { level: 1 }));
  });

  it("marks the token field invalid and describes it by the hint and the error after a rejected token", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { status: 401, statusText: "Unauthorized" })),
    );
    renderSignIn();
    const input = await screen.findByLabelText(/admin token/i);
    expect(input).not.toHaveAttribute("aria-invalid");
    expect(input).toHaveAccessibleDescription(SIGNIN.TOKEN_HINT);
    await userEvent.type(input, "badtoken");
    await userEvent.click(screen.getByRole("button", { name: "Sign in" }));
    const alert = await screen.findByRole("alert");
    expect(input).toHaveAttribute("aria-invalid", "true");
    const ids = (input.getAttribute("aria-describedby") ?? "").split(" ");
    expect(ids).toContain(alert.id);
    expect(input).toHaveAccessibleDescription(
      new RegExp(`${SIGNIN.TOKEN_HINT.slice(0, 20)}.*rejected`, "is"),
    );
  });

  it("does not mark the token field invalid when the failure is not about the token", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));
    renderSignIn();
    const input = await screen.findByLabelText(/admin token/i);
    await userEvent.type(input, "goodtoken");
    await userEvent.click(screen.getByRole("button", { name: "Sign in" }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(SIGNIN.UNREACHABLE_ERROR);
    expect(input).not.toHaveAttribute("aria-invalid");
    expect((input.getAttribute("aria-describedby") ?? "").split(" ")).not.toContain(alert.id);
  });
});
