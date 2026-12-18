/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The provider editor (#537, #538): one test per state the design draws,
// mp-packet-B.html draws, every visible string asserted against
// lib/model-providers-copy.ts (itself pinned to
// docs/design/model-providers-canon.md by model-providers-copy.test.ts).
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { HttpError } from "../../../lib/api/core";
import type { ModelProvidersList } from "../../../lib/api/model-providers";
import { MODEL_PROVIDERS, PROVIDER_EDITOR as E, PROVIDERS } from "../../../lib/model-providers-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { AGENTS } from "../../../lib/workspace-providers-copy";
import { ModelProviderEditor, type ModelProviderEditorProps } from "./model-provider-editor";
import { addressChanged, providerIdFrom } from "./model-provider-draft";
import { setField } from "../../../../test/set-field";
import { expectActionBar } from "../../../../test/action-bar";
import { OperatorProvider } from "../../wardyn/operator-context";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const whoamiMock = vi.fn();
vi.mock("../../../lib/api/health", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/health")>("../../../lib/api/health");
  return { ...actual, health: { ...actual.health, whoami: (...a: unknown[]) => whoamiMock(...a) } };
});

const releaseMock = vi.fn();
vi.mock("../../../lib/use-unsaved-guard", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/use-unsaved-guard")>("../../../lib/use-unsaved-guard");
  return { ...actual, releaseUnloadGuard: (...a: unknown[]) => releaseMock(...a) };
});

const putMock = vi.fn();
vi.mock("../../../lib/api/model-providers", () => ({
  modelProviders: { putModelProviders: (...a: unknown[]) => putMock(...a) },
}));

const HARNESSES = [
  { id: "claude-code", display: "Claude Code" },
  { id: "codex-cli", display: "Codex CLI" },
];

const CORP: ModelProvider = {
  id: "corp-gateway",
  uid: "u-1",
  name: "Corp gateway",
  kind: "custom_endpoint",
  base_url: "https://gateway.corp.example",
  auth: { header: "Authorization", format: "Bearer %s" },
  harnesses: [
    { harness: "claude-code", path: "/anthropic" },
    { harness: "codex-cli", model: "acme-codex-large", path: "/v1" },
  ],
};
const ANTHROPIC: ModelProvider = {
  id: "anthropic-api-key",
  uid: "u-2",
  name: MODEL_PROVIDERS.KIND.anthropic_api_key,
  kind: "anthropic_api_key",
  harnesses: [{ harness: "claude-code" }],
};
const BEDROCK: ModelProvider = {
  id: "bedrock-prod",
  uid: "u-3",
  name: "Bedrock (prod)",
  kind: "bedrock_sso",
  bedrock: {
    region: "us-east-1",
    sso_start_url: "https://acme.awsapps.com/start",
    sso_account_id: "111122223333",
    sso_role_name: "WardynBedrockUser",
  },
  harnesses: [{ harness: "claude-code", model: "acme.claude-sonnet" }],
};

function list(providers: ModelProvider[] = [], connected: Record<string, number> = {}): ModelProvidersList {
  return { providers: { providers }, etag: '"e1"', connected };
}

function renderEditor(props: Partial<ModelProviderEditorProps> = {}) {
  const onClose = vi.fn();
  const onSaved = vi.fn();
  const user = userEvent.setup();
  render(
    <OperatorProvider operator principal="alice">
      <ModelProviderEditor
        list={list()}
        editing={null}
        harnesses={HARNESSES}
        onClose={onClose}
        onSaved={onSaved}
        {...props}
      />
    </OperatorProvider>,
  );
  return { onClose, onSaved, user };
}

const dialog = () => screen.getByRole("dialog");
const alert = () => screen.getByRole("alertdialog");
const putBody = () => putMock.mock.calls[0][0] as { providers: ModelProvider[] };

afterEach(() => {
  vi.restoreAllMocks();
});

beforeEach(() => {
  whoamiMock.mockReset();
  releaseMock.mockReset();
  putMock.mockReset().mockImplementation((doc) => Promise.resolve({ providers: doc, etag: '"e2"' }));
  vi.mocked(toast.success).mockReset();
  vi.mocked(toast.error).mockReset();
});

