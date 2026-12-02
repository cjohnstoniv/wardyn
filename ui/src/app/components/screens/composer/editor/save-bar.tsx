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
import type { GovernanceChange, Template, TemplateSaveRequest } from "../../../../lib/types";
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
import { afterEdits, editsReleased } from "./edit-queue";
import { savingTemplate, useTemplateSaving } from "./stored-base";

export interface SaveBarProps {
  kind: "unit" | "template";
  target: AssistantTarget;
  /** The assistant session the draft came from; the save names it. Without one, no header goes out. */
  sessionId?: string;
  /** The body the save route takes: the accepted parts over the stored body, so a field the person left alone keeps its stored value. */
  draft: Record<string, unknown>;
  /** The server's checks found the draft valid, and they are for this draft. */
  ready: boolean;
  /** An update of a template names the revision the person's draft started from. */
  revision?: number | null;
  /**
   * Run once the session's edits are posted and just before the write, with nothing yet sent. False keeps the write
   * back: the editor has something to say first (the stored unit moved under the draft).
   */
  guard?: () => Promise<boolean>;
  /** A unit change names the unit's updated_at, read once the guard has run: a unit saved after it refuses the write. */
  expectedUpdatedAt?: () => string | undefined;
  /** A template saved: the body sent and the server's answer, whose id and revision the next save of this draft names. */
  onTemplateSaved?: (body: Record<string, unknown>, saved: Template) => void;
}

type Outcome =
  | { done: "saved"; warnings: readonly string[] }
  | { done: "held"; change: GovernanceChange; noteFailed?: string }
  | { failed: string; details?: readonly string[] };

export function SaveBar({ kind, target, sessionId, draft, ready, revision, guard, expectedUpdatedAt, onTemplateSaved }: SaveBarProps) {
  const id = React.useId();
  const key = JSON.stringify(draft);
  const [why, setWhy] = React.useState("");
  const [ticket, setTicket] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  // A template save of this session sent from a bar since hidden (the phone's draft sheet) holds this one too.
  const sessionSaving = useTemplateSaving(kind === "template" ? sessionId : undefined);
  const [outcome, setOutcome] = React.useState<Outcome | null>(null);
  // A save's answer belongs to the draft it sent: a draft that changed meanwhile is a new save, and the old answer is dropped.
  // A save waiting for the edits is dropped too when the draft changes, when the checks stop offering it (a fresh check
  // holds it, or one is running), and when the bar goes away (the last accepted part discarded). The count moves in the
  // render that shows the change, so a waiting save never reads a draft its count does not cover.
  const generation = React.useRef(0);
  const seen = React.useRef({ key, ready });
  if (seen.current.key !== key || (seen.current.ready && !ready)) generation.current += 1;
  seen.current = { key, ready };
  React.useEffect(() => setOutcome(null), [key]);
  React.useEffect(
    () => () => {
      generation.current += 1;
    },
    [],
  );

  // The write reads the draft when the session's edits are in, not when the button was pressed.
  const latest = React.useRef(draft);
  latest.current = draft;

  const headers = sessionId ? assistantSessionHeader(sessionId) : undefined;
  // A unit is always an existing one; a template is an update when it names the one it edits, else a new one.
  const updating = kind === "unit" || !!target.id;
  const waitingForRevision = kind === "template" && updating && typeof revision !== "number";

  const saveUnit = async (answer: (o: Outcome) => void) => {
    const version = expectedUpdatedAt?.();
    const input = { ...(latest.current as unknown as GovernanceUnitInput), ...(version ? { expected_updated_at: version } : {}) };
    try {
      const res = await governance.updateProfile(target.id ?? "", input, headers);
      answer({ done: "saved", warnings: res.warnings });
    } catch (e) {
      if (!(e instanceof PendingChangeError)) throw e;
      // The note is the change's own, written once the change exists.
      if (!why.trim() && !ticket.trim()) return answer({ done: "held", change: e.change });
      try {
        answer({ done: "held", change: await governance.noteChange(e.change.id, { reason: why.trim(), ticket: ticket.trim() }) });
      } catch (noteError) {
        answer({ done: "held", change: e.change, noteFailed: getErrorMessage(noteError) });
      }
    }
  };

  const saveTemplateDraft = async (answer: (o: Outcome) => void) => {
    // An update names the revision the draft started from; a new template names none.
    const body = latest.current;
    const req = { ...body, ...(updating ? { expected_revision: revision } : {}) } as unknown as TemplateSaveRequest;
    const saved = await (updating && target.id ? templatesApi.update(target.id, req, undefined, headers) : saveTemplate(req, undefined, headers));
    // The save moved the stored revision (or made the template): the editor's next save is an update of this one.
    onTemplateSaved?.(body, saved);
    answer({ done: "saved", warnings: [] });
  };

  const save = async () => {
    if (busy || sessionSaving || !ready || waitingForRevision) return;
    // A save with no session would go out without the mark that says the assistant drafted it.
    if (!sessionId) return setOutcome({ failed: T.NO_SESSION });
    const mine = generation.current;
    const answer = (o: Outcome) => {
      if (generation.current === mine) setOutcome(o);
    };
    // A Try again waits for a template save under way, so the session that takes over starts from what it made; a
    // second save of the session waits for the first's answer, and its revision, before it can be sent.
    let settle = () => {};
    if (kind === "template" && !savingTemplate(sessionId, new Promise<void>((resolve) => (settle = resolve)))) return;
    setBusy(true);
    setOutcome(null);
    try {
      // The server holds the draft the assistant reads; a save goes out only once every edit is posted and none failed.
      // The save runs in the turn the queue is found idle, so no edit slips in between; a post that failed is sent again once.
      const sent = await afterEdits(sessionId, async () => {
        // The draft moved, or the checks stopped offering it, while the edits were posting: what was checked is not what would be sent.
        if (generation.current !== mine) return setOutcome({ failed: T.DRAFT_CHANGED });
        const cleared = !guard || (await guard());
        // End can be taken while the guard reads the stored body: a session that is over gets no write, and the bar
        // says it ended. Nothing is awaited between this check and the write.
        if (editsReleased(sessionId)) return setOutcome({ failed: T.ENDED });
        if (!cleared) return;
        // The guard reads the stored body, which takes a moment: an edit made meanwhile is a draft nobody checked.
        if (generation.current !== mine) return setOutcome({ failed: T.DRAFT_CHANGED });
        await (kind === "unit" ? saveUnit(answer) : saveTemplateDraft(answer));
      });
      if ("failure" in sent) answer({ failed: sent.failure });
    } catch (e) {
      answer({ failed: getErrorMessage(e), details: e instanceof TemplateSaveError ? e.diagnostics.map((d) => d.message) : undefined });
    } finally {
      settle();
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
          {kind === "unit" && (why.trim() || ticket.trim()) && <span>{T.NOTE_NOT_NEEDED}</span>}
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
      <Button type="button" disabled={!ready || busy || sessionSaving || saved || waitingForRevision} onClick={() => void save()}>
        {kind === "unit" ? T.PROPOSE_CHANGE : policy ? NR_SAVE.CONFIRM_POLICY : NR_SAVE.CONFIRM_TEMPLATE}
      </Button>
    </section>
  );
}
