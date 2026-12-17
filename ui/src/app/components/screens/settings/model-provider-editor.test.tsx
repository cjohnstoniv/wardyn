/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The provider editor (#537, #538): one test per state provider-editor.html /
// mp-packet-B.html draws, every visible string asserted against
// lib/model-providers-copy.ts (itself pinned to
// docs/design/model-providers-canon.md by model-providers-copy.test.ts).
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { HttpError } from "../../../lib/api/core";
import type { ModelProvidersList } from "../../../lib/api/model-providers";
import { AVAILABILITY } from "../../../lib/availability-copy";
import { T } from "../../../lib/integrations";
import { MODEL_PROVIDERS, PROVIDER_EDITOR as E, PROVIDERS } from "../../../lib/model-providers-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { AGENTS, AGENTS_EXTRA, PROVIDERS as WS_PROVIDERS, PROVIDERS_EXTRA as WS_PROVIDERS_EXTRA } from "../../../lib/workspace-providers-copy";
import { ModelProviderEditor, type ModelProviderEditorProps } from "./model-provider-editor";
import { setField } from "../../../../test/set-field";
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
const SUBSCRIPTION: ModelProvider = {
  id: "claude-subscription",
  uid: "u-4",
  name: MODEL_PROVIDERS.KIND.anthropic_subscription,
  kind: "anthropic_subscription",
  harnesses: [{ harness: "claude-code" }],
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
const box = (name: string) => screen.getByRole("checkbox", { name });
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

describe("the kind step", () => {
  it("lists all six kinds in order, and Cancel — no Next", async () => {
    const { onClose, user } = renderEditor();
    expect(screen.getByRole("heading", { name: MODEL_PROVIDERS.ADD_CTA })).toBeInTheDocument();
    const group = screen.getByRole("group", { name: E.KIND_TITLE });
    expect(within(group).getAllByRole("button").map((b) => b.textContent)).toEqual([
      MODEL_PROVIDERS.KIND.anthropic_subscription,
      MODEL_PROVIDERS.KIND.bedrock_sso,
      MODEL_PROVIDERS.KIND.anthropic_api_key,
      MODEL_PROVIDERS.KIND.openai_api_key,
      MODEL_PROVIDERS.KIND.custom_endpoint,
      MODEL_PROVIDERS.KIND.local_model,
    ]);
    await user.click(screen.getByRole("button", { name: E.CANCEL }));
    expect(onClose).toHaveBeenCalled();
  });

  it("Q1/QB-5: Claude subscription is enabled by default (subscriptionAvailable defaults true)", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_subscription }));
    expect(screen.getByText(E.PROVIDES_CLAUDE)).toBeInTheDocument();
  });

  it("QB-5: disabled with its reason, word for word, when the sign-in image doesn't resolve", async () => {
    const { user } = renderEditor({ subscriptionAvailable: false });
    const subscription = screen.getByText(E.CLAUDE_IMAGE_MISSING).closest("button")!;
    expect(subscription).toBeDisabled();
    await user.click(subscription);
    expect(screen.queryByText(E.PROVIDES_CLAUDE)).toBeNull();
    // The other options stay enabled.
    expect(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.bedrock_sso })).toBeEnabled();
  });
});

