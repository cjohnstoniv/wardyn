/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The models list on a provider: the rows, the checks before Save, and the record it writes, with and without a list.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ModelProvidersList } from "../../../lib/api/model-providers";
import { PROVIDER_EDITOR as E, MODEL_PROVIDERS } from "../../../lib/model-providers-copy";
import { PROVIDER_MODELS as T } from "../../../lib/provider-models-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { setField } from "../../../../test/set-field";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ModelProviderEditor } from "./model-provider-editor";
import { draftFrom, newDraft, providerFrom } from "./model-provider-draft";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
const putMock = vi.fn();
vi.mock("../../../lib/api/model-providers", () => ({
  modelProviders: { putModelProviders: (...a: unknown[]) => putMock(...a) },
}));

const HARNESSES = [
  { id: "claude-code", display: "Claude Code" },
  { id: "codex-cli", display: "Codex CLI" },
];
const ANTHROPIC: ModelProvider = { id: "anthropic-api-key", uid: "u-2", name: MODEL_PROVIDERS.KIND.anthropic_api_key, kind: "anthropic_api_key", harnesses: [{ harness: "claude-code" }] };
const LISTED: ModelProvider = {
  ...ANTHROPIC,
  harnesses: [{ harness: "claude-code", model: "big-x" }],
  models: [{ id: "big-x", context_window: 200000 }, { id: "small-x" }],
};
// An agent's default must be on a list, so a list built from none starts from an agent that names one.
const WITH_DEFAULT: ModelProvider = { ...ANTHROPIC, harnesses: [{ harness: "claude-code", model: "big-x" }] };
const LOCAL: ModelProvider = {
  id: "ollama",
  uid: "u-5",
  name: "Ollama",
  kind: "local_model",
  base_url: "http://ollama.internal:11434",
  local: { models: ["llama3:8b", "qwen3:4b"] },
  harnesses: [{ harness: "codex-cli", model: "llama3:8b" }],
};
const BEDROCK: ModelProvider = { id: "bedrock-prod", uid: "u-3", name: "Bedrock", kind: "bedrock_sso", bedrock: { region: "us-east-1" }, harnesses: [{ harness: "claude-code" }] };

function list(providers: ModelProvider[]): ModelProvidersList {
  return { providers: { providers }, etag: '"e1"', connected: {} };
}
function open(editing: ModelProvider) {
  const user = userEvent.setup();
  render(
    <OperatorProvider operator principal="alice">
      <ModelProviderEditor list={list([editing])} editing={editing} harnesses={HARNESSES} onClose={vi.fn()} onSaved={vi.fn()} />
    </OperatorProvider>,
  );
  return user;
}
const saved = () => (putMock.mock.calls[0][0] as { providers: ModelProvider[] }).providers[0];
const save = (user: ReturnType<typeof userEvent.setup>) => user.click(screen.getByRole("button", { name: E.SAVE }));

beforeEach(() => {
  putMock.mockReset().mockImplementation((doc) => Promise.resolve({ providers: doc, etag: '"e2"' }));
});

describe("draft round trip", () => {
  it("a provider with no list gets no models key, whether or not it had one before", () => {
    for (const p of [ANTHROPIC, LOCAL, BEDROCK]) {
      const out = providerFrom(draftFrom(p, HARNESSES), p, []);
      expect(Object.keys(out)).not.toContain("models");
      expect(JSON.stringify(out)).not.toContain('"models":[{');
    }
    expect(Object.keys(providerFrom(newDraft("anthropic_api_key", HARNESSES), null, []))).not.toContain("models");
  });

  it("a stored list comes back as it was", () => {
    expect(providerFrom(draftFrom(LISTED, HARNESSES), LISTED, []).models).toEqual(LISTED.models);
  });

  it("an emptied list leaves the key out rather than sending []", () => {
    const d = draftFrom(LISTED, HARNESSES);
    expect(Object.keys(providerFrom({ ...d, modelRows: [] }, LISTED, []))).not.toContain("models");
  });

  it("a kind that takes no list never sends one", () => {
    const d = { ...draftFrom(BEDROCK, HARNESSES), modelRows: [{ id: "x", window: "" }] };
    expect(providerFrom(d, BEDROCK, []).models).toBeUndefined();
  });
});

