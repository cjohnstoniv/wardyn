/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A template drafted with the assistant: the same part cards, checks and replay as a run draft, and today's template
// save where the run draft has its way on to New run. Updating a template names the revision read when the draft opened,
// so a template saved since answers with today's conflict instead of being overwritten.
import * as React from "react";
import type { AssistantTarget } from "../../../../lib/api/assistant";
import { getErrorMessage } from "../../../../lib/format";
import { templatesApi } from "../../templates/templates-api";
import { RunEditor, type EditorProposal } from "./run-editor";
import { SaveBar } from "./save-bar";

export interface TemplateEditorProps {
  proposal: EditorProposal | null;
  sessionId?: string;
  /** A template being changed names its id; a new template names none. */
  target?: AssistantTarget;
  debounceMs?: number;
}

export function TemplateEditor({ proposal, sessionId, target = { kind: "template" }, debounceMs }: TemplateEditorProps) {
  const [revision, setRevision] = React.useState<number | null>(null);
  const [failed, setFailed] = React.useState<string | null>(null);
  React.useEffect(() => {
    if (!target.id) return;
    let live = true;
    templatesApi
      .list()
      .then((list) => {
        if (!live) return;
        const found = list.templates.find((t) => t.id === target.id);
        setRevision(found ? found.revision : null);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [target.id]);
  return (
    <>
      {failed && (
        <p role="alert" className="text-body text-danger">
          {failed}
        </p>
      )}
      <RunEditor
        proposal={proposal}
        sessionId={sessionId}
        target={target}
        debounceMs={debounceMs}
        subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
        footer={({ draft, checks, current }) => <SaveBar kind="template" target={target} sessionId={sessionId} draft={draft} ready={current && checks?.valid === true} revision={revision} />}
      />
    </>
  );
}
