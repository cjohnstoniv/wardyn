/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { WorkspaceProvidersSnapshot } from "../../lib/api/providers";

// Fixes pinned here:
//  - a failed deleteSecret() must surface a toast.error.
//  - AddSecretDialog must warn before overwriting an existing secret name.

const toastError = vi.fn();
const toastSuccess = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastError(...a), success: (...a: unknown[]) => toastSuccess(...a) },
}));

const listSecretsMock = vi.fn();
const deleteSecretMock = vi.fn();
const setSecretMock = vi.fn();
const listSecretsMineMock = vi.fn();
// The screen reads its own rows through the route that names their namespace. By default those reads answer from
// the same fixtures as the legacy reads they replaced: the shared list from listSecretsMock, a member's own from
// listSecretsMineMock's `mine`.
const listScopedMock = vi.fn((scope: string) =>
  scope === "shared" ? listSecretsMock() : Promise.resolve(listSecretsMineMock()).then((r: { mine: string[] }) => r.mine),
);
vi.mock("../../lib/api/secrets", () => ({
  secrets: {
    listScoped: (scope: string) => listScopedMock(scope),
    listSecrets: () => listSecretsMock(),
    listSecretsMine: () => listSecretsMineMock(),
    deleteSecret: (...a: unknown[]) => deleteSecretMock(...a),
    setSecret: (...a: unknown[]) => setSecretMock(...a),
  },
}));

// #381 F3/F8: SecretsScreen reads the real WARDYN_GIT_PAT_BROKER switch off
// GET /workspace-providers when the caller is an operator. Defaults to
// resolving nothing (the fetch's own .catch keeps the ON default) unless a
// test overrides it.
const getWorkspaceProvidersMock = vi.fn<() => Promise<WorkspaceProvidersSnapshot>>(() =>
  Promise.reject(new Error("not mocked")),
);
vi.mock("../../lib/api/providers", () => ({
  providers: { getWorkspaceProviders: () => getWorkspaceProvidersMock() },
}));

import { SecretsScreen, AddSecretDialog } from "./secrets";
import { LANE_META } from "../../lib/scm-provider";
import { STATES } from "../wardyn/states";
import { HttpError } from "../../lib/api/core";
import { SECRETS_PAGE } from "../wardyn/copy/components";
import { MemoryRouter } from "react-router-dom";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import type { SetupStatus } from "../../lib/types";
import { LaggingRouter } from "../../../test/lagging-router";

