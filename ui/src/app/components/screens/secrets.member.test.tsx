/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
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

// #381: SecretsScreen reads the real WARDYN_GIT_PAT_BROKER switch off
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
import { OperatorProvider } from "../wardyn/operator-context";
import { SECRETS_BROKER_UNCHECKED } from "../wardyn/copy/lookup-failures";
import { WRITE_ONLY } from "../wardyn/copy/door";
import { STATES } from "../wardyn/states";
import { HttpError, setExpectedPrincipal } from "../../lib/api/core";
import { SECRETS_PAGE } from "../wardyn/copy/components";

// #381: the page-header sentence reads the real switch, both positions.
describe("SecretsScreen — the PAT broker sentence in the page header", () => {
  beforeEach(() => {
    listSecretsMock.mockReset().mockResolvedValue([]);
    getWorkspaceProvidersMock.mockReset();
  });

  it("says the brokered sentence when the switch resolves on (the 0.7.10 default)", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: true }, etag: null });
    render(<SecretsScreen />);
    await waitFor(() =>
      expect(
        screen.getByText(/A stored git access token is attached to the request by the proxy/),
      ).toBeInTheDocument(),
    );
    expect(screen.queryByText(/Exception:/)).not.toBeInTheDocument();
    expect(screen.queryByText(/is handed to git inside the sandbox/)).not.toBeInTheDocument();
  });

  it("a failed lookup says nothing about Git tokens, offers Try again, and claims only once it succeeds", async () => {
    getWorkspaceProvidersMock.mockRejectedValueOnce(new Error("HTTP 500"));
    render(<SecretsScreen />);
    expect(await screen.findByText(/Couldn't check how stored Git tokens are handled/)).toBeInTheDocument();
    expect(screen.queryByText(/A stored git access token is attached/)).not.toBeInTheDocument();
    expect(screen.queryByText(/is handed to git inside the sandbox/)).not.toBeInTheDocument();
    // Unknown: only the line that is true either way. "Stays in Wardyn, unless…" is false for a Git token with the broker off.
    expect(screen.getByText(new RegExp(SECRETS_BROKER_UNCHECKED.VALUE_DELIVERABLE))).toBeInTheDocument();
    expect(screen.queryByText(/stays in Wardyn/)).not.toBeInTheDocument();
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: false }, etag: null });
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText(/Exception: A git access token is handed to git inside the sandbox/)).toBeInTheDocument();
    expect(screen.queryByText(/Couldn't check how stored Git tokens/)).not.toBeInTheDocument();
  });

  it("makes no Git token claim while the switch is still loading", async () => {
    getWorkspaceProvidersMock.mockReturnValue(new Promise(() => {}));
    render(<SecretsScreen />);
    await screen.findByRole("heading", { name: "Secrets" });
    expect(screen.queryByText(/A stored git access token is attached/)).not.toBeInTheDocument();
    expect(screen.queryByText(/handed to git inside the sandbox/)).not.toBeInTheDocument();
  });

  const openAdd = async () => userEvent.click(await screen.findByRole("button", { name: /add secret/i }));
  const noExclusiveClaim = () => {
    const d = within(screen.getByRole("dialog"));
    expect(d.getByText(/stored write-only: it is never returned by the API or shown again\./)).toBeInTheDocument();
    expect(d.queryByText(/stays in Wardyn/)).toBeNull();
    expect(d.queryByText(/token broker off/i)).toBeNull();
  };

  it("after a failed lookup, Add and Rotate make no exclusive residency claim and still store", async () => {
    listSecretsMock.mockResolvedValue(["anthropic-api-key"]);
    getWorkspaceProvidersMock.mockRejectedValue(new Error("HTTP 500"));
    render(<SecretsScreen />);
    await screen.findByText(/Couldn't check how stored Git tokens/);
    await openAdd();
    noExclusiveClaim();
    await userEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /cancel/i }));
    await userEvent.click(await screen.findByRole("button", { name: /secret actions/i }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /rotate/i }));
    noExclusiveClaim();
  });

  it("in the member view the setting is never read, so Add makes no exclusive claim", async () => {
    listSecretsMineMock.mockResolvedValue({ names: ["my-key"], mine: ["my-key"] });
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    expect(getWorkspaceProvidersMock).not.toHaveBeenCalled();
    // The member never reads the switch, so the header makes only the line that is true either way.
    expect(screen.getByText(new RegExp(SECRETS_BROKER_UNCHECKED.VALUE_DELIVERABLE))).toBeInTheDocument();
    expect(screen.queryByText(/stays in Wardyn|stored git access token|Exception:/)).toBeNull();
    await openAdd();
    noExclusiveClaim();
  });

  it("known off: Add and Rotate show the Git token exception; known on: the existing copy", async () => {
    listSecretsMock.mockResolvedValue(["anthropic-api-key"]);
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: false }, etag: null });
    const { unmount } = render(<SecretsScreen />);
    await screen.findByText(/Exception: A git access token is handed to git/);
    await openAdd();
    expect(screen.getByText(/With the token broker off, a stored Git token is handed to git inside the sandbox\./)).toBeInTheDocument();
    unmount();
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: true }, etag: null });
    render(<SecretsScreen />);
    await screen.findByText(/A stored git access token is attached to the request by the proxy/);
    await openAdd();
    const d = within(screen.getByRole("dialog"));
    expect(d.getByText(/stays in Wardyn, unless a run delivers it as a variable or a file inside its sandbox/)).toBeInTheDocument();
    expect(d.queryByText(/token broker off/i)).toBeNull();
  });

  it("says the pre-0.7 exception sentence when the switch resolves off", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: false }, etag: null });
    render(<SecretsScreen />);
    await waitFor(() =>
      expect(screen.getByText(/Exception: A git access token is handed to git inside the sandbox/)).toBeInTheDocument(),
    );
  });
});