// #3064: Remove far left in danger text, Cancel (ghost) then Save provider, the filled teal one, last.
describe("the action bar", () => {
  it("editing: Remove far left, then Cancel and Save provider on the right", () => {
    renderEditor({ editing: CORP, list: list([CORP, ANTHROPIC], { "corp-gateway": 12 }) });
    expect(E.SAVE).toBe("Save provider");
    expectActionBar(screen.getByRole("button", { name: "Save provider" }), {
      secondary: within(dialog()).getByRole("button", { name: E.CANCEL }),
      destructive: screen.getByRole("button", { name: E.REMOVE }),
    });
  });

  it("adding: Cancel and Save provider on the right, no Remove", async () => {
    const { user } = renderEditor({ list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }));
    expectActionBar(screen.getByRole("button", { name: "Save provider" }), {
      secondary: within(dialog()).getByRole("button", { name: E.CANCEL }),
    });
    expect(screen.queryByRole("button", { name: E.REMOVE })).toBeNull();
  });
});

describe("editing", () => {
  it("titles the dialog with the name and a kind chip, never shows the id, and keeps the id on save", async () => {
    const { user } = renderEditor({ editing: CORP, list: list([CORP, ANTHROPIC], { "corp-gateway": 12 }) });
    expect(screen.getByRole("heading", { name: "Corp gateway" })).toBeInTheDocument();
    expect(within(dialog()).getByText(MODEL_PROVIDERS.KIND.custom_endpoint)).toBeInTheDocument();
    expect(within(dialog()).queryByText(/corp-gateway/)).toBeNull();
    expect(screen.getByText(E.PROVIDES_TOKEN)).toBeInTheDocument();
    expect(screen.getByLabelText(E.NAME)).toHaveValue("Corp gateway");
    expect(screen.getByLabelText(E.BASE_URL)).toHaveValue("https://gateway.corp.example");
    expect(screen.getByRole("button", { name: E.REMOVE })).toBeInTheDocument();

    // A rename is no change of address: no confirm, even with 12 people connected.
    await user.clear(screen.getByLabelText(E.NAME));
    setField(screen.getByLabelText(E.NAME), "Corp gateway (EU)");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(putBody().providers.map((p) => [p.id, p.name, p.uid])).toEqual([
      ["corp-gateway", "Corp gateway (EU)", "u-1"],
      ["anthropic-api-key", MODEL_PROVIDERS.KIND.anthropic_api_key, "u-2"],
    ]);
  });
});

