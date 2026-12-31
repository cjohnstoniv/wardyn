/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The person drawer's "Sign out everywhere" confirm (#3790). It lists the service identities the person
// sponsors beside an unticked box, "Also suspend these services". Unticked, the click is the session-only
// sign-out it always was. Ticked, the sign-out goes first (a failed one suspends nothing), then one
// PATCH /service-identities/{name} {"suspended":true} per listed service that is not suspended yet: the
// existing suspend, so its token check, binding check, run ends and audit row are today's. A suspend that
// failed leaves the sign-out done and the dialog open with a retry for those services only.
import * as React from "react";
import { Loader2, RotateCw } from "lucide-react";
import { accountToast, signInGeneration } from "../../../lib/account-toasts";
import { HttpError } from "../../../lib/api/core";
import { people as peopleApi } from "../../../lib/api/people";
import { serviceIdentities } from "../../../lib/api/service-identities";
import { getErrorMessage } from "../../../lib/format";
import type { ServiceIdentity, ServiceIdentityState } from "../../../lib/types/service-identities";
import { PEOPLE_PAGE as P } from "../../wardyn/copy/people";
import { SERVICES } from "../../wardyn/copy/service-tokens";
import { Notice } from "../../wardyn/notice";
import { usePrincipal } from "../../wardyn/operator-context";
import { Chip } from "../../wardyn/primitives";
import { STATES } from "../../wardyn/states";
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "../../ui/alert-dialog";
import { Button } from "../../ui/button";
import { Checkbox } from "../../ui/checkbox";
import { Label } from "../../ui/label";

const CHIP: Record<ServiceIdentityState, { label: string; tone: "success" | "warning" | "neutral" }> = {
  active: { label: SERVICES.STATE_ACTIVE, tone: "success" },
  suspended: { label: SERVICES.STATE_SUSPENDED, tone: "warning" },
  retired: { label: SERVICES.STATE_RETIRED, tone: "neutral" },
  sponsor_inactive: { label: SERVICES.STATE_SPONSOR_INACTIVE, tone: "warning" },
};

type Sponsored = { state: "loading" } | { state: "error" } | { state: "ready"; rows: ServiceIdentity[] };

// "runs_left": the suspend committed and only ending its runs failed. "not_done": it did not commit. "unconfirmed":
// the suspend failed and the identity could not be read back, so it is not known which of the two happened.
type Failure = { name: string; kind: "runs_left" | "not_done" | "unconfirmed"; sentence: string };

type Phase = "confirm" | "signing_out" | "suspending" | "partial";

/** What a failed suspend left. The suspend commits before its runs are ended, so a 500 can follow a suspended
 *  identity: only reading the identity tells that from a suspend that never landed. */
async function failureOf(name: string, e: unknown): Promise<Failure> {
  // A worded server reason replaces the default; internal_error's handler label is never one (HttpError.said is "" for it).
  const said = e instanceof HttpError ? e.said : "";
  try {
    if ((await serviceIdentities.get(name)).state === "suspended") return { name, kind: "runs_left", sentence: P.SIGN_OUT_SUSPEND_RUNS_LEFT };
  } catch {
    // Unreadable: it is not known whether the suspend landed, so it is not reported as "not suspended".
    return { name, kind: "unconfirmed", sentence: said ? `${said} ${P.SIGN_OUT_SUSPEND_UNCONFIRMED}` : P.SIGN_OUT_SUSPEND_UNCONFIRMED };
  }
  return { name, kind: "not_done", sentence: said || P.SIGN_OUT_SUSPEND_NOT_DONE };
}

