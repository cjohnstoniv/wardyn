/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The editor's list of models a run may pick on a provider: the draft rows, the checks that mirror the
// server's rules, and the wire form. Pure, so the rules are testable without rendering the dialog.
import { PROVIDER_MODELS } from "../../../lib/provider-models-copy";
import { MODEL_LIST_LIMITS, type ModelProvider, type ModelProviderKind, type ProviderModel } from "../../../lib/types/site";
import type { HarnessRow, ProviderDraft } from "./model-provider-draft";

// One row as typed; the context window stays text until it is sent.
export interface ModelRowDraft {
  id: string;
  window: string;
}

// The kinds the server accepts a list on.
export const modelListKind = (kind: ModelProviderKind) =>
  kind === "anthropic_api_key" || kind === "openai_api_key" || kind === "custom_endpoint" || kind === "local_model";

export const modelRowsFrom = (models?: ProviderModel[]): ModelRowDraft[] =>
  (models ?? []).map((m) => ({ id: m.id, window: m.context_window ? String(m.context_window) : "" }));

const ID_PATTERN = /^[A-Za-z0-9._:/@+[\]-]{1,256}$/;
const windowOk = (w: string) => /^\d+$/.test(w) && Number(w) >= 1 && Number(w) <= MODEL_LIST_LIMITS.window;

// The list as it goes to the server: absent for a kind that takes none, or an empty list.
function modelsWire(d: ProviderDraft): ProviderModel[] | undefined {
  if (!modelListKind(d.kind)) return undefined;
  const rows = d.modelRows.filter((r) => r.id.trim() || r.window.trim());
  return rows.length === 0
    ? undefined
    : rows.map((r) => ({ id: r.id.trim(), ...(r.window.trim() ? { context_window: Number(r.window.trim()) } : {}) }));
}

// The record with the draft's list and nothing else changed; without a list the key is left out, never empty.
export function withModels(p: ModelProvider, d: ProviderDraft): ModelProvider {
  const { models: _stored, ...rest } = p;
  const models = modelsWire(d);
  return models ? { ...rest, models } : rest;
}

// What would be refused, in sentences. The server's own refusal still stands for anything missed here.
export function modelListProblems(d: ProviderDraft, harnesses: HarnessRow[]): string[] {
  if (!modelListKind(d.kind)) return [];
  const rows = d.modelRows.filter((r) => r.id.trim() || r.window.trim());
  if (rows.length === 0) return [];
  const out: string[] = [];
  const seen = new Set<string>();
  const listed = new Set(rows.map((r) => r.id.trim()));
  rows.forEach((r, i) => {
    const id = r.id.trim();
    if (!id) out.push(PROVIDER_MODELS.BLANK_ID(i + 1));
    else if (!ID_PATTERN.test(id)) out.push(PROVIDER_MODELS.BAD_ID(id));
    else if (seen.has(id)) out.push(PROVIDER_MODELS.DUPLICATE(id));
    else if (d.kind === "local_model" && !d.models.includes(id)) out.push(PROVIDER_MODELS.NOT_SERVED(id));
    seen.add(id);
    if (r.window.trim() && !windowOk(r.window.trim())) out.push(PROVIDER_MODELS.BAD_WINDOW(id || String(i + 1)));
  });
  // Each ticked agent's default must be on the list, and so must a fast model it keeps from the stored row (the editor
  // shows none for these kinds; providerFrom sends it on). A local model's agent asks for the first server model when
  // none is set (providerFrom).
  for (const [agent, h] of Object.entries(d.harnesses)) {
    if (!h.ticked) continue;
    const shown = harnesses.find((x) => x.id === agent)?.display ?? agent;
    const model = h.model.trim() || (d.kind === "local_model" ? (d.models[0] ?? "") : "");
    if (!model) out.push(PROVIDER_MODELS.AGENT_NO_MODEL(shown));
    else if (!listed.has(model)) out.push(PROVIDER_MODELS.AGENT_OFF_LIST(shown, model));
    const fast = h.fastModel?.trim();
    if (fast && !listed.has(fast)) out.push(PROVIDER_MODELS.FAST_OFF_LIST(shown, fast));
  }
  return out;
}
