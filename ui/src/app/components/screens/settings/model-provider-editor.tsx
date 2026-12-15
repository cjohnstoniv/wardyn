/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The provider editor: #537 (MP-19a) built the kind step, the form, "Use
// with", and Remove for the key and endpoint kinds; #538 (MP-19b) adds Amazon
// Bedrock (E3 — the "How people sign in" SSO/Bearer choice, and, SSO only, the
// AWS IAM Identity Center block) and Claude subscription (E4 — disabled with
// its reason on the kind step until the sign-in image resolves). Drawn by
// docs/design/model-providers-mock/provider-editor.html and, for #538,
// mp-packet-B.html's own E1–E9 (owner-approved 2026-09-22); every string is
// lib/model-providers-copy.ts's. Configuration only — there is no key,
// token or sign-in field: each person adds or signs in with their own.
//
// A self-contained dialog: the host (Settings → Model providers, #536) hands
// it the GET /model-providers snapshot it rendered from, and re-reads after
// onSaved. Every write is the WHOLE document with that snapshot's If-Match.
import * as React from "react";
import { Loader2 } from "lucide-react";
import { toast } from "../../../lib/account-toasts";
import { getExpectedPrincipal, HttpError } from "../../../lib/api/core";
import { modelProviders, type ModelProvidersList } from "../../../lib/api/model-providers";
import { AVAILABILITY } from "../../../lib/availability-copy";
import { getErrorMessage } from "../../../lib/format";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import { MODEL_PROVIDERS, PROVIDER_EDITOR, PROVIDERS } from "../../../lib/model-providers-copy";
import { type ModelProvider } from "../../../lib/types/site";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../../ui/alert-dialog";
import { Button, buttonVariants } from "../../ui/button";
import { DANGER_OUTLINE, INLINE_ACTIONS, STICKY_FOOTER } from "../../wardyn/form-actions";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
} from "../../ui/dialog";
import {
  AvailabilityControl,
  AvailabilityDraft,
  AvailabilityHeldError,
  writeAvailability,
  type AvailabilityDraftValue,
} from "../../wardyn/availability-control";
import { Chip } from "../../wardyn/primitives";
import { SavedElsewhereBanner } from "../../wardyn/saved-elsewhere-banner";
import { useDiscardReload } from "../../wardyn/use-discard-reload";
import { useDeferredBusy } from "../../../lib/use-deferred-busy";
import { modelListProblems } from "./model-provider-models-draft";
import { SavedWarning } from "./model-provider-azure";
import {
  addressChanged,
  draftFrom,
  editorProvidesLine,
  isAzure,
  isEndpoint,
  isLocal,
  newDraft,
  oidcChange,
  providerFrom,
  type HarnessRow,
  type ProviderDraft,
} from "./model-provider-draft";
import { KindStep, ProviderFields } from "./model-provider-fields";

export interface ModelProviderEditorProps {
  // The GET /model-providers read the host rendered from: the document a save
  // replaces, its ETag, and each provider's connected-people count (E9).
  list: ModelProvidersList;
  // The stored provider to edit, or null to add one (starting at the kind step).
  editing: ModelProvider | null;
  // The catalog agents a provider can serve, in catalog order.
  harnesses: HarnessRow[];
  // The agents whose roster default this provider is (E8).
  defaultFor?: string[];
  // Whether the Claude sign-in image resolves right now (/setup/status's
  // claude_signin_image check) — E4's kind-step gate (QB-5). Defaults true
  // (fail open): an older host or a status read still in flight never blocks
  // the option on a false negative — the server's own E4 refusal at Save is
  // the real gate this only previews.
  subscriptionAvailable?: boolean;
  onClose: () => void;
  // A write landed (or the admin chose to reload after a 412): close and re-read.
  onSaved: () => void;
}

type Confirm = "address" | "remove" | null;

const editedText = (draft: ProviderDraft, audience: AvailabilityDraftValue) => JSON.stringify({ ...draft, audience }, null, 2);

