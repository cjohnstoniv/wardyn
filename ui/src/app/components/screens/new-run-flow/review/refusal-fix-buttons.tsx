/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The buttons under a refused MCP server's sentence, on Review and in the Name dialog. Each is described by the
// sentence it answers.

import { Button } from "../../../ui/button";
import type { NewRunLocation } from "../draft/new-run-url";
import type { RunIntent } from "../draft/run-intent";
import type { RefusalFix } from "./mcp-refusal-fix";

export function RefusalFixButtons({
  fixes,
  describedBy,
  go,
  edit,
  className,
}: {
  fixes: readonly RefusalFix[];
  /** The id of the sentence the buttons answer. */
  describedBy: string;
  go?: (loc: NewRunLocation) => void;
  edit?: (apply: (intent: RunIntent) => RunIntent) => void;
  className?: string;
}) {
  const usable = fixes.filter((f) => (f.to && go) || (f.remove && edit));
  if (usable.length === 0) return null;
  return (
    <div className={className ?? "mt-1.5 flex flex-wrap gap-2"}>
      {usable.map((f) => (
        <Button
          key={f.label}
          type="button"
          variant="outline"
          size="sm"
          aria-describedby={describedBy}
          onClick={() => {
            if (f.remove) edit?.(f.remove);
            if (f.to) go?.(f.to);
          }}
        >
          {f.label}
        </Button>
      ))}
    </div>
  );
}
