/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #659 Q2 — the Azure DevOps sign-in home banner (owner-approved packet,
// ado-signin-error-659-packet.html, 2026-09-28, Q1 "(A) a banner on the home
// screen, reading the redirect exactly as it lands"). Both capture-callback
// redirects already land on "/" with a fixed query string
// (adoSignInDonePath/adoSignInErrorPath, internal/api/ado_entra.go) — this
// component is the ONE reader: it takes the result once on mount
// (takeSignInReturn) and renders the matching sentence. No backend change for Q1: both redirects were already shipped strings.
//
// Q2: identity_binding means the Microsoft account that answered isn't the
// one signed in to Wardyn — a plain retry hits whatever account the browser's
// Microsoft SSO session already holds, likely the same wrong one, silently.
// Its own retry link alone adds prompt=select_account to the authorize
// request (handleADOSignIn, ado_entra.go) so Microsoft shows the account
// picker instead of skipping straight back to the wrong session.
import * as React from "react";
import { AlertTriangle, CheckCircle2, X } from "lucide-react";
import { apiURL } from "../../lib/base-path";
import { scmAccess } from "../../lib/api/scm-access";
import { signInCompleted } from "../../lib/hooks/use-ado-connect";
import { takeSignInReturn } from "../../lib/signin-return";
import { ADO_SIGNIN } from "./copy/ado-signin-error-copy";

const PARAMS = { done: "ado_signin", error: "ado_signin_error" };
// A read of the stored connection that failed is repeated after each of these waits, about 30 seconds in all.
const CONFIRM_RETRY_MS = [2_000, 4_000, 8_000, 16_000];
// Mirrors use-ado-connect.ts's own SIGNIN_PATH — this banner's retry is a
// plain top-level navigation (the popup flow's parent window is not
// necessarily the one this banner renders in — the popup itself lands on
// this exact URL on error), never the popup/poll machinery that hook owns.
const SIGNIN_PATH = "/scm/azure-devops/signin";

type AdoSignInResult = { kind: "connected" } | { kind: "error"; reason: string };

/** A reason the redirect sent that this console does not (yet) know —
 *  e.g. an older daemon's code, or a value nothing above ever emits — reads
 *  as exchange_failed's own sentence rather than nothing at all, the same
 *  "absent entry, no invented label" rule connectionRowCopy's callers get
 *  from their own tables. */
function reasonSentence(reason: string): string {
  // Own keys only: a crafted reason such as __proto__ must not reach an inherited member.
  if (!Object.prototype.hasOwnProperty.call(ADO_SIGNIN.REASON, reason)) return ADO_SIGNIN.REASON.exchange_failed;
  return (ADO_SIGNIN.REASON as Record<string, string>)[reason];
}

export function AdoSignInBanner() {
  const [result, setResult] = React.useState<AdoSignInResult | null>(null);
  // Runs once: the redirect's query string is only ever there for the page
  // load it arrived on.
  React.useEffect(() => {
    const r = takeSignInReturn(PARAMS);
    if (!r) return;
    if (r.reason) {
      setResult({ kind: "error", reason: r.reason });
      return;
    }
    // Success is said only once the stored connection agrees: the URL alone proves nothing. A read that failed says
    // neither, so it is made again.
    const confirm = (attempt: number) =>
      scmAccess.getMine().then(
        (rows) => signInCompleted(rows) && setResult({ kind: "connected" }),
        () => {
          if (attempt < CONFIRM_RETRY_MS.length) setTimeout(() => void confirm(attempt + 1), CONFIRM_RETRY_MS[attempt]);
        },
      );
    void confirm(0);
  }, []);
  if (!result) return null;

  if (result.kind === "connected") {
    return (
      <div className="relative z-50 flex shrink-0 items-start gap-2 border-b border-border bg-success-subtle px-4 py-2 text-sm text-success">
        <CheckCircle2 className="mt-0.5 size-4 shrink-0" aria-hidden />
        <p className="min-w-0 flex-1 font-medium text-foreground">{ADO_SIGNIN.CONNECTED}</p>
        <button
          type="button"
          onClick={() => setResult(null)}
          aria-label="Dismiss"
          className="shrink-0 text-muted-foreground hover:text-foreground"
        >
          <X className="size-4" />
        </button>
      </div>
    );
  }

  // Q2: identity_binding alone asks Microsoft for the account picker — the
  // other five reasons keep the plain retry (authorizeURL's own default).
  const retryHref = apiURL(SIGNIN_PATH + (result.reason === "identity_binding" ? "?prompt=select_account" : ""));
  return (
    <div className="relative z-50 flex shrink-0 items-start gap-2 border-b border-border bg-danger-subtle px-4 py-2 text-sm text-danger">
      {/* No role="alert" of its own — app-shell.tsx's shared role="status"
          region (the same one ModelAccessBanner and ConfinementPostureBanner
          rely on) already announces this text arriving. */}
      <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden />
      <p className="min-w-0 flex-1 font-medium text-foreground">{reasonSentence(result.reason)}</p>
      <a href={retryHref} className="shrink-0 font-medium underline underline-offset-2">
        {ADO_SIGNIN.RETRY}
      </a>
      <button
        type="button"
        onClick={() => setResult(null)}
        aria-label="Dismiss"
        className="shrink-0 text-muted-foreground hover:text-foreground"
      >
        <X className="size-4" />
      </button>
    </div>
  );
}
