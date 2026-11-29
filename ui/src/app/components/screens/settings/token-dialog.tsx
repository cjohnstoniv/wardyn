/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one dialog both token cards end in (#1508, mock M-SVC v2): the form that asks for a name and a lifetime,
// then the show-once reveal of the plaintext. A claim ("Claim your token") and a mint ("Mint a token for
// {name}") differ only in their wording and in the request the card hands in.
//
// The token lives only in this component's state. The card renders the dialog while it is open and drops it
// on close, so the plaintext goes with the component: it is never in a card's state, a prop, the URL, the
// storage or a toast, and nothing can read it back. `submit` is the card's request; the dialog keeps its answer.
//
// Close rules, as drawn: Esc, Done and the X behave alike. With nothing copied the first press only warns
// and the token stays; the second closes. A click outside never closes a token. A refusal keeps the dialog
// open with the server's sentence; a stale answer leaves only Close.
import * as React from "react";
import { Button } from "../../ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../ui/dialog";
import { Input } from "../../ui/input";
import { Label } from "../../ui/label";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../../ui/select";
import { HttpError } from "../../../lib/api/core";
import type { ApiToken } from "../../../lib/types/service-identities";
import { useCopyToClipboard } from "../../../lib/use-copy-to-clipboard";
import { Field, fieldHintId } from "../../wardyn/form-primitives";
import { answeredSentence, STATES } from "../../wardyn/states";
import { dayOf, inWords, lifetimeWords, ROLE_WORDS, TOKEN_DIALOG as T } from "../../wardyn/copy/service-tokens";

const DAY = 86_400;
const DEFAULT_LIFETIME = 90 * DAY;
// The server's reason for a name it refuses; the field is marked invalid, the sentence stays the server's.
const NAME_INVALID_REASON = "api_token_name_invalid";

/** The request body of a claim or a mint. `ttl_seconds` is absent for "Longest the server allows". */
export interface TokenRequest {
  name: string;
  ttl_seconds?: number;
  /** Absent for a token that calls the Wardyn API. */
  kind?: "inbound" | "assistant";
}

export interface TokenDialogProps {
  kind: "claim" | "mint";
  /** The service identity's name (mint); absent for a person's own token. */
  service?: string;
  /** The invitation's token lifetime limit in seconds (claim); absent when it sets none. */
  limitSeconds?: number;
  /** The name of the token a claim revokes (claim); absent when it replaces none. */
  replaces?: string;
  initialName: string;
  /** Runs the request. The dialog keeps the answer; the card must not. */
  submit: (body: TokenRequest) => Promise<ApiToken>;
  /** The request succeeded. Carries nothing: the card refreshes its list. */
  onCreated: () => void;
  /** A request was refused. True makes the dialog final (only Close), for an answer that will not change. */
  onRefused: (e: HttpError) => boolean | Promise<boolean>;
  /** The dialog is closed; `created` says whether a token was made. Carries nothing else. */
  onClose: (created: boolean) => void;
  /** Where focus goes when the dialog closes: the button that opened it, or the card's heading. */
  restoreFocus: () => void;
}

interface Reveal {
  token: string;
  name: string;
  expiresAt: string | null;
  /** "service:ci-nightly" for a mint; null for a claim, which acts as the claimer. */
  principal: string | null;
  role: string;
  clamped: boolean;
  /** The minted token is an assistant token. */
  assistant: boolean;
}

interface Refusal {
  text: string;
  nameInvalid: boolean;
  final: boolean;
}

function lifetimeOptions(kind: "claim" | "mint", limit: number | undefined, wide = false, assistant = false): [number, string][] {
  // An assistant token lives at most 30 days.
  if (assistant) return [[7 * DAY, T.OPT_7_DAYS], [30 * DAY, T.OPT_30_DAYS]];
  const base: [number, string][] = [
    [7 * DAY, T.OPT_7_DAYS],
    [30 * DAY, T.OPT_30_DAYS],
    [90 * DAY, T.OPT_90_DAYS],
  ];
  if (kind === "mint" && !wide) return base;
  base.push([365 * DAY, T.OPT_1_YEAR]);
  if (!limit) return [...base, [0, T.OPT_LONGEST]];
  const within = base.filter(([s]) => s <= limit);
  return within.some(([s]) => s === limit) ? within : [...within, [limit, lifetimeWords(limit)]];
}

export function TokenDialog(props: TokenDialogProps) {
  const { kind, service = "", limitSeconds, replaces, initialName, submit, onCreated, onRefused, onClose, restoreFocus } = props;
  const uid = React.useId();
  const [name, setName] = React.useState(initialName);
  const [ttl, setTtl] = React.useState(kind === "claim" && limitSeconds ? limitSeconds : DEFAULT_LIFETIME);
  // What a minted token is for: the Wardyn API (the default), calling inbound ports, or an assistant's read-only tools
  // (a person's own token only). A claim is always the API's.
  const [use, setUse] = React.useState<"api" | "inbound" | "assistant">("api");
  const [phase, setPhase] = React.useState<"form" | "busy" | "reveal">("form");
  const [nameError, setNameError] = React.useState("");
  const [refusal, setRefusal] = React.useState<Refusal | null>(null);
  const [reveal, setReveal] = React.useState<Reveal | null>(null);
  const [warned, setWarned] = React.useState(false);
  const { copied, copy } = useCopyToClipboard(null);
  const inFlight = React.useRef(false);
  const copyRef = React.useRef<HTMLButtonElement>(null);
  const doneRef = React.useRef<HTMLButtonElement>(null);
  const submitRef = React.useRef<HTMLButtonElement>(null);
  const closeRef = React.useRef<HTMLButtonElement>(null);

  // Input does not forward a ref under React 18, so the name field is found by its id.
  const focusName = () => document.getElementById(`${uid}-name`)?.focus();
  const isClaim = kind === "claim";
  // A mint with no service identity is the person's own token: it acts as them, as a claim does.
  const own = !isClaim && !service;
  const created = reveal !== null;

  const send = async () => {
    if (inFlight.current) return;
    const trimmed = name.trim();
    if (!trimmed) {
      setNameError(T.NAME_REQUIRED);
      setRefusal(null);
      focusName();
      return;
    }
    inFlight.current = true;
    setNameError("");
    setRefusal(null);
    setPhase("busy");
    try {
      const tok = await submit({ name: trimmed, ...(ttl > 0 && { ttl_seconds: ttl }), ...(use !== "api" && { kind: use }) });
      const life = tok.expires_at ? Date.parse(tok.expires_at) - Date.parse(tok.created_at) : 0;
      setReveal({
        token: tok.token ?? "",
        name: tok.name || trimmed,
        expiresAt: tok.expires_at ?? null,
        principal: isClaim || own ? null : tok.principal,
        role: tok.role,
        clamped: ttl > 0 && life > 0 && life < ttl * 1000 - 1000,
        assistant: use === "assistant",
      });
      setPhase("reveal");
      onCreated();
    } catch (e) {
      const known = e instanceof HttpError && e.status < 500;
      let final = false;
      if (e instanceof HttpError) final = await onRefused(e);
      setRefusal({
        // No answer keeps its own sentence (wfetch's deadline message, or the default).
        text: answeredSentence(e, T.CREATE_FAILED) ?? (e instanceof HttpError ? e.message : STATES.ERROR_DEFAULT),
        nameInvalid: known && e.reason === NAME_INVALID_REASON,
        final,
      });
      setPhase("form");
    } finally {
      inFlight.current = false;
    }
  };

  // Focus follows the phase: the name on open, Copy token on the reveal, the submit button after a refusal.
  React.useEffect(() => {
    if (phase === "reveal") copyRef.current?.focus();
  }, [phase]);
  React.useEffect(() => {
    if (refusal) (refusal.final ? closeRef : submitRef).current?.focus();
  }, [refusal]);

  const requestClose = () => {
    if (phase === "busy") return;
    if (phase === "reveal" && !copied && !warned) {
      setWarned(true);
      doneRef.current?.focus();
      return;
    }
    onClose(created);
  };

  const hold = (e: Event) => {
    if (phase !== "form") e.preventDefault();
  };

  return (
    <Dialog open onOpenChange={(open) => !open && requestClose()}>
      <DialogContent
        onOpenAutoFocus={(e) => {
          e.preventDefault();
          focusName();
        }}
        onCloseAutoFocus={(e) => {
          e.preventDefault();
          restoreFocus();
        }}
        onPointerDownOutside={hold}
        onInteractOutside={hold}
        onEscapeKeyDown={(e) => {
          if (phase === "reveal" || phase === "busy") e.preventDefault();
          if (phase === "reveal") requestClose();
        }}
      >
        {phase === "reveal" && reveal ? (
          <>
            <DialogHeader>
              <DialogTitle>{T.REVEAL_TITLE}</DialogTitle>
              <DialogDescription role={warned && !copied ? "alert" : undefined} className="text-foreground">
                {warned && !copied ? T.REVEAL_UNCOPIED : T.REVEAL_WARNING}
              </DialogDescription>
              {reveal.assistant && <p className="text-sm text-foreground">{T.REVEAL_ASSISTANT}</p>}
            </DialogHeader>
            <div
              role="textbox"
              aria-readonly="true"
              aria-label={T.TOKEN_LABEL}
              tabIndex={0}
              data-testid="show-once-token"
              className="select-all break-all rounded-md border border-border bg-muted px-3 py-2 font-mono text-xs text-foreground"
            >
              {reveal.token}
            </div>
            <p role="status" className="min-h-[1.1em] text-xs text-muted-foreground">
              {copied ? T.COPIED_STATUS : ""}
            </p>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
              <dt className="text-muted-foreground">{T.DETAIL_NAME}</dt>
              <dd className="font-mono text-xs leading-5">{reveal.name}</dd>
              <dt className="text-muted-foreground">{T.DETAIL_ACTS_AS}</dt>
              <dd>
                {reveal.principal ? (
                  <span className="font-mono text-xs leading-5">{reveal.principal}</span>
                ) : (
                  T.ACTS_AS_YOU(ROLE_WORDS[reveal.role] ?? reveal.role)
                )}
              </dd>
              <dt className="text-muted-foreground">{T.DETAIL_EXPIRES}</dt>
              <dd>{reveal.expiresAt ? T.EXPIRY(dayOf(reveal.expiresAt), inWords(reveal.expiresAt)) : T.NEVER}</dd>
            </dl>
            {!reveal.expiresAt && <p className="text-sm text-foreground">{T.NEVER_NOTE}</p>}
            {reveal.clamped && <p className="text-sm text-foreground">{T.CLAMPED}</p>}
            <DialogFooter>
              <Button ref={copyRef} type="button" onClick={() => void copy(reveal.token)}>
                {copied ? T.COPIED : T.COPY}
              </Button>
              <Button ref={doneRef} type="button" variant="outline" onClick={requestClose}>
                {warned && !copied ? T.CLOSE_UNCOPIED : T.DONE}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form
            className="grid gap-4"
            noValidate
            onSubmit={(e) => {
              e.preventDefault();
              if (!refusal?.final) void send();
            }}
          >
            <DialogHeader>
              <DialogTitle>{isClaim ? T.CLAIM_TITLE : own ? T.OWN_MINT_TITLE : T.MINT_TITLE(service)}</DialogTitle>
              <DialogDescription>{isClaim ? T.CLAIM_LEDE : own ? T.OWN_MINT_LEDE : T.MINT_LEDE(service)}</DialogDescription>
            </DialogHeader>
            {!refusal?.final && isClaim && replaces && (
              <p className="rounded-md border border-warning/25 bg-warning-subtle px-3 py-2 text-sm text-foreground">
                {T.CLAIM_WARNING_LEAD} <span className="font-mono text-xs">{replaces}</span>
                {T.CLAIM_WARNING_TAIL}
              </p>
            )}
            {!isClaim && (
              <fieldset className="grid gap-2 rounded-md border border-border px-3 py-2.5" disabled={phase === "busy" || refusal?.final}>
                <legend className="px-1 text-sm font-medium">{T.USE_LABEL}</legend>
                <RadioGroup value={use} onValueChange={(v) => {
                    setUse(v as "api" | "inbound" | "assistant");
                    // Inbound keeps the 90-day options, so a longer pick falls back to the default.
                    if (v === "inbound" && (ttl === 0 || ttl > 90 * DAY)) setTtl(DEFAULT_LIFETIME);
                    // An assistant token lives at most 30 days and is offered 7 by default.
                    if (v === "assistant") setTtl(7 * DAY);
                  }} aria-label={T.USE_LABEL} className="gap-2">
                  <div className="flex items-center gap-2">
                    <RadioGroupItem id={`${uid}-use-api`} value="api" />
                    <Label htmlFor={`${uid}-use-api`}>{T.USE_API}</Label>
                  </div>
                  <div className="flex items-center gap-2">
                    <RadioGroupItem id={`${uid}-use-inbound`} value="inbound" aria-describedby={use === "inbound" ? `${uid}-use-help` : undefined} />
                    <Label htmlFor={`${uid}-use-inbound`}>{T.USE_INBOUND}</Label>
                  </div>
                  {own && (
                    <div className="flex items-center gap-2">
                      <RadioGroupItem id={`${uid}-use-assistant`} value="assistant" aria-describedby={use === "assistant" ? `${uid}-use-help` : undefined} />
                      <Label htmlFor={`${uid}-use-assistant`}>{T.USE_ASSISTANT}</Label>
                    </div>
                  )}
                </RadioGroup>
                {use === "inbound" && (
                  <p id={`${uid}-use-help`} className="text-xs text-muted-foreground">
                    {T.INBOUND_HELP(own ? "you" : service)}
                  </p>
                )}
                {use === "assistant" && (
                  <p id={`${uid}-use-help`} className="text-xs text-muted-foreground">
                    {T.ASSISTANT_HELP}
                  </p>
                )}
              </fieldset>
            )}
            {!refusal?.final && !isClaim && !own && use === "api" && (
              <p className="rounded-md border border-warning/25 bg-warning-subtle px-3 py-2 text-sm text-foreground">
                {T.MINT_WARNING(service)}
              </p>
            )}
            {refusal && (
              <p role="alert" id={`${uid}-err`} className="rounded-md border border-danger/25 bg-danger-subtle px-3 py-2 text-sm text-danger">
                {refusal.text}
              </p>
            )}
            <Field label={T.NAME_LABEL} htmlFor={`${uid}-name`} hint={T.NAME_HINT} required>
              <Input
                id={`${uid}-name`}
                value={name}
                maxLength={200}
                autoComplete="off"
                required
                disabled={phase === "busy" || refusal?.final}
                aria-invalid={!!nameError || refusal?.nameInvalid}
                aria-describedby={refusal ? `${uid}-err` : undefined}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
            {nameError && (
              <p role="alert" className="-mt-2 text-xs text-danger">
                {nameError}
              </p>
            )}
            <Field
              label={T.EXPIRES_LABEL}
              htmlFor={`${uid}-ttl`}
              hint={isClaim ? (limitSeconds ? T.CLAIM_HINT_LIMITED(lifetimeWords(limitSeconds)) : T.CLAIM_HINT_OPEN) : own && use === "api" ? T.CLAIM_HINT_OPEN : use === "assistant" ? T.ASSISTANT_HINT : T.MINT_HINT}
            >
              <Select value={String(ttl)} disabled={phase === "busy" || refusal?.final} onValueChange={(v) => setTtl(Number(v))}>
                <SelectTrigger id={`${uid}-ttl`} aria-describedby={fieldHintId(`${uid}-ttl`)}>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {lifetimeOptions(kind, limitSeconds, own && use === "api", use === "assistant").map(([seconds, label]) => (
                    <SelectItem key={seconds} value={String(seconds)}>
                      {label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Field>
            <DialogFooter>
              {refusal?.final ? (
                <Button ref={closeRef} type="button" variant="ghost" onClick={requestClose}>
                  {T.CLOSE}
                </Button>
              ) : (
                <>
                  <Button type="button" variant="ghost" disabled={phase === "busy"} onClick={requestClose}>
                    {T.CANCEL}
                  </Button>
                  <Button ref={submitRef} type="submit" disabled={phase === "busy"}>
                    {phase === "busy" ? (isClaim ? T.CLAIM_BUSY : T.MINT_BUSY) : isClaim ? T.CLAIM_SUBMIT : T.MINT_SUBMIT}
                  </Button>
                </>
              )}
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}
