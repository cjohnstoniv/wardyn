/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import type { AgentRun, SetupStatus } from "../../lib/types";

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
import { CC_META } from "../wardyn/cc-meta";
import { baseStatus } from "../../lib/test-fixtures";
import { STATES } from "../wardyn/states";
import { HttpError } from "../../lib/api/core";
import { RUNS_INCLUDE_KILLED, RUNS_SECTION } from "../wardyn/copy/runs-landing";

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

function pending<T>(): { promise: Promise<T>; resolve: (v: T) => void } {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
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
  it("loading: an aria-busy skeleton renders before the fetch settles", async () => {
    const gate = pending<{ runs: AgentRun[]; truncated: boolean; hiddenOlder: number; hiddenKilled: number }>();
    listRunsFilteredMock.mockReturnValue(gate.promise);
    renderScreen();
    expect(screen.getByLabelText("Loading runs")).toBeInTheDocument();
    gate.resolve({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    await waitFor(() => expect(screen.queryByLabelText("Loading runs")).not.toBeInTheDocument());
  });

  it("asks for the workspace list on mount and names a run on a named workspace, not 'no repo'", async () => {
    workspaceHook.workspaces = [{ id: "w1", name: "fix-login" }];
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ repo: "", workspace_path: "", workspace_ids: ["w1"] })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    const row = await screen.findByTestId("run-row");
    expect(row).toHaveTextContent("fix-login");
    expect(row).not.toHaveTextContent("Ephemeral scratch");
    expect(workspaceHook.reload).toHaveBeenCalled();
  });

  it("a read the server worded shows its sentence, not the default line", async () => {
    listRunsFilteredMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
    renderScreen();
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("error, then Retry recovers", async () => {
    listRunsFilteredMock.mockRejectedValueOnce(new Error("boom"));
    renderScreen();
    await screen.findByText("Wardyn isn't answering. Try again.");
    listRunsFilteredMock.mockResolvedValueOnce({
      runs: [run()],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await screen.findByText("Fix flaky auth tests");
  });

  it("a full page with more behind it says so, and the User view's count carries a +", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [run()], truncated: true, hiddenOlder: 0, hiddenKilled: 0 });
    renderScreen("user");
    expect(await screen.findByText("Showing the newest 1000 runs. Narrow the filters to see the rest.")).toBeInTheDocument();
    expect(screen.getByText("Your runs · 1+")).toBeInTheDocument();
  });

  it("sits in the shared list column (#3058), not a page of its own width", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    renderScreen("user");
    const title = await screen.findByRole("heading", { level: 1, name: "Runs" });
    expect(title.closest("[data-page-width]")).toHaveAttribute("data-page-width", "list");
  });

  it("a page that is not truncated carries no such note", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    renderScreen("user");
    await screen.findByText("Fix flaky auth tests");
    expect(screen.queryByText(/Showing the newest/)).not.toBeInTheDocument();
  });

  it("first run, User view (member): the composer plus the member empty state", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: false }));
    renderScreen("user");
    await screen.findByText("Runs you launch appear here");
    expect(screen.getByRole("form", { name: "Start a run" })).toBeInTheDocument();
  });

  // The shell's Re-check re-reads /setup/status for the app; the page must follow that answer, not keep its own.
  it("first run, admin: follows the shell's setup status when a Re-check changes it", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: false }));
    const noBarrier = baseStatus({ has_runs: false, runner: { driver: "none", confinement_classes: [] } });
    const withBarrier = baseStatus({ has_runs: false, runner: { driver: "docker", confinement_classes: ["CC2"] } });
    const tree = (status: SetupStatus) => (
      <MemoryRouter initialEntries={["/runs"]}>
        <ModelAccessProvider status={status} onRefresh={() => {}}>
          <RoleProvider role="admin">
            <RunsScreen />
          </RoleProvider>
        </ModelAccessProvider>
      </MemoryRouter>
    );
    const { rerender } = render(tree(noBarrier));
    await screen.findByText("No runs yet");
    expect(screen.queryByText(CC_META.CC2.label)).not.toBeInTheDocument();
    rerender(tree(withBarrier));
    expect(await screen.findByText(CC_META.CC2.label, { exact: false })).toBeInTheDocument();
    // The page took the shell's answer, so it never asked for a second one.
    expect(getSetupStatusMock).not.toHaveBeenCalled();
  });

  // A failed status read stands in a made-up status with no classes and no provider. Literals on purpose, so no
  // sentence can drift.
  it("first run, admin: a failed setup status read says the barrier and the model provider couldn't be checked", async () => {
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ unreachable: true, has_runs: false, runner: { driver: "none", confinement_classes: [] } }),
    );
    renderScreen("admin");
    await screen.findByText("No runs yet");
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalled());
    expect(await screen.findAllByText("Couldn't check.")).toHaveLength(2);
    expect(screen.queryByText("None available on this host.")).not.toBeInTheDocument();
    expect(screen.queryByText(/Not connected — agent runs need one\./)).not.toBeInTheDocument();
  });

  it("first run, Admin view: the inline empty state, no composer", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: false }));
    renderScreen(undefined, "/admin/runs");
    await screen.findByText("No runs yet");
    expect(screen.queryByRole("form", { name: "Start a run" })).not.toBeInTheDocument();
  });

  it("Admin view: a decision this admin can make sits under Needs you, with the R6 row's held count", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ id: "d1", task: "Held for me", attention: { kind: "approval", by: "you", pending: 1 } })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen(undefined, "/admin/runs");
    expect(await screen.findByRole("heading", { name: "Needs you" })).toBeInTheDocument();
    const row = screen.getByText("Held for me").closest('[data-testid="run-row"]') as HTMLElement;
    expect(within(row).getByText("Needs you")).toBeInTheDocument();
    expect(within(row).getByText("1 held")).toBeInTheDocument();
  });

  it.each(["/runs", "/runs?group=title"])("User view %s: a sponsored run waiting on its owner has a section of its own", async (path) => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ id: "s1", task: "Sponsored job", created_by: "service:ci", attention: { kind: "lost", by: "owner", pending: 0 } })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen(undefined, path);
    expect(await screen.findByRole("heading", { name: "Waiting on the owner" })).toBeInTheDocument();
    const row = screen.getByText("Sponsored job").closest('[data-testid="run-row"]') as HTMLElement;
    expect(within(row).queryByRole("button", { name: "Revive" })).toBeNull();
  });

  it("all quiet: nothing needs you and nothing is running, Ended sections still show", async () => {
    // has_runs=true with a truly empty AND nothing-hidden window can't occur in
    // real data (a run is always either live or accounted for by a hidden
    // count) — a completed-today run is the realistic "quiet" fixture: no
    // decide/running rows, but the Ended today section still renders below
    // the dashed line, exactly as design.md's own "then Ended sections" says.
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ id: "e1", task: "Finished earlier", state: "COMPLETED", ended_at: new Date().toISOString() })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    await screen.findByText("Nothing needs you and nothing is running.");
    expect(screen.getByText("Finished earlier")).toBeInTheDocument();
  });

  it("populated: every row kind renders its own status word (design.md §2.2)", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [
        run({ id: "d1", task: "Needs a look", attention: { kind: "approval", by: "you", pending: 1 } }),
        run({ id: "r1", task: "Still running", state: "RUNNING" }),
        run({
          id: "e1",
          task: "All done",
          state: "COMPLETED",
          ended_at: new Date().toISOString(),
        }),
      ],
      truncated: false,
      // Mirrors the mock's own worked example (13 shown rows + 4
      // older + 1 killed = "Your runs · 18") — here 3 shown + 4 + 1 = 8.
      hiddenOlder: 4,
      hiddenKilled: 1,
      countsRead: true,
    });
    renderScreen();
    await screen.findByText("Needs a look");
    // "Your runs · N" counts every run the caller owns, before
    // filters/ageing — the shown rows plus the two hidden counts, not just
    // runsList.length (home-runs-1197-packet.html:672, design §2.1).
    expect(screen.getByText("Your runs · 8")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Needs you" })).toBeInTheDocument();
    expect(screen.getByText("1 decision needs you")).toBeInTheDocument();
    expect(screen.getByText("Still running")).toBeInTheDocument();
    expect(screen.getAllByText("Running", { exact: true }).length).toBeGreaterThan(0);
    expect(screen.getByText("All done")).toBeInTheDocument();
    expect(screen.getByText("Completed", { exact: true })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /Needs you/ })).toBeInTheDocument();

    // the design's fixed section order (H-1/H-6) — Needs you,
    // then Running, then Ended today — as a DOM-order assertion, not just
    // "each one exists somewhere". The reviewer's swap mutation
    // (runs.tsx: Needs/Running lines) survived every existing test because
    // none checked order.
    const headings = screen.getAllByRole("heading").map((h) => h.textContent);
    const needsIdx = headings.findIndex((t) => t?.includes("Needs you"));
    const runningIdx = headings.findIndex((t) => t === "Active");
    const endedIdx = headings.findIndex((t) => t?.includes("Ended today"));
    expect(needsIdx).toBeGreaterThanOrEqual(0);
    // #3039: the section holds Starting and Queued rows too, so it is "Active", not "Running".
    expect(headings).toContain("Active");
    expect(headings).not.toContain("Running");
    expect(needsIdx).toBeLessThan(runningIdx);
    expect(runningIdx).toBeLessThan(endedIdx);
  });

  it("a lease-ended row shows the square glyph and reads 'ended … · ran …', not 'started …'", async () => {
    // Ended within today's calendar day at any local clock time, so the row
    // lands in "Ended today" even in the first half hour after midnight.
    const midnight = new Date();
    midnight.setHours(0, 0, 0, 0);
    const lostMs = Math.max(Date.now() - 1800_000, midnight.getTime() + 1000);
    const startedAt = new Date(lostMs - 1800_000).toISOString();
    const lostAt = new Date(lostMs).toISOString();
    listRunsFilteredMock.mockResolvedValue({
      runs: [
        run({
          id: "lost1",
          task: "Lease ended mid-flight",
          state: "RUNNING",
          created_at: startedAt,
          lost_reason: "ended",
          lost_at: lostAt,
        }),
      ],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    await screen.findByText("Lease ended mid-flight");
    expect(screen.getByText("Ended at its end time")).toBeInTheDocument();
    // `ended_at` is absent on a lease-ended run — lost_at stands in
    // for it, or the meta line falls back to "started …" like a live run.
    expect(screen.getByTitle(/^acme\/widgets · ended .* · ran /)).toBeInTheDocument();
    expect(screen.queryByTitle(/started/)).toBeNull();
  });

  it("the ageing note hides a 2-day-old killed run, and Include killed shows it", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ id: "r1", state: "RUNNING" })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 1,
      countsRead: true,
    });
    renderScreen();
    await screen.findByText(/1 killed run is hidden/);
    listRunsFilteredMock.mockResolvedValue({
      runs: [
        run({ id: "r1", state: "RUNNING" }),
        run({ id: "k1", task: "Killed 2 days ago", state: "KILLED", ended_at: new Date().toISOString() }),
      ],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    fireEvent.click(screen.getByRole("button", { name: RUNS_INCLUDE_KILLED }));
    await screen.findByText("Killed 2 days ago");
    await waitFor(() =>
      expect(listRunsFilteredMock).toHaveBeenLastCalledWith(expect.objectContaining({ includeKilled: true })),
    );
  });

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
        // Opened on a filter, no unfiltered read has given a total.
        expect(screen.getByText("Your runs")).toBeInTheDocument();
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

  it("no match, then Clear restores the default filters", async () => {
    // The mock stands in for the server's own q= filtering (runs-api-filters
    // is what pins the real thing): populated with the default (no q), empty
    // once a query param is present — exactly the server behaviour a search
    // that matches nothing produces.
    listRunsFilteredMock.mockImplementation((f: { q?: string }) =>
      Promise.resolve(
        f.q
          ? { runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }
          : { runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 },
      ),
    );
    renderScreen();
    await screen.findByText("Fix flaky auth tests");
    const search = await screen.findByLabelText("Search runs");
    fireEvent.change(search, { target: { value: "zzz-no-match" } });
    await screen.findByText("No runs match these filters");
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    await screen.findByText("Fix flaky auth tests");
  });

  it("'Your runs · N' stays the total while a search narrows the rows (#2552)", async () => {
    listRunsFilteredMock.mockImplementation((f: { q?: string }) =>
      Promise.resolve(
        f.q
          ? { runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }
          : { runs: [run(), run({ id: "run-2" }), run({ id: "run-3" })], truncated: false, hiddenOlder: 4, hiddenKilled: 1, countsRead: true },
      ),
    );
    renderScreen();
    await screen.findByText("Your runs · 8");
    fireEvent.change(await screen.findByLabelText("Search runs"), { target: { value: "auth" } });
    await waitFor(() => expect(listRunsFilteredMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "auth" })));
    await waitFor(() => expect(screen.queryByLabelText("Loading runs")).not.toBeInTheDocument());
    expect(screen.getByText("Your runs · 8")).toBeInTheDocument();
  });

  it("a refused search can be cleared from the error view, and the box holds no more than the server takes", async () => {
    listRunsFilteredMock.mockImplementation((f: { q?: string }) =>
      f.q ? Promise.reject(new Error("q is too long")) : Promise.resolve({ runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }),
    );
    renderScreen("user", `/runs?q=${"a".repeat(401)}`);
    fireEvent.click(await screen.findByRole("button", { name: "Clear filters" }, { timeout: 5000 }));
    await screen.findByText("Fix flaky auth tests");
    const search = screen.getByLabelText("Search runs");
    fireEvent.change(search, { target: { value: "é".repeat(300) } });
    await waitFor(() => expect(listRunsFilteredMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "é".repeat(200) })));
  });

  it("opened on a filter, the header gives no total until it knows one", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    renderScreen("user", "/runs?status=failed");
    await screen.findByText("Fix flaky auth tests");
    expect(screen.getByText("Your runs")).toBeInTheDocument();
  });

  it("says older killed runs are hidden when nothing else matches", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 2, countsRead: true });
    renderScreen("user", "/runs?status=killed");
    await screen.findByText("No runs match these filters");
    expect(screen.getByText(/2 killed runs are hidden/)).toBeInTheDocument();
  });

  it("the Workspace filter offers a folder run's path, and the active value even when no row matches (#2544)", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [run({ repo: "", workspace_path: "/home/me/proj" })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen("user", "/runs?workspace=acme%2Fgone");
    const trigger = within(await screen.findByRole("search")).getByRole("combobox", { name: "Workspace" });
    expect(trigger).toHaveTextContent("acme/gone");
    fireEvent.click(trigger);
    expect(await screen.findByRole("option", { name: "/home/me/proj" })).toBeInTheDocument();
    expect(screen.getByRole("option", { name: "acme/gone" })).toBeInTheDocument();
  });

  it("a refetch (search) keeps the filter bar mounted and its input focused — only the rows region shows a skeleton", async () => {
    listRunsFilteredMock.mockResolvedValueOnce({
      runs: [run()],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    await screen.findByText("Fix flaky auth tests");

    const search = screen.getByLabelText("Search runs");
    search.focus();
    expect(search).toHaveFocus();

    const gate = pending<{ runs: AgentRun[]; truncated: boolean; hiddenOlder: number; hiddenKilled: number }>();
    listRunsFilteredMock.mockReturnValueOnce(gate.promise);
    fireEvent.change(search, { target: { value: "a" } });

    // The refetch is in flight — the SAME input (same node) is still here
    // and still focused; the reviewer's evidence for this bug was exactly
    // the opposite (sawSkeleton true, sameNode false, focused false).
    expect(screen.getByLabelText("Search runs")).toBe(search);
    expect(search).toHaveFocus();
    expect(search).toHaveValue("a");
    // The rows region is a skeleton, not the stale rows and not the whole
    // page replaced.
    expect(screen.getByLabelText("Loading runs")).toBeInTheDocument();

    gate.resolve({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    await waitFor(() => expect(screen.queryByLabelText("Loading runs")).not.toBeInTheDocument());
    expect(screen.getByLabelText("Search runs")).toBe(search);
  });

  it("a slower, now-stale response cannot overwrite a newer one", async () => {
    listRunsFilteredMock.mockResolvedValueOnce({
      runs: [run()],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    await screen.findByText("Fix flaky auth tests");
    const search = screen.getByLabelText("Search runs");

    const gateA = pending<{ runs: AgentRun[]; truncated: boolean; hiddenOlder: number; hiddenKilled: number }>();
    listRunsFilteredMock.mockReturnValueOnce(gateA.promise);
    fireEvent.change(search, { target: { value: "a" } });

    const gateB = pending<{ runs: AgentRun[]; truncated: boolean; hiddenOlder: number; hiddenKilled: number }>();
    listRunsFilteredMock.mockReturnValueOnce(gateB.promise);
    fireEvent.change(search, { target: { value: "ab" } });

    // The NEWER request ("ab") settles first.
    gateB.resolve({
      runs: [run({ id: "b", task: "ab result" })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    await screen.findByText("ab result");

    // The OLDER request's response lands late — it must be ignored, not
    // overwrite what "ab" already rendered.
    gateA.resolve({
      runs: [run({ id: "a", task: "a result" })],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.queryByText("a result")).not.toBeInTheDocument();
    expect(screen.getByText("ab result")).toBeInTheDocument();
  });

  it("workspace-detail's 'Start a run' (openNewRun route state) redirects to /runs/new — the REAL RunsScreen, not a stub", async () => {
    function LocationProbe() {
      return <div data-testid="location">{useLocation().pathname}</div>;
    }
    render(
      <MemoryRouter initialEntries={[{ pathname: "/runs", state: { openNewRun: true } }]}>
        <Routes>
          <Route path="/runs" element={<RunsScreen />} />
          <Route path="/runs/new" element={<LocationProbe />} />
        </Routes>
      </MemoryRouter>,
    );
    await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent("/runs/new"));
  });

  it("a stray ?owner=me in the User view still reads as first-run, not no-match", async () => {
    // The User view forces owner=me server-side regardless of the URL, but
    // the CLIENT'S OWN first-run/quiet checks must normalize it away too —
    // otherwise Mine (meaningless here) reads as an active filter and an
    // honestly-empty account shows "No runs match" instead of first-run.
    listRunsFilteredMock.mockResolvedValue({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 0 });
    getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: false }));
    renderScreen("user", "/runs?owner=me");
    await screen.findByText("Runs you launch appear here");
    expect(screen.queryByText("No runs match these filters")).not.toBeInTheDocument();
  });

  it("group-by section ids never collide, even when two titles would slugify the same", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [
        run({ id: "g1", task: "Fix: flaky test", state: "COMPLETED", ended_at: new Date().toISOString() }),
        run({ id: "g2", task: "Fix flaky test", state: "COMPLETED", ended_at: new Date().toISOString() }),
      ],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen(undefined, "/runs?group=title");
    // Each title is its own one-run group, so the section heading and the
    // row's own title link render the SAME text — role, not text, is what
    // tells them apart.
    await screen.findByRole("link", { name: "Fix: flaky test" });
    await screen.findByRole("link", { name: "Fix flaky test" });
    const headingIds = screen.getAllByRole("heading", { level: 2 }).map((h) => h.id);
    expect(headingIds.length).toBe(2);
    expect(new Set(headingIds).size).toBe(headingIds.length);
  });

  it("'Last 7 days' expands on click and is aria-expanded", async () => {
    listRunsFilteredMock.mockResolvedValue({
      runs: [
        run({
          id: "e2",
          task: "From three days ago",
          state: "COMPLETED",
          ended_at: new Date(Date.now() - 3 * 24 * 3600_000).toISOString(),
        }),
      ],
      truncated: false,
      hiddenOlder: 0,
      hiddenKilled: 0,
    });
    renderScreen();
    const toggle = await screen.findByRole("button", { name: /Last 7 days/ });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("From three days ago")).not.toBeInTheDocument();
    fireEvent.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    await screen.findByText("From three days ago");
  });
});

describe("RunsScreen — filters and groups", () => {
  it("offers no reveal of hidden runs under a segment the server did not count alone", async () => {
    listRunsFilteredMock.mockResolvedValue({ runs: [], truncated: false, hiddenOlder: 0, hiddenKilled: 1, countsRead: true });
    renderScreen("user", "/runs?segment=apps");
    await screen.findByText("No runs match these filters");
    expect(screen.queryByText(/killed run/)).not.toBeInTheDocument();
  });

  it("can clear the filters when only the Services read fails", async () => {
    listRunsFilteredMock.mockImplementation((f: { service?: boolean }) =>
      f.service ? Promise.reject(new Error("down")) : Promise.resolve({ runs: [run()], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }),
    );
    renderScreen("user", "/runs?segment=services");
    fireEvent.click(await screen.findByRole("button", { name: "Clear filters" }, { timeout: 5000 }));
    await screen.findByText("Fix flaky auth tests");
  });

  it("moves an unchanged ended run out of today once a later read lands on another day", async () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date(2026, 5, 10, 23, 59, 0));
      const at = new Date().toISOString();
      const ended = run({ state: "COMPLETED", created_at: at, updated_at: at, ended_at: at });
      listRunsFilteredMock.mockImplementation(async () => ({ runs: [{ ...ended }], truncated: false, hiddenOlder: 0, hiddenKilled: 0 }));
      renderScreen("user");
      await act(() => vi.advanceTimersByTimeAsync(100));
      expect(screen.getByRole("heading", { name: RUNS_SECTION.ENDED_TODAY })).toBeInTheDocument();
      await act(() => vi.advanceTimersByTimeAsync(5 * 60_000));
      expect(screen.queryByRole("heading", { name: RUNS_SECTION.ENDED_TODAY })).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });
});

