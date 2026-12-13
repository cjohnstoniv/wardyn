/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one door (#544, packet MP-E §5.9): each shape it draws, one door at a
// time, and B9 (#540) — the strip's line for a relaunch refused after its
// screen was gone.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";

// The pane is a terminal screen with its own suites; faked to the props the
// door hands it and its two ways out.
vi.mock("../screens/settings/harness-login-pane", () => ({
  HarnessLoginPane: (p: {
    provider: string;
    modelProvider?: string;
    onDone: () => void;
    onCancel: () => void;
    onFlow?: (flow: "server" | "sandbox") => void;
  }) => (
    <div
      data-testid="fake-pane"
      data-provider={p.provider}
      data-model-provider={p.modelProvider ?? ""}
    >
      <button type="button" onClick={p.onDone}>
        fake done
      </button>
      <button type="button" onClick={p.onCancel}>
        fake cancel
      </button>
      <button type="button" onClick={() => p.onFlow?.("sandbox")}>
        fake sandbox answer
      </button>
    </div>
  ),
}));
const putCredential = vi.fn();
const deleteCredential = vi.fn();
vi.mock("../../lib/api/model-provider-credentials", () => ({
  modelProviderCredentials: {
    putCredential: (...a: unknown[]) => putCredential(...a),
    deleteCredential: (...a: unknown[]) => deleteCredential(...a),
  },
}));

import { DoorDialog } from "./door-dialog";
import { useModelAccessDoor, type OpenDoorOptions } from "./model-access-context";
import { MODEL_ACCESS_BANNER } from "./model-access-copy";
import { CLAUDE_DOOR, CONNECTIONS, KEY_DOOR, REMOVE_CONFIRM } from "./copy/door";
import { OIDC_SIGN_IN } from "./copy/oidc-signin";
import { HttpError } from "../../lib/api/core";
import { MODEL_PROVIDERS, baseStatus, providerStatus } from "../../lib/test-fixtures";
import type { DoorTarget } from "../../lib/model-access";
import type { SetupStatus } from "../../lib/types";
import { WithDoor } from "../../../test/door-harness";

const { bedrock, claude, gateway, anthropicKey } = MODEL_PROVIDERS;

/** An entrance: a button that opens the door with `options`. */
function Entrance({ label, options }: { label: string; options?: OpenDoorOptions }) {
  const door = useModelAccessDoor();
  return (
    <button type="button" onClick={() => door.openDoor(options)}>
      {label}
    </button>
  );
}

function renderDoor(status: SetupStatus, options?: OpenDoorOptions, onRefresh = vi.fn()) {
  render(
    <WithDoor status={status} onRefresh={onRefresh}>
      <Entrance label="entrance" options={options} />
    </WithDoor>,
  );
  return onRefresh;
}

let success: ReturnType<typeof vi.spyOn>;
beforeEach(() => {
  success = vi.spyOn(toast, "success").mockImplementation(() => "id");
  putCredential.mockReset().mockResolvedValue(undefined);
  deleteCredential.mockReset().mockResolvedValue(undefined);
});
afterEach(() => {
  vi.restoreAllMocks();
  window.history.pushState({}, "", "/");
});

describe("the AWS door for a provider (case a)", () => {
  it("draws packet E's frame and hands the pane the provider it is for", async () => {
    renderDoor(providerStatus([{ provider: bedrock, defaultFor: ["claude-code"] }]), { for: { provider: bedrock.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE });
    expect(dialog).toHaveTextContent("For Bedrock (prod)");
    // The sandbox note belongs to the sandbox view, which draws it once a run answers (harness-login-pane-server.test.tsx).
    expect(dialog).not.toHaveTextContent(MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE);
    const pane = await screen.findByTestId("fake-pane");
    expect(pane).toHaveAttribute("data-provider", "aws");
    expect(pane).toHaveAttribute("data-model-provider", "bedrock-prod");
  });

  it("is narrow for the server's sign-in, and widens for the terminal once a run answers", async () => {
    renderDoor(providerStatus([{ provider: bedrock }]), { for: { provider: bedrock.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE });
    expect(dialog.style.width).toContain("30rem");
    await userEvent.click(await screen.findByRole("button", { name: "fake sandbox answer" }));
    expect(dialog.style.width).toContain("72rem");
  });

  it("signed in: the door closes, the shell re-reads, and the toast says so", async () => {
    const onRefresh = renderDoor(providerStatus([{ provider: bedrock }]), { for: { provider: bedrock.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: "fake done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(success).toHaveBeenCalledWith(MODEL_ACCESS_BANNER.SIGNED_IN_TOAST);
    expect(onRefresh).toHaveBeenCalled();
  });

  it("cancelled: the door closes and nothing is claimed", async () => {
    renderDoor(providerStatus([{ provider: bedrock }]), { for: { provider: bedrock.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: "fake cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(success).not.toHaveBeenCalled();
  });
});

describe("the Claude door for a provider (case b)", () => {
  it("draws its title, sub-line, description and note, and its own toast", async () => {
    renderDoor(providerStatus([{ provider: claude }]), { for: { provider: claude.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: CLAUDE_DOOR.TITLE });
    expect(dialog).toHaveTextContent("For Claude subscription");
    expect(dialog).toHaveTextContent(CLAUDE_DOOR.DESCRIPTION);
    expect(dialog).toHaveTextContent(MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE);
    expect(await screen.findByTestId("fake-pane")).toHaveAttribute("data-model-provider", "claude-sub");
    await userEvent.click(screen.getByRole("button", { name: "fake done" }));
    expect(success).toHaveBeenCalledWith(CLAUDE_DOOR.SIGNED_IN_TOAST);
  });
});

describe("the key and token door (case c)", () => {
  it("adding a token: the field, where it goes (D7), how it is kept, and Save", async () => {
    renderDoor(providerStatus([{ provider: gateway }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: "Add your token for Corp gateway" });
    expect(dialog).toHaveTextContent("Sent to gateway.corp.example");
    expect(dialog).toHaveTextContent(KEY_DOOR.NOTE);
    expect(screen.queryByRole("button", { name: KEY_DOOR.REMOVE })).toBeNull();
    const save = screen.getByRole("button", { name: KEY_DOOR.SAVE });
    expect(save).toBeDisabled();
    await userEvent.type(screen.getByLabelText("Token"), "gw-secret-123");
    await userEvent.click(save);
    expect(putCredential).toHaveBeenCalledWith("corp-gateway", "gw-secret-123");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(success).toHaveBeenCalledWith("Token saved");
  });

  it("a key provider reads 'key' throughout", async () => {
    renderDoor(providerStatus([{ provider: anthropicKey }]), { for: { provider: anthropicKey.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: "Add your key for Anthropic API key" });
    expect(dialog).toHaveTextContent("Sent to api.anthropic.com");
    await userEvent.type(screen.getByLabelText("Key"), "sk-ant-api03-x");
    await userEvent.click(screen.getByRole("button", { name: KEY_DOOR.SAVE }));
    await waitFor(() => expect(success).toHaveBeenCalledWith("Key saved"));
  });

  it("refused: the server's sentence verbatim, the door stays open", async () => {
    putCredential.mockRejectedValue(new HttpError(400, "the token is too short"));
    renderDoor(providerStatus([{ provider: gateway }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.type(await screen.findByLabelText("Token"), "abc12");
    await userEvent.click(screen.getByRole("button", { name: KEY_DOOR.SAVE }));
    expect(await screen.findByRole("alert")).toHaveTextContent("the token is too short");
    expect(screen.getByRole("dialog")).not.toHaveTextContent(KEY_DOOR.NOTE);
    expect(success).not.toHaveBeenCalled();
  });

  it("a stale Add-your-token door whose provider now signs people in becomes Sign in, with no Save to retry", async () => {
    putCredential.mockRejectedValue(
      new HttpError(409, '"corp-gateway" signs people in, so a token cannot be pasted for it. Use Sign in', "model_provider_credential_signs_in"),
    );
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    renderDoor(providerStatus([{ provider: { ...gateway, uid: "uid-gw-1" } }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.type(await screen.findByLabelText("Token"), "abc12");
    await userEvent.click(screen.getByRole("button", { name: KEY_DOOR.SAVE }));
    const dialog = await screen.findByRole("dialog", { name: OIDC_SIGN_IN.DOOR_TITLE("Corp gateway") });
    expect(within(dialog).getByText(OIDC_SIGN_IN.PASTE_REFUSED)).toBeInTheDocument();
    // The swapped door starts the sign-in with the status row's uid, not the slug.
    await userEvent.click(within(dialog).getByRole("button", { name: OIDC_SIGN_IN.CONTINUE }));
    expect(String(open.mock.calls[0][0])).toContain("/model-providers/uid-gw-1/oidc/sign-in");
    expect(within(dialog).queryByRole("button", { name: KEY_DOOR.SAVE })).toBeNull();
    expect(within(dialog).queryByLabelText("Token")).toBeNull();
  });

  it("with a token stored, Remove lives in the door (opened from Replace), and asks to confirm first", async () => {
    const onRefresh = renderDoor(providerStatus([{ provider: gateway, state: "live" }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: "Replace your token for Corp gateway" });
    // A stored value is never shown, and the field's write-only chip and the
    // stored hint say so (packet F §1 b).
    expect(dialog).toHaveTextContent("Write-only");
    expect(dialog).toHaveTextContent("Your token is stored and can't be shown. Paste a new one to replace it.");
    await userEvent.click(await screen.findByRole("button", { name: KEY_DOOR.REMOVE }));
    // CONSOLE-RULES §6: Remove now confirms before it deletes.
    expect(deleteCredential).not.toHaveBeenCalled();
    expect(dialog).toHaveTextContent("Remove your token for Corp gateway?");
    expect(dialog).toHaveTextContent("It still works at gateway.corp.example until you revoke it there.");
    await userEvent.click(screen.getByRole("button", { name: REMOVE_CONFIRM.CONFIRM }));
    expect(deleteCredential).toHaveBeenCalledWith("corp-gateway");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(onRefresh).toHaveBeenCalled();
    expect(success).toHaveBeenCalledWith("Token removed");
  });

  it("Remove's confirm: Cancel returns to the form without deleting", async () => {
    renderDoor(providerStatus([{ provider: gateway, state: "live" }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: KEY_DOOR.REMOVE }));
    await screen.findByText("Remove your token for Corp gateway?");
    await userEvent.click(screen.getByRole("button", { name: REMOVE_CONFIRM.CANCEL }));
    expect(deleteCredential).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog")).toHaveTextContent(KEY_DOOR.NOTE);
  });

  // confirmingRemove lives in DoorDialog,
  // which stays mounted in the shell — closing the dialog must still clear
  // it, or the NEXT open of the same provider lands straight on the confirm.
  it("Escape during the remove confirm, then reopen: the door opens on Replace, not on the confirm", async () => {
    renderDoor(providerStatus([{ provider: gateway, state: "live" }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: KEY_DOOR.REMOVE }));
    await screen.findByRole("dialog", { name: "Remove your token for Corp gateway?" });
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    expect(await screen.findByRole("dialog", { name: "Replace your token for Corp gateway" })).toBeInTheDocument();
  });

  it("after a confirmed remove, reopening the door does not open on the confirm", async () => {
    renderDoor(providerStatus([{ provider: gateway, state: "live" }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: KEY_DOOR.REMOVE }));
    await userEvent.click(screen.getByRole("button", { name: REMOVE_CONFIRM.CONFIRM }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const d = await screen.findByRole("dialog");
    expect(d).not.toHaveAccessibleName("Remove your token for Corp gateway?");
    // Unambiguous over "no button named Remove" — this fixture's `stored`
    // stays true after a mocked remove (a static status prop, no real
    // refetch), so the form's own ghost Remove button (KEY_DOOR.REMOVE) and
    // the confirm's destructive one (REMOVE_CONFIRM.CONFIRM) share the exact
    // same accessible name ("Remove"). The dialog's OWN title is what tells
    // the two apart, and it must read back as the ordinary Replace form.
    expect(d).toHaveAccessibleName("Replace your token for Corp gateway");
  });

  it("the notice's store-mode line names the product (design F-4)", async () => {
    renderDoor(providerStatus([{ provider: anthropicKey }], { credential_storage: "key_vault" }), {
      for: { provider: anthropicKey.id },
    });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog).toHaveTextContent("Stored in your organisation's Key Vault. Wardyn keeps no copy and no key.");
    expect(dialog).toHaveTextContent(
      "Admins can see that you stored it, when, and when a run last used it — never the value.",
    );
  });

  it("the notice's key-service line names Key Vault on an Azure key service", async () => {
    renderDoor(providerStatus([{ provider: anthropicKey }], { credential_storage: "key_service_key_vault" }), {
      for: { provider: anthropicKey.id },
    });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    expect(await screen.findByRole("dialog")).toHaveTextContent(
      "Encrypted in Wardyn's database. The key that unlocks it is held in Key Vault and never leaves it.",
    );
  });

  it("the notice reads local by default (no credential_storage on an older daemon)", async () => {
    renderDoor(providerStatus([{ provider: anthropicKey }]), { for: { provider: anthropicKey.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    expect(await screen.findByRole("dialog")).toHaveTextContent(
      "Encrypted in Wardyn's database with a key this deployment holds.",
    );
  });

  it("a store failure on save is its own 503, and the notice gives way to it", async () => {
    putCredential.mockRejectedValue(new HttpError(503, KEY_DOOR.SAVE_UNAVAILABLE));
    renderDoor(providerStatus([{ provider: gateway }]), { for: { provider: gateway.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.type(await screen.findByLabelText("Token"), "gw-secret-123");
    await userEvent.click(screen.getByRole("button", { name: KEY_DOOR.SAVE }));
    expect(await screen.findByRole("alert")).toHaveTextContent(KEY_DOOR.SAVE_UNAVAILABLE);
    expect(screen.getByRole("dialog")).not.toHaveTextContent(KEY_DOOR.NOTE);
    expect(success).not.toHaveBeenCalled();
  });
});

// #548: a sign-in is always a provider's. A login request with no provider
// of its kind — or in the Admin view, where no provider door mounts — opens
// nothing rather than a door no sign-in could complete.
describe("the sign-in door on a phone", () => {
  it("keeps its Cancel and Continue in a footer that stays at the bottom of the dialog's scroll", async () => {
    const sso = { ...gateway, uid: "uid-gw-1", sign_in: "oidc" as const };
    renderDoor(providerStatus([{ provider: sso }]), { for: { provider: sso.id } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    const dialog = await screen.findByRole("dialog", { name: OIDC_SIGN_IN.DOOR_TITLE("Corp gateway") });
    const footer = within(dialog).getByTestId("oidc-door-footer");
    expect(footer).toHaveClass("sticky", "bottom-0", "bg-background");
    expect(within(footer).getByRole("button", { name: OIDC_SIGN_IN.CONTINUE })).toBeInTheDocument();
    expect(within(footer).getByRole("button", { name: OIDC_SIGN_IN.CANCEL })).toBeInTheDocument();
    expect(dialog).toHaveClass("overflow-y-auto");
  });
});

describe("no provider of the kind, no door", () => {
  it("a login request with no provider of its kind opens nothing", async () => {
    renderDoor(baseStatus(), { for: { login: "aws" } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await act(async () => {});
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByTestId("fake-pane")).toBeNull();
  });

  it("in the Admin view a login request opens nothing, even with a provider of its kind", async () => {
    window.history.pushState({}, "", "/admin/providers");
    renderDoor(providerStatus([{ provider: bedrock, defaultFor: ["claude-code"] }]), { for: { login: "aws" } });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await act(async () => {});
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});

describe("one door at a time", () => {
  it("a second entrance while it is open focuses the open door instead of opening another", async () => {
    let second: (() => void) | undefined;
    function Second() {
      const door = useModelAccessDoor();
      second = () => door.openDoor({ for: { provider: gateway.id } });
      return null;
    }
    render(
      <WithDoor status={providerStatus([{ provider: bedrock }, { provider: gateway }])}>
        <Entrance label="entrance" options={{ for: { provider: bedrock.id } }} />
        <Second />
      </WithDoor>,
    );
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await screen.findByTestId("fake-pane");
    act(() => second?.());
    expect(screen.getAllByRole("dialog")).toHaveLength(1);
    // Still the AWS door: the sign-in it started is not swapped for a key form.
    expect(screen.getByRole("dialog", { name: MODEL_ACCESS_BANNER.DIALOG_TITLE })).toBeInTheDocument();
    expect(document.activeElement).toBe(document.getElementById("model-access-door"));
  });
});

describe("B9 — a relaunch refused after its screen was gone", () => {
  it("shows the server's sentence with Dismiss, and Dismiss clears it", async () => {
    const sentence =
      "This run's model provider is Corp gateway, and no token is available for it — connect it from Getting started in the console, or from the banner the console shows on every page. Wardyn does not substitute a different model provider.";
    renderDoor(providerStatus([{ provider: bedrock }]), {
      for: { provider: bedrock.id },
      onSignedIn: () => Promise.resolve(sentence),
    });
    await userEvent.click(screen.getByRole("button", { name: "entrance" }));
    await userEvent.click(await screen.findByRole("button", { name: "fake done" }));
    expect(await screen.findByText(sentence)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: MODEL_ACCESS_BANNER.REFUSAL_DISMISS }));
    expect(screen.queryByText(sentence)).toBeNull();
  });
});

it("launch recovery explains a read failure and re-checks without a credential input", async () => {
  const s = providerStatus([{ provider: gateway, state: "not_configured" }]);
  s.provider_access![0].cause = "store_unreadable";
  render(
    <WithDoor status={s}>
      <Entrance label="Open" options={{ for: { provider: gateway.id } }} />
    </WithDoor>,
  );
  await userEvent.click(screen.getByRole("button", { name: "Open" }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText(CONNECTIONS.STORE_UNREADABLE)).toBeInTheDocument();
  expect(within(dialog).getByRole("button", { name: CONNECTIONS.RECHECK })).toBeInTheDocument();
  expect(within(dialog).queryByRole("textbox")).toBeNull();
});

it("a successful re-check closes recovery without offering to replace the recovered credential", async () => {
  const s = providerStatus([{ provider: gateway, state: "not_configured" }]);
  s.provider_access![0].cause = "store_unreadable";
  const view = render(<WithDoor status={s}><Entrance label="Open" options={{ for: { provider: gateway.id } }} /></WithDoor>);
  await userEvent.click(screen.getByRole("button", { name: "Open" }));
  expect(await screen.findByRole("dialog")).toBeInTheDocument();
  const recovered = providerStatus([{ provider: gateway, state: "live" }]);
  view.rerender(<WithDoor status={recovered}><Entrance label="Open" options={{ for: { provider: gateway.id } }} /></WithDoor>);
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(putCredential).not.toHaveBeenCalled();
});

it("closing unreadable recovery does not close a later replacement dialog", async () => {
  const s = providerStatus([{ provider: gateway, state: "not_configured" }, { provider: anthropicKey, state: "live" }]);
  s.provider_access![0].cause = "store_unreadable";
  render(<WithDoor status={s}>
    <Entrance label="Check gateway" options={{ for: { provider: gateway.id } }} />
    <Entrance label="Replace key" options={{ for: { provider: anthropicKey.id } }} />
  </WithDoor>);
  await userEvent.click(screen.getByRole("button", { name: "Check gateway" }));
  expect(await screen.findByRole("dialog")).toBeInTheDocument();
  await userEvent.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await userEvent.click(screen.getByRole("button", { name: "Replace key" }));
  expect(await screen.findByRole("dialog")).toBeInTheDocument();
});

describe("a status refresh while the door is open", () => {
  const unreadableStatus = () => {
    const s = providerStatus([{ provider: claude, state: "not_configured" }]);
    s.provider_access![0].cause = "store_unreadable";
    return s;
  };
  const tree = (status: SetupStatus) => (
    <WithDoor status={status}>
      <Entrance label="Open" options={{ for: { provider: claude.id } }} />
    </WithDoor>
  );

  it("a sign-in door opened on an unreadable row still shows 'Could not check'", async () => {
    render(tree(unreadableStatus()));
    await userEvent.click(screen.getByRole("button", { name: "Open" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(CONNECTIONS.COULD_NOT_CHECK)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: CONNECTIONS.RECHECK })).toBeInTheDocument();
    expect(screen.queryByTestId("fake-pane")).toBeNull();
  });

  it("an unreadable row opened first still hands over to the sign-in pane when the store recovers to not connected", async () => {
    const view = render(tree(unreadableStatus()));
    await userEvent.click(screen.getByRole("button", { name: "Open" }));
    await screen.findByText(CONNECTIONS.COULD_NOT_CHECK);
    view.rerender(tree(providerStatus([{ provider: claude, state: "not_configured" }])));
    expect(await screen.findByTestId("fake-pane")).toBeInTheDocument();
    expect(screen.queryByText(CONNECTIONS.COULD_NOT_CHECK)).toBeNull();
  });

  it("a store_unreadable refresh leaves a mounted sign-in pane in place", async () => {
    const view = render(tree(providerStatus([{ provider: claude, state: "not_configured" }])));
    await userEvent.click(screen.getByRole("button", { name: "Open" }));
    const pane = await screen.findByTestId("fake-pane");
    view.rerender(tree(unreadableStatus()));
    expect(screen.getByTestId("fake-pane")).toBe(pane);
    expect(screen.queryByText(CONNECTIONS.COULD_NOT_CHECK)).toBeNull();
    expect(screen.queryByText(CONNECTIONS.STORE_UNREADABLE)).toBeNull();
    // The store recovering afterwards does not remount a second pane.
    view.rerender(tree(providerStatus([{ provider: claude, state: "not_configured" }])));
    expect(screen.getByTestId("fake-pane")).toBe(pane);
  });

  it("a store_unreadable refresh leaves a mounted key door in place", async () => {
    const tree2 = (status: SetupStatus) => (
      <WithDoor status={status}>
        <Entrance label="Open" options={{ for: { provider: gateway.id } }} />
      </WithDoor>
    );
    const view = render(tree2(providerStatus([{ provider: gateway, state: "not_configured" }])));
    await userEvent.click(screen.getByRole("button", { name: "Open" }));
    const box = await screen.findByLabelText("Token");
    const s = providerStatus([{ provider: gateway, state: "not_configured" }]);
    s.provider_access![0].cause = "store_unreadable";
    view.rerender(tree2(s));
    expect(screen.getByLabelText("Token")).toBe(box);
    expect(screen.queryByText(CONNECTIONS.COULD_NOT_CHECK)).toBeNull();
  });
});

describe("a latched door and an unreadable store", () => {
  const unreadable = () => {
    const s = providerStatus([{ provider: claude, state: "not_configured" }]);
    s.provider_access![0].cause = "store_unreadable";
    return s;
  };
  const signin: DoorTarget = { kind: "signin", login: "anthropic", provider: claude };
  const key: DoorTarget = { kind: "key", provider: claude, token: false, stored: false };
  const dialog = (target: DoorTarget | null, status: SetupStatus) => (
    <DoorDialog target={target} access={status.provider_access} focusSeq={0} onCancel={() => {}} onDone={() => {}} onRemoved={() => {}} onCloseAutoFocus={() => {}} />
  );

  it("a switch from the sign-in door to the key door for the same provider drops the latch", () => {
    const view = render(dialog(signin, providerStatus([{ provider: claude, state: "not_configured" }])));
    expect(screen.getByTestId("fake-pane")).toBeInTheDocument();
    view.rerender(dialog(signin, unreadable()));
    expect(screen.getByTestId("fake-pane")).toBeInTheDocument();
    expect(screen.queryByText(CONNECTIONS.COULD_NOT_CHECK)).toBeNull();
    view.rerender(dialog(key, unreadable()));
    expect(screen.getByText(CONNECTIONS.COULD_NOT_CHECK)).toBeInTheDocument();
    expect(screen.queryByTestId("fake-pane")).toBeNull();
  });

  it("closing a latched door does not draw 'Could not check' while it fades out", () => {
    // jsdom has no animations: report one that differs between open and closed so the content stays mounted.
    const real = window.getComputedStyle.bind(window);
    vi.spyOn(window, "getComputedStyle").mockImplementation((el: Element, pseudo?: string | null) => {
      const style = real(el, pseudo);
      return new Proxy(style, { get: (t, k) => (k === "animationName" ? (el.getAttribute("data-state") === "closed" ? "out" : "in") : Reflect.get(t, k)) });
    });
    const view = render(dialog(signin, providerStatus([{ provider: claude, state: "not_configured" }])));
    view.rerender(dialog(signin, unreadable()));
    view.rerender(dialog(null, unreadable()));
    expect(screen.getByRole("dialog", { hidden: true })).toHaveAttribute("data-state", "closed");
    expect(screen.queryByText(CONNECTIONS.COULD_NOT_CHECK)).toBeNull();
  });
});

describe("a save that answers after its door was closed", () => {
  it("leaves the door opened since alone: it stays open with its draft, and its opener's onSignedIn does not run", async () => {
    let answer: (() => void) | undefined;
    putCredential.mockReturnValueOnce(new Promise<void>((done) => (answer = done)));
    const onSignedIn = vi.fn();
    render(
      <WithDoor status={providerStatus([{ provider: gateway }])}>
        <Entrance label="first" options={{ for: { provider: gateway.id } }} />
        <Entrance label="second" options={{ for: { provider: gateway.id }, onSignedIn }} />
      </WithDoor>,
    );
    await userEvent.click(screen.getByRole("button", { name: "first" }));
    await userEvent.type(await screen.findByLabelText("Token"), "token-a");
    await userEvent.click(screen.getByRole("button", { name: KEY_DOOR.SAVE }));
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await userEvent.click(screen.getByRole("button", { name: "second" }));
    await userEvent.type(await screen.findByLabelText("Token"), "token-b");

    await act(async () => answer?.());

    expect(screen.getByRole("dialog", { name: "Add your token for Corp gateway" })).toBeInTheDocument();
    expect(screen.getByLabelText("Token")).toHaveValue("token-b");
    expect(onSignedIn).not.toHaveBeenCalled();
    expect(success).not.toHaveBeenCalled();
  });
});
