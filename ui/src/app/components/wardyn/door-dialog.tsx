/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// THE door (#544, design §5.9, packet MP-E): the one sign-in / key dialog the
// console mounts, keyed by the provider it was opened for. The strip mounts it
// once (model-access-banner.tsx) and every entrance — the strip, Settings, the
// Agents tab, Getting started, the rail, the failure block, a held approval —
// opens it through the context; none mounts a pane of its own.
//
// Two shapes, one dialog:
//  · signin — a bedrock_sso or anthropic_subscription provider's sign-in
//    (/model-providers/{id}/sign-in), framed as packet E draws it.
//  · key — a typed key or token for a provider (/model-providers/{id}/credential).

import * as React from "react";
import { Loader2, Lock, TriangleAlert } from "lucide-react";

import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "../ui/dialog";
import type { HarnessLoginPaneHandle } from "../screens/settings/harness-login-pane";
import { ADO } from "../../lib/ado-entra-copy";
import { modelProviderCredentials } from "../../lib/api/model-provider-credentials";
import { apiURL } from "../../lib/base-path";
import { HttpError } from "../../lib/api/core";
import { getErrorMessage } from "../../lib/format";
import type { DoorTarget } from "../../lib/model-access";
import { modelConnectionCause } from "../../lib/model-connection-cause";
import type { SetupModelProvider, SetupStatus } from "../../lib/types";
import { MODEL_ACCESS_BANNER } from "./model-access-copy";
import { AZURE_DOOR, CLAUDE_DOOR, CONNECTIONS, CRED_NOTICE, DOOR, KEY_DOOR, REMOVE_CONFIRM, WRITE_ONLY } from "./copy/door";
import { OIDC_SIGN_IN } from "./copy/oidc-signin";
import { OidcDoor } from "./oidc-door";

// Lazy, and that is a gate rather than a nicety: the strip that mounts this is
// in the shell, and the login pane drags xterm + addon-fit + its stylesheet
// behind it — bundle-split.test.ts fails on a static import. The chunk is
// fetched when somebody opens a sign-in door.
const HarnessLoginPane = React.lazy(() =>
  import("../screens/settings/harness-login-pane").then((m) => ({ default: m.HarnessLoginPane })),
);

// The id focus goes to when an entrance asks for the door while it is already
// open (context focusSeq): DialogContent takes no ref in React 18.
const DOOR_ID = "model-access-door";
/** The server's refusal of a pasted token for a provider that signs people in (409). */
const SIGNS_IN_REASON = "model_provider_credential_signs_in";

const providerName = (p: SetupModelProvider) => p.name || p.id;

// An Azure Foundry row is signed in to with Microsoft, never a pasted key: the key target the setup status resolves
// to for it is shown as its own door.
const isAzureDoor = (t: DoorTarget | null): boolean => t?.kind === "key" && t.provider.kind === "azure_foundry";

function doorTitle(t: DoorTarget, confirmingRemove: boolean): string {
  if (isAzureDoor(t)) return AZURE_DOOR.TITLE(providerName(t.provider));
  if (t.kind === "key") {
    // The remove confirm gets its OWN title (packet F §3) —
    // not the Add/Replace title behind it, which the confirm has replaced.
    if (confirmingRemove) return REMOVE_CONFIRM.TITLE(t.token, providerName(t.provider));
    // A Replace open (a credential is already stored) gets its own title
    // (packet F §1) — the Add title would claim there is nothing there yet.
    const title = t.stored ? KEY_DOOR.TITLE_REPLACE : KEY_DOOR.TITLE;
    return title(t.token, providerName(t.provider));
  }
  if (t.login === "oidc") return OIDC_SIGN_IN.DOOR_TITLE(providerName(t.provider));
  return t.login === "aws" ? MODEL_ACCESS_BANNER.DIALOG_TITLE : CLAUDE_DOOR.TITLE;
}

