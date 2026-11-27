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
import { getErrorMessage } from "../../../../lib/format";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { templatesApi } from "../../templates/templates-api";
import { RunEditor, type EditorProposal } from "./run-editor";
import { SaveBar } from "./save-bar";

export interface TemplateEditorProps {
  proposal: EditorProposal | null;
  sessionId?: string;
  /** A template being edited names its id; a new template names none. */
  target?: AssistantTarget;
  /** The draft is a copy of the template the target names: it is saved as a new one and never as a revision of its source. */
  copy?: boolean;
  debounceMs?: number;
  /** A sentence the screen already says elsewhere (the chat's): the draft's own failure line leaves it out. */
  shownElsewhere?: string | null;
}

interface Started {
  readonly revision: number;
  readonly base: Record<string, unknown>;
}
// What each session's draft started from, kept beside the accepted parts the editor keeps.
const started = new Map<string, Started>();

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

export function TemplateEditor({ proposal, sessionId, target = { kind: "template" }, copy = false, debounceMs, shownElsewhere }: TemplateEditorProps) {
  const editing = !!target.id && !copy;
  const memo = sessionId && target.id ? `${sessionId}:${target.id}` : "";
  const [from, setFrom] = React.useState<Started | null>(() => (memo ? started.get(memo) ?? null : null));
  const [failed, setFailed] = React.useState<string | null>(null);
  React.useEffect(() => {
    if (!editing || from) return;
    let live = true;
    readStored(target.id as string)
      .then((read) => {
        if (!live) return;
        if (!read) return setFailed(T.TEMPLATE_MISSING);
        if (memo) started.set(memo, read);
        setFrom(read);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [editing, from, memo, target.id]);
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
      target={target}
      debounceMs={debounceMs}
      shownElsewhere={shownElsewhere}
      base={editing ? from?.base : NEW_TEMPLATE}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      footer={({ draft, current }) => <SaveBar kind="template" target={target} sessionId={sessionId} draft={draft} ready={current} revision={from?.revision ?? null} copy={copy} />}
    />
  );
}
