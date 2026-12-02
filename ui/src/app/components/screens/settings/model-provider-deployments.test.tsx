/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The deployments and deployment routes of a custom endpoint: where the section shows, its rows and caps, what a
// save writes, and how a refused save marks the group and the row it names.
import * as React from "react";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../test/set-field";
import { HttpError } from "../../../lib/api/core";
import type { ModelProvidersList } from "../../../lib/api/model-providers";
import { PROVIDER_EDITOR as E } from "../../../lib/model-providers-copy";
import { PROVIDER_DEPLOYMENTS as T } from "../../../lib/provider-models-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ModelProviderEditor } from "./model-provider-editor";
import { draftFrom, providerFrom, type ProviderDraft } from "./model-provider-draft";
import { ProviderDeployments } from "./model-provider-deployments";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
const putMock = vi.fn();
vi.mock("../../../lib/api/model-providers", () => ({
  modelProviders: { putModelProviders: (...a: unknown[]) => putMock(...a) },
}));

const HARNESSES = [{ id: "claude-code", display: "Claude Code" }];
const GATEWAY: ModelProvider = {
  id: "corp-gateway",
  uid: "u-1",
  name: "Corp gateway",
  kind: "custom_endpoint",
  base_url: "https://gateway.example.com/v1",
  auth: { header: "Authorization", format: "Bearer %s" },
  path_prefixes: ["/deployments"],
  models: [{ id: "big-1" }, { id: "small-1" }],
  harnesses: [{ harness: "claude-code", model: "big-1", path: "/anthropic" }],
};
const MAPPED: ModelProvider = {
  ...GATEWAY,
  deployments: [{ id: "dep-7f3a9c", model: "big-1" }],
  deployment_routes: [{ path: "/deployments/{id}/infer", shape: "openai_chat" }],
};
const OPENAI: ModelProvider = { id: "openai-key", uid: "u-2", name: "OpenAI key", kind: "openai_api_key", harnesses: [{ harness: "codex-cli" }] };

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

beforeEach(() => {
  putMock.mockReset().mockImplementation((doc) => Promise.resolve({ providers: doc, etag: '"e2"' }));
});

describe("where the section shows", () => {
  it("is drawn for a custom endpoint with models, empty: the two labels, two add buttons and the one help line", () => {
    open(GATEWAY);
    expect(screen.getByRole("group", { name: T.DEPLOYMENTS_LABEL })).toBeInTheDocument();
    expect(screen.getByRole("group", { name: T.ROUTES_LABEL })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.ADD_DEPLOYMENT })).toBeEnabled();
    expect(screen.getByRole("button", { name: T.ADD_ROUTE })).toBeEnabled();
    expect(screen.getAllByText(T.HINT)).toHaveLength(1);
    expect(screen.queryByText(T.ID_HEADING)).toBeNull();
  });

  it("is hidden when no models are listed, and on any other kind", () => {
    open({ ...GATEWAY, models: undefined });
    expect(screen.queryByText(T.DEPLOYMENTS_LABEL)).toBeNull();
  });

  it("is hidden for an OpenAI key", () => {
    open(OPENAI);
    expect(screen.queryByText(T.DEPLOYMENTS_LABEL)).toBeNull();
  });
});