// credNoticeLine2 is the key door's notice's second line (packet F §1),
// keyed off /setup/status's credential_storage (design F-3): which kind of
// store holds the value, named for a person (F-4) — never a host, path or
// vault name. Undefined (an older daemon, or the read hasn't resolved yet)
// reads as local, the safest default: it claims no external store that may
// not exist.
function credNoticeLine2(storage: SetupStatus["credential_storage"]): string {
  switch (storage) {
    case "key_service":
      return CRED_NOTICE.KEY_SERVICE("Vault");
    case "key_service_key_vault":
      return CRED_NOTICE.KEY_SERVICE("Key Vault");
    case "vault":
      return CRED_NOTICE.KEK("Vault");
    case "key_vault":
      return CRED_NOTICE.KEK("Key Vault");
    default:
      return CRED_NOTICE.LOCAL;
  }
}

/** The toast a completed sign-in or save shows (CONSOLE-RULES §9's transient
 *  case: the strip vanishing is not a confirmation). */
export function doorToast(t: DoorTarget): string {
  if (t.kind === "key") return KEY_DOOR.SAVED_TOAST(t.token);
  if (t.login === "oidc") return OIDC_SIGN_IN.DONE_TOAST(providerName(t.provider));
  return t.login === "aws" ? MODEL_ACCESS_BANNER.SIGNED_IN_TOAST : CLAUDE_DOOR.SIGNED_IN_TOAST;
}

/** Azure Foundry's door: Continue sends the browser to Microsoft's sign-in for this provider row and back to the console. */
function AzureDoor({ provider, onCancel }: { provider: SetupModelProvider; onCancel: () => void }) {
  const [busy, setBusy] = React.useState(false);
  const name = providerName(provider);
  return (
    <div className="space-y-3">
      <DialogDescription className="text-body text-muted-foreground">{AZURE_DOOR.BODY(name)}</DialogDescription>
      <p className="text-meta text-muted-foreground">{AZURE_DOOR.NOTE}</p>
      <div className="flex justify-end gap-2">
        <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
          {KEY_DOOR.CANCEL}
        </Button>
        {/* Default focus is Continue (F13), not the first control in the dialog. */}
        <Button
          type="button"
          size="sm"
          autoFocus
          disabled={busy || !provider.uid}
          onClick={() => {
            setBusy(true);
            window.location.assign(apiURL(`/model-providers-entra/signin?uid=${encodeURIComponent(provider.uid ?? "")}`));
          }}
        >
          {busy && <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />}
          {ADO.CONNECT_CTA}
        </Button>
      </div>
    </div>
  );
}

function SignInHeader({ target, forHarnesses }: { target: DoorTarget & { kind: "signin" }; forHarnesses?: string }) {
  // An endpoint's sign-in is for the agents that use it, and has no cleanup of a sign-in sandbox to explain.
  if (target.login === "oidc")
    return (
      <DialogDescription className="text-body text-muted-foreground">
        {forHarnesses ? CONNECTIONS.FOR(forHarnesses) : DOOR.FOR(providerName(target.provider))}
      </DialogDescription>
    );
  const forLine = DOOR.FOR(providerName(target.provider));
  return (
    <div className="space-y-1 text-body text-muted-foreground">
      {target.login === "aws" ? (
        <DialogDescription className="text-body">{forLine}</DialogDescription>
      ) : (
        <>
          <p>{forLine}</p>
          <DialogDescription className="text-body">{CLAUDE_DOOR.DESCRIPTION}</DialogDescription>
        </>
      )}
      {/* An AWS sign-in explains its own sandbox, and only when the POST answered a run (HarnessLoginView). */}
      {target.login !== "aws" && <p>{MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE}</p>}
    </div>
  );
}

