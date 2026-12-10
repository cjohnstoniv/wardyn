/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { AgentRun } from "../../lib/types";

const listRunsFilteredMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    listRunsFiltered: (...a: unknown[]) => listRunsFilteredMock(...a),
    // AdminOlderLimitsCard fetches this unconditionally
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

describe("RunsScreen — page states (design.md §2.1)", () => {
  describe("segments (R17-N3)", () => {
    const board = () =>
      listRunsFilteredMock.mockResolvedValue({
        runs: [
          run({ id: "a", task: "Agent one", shape: "agent_task" }),
          run({ id: "e", task: "Env one", shape: "environment", agent: "" }),
          run({ id: "p", task: "App one", shape: "application", agent: "" }),
          run({ id: "s", task: "Svc one", shape: "application", agent: "", service: { restart: "on_failure" } }),
        ],
        truncated: false,
        hiddenOlder: 0,
        hiddenKilled: 0,
      });

    it("counts each segment, and a pick shows only that segment's runs", async () => {
      board();
      renderScreen();
      await screen.findByText("Agent one");
      const group = screen.getByRole("group", { name: "Run shape" });
      for (const label of ["All", "Agent tasks", "Environments", "Apps & scripts", "Services"]) {
        expect(within(group).getByRole("button", { name: new RegExp(`^${label} \\d$`) })).toBeTruthy();
      }
      expect(within(group).getByRole("button", { name: "All 4" })).toBeTruthy();
      fireEvent.click(within(group).getByRole("button", { name: "Environments 1" }));
      await screen.findByText("Env one");
      expect(screen.queryByText("Agent one")).toBeNull();
      expect(screen.queryByText("Svc one")).toBeNull();
    });

    it("marks the picked segment with a tint and teal text, not a solid fill", async () => {
      board();
      renderScreen();
      await screen.findByText("Agent one");
      const group = screen.getByRole("group", { name: "Run shape" });
      fireEvent.click(within(group).getByRole("button", { name: "Environments 1" }));
      const picked = within(group).getByRole("button", { name: "Environments 1" });
      expect(picked).toHaveAttribute("aria-pressed", "true");
      expect(picked).toHaveClass("bg-primary/10", "text-primary");
      expect(picked).not.toHaveClass("bg-primary");
      expect(within(group).getByRole("button", { name: "All 4" })).not.toHaveClass("bg-primary/10");
    });

    it("Services with no service reads the approved sentence", async () => {
      listRunsFilteredMock.mockResolvedValue({ runs: [run({ shape: "agent_task" })], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
      renderScreen();
      await screen.findByText("Fix flaky auth tests");
      fireEvent.click(screen.getByRole("button", { name: "Services 0" }));
      await screen.findByText("No services yet. Start one with Keep it running on an Automation / script run.");
      // An older daemon ignores the service filter and returns every shape: the chip counts the rows the list shows.
      expect(screen.getByRole("button", { name: "Services 0" })).toBeTruthy();
    });

    it.each([
      ["Agent tasks", "environment", "No agent tasks yet. Start one with New run and choose Agent task."],
      ["Environments", "agent_task", "No environments yet. Start one with New run and choose Environment."],
      ["Apps & scripts", "agent_task", "No apps or scripts yet. Start one with New run and choose Application sandbox."],
    ] as const)("%s with none reads a how-to-start line", async (label, otherShape, sentence) => {
      listRunsFilteredMock.mockResolvedValue({ runs: [run({ shape: otherShape })], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
      renderScreen();
      await screen.findByText("Fix flaky auth tests");
      fireEvent.click(screen.getByRole("button", { name: `${label} 0` }));
      await screen.findByText(sentence);
      expect(screen.queryByText("No runs match these filters")).not.toBeInTheDocument();
    });

    describe("Services segment is read server-side", () => {
      const tasks = Array.from({ length: 1000 }, (_, i) => run({ id: `t${i}`, task: `Task ${i}`, shape: "agent_task" }));
      const oldService = run({ id: "old-svc", task: "Old service", shape: "application", agent: "", service: { restart: "on_failure" } });
      // The server keeps only service runs when asked, before it pages: 1000 newer tasks never crowd the service out.
      const serverSide = (hidden = { hiddenOlder: 0, hiddenKilled: 0 }) =>
        listRunsFilteredMock.mockImplementation((f: { service?: boolean }) =>
          Promise.resolve(
            f.service
              ? { runs: [oldService], truncated: false, countsRead: true, ...hidden }
              : { runs: tasks, truncated: true, hiddenOlder: 0, hiddenKilled: 0 },
          ),
        );

      it("asks for service runs only, so one old service behind 1000 tasks is listed", async () => {
        serverSide();
        renderScreen(undefined, "/runs?segment=services");
        await screen.findByText("Old service");
        expect(listRunsFilteredMock).toHaveBeenCalledWith(expect.objectContaining({ service: true }));
        expect(screen.queryByText(/No services yet/)).toBeNull();
        expect(screen.getByRole("button", { name: "Services 1" })).toBeTruthy();
      });

      it("finds the old service under a workspace filter, and the header keeps the plain page's total", async () => {
        serverSide({ hiddenOlder: 3, hiddenKilled: 2 });
        renderScreen(undefined, "/runs?segment=services&workspace=acme%2Fwidgets");
        await screen.findByText("Old service");
        expect(listRunsFilteredMock).toHaveBeenCalledWith(expect.objectContaining({ service: true, workspace: "acme/widgets" }));
        expect(screen.queryByText("No runs match these filters")).toBeNull();
        // 1000 plain rows, cut short, no plain hidden runs: the service page's hidden counts and flag are not mixed in
        expect(screen.getByText("Your runs · 1000+")).toBeInTheDocument();
      });

      it("finds the old service when older runs are hidden", async () => {
        serverSide({ hiddenOlder: 7, hiddenKilled: 2 });
        renderScreen(undefined, "/runs?segment=services");
        await screen.findByText("Old service");
        expect(screen.queryByText("No runs match these filters")).toBeNull();
        // The hidden counts under the rows are the service page's (the plain page here hides nothing).
        expect(screen.getByText(/7 older runs and 2 killed runs are hidden\./)).toBeInTheDocument();
      });

      describe("under a status, search or owner filter", () => {
        // The server applies each filter it is sent: this mock does the same, so a filter the console drops shows.
        const pool = [
          run({ id: "s-run", task: "Old service", state: "RUNNING", created_by: "me", repo: "acme/widgets", shape: "application", agent: "", service: { restart: "on_failure" } }),
          run({ id: "s-fail", task: "Other failing", state: "FAILED", created_by: "alice", repo: "acme/widgets", shape: "application", agent: "", service: { restart: "on_failure" } }),
        ];
        const filtered = () =>
          listRunsFilteredMock.mockImplementation((f: { service?: boolean; status?: string; q?: string; owner?: string }) => {
            if (!f.service) return Promise.resolve({ runs: tasks, truncated: true, hiddenOlder: 0, hiddenKilled: 0 });
            const rows = pool.filter(
              (r) =>
                (!f.status || (f.status === "failed" ? r.state === "FAILED" : r.state === "RUNNING")) &&
                (!f.q || r.task.toLowerCase().includes(f.q.toLowerCase())) &&
                (!f.owner || r.created_by === "me"),
            );
            return Promise.resolve({ runs: rows, truncated: false, hiddenOlder: 3, hiddenKilled: 0, countsRead: true });
          });

        it("status: sends status=failed with the service request and lists only the failed service", async () => {
          filtered();
          renderScreen(undefined, "/runs?segment=services&status=failed");
          await screen.findByText("Other failing");
          expect(listRunsFilteredMock).toHaveBeenCalledWith(expect.objectContaining({ service: true, status: "failed" }));
          expect(screen.queryByText("Old service")).toBeNull();
        });

        it("search: sends q with the service request and lists only the match", async () => {
          filtered();
          renderScreen(undefined, "/runs?segment=services&q=old");
          await screen.findByText("Old service");
          expect(listRunsFilteredMock).toHaveBeenCalledWith(expect.objectContaining({ service: true, q: "old" }));
          expect(screen.queryByText("Other failing")).toBeNull();
        });

        it("owner: the Admin view's Mine sends owner=me with the service request and lists only one's own", async () => {
          filtered();
          renderScreen(undefined, "/admin/runs?segment=services&owner=me");
          await screen.findByText("Old service");
          expect(listRunsFilteredMock).toHaveBeenCalledWith(expect.objectContaining({ service: true, owner: "me", view: "admin" }));
          expect(screen.queryByText("Other failing")).toBeNull();
        });
      });

      it("the Workspace control lists the service page's workspaces, and picking one asks for it", async () => {
        const inB = run({ id: "svc-b", task: "Service in B", shape: "application", agent: "", repo: "acme/b", service: { restart: "on_failure" } });
        listRunsFilteredMock.mockImplementation((f: { service?: boolean; workspace?: string }) =>
          Promise.resolve(
            f.service
              ? { runs: !f.workspace || f.workspace === "acme/b" ? [inB] : [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }
              : { runs: tasks, truncated: true, hiddenOlder: 0, hiddenKilled: 0 },
          ),
        );
        renderScreen(undefined, "/runs?segment=services");
        await screen.findByText("Service in B");
        fireEvent.click(within(await screen.findByRole("search")).getByRole("combobox", { name: "Workspace" }));
        fireEvent.click(await screen.findByRole("option", { name: "acme/b" }));
        await waitFor(() =>
          expect(listRunsFilteredMock).toHaveBeenLastCalledWith(expect.objectContaining({ service: true, workspace: "acme/b" })),
        );
        await screen.findByText("Service in B");
      });

      it("the plain page's counts read at least N on a cut-short page, and Services is exact once picked", async () => {
        serverSide();
        renderScreen();
        await screen.findByText("Task 0");
        expect(screen.getByRole("button", { name: "Services 0+" })).toBeTruthy();
        fireEvent.click(screen.getByRole("button", { name: "Services 0+" }));
        await screen.findByText("Old service");
        expect(screen.getByRole("button", { name: "Services 1" })).toBeTruthy();
      });

      it("another segment cut short under a filter or hidden runs still says none so far", async () => {
        listRunsFilteredMock.mockResolvedValue({ runs: tasks, truncated: true, hiddenOlder: 4, hiddenKilled: 0, countsRead: true });
        renderScreen(undefined, "/runs?segment=environments&status=failed");
        await screen.findByText("None in the newest 1000 runs");
        expect(screen.queryByText("No runs match these filters")).toBeNull();
      });

      it("does not send the service filter on any other segment", async () => {
        serverSide();
        renderScreen();
        await screen.findByText("Task 0");
        for (const call of listRunsFilteredMock.mock.calls) expect(call[0].service).toBeUndefined();
      });

      it("a poll replaces the page: no stale tail is kept", async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true });
        try {
          const newer = run({ id: "new-svc", task: "Newer service", shape: "application", agent: "", service: { restart: "on_failure" } });
          listRunsFilteredMock
            .mockResolvedValueOnce({ runs: tasks, truncated: true, hiddenOlder: 0, hiddenKilled: 0 })
            .mockResolvedValueOnce({ runs: [oldService], truncated: false, hiddenOlder: 0, hiddenKilled: 0 })
            .mockResolvedValue({ runs: [newer], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
          renderScreen(undefined, "/runs?segment=services");
          await screen.findByText("Old service");
          await act(async () => {
            await vi.advanceTimersByTimeAsync(3500);
          });
          await screen.findByText("Newer service");
          expect(screen.queryByText("Old service")).toBeNull();
        } finally {
          vi.useRealTimers();
        }
      });

      it("another segment cut short by a full first page says none so far, not none yet", async () => {
        listRunsFilteredMock.mockResolvedValue({ runs: tasks, truncated: true, hiddenOlder: 0, hiddenKilled: 0 });
        renderScreen(undefined, "/runs?segment=environments");
        await screen.findByText("None in the newest 1000 runs");
        expect(screen.queryByText(/No environments yet/)).toBeNull();
      });
    });

    it("a segment with no run under another active filter reads as no match, not as no services", async () => {
      listRunsFilteredMock.mockResolvedValue({ runs: [run({ shape: "agent_task" })], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
      renderScreen(undefined, "/runs?segment=services&status=failed");
      await screen.findByText("No runs match these filters");
    });
  });
});