// A member writes and deletes their OWN secrets (the API stores under the
// caller and cannot reach another person's row), so the console offers exactly
// that: their rows, with Add, Rotate and Delete, and the admin's paired names
// beside them without actions. The shared dialog still refuses a non-operator
// anywhere that does not say it writes the caller's own row.
describe("SecretsScreen / AddSecretDialog — a member's own secrets", () => {
  beforeEach(() => {
    listSecretsMock.mockReset().mockResolvedValue(["anthropic-api-key"]);
    listSecretsMineMock.mockReset().mockResolvedValue({ names: ["team-key", "my-key"], mine: ["my-key"] });
    setSecretMock.mockReset().mockResolvedValue(undefined);
    deleteSecretMock.mockReset().mockResolvedValue(undefined);
  });

  it("operator (today's default, no provider needed): Add secret is enabled with no reason shown", async () => {
    render(<SecretsScreen />);
    await screen.findByText("anthropic-api-key");
    const addBtn = screen.getByRole("button", { name: /add secret/i });
    expect(addBtn).not.toBeDisabled();
    expect(screen.queryByText(/requires the admin role/i)).not.toBeInTheDocument();
    expect(listSecretsMineMock).not.toHaveBeenCalled();
  });

  it("member: reads their own rows, Add secret is enabled and no admin-only reason shows", async () => {
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    expect(listSecretsMineMock).toHaveBeenCalled();
    expect(listSecretsMock).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: /add secret/i })).toBeEnabled();
    expect(screen.queryByText(/requires the admin role/i)).not.toBeInTheDocument();
  });

  // The cyan tint over the row's hover wash (muted at 50%) measures 4.49:1, under the 4.5:1 text target; over --card it is 5.36:1.
  it("member: the Write-only chip sits on the card colour while its row is hovered, so its text keeps contrast", async () => {
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    const chip = screen.getByTitle(WRITE_ONLY.TOOLTIP);
    expect(chip.className).toContain("[tr:hover_&]:bg-card");
  });

  it("names the search box, not only by its placeholder", async () => {
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    expect(screen.getByRole("textbox", { name: "Search secrets" })).toBeInTheDocument();
  });

  it("member: Rotate and Delete act on their own row only; the admin's name has no actions", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    // Two names are listed; only the member's own has a menu.
    expect(screen.getByText("team-key")).toBeInTheDocument();
    expect(screen.getByText("Provided by your admin")).toBeInTheDocument();
    const menus = screen.getAllByRole("button", { name: /secret actions/i });
    expect(menus).toHaveLength(1);

    await user.click(menus[0]);
    const rotate = await screen.findByRole("menuitem", { name: /rotate/i });
    const del = screen.getByRole("menuitem", { name: /delete/i });
    expect(rotate).not.toHaveAttribute("data-disabled");
    expect(del).not.toHaveAttribute("data-disabled");

    await user.click(del);
    await user.click(await screen.findByRole("button", { name: /delete secret/i }));
    await waitFor(() => expect(deleteSecretMock).toHaveBeenCalledWith("my-key", "", "personal"));
  });

  it("member: Add secret stores the value under the name they typed", async () => {
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText("my-key");
    fireEvent.click(screen.getByRole("button", { name: /add secret/i }));
    fireEvent.change(await screen.findByLabelText(/^name/i), { target: { value: "acme-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-new-value" } });
    fireEvent.click(screen.getByRole("button", { name: /save secret/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("acme-key", "sk-new-value", { scope: "personal", createOnly: true }));
  });

  it("member: the empty page says what a member can do, not that an admin must", async () => {
    listSecretsMineMock.mockResolvedValue({ names: [], mine: [] });
    render(
      <OperatorProvider operator={false}>
        <SecretsScreen />
      </OperatorProvider>,
    );
    await screen.findByText(/no secrets yet/i);
    expect(screen.getByText(/stored under your name/i)).toBeInTheDocument();
    expect(screen.queryByText(/requires the admin role/i)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /add your first secret/i })).toBeEnabled();
  });

  it("another embedding of the dialog (no ownRows) still refuses a non-operator", () => {
    render(
      <OperatorProvider operator={false}>
        <AddSecretDialog open onOpenChange={() => {}} />
      </OperatorProvider>,
    );
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "openai-api-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-new" } });
    expect(screen.getByText(/requires the admin role/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /save secret/i })).toBeDisabled();
  });

  it("operator: AddSecretDialog saves normally (unchanged from today)", async () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "openai-api-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "sk-new" } });
    fireEvent.click(screen.getByRole("button", { name: /save secret/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("openai-api-key", "sk-new", { scope: undefined, createOnly: true }));
  });
});