describe("SecretsScreen — delete error handling", () => {
  beforeEach(() => {
    toastError.mockClear();
    toastSuccess.mockClear();
    listSecretsMock.mockReset();
    deleteSecretMock.mockReset();
    listSecretsMock.mockResolvedValue(["anthropic-api-key"]);
  });

  // Open the row's dropdown menu and click "Delete", then confirm in the alert
  // dialog. Radix DropdownMenu needs real pointer events, so we drive it with
  // userEvent (pointer checks disabled for jsdom).
  async function deleteFirstSecret() {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const menuBtn = await screen.findByRole("button", { name: /secret actions/i });
    await user.click(menuBtn);
    const deleteItem = await screen.findByRole("menuitem", { name: /delete/i });
    await user.click(deleteItem);
    const confirm = await screen.findByRole("button", { name: /delete secret/i });
    await user.click(confirm);
  }

  it("a read the server worded shows its sentence, not the default line", async () => {
    listSecretsMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
    render(<SecretsScreen />);
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("reads the search text from the URL, so Back from a row lands on the same filtered list", async () => {
    listSecretsMock.mockResolvedValue(["anthropic-api-key", "openai-api-key"]);
    render(
      <MemoryRouter initialEntries={["/?q=openai"]}>
        <SecretsScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByText("openai-api-key")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("Search secrets by name…")).toHaveValue("openai");
    expect(screen.queryByText("anthropic-api-key")).toBeNull();
  });

  it("typing several characters quickly keeps them all while the URL answers late", async () => {
    listSecretsMock.mockResolvedValue(["anthropic-api-key", "openai-api-key"]);
    render(
      <LaggingRouter>
        <SecretsScreen />
      </LaggingRouter>,
    );
    await screen.findByText("openai-api-key");
    const box = screen.getByPlaceholderText("Search secrets by name…");
    // Each keystroke lands before the URL has echoed the last one; the box must keep what was typed.
    for (const text of ["a", "ab", "abc"]) {
      fireEvent.change(box, { target: { value: text } });
      expect(box).toHaveValue(text);
    }
    await new Promise((r) => setTimeout(r, 80));
    expect(box).toHaveValue("abc");
  });

  it("names each row's actions menu after the secret", async () => {
    render(<SecretsScreen />);
    expect(await screen.findByRole("button", { name: "Secret actions: anthropic-api-key" })).toBeInTheDocument();
  });

  it("surfaces a toast.error when deleteSecret() rejects (no longer silent)", async () => {
    deleteSecretMock.mockRejectedValue(new Error("HTTP 403: forbidden"));
    render(<SecretsScreen />);
    await screen.findByText("anthropic-api-key");

    await deleteFirstSecret();

    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastSuccess).not.toHaveBeenCalled();
  });

  it("toasts success when deletion succeeds", async () => {
    deleteSecretMock.mockResolvedValue(undefined);
    render(<SecretsScreen />);
    await screen.findByText("anthropic-api-key");

    await deleteFirstSecret();

    await waitFor(() => expect(toastSuccess).toHaveBeenCalledTimes(1));
    expect(toastError).not.toHaveBeenCalled();
  });
});

describe("AddSecretDialog — a name the list did not have but the server did", () => {
  beforeEach(() => {
    setSecretMock
      .mockReset()
      .mockRejectedValueOnce(new HttpError(409, "A secret with this name already exists", "secret_exists"))
      .mockResolvedValue(undefined);
  });

  it("a name the list did not have but the server did: the first save writes nothing and asks", async () => {
    const onSaved = vi.fn();
    render(<AddSecretDialog open onOpenChange={() => {}} existingNames={[]} onSaved={onSaved} />);
    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: "npm-token" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "npm-new-value-123" } });
    expect(screen.queryByText(/already exists/i)).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: /save secret/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledTimes(1));
    expect(setSecretMock).toHaveBeenLastCalledWith("npm-token", "npm-new-value-123", { scope: undefined, createOnly: true });
    // Refused unwritten: the dialog now asks exactly as for a listed name, and nothing counts as saved.
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    expect(onSaved).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: /overwrites/i }));
    expect(setSecretMock).toHaveBeenCalledTimes(1);
    fireEvent.click(await screen.findByRole("button", { name: /^overwrite secret$/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledTimes(2));
    expect(setSecretMock).toHaveBeenLastCalledWith("npm-token", "npm-new-value-123", { scope: undefined, createOnly: false });
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith("npm-token"));
  });
});

describe("AddSecretDialog — overwrite warning", () => {
  beforeEach(() => {
    setSecretMock.mockReset();
    setSecretMock.mockResolvedValue(undefined);
  });

  it("warns and requires a second confirm when the name already exists", async () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        existingNames={["anthropic-api-key"]}
      />,
    );

    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "anthropic-api-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-new" } });

    // The overwrite warning must be visible.
    expect(screen.getByText(/already exists/i)).toBeInTheDocument();

    // First click does NOT save — it asks for confirmation (button flips).
    const save = screen.getByRole("button", { name: /overwrites/i });
    fireEvent.click(save);
    expect(setSecretMock).not.toHaveBeenCalled();

    // Second click (now "Overwrite secret") commits.
    const overwrite = await screen.findByRole("button", { name: /^overwrite secret$/i });
    fireEvent.click(overwrite);
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("anthropic-api-key", "sk-new", { scope: undefined, createOnly: false }));
  });

  it("saves immediately (no warning) for a new, non-colliding name", async () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        existingNames={["anthropic-api-key"]}
      />,
    );

    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "openai-api-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-other" } });
    expect(screen.queryByText(/already exists/i)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /save secret/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("openai-api-key", "sk-other", { scope: undefined, createOnly: true }));
  });
});

describe("SecretsScreen — Standing chip (SCM ladder rungs 2/3)", () => {
  beforeEach(() => {
    listSecretsMock.mockReset();
  });

  it("shows the Standing chip only on ssh-key-*/git-pat-* rows", async () => {
    listSecretsMock.mockResolvedValue(["ssh-key-github-com", "other-secret"]);
    render(<SecretsScreen />);
    await screen.findByText("ssh-key-github-com");

    const standingRow = screen.getByText("ssh-key-github-com").closest("tr")!;
    expect(within(standingRow).getByText("Standing")).toBeInTheDocument();

    const plainRow = screen.getByText("other-secret").closest("tr")!;
    expect(within(plainRow).queryByText("Standing")).not.toBeInTheDocument();
  });

  it("the chip says a clone uses the key by itself only for the two names one does", async () => {
    listSecretsMock.mockResolvedValue(["ssh-key-dev-azure-com", "ssh-key-git-example-com", "git-pat-github-com"]);
    render(<SecretsScreen />);
    const chip = async (name: string) => within((await screen.findByText(name)).closest("tr")!).getByText("Standing").closest("[title]");
    expect(await chip("ssh-key-dev-azure-com")).toHaveAttribute("title", expect.stringMatching(/^Auto-used by workspace runs/));
    expect(await chip("ssh-key-git-example-com")).toHaveAttribute("title", expect.stringMatching(/any run with a grant that names it/));
    expect(await chip("git-pat-github-com")).toHaveAttribute("title", expect.stringMatching(/any run with a grant that names it/));
  });
});

