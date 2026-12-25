/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Where a provider's sign-in ends. The server's callback lands on the console root with provider_oidc=connected or
// provider_oidc_error=<reason> (internal/api/endpoint_oidc.go). In the window the door opened, this tells the door
// how it went and closes the window; anywhere else (the link a blocked browser gets opens a tab with no way back to
// the door) it is a strip, as the Azure DevOps sign-in's is. The query is read once (takeSignInReturn).
import * as React from "react";
import { AlertTriangle, CheckCircle2, X } from "lucide-react";
import { useShellSetupStatus } from "./model-access-context";
import { providerSignedIn } from "../../lib/model-connections";
import { takeSignInReturn } from "../../lib/signin-return";
import { OIDC_RETURN, OIDC_SIGN_IN as T, oidcFailureKind } from "./copy/oidc-signin";

type Result = ({ ok: true } | { ok: false; reason: string }) & {
  uid: string;
  /** Shown in the window the door opened, which has told the door and asked to close. */
  window?: true;
};

const PARAMS = { done: OIDC_RETURN.DONE_PARAM, error: OIDC_RETURN.ERROR_PARAM, uid: OIDC_RETURN.PROVIDER_PARAM };

function takeResult(): Result | null {
  const r = takeSignInReturn(PARAMS);
  return r && (r.reason ? { ok: false, reason: r.reason, uid: r.uid } : { ok: true, uid: r.uid });
}

export function OidcSignInResult() {
  const [result, setResult] = React.useState<Result | null>(null);
  React.useEffect(() => {
    const r = takeResult();
    if (!r) return;
    const opener = window.opener as Window | null;
    if (opener && opener !== window) {
      try {
        opener.postMessage(
          // The window's name is the door's per-attempt name for it: echoed so the door can tell this attempt's word.
          { type: OIDC_RETURN.MESSAGE, ok: r.ok, reason: r.ok ? "" : r.reason, attempt: window.name },
          window.location.origin,
        );
        window.close();
        // A window that stays open (a browser may refuse the close) says it can be closed.
        setResult({ ...r, window: true });
        return;
      } catch {
        /* no opener to tell: show the result here */
      }
    }
    setResult(r);
  }, []);
  const { status } = useShellSetupStatus();
  if (!result) return null;
  const named = result.uid ? status?.model_providers?.find((p) => p.sign_in === "oidc" && p.uid === result.uid) : undefined;
  // Success is said only once setup status agrees: the URL alone proves nothing.
  if (result.ok && !(named && providerSignedIn(status, named.id))) return null;
  const name = named ? named.name || named.id : "";
  const failName = name || T.BANNER_FAIL_NAME;
  const sentence = result.ok
    ? (result.window ? T.WINDOW_OK : T.BANNER_OK_NAMED)(name)
    : result.window
    ? T.WINDOW_FAIL(failName)
    : T.FAIL[oidcFailureKind(result.reason)](failName);
  const Icon = result.ok ? CheckCircle2 : AlertTriangle;
  return (
    <div
      role={result.ok ? "status" : "alert"}
      className={`relative z-50 flex shrink-0 items-start gap-2 border-b border-border px-4 py-2 text-sm ${result.ok ? "bg-success-subtle text-success" : "bg-danger-subtle text-danger"}`}
    >
      <Icon className="mt-0.5 size-4 shrink-0" aria-hidden />
      <p className="min-w-0 flex-1 font-medium text-foreground">{sentence}</p>
      <button type="button" onClick={() => setResult(null)} aria-label="Dismiss" className="shrink-0 text-muted-foreground hover:text-foreground">
        <X className="size-4" />
      </button>
    </div>
  );
}