describe("the models editor", () => {
  it("is drawn for a kind that takes a list", () => {
    open(ANTHROPIC);
    expect(screen.getByText(T.LABEL)).toBeInTheDocument();
  });

  it("is not drawn for a kind that takes none", () => {
    open(BEDROCK);
    expect(screen.queryByText(T.LABEL)).toBeNull();
  });

  it("adds rows with an id and a context window and writes them", async () => {
    const user = open(WITH_DEFAULT);
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), " big-x ");
    setField(screen.getByRole("textbox", { name: T.WINDOW_LABEL(1) }), "200000");
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(2) }), "small-x");
    await save(user);
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(saved().models).toEqual([{ id: "big-x", context_window: 200000 }, { id: "small-x" }]);
  });

  it("saves a provider with no list without a models key", async () => {
    const user = open(ANTHROPIC);
    await save(user);
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(Object.keys(saved())).not.toContain("models");
  });

  it("removes a row", async () => {
    const user = open(LISTED);
    await user.click(screen.getByRole("button", { name: T.REMOVE(2) }));
    await save(user);
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(saved().models).toEqual([{ id: "big-x", context_window: 200000 }]);
  });

  it("refuses a repeated id, with a sentence, and holds Save", async () => {
    const user = open(LISTED);
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(3) }), "small-x");
    expect(screen.getByText(T.DUPLICATE("small-x"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
  });

  it("refuses a bad id and a bad context window", async () => {
    const user = open({ ...ANTHROPIC, harnesses: [{ harness: "claude-code", model: "ok-model" }] });
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), "has space");
    expect(screen.getByText(T.BAD_ID("has space"))).toBeInTheDocument();
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), "ok-model");
    setField(screen.getByRole("textbox", { name: T.WINDOW_LABEL(1) }), "0");
    expect(screen.getByText(T.BAD_WINDOW("ok-model"))).toBeInTheDocument();
    setField(screen.getByRole("textbox", { name: T.WINDOW_LABEL(1) }), "10000001");
    expect(screen.getByText(T.BAD_WINDOW("ok-model"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    setField(screen.getByRole("textbox", { name: T.WINDOW_LABEL(1) }), "10000000");
    expect(screen.queryByText(T.BAD_WINDOW("ok-model"))).toBeNull();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeEnabled();
  });

  it("holds Save while an agent's model is not on the list", async () => {
    const user = open({ ...LISTED, harnesses: [{ harness: "claude-code", model: "huge-x" }] });
    expect(screen.getByText(T.AGENT_OFF_LIST("Claude Code", "huge-x"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(3) }), "huge-x");
    expect(screen.getByRole("button", { name: E.SAVE })).toBeEnabled();
  });

  it("holds Save while a ticked agent has no model, until that agent's model is set from the list", () => {
    open({ ...LISTED, harnesses: [{ harness: "claude-code" }] });
    expect(screen.getByText(T.AGENT_NO_MODEL("Claude Code"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    setField(document.getElementById("mp-h-claude-code-model") as HTMLInputElement, "big-x");
    expect(screen.queryByText(T.AGENT_NO_MODEL("Claude Code"))).toBeNull();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeEnabled();
  });

  it("holds Save while a fast model the agent keeps is not on the list, until it is added", async () => {
    const endpoint: ModelProvider = {
      id: "gw", uid: "u-9", name: "Gateway", kind: "custom_endpoint", base_url: "https://gw.corp.example",
      harnesses: [{ harness: "claude-code", model: "big-x", path: "/v1", fast_model: "tiny-x" }],
      models: [{ id: "big-x" }],
    };
    const user = open(endpoint);
    expect(screen.getByText(T.FAST_OFF_LIST("Claude Code", "tiny-x"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(2) }), "tiny-x");
    expect(screen.queryByText(T.FAST_OFF_LIST("Claude Code", "tiny-x"))).toBeNull();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeEnabled();
  });

  it.each([
    ["cleared", "", undefined],
    ["replaced", "big-x", "big-x"],
  ])("saves a narrower list once the fast model it dropped is %s", async (_how, typed, wire) => {
    const endpoint: ModelProvider = {
      id: "gw", uid: "u-9", name: "Gateway", kind: "custom_endpoint", base_url: "https://gw.corp.example",
      harnesses: [{ harness: "claude-code", model: "big-x", path: "/v1", fast_model: "tiny-x" }],
      models: [{ id: "big-x" }, { id: "tiny-x" }],
    };
    const user = open(endpoint);
    await user.click(screen.getByRole("button", { name: T.REMOVE(2) }));
    expect(screen.getByText(T.FAST_OFF_LIST("Claude Code", "tiny-x"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    const fastField = screen.getByRole("textbox", { name: E.FAST_MODEL });
    expect(fastField).toHaveValue("tiny-x");
    setField(fastField, typed);
    expect(screen.queryByText(/keeps the fast model/)).toBeNull();
    await save(user);
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(saved().models).toEqual([{ id: "big-x" }]);
    expect(saved().harnesses?.[0]).toEqual({ harness: "claude-code", model: "big-x", path: "/v1", fast_model: wire });
  });

  it("on a local model server each id must be a model name the server offers", async () => {
    const user = open(LOCAL);
    await user.click(screen.getByRole("button", { name: T.ADD }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), "mistral");
    expect(screen.getByText(T.NOT_SERVED("mistral"))).toBeInTheDocument();
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), "llama3:8b");
    expect(screen.queryByText(T.NOT_SERVED("llama3:8b"))).toBeNull();
    await save(user);
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(saved().models).toEqual([{ id: "llama3:8b" }]);
  });

  it("stops at the most the server takes", async () => {
    const many: ModelProvider = { ...ANTHROPIC, models: Array.from({ length: 64 }, (_, i) => ({ id: `m${i}` })) };
    open(many);
    expect(screen.getByRole("button", { name: T.ADD })).toBeDisabled();
    expect(screen.getByText(T.CAP)).toBeInTheDocument();
  });
});
