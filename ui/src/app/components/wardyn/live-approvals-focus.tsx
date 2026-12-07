/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Where keyboard focus goes in the live approvals strip when what held it is taken away: an open scope menu, a row a
// decision removed, or the Deny confirmation closing. Never the page.
import * as React from "react";
import type { ApprovalRequest } from "../../lib/types";

// A card's own row on the strip: a focus target, as a plain row is, so focus has somewhere to go when the card leaves.
export function CardShell({ shellRef, children }: { shellRef: (el: HTMLDivElement | null) => void; children: React.ReactNode }) {
  return (
    <div ref={shellRef} tabIndex={-1} className="rounded-xl outline-none focus-visible:ring-ring focus-visible:ring-[3px]">
      {children}
    </div>
  );
}

// `pending` is the rendered list: a decided row is followed only once the list drawn no longer has it.
export function useStripFocus(pending: ApprovalRequest[]) {
  const rowEls = React.useRef(new Map<string, HTMLDivElement>());
  const headingEl = React.useRef<HTMLDivElement>(null);
  const quietEl = React.useRef<HTMLParagraphElement>(null);
  const focusAfter = React.useRef<string | null>(null);
  // A decision that succeeded: the row's id and the rows after it in the strip's order (those past the cap too) when it was
  // sent, kept until a rendered list shows the row gone (a failed read after the decision leaves the old list up).
  const decidedRow = React.useRef<{ id: string; after: string[] } | null>(null);
  // The strip's order as last drawn; a decision copies it before anything is awaited.
  const orderIds = React.useRef<string[]>([]);
  const [focusTick, bumpFocus] = React.useReducer((n: number) => n + 1, 0);
  // Where focus goes when an open scope menu is taken away: its row, else the heading, else the strip's one line.
  const menuLost = (id: string) => {
    focusAfter.current = id;
    bumpFocus();
  };
  // The control that opened the Deny confirmation (a row's Deny button, or the caret beside it), so closing it can go back there.
  const denyOpener = React.useRef<{ id: string; el: HTMLElement | null } | null>(null);
  const denyCaretEls = React.useRef(new Map<string, HTMLButtonElement>());
  // The dialog closing, by Cancel or after a decision: back to the opener while it is still there and on, else its row,
  // else the heading row, else the strip's one line.
  const denyClosed = () => {
    const o = denyOpener.current;
    denyOpener.current = null;
    const el = o?.el;
    const back = el && el.isConnected && !(el instanceof HTMLButtonElement && el.disabled) ? el : undefined;
    (back ?? (o ? rowEls.current.get(o.id) : undefined) ?? headingEl.current ?? quietEl.current)?.focus();
  };
  // Every drawn row, card or plain, is a focus target (tabIndex -1), so focus never has to fall to the page.
  const rowRef = (id: string) => (el: HTMLDivElement | null) => {
    if (el) rowEls.current.set(id, el);
    else rowEls.current.delete(id);
  };
  // Sends are numbered as they start. The person's latest interaction owns the focus intent: a send that finishes while a
  // newer one is still out, or after a newer one has set its intent, sets nothing.
  const started = React.useRef(0);
  const out = React.useRef(new Set<number>());
  const intentSeq = React.useRef(0);
  const begin = () => {
    const seq = ++started.current;
    out.current.add(seq);
    return seq;
  };
  const end = (seq: number) => {
    out.current.delete(seq);
  };
  const decided = (id: string, order: string[], seq: number) => {
    if (seq < intentSeq.current || [...out.current].some((s) => s > seq)) return;
    intentSeq.current = seq;
    const i = order.indexOf(id);
    decidedRow.current = { id, after: i < 0 ? [] : order.slice(i + 1) };
    bumpFocus();
  };
  React.useLayoutEffect(() => {
    const d = decidedRow.current;
    if (d !== null) {
      if (denyOpener.current) {
        // A Deny confirmation is still open: its close places focus, once.
        decidedRow.current = null;
      } else if (!pending.some((x) => x.id === d.id)) {
        // The rendered list no longer has the row. Only a row that took focus with it is followed: focus on the page body is
        // where it fell. Focus the person moved elsewhere is left alone.
        decidedRow.current = null;
        const at = document.activeElement;
        if (!at || at === document.body) {
          const next = d.after.find((id) => rowEls.current.has(id));
          (rowEls.current.get(next ?? "") ?? headingEl.current ?? quietEl.current)?.focus();
        }
      }
    }
    const id = focusAfter.current;
    if (id === null) return;
    focusAfter.current = null;
    (rowEls.current.get(id) ?? headingEl.current ?? quietEl.current)?.focus();
  }, [focusTick, pending]);
  return { rowEls, headingEl, quietEl, orderIds, rowRef, menuLost, begin, end, decided, denyOpener, denyCaretEls, denyClosed };
}
