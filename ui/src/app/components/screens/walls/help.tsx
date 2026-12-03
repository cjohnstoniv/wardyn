/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The keys and legend help: a native modal dialog that lists every key and what the legend's marks mean. It closes on
// its own Esc handler, which stops the event so the run's Esc-back key never sees it, and the opener gets focus back.

import * as React from "react";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { legendRows } from "./legend";
import type { RunScene } from "./walls-model";

/** The keys the view answers to, in the strip's order, each with the word the strip and the help show. */
export const KEYS: readonly { keys: readonly string[]; label: string }[] = [
  { keys: ["H"], label: P.keysHome },
  { keys: ["Esc"], label: P.keysBack },
  { keys: ["Tab"], label: P.keysNext },
  { keys: ["Enter"], label: P.keysApprovals },
  { keys: ["[", "]"], label: P.keysStep },
  { keys: ["G"], label: P.keysGates },
  { keys: ["L"], label: P.keysList },
  { keys: ["M"], label: P.keysMotion },
  { keys: ["?"], label: P.keysHelp },
];

export const KBD = "rounded border border-border-strong px-1 font-mono text-meta text-foreground";

export interface HelpDialogProps {
  open: boolean;
  scene: RunScene;
  /** Called once the dialog has closed; the caller gives focus back to the opener. */
  onClose(): void;
}

export function HelpDialog({ open, scene, onClose }: HelpDialogProps) {
  const ref = React.useRef<HTMLDialogElement>(null);
  const titleId = React.useId();
  React.useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) {
      d.showModal();
      d.focus();
    } else if (!open && d.open) d.close();
  }, [open]);
  const close = () => {
    ref.current?.close();
    onClose();
  };
  return (
    <dialog
      ref={ref}
      tabIndex={-1}
      aria-labelledby={titleId}
      className="max-h-[80vh] w-[min(32rem,calc(100vw-2rem))] overflow-y-auto rounded-md border border-border bg-card p-0 text-foreground backdrop:bg-background/60"
      onKeyDown={(e) => {
        if (e.key !== "Escape") return;
        e.preventDefault();
        e.stopPropagation();
        close();
      }}
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
      onClick={(e) => {
        if (e.target === ref.current) close();
      }}
    >
      {open && (
        <div className="p-4">
          <h2 id={titleId} className="label-eyebrow">
            {P.helpTitle}
          </h2>
          <ul className="mt-3 space-y-1 text-body">
            {KEYS.map((k) => (
              <li key={k.label} className="flex items-center gap-2">
                <span className="flex min-w-16 gap-1">
                  {k.keys.map((x) => (
                    <kbd key={x} className={KBD}>
                      {x}
                    </kbd>
                  ))}
                </span>
                <span className="text-muted-foreground">{k.label}</span>
              </li>
            ))}
          </ul>
          <ul className="mt-4 space-y-1 text-meta">
            {legendRows(scene).map((r) => (
              <li key={r.key} className="text-foreground">
                {r.text}
              </li>
            ))}
          </ul>
        </div>
      )}
    </dialog>
  );
}