describe("E1 — a new key provider", () => {
  it("empty: named after its kind, route-through open, Claude Code ticked, Codex CLI disabled with the catalog's reason", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }));

    expect(screen.getByText(E.PROVIDES_KEY)).toBeInTheDocument();
    expect(screen.getByLabelText(E.NAME)).toHaveValue(MODEL_PROVIDERS.KIND.anthropic_api_key);
    expect(screen.getByText(E.NAME_HINT)).toBeInTheDocument();
    const gateway = screen.getByLabelText(E.ROUTE_THROUGH);
    expect(gateway).toHaveValue("");
    expect(gateway).not.toBeRequired();
    expect(document.getElementById("mp-base-url-hint")?.textContent).toBe(E.ROUTE_THROUGH_HINT("api.anthropic.com"));
    expect(screen.getByText(E.USE_WITH)).toBeInTheDocument();
    expect(box("Claude Code")).toBeChecked();
    expect(box("Codex CLI")).not.toBeChecked();
    expect(box("Codex CLI")).toBeDisabled();
    expect(screen.getByText(T.X_KEY_CODEX)).toBeInTheDocument();
    // Collapsed: no required field is empty.
    expect(screen.queryByLabelText(E.MODEL)).toBeNull();
    // Configuration only — no key field anywhere.
    expect(within(dialog()).queryByLabelText(/key$/i)).toBeNull();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeEnabled();
    expect(screen.queryByRole("button", { name: E.REMOVE })).toBeNull();
  });

  it("filled: saves the whole document with If-Match, the id made from the name, then closes with the toast", async () => {
    const { onSaved, user } = renderEditor({ list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }));
    await user.clear(screen.getByLabelText(E.NAME));
    setField(screen.getByLabelText(E.NAME), "Anthropic via LLM gateway");
    setField(screen.getByLabelText(E.ROUTE_THROUGH), "https://llm.corp.example");
    await user.click(screen.getByRole("button", { name: "Claude Code" }));
    expect(screen.getByText(E.MODEL_HINT)).toBeInTheDocument();
    setField(screen.getByLabelText(E.MODEL), "acme-claude-large");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(putMock).toHaveBeenCalledWith(
      {
        providers: [
          CORP,
          {
            id: "anthropic-via-llm-gateway",
            name: "Anthropic via LLM gateway",
            kind: "anthropic_api_key",
            base_url: "https://llm.corp.example",
            auth: undefined,
            harnesses: [{ harness: "claude-code", model: "acme-claude-large", path: undefined }],
          },
        ],
      },
      '"e1"',
    );
    expect(toast.success).toHaveBeenCalledWith(E.SAVED_TOAST);
  });
});

describe("E2 — a new endpoint on both agents", () => {
  it("empty: base URL required, the default header scheme, both agents ticked and open on their required Path", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }));

    expect(screen.getByText(E.PROVIDES_TOKEN)).toBeInTheDocument();
    expect(screen.getByLabelText(E.NAME)).toHaveValue(MODEL_PROVIDERS.KIND.custom_endpoint);
    expect(screen.getByLabelText(E.BASE_URL)).toBeRequired();
    expect(screen.getByText(E.BASE_URL_HINT)).toBeInTheDocument();
    expect(screen.getByLabelText(E.AUTH_HEADER)).toHaveValue("Authorization");
    expect(screen.getByLabelText(E.VALUE_FORMAT)).toHaveValue("Bearer {token}");
    expect(box("Claude Code")).toBeChecked();
    expect(box("Codex CLI")).toBeChecked();
    const paths = screen.getAllByLabelText(E.PATH);
    expect(paths).toHaveLength(2);
    paths.forEach((p) => expect(p).toBeRequired());
    expect(screen.getAllByText(E.MODEL_HINT)).toHaveLength(2);
    expect(screen.getByText(E.PATH_HINT_CLAUDE)).toBeInTheDocument();
    expect(screen.getByText(E.PATH_HINT_CODEX)).toBeInTheDocument();
    expect(within(dialog()).queryByLabelText(/token/i)).toBeNull();
  });

  it("an agent whose required Path is empty can't be collapsed; once filled, it can", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }));
    const chevron = screen.getByRole("button", { name: "Claude Code" });
    expect(chevron).toBeDisabled();
    await user.click(chevron);
    expect(screen.getAllByLabelText(E.PATH)).toHaveLength(2);

    setField(screen.getAllByLabelText(E.PATH)[0], "/anthropic");
    expect(chevron).toBeEnabled();
    await user.click(chevron);
    expect(screen.getAllByLabelText(E.PATH)).toHaveLength(1);
  });

  it("filled: saves corp-gateway with its paths, and the format back in its wire form", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.custom_endpoint }));
    await user.clear(screen.getByLabelText(E.NAME));
    setField(screen.getByLabelText(E.NAME), "Corp gateway");
    setField(screen.getByLabelText(E.BASE_URL), "https://gateway.corp.example");
    const [claudePath, codexPath] = screen.getAllByLabelText(E.PATH);
    setField(claudePath, "/anthropic");
    setField(codexPath, "/v1");
    setField(screen.getAllByLabelText(E.MODEL)[1], "acme-codex-large");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    await waitFor(() => expect(putMock).toHaveBeenCalled());
    const [p] = putBody().providers;
    expect(p).toMatchObject({
      id: "corp-gateway",
      name: "Corp gateway",
      kind: "custom_endpoint",
      base_url: "https://gateway.corp.example",
      auth: { header: "Authorization", format: "Bearer %s" },
      harnesses: [
        { harness: "claude-code", path: "/anthropic" },
        { harness: "codex-cli", model: "acme-codex-large", path: "/v1" },
      ],
    });
  });
});