describe("rows", () => {
  it("shows a stored deployment and route, the model select offering exactly the listed ids", () => {
    open(MAPPED);
    expect(screen.getByRole("textbox", { name: T.ID_LABEL(1) })).toHaveValue("dep-7f3a9c");
    const model = screen.getByRole("combobox", { name: T.MODEL_LABEL(1) });
    expect(model).toHaveValue("big-1");
    expect(Array.from(model.querySelectorAll("option")).map((o) => o.textContent)).toEqual(["big-1", "small-1"]);
    expect(screen.getByRole("textbox", { name: T.PATH_LABEL(1) })).toHaveValue("/deployments/{id}/infer");
    const format = screen.getByRole("combobox", { name: T.FORMAT_LABEL(1) });
    expect(format).toHaveValue("openai_chat");
    expect(Array.from(format.querySelectorAll("option")).map((o) => o.textContent)).toEqual(["anthropic_messages", "openai_chat", "openai_responses", "ollama"]);
  });

  it("adds, edits and removes rows by their own names, and saves them", async () => {
    const user = open(GATEWAY);
    await user.click(screen.getByRole("button", { name: T.ADD_DEPLOYMENT }));
    setField(screen.getByRole("textbox", { name: T.ID_LABEL(1) }), " dep-1 ");
    await user.selectOptions(screen.getByRole("combobox", { name: T.MODEL_LABEL(1) }), "small-1");
    await user.click(screen.getByRole("button", { name: T.ADD_DEPLOYMENT }));
    await user.click(screen.getByRole("button", { name: T.REMOVE_DEPLOYMENT(2) }));
    await user.click(screen.getByRole("button", { name: T.ADD_ROUTE }));
    setField(screen.getByRole("textbox", { name: T.PATH_LABEL(1) }), "/deployments/{id}/infer");
    await user.selectOptions(screen.getByRole("combobox", { name: T.FORMAT_LABEL(1) }), "ollama");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(saved().deployments).toEqual([{ id: "dep-1", model: "small-1" }]);
    expect(saved().deployment_routes).toEqual([{ path: "/deployments/{id}/infer", shape: "ollama" }]);
  });

  it("drops a blank row, and leaves the keys out when none is left", async () => {
    const user = open(MAPPED);
    await user.click(screen.getByRole("button", { name: T.REMOVE_DEPLOYMENT(1) }));
    await user.click(screen.getByRole("button", { name: T.REMOVE_ROUTE(1) }));
    await user.click(screen.getByRole("button", { name: T.ADD_ROUTE }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(Object.keys(saved())).not.toContain("deployments");
    expect(Object.keys(saved())).not.toContain("deployment_routes");
  });

  it("a save with nothing typed leaves both keys unset", async () => {
    const user = open(GATEWAY);
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(Object.keys(saved())).not.toContain("deployments");
    expect(Object.keys(saved())).not.toContain("deployment_routes");
  });

  it("an unknown field on the record rides through an edit", () => {
    const stored = { ...MAPPED, future_field: { a: 1 } } as ModelProvider;
    const out = providerFrom(draftFrom(stored, HARNESSES), stored, []);
    expect((out as unknown as Record<string, unknown>).future_field).toEqual({ a: 1 });
    expect(out.deployments).toEqual(MAPPED.deployments);
    expect(out.deployment_routes).toEqual(MAPPED.deployment_routes);
  });

  it("a kind that takes none never sends them", () => {
    const d = { ...draftFrom(OPENAI, HARNESSES), deploymentRows: [{ id: "x", model: "m" }] };
    expect(providerFrom(d, OPENAI, []).deployments).toBeUndefined();
  });
});

describe("the caps", () => {
  function Harness({ deployments, routes }: { deployments: number; routes: number }) {
    const base = draftFrom(GATEWAY, HARNESSES);
    const [draft, setDraft] = React.useState<ProviderDraft>({
      ...base,
      deploymentRows: Array.from({ length: deployments }, (_, i) => ({ id: `dep-${i}`, model: "big-1" })),
      deploymentRoutes: Array.from({ length: routes }, (_, i) => ({ path: `/r${i}/{id}/x`, shape: "openai_chat" })),
    });
    return <ProviderDeployments draft={draft} onChange={(p) => setDraft({ ...draft, ...p })} refused={null} refusedAt={null} />;
  }

  it("below them Add is enabled and no cap sentence shows", () => {
    render(<Harness deployments={63} routes={3} />);
    expect(screen.getByRole("button", { name: T.ADD_DEPLOYMENT })).toBeEnabled();
    expect(screen.getByRole("button", { name: T.ADD_ROUTE })).toBeEnabled();
    expect(screen.queryByText(T.DEPLOYMENTS_CAP)).toBeNull();
    expect(screen.queryByText(T.ROUTES_CAP)).toBeNull();
  });

  it("at 64 deployments and 4 routes Add is disabled and the cap shows once", () => {
    render(<Harness deployments={64} routes={4} />);
    expect(screen.getByRole("button", { name: T.ADD_DEPLOYMENT })).toBeDisabled();
    expect(screen.getByRole("button", { name: T.ADD_ROUTE })).toBeDisabled();
    expect(screen.getAllByText(T.DEPLOYMENTS_CAP)).toHaveLength(1);
    expect(screen.getAllByText(T.ROUTES_CAP)).toHaveLength(1);
    expect(T.DEPLOYMENTS_CAP).toBe("At most 64 deployments.");
    expect(T.ROUTES_CAP).toBe("At most 4 routes.");
  });
});

describe("a refused save", () => {
  const refuse = (sentence: string, field: string) =>
    putMock.mockRejectedValue(new HttpError(400, `invalid model providers: model_providers: "corp-gateway": ${sentence}`, "model_provider_deployment_invalid", "", "", "", undefined, "", "", field));

  it("a sentence that names a deployment marks its id, the group and says the sentence once in the group", async () => {
    const sentence = 'deployments[0] id "dep-7f3a9c" is listed twice';
    refuse(sentence, "deployments");
    const user = open(MAPPED);
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    const group = await screen.findByRole("group", { name: T.DEPLOYMENTS_LABEL });
    await waitFor(() => expect(group).toHaveAttribute("aria-invalid", "true"));
    expect(screen.getByRole("textbox", { name: T.ID_LABEL(1) })).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByRole("combobox", { name: T.MODEL_LABEL(1) })).not.toHaveAttribute("aria-invalid");
    expect(group.textContent).toContain(sentence);
    expect(screen.getByRole("group", { name: T.ROUTES_LABEL })).not.toHaveAttribute("aria-invalid");
  });

  it("a sentence about the model marks the select, not the id", async () => {
    refuse('deployments[0] "dep-7f3a9c": model "big-1" is not one of models', "deployments");
    const user = open(MAPPED);
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(screen.getByRole("combobox", { name: T.MODEL_LABEL(1) })).toHaveAttribute("aria-invalid", "true"));
    expect(screen.getByRole("textbox", { name: T.ID_LABEL(1) })).not.toHaveAttribute("aria-invalid");
  });

  it("a route sentence marks the group and the path it names, verbatim", async () => {
    const sentence = 'deployment_routes[0] "/deployments/{id}/infer" is a model or batch route the gate already reads, for some deployment id; list only the gateway\'s own operations';
    refuse(sentence, "deployment_routes");
    const user = open(MAPPED);
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    const group = await screen.findByRole("group", { name: T.ROUTES_LABEL });
    await waitFor(() => expect(group).toHaveAttribute("aria-invalid", "true"));
    expect(screen.getByRole("textbox", { name: T.PATH_LABEL(1) })).toHaveAttribute("aria-invalid", "true");
    expect(group.textContent).toContain(sentence);
  });

  it("a group-level sentence marks the group and no row", async () => {
    refuse("deployments needs models: each deployment maps to a listed model", "deployments");
    const user = open({ ...MAPPED, models: undefined });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    const group = await screen.findByRole("group", { name: T.DEPLOYMENTS_LABEL });
    await waitFor(() => expect(group).toHaveAttribute("aria-invalid", "true"));
    expect(screen.getByRole("textbox", { name: T.ID_LABEL(1) })).not.toHaveAttribute("aria-invalid");
  });
});
