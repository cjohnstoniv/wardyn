/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useInRouterContext } from "react-router-dom";
import { AlertTriangle, Eye, EyeOff, GitBranch, Loader2, Lock } from "lucide-react";
import { HttpError } from "../../lib/api/core";
import { secrets as secretsApi, type SecretScope } from "../../lib/api/secrets";
import { SECRET_EXISTS_REASON } from "../../lib/secret-refusals";
import { getErrorMessage } from "../../lib/format";
import { toast } from "../../lib/account-toasts";
import { type Lane, LANE_META, laneOfName, patLaneMeta } from "../../lib/scm-provider";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Textarea } from "../ui/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { Field, fieldHintId } from "../wardyn/form-primitives";
import { Mono } from "../wardyn/code-block";
import { UNSAVED_GUARD } from "../wardyn/copy/shell";
import { Chip } from "../wardyn/primitives";
import { OPERATOR_ONLY_REASON } from "../wardyn/copy";
import { SECRETS_PAGE } from "../wardyn/copy/components";
import { useOperator } from "../wardyn/operator-context";
import { useConsoleMode } from "../wardyn/console-view";
import { useShellSetupStatus } from "../wardyn/model-access-context";
import { PROVIDER_NAME_CHIPS, SECRET_NAME_RE } from "./secrets";

// What a locked name actually means. Not "the clone lane matches this name":
// no Go code maps a host to a secret name. The only reader of the
// git-pat-/ssh-key- prefixes is scmProviderCheck (internal/api/setup.go:865),
// which grades setup posture and gates nothing. A run reaches a credential
// through a grant that names it explicitly — git_pat {host, secret_name},
// ssh_key {host, key_secret_ref}, both required
// (internal/api/runs_scm.go:223-260) — chosen by hand in the New Run wizard's
// git-credential card. The GitHub App is the one place a name is the binding:
// the broker reads the fixed github-app-id / github-app-key
// (cmd/wardynd/main.go:698-699).
export function lockedNameHint(lane: Lane, hasHost: boolean): string {
  if (lane === "app") return "Locked — the GitHub App broker reads this exact secret name.";
  const grant = lane === "ssh" ? "ssh_key" : "git_pat";
  const bound = `A run reaches it through a ${grant} grant that names it (New Run → Access), not through the name itself.`;
  return hasHost ? `Locked — the conventional name for this host. ${bound}` : `Locked. ${bound}`;
}

// Closing the dialog with a typed name or value asks first; the buttons are the unsaved-changes guard's.
export const DISCARD_DRAFT = {
  TITLE: "Clear this draft?",
  BODY: "Closing clears what you entered here.",
};
// A save that fails after its dialog was closed and opened again, or unmounted, is said by name, in a toast. Only a
// refusal proves nothing was saved: after a server error, or no answer, the value may already be held.
export const LATE_SAVE = {
  REFUSED: (name: string) => `${name} was not saved`,
  UNCONFIRMED: (name: string) => `${name} may not have been saved`,
};