describe("E5 — an agent that can't be ticked", () => {
  it("OpenAI: Claude Code disabled with the catalog's reason word for word, Codex CLI ticked", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.openai_api_key }));
    expect(screen.getByText(E.PROVIDES_KEY)).toBeInTheDocument();
    expect(document.getElementById("mp-base-url-hint")?.textContent).toBe(E.ROUTE_THROUGH_HINT("api.openai.com"));
    expect(box("Claude Code")).toBeDisabled();
    expect(box("Claude Code")).not.toBeChecked();
    expect(screen.getByText(T.X_OPENAI_CLAUDE)).toBeInTheDocument();
    expect(box("Codex CLI")).toBeChecked();
  });
});

describe("E3 — a new Bedrock provider (#538)", () => {
  it("empty: SSO by default, the IDC block, Model required and open, Codex CLI disabled with Bedrock's reason", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.bedrock_sso }));

    expect(screen.getByText(E.PROVIDES_SSO)).toBeInTheDocument();
    expect(screen.getByLabelText(E.NAME)).toHaveValue(MODEL_PROVIDERS.KIND.bedrock_sso);
    // No key/token/route-through field anywhere — configuration only.
    expect(screen.queryByLabelText(E.ROUTE_THROUGH)).toBeNull();
    expect(screen.queryByLabelText(E.BASE_URL)).toBeNull();

    const signIn = screen.getByRole("radiogroup", { name: E.HOW_PEOPLE_SIGN_IN });
    expect(within(signIn).getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_SSO })).toHaveAttribute("aria-checked", "true");
    expect(within(signIn).getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_BEARER })).toHaveAttribute("aria-checked", "false");

    expect(screen.getByText(E.IDC_GROUP)).toBeInTheDocument();
    expect(screen.getByLabelText(E.REGION)).toHaveValue("");
    expect(screen.getByLabelText(E.REGION)).toBeRequired();
    expect(screen.getByLabelText(AGENTS.FIELD_SSO_START_URL)).toHaveValue("");
    expect(screen.getByLabelText(AGENTS.FIELD_SSO_START_URL)).toBeRequired();
    expect(screen.getByLabelText(AGENTS_EXTRA.FIELD_SSO_ACCOUNT_ID)).toHaveValue("");
    expect(screen.getByLabelText(AGENTS_EXTRA.FIELD_SSO_ROLE_NAME)).toHaveValue("");
    expect(screen.getByText(E.SSO_SETUP_HINT)).toBeInTheDocument();

    expect(box("Claude Code")).toBeChecked();
    expect(box("Codex CLI")).not.toBeChecked();
    expect(box("Codex CLI")).toBeDisabled();
    expect(screen.getByText(T.X_BEDROCK_CODEX)).toBeInTheDocument();
    // Collapsed unless a required field is empty (QB-2) — Model is required
    // for Bedrock, so it stays open here.
    expect(screen.getByLabelText(E.MODEL)).toBeRequired();
    expect(screen.getByText(E.MODEL_HINT_BEDROCK)).toBeInTheDocument();
  });

  it("How people sign in flips to Bearer: the IDC-only fields and heading drop, the region is labelled for AWS, the provides line becomes a key line", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.bedrock_sso }));
    await user.click(screen.getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_BEARER }));

    expect(screen.getByText(E.PROVIDES_KEY)).toBeInTheDocument();
    expect(screen.getByLabelText(E.REGION_BEARER)).toBeInTheDocument();
    expect(screen.queryByText(E.IDC_GROUP)).toBeNull();
    expect(screen.queryByLabelText(AGENTS.FIELD_SSO_START_URL)).toBeNull();
    expect(screen.queryByLabelText(AGENTS_EXTRA.FIELD_SSO_ACCOUNT_ID)).toBeNull();
    expect(screen.queryByLabelText(AGENTS_EXTRA.FIELD_SSO_ROLE_NAME)).toBeNull();
  });

  it("filled: saves the SSO fields under bedrock, and the ticked agent's model", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.bedrock_sso }));
    await user.clear(screen.getByLabelText(E.NAME));
    setField(screen.getByLabelText(E.NAME), "Bedrock (prod)");
    setField(screen.getByLabelText(E.REGION), "us-east-1");
    setField(screen.getByLabelText(AGENTS.FIELD_SSO_START_URL), "https://acme.awsapps.com/start");
    setField(screen.getByLabelText(AGENTS_EXTRA.FIELD_SSO_ACCOUNT_ID), "111122223333");
    setField(screen.getByLabelText(AGENTS_EXTRA.FIELD_SSO_ROLE_NAME), "WardynBedrockUser");
    setField(screen.getByLabelText(E.MODEL), "acme.claude-sonnet");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    await waitFor(() => expect(putMock).toHaveBeenCalled());
    const [p] = putBody().providers;
    expect(p).toMatchObject({
      id: "bedrock-prod",
      name: "Bedrock (prod)",
      kind: "bedrock_sso",
      base_url: undefined,
      auth: undefined,
      bedrock: {
        region: "us-east-1",
        sso_start_url: "https://acme.awsapps.com/start",
        sso_account_id: "111122223333",
        sso_role_name: "WardynBedrockUser",
      },
      harnesses: [{ harness: "claude-code", model: "acme.claude-sonnet", path: undefined }],
    });
  });

  // Region is required for every Bedrock kind (validateProviderBedrock,
  // model_providers.go: b.Region == "" fails before the SSO-only check even
  // runs) — the browser's own required-field validation withholds submission,
  // the same way an endpoint's empty Path already does.
  it("Region required: Save is withheld when it's empty, even with everything else filled", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.bedrock_sso }));
    setField(screen.getByLabelText(AGENTS.FIELD_SSO_START_URL), "https://acme.awsapps.com/start");
    setField(screen.getByLabelText(E.MODEL), "acme.claude-sonnet");
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(putMock).not.toHaveBeenCalled();
  });

  it("editing a stored Bearer provider: Bearer is selected, no SSO-only fields, the id and kind stay put", async () => {
    const BEARER: ModelProvider = { ...BEDROCK, id: "bedrock-bearer", kind: "bedrock_bearer" };
    renderEditor({ editing: BEARER, list: list([BEARER]) });
    expect(within(dialog()).getByText(MODEL_PROVIDERS.KIND.bedrock_bearer)).toBeInTheDocument();
    expect(screen.getByText(E.PROVIDES_KEY)).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: AGENTS.MECHANISM_BEDROCK_BEARER })).toHaveAttribute("aria-checked", "true");
    expect(screen.getByLabelText(E.REGION_BEARER)).toHaveValue("us-east-1");
    expect(screen.queryByLabelText(AGENTS.FIELD_SSO_START_URL)).toBeNull();
  });
});

