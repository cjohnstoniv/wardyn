/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { LaggingRouter } from "../../../test/lagging-router";
import type { SetupModelProvider, Workspace, WorkspaceProfile } from "../../lib/types";
import { baseStatus } from "../../lib/test-fixtures";

// The workspaces LIST: a single table, four columns (Workspace / Source /
// Image / Model) + an overflow kebab. Stage 2 dropped the tier tabs (Sources
// library / Base image catalog), the Status column, and the "Needs you"
// column — this file tests what's left.

const createWorkspaceMock = vi.fn();
const setWorkspaceLLMCredMock = vi.fn();
const listWorkspacesMock = vi.fn();
const deleteWorkspaceMock = vi.fn();
vi.mock("../../lib/api/workspaces", () => ({
  workspaces: {
    createWorkspace: (...a: unknown[]) => createWorkspaceMock(...a),
    setWorkspaceLLMCred: (...a: unknown[]) => setWorkspaceLLMCredMock(...a),
    listWorkspaces: (...a: unknown[]) => listWorkspacesMock(...a),
    deleteWorkspace: (...a: unknown[]) => deleteWorkspaceMock(...a),
  },
}));
const getModelProvidersMock = vi.fn();
vi.mock("../../lib/api/model-providers", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/model-providers")>("../../lib/api/model-providers");
  return { ...actual, modelProviders: { ...actual.modelProviders, getModelProviders: () => getModelProvidersMock() } };
});
vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() },
}));
// #922 review F5: the list now ALSO checks the "workspace" capability arm
// (a plain ungranted workspace, no provider pin involved). Mocking the HOOK
// itself, not the underlying fetch — the same choice new-run-screen-form.test.tsx
// made, since a MeCapabilities fixture is otherwise the whole point of the case.
const myCapabilitiesMock = vi.fn();
vi.mock("../../lib/capabilities", async () => {
  const actual = await vi.importActual<typeof import("../../lib/capabilities")>("../../lib/capabilities");
  return { ...actual, useMyCapabilities: (...a: unknown[]) => myCapabilitiesMock(...a) };
});

import { WorkspacesScreen } from "./workspaces";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { DENIED } from "../../lib/permissions-copy";
import { PROVIDERS } from "../../lib/workspace-providers-copy";
import { STATES } from "../wardyn/states";
import { HttpError } from "../../lib/api/core";

function renderScreen(path = "/") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <WorkspacesScreen />
    </MemoryRouter>,
  );
}

function ws(profile: WorkspaceProfile, over: Partial<Workspace> = {}): Workspace {
  return {
    id: "ws-1",
    name: "payments",
    kind: "local_dir",
    source: "/srv/payments",
    status: "scanned",
    created_at: "",
    updated_at: "",
    profile: profile as unknown as Record<string, unknown>,
    ...over,
  };
}

