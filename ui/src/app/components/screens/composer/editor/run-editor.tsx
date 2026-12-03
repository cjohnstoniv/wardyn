/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run editor: the person's own draft of a run, beside the assistant's chat. The assistant proposes parts and a
// part is in the draft only once it is accepted. Each accept, discard or edit posts the draft and what changed,
// then asks the server for its checks after a short pause. The draft goes on to New run's review, where the person
// launches as they do today; nothing is saved from here.
import * as React from "react";
import { useNavigate } from "react-router-dom";
import { assistant, type AssistantChecks, type AssistantDropped, type AssistantTarget } from "../../../../lib/api/assistant";
import { getErrorMessage } from "../../../../lib/format";
import { CHANGES } from "../../../../lib/governance-copy";
import { Button } from "../../../ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../../ui/table";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { RAIL_CHECK } from "../../../wardyn/copy/new-run-rail";
import { NEW_RUN_PATH } from "../../new-run-flow/draft/new-run-url";
import { ChecksStrip } from "./checks-strip";
import { flushEdits, forgetEdits, onEditFailure, postEdit } from "./edit-queue";
import { DroppedHosts, type DroppedItem } from "./dropped-hosts";
import { PartCard, sectionLabel, valueLines } from "./part-card";
import { noteAnswer, noteChange, releaseChecked, tickOf } from "./checked-edits";
import { filledDefault, heldEntries } from "./review-hold";
import { carryStarted, releaseStarted } from "./stored-base";
import { ReplayPanel } from "./replay-panel";

/** A part as the server proposes it; `from_build_file` is the server's mark, never read from the assistant's text. */
export interface EditorPart {
  readonly section: string;
  readonly value: unknown;
  readonly from_build_file?: boolean;
}
export interface EditorProposal {
  readonly parts: readonly EditorPart[];
  readonly dropped: readonly DroppedItem[];
}

export interface PartState {
  readonly section: string;
  readonly value: unknown;
  /** The assistant's last proposal of this part, which an edit is compared with. */
  readonly proposed: unknown;
  readonly status: "proposed" | "accepted";
  readonly edited: boolean;
  readonly fromBuildFile: boolean;
  /** A newer proposal says something other than what the person accepted or edited; their value is kept. */
  readonly changedSince?: boolean;
}

const same = (a: unknown, b: unknown) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null);

/** The draft: the accepted parts only, each with the person's own value. A proposed part is never in it. */
export function draftOf(parts: readonly PartState[]): Record<string, unknown> {
  return Object.fromEntries(parts.filter((p) => p.status === "accepted").map((p) => [p.section, p.value]));
}

/**
 * Lays a new proposal over what the person has. A part they accepted or edited stays theirs, value and mark: a proposal
 * that now says something else is flagged on the part (changedSince), never laid over their value. Any other proposed
 * part becomes the new proposal. Merging the same proposal again, as a reopened sheet does, changes nothing.
 */
export function mergeProposal(current: readonly PartState[], proposal: EditorProposal | null): PartState[] {
  if (!proposal) return [...current];
  const incoming = new Map(proposal.parts.map((p) => [p.section, p]));
  const fresh = (next: EditorPart): PartState => ({ section: next.section, value: next.value, proposed: next.value, status: "proposed", edited: false, fromBuildFile: next.from_build_file === true });
  const kept = current.filter((p) => p.status === "accepted" || incoming.has(p.section));
  const merged = kept.map((p): PartState => {
    const next = incoming.get(p.section);
    if (!next) return p;
    if (p.status !== "accepted") return fresh(next);
    const moved = !same(next.value, p.proposed) && !same(next.value, p.value);
    // The build-file mark describes the value it came with: it moves to the newer proposal only when the part holds that value.
    return { ...p, fromBuildFile: same(next.value, p.value) ? next.from_build_file === true : p.fromBuildFile, changedSince: moved || undefined };
  });
  for (const next of proposal.parts) {
    if (!merged.some((p) => p.section === next.section)) merged.push(fresh(next));
  }
  return merged;
}

// What the person has accepted or edited, kept while the session lives, so closing and opening the draft sheet on a
// phone does not lose it.
const kept = new Map<string, PartState[]>();

// The sections the person discarded from the session's proposal, kept with the revision they were discarded from
// (each proposal the stream folds in is its own object), so closing and opening the draft sheet, which merges the same
// proposal again, does not offer them again. The next proposal, from a new turn, is a new revision and offers them.
const discarded = new Map<string, { revision: EditorProposal; sections: ReadonlySet<string> }>();

