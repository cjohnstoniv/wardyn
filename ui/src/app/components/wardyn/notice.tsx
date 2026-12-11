/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { CircleAlert, CircleCheck, Info, TriangleAlert } from "lucide-react";
import { cn } from "../ui/utils";

type Tone = "info" | "warning" | "danger" | "success";

const TONES: Record<Tone, { box: string; glyph: string; Icon: typeof Info }> = {
  info: { box: "bg-info-subtle border-info/25", glyph: "text-info", Icon: Info },
  warning: { box: "bg-warning-subtle border-warning/25", glyph: "text-warning", Icon: TriangleAlert },
  danger: { box: "bg-danger-subtle border-danger/25", glyph: "text-danger", Icon: CircleAlert },
  success: { box: "bg-success-subtle border-success/25", glyph: "text-success", Icon: CircleCheck },
};

type NoticeRole = "alert" | "status" | "note";

type NoticeProps = {
  tone: Tone;
  /** Appears after load: a polite status region. `role` wins when both are given. */
  live?: boolean;
  /** Announced as it is: "alert" after a refused press, "status" for what appears after load. None by default. */
  role?: NoticeRole;
  /** Controls for the reader (a command, a button, a link), beside the words or under them. */
  actions?: React.ReactNode;
  className?: string;
  id?: string;
  "data-testid"?: string;
  children: React.ReactNode;
} & (
  | { compact?: false; title?: string }
  // A compact notice has no title: a titled one is the full variant.
  | { compact: true; title?: never }
);

/**
 * An inline notice. The tone is a glyph plus the words, never colour alone; the text stays
 * `--foreground`, secondary lines included. `compact` is the denser box for a sentence or two
 * inside a dialog, form, list row or pane; it has no title. `role` (or `live`, a status region)
 * is for notices that appear after load.
 */
export function Notice({
  tone,
  title,
  compact,
  live,
  role,
  actions,
  className,
  id,
  "data-testid": testId,
  children,
}: NoticeProps) {
  const { box, glyph, Icon } = TONES[tone];
  return (
    <div
      id={id}
      data-testid={testId}
      role={role ?? (live ? "status" : undefined)}
      className={cn(
        "flex border",
        compact ? "gap-2 rounded-md px-2.5 py-1.5 text-body" : "gap-2.5 rounded-lg p-3 text-sm",
        box,
        className,
      )}
    >
      {/* With a 28px button the glyph is centred on the single text line (7px from the top), else 2px. */}
      <Icon
        aria-hidden="true"
        className={cn("shrink-0", compact ? (actions ? "mt-1.75 size-3.5" : "mt-0.5 size-3.5") : "mt-0.5 size-4", glyph)}
      />
      {/* Actions sit beside the words when there is room, and wrap under them when there is not. */}
      <div className={cn("flex min-w-0 flex-1 flex-wrap items-center", compact ? "gap-x-3 gap-y-1" : "gap-x-4 gap-y-1.5")}>
        <div className={cn("min-w-0 flex-1 space-y-0.5", compact ? "basis-50" : "basis-80")}>
          {title && <p className="font-medium text-foreground">{title}</p>}
          <div className="text-foreground">{children}</div>
        </div>
        {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
      </div>
    </div>
  );
}