describe("AddSecretDialog — provider chips", () => {
  // ticket: F5
  it("offers provider chips on a blank-name open and prefills the Name field on click", async () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    const user = userEvent.setup();

    const nameInput = screen.getByLabelText(/name/i) as HTMLInputElement;
    expect(nameInput.value).toBe("");

    await user.click(screen.getByRole("button", { name: "npm-token" }));
    expect(nameInput.value).toBe("npm-token");

    // Never touches the Value field — chips prefill the name only.
    expect((screen.getByLabelText(/^value$/i) as HTMLTextAreaElement).value).toBe("");
  });

  it("clears the Name field back to blank via the Custom… chip", async () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    const user = userEvent.setup();
    const nameInput = screen.getByLabelText(/name/i) as HTMLInputElement;

    await user.click(screen.getByRole("button", { name: "kubeconfig" }));
    expect(nameInput.value).toBe("kubeconfig");

    await user.click(screen.getByRole("button", { name: /custom/i }));
    expect(nameInput.value).toBe("");
  });

  it("does NOT show provider chips when opened with a prefilled name (rotate flow)", () => {
    render(
      <AddSecretDialog open onOpenChange={() => {}} initialName="anthropic-api-key" />,
    );
    expect(screen.queryByRole("button", { name: "npm-token" })).toBeNull();
  });

  it("offers no model key name the API refuses, as a chip or as the example, and says where model keys go", () => {
    render(
      <MemoryRouter initialEntries={["/admin/secrets"]}>
        <AddSecretDialog open onOpenChange={() => {}} />
      </MemoryRouter>,
    );
    for (const refused of ["anthropic-api-key", "openai-api-key"]) {
      expect(screen.queryByRole("button", { name: refused })).toBeNull();
    }
    const nameInput = screen.getByLabelText(/^name/i);
    expect(nameInput).toHaveAttribute("placeholder", "npm-token");
    expect(nameInput).toHaveAccessibleDescription(SECRETS_PAGE.MODEL_KEYS_HINT.ADMIN);
  });

  it("in the User view, says a model key goes under the person's own model connections", () => {
    render(
      <MemoryRouter initialEntries={["/secrets"]}>
        {/* An empty provider block still shows the model connections card, so the pointer has somewhere to point. */}
        <ModelAccessProvider status={{ model_providers: [] } as unknown as SetupStatus} onRefresh={() => {}}>
          <AddSecretDialog open onOpenChange={() => {}} ownRows />
        </ModelAccessProvider>
      </MemoryRouter>,
    );
    expect(screen.getByLabelText(/^name/i)).toHaveAccessibleDescription(SECRETS_PAGE.MODEL_KEYS_HINT.USER);
  });

  it("no longer suggests the legacy github-pat/gitlab-pat names (superseded by git-pat-<slug>)", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    expect(screen.queryByRole("button", { name: "github-pat" })).toBeNull();
    expect(screen.queryByRole("button", { name: "gitlab-pat" })).toBeNull();
  });
});