export function ModelProviderEditor({
  list: listProp,
  editing: editingProp,
  harnesses,
  defaultFor = [],
  subscriptionAvailable = true,
  onClose,
  onSaved,
}: ModelProviderEditorProps) {
  // A new provider asks who gets it (#923 decision 4): the choice is held
  // here, and Save writes it once the provider exists. If that list write is
  // refused, the editor stays open on the saved provider, with the snapshot
  // the save answered, so a further Save is an edit and not a stale create.
  const [audience, setAudience] = React.useState<AvailabilityDraftValue>({ restricted: false, audiences: [] });
  const [partial, setPartial] = React.useState<{ list: ModelProvidersList; provider: ModelProvider; message: string; warnings?: string[]; held?: boolean } | null>(
    null,
  );
  const list = partial?.list ?? listProp;
  const editing = partial?.provider ?? editingProp;
  // Once the create landed, closing must re-read even without another save.
  const close = partial ? onSaved : onClose;
  const [draft, setDraft] = React.useState<ProviderDraft | null>(() => (editing ? draftFrom(editing, harnesses) : null));
  // What the editor opened on (an existing provider), or the kind picked (a new one): the baseline for the unsaved guard.
  const [baseline, setBaseline] = React.useState<string | null>(() => (editing ? editedText(draftFrom(editing, harnesses), audience) : null));
  const [saving, setSaving] = React.useState(false);
  const [refused, setRefused] = React.useState<string | null>(null);
  // The field the server's refusal named ("oidc.issuer"): outlined beside the alert.
  const [refusedAt, setRefusedAt] = React.useState<string | null>(null);
  const [stale, setStale] = React.useState<string | null>(null);
  // Discard reads /me and then closes this editor to read the list again: the fields stay read-only until it does.
  const [reloading, setReloading] = React.useState(false);
  const discardReload = useDiscardReload(onSaved);
  const discard = () => {
    if (reloading) return; // the reload is already out
    setReloading(true);
    discardReload();
  };
  const [confirm, setConfirm] = React.useState<Confirm>(null);
  // A new provider's Save is two writes, and `saving` covers only the first: this covers both, so the form is
  // read-only until the second answers and a refused one finds the draft as it was sent.
  const [submitting, setSubmitting] = React.useState(false);
  const { disabled: busy, showSpinner } = useDeferredBusy(saving || submitting);

  const stored = list.providers.providers ?? [];
  const title = editing ? editing.name || MODEL_PROVIDERS.KIND[editing.kind] : MODEL_PROVIDERS.ADD_CTA;
  // A local model server's person adds a token (or nothing), never a key.
  const kind = editing?.kind ?? draft?.kind ?? "custom_endpoint";
  const keyKind = !(isEndpoint(kind) || isLocal(kind));

  const write = async (next: ModelProvider[], opts: { restricted?: boolean } = {}) => {
    const doc = { providers: next };
    setSaving(true);
    setRefused(null);
    setRefusedAt(null);
    try {
      return await (opts.restricted ? modelProviders.putModelProviders(doc, list.etag, opts) : modelProviders.putModelProviders(doc, list.etag));
    } catch (e) {
      if (e instanceof HttpError && e.status === 400) {
        setRefused(e.message);
        setRefusedAt(e.field || null);
      }
      else if (e instanceof HttpError && e.status === 412) setStale(JSON.stringify(doc, null, 2));
      else toast.error(getErrorMessage(e));
      return null;
    } finally {
      setSaving(false);
    }
  };

  // Leaving with edits that were not saved asks first. The draft holds names and settings only, never a credential.
  const edited = draft ? editedText(draft, audience) : "";
  useUnsavedGuard("model-provider-editor", draft !== null && edited !== baseline, () => edited);

  const candidate = () => providerFrom(draft!, editing, stored.map((p) => p.id));

  const save = async () => {
    const person = getExpectedPrincipal();
    const next = candidate();
    const rows = editing ? stored.map((p) => (p.id === editing.id ? next : p)) : [...stored, next];
    const snap = await write(rows, !editing && audience.restricted ? { restricted: true } : {});
    if (!snap) return;
    if (!editing) {
      try {
        await writeAvailability("model_provider", next.id, audience, person, audience.restricted);
      } catch (e) {
        const provider = snap.providers.providers?.find((p) => p.id === next.id) ?? next;
        setPartial({ list: { ...list, ...snap }, provider, message: getErrorMessage(e), warnings: snap.model_provider_warnings, held: e instanceof AvailabilityHeldError });
        // The row is saved now, with identity as the draft has it: later edits compare against that.
        const kept: ProviderDraft = {
          ...draft!,
          gatewaySaved: provider.gateway_identity
            ? { baseUrl: provider.base_url ?? "", audience: provider.gateway_identity.audience, inspect: provider.gateway_identity.inspection === "gateway" }
            : null,
        };
        setDraft(kept);
        setBaseline(editedText(kept, audience));
        return;
      }
    }
    const warnings = snap.model_provider_warnings;
    if (warnings) {
      setPartial({ list: { ...list, ...snap }, provider: snap.providers.providers?.find((p) => p.id === next.id) ?? next, message: "", warnings });
      setBaseline(edited);
      setConfirm(null);
      return;
    }
    toast.success(PROVIDER_EDITOR.SAVED_TOAST);
    onSaved();
  };

  const submit = async () => {
    setSubmitting(true);
    try {
      await save();
    } finally {
      setSubmitting(false);
    }
  };

  const remove = async () => {
    if (await write(stored.filter((p) => p.id !== editing?.id))) onSaved();
  };

  // How many people hold a credential for it — what rule 8 would delete (E9).
  const n = editing ? (list.connected[editing.id] ?? 0) : 0;
  const azure = isAzure(kind);
  // Saved with advisories and nothing else to do: the form is read-only and the one action is Done.
  const saved = !!partial?.warnings && !partial.message;
  const onSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    // Rule 8 asks first only when someone would lose a credential (decision 2).
    if (editing && n > 0 && addressChanged(editing, candidate())) {
      setConfirm("address");
      return;
    }
    void submit();
  };

  // A sign-in change on its own says what it deletes in its own words; with another address change beside it
  // the address wording stands, and either way the count and the deletion are the same.
  const signInChange = (() => {
    if (!editing || !draft) return null;
    const next = candidate();
    const change = oidcChange(editing, next);
    return change && !addressChanged({ ...editing, oidc: undefined }, { ...next, oidc: undefined }) ? change : null;
  })();
  const O = PROVIDER_EDITOR.OIDC;
  const addressBody =
    signInChange === "to_sign_in"
      ? n === 1 ? O.TO_SIGN_IN_ONE : O.TO_SIGN_IN(n)
      : signInChange === "to_paste"
        ? n === 1 ? O.TO_PASTE_ONE : O.TO_PASTE(n)
        : signInChange === "edited"
          ? n === 1 ? O.CONFIRM_BODY_ONE : O.CONFIRM_BODY(n)
          : azure
            ? n === 1 ? PROVIDER_EDITOR.ADDRESS_BODY_SIGNIN_ONE : PROVIDER_EDITOR.ADDRESS_BODY_SIGNIN(n)
            : n === 1
      ? keyKind
        ? PROVIDER_EDITOR.ADDRESS_BODY_KEY_ONE
        : PROVIDER_EDITOR.ADDRESS_BODY_ONE
      : keyKind
        ? PROVIDER_EDITOR.ADDRESS_BODY_KEY(n)
        : PROVIDER_EDITOR.ADDRESS_BODY(n);
  const blockedFor = defaultFor[0] && (harnesses.find((h) => h.id === defaultFor[0])?.display ?? defaultFor[0]);

  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      {/* The kind step has no description line; say so rather than let Radix
          point aria-describedby at nothing. */}
      <DialogContent {...(!draft && { "aria-describedby": undefined })}>
        <DialogHeader>
          <div className="flex flex-wrap items-center gap-2">
            <DialogTitle>{title}</DialogTitle>
            {editing && <Chip tone="neutral">{MODEL_PROVIDERS.KIND[editing.kind]}</Chip>}
          </div>
          {draft && <DialogDescription>{editorProvidesLine(draft.kind, draft.oidcOn)}</DialogDescription>}
        </DialogHeader>

        {!draft ? (
          <KindStep
            onPick={(kind) => {
              const d = newDraft(kind, harnesses);
              setDraft(d);
              setBaseline(editedText(d, audience));
            }}
            onCancel={onClose}
            subscriptionAvailable={subscriptionAvailable}
            kindsAvailable={list.kindsAvailable}
            entraLoginConfigured={list.entraLoginConfigured === true}
          />
        ) : (
          <form className="space-y-4" onSubmit={onSubmit}>
            {partial?.warnings && <SavedWarning warnings={partial.warnings} />}
            {partial?.message && (
              <div role="alert" className="flex flex-col gap-1 rounded-lg bg-danger-subtle p-3 text-body text-danger">
                <b className="font-semibold">{partial.held ? AVAILABILITY.CREATE_HELD_TITLE : AVAILABILITY.CREATE_PARTIAL_TITLE}</b>
                <span>{partial.message}</span>
                <span>
                  {partial.held
                    ? audience.restricted
                      ? AVAILABILITY.CREATE_HELD_RESTRICTED
                      : AVAILABILITY.CREATE_HELD_EVERYONE
                    : audience.restricted
                      ? AVAILABILITY.CREATE_PARTIAL_RESTRICTED
                      : AVAILABILITY.CREATE_PARTIAL_EVERYONE}
                </span>
              </div>
            )}
            <fieldset disabled={busy || reloading || saved} className="m-0 min-w-0 space-y-4 border-0 p-0">
              <ProviderFields
                draft={draft}
                setDraft={setDraft}
                harnesses={harnesses}
                refused={refused}
                refusedAt={refusedAt}
                editing={editing}
                people={n}
                gatewayIssuer={list.gatewayIssuer}
                gatewayJwksPath={list.gatewayJwksPath}
                ssoGateway={list.gatewayIdentityBedrockSso === true}
              />
            </fieldset>
            {/* After Use with, above the footer (#923 editors.html section 2). An
                existing provider's list writes at once, never through Save. */}
            <div className="border-t border-border pt-4">
              {editing ? (
                <AvailabilityControl
                  kind="model_provider"
                  value={editing.id}
                  onlyHint={AVAILABILITY.MODEL_PROVIDER_ONLY_HINT}
                  note={AVAILABILITY.MODEL_PROVIDER_NOTE}
                />
              ) : (
                <AvailabilityDraft
                  draft={audience}
                  onChange={setAudience}
                  disabled={busy || reloading}
                  onlyHint={AVAILABILITY.MODEL_PROVIDER_ONLY_HINT}
                  note={AVAILABILITY.MODEL_PROVIDER_NOTE}
                />
              )}
            </div>
            {refused && (
              <div role="alert" className="rounded-lg border border-danger/30 bg-danger-subtle p-3 text-body text-danger">
                <b className="font-semibold">{PROVIDERS.SAVE_REFUSED_TITLE_ONE}</b>
                <p className="mt-0.5">{refused}</p>
              </div>
            )}
            {stale && <SavedElsewhereBanner documentText={stale} onDiscard={discard} />}
            {/* Sticky: on a phone the sign-in fields make this dialog scroll, and Save must stay in reach. */}
            <div data-testid="provider-editor-footer" className={`${INLINE_ACTIONS} ${STICKY_FOOTER}`}>
              {editing && !saved && (
                <Button type="button" variant="outline" className={`mr-auto ${DANGER_OUTLINE}`} disabled={busy || reloading} onClick={() => setConfirm("remove")}>
                  {PROVIDER_EDITOR.REMOVE}
                </Button>
              )}
              {!saved && (
                <Button type="button" variant="ghost" onClick={close}>
                  {PROVIDER_EDITOR.CANCEL}
                </Button>
              )}
              {saved ? (
                <Button type="button" onClick={close}>
                  {PROVIDER_EDITOR.DONE}
                </Button>
              ) : (
                <Button type="submit" disabled={busy || reloading || audience.pending || modelListProblems(draft, harnesses).length > 0}>
                  {showSpinner && <Loader2 className="size-4 animate-spin" aria-hidden="true" />}
                  {PROVIDER_EDITOR.SAVE}
                </Button>
              )}
            </div>
          </form>
        )}

        <AlertDialog open={confirm !== null} onOpenChange={(open) => !open && setConfirm(null)}>
          <AlertDialogContent className="sm:max-w-md">
            <AlertDialogHeader>
              <AlertDialogTitle>
                {confirm === "address"
                  ? signInChange
                    ? O.CONFIRM_TITLE(title)
                    : PROVIDER_EDITOR.ADDRESS_TITLE(title)
                  : PROVIDER_EDITOR.DELETE_TITLE(title)}
              </AlertDialogTitle>
              <AlertDialogDescription>
                {confirm === "address"
                  ? addressBody
                  : blockedFor
                    ? PROVIDER_EDITOR.DELETE_BLOCKED(title, blockedFor)
                    : azure
                      ? PROVIDER_EDITOR.DELETE_BODY_SIGNIN
                    : keyKind
                      ? PROVIDER_EDITOR.DELETE_BODY_KEY
                      : PROVIDER_EDITOR.DELETE_BODY}
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel className={buttonVariants({ variant: "ghost" })}>{PROVIDER_EDITOR.CANCEL}</AlertDialogCancel>
              {confirm === "address" ? (
                <AlertDialogAction onClick={() => void save()}>{PROVIDER_EDITOR.SAVE}</AlertDialogAction>
              ) : (
                <AlertDialogAction
                  className={buttonVariants({ variant: "destructive" })}
                  disabled={!!blockedFor}
                  onClick={() => void remove()}
                >
                  {PROVIDER_EDITOR.REMOVE}
                </AlertDialogAction>
              )}
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      </DialogContent>
    </Dialog>
  );
}