describe("WorkspacesScreen — list columns", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset();
  });

  it("a read the server worded shows its sentence, not the default line", async () => {
    listWorkspacesMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
    renderScreen();
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("reads the search text from the URL, so Back from a workspace lands on the same filtered list", async () => {
    listWorkspacesMock.mockResolvedValue([
      ws({}, { id: "ws-1", name: "payments", kind: "repo", source: "acme/payments" }),
      ws({}, { id: "ws-2", name: "search", kind: "repo", source: "acme/search" }),
    ]);
    renderScreen("/?q=pay");
    expect(await screen.findByText("payments")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("Search by name or source…")).toHaveValue("pay");
    expect(screen.queryByText("search")).toBeNull();
  });

  it("typing several characters quickly keeps them all while the URL answers late", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { id: "ws-1", name: "payments", kind: "repo", source: "acme/payments" })]);
    render(
      <LaggingRouter>
        <WorkspacesScreen />
      </LaggingRouter>,
    );
    await screen.findByText("payments");
    const box = screen.getByPlaceholderText("Search by name or source…");
    // Each keystroke lands before the URL has echoed the last one; the box must keep what was typed.
    for (const text of ["a", "ab", "abc"]) {
      fireEvent.change(box, { target: { value: text } });
      expect(box).toHaveValue(text);
    }
    await new Promise((r) => setTimeout(r, 80));
    expect(box).toHaveValue("abc");
  });

  it("Workspace + Source columns: the kind icon and name in one cell, the mono sub-line in another", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { name: "payments", kind: "repo", source: "acme/payments", ref: "main", status: "scanned" })]);
    renderScreen();
    expect(await screen.findByText("payments")).toBeInTheDocument();
    expect(screen.getByText("acme/payments @main")).toBeInTheDocument();
  });

  it("bounds a long workspace name with a tooltip instead of widening the table past its actions menu", async () => {
    const name = "payments-platform-service-account-rotation-with-a-very-long-name-12345";
    listWorkspacesMock.mockResolvedValue([ws({}, { name })]);
    renderScreen();
    const label = await screen.findByText(name);
    expect(label).toHaveAttribute("title", name);
    expect(label.className).toContain("truncate");
    expect(screen.getByRole("button", { name: `Workspace actions: ${name}` })).toBeInTheDocument();
  });

  it("names the actions column for assistive tech", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { name: "payments" })]);
    renderScreen();
    await screen.findByText("payments");
    expect(screen.getByRole("columnheader", { name: "Actions" })).toBeInTheDocument();
  });

  it("names the search box, not only by its placeholder", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { name: "payments" })]);
    renderScreen();
    await screen.findByText("payments");
    expect(screen.getByRole("textbox", { name: "Search workspaces" })).toBeInTheDocument();
  });

  it("each row's actions menu is named after the workspace", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { id: "ws-1", name: "payments" }), ws({}, { id: "ws-2", name: "billing" })]);
    renderScreen();
    expect(await screen.findByRole("button", { name: "Workspace actions: payments" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Workspace actions: billing" })).toBeInTheDocument();
  });

  it("Source column: a multi-source workspace shows the composition summary instead", async () => {
    const w = ws({}, {
      status: "scanned",
      sources: [{ type: "local_dir", path: "/a" }, { type: "local_dir", path: "/b" }, { type: "repo", source: "acme/x" }],
    });
    listWorkspacesMock.mockResolvedValue([w]);
    renderScreen();
    expect(await screen.findByText("2 dirs · 1 repo")).toBeInTheDocument();
  });

  // #2592: `source` is "" for a multi-source workspace, so the search reads its attached sources too.
  it("search finds a multi-source workspace by any of its source paths", async () => {
    const mono = ws({}, {
      name: "mono",
      source: "",
      sources: [{ type: "local_dir", path: "/srv/api" }, { type: "repo", source: "org/lib" }],
    });
    listWorkspacesMock.mockResolvedValue([mono, ws({}, { id: "ws-2", name: "payments" })]);
    renderScreen();
    await screen.findByText("mono");
    const search = screen.getByPlaceholderText(/search by name or source/i);
    await userEvent.type(search, "ORG/lib");
    expect(screen.getByText("mono")).toBeInTheDocument();
    expect(screen.queryByText("payments")).not.toBeInTheDocument();
    await userEvent.clear(search);
    await userEvent.type(search, "/srv/api");
    expect(screen.getByText("mono")).toBeInTheDocument();
    await userEvent.clear(search);
    await userEvent.type(search, "/nowhere");
    expect(screen.queryByText("mono")).not.toBeInTheDocument();
  });

  it("Image column: standard sandbox image when nothing was detected and nothing was pinned", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { status: "scanned" })]);
    renderScreen();
    expect(await screen.findByText("standard sandbox image")).toBeInTheDocument();
  });

  it("Image column: devcontainer.json when the scan detected one", async () => {
    listWorkspacesMock.mockResolvedValue([ws({ has_devcontainer: true }, { status: "scanned" })]);
    renderScreen();
    expect(await screen.findByText("devcontainer.json")).toBeInTheDocument();
  });

  it("Image column: the mono ref when an explicit image is pinned — never a base-image catalog fetch", async () => {
    listWorkspacesMock.mockResolvedValue([
      ws({}, { status: "scanned", base_image: { kind: "byo", image: "ghcr.io/acme/dev@sha256:ab12" } }),
    ]);
    renderScreen();
    expect(await screen.findByText("ghcr.io/acme/dev@sha256:ab12")).toBeInTheDocument();
  });

  it("Model column: the binding chip names the bound model provider", async () => {
    listWorkspacesMock.mockResolvedValue([
      ws({}, { status: "scanned", llm_cred: { provider_ref: "anthropic-key" } }),
    ]);
    renderScreen();
    expect(await screen.findByText("anthropic-key")).toBeInTheDocument();
  });

  it("Model column: unbound reads a bare em dash", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { status: "scanned" })]);
    renderScreen();
    await screen.findByText("payments");
    expect(screen.getByText("—")).toBeInTheDocument();
  });
});

