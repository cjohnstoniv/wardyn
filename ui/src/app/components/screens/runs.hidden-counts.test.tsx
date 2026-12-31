/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { AgentRun } from "../../lib/types";

const listRunsFilteredMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    listRunsFiltered: (...a: unknown[]) => listRunsFilteredMock(...a),
    // F2 (PR #1317 review): AdminOlderLimitsCard fetches this unconditionally
    // in the Admin view (RunsScreen mounts it there) — an empty outside list
    // is the "nothing to restart" case, so it renders nothing and stays a
    // no-op for every test in this file, none of which are about it.
    getAdminProxyWindow: vi.fn().mockResolvedValue({ release: "", window: [], outside: [] }),
    getAdminRunCapacity: vi.fn().mockReturnValue(new Promise(() => {})),
  },
}));
const getSetupStatusMock = vi.fn();
vi.mock("../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));
const workspaceHook = vi.hoisted(() => ({ workspaces: [] as { id: string; name: string }[], reload: vi.fn() }));
vi.mock("../../lib/use-workspace-list", () => ({
  useWorkspaceList: () => ({ workspaces: workspaceHook.workspaces, loading: false, error: false, reload: workspaceHook.reload }),
}));

import { RunsScreen } from "./runs";
import { RoleProvider, type Role } from "../wardyn/operator-context";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { baseStatus } from "../../lib/test-fixtures";

const run = (over: Partial<AgentRun> = {}): AgentRun => ({
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "Fix flaky auth tests",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  ...over,
});

function renderScreen(role?: Role, path = "/runs") {
  const tree = <RunsScreen />;
  return render(
    <MemoryRouter initialEntries={[path]}>
      {role ? <RoleProvider role={role}>{tree}</RoleProvider> : tree}
    </MemoryRouter>,
  );
}

beforeEach(() => {
  workspaceHook.workspaces = [];
  workspaceHook.reload.mockClear();
  listRunsFilteredMock.mockReset();
  getSetupStatusMock.mockReset();
  getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: true }));
  listRunsFilteredMock.mockResolvedValue({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
});

describe("RunsScreen — hidden counts", () => {
  it("reads the hidden counts on load and once a minute, keeping them between polls", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      listRunsFilteredMock.mockImplementation((f: { skipCounts?: boolean }) =>
        Promise.resolve(
          f.skipCounts
            ? { runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0, countsRead: false }
            : { runs: [run()], truncated: false, hiddenOlder: 4, hiddenKilled: 0, countsRead: true },
        ),
      );
      renderScreen();
      await screen.findByText(/4 older runs are hidden/);
      expect(listRunsFilteredMock.mock.calls[0][0].skipCounts).toBeFalsy();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(3500);
      });
      expect(listRunsFilteredMock.mock.calls.length).toBeGreaterThan(1);
      expect(listRunsFilteredMock.mock.calls[1][0].skipCounts).toBe(true);
      expect(screen.getByText(/4 older runs are hidden/)).toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(62_000);
      });
      expect(listRunsFilteredMock.mock.calls.slice(1).some((c) => c[0].skipCounts === false)).toBe(true);
      expect(screen.getByText(/4 older runs are hidden/)).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("RunsScreen: the hidden-run note on one segment", () => {
  it("is shown for All and not on a segment the counts do not cover", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [run()], truncated: false, hiddenOlder: 4, hiddenKilled: 0, countsRead: true });
    const all = renderScreen(undefined, "/runs");
    await screen.findByText(/4 older runs are hidden/);
    all.unmount();
    renderScreen(undefined, "/runs?segment=agent_tasks");
    await screen.findByText("Fix flaky auth tests");
    expect(screen.queryByText(/runs are hidden/)).not.toBeInTheDocument();
  });
});

describe("RunsScreen: the Schedules link (#3458)", () => {
  it("is in the header only while scheduled runs are on, and goes to the view's own Schedules", async () => {
    const tree = (on: boolean) => (
      <MemoryRouter initialEntries={["/runs"]}>
        <ModelAccessProvider status={baseStatus({ has_runs: true, features: { scheduled_runs: on } })} onRefresh={() => {}}>
          <RunsScreen />
        </ModelAccessProvider>
      </MemoryRouter>
    );
    const { rerender, unmount } = render(tree(false));
    await screen.findByRole("heading", { name: "Runs" });
    expect(screen.queryByRole("link", { name: "Schedules" })).not.toBeInTheDocument();
    rerender(tree(true));
    expect(await screen.findByRole("link", { name: "Schedules" })).toHaveAttribute("href", "/runs/schedules");
    unmount();
  });
});
