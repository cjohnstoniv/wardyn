/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { Workspace, WorkspaceProfile } from "../../lib/types";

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
const providersList = (providers: { id: string; name: string; kind: string }[]) => ({
  providers: { providers },
  connected: {},
  etag: null,
});
vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() },
}));
// #922: the list now ALSO checks the "workspace" capability arm
// (a plain ungranted workspace, no provider pin involved). Mocking the HOOK
// itself, not the underlying fetch — the same choice new-run-screen-form.test.tsx
// made, since a MeCapabilities fixture is otherwise the whole point of the case.
const myCapabilitiesMock = vi.fn();
vi.mock("../../lib/capabilities", async () => {
  const actual = await vi.importActual<typeof import("../../lib/capabilities")>("../../lib/capabilities");
  return { ...actual, useMyCapabilities: (...a: unknown[]) => myCapabilitiesMock(...a) };
});

import { WorkspacesScreen, sourceSubLine, workspaceImage } from "./workspaces";
import { WorkspaceLLMCredDialog } from "./workspace-llm-cred";
import { OperatorProvider, RoleProvider } from "../wardyn/operator-context";
import { DENIED, MEMBER_WORKSPACE } from "../../lib/permissions-copy";
import { OPERATOR_ONLY_REASON } from "../wardyn/copy";
import { DRIVES } from "../../lib/user-drives-copy";
import { setField } from "../../../test/set-field";
import { FOLDER_RUNNER } from "../../lib/workspace-copy";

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