/** The key or token door: one field, where it goes (D7), and how it is kept. */
function KeyDoor({
  target,
  credentialStorage,
  confirmingRemove,
  setConfirmingRemove,
  onCancel,
  onSaved,
  onRemoved,
  onSignsIn,
}: {
  target: DoorTarget & { kind: "key" };
  /** /setup/status's credential_storage (design F-3) — which store-mode line
   *  the notice's second line shows (F-4). */
  credentialStorage: SetupStatus["credential_storage"];
  /** Lifted to DoorDialog: the confirm needs its OWN
   *  DialogTitle, which only the parent can set. */
  confirmingRemove: boolean;
  setConfirmingRemove: (v: boolean) => void;
  onCancel: () => void;
  onSaved: () => void;
  /** Fires with the toast the confirm earns (packet F §3). */
  onRemoved: (toast: string) => void;
  /** The server refused the token because this provider now signs people in. */
  onSignsIn: () => void;
}) {
  const [value, setValue] = React.useState("");
  const [error, setError] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const id = target.provider.id;
  // DoorDialog unmounts this form when the door is dismissed. A write still in flight then belongs to a closed door,
  // and its after() would close and complete whichever door is open by the time it answers.
  const mounted = React.useRef(true);
  React.useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  const run = async (write: () => Promise<void>, after: () => void) => {
    setBusy(true);
    setError("");
    try {
      await write();
      if (mounted.current) after();
    } catch (e) {
      if (!mounted.current) return;
      if (e instanceof HttpError && e.status === 409 && e.reason === SIGNS_IN_REASON) {
        onSignsIn();
        return;
      }
      // The server's refusal, verbatim — Wardyn never dials the provider to
      // test a key, so this is the only verdict there is.
      setError(getErrorMessage(e));
      setBusy(false);
    }
  };
  // Default focus: Cancel (packet F §3) — the confirm's
  // OWN title now carries REMOVE_CONFIRM.TITLE (doorTitle, DoorDialog).
  // Unconditional (Rules of Hooks): KeyDoor returns two different subtrees
  // below, so a hook cannot live inside either branch.
  const cancelRef = React.useRef<HTMLButtonElement>(null);
  React.useEffect(() => {
    if (confirmingRemove) cancelRef.current?.focus();
  }, [confirmingRemove]);

  if (confirmingRemove) {
    return (
      <div className="space-y-3">
        <p className="text-body text-muted-foreground">{removeConfirmBody(credentialStorage)}</p>
        <p className="text-body text-muted-foreground">{REMOVE_CONFIRM.UPSTREAM(target.provider.host)}</p>
        {error && (
          <p role="alert" className="flex items-start gap-2 text-body text-danger">
            <TriangleAlert className="mt-0.5 size-4 shrink-0" />
            {error}
          </p>
        )}
        <div className="flex justify-end gap-2">
          <Button ref={cancelRef} type="button" variant="ghost" size="sm" disabled={busy} onClick={() => setConfirmingRemove(false)}>
            {REMOVE_CONFIRM.CANCEL}
          </Button>
          <Button
            type="button"
            variant="destructive"
            size="sm"
            disabled={busy}
            onClick={() =>
              void run(
                () => modelProviderCredentials.deleteCredential(id),
                () => onRemoved(REMOVE_CONFIRM.REMOVED_TOAST(target.token)),
              )
            }
          >
            {busy && <Loader2 className="size-3.5 animate-spin" />}
            {REMOVE_CONFIRM.CONFIRM}
          </Button>
        </div>
      </div>
    );
  }

  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        if (value.trim()) void run(() => modelProviderCredentials.putCredential(id, value.trim()), onSaved);
      }}
    >
      <div className="space-y-1.5">
        <div className="flex items-center justify-between gap-2">
          <label htmlFor="key-door-value" className="block text-body font-medium text-foreground">
            {KEY_DOOR.FIELD(target.token)}
          </label>
          <span
            title={WRITE_ONLY.TOOLTIP}
            className="inline-flex items-center gap-1 rounded-full bg-muted px-2 py-0.5 text-meta text-muted-foreground"
          >
            <Lock className="size-3" aria-hidden />
            {WRITE_ONLY.CHIP}
          </span>
        </div>
        <Input
          id="key-door-value"
          type="password"
          autoComplete="off"
          value={value}
          onChange={(e) => setValue(e.target.value)}
          className="font-mono"
        />
        {/* A stored value is never shown, dots or otherwise — Wardyn has no
            route that could read it back (packet F §1 b). */}
        {target.stored && (
          <p className="text-body text-muted-foreground">{CRED_NOTICE.STORED_HINT(target.token)}</p>
        )}
      </div>
      {error && (
        <p role="alert" className="flex items-start gap-2 text-body text-danger">
          <TriangleAlert className="mt-0.5 size-4 shrink-0" />
          {error}
        </p>
      )}
      <p className="text-body text-muted-foreground">{KEY_DOOR.DESTINATION(target.provider.host)}</p>
      {/* Packet E's refused state drops the storage note for the refusal —
          the notice gives way to it, same rule as here (packet F §1 d). */}
      {!error && (
        <div className="space-y-1">
          <DialogDescription className="text-body">{KEY_DOOR.NOTE}</DialogDescription>
          <p className="text-body text-muted-foreground">{credNoticeLine2(credentialStorage)}</p>
          <p className="text-body text-muted-foreground">{CRED_NOTICE.ADMINS}</p>
        </div>
      )}
      <div className="flex flex-wrap items-center gap-2">
        {target.stored && (
          <Button type="button" variant="ghost" size="sm" disabled={busy} onClick={() => setConfirmingRemove(true)}>
            {KEY_DOOR.REMOVE}
          </Button>
        )}
        <div className="ml-auto flex gap-2">
          <Button type="button" variant="outline" size="sm" disabled={busy} onClick={onCancel}>
            {KEY_DOOR.CANCEL}
          </Button>
          <Button type="submit" size="sm" disabled={busy || !value.trim()}>
            {busy && <Loader2 className="size-3.5 animate-spin" />}
            {KEY_DOOR.SAVE}
          </Button>
        </div>
      </div>
    </form>
  );
}

