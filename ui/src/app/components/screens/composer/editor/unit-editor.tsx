/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A unit change drafted with the assistant: the same part cards, checks and replay as a run draft, and a propose
// button where the run draft has its way on to New run. The checks strip carries the hold line with the server's count.
import type { AssistantTarget } from "../../../../lib/api/assistant";
import { RunEditor, type EditorProposal } from "./run-editor";
import { SaveBar } from "./save-bar";

export interface UnitEditorProps {
  proposal: EditorProposal | null;
  sessionId?: string;
  /** A unit being changed names its id; a new unit names none. */
  target?: AssistantTarget;
  debounceMs?: number;
}

export function UnitEditor({ proposal, sessionId, target = { kind: "unit" }, debounceMs }: UnitEditorProps) {
  return (
    <RunEditor
      proposal={proposal}
      sessionId={sessionId}
      target={target}
      debounceMs={debounceMs}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      footer={({ draft, checks, current }) => <SaveBar kind="unit" target={target} sessionId={sessionId} draft={draft} ready={current && checks?.valid === true} />}
    />
  );
}