/** The proposal without the parts the person discarded from this revision of it. */
function offered(sessionId: string | undefined, proposal: EditorProposal | null): EditorProposal | null {
  const gone = sessionId ? discarded.get(sessionId) : undefined;
  if (!proposal || gone?.revision !== proposal) return proposal;
  return { ...proposal, parts: proposal.parts.filter((p) => !gone.sections.has(p.section)) };
}

function discard(sessionId: string | undefined, proposal: EditorProposal | null, section: string): void {
  if (!sessionId || !proposal) return;
  const was = discarded.get(sessionId);
  discarded.set(sessionId, { revision: proposal, sections: new Set(was?.revision === proposal ? was.sections : []).add(section) });
}

/** What the draft holds for the session now, as its editor would show it: the kept parts with the proposal laid over. */
export function currentParts(sessionId: string | undefined, proposal: EditorProposal | null): PartState[] {
  return mergeProposal((sessionId && kept.get(sessionId)) || [], offered(sessionId, proposal));
}

/** The session's draft is no longer needed (the person left the Composer): what was kept for it is dropped. */
export function releaseKept(id: string): void {
  kept.delete(id);
  discarded.delete(id);
  releaseStarted(id);
  // Its edit queue and checks go too, so a session the person left leaves no ids, fields or counters.
  releaseChecked(id);
  forgetEdits(id);
}

/** A new session takes over from another (Try again): what the person accepted and edited moves to it. */
export function carryKept(from: string, to: string): void {
  carryStarted(from, to);
  const gone = discarded.get(from);
  discarded.delete(from);
  if (gone) discarded.set(to, gone);
  const parts = kept.get(from);
  kept.delete(from);
  if (!parts) return;
  kept.set(to, parts);
  // The new session has never seen the draft: it is told once, through the session's own queue, so its next turn does.
  // Each carried field is a change in the new session's clock too, so it is marked checked again only once a check of
  // the new session answers for it.
  const draft = draftOf(parts);
  for (const field of Object.keys(draft)) noteChange(to, field);
  if (Object.keys(draft).length > 0) postEdit(to, draft, new Map(Object.entries(draft).map(([k, v]) => [k, JSON.stringify(v)])));
}

export { flushEdits };

/** The left-out entries of the proposal, each with the count the server's latest checks gave for that unit. */
export function mergeDropped(proposed: readonly DroppedItem[], fromChecks: readonly AssistantDropped[] | null | undefined): DroppedItem[] {
  const checked = fromChecks ?? [];
  const key = (d: { host?: string; field?: string; unit?: string }) => `${d.host ?? ""}|${d.field ?? ""}|${d.unit ?? ""}`;
  const seen = new Set<string>();
  const out: DroppedItem[] = [];
  for (const d of proposed) {
    const match = checked.find((c) => key(c) === key(d));
    seen.add(key(d));
    // The current check's code and its count of approvals are the ones that count; the proposal's are from when it was made.
    out.push(match ? { ...d, code: match.code, admin_change_approvals: match.admin_change_approvals } : d);
  }
  for (const c of checked) if (!seen.has(key(c))) out.push(c);
  return out;
}

/** What a save sees of the editor: the accepted draft, the server's answer, and whether that answer is for this draft. */
export interface EditorState {
  readonly draft: Record<string, unknown>;
  /** The parts the person accepted, alone: what a save replaces, as against what it keeps from the stored body. */
  readonly accepted: Record<string, unknown>;
  readonly checks: AssistantChecks | null;
  /** The checks judged the draft as it stands now valid: no change waits for its answer, the last check did not fail, and no host was left out. */
  readonly current: boolean;
}

export interface RunEditorProps {
  proposal: EditorProposal | null;
  /** The assistant session the draft is for; edits are posted to it and the launch names it. */
  sessionId?: string;
  target?: AssistantTarget;
  /** A sentence the screen already says elsewhere (the chat's): the draft's own failure line leaves it out. */
  shownElsewhere?: string | null;
  /** Milliseconds between the last change and the server's checks. */
  debounceMs?: number;
  /** What follows the checks in place of the way on to New run: a unit or template draft saves on its own route. */
  footer?: (state: EditorState) => React.ReactNode;
  /** The stored body the draft is laid over, for a unit or a template: what the person did not touch keeps its stored value, in the checks and in the save. */
  base?: Record<string, unknown>;
  /** Shapes the stored body and the accepted parts into the body the server takes, in the checks and in the save. */
  shape?: (body: Record<string, unknown>) => Record<string, unknown>;
  /** A new value asks the checks again, for a draft whose stored body moved under it. */
  recheck?: number;
  /** What the checks strip's sentence says the change is about, as the target's own name. */
  subject?: string | ((draft: Record<string, unknown>) => string);
}

