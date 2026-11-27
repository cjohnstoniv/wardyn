/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one save of a unit change or a template: the person's own button, on today's route, naming the assistant
// session the draft came from. A unit change goes through propose with the change note's Why and Ticket, and a held
// change shows today's submitted note; a template goes through today's save. Nothing is saved from the chat or by the
// assistant, and nothing is offered until the server's checks have judged the draft as it stands.
import * as React from "react";
import { assistantSessionHeader, type AssistantTarget } from "../../../../lib/api/assistant";
import { PendingChangeError } from "../../../../lib/api/core";
import { governance, type GovernanceUnitInput } from "../../../../lib/api/governance";
import { getErrorMessage } from "../../../../lib/format";
import type { GovernanceChange, TemplateSaveRequest } from "../../../../lib/types";
import { Button } from "../../../ui/button";
import { Input } from "../../../ui/input";
import { Textarea } from "../../../ui/textarea";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { CHANGE_NOTE } from "../../../wardyn/copy/change-note";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { Field } from "../../../wardyn/form-primitives";
import { Chip } from "../../../wardyn/primitives";
import { Note } from "../../governance/display";
import { SubmittedNote } from "../../governance/submitted-note";
import { saveTemplate, TemplateSaveError } from "../../new-run-flow/review/save-as-dialog.api";
import { templatesApi } from "../../templates/templates-api";
import { flushEdits } from "./edit-queue";

export interface SaveBarProps {
  kind: "unit" | "template";
  target: AssistantTarget;
  /** The assistant session the draft came from; the save names it. Without one, no header goes out. */
  sessionId?: string;
  /** The accepted draft, as the save route takes it. */
  draft: Record<string, unknown>;
  /** The server's checks found the draft valid, and they are for this draft. */
  ready: boolean;
  /** An update of a template names the revision the person read. */
  revision?: number | null;
}

type Outcome =
  | { done: "saved"; warnings: readonly string[] }
  | { done: "held"; change: GovernanceChange; noteFailed?: string }
  | { failed: string; details?: readonly string[] };

export function SaveBar({ kind, target, sessionId, draft, ready, revision }: SaveBarProps) {
  const id = React.useId();
  const key = JSON.stringify(draft);
  const [why, setWhy] = React.useState("");
  const [ticket, setTicket] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [outcome, setOutcome] = React.useState<Outcome | null>(null);
  // What was sent is what the draft was; a changed draft is a new save.
  const sent = React.useRef(key);
  React.useEffect(() => {
    if (sent.current !== key) setOutcome(null);
  }, [key]);

  const headers = sessionId ? assistantSessionHeader(sessionId) : undefined;
  const updating = !!target.id;
  const waitingForRevision = kind === "template" && updating && typeof revision !== "number";

  const saveUnit = async () => {
    const input = draft as unknown as GovernanceUnitInput;
    try {
      const res = target.id ? await governance.updateProfile(target.id, input, headers) : await governance.createProfile(input, headers);
      setOutcome({ done: "saved", warnings: res.warnings });
    } catch (e) {
      if (!(e instanceof PendingChangeError)) throw e;
      // The note is the change's own, written once the change exists.
      if (!why.trim() && !ticket.trim()) return setOutcome({ done: "held", change: e.change });
      try {
        setOutcome({ done: "held", change: await governance.noteChange(e.change.id, { reason: why.trim(), ticket: ticket.trim() }) });
      } catch (noteError) {
        setOutcome({ done: "held", change: e.change, noteFailed: getErrorMessage(noteError) });
      }
    }
  };

  const saveTemplateDraft = async () => {
    // A new template is the person's own unless the draft names its audience; an update names the revision read.
    const req = { scope: "person", ...draft, ...(updating ? { expected_revision: revision } : {}) } as unknown as TemplateSaveRequest;
    await (target.id ? templatesApi.update(target.id, req, undefined, headers) : saveTemplate(req, undefined, headers));
    setOutcome({ done: "saved", warnings: [] });
  };

  const save = async () => {
    if (busy || !ready || waitingForRevision) return;
    setBusy(true);
    setOutcome(null);
    sent.current = key;
    try {
      // The server holds the draft the assistant reads; a save goes out only once every edit is posted and none failed.
      const unsaved = sessionId ? await flushEdits(sessionId) : null;
      if (unsaved) return setOutcome({ failed: unsaved });
      await (kind === "unit" ? saveUnit() : saveTemplateDraft());
    } catch (e) {
      setOutcome({ failed: getErrorMessage(e), details: e instanceof TemplateSaveError ? e.diagnostics.map((d) => d.message) : undefined });
    } finally {
      setBusy(false);
    }
  };

  const policy = kind === "template" && (draft as { kind?: unknown }).kind === "policy";
  const saved = outcome !== null && "done" in outcome;
  return (
    <section data-testid="composer-save" className="min-w-0 space-y-2 rounded-lg border border-border px-2.5 py-2">
      <div className="flex flex-wrap items-center gap-2">
        <Chip tone="info">{T.DRAFTED_WITH_AI}</Chip>
      </div>
      {kind === "unit" && (
        <>
          <Field label={CHANGE_NOTE.WHY_LABEL} htmlFor={`${id}-why`}>
            <Textarea id={`${id}-why`} value={why} onChange={(e) => setWhy(e.target.value)} placeholder={CHANGE_NOTE.WHY_PLACEHOLDER} maxLength={500} rows={2} disabled={busy || saved} />
          </Field>
          <Field label={CHANGE_NOTE.TICKET_LABEL} htmlFor={`${id}-ticket`}>
            <Input id={`${id}-ticket`} className="font-mono" value={ticket} onChange={(e) => setTicket(e.target.value)} placeholder={CHANGE_NOTE.TICKET_PLACEHOLDER} maxLength={128} autoComplete="off" disabled={busy || saved} />
          </Field>
        </>
      )}
      <p className="text-meta text-muted-foreground">{T.CANT_SAVE}</p>
      {outcome && "failed" in outcome && (
        <Note tone="red" role="alert">
          <span>{outcome.failed}</span>
          {outcome.details?.map((d, i) => (
            <span key={i}>{d}</span>
          ))}
        </Note>
      )}
      {outcome && "done" in outcome && outcome.done === "saved" && (
        <Note tone="plain" role="status">
          <span>{T.SAVED}</span>
          {outcome.warnings.map((w, i) => (
            <span key={i}>{w}</span>
          ))}
        </Note>
      )}
      {outcome && "done" in outcome && outcome.done === "held" && (
        <>
          <SubmittedNote change={outcome.change} />
          {outcome.noteFailed && (
            <Note tone="red" role="alert">
              <b className="font-semibold">{CHANGE_NOTE.REFUSED_TITLE}</b>
              <span>{outcome.noteFailed}</span>
            </Note>
          )}
        </>
      )}
      <Button type="button" disabled={!ready || busy || saved || waitingForRevision} onClick={() => void save()}>
        {kind === "unit" ? T.PROPOSE_CHANGE : policy ? NR_SAVE.CONFIRM_POLICY : NR_SAVE.CONFIRM_TEMPLATE}
      </Button>
    </section>
  );
}