// POST /workspaces is member-allowed now — the header "Add
// workspace" button used to be operator-only. Pin that a MEMBER role sees it
// enabled, not gated behind the operator-only chip/disabled state.
describe("WorkspacesScreen — member workspace access", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset().mockResolvedValue([]);
    createWorkspaceMock.mockReset();
    myCapabilitiesMock.mockReset().mockReturnValue(null);
  });

  function renderAsMember() {
    return render(
      <OperatorProvider operator={false} memberLocalDirRoot="/home/agent-projects">
        <RoleProvider role="user">
          <MemoryRouter>
            <WorkspacesScreen />
          </MemoryRouter>
        </RoleProvider>
      </OperatorProvider>,
    );
  }

  it("a member sees the header 'Add workspace' button enabled", async () => {
    renderAsMember();
    expect(await screen.findByRole("button", { name: "Add workspace" })).toBeEnabled();
  });

  // add-workspace-dialog.tsx:168 — the writable checkbox unmounts (not
  // resets) once role==="user" && kind==="local_dir", so a box checked
  // while Repository was still selected must not ride along into the
  // submitted local_dir source.
  it("a member's local_dir submit drops writable even if it was checked under Repository first", async () => {
    createWorkspaceMock.mockResolvedValue(ws({}, { id: "ws-new", kind: "local_dir" }));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderAsMember();

    await user.click(await screen.findByRole("button", { name: "Add workspace" }));
    const dialog = await screen.findByRole("dialog");

    await user.click(within(dialog).getByRole("button", { name: /^Advanced/ }));
    await user.click(within(dialog).getByRole("checkbox", { name: /allow writes/i }));
    await user.click(within(dialog).getByRole("button", { name: "Local directory" }));
    setField(within(dialog).getByLabelText(FOLDER_RUNNER.PATH_LABEL_SERVER), "/home/agent-projects/payments");
    await user.click(within(dialog).getByRole("button", { name: "Add workspace" }));

    await waitFor(() => expect(createWorkspaceMock).toHaveBeenCalled());
    const [payload] = createWorkspaceMock.mock.calls[0] as [{ sources: Array<{ writable?: boolean }> }];
    expect(payload.sources[0].writable).toBeUndefined();
  });

  // A plain ungranted workspace (no provider pin at all) got no
  // line in the list before this — only the provider-pin arm rendered here.
  it("names a plain ungranted workspace under its own name, not just a provider pin", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { id: "ws-ungranted", name: "payments" })]);
    myCapabilitiesMock.mockReturnValue({
      grants: [],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderAsMember();
    const text = await screen.findByText(DENIED.WORKSPACE_NOT_AVAILABLE);
    expect(text.textContent).toBe(DENIED.WORKSPACE_NOT_AVAILABLE);
  });

  it("says nothing for a workspace an allow names", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { id: "ws-granted", name: "payments" })]);
    myCapabilitiesMock.mockReturnValue({
      grants: [
        {
          id: "g1",
          subject_type: "user_type",
          subject: "standard",
          capability: "workspace",
          value: "ws-granted",
          effect: "allow",
          created_at: "",
        },
      ],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderAsMember();
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });

  // #1267: the server's own available_to_you — a per-value "Available to"
  // restriction and a git-provider pin, neither of which the plain capability
  // fixture above (no grant at all) could ever produce.
  it("names a workspace the server marked available_to_you: false, with a granted capability", async () => {
    listWorkspacesMock.mockResolvedValue([
      ws({}, { id: "ws-flagged", name: "payments", available_to_you: false }),
    ]);
    myCapabilitiesMock.mockReturnValue({
      grants: [
        {
          id: "g1",
          subject_type: "user_type",
          subject: "standard",
          capability: "workspace",
          value: "ws-flagged",
          effect: "allow",
          created_at: "",
        },
      ],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderAsMember();
    const text = await screen.findByText(DENIED.WORKSPACE_NOT_AVAILABLE);
    expect(text.textContent).toBe(DENIED.WORKSPACE_NOT_AVAILABLE);
  });

  it("says nothing for a workspace the server marked available_to_you: true", async () => {
    listWorkspacesMock.mockResolvedValue([
      ws({}, { id: "ws-flagged", name: "payments", available_to_you: true }),
    ]);
    myCapabilitiesMock.mockReturnValue({
      grants: [],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderAsMember();
    await screen.findByText("payments");
    expect(screen.queryByText(DENIED.WORKSPACE_NOT_AVAILABLE)).toBeNull();
  });
});

describe("sourceSubLine / workspaceImage — pure helpers", () => {
  it("sourceSubLine shows the mono source (+ ref for a repo) for a single-source workspace", () => {
    expect(sourceSubLine(ws({}, { kind: "repo", source: "acme/x", ref: "main" }))).toBe("acme/x @main");
    expect(sourceSubLine(ws({}, { kind: "local_dir", source: "/srv/x" }))).toBe("/srv/x");
  });

  // Ephemeral carries neither Path nor Source (store.go's
  // deriveWorkspaceMirrors), so ws.source is always "" — the row must read
  // the CANON copy, not a blank mono line.
  it("sourceSubLine reads 'empty — discarded after the run' for an ephemeral workspace", () => {
    expect(sourceSubLine(ws({}, { kind: "ephemeral", source: "" }))).toBe("empty — discarded after the run");
  });

  it("workspaceImage prefers an explicit pinned ref over a detected devcontainer", () => {
    const w = ws({ has_devcontainer: true }, { base_image: { kind: "registry", image: "mcr.microsoft.com/x" } });
    expect(workspaceImage(w)).toEqual({ kind: "ref", label: "mcr.microsoft.com/x" });
  });

  it("workspaceImage falls back to standard sandbox image when nothing was detected or pinned", () => {
    expect(workspaceImage(ws({}))).toEqual({ kind: "standard", label: "standard sandbox image" });
  });
});

// WorkspaceLLMCredDialog — the standalone editor for an EXISTING workspace's
// binding (the onboarding form's llm_cred is create-only; this is the only
// path that can change it afterward — PUT /workspaces/{id}/llm-cred).
describe("WorkspaceLLMCredDialog", () => {
  beforeEach(() => {
    setWorkspaceLLMCredMock.mockReset();
    getModelProvidersMock.mockReset().mockResolvedValue(providersList([]));
  });

  it("saves the picked model provider via setWorkspaceLLMCred and reports the updated workspace", async () => {
    getModelProvidersMock.mockResolvedValue(providersList([{ id: "anthropic-key", name: "Anthropic API", kind: "anthropic_api_key" }]));
    const workspace = ws({}, { id: "ws-9", name: "payments", llm_cred: {} });
    const updated = { ...workspace, llm_cred: { provider_ref: "anthropic-key" } };
    setWorkspaceLLMCredMock.mockResolvedValue(updated);
    const onSaved = vi.fn();
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    render(<WorkspaceLLMCredDialog workspace={workspace} onOpenChange={vi.fn()} onSaved={onSaved} />);

    await user.click(await screen.findByRole("radio", { name: /anthropic api/i }));
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(setWorkspaceLLMCredMock).toHaveBeenCalledWith("ws-9", { provider_ref: "anthropic-key" }));
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith(updated));
  });

  it("keeps a stored ref that no longer lists selectable — named honestly, never invented", async () => {
    const workspace = ws({}, { llm_cred: { provider_ref: "provider-gone" } });
    render(<WorkspaceLLMCredDialog workspace={workspace} onOpenChange={vi.fn()} onSaved={vi.fn()} />);
    expect(await screen.findByRole("radio", { name: /provider-gone \(not in the Model providers list\)/i })).toBeChecked();
  });

  it("a failed providers read says so with Try again, never that the stored provider is gone", async () => {
    getModelProvidersMock.mockReset().mockRejectedValueOnce(new Error("HTTP 500"));
    const workspace = ws({}, { llm_cred: { provider_ref: "anthropic-key" } });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(<WorkspaceLLMCredDialog workspace={workspace} onOpenChange={vi.fn()} onSaved={vi.fn()} />);
    expect(await screen.findByText(/Couldn't load the model providers/)).toBeInTheDocument();
    expect(screen.queryByText(/Loading model providers/)).not.toBeInTheDocument();
    expect(screen.queryByText(/not in the Model providers list/)).not.toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /anthropic-key \(current\)/ })).toBeChecked();
    getModelProvidersMock.mockResolvedValue(providersList([{ id: "anthropic-key", name: "Anthropic API", kind: "anthropic_api_key" }]));
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("radio", { name: /anthropic api/i })).toBeChecked();
    expect(screen.queryByText(/Couldn't load the model providers/)).not.toBeInTheDocument();
  });

  it("a successful empty list is not an error: no failure note, only None", async () => {
    const workspace = ws({}, { llm_cred: {} });
    render(<WorkspaceLLMCredDialog workspace={workspace} onOpenChange={vi.fn()} onSaved={vi.fn()} />);
    await waitFor(() => expect(screen.queryByText(/Loading model providers/)).not.toBeInTheDocument());
    expect(screen.queryByText(/Couldn't load the model providers/)).not.toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /none — each run chooses/i })).toBeChecked();
  });
});

// The /drives door. This screen has no nav item to
// offer and neither does /drives, so the header's outline button IS the entry
// point — and it is SUPER-only, because a member and a security admin have
// nothing to act on there.
describe("WorkspacesScreen — the User drives door", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, { status: "scanned" })]);
  });

  // #2887: the door lands on /admin/drives, so a User-view reader would be switched
  // to the Admin view by clicking it.
  it("an operator in the User view does not get it", async () => {
    renderScreen("/workspaces");
    await screen.findByRole("button", { name: /add workspace/i });
    expect(screen.queryByRole("button", { name: DRIVES.TITLE })).not.toBeInTheDocument();
  });

  it("an operator gets it beside Add workspace, outline — the teal stays on Add workspace", async () => {
    renderScreen("/admin/workspaces");
    const door = await screen.findByRole("button", { name: DRIVES.TITLE });
    expect(door.className.split(/\s+/)).not.toContain("bg-primary");
    expect(screen.getByRole("button", { name: /add workspace/i }).className.split(/\s+/)).toContain("bg-primary");
  });

  it("a member never sees it — /drives is SUPER and the entry points say so", async () => {
    render(
      <OperatorProvider operator={false}>
        <RoleProvider role="user">
          <MemoryRouter>
            <WorkspacesScreen />
          </MemoryRouter>
        </RoleProvider>
      </OperatorProvider>,
    );
    await screen.findByRole("button", { name: /add workspace/i });
    expect(screen.queryByRole("button", { name: DRIVES.TITLE })).not.toBeInTheDocument();
  });
});