export function RunEditor({ proposal, sessionId, target = { kind: "run" }, shownElsewhere = null, debounceMs = 400, footer, base, shape, recheck = 0, subject = "" }: RunEditorProps) {
  const navigate = useNavigate();
  const [parts, setParts] = React.useState<PartState[]>(() => mergeProposal((sessionId && kept.get(sessionId)) || [], offered(sessionId, proposal)));
  const [checks, setChecks] = React.useState<AssistantChecks | null>(null);
  const [busy, setBusy] = React.useState(false);
  // The checks could not be read, and the session could not take an edit: each stays until its own next success.
  const [failed, setFailed] = React.useState<string | null>(null);
  const [editFailed, setEditFailed] = React.useState<string | null>(null);
  // Bumped by a change the person made or a new proposal: the checks run after it. `answered` is the change the last
  // answer was for, so a save is offered only for a draft the server has judged.
  const [changes, setChanges] = React.useState(0);
  const [answered, setAnswered] = React.useState(0);
  const changed = React.useRef(0);
  const latest = React.useRef(parts);
  latest.current = parts;
  const proposed = React.useRef("");
  // The body the server judges and a save sends: the accepted parts over the stored body, when there is one.
  const baseRef = React.useRef(base);
  baseRef.current = base;
  const shapeRef = React.useRef(shape);
  shapeRef.current = shape;
  const whole = (accepted: Record<string, unknown>) => {
    const merged = baseRef.current ? { ...baseRef.current, ...accepted } : accepted;
    return shapeRef.current ? shapeRef.current(merged) : merged;
  };
  React.useEffect(() => {
    setParts((cur) => mergeProposal(cur, offered(sessionId, proposal)));
    // A proposal that says something new asks again, so the strip is never the answer for an older draft.
    const said = JSON.stringify(proposal);
    if (proposal && said !== proposed.current) {
      setChecks(null);
      setChanges((changed.current += 1));
    }
    proposed.current = said;
  }, [proposal, sessionId]);
  React.useEffect(() => {
    if (sessionId) kept.set(sessionId, parts);
  }, [sessionId, parts]);
  // A refused post of an edit, from this editor or from one that was open before it (or the carry post), stays on screen.
  React.useEffect(() => (sessionId ? onEditFailure(sessionId, setEditFailed) : undefined), [sessionId]);

  const act = (section: string, change: (p: PartState) => PartState | null) => {
    const next = latest.current.flatMap((p) => {
      if (p.section !== section) return [p];
      const changed = change(p);
      return changed ? [changed] : [];
    });
    latest.current = next;
    setParts(next);
    const stamp = (changed.current += 1);
    setChanges(stamp);
    setChecks(null);
    if (sessionId) noteChange(sessionId, section);
    if (sessionId) {
      const after = next.find((p) => p.section === section);
      postEdit(sessionId, draftOf(next), new Map([[section, JSON.stringify(after ? after.value : null)]]));
    }
  };

  const draft = draftOf(parts);
  const accepted = Object.keys(draft).length;
  React.useEffect(() => {
    if (changes === 0) return;
    if (accepted === 0) {
      setChecks(null);
      setBusy(false);
      return;
    }
    const controller = new AbortController();
    const stamp = changes;
    // The change this check is for: what the person had changed by the time it was asked.
    const asked = sessionId ? tickOf(sessionId) : 0;
    setBusy(true);
    const timer = setTimeout(() => {
      assistant
        .postChecks({ target_kind: target.kind, ...(target.id ? { target: target.id } : {}), draft: whole(draftOf(latest.current)) }, controller.signal)
        .then((c) => {
          if (controller.signal.aborted) return;
          setChecks(c);
          setFailed(null);
          setAnswered(stamp);
          if (sessionId) noteAnswer(sessionId, asked);
          setBusy(false);
        })
        .catch((e: unknown) => {
          if (controller.signal.aborted) return;
          setFailed(getErrorMessage(e));
          setBusy(false);
        });
    }, debounceMs);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
    // Only a change the person made asks again; the target is fixed for the screen.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [changes]);

  const editShown = editFailed !== null && editFailed === shownElsewhere ? null : editFailed;
  const edited = parts.filter((p) => p.status === "accepted" && p.edited && !same(p.value, p.proposed));
  // The body a save sends. A clamped field it does not set is the server filling in a default: shown as that.
  const full = whole(draft);
  const left = mergeDropped(proposal?.dropped ?? [], checks?.dropped).map((d) => (filledDefault(d, full) ? { ...d, filled: true } : d));

  // New run gets only what the person saw checked: the checks of this very draft answered valid and left nothing the
  // person must act on. The answer carries no clamped policy to hand on instead, so such a draft waits for the person.
  // Everything dropped holds but a clamped field the draft does not set (the server filling in a default); a code this
  // does not know holds too. (Codes: internal/assistant/dropped.go.)
  const heldBy = heldEntries(checks?.dropped, full);
  const checkedLeftOut = heldBy.some((d) => !!d.host);
  const heldFields = [...new Set(heldBy.filter((d) => !d.host).map((d) => sectionLabel(d.field ?? d.code)))];
  const reviewable = checks?.valid === true && heldBy.length === 0;
  // A save is offered on the same terms as Review: the answer is for this very change, nothing is in flight, the last check did not fail.
  const current = reviewable && !busy && !failed && answered === changes;

  const checkAgain = () => {
    setChecks(null);
    setFailed(null);
    setChanges((changed.current += 1));
  };
  const rechecked = React.useRef(recheck);
  React.useEffect(() => {
    if (recheck === rechecked.current) return;
    rechecked.current = recheck;
    checkAgain();
    // Only a new token asks again.
  }, [recheck]);

  const review = () =>
    navigate(NEW_RUN_PATH, {
      state: { prefill: { source: "assistant", document: { inline_policy: draft }, ...(sessionId ? { assistantSession: sessionId } : {}) } },
    });

  return (
    <div data-testid="composer-run-editor" className="min-w-0 space-y-3">
      {parts.map((p) => (
        <PartCard
          key={p.section}
          section={p.section}
          value={p.value}
          status={p.status}
          edited={p.edited}
          fromBuildFile={p.fromBuildFile}
          changedSince={p.changedSince === true}
          onAccept={() => act(p.section, (c) => ({ ...c, status: "accepted" }))}
          onDiscard={() => {
            discard(sessionId, proposal, p.section);
            act(p.section, () => null);
          }}
          onEdit={(value) => act(p.section, (c) => ({ ...c, value, status: "accepted", edited: !same(value, c.proposed), fromBuildFile: same(value, c.value) ? c.fromBuildFile : false }))}
        />
      ))}
      <DroppedHosts items={left} />
      {edited.length > 0 && (
        <div data-testid="composer-edit-diff" className="space-y-1.5">
          <h3 className="text-body font-medium text-foreground">{T.CHANGED_SINCE}</h3>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{CHANGES.DIFF_FIELD}</TableHead>
                <TableHead>{CHANGES.DIFF_BEFORE}</TableHead>
                <TableHead>{CHANGES.DIFF_AFTER}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {edited.map((p) => (
                <TableRow key={p.section}>
                  <TableCell>{sectionLabel(p.section)}</TableCell>
                  <TableCell className="mono whitespace-normal break-words">{valueLines(p.proposed).join(", ")}</TableCell>
                  <TableCell className="mono whitespace-normal break-words">{valueLines(p.value).join(", ")}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      {(accepted > 0 || checks || failed || editShown) && <ChecksStrip checks={checks} subject={typeof subject === "function" ? subject(draft) : subject} kind={target.kind} busy={busy} failed={[editShown, failed]} leftOut={left.length > 0} />}
      {accepted > 0 && failed && (
        <Button type="button" variant="outline" size="sm" onClick={checkAgain}>
          {RAIL_CHECK.BUTTON}
        </Button>
      )}
      {accepted > 0 && <ReplayPanel draft={full} target={target} />}
      {accepted > 0 && !footer && (
        <>
          <Button type="button" disabled={!reviewable} onClick={review}>
            {NR_SHARED.REVIEW_RUN}
          </Button>
          {checkedLeftOut && <p className="text-meta text-muted-foreground">{T.REVIEW_HELD_LEFT_OUT}</p>}
          {heldFields.length > 0 && <p className="text-meta text-muted-foreground">{T.REVIEW_HELD_FIELD(heldFields.join(", "))}</p>}
          {!reviewable && heldBy.length === 0 && <p className="text-meta text-muted-foreground">{T.REVIEW_HELD_CHECKING}</p>}
        </>
      )}
      {accepted > 0 && footer?.({ draft: full, accepted: draft, checks, current })}
    </div>
  );
}
