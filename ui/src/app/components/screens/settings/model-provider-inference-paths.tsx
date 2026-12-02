/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { Plus, Trash2 } from "lucide-react";
import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import type { InferencePath } from "../../../lib/types/site";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";

// The server's cap on inference paths (types.MaxProviderInferencePaths); the server's own refusal still stands past it.
const MAX_PATHS = 16;
// types.InferencePathShapes: the usage dialects a path may declare.
export const INFERENCE_SHAPES = ["anthropic_messages", "openai_chat", "openai_responses", "ollama"] as const;

// The model routes on base_url's host whose answers the meter reads, each with its usage format. The server
// says what it refuses; `invalid` marks the group when its own refusal named inference_paths.
export function InferencePaths({
  rows,
  onChange,
  invalid,
}: {
  rows: InferencePath[];
  onChange: (rows: InferencePath[]) => void;
  invalid?: boolean;
}) {
  const full = rows.length >= MAX_PATHS;
  const patch = (i: number, p: Partial<InferencePath>) => onChange(rows.map((r, j) => (j === i ? { ...r, ...p } : r)));
  return (
    <div
      role="group"
      aria-labelledby="mp-inference-label"
      aria-invalid={invalid || undefined}
      className={invalid ? "space-y-2 rounded-md border border-danger p-2" : "space-y-2"}
    >
      <p id="mp-inference-label" className="text-sm font-medium">
        {PROVIDER_EDITOR.INFERENCE_LABEL}
      </p>
      {rows.map((row, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input
            className="min-w-0 flex-1 font-mono"
            placeholder={PROVIDER_EDITOR.INFERENCE_PLACEHOLDER}
            aria-label={PROVIDER_EDITOR.INFERENCE_PATH_NAME(i + 1)}
            value={row.path}
            onChange={(e) => patch(i, { path: e.target.value })}
          />
          <select
            className="border-input bg-input-background h-9 rounded-md border px-3 font-mono text-sm outline-none focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring"
            aria-label={PROVIDER_EDITOR.INFERENCE_SHAPE_NAME(i + 1)}
            value={row.shape}
            onChange={(e) => patch(i, { shape: e.target.value })}
          >
            {INFERENCE_SHAPES.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label={PROVIDER_EDITOR.INFERENCE_REMOVE(i + 1)}
            onClick={() => onChange(rows.filter((_, j) => j !== i))}
          >
            <Trash2 className="size-4" aria-hidden="true" />
          </Button>
        </div>
      ))}
      <div className="flex items-center gap-2">
        <Button type="button" variant="outline" size="sm" disabled={full} onClick={() => onChange([...rows, { path: "", shape: INFERENCE_SHAPES[1] }])}>
          <Plus className="size-4" aria-hidden="true" />
          {PROVIDER_EDITOR.INFERENCE_ADD}
        </Button>
        {full && <span className="text-xs text-muted-foreground">{PROVIDER_EDITOR.INFERENCE_CAP}</span>}
      </div>
      <p className="text-xs leading-snug text-muted-foreground">{PROVIDER_EDITOR.INFERENCE_HINT}</p>
    </div>
  );
}
