/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A write still out for one workspace when the operator moves to another: its notices name the first workspace, the
// confirmed replay is not started, and a delete does not navigate away from the second.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useNavigate } from "react-router-dom";
import type { RecordResult, Workspace } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";

const getWorkspaceMock = vi.fn();
const deleteWorkspaceMock = vi.fn();
const setRequirementsMock = vi.fn();
const recordTaskMock = vi.fn();
vi.mock("../../../lib/api/workspaces", () => ({
  workspaces: {
    getWorkspace: (...a: unknown[]) => getWorkspaceMock(...a),
    deleteWorkspace: (...a: unknown[]) => deleteWorkspaceMock(...a),
    setRequirements: (...a: unknown[]) => setRequirementsMock(...a),
    recordTask: (...a: unknown[]) => recordTaskMock(...a),
  },
}));
vi.mock("../../../lib/api/setup", () => ({ setup: { getSetupStatus: () => new Promise(() => {}) } }));
vi.mock("../../../lib/api/runs", () => ({ runs: {} }));
vi.mock("../../../lib/api/permissions", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/permissions")>("../../../lib/api/permissions");
  return {
    ...actual,
    permissions: { ...actual.permissions, getAvailability: () => new Promise(() => {}), getMyCapabilities: () => new Promise(() => {}) },
  };
});
vi.mock("sonner", () => ({ toast: { error: vi.fn(() => "t-err"), success: vi.fn(() => "t-ok"), info: vi.fn(), warning: vi.fn(), dismiss: vi.fn() } }));
vi.mock("../../attach-terminal", () => ({ AttachTerminal: () => null }));
vi.mock("../../../lib/api/approvals", () => ({ approvals: { listApprovals: () => Promise.resolve([]) } }));

import { toast } from "sonner";
import { clearAccountToasts } from "../../../lib/account-toasts";
import { WorkspaceDetailScreen } from "./workspace-detail";
import { makeWorkspace } from "../../../../test/factories";

const ws = (over: Partial<Workspace> = {}): Workspace => makeWorkspace({
  id: "ws-1",
  name: "payments",
  kind: "repo",
  source: "acme/payments",
  ref: "main",
  status: "scanned",
  created_at: "",
  updated_at: "",
  ...over,
});

function NavButton({ to }: { to: string }) {
  const navigate = useNavigate();
  return (
    <button type="button" onClick={() => navigate(to)}>
      go to {to}
    </button>
  );
}

beforeEach(() => vi.clearAllMocks());

describe("WorkspaceDetailScreen: a write still out for a workspace the operator has left", () => {
  // The guided path: approve the held host, then replay the session confined. It is the only approve that chains a
  // second write, so it is the one a left-behind screen could keep going.
  const blockedRR = {
    run_id: "vr1",
    label: "build & test",
    mode: "interactive",
    confined: true,
    status: "recorded",
    observations: { domains: [{ host: "evil.example.com", allow_count: 0, deny_count: 0, pending_count: 1 }], minted_grant_ids: [] },
  } as unknown as RecordResult;
  const learnedRR = { run_id: "o1", label: "build & test", mode: "interactive", status: "recorded" } as RecordResult;
  const mountGuided = () => {
    const withReplay = () => ws({ id: "ws-a", name: "alpha", requirements: {}, record_results: { "build-test": learnedRR, "verify:build-test": blockedRR } });
    getWorkspaceMock.mockImplementation((id: string) => Promise.resolve(id === "ws-a" ? withReplay() : ws({ id: "ws-b", name: "beta" })));
    recordTaskMock.mockResolvedValue({ ok: true });
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    return withReplay;
  };
  const approveAndReplay = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(await screen.findByRole("button", { name: /^approve 1 selected host and replay again$/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(setRequirementsMock).toHaveBeenCalled());
  };

  it("on screen, an approved host is followed by the confined replay (control)", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    setRequirementsMock.mockResolvedValue(withReplay());
    await approveAndReplay(user);
    await waitFor(() => expect(recordTaskMock).toHaveBeenCalledWith("ws-a", "build & test", true));
    expect(toast.success).toHaveBeenCalledWith("Approved egress to evil.example.com");
  });

  it("an approve still out for the first workspace names it and starts no replay once the operator has moved", async () => {
    let landA: (w: Workspace) => void = () => {};
    setRequirementsMock.mockReturnValue(new Promise<Workspace>((res) => (landA = res)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    await approveAndReplay(user);
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    landA(withReplay());
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Approved egress to evil.example.com on "alpha"'));
    await new Promise((r) => setTimeout(r, 0));
    expect(recordTaskMock).not.toHaveBeenCalled();
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
  });

  it("a failed write for the first workspace names it, so it is not read as the second's", async () => {
    let failA: (e: unknown) => void = () => {};
    setRequirementsMock.mockReturnValue(new Promise<Workspace>((_, rej) => (failA = rej)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    mountGuided();
    await approveAndReplay(user);
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    failA(new Error("refused"));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('Failed to approve host on "alpha"', { description: "refused" }));
  });

  // Sign-out unmounts this screen and the sign-in gate shares the notice store, so a workspace's notice belongs to
  // the sign-in that started the write.
  it("a failure that lands after sign-out posts nothing, and the notice already shown is dismissed", async () => {
    let failA: (e: unknown) => void = () => {};
    setRequirementsMock.mockReturnValueOnce(new Promise<Workspace>((_, rej) => (failA = rej)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    await approveAndReplay(user);
    clearAccountToasts();
    failA(new Error("refused for alpha"));
    await new Promise((r) => setTimeout(r, 20));
    expect(toast.error).not.toHaveBeenCalled();
    // A write that landed before sign-out leaves a notice, which sign-out takes down.
    setRequirementsMock.mockResolvedValue(withReplay());
    await user.click(await screen.findByRole("button", { name: /^approve 1 selected host and replay again$/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Approved egress to evil.example.com"));
    clearAccountToasts();
    expect(toast.dismiss).toHaveBeenCalledWith("t-ok");
  });

  it("a sign-out between the approve and the confined replay starts no replay and posts nothing", async () => {
    let land: (w: Workspace) => void = () => {};
    setRequirementsMock.mockReturnValue(new Promise<Workspace>((res) => (land = res)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    await approveAndReplay(user);
    // The page stays mounted while sign-out waits, so only the generation says the approval's sign-in has ended.
    clearAccountToasts();
    land(withReplay());
    await new Promise((r) => setTimeout(r, 20));
    expect(recordTaskMock).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("a delete still out for the first workspace does not pull the operator off the second", async () => {
    let doneA: () => void = () => {};
    deleteWorkspaceMock.mockReturnValue(new Promise<void>((res) => (doneA = res)));
    getWorkspaceMock.mockImplementation((id: string) => Promise.resolve(id === "ws-a" ? ws({ id: "ws-a", name: "alpha" }) : ws({ id: "ws-b", name: "beta" })));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
            <Route path="/workspaces" element={<p>back on the list</p>} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    await user.click(await screen.findByRole("button", { name: /delete this workspace/i }));
    await user.click(await screen.findByRole("button", { name: /^delete workspace$/i }));
    await waitFor(() => expect(deleteWorkspaceMock).toHaveBeenCalledWith("ws-a"));
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    doneA();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Workspace “alpha” deleted"));
    expect(screen.queryByText("back on the list")).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
  });
});