// go-live findings pinned here (the secrets.tsx side of the same findings
// policies.test.tsx pins for policies.tsx):
//  - ui-secretsPolicies-2: AddSecretDialog's save-error must be announced
//    (role=alert) and wired into the Save button's aria-describedby.
//  - ui-secretsPolicies-3: required Name/Value fields must be marked required.
//  - ui-secretsPolicies-4: the empty-state CTA is general-purpose secret
//    storage copy, not LLM-specific.
describe("SecretsScreen — empty-state CTA copy (ui-secretsPolicies-4)", () => {
  it("reads 'Add your first secret', not LLM-specific copy, matching the header button", async () => {
    listSecretsMock.mockReset().mockResolvedValue([]);
    render(<SecretsScreen />);
    await screen.findByText(/no secrets yet/i);

    expect(screen.getByRole("button", { name: /add your first secret/i })).toBeInTheDocument();
    expect(screen.queryByText(/llm key/i)).not.toBeInTheDocument();
  });
});

describe("AddSecretDialog — required fields + error announcement (ui-secretsPolicies-2/3)", () => {
  beforeEach(() => {
    setSecretMock.mockReset();
  });

  it("marks Name and Value as required", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    expect(screen.getByLabelText(/^name/i)).toBeRequired();
    expect(screen.getByLabelText(/^value/i)).toBeRequired();
  });

  it("announces a rejected save via role=alert and wires it to the Save button", async () => {
    setSecretMock.mockRejectedValue(new Error("HTTP 400: invalid secret name"));
    render(<AddSecretDialog open onOpenChange={() => {}} />);

    fireEvent.change(screen.getByLabelText(/^name/i), { target: { value: "anthropic-api-key" } });
    fireEvent.change(screen.getByLabelText(/^value/i), { target: { value: "sk-ant-x" } });
    fireEvent.click(screen.getByRole("button", { name: /^save secret$/i }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/invalid secret name/i);
    expect(screen.getByRole("button", { name: /^save secret$/i })).toHaveAttribute(
      "aria-describedby",
      alert.id,
    );
  });
});

