/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #386's launch door state machine — split out of new-run-screen.tsx (the
// file's own 1000-line gate), the same seam new-run-primitives.tsx and
// new-run-rail.tsx already took. Mirrors the model-access door's own
// auto-open-on-422 shape (new-run-rail.tsx's `credentialRefused` effect), for
// a connection that is a popup + poll (use-ado-connect.ts) rather than an
// in-page sign-in pane.
//
// One-shot by construction: `notifyLaunchError` opens the dialog IMPERATIVELY,
// from the catch block that just received the 422, rather than reactively off
// a persisted boolean — so there is no "re-arm before the next Launch" guard
// to own here or in the caller.
//
// REVIEW FINDING F8: connecting does NOT relaunch. RELAUNCH_TOAST_BODY's own
// words are "launch when you're ready" — the person presses Launch
// themselves, with the form exactly as it stood; this hook never calls it
// for them.
import * as React from "react";
import { toast } from "../../../../lib/account-toasts";
import { ADO } from "../../../../lib/ado-entra-copy";
import { getAuthGeneration, HttpError, onAuthChange } from "../../../../lib/api/core";
import { isGitCredentialRefusal } from "../../../../lib/api/runs";
import { useAdoConnect, type AdoRowMatch } from "../../../../lib/hooks/use-ado-connect";
import { adoPatRefusalReason } from "../../../../lib/api/ado-pat";
import { usePrincipal } from "../../../wardyn/operator-context";
import { patRefusalNote, type PatRefusalNote } from "../../../../lib/ado-pat-display";

/** The refusal causes a sign-in repairs; an empty cause is "not connected", which it also repairs. */
const SIGN_IN_CAUSES = new Set(["ended", "consent_needed"]);

export function useAdoLaunchDoor(): {
  /** Call from Launch's catch block with the caught error. */
  notifyLaunchError: (e: unknown) => void;
  /** What the last refused launch says about creating the run's Azure DevOps
   *  token (#1428): the organisation blocks it, or the person must connect
   *  again. null for every other refusal. */
  refusal: PatRefusalNote | null;
  dialog: {
    open: boolean;
    connecting: boolean;
    /** The Azure DevOps org the 422 body named (review finding F1) — read
     *  from the error itself, never from a preflight fact: a 422 can be the
     *  very first thing this caller hears about the row. */
    org: string;
    blockedUrl: string | null;
    onConfirm: () => void;
    /** Fires the SAME connect outcome as onConfirm, off connectFallback()'s
     *  bounded poll (review follow-up N1) — call when the blockedUrl link
     *  itself is clicked, alongside its normal href navigation. */
    onFallbackClick: () => void;
    onCancel: () => void;
  };
} {
  const principal = usePrincipal();
  const owner = React.useRef(principal);
  owner.current = principal;
  const [open, setOpen] = React.useState(false);
  const [org, setOrg] = React.useState("");
  const [refusal, setRefusal] = React.useState<PatRefusalNote | null>(null);
  const { connecting, connect, connectFallback, cancel, blockedUrl } = useAdoConnect();
  // Never toast into an unmounted screen (review finding F9) — a person who
  // navigated away while the popup was open must not see a stray "Connected"
  // toast land on whatever page they are on now.
  const mountedRef = React.useRef(true);
  React.useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);
  React.useEffect(() => {
    const clear = () => { cancel(); setOpen(false); setRefusal(null); setOrg(""); };
    clear();
    return onAuthChange(clear);
  }, [principal, cancel]);

  // Connect confirmed: run the popup + poll (or connectFallback()'s bounded
  // one, off the fallback link), close the dialog either way, and — only on
  // a real connection — toast the fact (§7.7's RELAUNCH_TOAST). Nothing
  // relaunches (F8, above).
  //
  // connected === null means the popup was blocked (review finding F1):
  // useAdoConnect already set blockedUrl, so the dialog must stay OPEN,
  // showing the fallback link, instead of closing as if the person had
  // answered.
  const settle = async (connected: boolean | null) => {
    if (connected === null) return;
    if (!mountedRef.current) return;
    setOpen(false);
    if (connected) {
      // The note under the refusal asked for this connect; it is answered.
      setRefusal(null);
      toast.success(ADO.RELAUNCH_TOAST_TITLE, { description: ADO.RELAUNCH_TOAST_BODY });
    }
  };

  const connectOwned = (connectNow: (match?: AdoRowMatch) => Promise<boolean | null>) => {
    const auth = getAuthGeneration();
    // The refusal named the organisation: only its own sign-in row finishes this connect.
    void connectNow(org ? { org } : undefined).then((connected) => {
      if (owner.current === principal && auth === getAuthGeneration()) void settle(connected);
    });
  };

  return {
    refusal,
    notifyLaunchError: (e) => {
      setRefusal(patRefusalNote(adoPatRefusalReason(e)));
      if (!isGitCredentialRefusal(e)) return;
      // Connect repairs only a sign-in: an expired own token is replaced in Settings, and a block, a
      // missing permission or a missing console app belong to an admin. Those stay as the refusal
      // sentence under Launch instead of a dialog that cannot end well.
      if (e instanceof HttpError && e.cause && !SIGN_IN_CAUSES.has(e.cause)) return;
      setOrg(e instanceof HttpError ? e.org : "");
      setOpen(true);
    },
    dialog: {
      open,
      connecting,
      org,
      blockedUrl,
      onConfirm: () => connectOwned(connect),
      onFallbackClick: () => connectOwned(connectFallback),
      // Cancel does not just close the dialog (regression finding 2) — it
      // stops the in-flight poll too. Without cancel(), the fallback link's
      // bounded poll ran on for the full FALLBACK_POLL_TIMEOUT_MS after
      // Cancel, and a late `true` fired the RELAUNCH_TOAST on whatever
      // screen the person had moved to by then.
      onCancel: () => {
        cancel();
        setOpen(false);
      },
    },
  };
}