// A3's per-repo-source `admitted` flag (§5.3) — the `user_drive_unavailable`
// precedent's shape: the row present, dimmed, never removed, with one
// sentence naming neither a base URL nor a row id (the server withholds both).
describe("WorkspacesScreen — a source is not an enabled provider", () => {
  // A real https URL as the workspace's OWN source (rendered plainly
  // elsewhere on the row, same as any onboarded repo) makes the "no base
  // URL" check non-vacuous — a slug like "acme/payments" would never contain
  // "https://" regardless of whether the render code leaked anything.
  const REPO_URL = "https://git.acme.example/acme/payments";

  it("dims the row and renders CARD_NOT_ADMITTED under the source, with no base URL and no row id", async () => {
    const w = ws({}, {
      id: "ws-secret-1",
      kind: "repo",
      source: REPO_URL,
      status: "scanned",
      sources: [{ type: "repo", source: REPO_URL, admitted: false }],
    });
    listWorkspacesMock.mockResolvedValue([w]);
    renderScreen();
    const text = await screen.findByText(PROVIDERS.CARD_NOT_ADMITTED);
    expect(text).toBeInTheDocument();
    // Byte-exact — nothing appended to the frozen sentence itself, so neither
    // the provider's base URL nor the workspace's own row id could have
    // leaked into it (the server's `admitted` flag carries nothing else).
    expect(text.textContent).toBe(PROVIDERS.CARD_NOT_ADMITTED);
    expect(text.textContent).not.toContain("https://");
    expect(text.textContent).not.toContain("ws-secret-1");
    expect(screen.getByRole("row", { name: /payments/ })).toHaveClass("opacity-70");
  });

  it("a row with admitted:true renders no sentence", async () => {
    const w = ws({}, {
      kind: "repo",
      source: "acme/payments",
      status: "scanned",
      sources: [{ type: "repo", source: "acme/payments", admitted: true }],
    });
    listWorkspacesMock.mockResolvedValue([w]);
    renderScreen();
    await screen.findByText("payments");
    expect(screen.queryByText(PROVIDERS.CARD_NOT_ADMITTED)).toBeNull();
  });

  it("an older daemon's absent `admitted` key (undefined, never false) renders no sentence", async () => {
    const w = ws({}, {
      kind: "repo",
      source: "acme/payments",
      status: "scanned",
      sources: [{ type: "repo", source: "acme/payments" }],
    });
    listWorkspacesMock.mockResolvedValue([w]);
    renderScreen();
    await screen.findByText("payments");
    expect(screen.queryByText(PROVIDERS.CARD_NOT_ADMITTED)).toBeNull();
  });
});

