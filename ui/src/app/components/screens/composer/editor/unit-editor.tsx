/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A change to a unit drafted with the assistant: the same part cards, checks and replay as a run draft, and a propose
// button where the run draft has its way on to New run. The save replaces the unit's ceiling and limits, so the accepted
// parts are laid over the unit as it is stored, in the checks and in the save: what the person did not touch keeps its
// value. The checks strip carries the hold line with the server's count. The save names the updated_at of the last read
// that found the unit as the draft was checked on, so a unit saved after it refuses the write instead of losing that change.
import * as React from "react";
import type { AssistantTarget } from "../../../../lib/api/assistant";
import { governance } from "../../../../lib/api/governance";
import { getErrorMessage } from "../../../../lib/format";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { editsReleased } from "./edit-queue";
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
/** The unit as read: the body the draft is laid over, the parent its overlay is judged under, and its version. */
interface Read {
  body: Unit;
  parent: string | null;
  version: string;
}

async function readUnit(id: string): Promise<Read | null> {
  const unit = (await governance.getGovernance()).profiles.find((p) => p.id === id);
  return unit ? { body: { name: unit.name, ceiling: unit.ceiling, limits: unit.limits }, parent: unit.parent_id ?? null, version: unit.updated_at } : null;
}

const same = (a: unknown, b: unknown) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null);

export function UnitEditor({ proposal, sessionId, target, debounceMs, shownElsewhere }: UnitEditorProps) {
  const [stored, setStored] = React.useState<Read | null>(null);
  const [failed, setFailed] = React.useState<string | null>(null);
  // The unit moved under the draft: the base is read again, the checks run again, and the person is told.
  const [moved, setMoved] = React.useState(false);
  // The unit was deleted after the draft read it: nothing is sent, and the person is told, as for a unit that moved.
  const [gone, setGone] = React.useState(false);
  const [recheck, setRecheck] = React.useState(0);
  const base = React.useRef<Read | null>(null);
  base.current = stored;
  // The version the save names: the read the draft was laid over, or a later one that found nothing else moved.
  const version = React.useRef<string | undefined>(undefined);
  React.useEffect(() => {
    if (!target.id) return;
    let live = true;
    readUnit(target.id)
      .then((unit) => {
        if (!live) return;
        if (!unit) return setFailed(T.UNIT_MISSING);
        version.current = unit.version;
        setStored(unit);
      })
      .catch((e: unknown) => live && setFailed(getErrorMessage(e)));
    return () => {
      live = false;
    };
  }, [target.id]);

  // Just before the write: the save replaces the unit's ceiling and limits, so any field the person did not accept must
  // still be what the draft was checked on, under the same parent (its overlay is judged against that parent). If it is
  // not, nothing is sent, and the person saves again on a current check. If it is, the save names this read's version,
  // so a change landing after it is refused by the server.
  const unchanged = async (accepted: Unit): Promise<boolean> => {
    const read = await readUnit(target.id as string);
    // End was taken while the read was out: the save sends nothing, and the bar says the session ended.
    if (sessionId && editsReleased(sessionId)) return false;
    if (!read) {
      setGone(true);
      return false;
    }
    const fresh: Unit = { ...read.body, parent_id: read.parent };
    const was: Unit = base.current ? { ...base.current.body, parent_id: base.current.parent } : {};
    if (!Object.keys(fresh).some((k) => !(k in accepted) && !same(fresh[k], was[k]))) {
      version.current = read.version;
      setMoved(false);
      return true;
    }
    version.current = read.version;
    setStored(read);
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
      base={stored.body}
      recheck={recheck}
      subject={(draft) => (typeof draft.name === "string" ? draft.name : "")}
      footer={({ draft, accepted, current }) => (
        <>
          {moved && (
            <p role="alert" className="text-body text-danger">
              {T.UNIT_CHANGED}
            </p>
          )}
          {gone && (
            <p role="alert" className="text-body text-danger">
              {T.UNIT_DELETED}
            </p>
          )}
          <SaveBar kind="unit" target={target} sessionId={sessionId} draft={draft} ready={current && !gone} guard={() => unchanged(accepted)} expectedUpdatedAt={() => version.current} />
        </>
      )}
    />
  );
}
