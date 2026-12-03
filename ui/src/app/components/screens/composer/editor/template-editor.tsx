/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A template drafted with the assistant: the same part cards, checks and replay as a run draft, and today's template
// save where the run draft has its way on to New run. The accepted parts are laid over the template as it was stored
// when the draft began (a new one starts as the person's own), in the checks and in the save, so a name-only edit still
// carries the stored document and scope. An update names the revision that same read had, and keeps it while the
// session lives: a template saved since answers with today's conflict, however often the draft sheet is reopened.
import * as React from "react";
import type { AssistantTarget } from "../../../../lib/api/assistant";
import type { Template } from "../../../../lib/types";
import { getErrorMessage } from "../../../../lib/format";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { templatesApi } from "../../templates/templates-api";
import { RunEditor, type EditorProposal } from "./run-editor";
import { SaveBar } from "./save-bar";
import { keepStarted, UNSAVED_TEMPLATE, useStarted, type Started } from "./stored-base";

export interface TemplateEditorProps {
  proposal: EditorProposal | null;
  sessionId?: string;
  /** A template being edited names its id; a new template names none. */
  target?: AssistantTarget;
  debounceMs?: number;
  /** A sentence the screen already says elsewhere (the chat's): the draft's own failure line leaves it out. */
  shownElsewhere?: string | null;
}

const NEW_TEMPLATE: Record<string, unknown> = { scope: "person" };

async function readStored(id: string): Promise<Started | null> {
  const found = (await templatesApi.list()).templates.find((t) => t.id === id);
  if (!found) return null;
  const { document } = await templatesApi.getRevision(id, found.revision);
  const base: Record<string, unknown> = { scope: found.scope, name: found.name, kind: found.kind, document };
  if (found.group_id) base.group_id = found.group_id;
  if (found.description) base.description = found.description;
  return { revision: found.revision, base };
}

// The server compares a group by its trimmed, lower-case name (CanonicalGroupSubject), so a group differing only in case is
// the same audience.
const audienceOf = (body: Record<string, unknown> | undefined, f: string) => {
  const v = body?.[f];
  return f === "group_id" && typeof v === "string" ? v.trim().toLowerCase() : v;
};
const AUDIENCE = ["scope", "group_id"];

// The name and description live in the document too, and the server refuses a body whose two copies differ.
function inSync(body: Record<string, unknown>): Record<string, unknown> {
  const doc = body.document;
  if (!doc || typeof doc !== "object" || Array.isArray(doc)) return body;
  const next: Record<string, unknown> = { ...(doc as Record<string, unknown>) };
  for (const f of ["name", "description"]) if (typeof next[f] === "string" && typeof body[f] === "string") next[f] = body[f];
  return { ...body, document: next };
}

export function TemplateEditor({ proposal, sessionId, target = { kind: "template" }, debounceMs, shownElsewhere }: TemplateEditorProps) {
  // What the draft started from is the session's, read as it changes: an editor shown again (the phone's draft sheet)
  // reads the answer of a save sent before it was hidden. Without a session it is this editor's own.
  const kept = useStarted(sessionId, target.id ?? UNSAVED_TEMPLATE);
  const [own, setOwn] = React.useState<Started | null>(null);
  const from = kept ?? own;
  // A new template's draft, once saved, edits the template the save made.
  const id = target.id ?? from?.id;
  const editing = !!id;
  // The checks and the save judge the template the session's first save made, as the server now ties the session to it.
  const bound = id ? { ...target, id } : target;
  const [failed, setFailed] = React.useState<string | null>(null);
  // A save moves the stored revision: the next save names the new one, over the body just saved, and a new template's
  // next save updates the one it made instead of making another. A save by someone else since still conflicts.
  const saved = (body: Record<string, unknown>, t: Template) => {
    const next: Started = { revision: t.revision, base: body, ...(!target.id && { id: t.id }) };
    if (sessionId) keepStarted(sessionId, target.id ?? UNSAVED_TEMPLATE, next);
    else setOwn(next);
  };
  React.useEffect(() => {
    if (!target.id || from) return;
    let live = true;
    readStored(target.id as string)
      .then((read) => {
        if (!live) return;
        if (!read) return setFailed(T.TEMPLATE_MISSING);
        if (sessionId) keepStarted(sessionId, target.id as string, read);
        else setOwn(read);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [from, sessionId, target.id]);
  if (editing && !from) {
    return failed ? (
      <p role="alert" className="text-body text-danger">
        {failed}
      </p>
    ) : null;
  }
  return (
    <RunEditor
      proposal={proposal}
      sessionId={sessionId}
      target={bound}
      debounceMs={debounceMs}
      shownElsewhere={shownElsewhere}
      base={editing ? from?.base : NEW_TEMPLATE}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      shape={inSync}
      footer={({ draft, accepted, current }) => {
        // An update cannot move a template to another audience, or make it another kind: the server refuses both, and the
        // checks judge the draft as the stored kind. The person copies it to publish it elsewhere, or saves a new one.
        const moved = editing && AUDIENCE.some((f) => f in accepted && audienceOf(accepted, f) !== audienceOf(from?.base, f));
        const rekinded = editing && typeof accepted.kind === "string" && accepted.kind !== "" && accepted.kind !== from?.base.kind;
        return (
          <>
            {moved && (
              <p role="alert" className="text-body text-danger">
                {T.TEMPLATE_AUDIENCE}
              </p>
            )}
            {rekinded && (
              <p role="alert" className="text-body text-danger">
                {T.TEMPLATE_KIND}
              </p>
            )}
            <SaveBar kind="template" target={bound} sessionId={sessionId} draft={draft} ready={current && !moved && !rekinded} revision={from?.revision ?? null} onTemplateSaved={saved} />
          </>
        );
      }}
    />
  );
}