describe("E4 — a new Claude subscription provider (#538)", () => {
  it("empty: named after its kind, no key/token/route-through field, Claude Code ticked, Codex CLI disabled", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_subscription }));

    expect(screen.getByText(E.PROVIDES_CLAUDE)).toBeInTheDocument();
    expect(screen.getByLabelText(E.NAME)).toHaveValue(MODEL_PROVIDERS.KIND.anthropic_subscription);
    expect(screen.queryByLabelText(E.ROUTE_THROUGH)).toBeNull();
    expect(screen.queryByLabelText(E.BASE_URL)).toBeNull();
    expect(screen.queryByText(E.HOW_PEOPLE_SIGN_IN)).toBeNull();
    expect(screen.queryByText(E.IDC_GROUP)).toBeNull();

    expect(box("Claude Code")).toBeChecked();
    expect(box("Codex CLI")).not.toBeChecked();
    expect(box("Codex CLI")).toBeDisabled();
    expect(screen.getByText(T.X_SUB_CODEX)).toBeInTheDocument();
    // Model is optional for a subscription (Bedrock's own rule) — collapsed.
    expect(screen.queryByLabelText(E.MODEL)).toBeNull();
  });

  it("filled: saves the kind with no bedrock or auth block", async () => {
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_subscription }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    await waitFor(() => expect(putMock).toHaveBeenCalled());
    const [p] = putBody().providers;
    expect(p).toMatchObject({
      id: "claude-subscription",
      name: MODEL_PROVIDERS.KIND.anthropic_subscription,
      kind: "anthropic_subscription",
      base_url: undefined,
      auth: undefined,
      bedrock: undefined,
      harnesses: [{ harness: "claude-code", model: undefined, path: undefined }],
    });
  });

  it("editing: the kind chip reads Claude subscription", async () => {
    renderEditor({ editing: SUBSCRIPTION, list: list([SUBSCRIPTION]) });
    // The name equals the kind label for this fixture, so both the title and
    // the chip render it — two occurrences, not a stray duplicate.
    expect(within(dialog()).getAllByText(MODEL_PROVIDERS.KIND.anthropic_subscription)).toHaveLength(2);
    expect(screen.getByText(E.PROVIDES_CLAUDE)).toBeInTheDocument();
  });
});

