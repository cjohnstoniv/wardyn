/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A change to a unit drafted with the assistant: the same part cards, checks and replay as a run draft, and a propose
// button where the run draft has its way on to New run. The save replaces the unit's ceiling and limits, so the accepted
// parts are laid over the unit as it is stored, in the checks and in the save: what the person did not touch keeps its
// value. The checks strip carries the hold line with the server's count.
import * as React from "react";
import type { AssistantTarget } from "../../../../lib/api/assistant";
import { governance } from "../../../../lib/api/governance";
import { getErrorMessage } from "../../../../lib/format";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { RunEditor, type EditorProposal } from "./run-editor";
import { SaveBar } from "./save-bar";

export interface UnitEditorProps {
  proposal: EditorProposal | null;
  sessionId?: string;
  /** The unit being changed. A unit with no id is a new one, which the checks cannot judge yet, so nothing here saves it. */
  target: AssistantTarget;
  debounceMs?: number;
  /** A sentence the screen already says elsewhere (the chat's): the draft's own failure line leaves it out. */
  shownElsewhere?: string | null;
}

export function UnitEditor({ proposal, sessionId, target, debounceMs, shownElsewhere }: UnitEditorProps) {
  const [stored, setStored] = React.useState<Record<string, unknown> | null>(null);
  const [failed, setFailed] = React.useState<string | null>(null);
  React.useEffect(() => {
    if (!target.id) return;
    let live = true;
    governance
      .getGovernance()
      .then((snapshot) => {
        if (!live) return;
        const unit = snapshot.profiles.find((p) => p.id === target.id);
        if (unit) setStored({ name: unit.name, ceiling: unit.ceiling, limits: unit.limits });
        else setFailed(T.UNIT_MISSING);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [target.id]);
  if (!stored) {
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
      base={stored}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      footer={({ draft, current }) => <SaveBar kind="unit" target={target} sessionId={sessionId} draft={draft} ready={current} />}
    />
  );
}
