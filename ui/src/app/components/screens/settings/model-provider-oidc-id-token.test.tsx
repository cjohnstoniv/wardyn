/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// "Request an identity token (openid)" in the provider editor's sign-in service: on by default, off writes
// require_id_token false, back on writes nothing new, the console binding's refusal is said before Save, the
// server's refusal outlines the switch, and turning it either way is a sign-in change.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpError } from "../../../lib/api/core";
import type { ModelProvidersList } from "../../../lib/api/model-providers";
import { PROVIDER_EDITOR as E } from "../../../lib/model-providers-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { setField } from "../../../../test/set-field";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ModelProviderEditor } from "./model-provider-editor";
import { draftFrom, oidcChange, providerFrom } from "./model-provider-draft";
import { OIDC_SIGN_IN } from "../../wardyn/copy/oidc-signin";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
const putMock = vi.fn();
vi.mock("../../wardyn/availability-control", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../wardyn/availability-control")>()),
  writeAvailability: vi.fn().mockResolvedValue(undefined),
}));
vi.mock("../../../lib/api/model-providers", () => ({
  modelProviders: { putModelProviders: (...a: unknown[]) => putMock(...a) },
}));
vi.mock("../../../lib/api/secrets", () => ({
  secrets: { listSecrets: () => Promise.resolve([]) },
}));

const O = E.OIDC;
const HARNESSES = [{ id: "codex-cli", display: "Codex CLI" }];
const PASTE: ModelProvider = {
  id: "corp-sso",
  uid: "u-1",
  name: "Corp SSO",
  kind: "custom_endpoint",
  base_url: "https://llm.contoso.example",
  auth: { header: "Authorization", format: "Bearer %s" },
  harnesses: [{ harness: "codex-cli", path: "/v1" }],
};
const SIGN_IN: ModelProvider = {
  ...PASTE,
  oidc: { issuer: "https://sso.contoso.example", client_id: "wardyn-llm-client", scopes: ["llm.invoke"], identity_binding: "none" },
};
const NO_ID_TOKEN: ModelProvider = { ...SIGN_IN, oidc: { ...SIGN_IN.oidc!, require_id_token: false } };

const list = (p: ModelProvider | null, people = 0): ModelProvidersList => ({
  providers: { providers: p ? [p] : [] },
  etag: '"e1"',
  connected: p ? { [p.id]: people } : {},
});
const putBody = () => JSON.parse(JSON.stringify(putMock.mock.calls[0][0])) as { providers: ModelProvider[] };
const idToken = () => screen.getByRole("switch", { name: O.ID_TOKEN });

function renderEditor(editing: ModelProvider | null, people = 0) {
  const user = userEvent.setup();
  render(
    <OperatorProvider operator principal="alice">
      <ModelProviderEditor list={list(editing, people)} editing={editing} harnesses={HARNESSES} onClose={vi.fn()} onSaved={vi.fn()} />
    </OperatorProvider>,
  );
  return { user };
}

beforeEach(() => {
  putMock.mockReset().mockImplementation((doc) => Promise.resolve({ providers: doc, etag: '"e2"' }));
});

