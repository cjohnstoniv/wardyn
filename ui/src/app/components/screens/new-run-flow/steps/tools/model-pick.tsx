/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The model a run's own agent uses, picked from the list its provider offers. Nothing shows for a provider with
// no list: the agent's default is then the only model.

import * as React from "react";
import { PROVIDER_MODELS } from "../../../../../lib/provider-models-copy";
import type { SetupModelProvider } from "../../../../../lib/types/setup";
import { Label } from "../../../../ui/label";
import type { RunIntent } from "../../draft/run-intent";
import { setModel } from "../../lenses/tools-lens";
import { useNewRunDispatch } from "../../new-run-route";

const SELECT_CLASS =
  "h-9 w-full max-w-sm rounded-md border border-input bg-input-background px-3 text-sm outline-none focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring";

export const modelControlId = (harness: string): string => `nr-model-${harness}`;

export function ModelPick({ harness, provider, intent }: { harness: string; provider: SetupModelProvider | undefined; intent: RunIntent }) {
  const dispatch = useNewRunDispatch();
  const models = provider?.models ?? [];
  const picked = intent.model ?? "";
  // A pick the provider's list does not hold is dropped: the server refuses it, and the person never made it on this provider.
  const stale = !!provider && picked !== "" && !models.some((m) => m.id === picked);
  React.useEffect(() => {
    if (stale) dispatch({ type: "edit", apply: (i) => setModel(i, "") });
  }, [stale, dispatch]);
  if (models.length === 0) return null;

  const id = modelControlId(harness);
  return (
    <div className="flex flex-col gap-2">
      <Label htmlFor={id}>{PROVIDER_MODELS.PICK_LABEL}</Label>
      <select
        id={id}
        className={SELECT_CLASS}
        value={stale ? "" : picked}
        onChange={(e) => dispatch({ type: "edit", apply: (i) => setModel(i, e.target.value) })}
      >
        <option value="">{PROVIDER_MODELS.PICK_DEFAULT(provider?.default_models?.[harness])}</option>
        {models.map((m) => (
          <option key={m.id} value={m.id}>
            {m.context_window ? `${m.id} · ${PROVIDER_MODELS.PICK_WINDOW(m.context_window)}` : m.id}
          </option>
        ))}
      </select>
    </div>
  );
}
