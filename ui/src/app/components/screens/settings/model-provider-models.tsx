/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { Plus, Trash2 } from "lucide-react";
import { PROVIDER_MODELS } from "../../../lib/provider-models-copy";
import { MODEL_LIST_LIMITS } from "../../../lib/types/site";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { modelListKind, modelListProblems, type ModelRowDraft } from "./model-provider-models-draft";
import type { HarnessRow, ProviderDraft } from "./model-provider-draft";

// The models a run may pick on this provider, one row each with an optional context window. Shown only for the
// kinds the server takes a list on. The checks under the rows are the server's rules, said before Save.
export function ProviderModels({
  draft,
  harnesses,
  onChange,
}: {
  draft: ProviderDraft;
  harnesses: HarnessRow[];
  onChange: (rows: ModelRowDraft[]) => void;
}) {
  if (!modelListKind(draft.kind)) return null;
  const rows = draft.modelRows;
  const edit = (i: number, patch: Partial<ModelRowDraft>) => onChange(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)));
  const problems = modelListProblems(draft, harnesses);
  const full = rows.length >= MODEL_LIST_LIMITS.models;
  return (
    <div role="group" aria-labelledby="mp-models-label" className="space-y-2">
      <p id="mp-models-label" className="text-sm font-medium">
        {PROVIDER_MODELS.LABEL}
      </p>
      {rows.map((row, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input
            className="min-w-0 flex-[2] font-mono"
            placeholder={PROVIDER_MODELS.ID_PLACEHOLDER}
            aria-label={PROVIDER_MODELS.ID_LABEL(i + 1)}
            value={row.id}
            onChange={(e) => edit(i, { id: e.target.value })}
          />
          <Input
            className="min-w-0 flex-1 font-mono"
            inputMode="numeric"
            placeholder={PROVIDER_MODELS.WINDOW_PLACEHOLDER}
            aria-label={PROVIDER_MODELS.WINDOW_LABEL(i + 1)}
            value={row.window}
            onChange={(e) => edit(i, { window: e.target.value })}
          />
          <Button type="button" variant="ghost" size="icon" aria-label={PROVIDER_MODELS.REMOVE(i + 1)} onClick={() => onChange(rows.filter((_, j) => j !== i))}>
            <Trash2 className="size-4" aria-hidden="true" />
          </Button>
        </div>
      ))}
      {problems.length > 0 && (
        <ul role="alert" className="space-y-1 text-xs leading-snug text-danger">
          {problems.map((p) => (
            <li key={p}>{p}</li>
          ))}
        </ul>
      )}
      <div className="flex items-center gap-2">
        <Button type="button" variant="outline" size="sm" disabled={full} onClick={() => onChange([...rows, { id: "", window: "" }])}>
          <Plus className="size-4" aria-hidden="true" />
          {PROVIDER_MODELS.ADD}
        </Button>
        {full && <span className="text-xs text-muted-foreground">{PROVIDER_MODELS.CAP}</span>}
      </div>
      <p className="text-xs leading-snug text-muted-foreground">{PROVIDER_MODELS.HINT}</p>
    </div>
  );
}
