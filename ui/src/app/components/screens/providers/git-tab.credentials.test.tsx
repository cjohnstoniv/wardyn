/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Git tab: one row per closed kind, always; the credential lanes render
// INSIDE the row (connection-cards.tsx's Lane/SecretLane, EXPORTED — never
// re-typed here).
import * as React from "react";
import { describe, it, expect, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { GitProvider } from "../../../lib/api/providers";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";
import { GitTab } from "./git-tab";
import { HttpError } from "../../../lib/api/core";

const setSecretMock = vi.fn();
const deleteSecretMock = vi.fn();
vi.mock("../../../lib/api/secrets", () => ({
  secrets: { setSecret: (...a: unknown[]) => setSecretMock(...a), deleteSecret: (...a: unknown[]) => deleteSecretMock(...a) },
}));

// An Azure DevOps Services row as the console writes it: the entra lane, per
// person, a token for each run. adoServer is a Server row: git-only, per person.
const adoServices: GitProvider = {
  id: "ado",
  kind: "azure_devops",
  base_urls: ["https://dev.azure.com/acme"],
  lanes: ["entra"],
  credential_source: "per_user",
  entra: { tenant_id: "0f2c1f1e-9d3a-4b8c-8f2d-1a2b3c4d5e6f", client_id: "7a6b5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d", token_mode: "minted_pat", capability_ceiling: ["project_read", "code_read"] },
};

function Harness({
  initial,
  onLatest,
  // What the screen passes: whether the LOADED snapshot was empty. Defaults to
  // the initial draft's own emptiness, which is what a fresh load looks like.
  loadedEmpty = initial.length === 0,
  onStatusRefresh = () => {},
  patBrokerEnabled,
}: {
  initial: GitProvider[];
  onLatest?: (git: GitProvider[]) => void;
  loadedEmpty?: boolean;
  onStatusRefresh?: () => void;
  patBrokerEnabled?: boolean;
}) {
  const [git, setGit] = React.useState(initial);
  onLatest?.(git);
  return (
    <GitTab
      git={git}
      onChange={setGit}
      present={[]}
      githubApp={false}
      operator
      loadedEmpty={loadedEmpty}
      patBrokerEnabled={patBrokerEnabled}
      onStatusRefresh={onStatusRefresh}
    />
  );
}

function CredHarness({
  initial,
  present,
  githubApp,
  onStatusRefresh = () => {},
}: {
  initial: GitProvider[];
  present: string[];
  githubApp: boolean;
  onStatusRefresh?: () => void;
}) {
  const [git, setGit] = React.useState(initial);
  return (
    <GitTab git={git} onChange={setGit} present={present} githubApp={githubApp} operator onStatusRefresh={onStatusRefresh} />
  );
}

describe("GitTab", () => {
  describe("the credential lane opens on whatever is already connected (MEDIUM 4)", () => {
    it("opens on SSH when an ssh-key-<host> secret is present", () => {
      render(
        <CredHarness
          initial={[{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }]}
          present={["ssh-key-github-com"]}
          githubApp={false}
        />,
      );
      expect(screen.getByRole("radio", { name: /SSH key/ })).toHaveAttribute("aria-checked", "true");
    });

    it("opens on App when a GitHub App is stored and SSH is not", () => {
      render(
        <CredHarness
          initial={[{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }]}
          present={[]}
          githubApp={true}
        />,
      );
      expect(screen.getByRole("radio", { name: /GitHub App/ })).toHaveAttribute("aria-checked", "true");
    });

    it("opens on PAT (the shipped default) when nothing is connected", () => {
      render(
        <CredHarness
          initial={[{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }]}
          present={[]}
          githubApp={false}
        />,
      );
      expect(screen.getByRole("radio", { name: /Personal access token/ })).toHaveAttribute("aria-checked", "true");
    });
  });

  it("the Remove confirm is outline, never the teal default (mock State 3)", async () => {
    render(
      <Harness initial={[{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }]} />,
    );
    const row = screen.getByTestId("provider-row-github");
    await userEvent.click(within(row).getByRole("button", { name: "Remove" }));
    const dialog = screen.getByRole("alertdialog");
    const confirm = within(dialog).getByRole("button", { name: "Remove" });
    expect(confirm.className.split(/\s+/)).not.toContain("bg-primary");
  });

  // primaryHost() defaults to "github.com" whenever base_urls[0] is absent or
  // unparseable, and EVERY credential lane in the row keys off it — so an
  // Azure DevOps row with no address must not write the admin's ADO PAT to
  // git-pat-github-com, the secret the GitHub clone helper reads, from inside
  // a radiogroup labelled "Azure DevOps credentials".
  describe("the credential lanes never default to github.com (BLOCKER)", () => {
    it("an Azure DevOps row has no credential lane at all, so nothing can be keyed to github.com", async () => {
      setSecretMock.mockReset();
      render(<CredHarness initial={[{ ...adoServices, base_urls: [] }]} present={[]} githubApp={false} />);
      const row = screen.getByTestId("provider-row-azure_devops");
      expect(within(row).queryAllByRole("radio", { name: /Personal access token|SSH key|GitHub App/ })).toHaveLength(0);
      expect(within(row).queryByText(/git-pat-/)).not.toBeInTheDocument();
      expect(setSecretMock).not.toHaveBeenCalled();
    });

    it("a github row still saves the PAT under github.com — the host is the row's, not a default", async () => {
      setSecretMock.mockReset();
      render(
        <CredHarness
          initial={[{ id: "gh", kind: "github", base_urls: ["https://github.com/acme"] }]}
          present={[]}
          githubApp={false}
        />,
      );
      const row = screen.getByTestId("provider-row-github");
      await userEvent.type(within(row).getByLabelText("Access token"), "ghp_x");
      await userEvent.click(within(row).getByRole("button", { name: "Save" }));
      expect(setSecretMock).toHaveBeenCalledWith("git-pat-github-com", "ghp_x", { scope: "shared", createOnly: true });
      // …and github (including GHES, kind `github` on a corporate host) keeps it.
      expect(within(row).getByLabelText("Access token")).toHaveAttribute("placeholder", "ghp_…");
    });
  });

  // Every SecretLane in a provider row must fire something after Save or
  // Disconnect — a no-op onChanged would leave the lane saying not connected
  // after Save, or still showing Connected after Disconnect, until reload.
  // The fix threads a setup-status-only refresh through GitTab -> Row ->
  // SecretLane (four sites); an unsaved base-URL edit on a SIBLING field must
  // survive a credential save, so the fix must never become `load()`.
  describe("a credential save fires the setup-status-only refresh", () => {
    it("saving a PAT fires onStatusRefresh", async () => {
      setSecretMock.mockReset().mockResolvedValue(undefined);
      const onStatusRefresh = vi.fn();
      render(
        <CredHarness
          initial={[{ id: "gh", kind: "github", base_urls: ["https://github.com/acme"] }]}
          present={[]}
          githubApp={false}
          onStatusRefresh={onStatusRefresh}
        />,
      );
      const row = screen.getByTestId("provider-row-github");
      await userEvent.type(within(row).getByLabelText("Access token"), "ghp_x");
      await userEvent.click(within(row).getByRole("button", { name: "Save" }));
      // #355: this harness's `present` never flips (it's the fixed prop the
      // test passed in, not a real reload), so the field goes back to its
      // unstored form after save — waiting on "Stored as" (fixed to only
      // render once actually stored) would never resolve here. The save
      // cycle's own completion signal is the cleared, no-longer-busy field.
      await waitFor(() => expect(within(row).getByLabelText("Access token")).toHaveValue(""));
      expect(onStatusRefresh).toHaveBeenCalledTimes(1);
    });

    it("the base-URL draft survives a credential save — the fix is never load()", async () => {
      setSecretMock.mockReset().mockResolvedValue(undefined);
      render(
        <Harness
          initial={[{ id: "gh", kind: "github", base_urls: ["https://github.com/acme"] }]}
          onStatusRefresh={() => {}}
        />,
      );
      const row = screen.getByTestId("provider-row-github");
      const urls = within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS);
      await userEvent.type(urls, "{Enter}https://git.corp.example/team");
      await userEvent.type(within(row).getByLabelText("Access token"), "ghp_x");
      await userEvent.click(within(row).getByRole("button", { name: "Save" }));
      // #355: same non-reloading harness as above — wait on the credential
      // field itself, not "Stored as" (which no longer renders unstored).
      await waitFor(() => expect(within(row).getByLabelText("Access token")).toHaveValue(""));
      expect(within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS)).toHaveValue(
        "https://github.com/acme\nhttps://git.corp.example/team",
      );
    });
  });

  // Disconnect deletes a write-only value that cannot be shown or recovered: it asks first, like every other delete.
  describe("Disconnect asks before it deletes the stored credential", () => {
    const stored = () => (
      <CredHarness
        initial={[{ id: "gh", kind: "github", base_urls: ["https://github.com/acme"] }]}
        present={["git-pat-github-com"]}
        githubApp={false}
      />
    );

    it("deletes nothing on the first click, and nothing after Cancel", async () => {
      deleteSecretMock.mockReset().mockResolvedValue(undefined);
      render(stored());
      const row = screen.getByTestId("provider-row-github");
      await userEvent.click(within(row).getByRole("button", { name: "Disconnect" }));
      const dialog = await screen.findByRole("alertdialog");
      // The user pressed Disconnect, so the dialog says Disconnect and names the provider, not the stored secret.
      expect(within(dialog).getByRole("heading", { name: "Disconnect Access token for github.com?" })).toBeInTheDocument();
      expect(within(dialog).queryByText(/git-pat-github-com/)).not.toBeInTheDocument();
      expect(deleteSecretMock).not.toHaveBeenCalled();
      await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
      expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
      expect(deleteSecretMock).not.toHaveBeenCalled();
    });

    it("deletes the secret once the confirm is pressed", async () => {
      deleteSecretMock.mockReset().mockResolvedValue(undefined);
      render(stored());
      const row = screen.getByTestId("provider-row-github");
      await userEvent.click(within(row).getByRole("button", { name: "Disconnect" }));
      await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Disconnect" }));
      await waitFor(() => expect(deleteSecretMock).toHaveBeenCalledWith("git-pat-github-com", undefined, "shared"));
      expect(deleteSecretMock).toHaveBeenCalledTimes(1);
    });
  });

  // The lane's list can be stale (another tab, the CLI, another administrator): only the server knows what is
  // stored now, so a Save on a lane that shows nothing stored is create-only until the person has seen the warning.
  describe("a lane Save never replaces a stored token without asking", () => {
    const row = { id: "gh", kind: "github" as const, base_urls: ["https://github.com/acme"] };

    it("a token name already stored although the lane showed none: the first Save stores nothing and warns; Overwrite secret replaces it", async () => {
      setSecretMock.mockReset().mockRejectedValueOnce(new HttpError(409, "A secret with this name already exists", "secret_exists")).mockResolvedValue(undefined);
      const onStatusRefresh = vi.fn();
      render(<CredHarness initial={[row]} present={[]} githubApp={false} onStatusRefresh={onStatusRefresh} />);
      const lane = screen.getByTestId("provider-row-github");
      await userEvent.type(within(lane).getByLabelText("Access token"), "ghp_x");
      await userEvent.click(within(lane).getByRole("button", { name: "Save" }));
      expect(await within(lane).findByText(/already exists/i)).toBeInTheDocument();
      expect(setSecretMock).toHaveBeenCalledWith("git-pat-github-com", "ghp_x", { scope: "shared", createOnly: true });
      expect(onStatusRefresh).not.toHaveBeenCalled();
      await userEvent.click(within(lane).getByRole("button", { name: "Overwrite secret" }));
      await waitFor(() => expect(setSecretMock).toHaveBeenLastCalledWith("git-pat-github-com", "ghp_x", { scope: "shared", createOnly: false }));
      expect(onStatusRefresh).toHaveBeenCalledTimes(1);
    });

    it("Replace on a stored token is the person's choice to replace it, so it is sent as a replacement", async () => {
      setSecretMock.mockReset().mockResolvedValue(undefined);
      render(<CredHarness initial={[row]} present={["git-pat-github-com"]} githubApp={false} />);
      const lane = screen.getByTestId("provider-row-github");
      await userEvent.click(within(lane).getByRole("button", { name: "Replace" }));
      await userEvent.type(within(lane).getByLabelText("Access token"), "ghp_y");
      await userEvent.click(within(lane).getByRole("button", { name: "Save replacement" }));
      await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("git-pat-github-com", "ghp_y", { scope: "shared", createOnly: false }));
    });
  });
});