// #922 (UT-7c): a workspace pinned to a model provider the caller's own
// filtered /setup/status.model_providers doesn't carry.
describe("WorkspacesScreen — a workspace is pinned to an unavailable model provider (#922)", () => {
  // undefined means "no provider block at all" (setup.go's `omitzero` key
  // absent) — never pass `[]` for that state; `[]` means a block exists and
  // this caller is granted none of it, a different, LOADED answer.
  function renderWithStatus(modelProviders?: SetupModelProvider[]) {
    return render(
      <MemoryRouter>
        <ModelAccessProvider status={baseStatus({ model_providers: modelProviders })} onRefresh={() => {}}>
          <WorkspacesScreen />
        </ModelAccessProvider>
      </MemoryRouter>,
    );
  }

  it("renders the generic consequence under Model, naming nothing", async () => {
    const w = ws({}, { llm_cred: { provider_ref: "bloomberg-gateway" } });
    listWorkspacesMock.mockResolvedValue([w]);
    renderWithStatus([{ id: "corp-gateway", kind: "anthropic_api_key", harnesses: [], host: "api.anthropic.com" }]);
    const text = await screen.findByText(DENIED.WORKSPACE_NOT_AVAILABLE);
    expect(text.textContent).toBe(DENIED.WORKSPACE_NOT_AVAILABLE);
    expect(text.textContent).not.toContain("bloomberg-gateway");
  });

  // #1018: the server hid the pin (the caller isn't granted its provider) —
  // the same consequence, and the Model column names no provider.
  it("renders the consequence for a pin the server hid", async () => {
    const w = ws({}, { llm_cred: { provider_unavailable: true } });
    listWorkspacesMock.mockResolvedValue([w]);
    renderWithStatus([{ id: "corp-gateway", kind: "anthropic_api_key", harnesses: [], host: "api.anthropic.com" }]);
    expect(await screen.findByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeInTheDocument();
  });

  it("says nothing when the pin IS in the caller's own filtered list", async () => {
    const w = ws({}, { llm_cred: { provider_ref: "corp-gateway" } });
    listWorkspacesMock.mockResolvedValue([w]);
    renderWithStatus([{ id: "corp-gateway", kind: "anthropic_api_key", harnesses: [], host: "api.anthropic.com" }]);
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });

  it("says nothing for a workspace with no provider pin at all", async () => {
    const w = ws({});
    listWorkspacesMock.mockResolvedValue([w]);
    renderWithStatus([]);
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });

  // review round 3, R3-1: undefined (no provider block at all) says nothing
  // even for a PINNED workspace — distinct from `[]` (a block exists, granted
  // none), which names the consequence just above.
  it("says nothing for a pinned workspace when there is no provider block at all", async () => {
    const w = ws({}, { llm_cred: { provider_ref: "bloomberg-gateway" } });
    listWorkspacesMock.mockResolvedValue([w]);
    renderWithStatus(undefined);
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });
});

// review round 3, R3-5 ("list-admin"): the list's capability-arm check is
// gated `!operator && ...` (workspaces.tsx) — unpinned until now. A DENYING
// caps answer proves the operator guard itself, not merely that the default
// null caps happens to fail open.
describe("WorkspacesScreen — the capability arm is operator-exempt (#922)", () => {
  afterEach(() => {
    myCapabilitiesMock.mockReset();
  });

  it("an admin sees no consequence even when caps would deny this exact workspace", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { id: "ws-1" })]);
    myCapabilitiesMock.mockReturnValue({
      grants: [],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderScreen();
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });
});

