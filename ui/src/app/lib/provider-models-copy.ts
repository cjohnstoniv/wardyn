/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The words for a custom endpoint's deployments and deployment routes, under its list of models.
export const PROVIDER_DEPLOYMENTS = {
  DEPLOYMENTS_LABEL: "Deployments",
  ROUTES_LABEL: "Deployment routes",
  ID_HEADING: "Deployment id",
  MODEL_HEADING: "Model",
  PATH_HEADING: "Path",
  FORMAT_HEADING: "Usage format",
  ID_LABEL: (n: number) => `Deployment ${n} id`,
  MODEL_LABEL: (n: number) => `Deployment ${n} model`,
  PATH_LABEL: (n: number) => `Route ${n} path`,
  FORMAT_LABEL: (n: number) => `Route ${n} usage format`,
  REMOVE_DEPLOYMENT: (n: number) => `Remove deployment ${n}`,
  REMOVE_ROUTE: (n: number) => `Remove route ${n}`,
  ADD_DEPLOYMENT: "Add deployment",
  ADD_ROUTE: "Add route",
  DEPLOYMENTS_CAP: "At most 64 deployments.",
  ROUTES_CAP: "At most 4 routes.",
  ID_PLACEHOLDER: "Deployment id",
  PATH_PLACEHOLDER: "/deployments/{id}/infer",
  HINT: "When an app calls the gateway by deployment id, say which listed model each deployment serves, and list the gateway's own inference routes that name one, with {id} where the id goes. Other deployments and routes are refused.",
} as const;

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
  AGENT_NO_MODEL: (agent: string) => `${agent} has no model set. With a list, each agent needs its default model from the list: set that agent's model.`,
  FAST_OFF_LIST: (agent: string, model: string) => `${agent} keeps the fast model "${model}", which is not on this list. Add it here, or change or clear its fast model.`,
  // The launch form's pick.
  PICK_LABEL: "Model",
  PICK_DEFAULT: (model?: string) => (model ? `Default (${model})` : "Default"),
  PICK_WINDOW: (tokens: number) => `${tokens.toLocaleString("en-US")} tokens of context`,
  // An audit row of the proxy refusing a model the provider does not list.
  AUDIT_REFUSED: "Refused: not on the provider's model list",
  // The run's header chip.
  RUN_MODEL: (model: string) => `Model · ${model}`,
} as const;