describe("AddSecretDialog — reveal state", () => {
  // The dialog component stays mounted across close/open — only Radix's content
  // unmounts — so `reveal` survives unless the open-effect resets it. Without
  // that reset, the next Add/Rotate opens showing the previous plaintext.
  // The mask itself is `-webkit-text-security`, which jsdom does not keep, so
  // the toggle's aria-pressed is what `reveal` is read through here; the
  // Playwright lane sees the rendered masking.
  it("re-masks the Value field when the dialog is closed and re-opened", () => {
    const { rerender } = render(<AddSecretDialog open onOpenChange={() => {}} />);
    const toggle = () => screen.getByRole("button", { name: /(show|hide) value/i });

    expect(toggle()).toHaveAttribute("aria-pressed", "false");
    expect(toggle()).toHaveAccessibleName("Show value");

    fireEvent.click(toggle());
    expect(toggle()).toHaveAttribute("aria-pressed", "true");
    expect(toggle()).toHaveAccessibleName("Hide value");

    rerender(<AddSecretDialog open={false} onOpenChange={() => {}} />); // Cancel
    rerender(<AddSecretDialog open onOpenChange={() => {}} />); // re-open

    expect(toggle()).toHaveAttribute("aria-pressed", "false");
    expect(toggle()).toHaveAccessibleName("Show value");
  });
});

// #2890, #2891: the dialog's save is the teal primary like every other dialog, and the count stays whole.
describe("SecretsScreen / AddSecretDialog — chrome (#2890, #2891)", () => {
  it("Save secret is the default (teal) variant, not info", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} existingNames={[]} />);
    const save = screen.getByRole("button", { name: /save secret/i });
    expect(save).toHaveClass("bg-primary");
    expect(save).not.toHaveClass("bg-info");
  });

  it("the list count stays on one line and the search box may shrink to make room", async () => {
    listSecretsMock.mockReset().mockResolvedValue(["anthropic-api-key"]);
    render(<SecretsScreen />);
    expect(await screen.findByText(/^1 of 1 secret$/)).toHaveClass("whitespace-nowrap");
    expect(screen.getByPlaceholderText(/search secrets by name/i)).toHaveClass("min-w-0");
  });
});