describe("E7 — remove confirm", () => {
  it("token wording: Remove deletes the provider from the document", async () => {
    const { onSaved, user } = renderEditor({ editing: CORP, list: list([CORP, ANTHROPIC]) });
    await user.click(screen.getByRole("button", { name: E.REMOVE }));
    expect(within(alert()).getByText(E.DELETE_TITLE("Corp gateway"))).toBeInTheDocument();
    expect(within(alert()).getByText(E.DELETE_BODY)).toBeInTheDocument();
    await user.click(within(alert()).getByRole("button", { name: E.REMOVE }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(putMock).toHaveBeenCalledWith({ providers: [ANTHROPIC] }, '"e1"');
  });

  it("key wording, and Cancel writes nothing", async () => {
    const { user } = renderEditor({ editing: ANTHROPIC, list: list([CORP, ANTHROPIC]) });
    await user.click(screen.getByRole("button", { name: E.REMOVE }));
    expect(within(alert()).getByText(E.DELETE_TITLE(MODEL_PROVIDERS.KIND.anthropic_api_key))).toBeInTheDocument();
    expect(within(alert()).getByText(E.DELETE_BODY_KEY)).toBeInTheDocument();
    await user.click(within(alert()).getByRole("button", { name: E.CANCEL }));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(putMock).not.toHaveBeenCalled();
  });
});

describe("E8 — remove blocked", () => {
  it("while it is an agent's default: names the agent, and Remove is disabled", async () => {
    const { user } = renderEditor({ editing: CORP, list: list([CORP]), defaultFor: ["claude-code"] });
    await user.click(screen.getByRole("button", { name: E.REMOVE }));
    expect(within(alert()).getByText(E.DELETE_TITLE("Corp gateway"))).toBeInTheDocument();
    expect(within(alert()).getByText(E.DELETE_BLOCKED("Corp gateway", "Claude Code"))).toBeInTheDocument();
    expect(within(alert()).getByRole("button", { name: E.REMOVE })).toBeDisabled();
  });
});

describe("E9 — changing where it sends requests", () => {
  const cases: [string, ModelProvider, number, string][] = [
    ["tokens, 12 people", CORP, 12, E.ADDRESS_BODY(12)],
    ["keys, 12 people", ANTHROPIC, 12, E.ADDRESS_BODY_KEY(12)],
    ["token, one person", CORP, 1, E.ADDRESS_BODY_ONE],
    ["key, one person", ANTHROPIC, 1, E.ADDRESS_BODY_KEY_ONE],
  ];

  it.each(cases)("%s: asks first, and Save in the confirm writes", async (_, provider, n, body) => {
    const { onSaved, user } = renderEditor({ editing: provider, list: list([provider], { [provider.id]: n }) });
    const url = screen.getByLabelText(provider.kind === "custom_endpoint" ? E.BASE_URL : E.ROUTE_THROUGH);
    await user.clear(url);
    setField(url, "https://new.corp.example");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    expect(within(alert()).getByText(E.ADDRESS_TITLE(provider.name!))).toBeInTheDocument();
    expect(within(alert()).getByText(body)).toBeInTheDocument();
    expect(putMock).not.toHaveBeenCalled();
    await user.click(within(alert()).getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(putBody().providers[0].base_url).toBe("https://new.corp.example");
  });

  it("a changed path asks too; Cancel writes nothing", async () => {
    const { user } = renderEditor({ editing: CORP, list: list([CORP], { "corp-gateway": 12 }) });
    await user.click(screen.getByRole("button", { name: "Claude Code" }));
    const path = screen.getByLabelText(E.PATH);
    await user.clear(path);
    setField(path, "/claude");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(within(alert()).getByText(E.ADDRESS_BODY(12))).toBeInTheDocument();
    await user.click(within(alert()).getByRole("button", { name: E.CANCEL }));
    expect(putMock).not.toHaveBeenCalled();
  });

  it("with nobody connected yet, Save saves with no confirm", async () => {
    const { onSaved, user } = renderEditor({ editing: CORP, list: list([CORP], { "corp-gateway": 0 }) });
    await user.clear(screen.getByLabelText(E.BASE_URL));
    setField(screen.getByLabelText(E.BASE_URL), "https://new.corp.example");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  // Bedrock's region or endpoint — a key kind, so the key wording.
  it("a changed Bedrock region asks too, with the key wording", async () => {
    const { user } = renderEditor({ editing: BEDROCK, list: list([BEDROCK], { "bedrock-prod": 3 }) });
    await user.clear(screen.getByLabelText(E.REGION));
    setField(screen.getByLabelText(E.REGION), "eu-west-1");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(within(alert()).getByText(E.ADDRESS_BODY_KEY(3))).toBeInTheDocument();
    await user.click(within(alert()).getByRole("button", { name: E.CANCEL }));
    expect(putMock).not.toHaveBeenCalled();
  });

  // Owner ruling 2026-09-25 (PR #1038 review): switching SSO <-> Bearer on an
  // existing Bedrock provider mints a fresh UID server-side (assignModelProviderUIDs)
  // and orphans every stored credential — the SAME fact rule 8 already confirms
  // for an address change, so it reuses that confirm verbatim rather than a new one.
  it("switching How people sign in on a stored Bedrock provider asks too, with the key wording; Cancel writes nothing", async () => {
    const { user } = renderEditor({ editing: BEDROCK, list: list([BEDROCK], { "bedrock-prod": 3 }) });
    await user.click(screen.getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_BEARER }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    expect(within(alert()).getByText(E.ADDRESS_TITLE(BEDROCK.name!))).toBeInTheDocument();
    expect(within(alert()).getByText(E.ADDRESS_BODY_KEY(3))).toBeInTheDocument();
    expect(putMock).not.toHaveBeenCalled();
    await user.click(within(alert()).getByRole("button", { name: E.CANCEL }));
    expect(putMock).not.toHaveBeenCalled();
  });

  it("switching How people sign in and confirming Save writes the new kind, dropping the SSO-only fields but keeping region and base_url", async () => {
    const withEndpoint: ModelProvider = {
      ...BEDROCK,
      bedrock: { ...BEDROCK.bedrock, base_url: "https://vpce.us-east-1.bedrock.example" },
    };
    const { onSaved, user } = renderEditor({ editing: withEndpoint, list: list([withEndpoint], { "bedrock-prod": 3 }) });
    await user.click(screen.getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_BEARER }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(within(alert()).getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(putBody().providers[0]).toMatchObject({
      id: "bedrock-prod",
      kind: "bedrock_bearer",
      bedrock: {
        region: "us-east-1",
        base_url: "https://vpce.us-east-1.bedrock.example",
        sso_start_url: undefined,
        sso_account_id: undefined,
        sso_role_name: undefined,
      },
    });
  });
});

describe("the draft rules", () => {
  it("the id is the name's slug, suffixed when taken", () => {
    expect(providerIdFrom("Corp gateway", [])).toBe("corp-gateway");
    expect(providerIdFrom("Corp gateway", ["corp-gateway", "corp-gateway-2"])).toBe("corp-gateway-3");
    expect(providerIdFrom("  ¡Acme!  LLM ", [])).toBe("acme-llm");
    expect(providerIdFrom("***", [])).toBe("provider");
  });

  it("rule 8 reads the address as the server stores it", () => {
    expect(addressChanged(CORP, { ...CORP, base_url: "https://gateway.corp.example/" })).toBe(false);
    expect(addressChanged(CORP, { ...CORP, auth: { header: "Authorization", format: "Token %s" } })).toBe(false);
    expect(addressChanged(CORP, { ...CORP, auth: { header: "X-Api-Key", format: "%s" } })).toBe(true);
    expect(addressChanged(ANTHROPIC, { ...ANTHROPIC, base_url: "https://llm.corp.example" })).toBe(true);
  });

  it("rule 8 also reads Bedrock's region and endpoint, but not the AWS sign-in portal or its pin", () => {
    expect(addressChanged(BEDROCK, { ...BEDROCK, bedrock: { ...BEDROCK.bedrock, region: "eu-west-1" } })).toBe(true);
    expect(
      addressChanged(BEDROCK, { ...BEDROCK, bedrock: { ...BEDROCK.bedrock, base_url: "https://vpce.example" } }),
    ).toBe(true);
    expect(
      addressChanged(BEDROCK, { ...BEDROCK, bedrock: { ...BEDROCK.bedrock, sso_start_url: "https://other.awsapps.com/start" } }),
    ).toBe(false);
    expect(
      addressChanged(BEDROCK, { ...BEDROCK, bedrock: { ...BEDROCK.bedrock, sso_account_id: "999988887777" } }),
    ).toBe(false);
  });
});

describe("extra headers in the editor", () => {
  const HEADER_BODY =
    'invalid model providers: model_providers: "corp-gateway": extra_headers: "X-Portkey-Api-Key" is this provider\'s own credential header';
  const WITH_HEADER: ModelProvider = { ...CORP, extra_headers: [{ name: "X-Portkey-Provider", value: "anthropic" }] };

  it("a refused save shows the server's sentence verbatim in the refusal box, and the fields keep what was typed", async () => {
    putMock.mockRejectedValue(new HttpError(400, HEADER_BODY));
    const { onSaved, user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }));
    setField(screen.getByLabelText(E.BASE_URL), "https://gateway.corp.example");
    setField(screen.getAllByLabelText(E.PATH)[0], "/anthropic");
    setField(screen.getAllByLabelText(E.PATH)[1], "/v1");
    await user.click(screen.getByRole("button", { name: E.HEADERS_ADD }));
    setField(screen.getByPlaceholderText(E.HEADER_NAME_PLACEHOLDER), "x-portkey-api-key");
    setField(screen.getByPlaceholderText(E.HEADER_VALUE_PLACEHOLDER), "team");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    const note = await screen.findByRole("alert");
    expect(within(note).getByText(PROVIDERS.SAVE_REFUSED_TITLE_ONE)).toBeInTheDocument();
    expect(note.querySelectorAll("p")[1]?.textContent).toBe(HEADER_BODY);
    expect(screen.getByPlaceholderText(E.HEADER_NAME_PLACEHOLDER)).toHaveValue("x-portkey-api-key");
    expect(screen.getByPlaceholderText(E.HEADER_VALUE_PLACEHOLDER)).toHaveValue("team");
    expect(screen.getByLabelText(E.BASE_URL)).toHaveValue("https://gateway.corp.example");
    expect(onSaved).not.toHaveBeenCalled();
  });

  it("a changed header on a provider people have connected to asks the address confirm; Cancel writes nothing", async () => {
    const { user } = renderEditor({ editing: WITH_HEADER, list: list([WITH_HEADER], { "corp-gateway": 12 }) });
    const value = screen.getByPlaceholderText(E.HEADER_VALUE_PLACEHOLDER);
    await user.clear(value);
    setField(value, "openai");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(within(alert()).getByText(E.ADDRESS_TITLE(WITH_HEADER.name!))).toBeInTheDocument();
    expect(within(alert()).getByText(E.ADDRESS_BODY(12))).toBeInTheDocument();
    await user.click(within(alert()).getByRole("button", { name: E.CANCEL }));
    expect(putMock).not.toHaveBeenCalled();
  });

  it("a save with no header edit asks nothing and keeps the stored rows", async () => {
    const { onSaved, user } = renderEditor({ editing: WITH_HEADER, list: list([WITH_HEADER], { "corp-gateway": 12 }) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(putBody().providers[0].extra_headers).toEqual([{ name: "X-Portkey-Provider", value: "anthropic" }]);
  });
});