// A write-only Add-secret dialog: name Input + value Textarea. The value field is
// cleared after submit and its content is NEVER echoed back anywhere. Exported so
// the New Run wizard can offer "Add secret" inline, and so this screen can reuse
// it (with initialName prefilled) as the "Rotate" action on an existing secret.
export function AddSecretDialog({
  open,
  onOpenChange,
  onSaved,
  onStoredLate,
  existingNames = [],
  initialName = "",
  lockName,
  host,
  lane,
  patBroker = null,
  ownRows = false,
  scope,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  onSaved?: (name: string) => void;
  // A save that outlived its draft (the dialog was closed and opened again before it answered) was stored: a cue to
  // refresh a list. Never onSaved, which callers use to close the dialog and apply the name.
  onStoredLate?: (name: string) => void;
  // The names already stored, so we can warn before silently
  // overwriting one. Optional — callers without the list (e.g. inline in a
  // wizard) simply skip the overwrite warning.
  existingNames?: string[];
  // Prefill the name field (e.g. the proxy setup's "upstream-proxy-url", or
  // this screen's "Rotate" action prefilling the secret being rotated).
  // Optional — defaults to "", preserving existing callers' blank-name behavior.
  initialName?: string;
  // Host-aware locked mode: Name becomes read-only — the
  // operator can never edit it. Optional and additive; omitted, this is
  // exactly today's editable, chip-suggested dialog.
  lockName?: boolean;
  // The host this credential is for. Rendered once, above Name, as a read-only
  // fact block (glyph + host + lane chip) — never as an input, because this
  // dialog only stores a name/value pair: nothing here binds the secret to the
  // host. That binding is per-run, made in the New Run wizard's git-credential
  // card (a git_pat/ssh_key grant naming both the host and the secret). No
  // host, no block — the generic blank-name dialog has nothing to claim.
  host?: string;
  // Which lane chip the fact block shows; defaults to laneOfName(name) so a
  // caller that already knows the locked name doesn't have to re-derive it.
  lane?: Lane;
  // #381 F3: the real WARDYN_GIT_PAT_BROKER switch, for the pat lane's chip.
  // Optional — a caller with no switch value in scope (corp-network-proxy.tsx,
  // whose secret is never a git_pat) gets the 0.7.10 default (on), the same
  // fallback every other unwired surface takes.
  /** The WARDYN_GIT_PAT_BROKER switch; null = not known (loading, failed, or a viewer who cannot read it): the dialog then claims nothing about where a value or a Git token is held. */
  patBroker?: boolean | null;
  // The caller writes into the signed-in person's OWN namespace (PUT
  // /secrets/{name} stores under the caller, never another person), which any
  // signed-in person may do. Only the Secrets screen says so; every other
  // embedding keeps the operator gate below.
  ownRows?: boolean;
  // The namespace to write into, named by the route (the Secrets page passes the one its rows came from). Omitted,
  // PUT /secrets/{name} places the write by the caller's role, as every other embedding has always done.
  scope?: SecretScope;
}) {
  // This dialog is reused everywhere a secret gets written (this screen, the
  // SCM Provider step, the New Run wizard, the setup funnel) — gating its own
  // Save is the one chokepoint that covers all of them, so none of those
  // callers need their own copy of this check.
  const mayWrite = useOperator() || ownRows;
  const [name, setName] = React.useState(initialName);
  const [value, setValue] = React.useState("");
  // Masked at entry, revealed only on request: a write-only store should not
  // put the plaintext on screen while it is typed (shoulder-surf + screen
  // shares). -webkit-text-security is the only way to mask a multiline value
  // (PEM keys need the textarea); Firefox ignores it and degrades to
  // plaintext — cosmetic masking, not a security boundary either way.
  const [reveal, setReveal] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const [saving, setSaving] = React.useState(false);
  // Require an explicit confirm-overwrite click when the typed name
  // already exists, so a save never silently clobbers a secret in use by runs.
  const [confirmOverwrite, setConfirmOverwrite] = React.useState(false);
  const [confirmDiscard, setConfirmDiscard] = React.useState(false);
  // Each open or close starts a new draft. A save remembers the draft it began in, so one that finishes after the
  // dialog was closed and opened again never clears, closes or reports into the draft typed since.
  const draft = React.useRef(0);
  // A name the server already held although existingNames did not have it (the list was read before someone else
  // stored it): the save asks before replacing it, exactly as for a listed name.
  const [foundExisting, setFoundExisting] = React.useState("");

  React.useEffect(() => {
    draft.current += 1;
    if (!open) {
      // A closed dialog keeps no typed value.
      setValue("");
      return;
    }
    setFoundExisting("");
    setName(initialName);
    setValue("");
    setReveal(false);
    setError(null);
    setSaving(false);
    setConfirmOverwrite(false);
    setConfirmDiscard(false);
  }, [open, initialName]);
  // Unmounting (the page was left) ends the draft too, so a save still in flight answers as a late one.
  React.useEffect(() => () => void (draft.current += 1), []);

  // PUT is an upsert server-side: storing a name that already exists overwrites
  // its value. Detect that case (exact match on the trimmed name) so we can warn.
  const trimmed = name.trim();
  const isOverwrite = existingNames.includes(trimmed) || (!!foundExisting && foundExisting === trimmed);
  const resolvedLane: Lane = lane ?? laneOfName(trimmed);
  // A blank-name open offers suggestions; it also says where model keys go, since those names are refused here.
  const suggest = !initialName && !lockName;
  // The User view's pointer names the "Your model connections" card, which is on the page only where the
  // deployment has a provider block (an empty one included); with none there is nowhere to point.
  const adminView = useAdminView();
  const hasModelConnections = useShellSetupStatus().status?.model_providers != null;
  const modelKeysHint = adminView ? SECRETS_PAGE.MODEL_KEYS_HINT.ADMIN : hasModelConnections ? SECRETS_PAGE.MODEL_KEYS_HINT.USER : undefined;
  const nameHint = lockName ? lockedNameHint(resolvedLane, !!host) : suggest ? modelKeysHint : undefined;
  // #381 F3: pat's meta depends on the real switch; app/ssh keep LANE_META.
  // An unknown switch gets a plain "PAT" chip: brokered or in-sandbox would be a claim.
  const resolvedLaneMeta =
    resolvedLane !== "pat" ? LANE_META[resolvedLane] : patBroker === null ? { ...patLaneMeta(true), label: "PAT", tooltip: "", tone: "neutral" as const } : patLaneMeta(patBroker);
  // Editing the name clears any prior overwrite acknowledgement.
  React.useEffect(() => {
    setConfirmOverwrite(false);
  }, [trimmed]);

  const save = async () => {
    setError(null);
    const n = name.trim();
    if (!SECRET_NAME_RE.test(n)) {
      setError("Invalid name: lowercase alphanumerics, '.', '_', '-' (cannot start/end with these).");
      return;
    }
    if (!value) {
      setError("Value is required.");
      return;
    }
    // First Save attempt on an existing name asks for explicit confirmation;
    // the button text flips to "Overwrite secret" and a second click proceeds.
    if (isOverwrite && !confirmOverwrite) {
      setConfirmOverwrite(true);
      return;
    }
    setSaving(true);
    // A save in flight takes the discard prompt down with it: nothing closes until the save answers.
    setConfirmDiscard(false);
    const mine = draft.current;
    try {
      // Create-only unless the person has said to replace: the list behind isOverwrite can be stale.
      await secretsApi.setSecret(n, value, { scope, createOnly: !confirmOverwrite });
      // Stored either way; a dialog closed and opened again since holds a new draft, which this save leaves alone.
      if (draft.current !== mine) {
        onStoredLate?.(n);
        return;
      }
      // Clear the value immediately — never retain or echo it.
      setValue("");
      onOpenChange(false);
      onSaved?.(n);
    } catch (e) {
      const why = getErrorMessage(e, "Failed to store secret.");
      if (draft.current !== mine) {
        // Not the new draft's error: said by name, so it is neither lost nor shown against the new draft.
        const refused = e instanceof HttpError && e.status >= 400 && e.status < 500;
        toast.error(refused ? LATE_SAVE.REFUSED(n) : LATE_SAVE.UNCONFIRMED(n), { description: why });
        return;
      }
      if (e instanceof HttpError && e.status === 409 && e.reason === SECRET_EXISTS_REASON) {
        setFoundExisting(n);
        setSaving(false);
        return;
      }
      setError(why);
      setSaving(false);
    }
  };

  // Typed text that closing would lose. Nothing closes while a save is in flight.
  const dirty = value !== "" || name !== initialName;
  // A prompt left up while the typed text is removed again has nothing left to ask about.
  React.useEffect(() => {
    if (!dirty) setConfirmDiscard(false);
  }, [dirty]);
  const requestClose = () => {
    if (saving) return;
    if (dirty) setConfirmDiscard(true);
    else onOpenChange(false);
  };

  return (
    <Dialog open={open} onOpenChange={(next) => (next ? onOpenChange(true) : requestClose())}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{isOverwrite ? "Rotate secret" : "Add secret"}</DialogTitle>
          <DialogDescription>
            {lockName
              ? "The value is write-only — it can be replaced or removed, never read back."
              : patBroker === null
                ? "The value is stored write-only: it is never returned by the API or shown again."
                : "The value is stored write-only: it is never returned by the API or shown again. It stays in Wardyn, unless a run delivers it as a variable or a file inside its sandbox."}
            {!lockName && patBroker === false && " With the token broker off, a stored Git token is handed to git inside the sandbox."}
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-4 py-1">
          {/* Read-only fact, never an input, and the one place the host appears
              on screen — the hint below deliberately says "this host" rather
              than repeating it. */}
          {host && (
            <div className="flex items-center gap-2.5">
              <div className="flex size-8 shrink-0 items-center justify-center rounded-lg border border-border text-muted-foreground">
                <GitBranch className="size-4" />
              </div>
              <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1">
                <Mono className="text-sm text-foreground [overflow-wrap:anywhere]">{host}</Mono>
                <Chip tone={resolvedLaneMeta.tone} title={resolvedLaneMeta.tooltip}>
                  {resolvedLaneMeta.label}
                </Chip>
              </div>
            </div>
          )}
          <Field
            label="Name"
            htmlFor="secret-name"
            required
            hint={nameHint}
          >
            {/* Suggestions only on a blank-name open (a fresh "Add secret", not a
                rotate/fix-flow or locked open that already knows what it wants) —
                prefill the name only, never a value. */}
            {suggest && (
              <ProviderNameChips
                onPick={(n) => {
                  if (!saving) setName(n);
                }}
              />
            )}
            <Input
              id="secret-name"
              placeholder="npm-token"
              // Field wires its hint only to a single child; the chips make two.
              aria-describedby={nameHint ? fieldHintId("secret-name") : undefined}
              value={name}
              // Guarded, not just the readOnly attribute below: readOnly stops a
              // real user's keystrokes, but a dispatched change event still
              // reaches a controlled input's onChange. Locked means locked, and a save in flight holds the
              // draft it sent: an edit made then would be cleared, unsaved, when the save answers.
              onChange={(e) => {
                if (!lockName && !saving) setName(e.target.value);
              }}
              // Enter submits from this single-line field; the Value textarea keeps its newlines.
              onKeyDown={(e) => {
                if (e.key !== "Enter" || e.nativeEvent.isComposing) return;
                e.preventDefault();
                // A held key repeats: it must not walk through the overwrite confirmation by itself.
                if (e.repeat) return;
                if (mayWrite && !saving && name.trim() && value) void save();
              }}
              className="font-mono"
              autoComplete="off"
              readOnly={lockName || saving}
              aria-readonly={lockName || saving}
              required
            />
          </Field>
          <Field
            label="Value"
            htmlFor="secret-value"
            required
            // Locked mode's DialogDescription already states the write-only fact
            // above — repeating "never displayed again" here would say it twice.
            hint={lockName ? undefined : "This field is cleared on save and the value is never displayed again."}
          >
            <div className="relative">
              <Textarea
                id="secret-value"
                placeholder="sk-…"
                value={value}
                // Held while a save is in flight, as the Name field is.
                onChange={(e) => {
                  if (!saving) setValue(e.target.value);
                }}
                readOnly={saving}
                rows={3}
                spellCheck={false}
                autoComplete="off"
                className="font-mono text-xs pr-9"
                style={reveal ? undefined : ({ WebkitTextSecurity: "disc" } as React.CSSProperties)}
                required
              />
              <button
                type="button"
                onClick={() => setReveal((r) => !r)}
                aria-label={reveal ? "Hide value" : "Show value"}
                aria-pressed={reveal}
                className="absolute right-2 top-2 text-muted-foreground hover:text-foreground"
              >
                {reveal ? <EyeOff className="size-4" aria-hidden /> : <Eye className="size-4" aria-hidden />}
              </button>
            </div>
          </Field>
          {/* Warn when the name already exists so the operator
              doesn't silently overwrite a secret currently referenced by runs. */}
          {isOverwrite && !error && <SecretOverwriteWarning name={trimmed} />}
          {/* ui-secretsPolicies-2: role="alert" (an implicit aria-live region)
              plus wiring into the Save button's aria-describedby below —
              this fires on every rejected save, a far more common path than
              the operator-reason paragraph, but was previously visual-only. */}
          {error && (
            <div
              id="add-secret-error"
              role="alert"
              className="rounded-lg border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger"
            >
              {error}
            </div>
          )}
          {!mayWrite && (
            <p id="add-secret-operator-reason" className="text-xs font-medium text-warning">
              {OPERATOR_ONLY_REASON}
            </p>
          )}
        </div>

        {confirmDiscard && (
          <div role="alert" className="rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2 text-xs">
            <p className="font-medium text-foreground">{DISCARD_DRAFT.TITLE}</p>
            <p className="mt-1 text-muted-foreground">{DISCARD_DRAFT.BODY}</p>
            <div className="mt-2 flex justify-end gap-2">
              <Button size="sm" variant="ghost" onClick={() => setConfirmDiscard(false)}>
                {UNSAVED_GUARD.STAY}
              </Button>
              <Button
                size="sm"
                variant="destructive"
                onClick={() => {
                  setConfirmDiscard(false);
                  onOpenChange(false);
                }}
              >
                {UNSAVED_GUARD.LEAVE}
              </Button>
            </div>
          </div>
        )}
        <DialogFooter>
          <Button variant="ghost" disabled={saving} onClick={requestClose}>
            Cancel
          </Button>
          <Button
            onClick={save}
            disabled={!mayWrite || saving || !name.trim() || !value}
            aria-describedby={
              [error ? "add-secret-error" : undefined, !mayWrite ? "add-secret-operator-reason" : undefined]
                .filter(Boolean)
                .join(" ") || undefined
            }
            variant={isOverwrite && confirmOverwrite ? "destructive" : "default"}
          >
            {saving ? <Loader2 className="size-4 animate-spin" /> : <Lock className="size-4" />}
            {isOverwrite ? (confirmOverwrite ? "Overwrite secret" : "Save (overwrites)") : "Save secret"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// The warning before a save replaces a stored secret's value. Exported for the proxy setup's direct save, which asks
// the same question when the server finds its secret name already taken.
export function SecretOverwriteWarning({ name }: { name: string }) {
  return (
    <div className="flex items-start gap-2 rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2 text-xs text-warning">
      <AlertTriangle className="mt-0.5 size-3.5 shrink-0" />
      <span>
        A secret named <span className="font-mono">{name}</span> already exists. Saving
        will overwrite its value for every run that references it. This cannot be undone.
      </span>
    </div>
  );
}

// Where a model key goes depends on the view: an admin's Settings has Model providers, a person's has their own
// model connections. The dialog is also rendered outside a router (component tests), where no URL names a view.
export function useAdminView(): boolean {
  const routed = useInRouterContext();
  // `routed` cannot change while a tree stays mounted, so the same hook runs on every render.
  // eslint-disable-next-line react-hooks/rules-of-hooks
  return routed ? useConsoleMode() === "admin" : false;
}

// A row of common secret-name suggestions (toggle-button styling matches the
// Policy panel's template chips). Clicking one sets the
// Name field verbatim; "Custom…" clears it back to blank for a hand-typed name.
// Never touches the Value field.
export function ProviderNameChips({ onPick }: { onPick: (name: string) => void }) {
  return (
    <div className="flex flex-wrap gap-1.5">
      {PROVIDER_NAME_CHIPS.map((n) => (
        <button
          key={n}
          type="button"
          onClick={() => onPick(n)}
          className="rounded-md border border-border px-2 py-1 font-mono text-meta text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
        >
          {n}
        </button>
      ))}
      <button
        type="button"
        onClick={() => onPick("")}
        className="rounded-md border border-dashed border-border px-2 py-1 text-meta text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
      >
        Custom…
      </button>
    </div>
  );
}