describe("Secrets copy — a stored value can enter the sandbox (docs/CREDENTIALS.md)", () => {
  it("the page header says the exception and no longer promises a short-lived credential", async () => {
    listSecretsMock.mockResolvedValue(["anthropic-api-key"]);
    listSecretsMineMock.mockResolvedValue([]);
    getWorkspaceProvidersMock.mockResolvedValue({ providers: { git_pat_broker_enabled: true }, etag: null });
    render(<SecretsScreen />);
    await screen.findByText("anthropic-api-key");
    expect(
      await screen.findByText(/A stored value stays in Wardyn, unless a run delivers it as a variable or a file inside its sandbox/i),
    ).toBeInTheDocument();
    expect(screen.queryByText(/short-lived, scoped credential/i)).not.toBeInTheDocument();
  });

  it("the Add secret dialog names the exception and no longer says injected proxy-side", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} patBroker />);
    expect(
      screen.getByText(/unless a run delivers it as a variable or a file inside its sandbox/i),
    ).toBeInTheDocument();
    expect(screen.queryByText(/injected proxy-side/i)).not.toBeInTheDocument();
    // Broker on (the default): the git token is not a sandbox exception, so the dialog does not claim it is.
    expect(screen.queryByText(/token broker off/i)).not.toBeInTheDocument();
  });

  it("an unknown broker setting claims nothing about where a value is held, and storing stays allowed", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} />);
    expect(screen.getByText(/stored write-only: it is never returned by the API or shown again\./)).toBeInTheDocument();
    expect(screen.queryByText(/stays in Wardyn/)).not.toBeInTheDocument();
    expect(screen.queryByText(/token broker off/i)).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "any-key" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "v" } });
    expect(screen.getByRole("button", { name: /save secret/i })).toBeEnabled();
  });

  it("an unknown setting gives a plain PAT chip, not brokered or in-sandbox", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} lockName host="dev.azure.com" lane="pat" initialName="git-pat-dev-azure-com" />);
    expect(screen.getByText("PAT")).toBeInTheDocument();
    expect(screen.queryByText(/brokered|in-sandbox/)).not.toBeInTheDocument();
  });

  it("the Add secret dialog also names the git token exception when the token broker is off", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} patBroker={false} />);
    expect(
      screen.getByText(/unless a run delivers it as a variable or a file inside its sandbox/i),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/With the token broker off, a stored Git token is handed to git inside the sandbox\./),
    ).toBeInTheDocument();
  });
});

// jsdom does no layout, so this pins the classes that keep the host row inside a phone-width dialog.
describe("AddSecretDialog — the host row at phone width", () => {
  it("breaks a long host and lets the lane chip wrap under it", () => {
    render(<AddSecretDialog open onOpenChange={() => {}} host="dev.azure.com/example-org" lane="pat" patBroker={false} />);
    const host = screen.getByText("dev.azure.com/example-org");
    expect(host).toHaveClass("[overflow-wrap:anywhere]");
    const line = host.parentElement!;
    expect(line).toHaveClass("min-w-0", "flex-wrap");
    expect(line).toHaveTextContent("PAT · in-sandbox");
  });
});

describe("SecretsScreen — a delete names the person whose row was confirmed", () => {
  const MISMATCH = "This page was opened as a different person than the one now signed in — reload and retry";
  beforeEach(() => {
    toastError.mockClear();
    toastSuccess.mockClear();
    listSecretsMock.mockReset().mockResolvedValue(["npm-token"]);
    deleteSecretMock.mockReset().mockRejectedValue(new HttpError(412, MISMATCH));
  });
  afterEach(() => setExpectedPrincipal(""));

  it("someone else signs in before the confirm: the delete still names the first person, and the refusal is said once", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(
      <OperatorProvider operator principal="alice@example.com">
        <SecretsScreen />
      </OperatorProvider>,
    );
    await user.click(await screen.findByRole("button", { name: "Secret actions: npm-token" }));
    await user.click(await screen.findByRole("menuitem", { name: /delete/i }));
    setExpectedPrincipal("bob@example.com");
    await user.click(await screen.findByRole("button", { name: /delete secret/i }));

    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastError.mock.calls[0][1]).toEqual({ description: MISMATCH });
    expect(deleteSecretMock).toHaveBeenCalledTimes(1);
    expect(deleteSecretMock).toHaveBeenCalledWith("npm-token", "alice@example.com", "shared");
    expect(toastSuccess).not.toHaveBeenCalled();
    // Nothing was removed: the confirm stays open and the list is not re-read as if it had been.
    expect(screen.getByRole("button", { name: /delete secret/i })).toBeInTheDocument();
    expect(listSecretsMock).toHaveBeenCalledTimes(1);
  });
});

