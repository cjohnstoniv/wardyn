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

type Unit = Record<string, unknown>;

async function readUnit(id: string): Promise<Unit | null> {
  const unit = (await governance.getGovernance()).profiles.find((p) => p.id === id);
  return unit ? { name: unit.name, ceiling: unit.ceiling, limits: unit.limits } : null;
}

const same = (a: unknown, b: unknown) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null);

export function UnitEditor({ proposal, sessionId, target, debounceMs, shownElsewhere }: UnitEditorProps) {
  const [stored, setStored] = React.useState<Unit | null>(null);
  const [failed, setFailed] = React.useState<string | null>(null);
  // The unit moved under the draft: the base is read again, the checks run again, and the person is told.
  const [moved, setMoved] = React.useState(false);
  const [recheck, setRecheck] = React.useState(0);
  const base = React.useRef<Unit | null>(null);
  base.current = stored;
  React.useEffect(() => {
    if (!target.id) return;
    let live = true;
    readUnit(target.id)
      .then((unit) => {
        if (!live) return;
        if (unit) setStored(unit);
        else setFailed(T.UNIT_MISSING);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [target.id]);

  // Just before the write: the save replaces the unit's ceiling and limits, so any field the person did not accept must
  // still be what the draft was checked on. If it is not, nothing is sent, and the person saves again on a current check.
  const unchanged = async (accepted: Unit): Promise<boolean> => {
    const fresh = await readUnit(target.id as string);
    if (!fresh) throw new Error(T.UNIT_MISSING);
    const was = base.current ?? {};
    if (!Object.keys(fresh).some((k) => !(k in accepted) && !same(fresh[k], was[k]))) {
      setMoved(false);
      return true;
    }
    setStored(fresh);
    setRecheck((n) => n + 1);
    setMoved(true);
    return false;
  };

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
      recheck={recheck}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      footer={({ draft, accepted, current }) => (
        <>
          {moved && (
            <p role="alert" className="text-body text-danger">
              {T.UNIT_CHANGED}
            </p>
          )}
          <SaveBar kind="unit" target={target} sessionId={sessionId} draft={draft} ready={current} guard={() => unchanged(accepted)} />
        </>
      )}
    />
  );
}
