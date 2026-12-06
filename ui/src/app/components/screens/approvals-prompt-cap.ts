/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// How far one decision on the open request may reach, from the newest rows received: the Approvals screen's own copy of
// the rule the live strip applies (a row's cap, Once while its rules cannot be read).
import * as React from "react";
import { rowCap, type ApprovalRequest, type ApprovalScope } from "../../lib/types";
import { aboveCap } from "../wardyn/reason-dialog";

// The tighter of two caps; a missing one does not loosen the other.
export const tighterCap = (a?: ApprovalScope, b?: ApprovalScope): ApprovalScope | undefined => (!a ? b : !b ? a : aboveCap(a, b) ? b : a);


export function usePromptCap<P extends { id: string; maxScope?: ApprovalScope }>(prompt: P | null, pendingItems: ApprovalRequest[], waitingRows: ApprovalRequest[]) {
  // The newest answer received for each list, kept apart from the rendered rows so a decision can be checked against the
  // latest cap before React has rendered it. They are assigned where the list's read-order guard lets an answer land,
  // so an older late answer never loosens a cap. A click whose handler runs before the answer has returned is covered
  // by the server's own cap only.
  const pendingRowsRef = React.useRef<ApprovalRequest[]>([]);
  const waitingRowsRef = React.useRef<ApprovalRequest[]>([]);
  // What the newest rows say about a request: whether either list holds it, and its cap, which is the tighter one when
  // both lists carry one. A row that is present with no cap lifts the cap; a request in neither list says nothing.
  const latestCap = (id: string, a: ApprovalRequest[], b: ApprovalRequest[]): { present: boolean; cap?: ApprovalScope } => {
    const rows = [a.find((x) => x.id === id), b.find((x) => x.id === id)].filter((x): x is ApprovalRequest => !!x);
    return {
      present: rows.length > 0,
      cap: rows.map((r) => rowCap(r)).reduce<ApprovalScope | undefined>(tighterCap, undefined),
    };
  };
  // The tightest cap seen on the open request while it was in a list, and the open prompt, both read from the fetch
  // callbacks, so a cap that narrows and then drops out of both lists is never loosened back to the opening one.
  const promptRef = React.useRef<P | null>(prompt);
  promptRef.current = prompt;
  const seenCap = React.useRef<{ id: string; cap?: ApprovalScope }>({ id: "" });
  const noteSeen = () => {
    const p = promptRef.current;
    if (!p) return;
    const latest = latestCap(p.id, pendingRowsRef.current, waitingRowsRef.current);
    if (!latest.present) return;
    seenCap.current = { id: p.id, cap: tighterCap(seenCap.current.id === p.id ? seenCap.current.cap : undefined, latest.cap) };
  };
  const noteSeenRef = React.useRef(noteSeen);
  noteSeenRef.current = noteSeen;
  // One calculation for what the dialog shows and what a click may send: the cap on the newest row when either list holds
  // the request (none if that row has none), else the tighter of the cap the dialog opened with and the tightest one seen
  // while the request was listed. The opening cap is itself taken across both lists when the dialog opens.
  const effectiveCap = (id: string, a: ApprovalRequest[], b: ApprovalRequest[], opening?: ApprovalScope): ApprovalScope | undefined => {
    const latest = latestCap(id, a, b);
    return latest.present ? latest.cap : tighterCap(opening, seenCap.current.id === id ? seenCap.current.cap : undefined);
  };
  // Memoised on the value by the caller, so a poll with an equal cap hands the dialog the same object.
  const promptMax = prompt ? effectiveCap(prompt.id, pendingItems, waitingRows, prompt.maxScope) : undefined;
  return { pendingRowsRef, waitingRowsRef, promptRef, seenCap, noteSeenRef, effectiveCap, promptMax };
}