describe("SecretsScreen — a row's Delete and Rotate keep the namespace the row was read from", () => {
  beforeEach(() => {
    listSecretsMineMock.mockReset().mockResolvedValue({ names: ["shared-key"], mine: ["shared-key"] });
    listSecretsMock.mockReset().mockResolvedValue(["shared-key"]);
    deleteSecretMock.mockReset().mockResolvedValue(undefined);
    setSecretMock.mockReset().mockResolvedValue(undefined);
  });
  afterEach(() => setExpectedPrincipal(""));

  it("the same person signs in again as an admin before the confirm: the delete still goes to their own namespace", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const tree = (operator: boolean) => (
      <OperatorProvider operator={operator} principal="sam@example.com">
        <SecretsScreen />
      </OperatorProvider>
    );
    const { rerender } = render(tree(false));
    await user.click(await screen.findByRole("button", { name: "Secret actions: shared-key" }));
    await user.click(await screen.findByRole("menuitem", { name: /delete/i }));
    // Same person, new authority: the shared namespace holds a secret of the same name.
    rerender(tree(true));
    await user.click(await screen.findByRole("button", { name: /delete secret/i }));
    await waitFor(() => expect(deleteSecretMock).toHaveBeenCalledTimes(1));
    expect(deleteSecretMock).toHaveBeenCalledWith("shared-key", "sam@example.com", "personal");
  });

  it("a Rotate chosen on an administrator's row writes to the shared namespace, even after a role change", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const tree = (operator: boolean) => (
      <OperatorProvider operator={operator} principal="sam@example.com">
        <SecretsScreen />
      </OperatorProvider>
    );
    const { rerender } = render(tree(true));
    await user.click(await screen.findByRole("button", { name: "Secret actions: shared-key" }));
    await user.click(await screen.findByRole("menuitem", { name: /rotate/i }));
    rerender(tree(false));
    fireEvent.change(await screen.findByLabelText(/^value$/i), { target: { value: "npm-new-value-123" } });
    fireEvent.click(screen.getByRole("button", { name: /overwrites/i }));
    fireEvent.click(screen.getByRole("button", { name: /overwrite secret/i }));
    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("shared-key", "npm-new-value-123", { scope: "shared", createOnly: false }));
  });
});

describe("SecretsScreen — Add waits until your secret names are known", () => {
  beforeEach(() => {
    listSecretsMock.mockReset();
    setSecretMock.mockReset().mockResolvedValue(undefined);
  });

  it("before this tab knows who is signed in, no list is read as theirs and Add secret stays off", async () => {
    listSecretsMock.mockResolvedValue(["admin-shared"]);
    listScopedMock.mockClear();
    render(
      <OperatorProvider operator operatorResolved={false} principal="…">
        <SecretsScreen />
      </OperatorProvider>,
    );
    await new Promise((r) => setTimeout(r, 20));
    expect(listScopedMock).not.toHaveBeenCalled();
    expect(screen.queryByText("admin-shared")).toBeNull();
    expect(screen.getByRole("button", { name: /add secret/i })).toBeDisabled();
  });

  it("Add secret is off while the list loads", () => {
    listSecretsMock.mockReturnValue(new Promise(() => {}));
    render(<SecretsScreen />);
    expect(screen.getByRole("button", { name: /add secret/i })).toBeDisabled();
  });

  it("a failed list keeps Add secret off and says why; after Retry an existing name still asks before overwriting", async () => {
    listSecretsMock.mockRejectedValueOnce(new HttpError(500, "The list could not be read.", "load_failed")).mockResolvedValue(["npm-token"]);
    render(<SecretsScreen />);
    await screen.findByText("The list could not be read.");
    const add = screen.getByRole("button", { name: /add secret/i });
    expect(add).toBeDisabled();
    expect(add).toHaveAccessibleDescription(SECRETS_PAGE.ADD_WAITS_FOR_LIST);
    fireEvent.click(add);
    expect(screen.queryByLabelText(/^value$/i)).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: STATES.RETRY }));
    await screen.findByText("npm-token");
    fireEvent.click(screen.getByRole("button", { name: /add secret/i }));
    fireEvent.change(await screen.findByLabelText(/^name/i), { target: { value: "npm-token" } });
    fireEvent.change(screen.getByLabelText(/^value$/i), { target: { value: "npm-new-value-123" } });
    fireEvent.click(screen.getByRole("button", { name: /overwrites/i }));
    expect(setSecretMock).not.toHaveBeenCalled();
  });
});