// DELETE /workspaces/{id} is classOwner server-side
// (a member may delete a workspace they own) while the console parked Delete on
// the admin tier alone. `owned_by` is already on the wire; the predicate is
// useCanMutate, which fails CLOSED on an empty principal and on an unresolved
// /me so a member never gets a live control over someone else's row.
describe("WorkspacesScreen — a member may delete the row they own", () => {
  function renderAs(operator: boolean, principal: string, operatorResolved = true) {
    return render(
      <MemoryRouter>
        <OperatorProvider operator={operator} principal={principal} operatorResolved={operatorResolved}>
          <WorkspacesScreen />
        </OperatorProvider>
      </MemoryRouter>,
    );
  }

  beforeEach(() => {
    listWorkspacesMock.mockReset();
  });

  it("enables Delete… on a member's OWN row", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { owned_by: "dana@corp.example" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderAs(false, "dana@corp.example");
    await user.click(await screen.findByRole("button", { name: /workspace actions/i }));
    expect(screen.getByRole("menuitem", { name: /delete/i })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("parks Delete… on an operator-owned row (owned_by \"\") and while /me is unresolved", async () => {
    listWorkspacesMock.mockResolvedValue([ws({}, { owned_by: "" })]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderAs(false, "dana@corp.example");
    await user.click(await screen.findByRole("button", { name: /workspace actions/i }));
    expect(screen.getByRole("menuitem", { name: /delete/i })).toHaveAttribute("aria-disabled", "true");

    cleanup();
    // Fails CLOSED: the fail-open `operator` default must not open a delete
    // before the server has said who this is.
    listWorkspacesMock.mockResolvedValue([ws({}, { owned_by: "dana@corp.example" })]);
    renderAs(true, "dana@corp.example", false);
    await user.click(await screen.findByRole("button", { name: /workspace actions/i }));
    expect(screen.getByRole("menuitem", { name: /delete/i })).toHaveAttribute("aria-disabled", "true");
  });
});

// #2886, #2889, #2891, #2892: the row menu and the list header read well for a member and on a phone.
describe("WorkspacesScreen — row menu and list chrome (#2886, #2891, #2892)", () => {
  beforeEach(() => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, { owned_by: "someone-else" })]);
    myCapabilitiesMock.mockReset().mockReturnValue(null);
  });

  async function openMenuAsMember() {
    render(
      <OperatorProvider operator={false} principal="me@corp.example">
        <RoleProvider role="user">
          <MemoryRouter>
            <WorkspacesScreen />
          </MemoryRouter>
        </RoleProvider>
      </OperatorProvider>,
    );
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("button", { name: /workspace actions/i }));
    return screen.getByRole("menu");
  }

  it("a member's disabled Delete keeps its reason outside the faded item, where it stays readable", async () => {
    const menu = await openMenuAsMember();
    const del = within(menu).getByRole("menuitem", { name: /delete/i });
    expect(del).toHaveAttribute("aria-disabled", "true");
    expect(del).not.toHaveTextContent(OPERATOR_ONLY_REASON);
    const reason = within(menu).getByText(OPERATOR_ONLY_REASON);
    expect(reason.closest('[role="menuitem"]')).toBeNull();
  });

  it("Open leads with an icon like Delete, so the two labels start together", async () => {
    const menu = await openMenuAsMember();
    expect(within(menu).getByRole("menuitem", { name: "Open" }).querySelector("svg")).not.toBeNull();
    expect(within(menu).getByRole("menuitem", { name: /delete/i }).querySelector("svg")).not.toBeNull();
  });

  it("the list count stays on one line and the search box may shrink to make room", async () => {
    renderScreen();
    const count = await screen.findByText(/^1 of 1 workspace$/);
    expect(count).toHaveClass("whitespace-nowrap");
    expect(screen.getByPlaceholderText(/search by name or source/i)).toHaveClass("min-w-0");
  });
});

// #2889: the member header describes the page instead of echoing its title and count.
describe("WorkspacesScreen — the member header (#2889)", () => {
  it("reads the description, not 'Workspaces · N'", async () => {
    listWorkspacesMock.mockReset().mockResolvedValue([ws({}, {})]);
    myCapabilitiesMock.mockReset().mockReturnValue(null);
    render(
      <OperatorProvider operator={false}>
        <RoleProvider role="user">
          <MemoryRouter>
            <WorkspacesScreen />
          </MemoryRouter>
        </RoleProvider>
      </OperatorProvider>,
    );
    expect(await screen.findByText(MEMBER_WORKSPACE.WORKSPACES_HEADER_MEMBER)).toBeInTheDocument();
    expect(screen.queryByText(/^Workspaces · \d+$/)).toBeNull();
  });
});