describe("saving and saved", () => {
  it("Save disables at once, shows its spinner later, and keeps its label", async () => {
    let resolve!: (v: unknown) => void;
    putMock.mockImplementation(() => new Promise((r) => (resolve = r)));
    const { onSaved, user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    const save = screen.getByRole("button", { name: E.SAVE });
    expect(save).toBeDisabled();
    expect(save.querySelector(".animate-spin")).toBeNull();
    await waitFor(() => expect(save.querySelector(".animate-spin")).not.toBeNull());
    expect(save).toHaveTextContent(E.SAVE);
    expect(onSaved).not.toHaveBeenCalled();

    resolve({ providers: {}, etag: '"e2"' });
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(toast.success).toHaveBeenCalledWith(E.SAVED_TOAST);
  });
});

describe("E6 — save refused", () => {
  // The three real 400s: handlePutModelProviders writes
  // "invalid model providers: " + the validateModelProviders error.
  const BODIES = [
    'invalid model providers: model_providers: "corp-gateway": base_url: must be https:// (got "http://gateway.corp.example")',
    'invalid model providers: model_providers: "corp-gateway": codex-cli: path "v1" must start with a single / and carry no query, fragment, backslash, whitespace or .. segment',
    'invalid model providers: model_providers: "corp-gateway": claude-code: model "acme large" is not a model id — letters, digits and ._:/@+[]- , at most 256 characters',
  ];

  it.each(BODIES)("renders the server's body verbatim under the heading, and keeps what was typed: %s", async (body) => {
    putMock.mockRejectedValue(new HttpError(400, body));
    const { onSaved, user } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.clear(screen.getByLabelText(E.BASE_URL));
    setField(screen.getByLabelText(E.BASE_URL), "http://gateway.corp.example");
    await user.click(screen.getByRole("button", { name: E.SAVE }));

    const note = await screen.findByRole("alert");
    expect(within(note).getByText(PROVIDERS.SAVE_REFUSED_TITLE_ONE).textContent).toBe(PROVIDERS.SAVE_REFUSED_TITLE_ONE);
    expect(note.querySelectorAll("p")[1]?.textContent).toBe(body);
    expect(screen.getByLabelText(E.BASE_URL)).toHaveValue("http://gateway.corp.example");
    expect(onSaved).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("a 412 gets the console's shared someone-else-saved banner, not a silent overwrite", async () => {
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    const { user } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(await screen.findByText(WS_PROVIDERS.SAVED_ELSEWHERE_TITLE)).toBeInTheDocument();
  });

  it("Discard mine and reload: a different person reloads the page, not just the list", async () => {
    const assign = vi.fn();
    const reload = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign, reload });
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue({ principal: "someone-else" });
    const { user, onSaved } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(assign).toHaveBeenCalledTimes(1));
    expect(releaseMock).toHaveBeenCalledWith(true);
    expect(reload).not.toHaveBeenCalled();
    expect(onSaved).not.toHaveBeenCalled();
  });

  it("Discard mine and reload: a different person on a page with a fragment reloads it in place", async () => {
    const assign = vi.fn();
    const reload = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, hash: "#top", assign, reload });
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue({ principal: "someone-else" });
    const { user, onSaved } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(reload).toHaveBeenCalledTimes(1));
    expect(assign).not.toHaveBeenCalled();
    expect(onSaved).not.toHaveBeenCalled();
  });

  it("Discard mine and reload: the same person reloads only the list", async () => {
    const assign = vi.fn();
    const reload = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign, reload });
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue({ principal: "alice" });
    const { user, onSaved } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    expect(assign).not.toHaveBeenCalled();
    expect(reload).not.toHaveBeenCalled();
    expect(releaseMock).not.toHaveBeenCalled();
  });

  it("Discard mine and reload: no answer from /me reloads only the list", async () => {
    const assign = vi.fn();
    const reload = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign, reload });
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue(null);
    const { user, onSaved } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
    expect(assign).not.toHaveBeenCalled();
    expect(reload).not.toHaveBeenCalled();
    expect(releaseMock).not.toHaveBeenCalled();
  });

  it("Discard mine and reload: the editor is read-only until the reload answers, and a second click sends nothing", async () => {
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    let answer: (me: { principal: string }) => void = () => {};
    whoamiMock.mockReturnValue(new Promise((done) => (answer = done)));
    const { user, onSaved } = renderEditor({ editing: CORP, list: list([CORP]) });
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    const discard = await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD });
    await user.click(discard);
    expect(screen.getByLabelText(E.BASE_URL)).toBeDisabled();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
    expect(screen.getByRole("button", { name: E.REMOVE })).toBeDisabled();
    await user.click(discard);
    expect(whoamiMock).toHaveBeenCalledTimes(1);
    await act(async () => answer({ principal: "alice" }));
    expect(onSaved).toHaveBeenCalledTimes(1);
  });

  it("Discard mine and reload on a new provider: who it is available to is read-only too", async () => {
    putMock.mockRejectedValue(new HttpError(412, "Model providers changed since you loaded them — reload and retry"));
    whoamiMock.mockReturnValue(new Promise(() => {}));
    const { user } = renderEditor();
    await user.click(screen.getByRole("button", { name: MODEL_PROVIDERS.KIND.anthropic_api_key }));
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await user.click(await screen.findByRole("button", { name: WS_PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    expect(screen.getByRole("radio", { name: AVAILABILITY.ONLY })).toBeDisabled();
    expect(screen.getByRole("button", { name: E.SAVE })).toBeDisabled();
  });
});
