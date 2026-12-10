/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The model pick on Harness setup: hidden for a provider with no list, shown with one, carried to the create
// request as `model`, and dropped when the provider changes.
import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { SCENARIO_ACCESS } from "../../../../../lib/new-run-fixtures/scenarios/tools";
import { CLAUDE_UNGATED, MCP_DOCS, PROVIDER_ACCESS, withFacts } from "../../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { PROVIDER_MODELS as T } from "../../../../../lib/provider-models-copy";
import type { SetupModelProvider } from "../../../../../lib/types/setup";
import { intentToWire } from "../../draft/intent-to-wire";
import type { RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../../new-run-route";
import { HarnessSetup } from "./harness-setup";
import { MODEL_PROVIDERS } from "../../../../../lib/model-providers-copy";

const h = vi.hoisted(() => ({ providers: [] as unknown[] }));
vi.mock("../../../../wardyn/model-access-context", () => ({
  useModelAccessDoor: () => ({ openDoor: vi.fn(), open: false, operator: false }),
  useShellSetupStatus: () => ({ status: { model_providers: h.providers, provider_access: PROVIDER_ACCESS }, refresh: () => {} }),
}));

const LISTED: SetupModelProvider = {
  id: "anthropic-key", name: MODEL_PROVIDERS.KIND.anthropic_api_key, kind: "api_key", harnesses: ["claude-code"], host: "api.anthropic.com",
  models: [{ id: "big-x", context_window: 200000 }, { id: "small-x" }], default_models: { "claude-code": "big-x" },
};
const PLAIN: SetupModelProvider = { id: "plain-key", name: "Plain key", kind: "api_key", harnesses: ["claude-code"], host: "api.example" };
const OTHER: SetupModelProvider = { ...LISTED, id: "other-key", name: "Other key", models: [{ id: "huge-y" }], default_models: { "claude-code": "huge-y" } };
const STARTS: RunIntent = { tools: [{ id: "claude-code", kind: "harness", model_provider: "anthropic-key" }], startup: { kind: "harness", tool: "claude-code" } };

function Seed({ intent, children }: { intent: RunIntent; children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const [seeded, setSeeded] = React.useState(false);
  React.useEffect(() => { dispatch({ type: "seed", origin: { kind: "import" }, intent }); setSeeded(true); }, [dispatch, intent]);
  return seeded ? <>{children}</> : null;
}
function Live() {
  const { intent } = useNewRunDraft();
  return (
    <>
      <HarnessSetup access={{ ...withFacts(SCENARIO_ACCESS.member, [CLAUDE_UNGATED], [MCP_DOCS]), setup: [] }} intent={intent} answered names={new Map([["claude-code", "Claude Code"]])} onSignedIn={() => {}} />
      <pre data-testid="body">{JSON.stringify(intentToWire(intent).body)}</pre>
    </>
  );
}
const show = (intent: RunIntent = STARTS) =>
  render(<NewRunDraftProvider owner="alice"><Seed intent={intent}><Live /></Seed></NewRunDraftProvider>);
const body = () => JSON.parse(screen.getByTestId("body").textContent ?? "{}") as Record<string, unknown>;
const pick = () => screen.queryByRole("combobox", { name: T.PICK_LABEL });

beforeEach(() => { h.providers = [LISTED, PLAIN, OTHER]; });
afterEach(() => { cleanup(); vi.clearAllMocks(); });

describe("the model pick", () => {
  it("is not drawn for a provider with no list", () => {
    show({ ...STARTS, tools: [{ id: "claude-code", kind: "harness", model_provider: "plain-key" }] });
    expect(pick()).toBeNull();
  });

  it("is not drawn for a harness the run does not start", () => {
    show({ tools: STARTS.tools });
    expect(pick()).toBeNull();
  });

  it("offers the harness default, then each listed model with its context window", () => {
    show();
    const options = Array.from(pick()!.querySelectorAll("option")).map((o) => [o.value, o.textContent]);
    expect(options).toEqual([
      ["", T.PICK_DEFAULT("big-x")],
      ["big-x", `big-x · ${T.PICK_WINDOW(200000)}`],
      ["small-x", "small-x"],
    ]);
    expect(pick()).toHaveValue("");
  });

  it("sends no model until one is picked", () => {
    show();
    expect(body()).not.toHaveProperty("model");
  });

  it("sends the pick as the request's top-level model, and the default again as none", async () => {
    const user = userEvent.setup();
    show();
    await user.selectOptions(pick()!, "small-x");
    expect(body().model).toBe("small-x");
    await user.selectOptions(pick()!, "");
    expect(body()).not.toHaveProperty("model");
  });

  it("clears the pick when the provider changes", async () => {
    const user = userEvent.setup();
    show();
    await user.selectOptions(pick()!, "small-x");
    await user.selectOptions(screen.getByRole("combobox", { name: "Model provider" }), "other-key");
    expect(body()).not.toHaveProperty("model");
    expect(pick()).toHaveValue("");
    expect(screen.getByRole("option", { name: "huge-y" })).toBeInTheDocument();
  });

  it("drops a pick the provider's list does not hold", () => {
    show({ ...STARTS, model: "retired-x" });
    expect(body()).not.toHaveProperty("model");
  });

  it("keeps a pick the list holds", () => {
    show({ ...STARTS, model: "small-x" });
    expect(pick()).toHaveValue("small-x");
    expect(body().model).toBe("small-x");
  });
});