export function SignOutDialog({
  open,
  principal,
  label,
  onClose,
  onChanged,
}: {
  open: boolean;
  principal: string;
  label: string;
  onClose: () => void;
  onChanged: () => void;
}) {
  const [sponsored, setSponsored] = React.useState<Sponsored>({ state: "loading" });
  const [attempt, setAttempt] = React.useState(0);
  const [ticked, setTicked] = React.useState(false);
  const [phase, setPhase] = React.useState<Phase>("confirm");
  const [progress, setProgress] = React.useState({ i: 0, n: 0 });
  const [failures, setFailures] = React.useState<Failure[]>([]);
  // Every service this click set out to suspend, in list order, and the ones that are suspended with their runs ended.
  const [planned, setPlanned] = React.useState<string[]>([]);
  const [done, setDone] = React.useState<string[]>([]);
  // A Retry has been pressed: the result stays in view while it runs, rather than falling back to the confirm.
  const [retried, setRetried] = React.useState(false);
  // What each attempt learned about an identity's state, shown over the row read when the dialog opened.
  const [fresh, setFresh] = React.useState<Record<string, ServiceIdentityState>>({});
  // Signing yourself out ends the sign-in the suspends are made under, so no suspend after it would be accepted.
  const signedIn = usePrincipal();
  const self = signedIn === principal;
  // Who is signed in now, read by a running batch, and the sign-in a click started under, kept for its Retry.
  const signedInNow = React.useRef(signedIn);
  signedInNow.current = signedIn;
  const batch = React.useRef({ under: 0, as: "" });
  const mounted = React.useRef(true);
  const hintId = React.useId();
  const listId = React.useId();

  React.useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  // Each open is a fresh choice: the box is unticked and nothing of an earlier open is shown.
  React.useEffect(() => {
    if (!open) return;
    setTicked(false);
    setPhase("confirm");
    setFailures([]);
    setDone([]);
    setRetried(false);
    setFresh({});
    setPlanned([]);
    setProgress({ i: 0, n: 0 });
  }, [open]);

  React.useEffect(() => {
    if (!open) return;
    let live = true;
    setSponsored({ state: "loading" });
    serviceIdentities
      .listSponsoredBy(principal)
      .then((rows) => {
        // A retired identity cannot be suspended, so it is left out.
        if (live) setSponsored({ state: "ready", rows: rows.filter((r) => r.state !== "retired") });
      })
      .catch(() => {
        if (live) setSponsored({ state: "error" });
      });
    return () => {
      live = false;
    };
  }, [open, principal, attempt]);

  const listed = sponsored.state === "ready" ? sponsored.rows : [];
  // An already-suspended identity is listed and never sent again: a repeat suspend would write another audit row for no change.
  const targets = listed.filter((r) => r.state !== "suspended");
  const suspending = ticked && !self && targets.length > 0;
  const busy = phase === "signing_out" || phase === "suspending";

  // order is every service the click set out to suspend, so the names of a retried click stay in list order.
  // A suspend is made under whoever is signed in when it is sent, so a batch stops, with nothing more sent, the moment its sign-in ends or another person is signed in.
  const suspendEach = async (names: string[], already: string[], order: string[], startedUnder: number, startedAs: string) => {
    const set = <T,>(f: (v: T) => void, v: T) => mounted.current && f(v);
    const markSuspended = (name: string) => mounted.current && setFresh((cur) => ({ ...cur, [name]: "suspended" }));
    set(setPhase, "suspending");
    const ended = [...already];
    const failed: Failure[] = [];
    // The same check guards every suspend sent and every result shown: an account change during the last await must not publish one either.
    const changed = () => signInGeneration() !== startedUnder || signedInNow.current !== startedAs;
    const stop = () => {
      if (mounted.current) onClose();
    };
    for (const [k, name] of names.entries()) {
      if (changed()) return stop();
      set(setProgress, { i: k + 1, n: names.length });
      try {
        await serviceIdentities.suspend(name);
        ended.push(name);
        markSuspended(name);
      } catch (e) {
        const f = await failureOf(name, e);
        failed.push(f);
        if (f.kind === "runs_left") markSuspended(name);
      }
    }
    if (changed()) return stop();
    ended.sort((a, b) => order.indexOf(a) - order.indexOf(b));
    if (failed.length === 0) {
      accountToast("success", P.SIGN_OUT_SUSPENDED_DONE(label, ended.length, ended), startedUnder);
      if (mounted.current) onClose();
      return;
    }
    set(setDone, ended);
    set(setFailures, failed);
    set(setPhase, "partial");
  };

  const signOut = async () => {
    const startedUnder = signInGeneration();
    batch.current = { under: startedUnder, as: signedIn };
    const plan = suspending ? targets.map((t) => t.name) : [];
    setPlanned(plan);
    setPhase("signing_out");
    try {
      await peopleApi.signOutEverywhere(principal);
    } catch (e) {
      accountToast("error", getErrorMessage(e), startedUnder);
      if (mounted.current) setPhase("confirm");
      return;
    }
    if (plan.length === 0) {
      accountToast("success", P.SIGN_OUT_DONE(label), startedUnder);
      if (mounted.current) onClose();
      onChanged();
      return;
    }
    onChanged();
    await suspendEach(plan, [], plan, startedUnder, signedIn);
  };

  const retry = () => {
    setRetried(true);
    return suspendEach(failures.map((f) => f.name), done, planned, batch.current.under, batch.current.as);
  };

  const suspendedCount = done.length + failures.filter((f) => f.kind === "runs_left").length;
  const buttonLabel = phase === "suspending" ? P.SIGN_OUT_SUSPENDING(progress.i, progress.n) : suspending ? P.SIGN_OUT_AND_SUSPEND(targets.length) : P.SIGN_OUT;

  return (
    <AlertDialog open={open} onOpenChange={(o) => !o && !busy && onClose()}>
      <AlertDialogContent>
        {phase === "partial" || (phase === "suspending" && retried) ? (
          <>
            <AlertDialogHeader>
              <AlertDialogTitle>{P.SIGN_OUT_SUSPEND_PARTIAL(failures.length)}</AlertDialogTitle>
              <AlertDialogDescription>{P.SIGN_OUT_SUSPEND_SUMMARY(suspendedCount, planned.length, failures.filter((f) => f.kind === "unconfirmed").length)}</AlertDialogDescription>
            </AlertDialogHeader>
            <ul className="scroll-thin max-h-56 space-y-3 overflow-y-auto" aria-label={P.SIGN_OUT_SUSPEND_PARTIAL(failures.length)}>
              {failures.map((f) => (
                <li key={f.name} className="text-body">
                  <span className="font-mono text-foreground">{f.name}</span>
                  <span className="text-muted-foreground"> · </span>
                  <span className={f.kind === "not_done" ? "text-danger" : "text-warning"}>
                    {f.kind === "runs_left" ? P.SIGN_OUT_SUSPEND_RUNS_LEFT_LABEL : f.kind === "unconfirmed" ? P.SIGN_OUT_SUSPEND_UNCONFIRMED_LABEL : P.SIGN_OUT_SUSPEND_NOT_DONE_LABEL}
                  </span>
                  <p className="text-foreground">{f.sentence}</p>
                </li>
              ))}
            </ul>
            <AlertDialogFooter>
              <AlertDialogCancel disabled={busy}>Close</AlertDialogCancel>
              <Button variant="destructive" disabled={busy} onClick={() => void retry()}>
                {busy && <Loader2 className="size-3.5 animate-spin" />}
                {busy ? P.SIGN_OUT_SUSPENDING(progress.i, progress.n) : P.SIGN_OUT_SUSPEND_RETRY(failures.length)}
              </Button>
            </AlertDialogFooter>
          </>
        ) : (
          <>
            <AlertDialogHeader>
              <AlertDialogTitle>{P.SIGN_OUT_TITLE}</AlertDialogTitle>
              <AlertDialogDescription>{P.SIGN_OUT_CONFIRM(label)}</AlertDialogDescription>
            </AlertDialogHeader>
            {sponsored.state === "loading" && (
              <p role="status" className="flex items-center gap-2 text-meta text-muted-foreground">
                <Loader2 className="size-3.5 animate-spin" aria-hidden />
                {P.SIGN_OUT_SPONSORED_LOADING}
              </p>
            )}
            {sponsored.state === "error" && (
              <div role="status" className="flex flex-wrap items-center gap-2">
                <p className="text-meta text-muted-foreground">{P.SIGN_OUT_SPONSORED_LOAD_FAILED}</p>
                <Button size="sm" variant="outline" disabled={busy} onClick={() => setAttempt((n) => n + 1)}>
                  <RotateCw className="size-3.5" />
                  {STATES.RETRY}
                </Button>
              </div>
            )}
            {sponsored.state === "ready" && listed.length === 0 && <p className="text-meta text-muted-foreground">{P.SIGN_OUT_NONE_SPONSORED(label)}</p>}
            {listed.length > 0 && (
              <div className="space-y-3 rounded-lg border border-border p-4">
                <div>
                  <h3 id={listId} className="text-body font-medium text-foreground">
                    {P.SIGN_OUT_SPONSORED(label, listed.length)}
                  </h3>
                  {targets.length > 0 && <p className="mt-1 text-meta text-muted-foreground">{P.SIGN_OUT_SPONSORED_KEEP}</p>}
                </div>
                {/* The count above and the button's stay outside the scroll. Six and a half rows show, so a half-cut row says there is more; the list takes focus so the keyboard can scroll it. */}
                <ul className="scroll-thin max-h-[214px] divide-y divide-border overflow-y-auto border-y border-border" tabIndex={0} aria-labelledby={listId}>
                  {listed.map((row) => {
                    // Own keys only: "constructor" is a valid identity name.
                    const r = { ...row, state: Object.prototype.hasOwnProperty.call(fresh, row.name) ? fresh[row.name] : row.state };
                    return (
                      <li key={r.name} className="flex items-center justify-between gap-3 py-2">
                        <div className="min-w-0 text-body">
                          <span className="font-mono text-foreground">{r.name}</span>{" "}
                          <span className="text-muted-foreground">{row.state === "suspended" ? P.SIGN_OUT_ALREADY_SUSPENDED : r.description}</span>
                        </div>
                        <Chip tone={CHIP[r.state].tone} dot>
                          {CHIP[r.state].label}
                        </Chip>
                      </li>
                    );
                  })}
                </ul>
                {targets.length > 0 && self && <p className="text-meta text-muted-foreground">{P.SIGN_OUT_SELF}</p>}
                {targets.length > 0 && !self && (
                  <>
                    <div className="flex items-center gap-2">
                      <Checkbox
                        id={`${listId}-box`}
                        checked={ticked}
                        disabled={busy}
                        aria-describedby={ticked ? hintId : undefined}
                        onCheckedChange={(on) => setTicked(on === true)}
                      />
                      <Label htmlFor={`${listId}-box`}>{P.SIGN_OUT_SUSPEND}</Label>
                    </div>
                    {ticked && (
                      <div id={hintId}>
                        <Notice tone="warning">{P.SIGN_OUT_SUSPEND_HINT}</Notice>
                      </div>
                    )}
                  </>
                )}
              </div>
            )}
            <AlertDialogFooter>
              <AlertDialogCancel disabled={busy}>Cancel</AlertDialogCancel>
              <Button variant="destructive" disabled={busy} onClick={() => void signOut()}>
                {busy && <Loader2 className="size-3.5 animate-spin" />}
                {buttonLabel}
              </Button>
            </AlertDialogFooter>
          </>
        )}
      </AlertDialogContent>
    </AlertDialog>
  );
}
