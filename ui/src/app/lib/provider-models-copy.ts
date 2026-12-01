/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The words for a provider's list of models: the admin's editor, the model pick on the launch form and the
// run's Model chip. A pure-data module, like model-providers-copy.ts.

import { MODEL_LIST_LIMITS } from "./types/site";

export const PROVIDER_MODELS = {
  LABEL: "Models people can pick",
  HINT: "List the models a run can use on this provider. With no list, every run uses the agent's own model. The context window is shown to people and is not sent to the agent.",
  ID_LABEL: (n: number) => `Model ${n} id`,
  ID_PLACEHOLDER: "Model id",
  WINDOW_LABEL: (n: number) => `Model ${n} context window in tokens`,
  WINDOW_PLACEHOLDER: "Context window (tokens)",
  REMOVE: (n: number) => `Remove model ${n}`,
  ADD: "Add a model",
  CAP: `At most ${MODEL_LIST_LIMITS.models} models.`,
  // Checks the editor makes before Save, in the words of the server's own rules.
  BLANK_ID: (n: number) => `Model ${n} has no id. Fill it in or remove it.`,
  BAD_ID: (id: string) => `"${id}" is not a valid model id. Use letters, digits and . _ : / @ + [ ] - only, up to ${MODEL_LIST_LIMITS.id} characters.`,
  DUPLICATE: (id: string) => `"${id}" is listed twice.`,
  BAD_WINDOW: (id: string) => `The context window for "${id}" must be a whole number of tokens from 1 to ${MODEL_LIST_LIMITS.window.toLocaleString("en-US")}.`,
  NOT_SERVED: (id: string) => `"${id}" is not one of the model names this server offers. Add it to "Models runs may use" first.`,
  AGENT_OFF_LIST: (agent: string, model: string) => `${agent} is set to "${model}", which is not on this list. Add it here, or change that agent's model.`,
  // The launch form's pick.
  PICK_LABEL: "Model",
  PICK_DEFAULT: (model?: string) => (model ? `Default (${model})` : "Default"),
  PICK_WINDOW: (tokens: number) => `${tokens.toLocaleString("en-US")} tokens of context`,
  // The run's header chip.
  RUN_MODEL: (model: string) => `Model · ${model}`,
} as const;