describe("WorkspacesScreen — kebab is Open · Delete… only", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset();
  });

  it("offers exactly those two items — no Edit workspace, no Scan", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, {})]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    await user.click(await screen.findByRole("button", { name: /workspace actions/i }));
    const menu = screen.getByRole("menu");
    expect(within(menu).getByRole("menuitem", { name: "Open" })).toBeInTheDocument();
    expect(within(menu).getByRole("menuitem", { name: /delete/i })).toBeInTheDocument();
    expect(within(menu).queryByRole("menuitem", { name: /edit workspace/i })).not.toBeInTheDocument();
    expect(within(menu).queryByRole("menuitem", { name: /scan/i })).not.toBeInTheDocument();
  });

  it("Delete… deletes via the existing confirm dialog", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { status: "scanned" })]);
    deleteWorkspaceMock.mockReset().mockResolvedValue(undefined);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    await user.click(await screen.findByRole("button", { name: /workspace actions/i }));
    await user.click(screen.getByRole("menuitem", { name: /delete/i }));
    await user.click(await screen.findByRole("button", { name: /delete workspace/i }));
    await waitFor(() => expect(deleteWorkspaceMock).toHaveBeenCalledWith("ws-1"));
  });
});

describe("WorkspacesScreen — row click navigates to the detail route", () => {
  it("clicking a row (not the kebab) opens /workspaces/:id", async () => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, { id: "ws-42", status: "scanned" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { Route, Routes } = await import("react-router-dom");
    render(
      <MemoryRouter initialEntries={["/workspaces"]}>
        <Routes>
          <Route path="/workspaces" element={<WorkspacesScreen />} />
          <Route path="/workspaces/:id" element={<div>detail for {"{id}"}</div>} />
        </Routes>
      </MemoryRouter>,
    );
    await user.click(await screen.findByText("payments"));
    expect(await screen.findByText("detail for {id}")).toBeInTheDocument();
  });

  it("the row is also a keyboard target — Tab then Enter opens the same route", async () => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, { id: "ws-42", status: "scanned" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { Route, Routes } = await import("react-router-dom");
    render(
      <MemoryRouter initialEntries={["/workspaces"]}>
        <Routes>
          <Route path="/workspaces" element={<WorkspacesScreen />} />
          <Route path="/workspaces/:id" element={<div>detail for {"{id}"}</div>} />
        </Routes>
      </MemoryRouter>,
    );
    const name = await screen.findByText("payments");
    const row = name.closest("tr") as HTMLElement;
    expect(row).toHaveAttribute("tabIndex", "0");
    row.focus();
    await user.keyboard("{Enter}");
    expect(await screen.findByText("detail for {id}")).toBeInTheDocument();
  });

  it("the kebab is a keyboard target too — Enter on it opens the menu, not the detail route", async () => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, { id: "ws-42", status: "scanned" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { Route, Routes } = await import("react-router-dom");
    render(
      <MemoryRouter initialEntries={["/workspaces"]}>
        <Routes>
          <Route path="/workspaces" element={<WorkspacesScreen />} />
          <Route path="/workspaces/:id" element={<div>detail for {"{id}"}</div>} />
        </Routes>
      </MemoryRouter>,
    );
    const kebab = await screen.findByRole("button", { name: /workspace actions/i });
    kebab.focus();
    await user.keyboard("{Enter}");
    expect(await screen.findByRole("menu")).toBeInTheDocument();
    expect(screen.queryByText("detail for {id}")).not.toBeInTheDocument();
  });
});

describe("WorkspacesScreen — Add workspace dialog opens from both the header button and the empty state", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset();
  });

  it("the empty state's 'Add your first workspace' opens the ONE add-workspace dialog", async () => {
    listWorkspacesMock.mockResolvedValue([]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    await user.click(await screen.findByRole("button", { name: /add your first workspace/i }));
    expect(await screen.findByRole("heading", { name: "Add workspace" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Repository" })).toBeInTheDocument();
  });

  it("the header's '+ Add workspace' opens the SAME dialog", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { status: "scanned" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    await screen.findByText("payments");
    await user.click(screen.getByRole("button", { name: /add workspace/i }));
    expect(await screen.findByRole("heading", { name: "Add workspace" })).toBeInTheDocument();
  });
});