// L2: AddSecretDialog's locked, host-aware mode (design "Prompt D") — the SCM
// ladder/Credentials quick-add open this with lockName+host+lane instead of a
// blank editable dialog. The blank-name/rotate paths above are pinned to their
// EXISTING behavior and must stay green untouched by this mode.
describe("AddSecretDialog — locked, host-aware mode", () => {
  // ticket: L2
  beforeEach(() => {
    setSecretMock.mockReset();
    setSecretMock.mockResolvedValue(undefined);
  });

  it("locks the Name field: readOnly, aria-readonly, and immune to attempted edits", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="dev.azure.com"
        lane="pat"
        initialName="git-pat-dev-azure-com"
      />,
    );
    const nameInput = screen.getByLabelText(/name/i) as HTMLInputElement;
    expect(nameInput).toHaveAttribute("readonly");
    expect(nameInput).toHaveAttribute("aria-readonly", "true");
    expect(nameInput.className).toMatch(/font-mono/);

    fireEvent.change(nameInput, { target: { value: "not-the-real-name" } });
    expect(nameInput.value).toBe("git-pat-dev-azure-com");
  });

  it("renders the host fact block exactly once, with the given lane chip — never as an input", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="dev.azure.com"
        lane="pat"
        initialName="git-pat-dev-azure-com"
        patBroker
      />,
    );
    // The host is a fact (Mono text), not a labelled/editable field.
    expect(screen.getByText("dev.azure.com")).toBeInTheDocument();
    expect(screen.queryByLabelText(/host/i)).toBeNull();
    // A LITERAL string, not LANE_META.pat.label — asserting through the same
    // constant the component reads is self-referential and would not have
    // caught #381 (the label read "PAT · in-sandbox" here long after the
    // broker went on by default; see the OFF-position test below for the
    // other half of this pin).
    expect(screen.getByText("PAT · brokered")).toBeInTheDocument();
  });

  // #381 F8: the ON-default test above proves nothing about the off
  // position — this is the real coverage the review found missing.
  it("renders the pre-0.7 in-sandbox label when the broker is known off", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="dev.azure.com"
        lane="pat"
        initialName="git-pat-dev-azure-com"
        patBroker={false}
      />,
    );
    expect(screen.getByText("PAT · in-sandbox")).toBeInTheDocument();
    expect(screen.queryByText("PAT · brokered")).not.toBeInTheDocument();
  });

  it("defaults the lane chip via laneOfName(name) when `lane` is omitted", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="github.com"
        initialName="ssh-key-github-com"
      />,
    );
    expect(screen.getByText(LANE_META.ssh.label)).toBeInTheDocument();
  });

  it("Name helper names the real host", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="ghes.corp.internal"
        lane="pat"
        initialName="git-pat-ghes-corp-internal"
      />,
    );
    // This name is a convention, not a binding, so the hint must point at the grant
    // that does bind it (and must not repeat the host: the fact block already shows it).
    expect(screen.getByText(/locked — the conventional name for this host/i)).toBeInTheDocument();
    expect(screen.getByText(/git_pat grant that names it/i)).toBeInTheDocument();
  });

  it("a key a workspace run's SSH clone uses by name says so", () => {
    render(
      <AddSecretDialog open onOpenChange={() => {}} lockName host="github.com" lane="ssh" initialName="ssh-key-github-com" />,
    );
    expect(screen.getByText(/a workspace run that clones from this host over ssh uses it by this name/i)).toBeInTheDocument();
    expect(screen.queryByText(/not through the name itself/i)).not.toBeInTheDocument();
  });

  it("falls back to a locked-but-generic helper when no host is given", () => {
    render(
      <AddSecretDialog open onOpenChange={() => {}} lockName initialName="some-locked-name" />,
    );
    expect(screen.getByText(/locked\. a run reaches it through a git_pat grant/i)).toBeInTheDocument();
    // No host to claim, so no fact block — this is the "locked, no host" case,
    // distinct from the untouched generic blank-name dialog (that one isn't
    // locked at all; this one is locked but has nothing to attribute).
    expect(screen.queryByText(LANE_META.pat.label)).toBeNull();
  });

  it("keeps the overwrite warning visible together with the host block — the moment of decision", async () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="ghes.corp.internal"
        lane="pat"
        initialName="git-pat-ghes-corp-internal"
        existingNames={["git-pat-ghes-corp-internal"]}
      />,
    );
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-new" } });

    // Both visible at once: the operator must see WHICH host before confirming.
    expect(screen.getByText("ghes.corp.internal")).toBeInTheDocument();
    expect(screen.getByText(/already exists/i)).toBeInTheDocument();

    const save = screen.getByRole("button", { name: /overwrites/i });
    fireEvent.click(save);
    const overwrite = await screen.findByRole("button", { name: /^overwrite secret$/i });
    // Host block still present at the actual confirm click, not just before it.
    expect(screen.getByText("ghes.corp.internal")).toBeInTheDocument();
    fireEvent.click(overwrite);
    await waitFor(() =>
      expect(setSecretMock).toHaveBeenCalledWith("git-pat-ghes-corp-internal", "sk-new", { scope: undefined, createOnly: false }),
    );
  });

  it("drops the separate write-only Value hint in locked mode (the description already said it)", () => {
    render(
      <AddSecretDialog
        open
        onOpenChange={() => {}}
        lockName
        host="dev.azure.com"
        lane="pat"
        initialName="git-pat-dev-azure-com"
      />,
    );
    expect(screen.getByText(/write-only.*never read back/i)).toBeInTheDocument();
    expect(screen.queryByText(/cleared on save/i)).toBeNull();
  });
});