describe("the switch", () => {
  it("is on for a new sign-in, with its hint and the scopes hint that names openid", async () => {
    const { user } = renderEditor(PASTE);
    await user.click(screen.getByRole("radio", { name: new RegExp(`^${O.SIGN_IN}`) }));
    expect(idToken()).toHaveAttribute("aria-checked", "true");
    expect(screen.getByText(O.ID_TOKEN_ON)).toBeInTheDocument();
    expect(screen.getByText(O.SCOPES_HINT)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("off with matching on says Save is refused, and turning matching off clears it", async () => {
    const { user } = renderEditor(PASTE);
    await user.click(screen.getByRole("radio", { name: new RegExp(`^${O.SIGN_IN}`) }));
    await user.click(idToken());
    expect(screen.getByText(O.ID_TOKEN_OFF)).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(O.ID_TOKEN_NEEDS_UNBOUND);
    expect(screen.getByText(O.SCOPES_HINT_NO_OPENID)).toBeInTheDocument();
    await user.click(screen.getByRole("switch", { name: O.BIND }));
    expect(screen.queryByText(O.ID_TOKEN_NEEDS_UNBOUND)).not.toBeInTheDocument();
    // With no identity token the binding's warning says nothing is recorded.
    expect(screen.getByText(O.BIND_OFF_NO_ID_TOKEN)).toBeInTheDocument();
    expect(screen.queryByText(O.BIND_OFF)).not.toBeInTheDocument();
  });

  it("the sign-in failures for a missing identity token and a refused scope name this switch", () => {
    expect(OIDC_SIGN_IN.FAIL.id_token_missing("Corp SSO")).toContain(`"${O.ID_TOKEN.replace(" (openid)", "")}"`);
    expect(OIDC_SIGN_IN.FAIL.scope_refused("Corp SSO")).toContain(`"${O.ID_TOKEN.replace(" (openid)", "")}"`);
  });

  it("a stored false opens off", () => {
    renderEditor(NO_ID_TOKEN);
    expect(idToken()).toHaveAttribute("aria-checked", "false");
  });
});

describe("the round trip", () => {
  it("off saves require_id_token false beside binding none", async () => {
    const { user } = renderEditor(PASTE);
    await user.click(screen.getByRole("radio", { name: new RegExp(`^${O.SIGN_IN}`) }));
    setField(screen.getByLabelText(new RegExp(`^${O.ISSUER}`)), "https://sso.contoso.example");
    setField(screen.getByLabelText(new RegExp(`^${O.CLIENT_ID}`)), "wardyn-llm-client");
    setField(screen.getByPlaceholderText(O.SCOPES_PLACEHOLDER), "llm.invoke ");
    await user.click(screen.getByRole("switch", { name: O.BIND }));
    await user.click(idToken());
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(putBody().providers[0].oidc).toEqual({
      issuer: "https://sso.contoso.example",
      client_id: "wardyn-llm-client",
      scopes: ["llm.invoke"],
      identity_binding: "none",
      require_id_token: false,
    });
  });

  it("back on writes no require_id_token at all", async () => {
    const { user } = renderEditor(NO_ID_TOKEN);
    await user.click(idToken());
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    await waitFor(() => expect(putMock).toHaveBeenCalled());
    expect(putBody().providers[0].oidc).toEqual(SIGN_IN.oidc);
    expect(putBody().providers[0].oidc).not.toHaveProperty("require_id_token");
  });

  it("the draft keeps a stored true and an unrelated save is no sign-in change", () => {
    const stored = { ...SIGN_IN, oidc: { ...SIGN_IN.oidc!, require_id_token: true } };
    const draft = draftFrom(stored, HARNESSES);
    expect(draft.oidcIdToken).toBe(true);
    expect(providerFrom({ ...draft, name: "Renamed" }, stored, []).oidc?.require_id_token).toBe(true);
    expect(oidcChange(stored, providerFrom({ ...draft, name: "Renamed" }, stored, []))).toBeNull();
    expect(draftFrom(SIGN_IN, HARNESSES).oidcIdToken).toBe(true);
    expect(draftFrom(NO_ID_TOKEN, HARNESSES).oidcIdToken).toBe(false);
  });

  it("either way is a sign-in change, as the server's address reads it", () => {
    expect(oidcChange(SIGN_IN, NO_ID_TOKEN)).toBe("edited");
    expect(oidcChange(NO_ID_TOKEN, SIGN_IN)).toBe("edited");
  });
});

describe("saving", () => {
  it("a change to the switch with people connected asks first and writes nothing yet", async () => {
    const { user } = renderEditor(SIGN_IN, 3);
    await user.click(idToken());
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(O.CONFIRM_BODY(3))).toBeInTheDocument();
    expect(putMock).not.toHaveBeenCalled();
  });

  it("the server's refusal is shown as sent and outlines the switch", async () => {
    const sentence = 'model_providers: "corp-sso": oidc.require_id_token false is allowed only with identity_binding "none"';
    putMock.mockRejectedValue(new HttpError(400, sentence, "", "", "", "", undefined, "", "", "oidc.require_id_token"));
    const { user } = renderEditor(NO_ID_TOKEN);
    await user.click(screen.getByRole("button", { name: E.SAVE }));
    expect(await screen.findByText(sentence)).toBeInTheDocument();
    expect(idToken().closest("[data-invalid]")).not.toBeNull();
  });
});