// removeConfirmBody is the remove-confirm's retention line (packet F §3):
// which kind of store, keyed off the SAME credential_storage the notice's
// line 2 reads — key_service still retains locally (no external store holds
// the value), so it takes the local wording, same split as CRED_NOTICE's own
// LOCAL/KEK.
function removeConfirmBody(storage: SetupStatus["credential_storage"]): string {
  switch (storage) {
    case "vault":
      return REMOVE_CONFIRM.BODY_VAULT;
    case "key_vault":
      return REMOVE_CONFIRM.BODY_KEY_VAULT;
    default:
      return REMOVE_CONFIRM.BODY;
  }
}

/**
 * DoorDialog renders the door for `target`, closed while it is null.
 *
 * The sign-in shapes carry connection-cards.tsx's old style override, for its
 * reasons: DialogContent's own `sm:max-w-lg` wins the cascade against any
 * class, `translate`/`transform` are separate CSS properties in Tailwind v4 (a
 * transformed ancestor also traps the terminal's `fixed` fullscreen), and
 * `min-w-0` lets the 512-column login terminal shrink inside the grid.
 */
export function DoorDialog({
  target,
  credentialStorage,
  access,
  onRecheck,
  focusSeq,
  onCancel,
  onDone,
  onRemoved,
  onCloseAutoFocus,
  forHarnesses,
}: {
  target: DoorTarget | null;
  /** The display names of the agents that use an endpoint's sign-in, for its "For …" line. */
  forHarnesses?: string;
  access?: SetupStatus["provider_access"];
  onRecheck?: () => void | Promise<unknown>;
  /** /setup/status's credential_storage (design F-3) — the key door's
   *  store-mode notice line and remove-confirm retention line key off it.
   *  Undefined reads as local, the same default credNoticeLine2 takes. */
  credentialStorage?: SetupStatus["credential_storage"];
  focusSeq: number;
  onCancel: () => void;
  /** A completed sign-in or save, with the toast it earns. */
  onDone: (toast: string) => void;
  /** A completed remove, with the toast it earns (packet F §3). */
  onRemoved: (toast: string) => void;
  /** Where focus goes when the dialog closes — the one callback that fires
   *  after Radix's FocusScope has let go (see model-access-banner.tsx). */
  onCloseAutoFocus: (event: Event) => void;
}) {
  const paneRef = React.useRef<HarnessLoginPaneHandle>(null);
  // What the door showed, kept through the close animation so the title does
  // not blank while the dialog fades out.
  const shown = React.useRef(target);
  if (target) shown.current = target;
  const shownTarget = target ?? shown.current;
  // A key door whose provider now signs people in (a stale tab: the server refused the pasted token) becomes that
  // provider's sign-in door, in place. Per open: a new target starts from what it is.
  const [swappedTo, setSwappedTo] = React.useState<string | null>(null);
  // Where the last AWS sign-in said it runs, by provider. An AWS sign-in is drawn as the server's (narrow, no
  // sandbox terminal) until the POST answers a run.
  const [sandboxFor, setSandboxFor] = React.useState<string | null>(null);
  const swapped = shownTarget?.kind === "key" && swappedTo === shownTarget.provider.id;
  const t: DoorTarget | null = swapped
    ? { kind: "signin", login: "oidc", provider: { ...shownTarget.provider, sign_in: "oidc" } }
    : shownTarget;

  // The terminal needs the width; Claude's pane always has one, and an AWS pane only when it runs in a sandbox.
  const wide = t?.kind === "signin" && (t.login !== "aws" || sandboxFor === t.provider.id);

  // Lifted out of KeyDoor: the confirm needs its OWN
  // DialogTitle, which only THIS component can set (KeyDoor sits below it).
  //
  // Keyed on TARGET, not `t`: `t` falls back to `shown.current`
  // once the dialog closes, so it never actually becomes null and never
  // changes on a same-provider reopen — the effect below then never re-ran,
  // and a closed confirm (Escape, or a completed Remove) stuck the NEXT open
  // of the same provider on "Remove your token for …?". `target` genuinely
  // goes null while closed, so this resets both then and on any subsequent
  // open (same provider or a different one).
  const [confirmingRemove, setConfirmingRemove] = React.useState(false);
  const targetKeyDoorId = target?.kind === "key" ? target.provider.id : null;
  React.useEffect(() => {
    setConfirmingRemove(false);
    setSwappedTo(null);
  }, [targetKeyDoorId]);

  // A second entrance while the door is open: no second door, the open one
  // takes focus (context openDoor).
  React.useEffect(() => {
    if (focusSeq > 0) document.getElementById(DOOR_ID)?.focus();
  }, [focusSeq]);

  const currentAccess = access?.find((a) => a.provider === t?.provider.id);
  const rawUnreadable = currentAccess?.state === "not_configured" && currentAccess.cause === "store_unreadable";
  // A door already showing its sign-in pane or key form keeps it: a later
  // status refresh that reads the store as unreadable must not unmount the
  // pane (its sign-in run would keep running, and a recovery would mount a
  // second pane that starts another). Latched per open target.
  const doorKey = target ? `${target.kind}:${target.provider.id}` : null;
  const mountedKey = React.useRef<string | null>(null);
  const latched = doorKey !== null && mountedKey.current === doorKey;
  // Closed, the dialog keeps what it last showed through the fade-out: a latched door must not turn into "Could not check".
  const shownUnreadable = React.useRef(false);
  const unreadable = target ? rawUnreadable && !latched : shownUnreadable.current;
  if (target) shownUnreadable.current = unreadable;
  React.useEffect(() => {
    mountedKey.current = unreadable ? null : doorKey;
  }, [doorKey, unreadable]);
  const cause = t && !(rawUnreadable && latched) ? modelConnectionCause(t.provider, currentAccess) : undefined;
  const wasUnreadable = React.useRef(false);
  React.useEffect(() => {
    if (target && wasUnreadable.current && (currentAccess?.state === "live" || currentAccess?.state === "expiring")) onCancel();
    wasUnreadable.current = target !== null && unreadable;
  }, [target, currentAccess?.state, unreadable, onCancel]);
  const [checking, setChecking] = React.useState(false);
  const recheck = async () => {
    setChecking(true);
    try { await onRecheck?.(); } finally { setChecking(false); }
  };
  const signIn = t && t.kind !== "key" ? t : null;
  const oidc = signIn?.login === "oidc" ? signIn : null;
  return (
    <Dialog
      open={target !== null}
      onOpenChange={(next) => {
        if (next) return;
        // Escape and an overlay click close the parent, and the pane's
        // onCancel is child-to-parent: without routing through the pane's own
        // handle a dismissal would orphan a live sign-in run for up to 30
        // minutes.
        if (paneRef.current) paneRef.current.cancel();
        else onCancel();
      }}
    >
      <DialogContent
        id={DOOR_ID}
        onCloseAutoFocus={onCloseAutoFocus}
        className={signIn && !oidc ? "scroll-thin inset-0 top-0 left-0 m-auto h-fit max-h-[92vh] overflow-y-auto" : undefined}
        style={
          signIn && !oidc
            ? { width: `min(96vw, ${wide ? "72rem" : "30rem"})`, maxWidth: `min(96vw, ${wide ? "72rem" : "30rem"})`, translate: "none", transform: "none" }
            : undefined
        }
      >
        {t && <DialogTitle>{unreadable ? CONNECTIONS.COULD_NOT_CHECK : doorTitle(t, confirmingRemove)}</DialogTitle>}
        {cause && (unreadable
          ? <DialogDescription>{cause.line}</DialogDescription>
          : <p className="text-body text-muted-foreground">{cause.line}</p>)}
        {unreadable && <Button variant="outline" disabled={checking} onClick={() => void recheck()}>{CONNECTIONS.RECHECK}</Button>}
        {t && isAzureDoor(t) && target && !unreadable && <AzureDoor key={t.provider.id} provider={t.provider} onCancel={onCancel} />}
        {t?.kind === "key" && !isAzureDoor(t) && target && !unreadable && (
          <KeyDoor
            key={t.provider.id}
            target={t}
            credentialStorage={credentialStorage}
            confirmingRemove={confirmingRemove}
            setConfirmingRemove={setConfirmingRemove}
            onCancel={onCancel}
            onSaved={() => onDone(doorToast(t))}
            onRemoved={onRemoved}
            onSignsIn={() => {
              setSwappedTo(t.provider.id);
              void onRecheck?.();
            }}
          />
        )}
        {swapped && !unreadable && <p role="status" className="text-body text-warning">{OIDC_SIGN_IN.PASTE_REFUSED}</p>}
        {signIn && !unreadable && <SignInHeader target={signIn} forHarnesses={forHarnesses} />}
        {oidc && target && !unreadable && (
          <OidcDoor
            key={oidc.provider.id}
            provider={oidc.provider}
            access={access}
            onRecheck={onRecheck}
            onCancel={onCancel}
            onDone={() => onDone(doorToast(oidc))}
          />
        )}
        {signIn && !oidc && target && !unreadable && (
          <div className="min-w-0">
            {/* The same mark + spinner App.tsx's RouteFallback shows for a
                lazy route: a chunk in flight reads as the console still
                connecting, never as a broken dialog. */}
            <React.Suspense
              fallback={
                <div className="flex min-h-[8rem] items-center justify-center" role="status" aria-live="polite">
                  <Loader2 className="size-5 animate-spin text-muted-foreground" />
                  <span className="sr-only">Loading…</span>
                </div>
              }
            >
              <HarnessLoginPane
                provider={signIn.login}
                modelProvider={signIn.provider.id}
                modelProviderName={providerName(signIn.provider)}
                onFlow={(flow) => setSandboxFor(flow === "sandbox" ? signIn.provider.id : null)}
                paneRef={paneRef}
                onDone={() => onDone(doorToast(signIn))}
                onCancel={onCancel}
              />
            </React.Suspense>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
