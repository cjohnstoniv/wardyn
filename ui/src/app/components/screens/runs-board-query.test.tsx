/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Runs board reads through TanStack Query, one key per filter, per navigation and per Retry: each of those reads
// whole, no read begun before it answers for it, a failed poll keeps the board, and the header keeps the last count.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, useNavigate } from "react-router-dom";
import type { AgentRun } from "../../lib/types";
import type { RunsListFilteredResult } from "../../lib/api/runs";

const listRunsFilteredMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    listRunsFiltered: (...a: unknown[]) => listRunsFilteredMock(...a),
    getAdminProxyWindow: vi.fn().mockResolvedValue({ release: "", window: [], outside: [] }),
    getAdminRunCapacity: vi.fn().mockReturnValue(new Promise(() => {})),
  },
}));
const getSetupStatusMock = vi.fn();
vi.mock("../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));
vi.mock("../../lib/use-workspace-list", () => ({
  useWorkspaceList: () => ({ workspaces: [], loading: false, error: false, reload: vi.fn() }),
}));

import { RunsScreen } from "./runs";
import { baseStatus } from "../../lib/test-fixtures";
import { makeRun } from "../../../test/factories";
import { queryClient } from "../../lib/query-client";

const run = (id: string, task: string): AgentRun => makeRun({
  id,
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task,
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
});
const answer = (runs: AgentRun[], over: Partial<RunsListFilteredResult> = {}): RunsListFilteredResult => ({
  runs,
  truncated: false,
  hiddenOlder: 0,
  hiddenKilled: 0,
  countsRead: true,
  ...over,
});
function deferred<T>(): { promise: Promise<T>; resolve: (v: T) => void; reject: (e: unknown) => void } {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function Go({ to, label }: { to: string; label: string }) {
  const nav = useNavigate();
  return <button onClick={() => nav(to)}>{label}</button>;
}
function renderBoard() {
  return render(
    <MemoryRouter initialEntries={["/runs"]}>
      <RunsScreen />
      <Go to="/runs" label="go runs" />
      <Go to="/runs?status=ended" label="go ended" />
    </MemoryRouter>,
  );
}

const sent = (i: number) => listRunsFilteredMock.mock.calls[i][0] as { skipCounts?: boolean; endedAfter?: string; status?: string };
const advance = (ms: number) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });

beforeEach(() => {
  listRunsFilteredMock.mockReset();
  getSetupStatusMock.mockReset();
  getSetupStatusMock.mockResolvedValue(baseStatus({ has_runs: true }));
});
afterEach(() => vi.useRealTimers());

describe("RunsScreen — the board's reads", () => {
  it("a navigation to /runs with the same filters reads whole, shows the rows skeleton, then the new board", async () => {
    listRunsFilteredMock.mockResolvedValue(answer([run("r1", "First board")]));
    renderBoard();
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
    const gate = deferred<RunsListFilteredResult>();
    listRunsFilteredMock.mockReturnValueOnce(gate.promise);
    const before = listRunsFilteredMock.mock.calls.length;
    fireEvent.click(screen.getByText("go runs"));
    expect(listRunsFilteredMock.mock.calls.length).toBe(before + 1);
    expect(sent(before).skipCounts).toBe(false);
    expect(sent(before).endedAfter).toBeUndefined();
    expect(screen.getByLabelText("Loading runs")).toBeInTheDocument();
    expect(screen.getByLabelText("Search runs")).toBeInTheDocument();
    await act(async () => gate.resolve(answer([run("r2", "Second board")])));
    expect((await screen.findAllByText("Second board")).length).toBeGreaterThan(0);
    expect(screen.queryAllByText("First board")).toHaveLength(0);
  });

  it("a filter change reads once", async () => {
    listRunsFilteredMock.mockResolvedValue(answer([run("r1", "First board")]));
    renderBoard();
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
    const before = listRunsFilteredMock.mock.calls.length;
    fireEvent.click(screen.getByText("go ended"));
    await waitFor(() => expect(screen.queryByLabelText("Loading runs")).not.toBeInTheDocument());
    expect(listRunsFilteredMock.mock.calls.length).toBe(before + 1);
    expect(sent(before).status).toBe("ended");
  });

  it("a failed poll keeps the board and says nothing", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    listRunsFilteredMock.mockResolvedValueOnce(answer([run("r1", "First board")])).mockRejectedValue(new Error("boom"));
    renderBoard();
    await advance(0);
    expect(screen.getAllByText("First board").length).toBeGreaterThan(0);
    await advance(3500);
    expect(listRunsFilteredMock.mock.calls.length).toBeGreaterThan(1);
    expect(screen.getAllByText("First board").length).toBeGreaterThan(0);
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it("a failed first read shows the error, and Retry reads whole again and shows the board", async () => {
    listRunsFilteredMock.mockRejectedValueOnce(new Error("boom")).mockResolvedValue(answer([run("r1", "First board")]));
    renderBoard();
    expect(await screen.findByText("Wardyn isn't answering. Try again.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(screen.getByLabelText("Loading runs")).toBeInTheDocument();
    expect(listRunsFilteredMock.mock.calls.length).toBe(2);
    expect(sent(1).skipCounts).toBe(false);
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
  });

  it("the header keeps the last unfiltered count while a filtered read is out, and after it fails", async () => {
    listRunsFilteredMock.mockResolvedValueOnce(
      answer([run("r1", "One"), run("r2", "Two"), run("r3", "Three")], { hiddenOlder: 4, hiddenKilled: 1 }),
    );
    renderBoard();
    expect(await screen.findByText("Your runs · 8")).toBeInTheDocument();
    const gate = deferred<RunsListFilteredResult>();
    listRunsFilteredMock.mockReturnValueOnce(gate.promise);
    fireEvent.click(screen.getByText("go ended"));
    expect(screen.getByText("Your runs · 8")).toBeInTheDocument();
    await act(async () => gate.reject(new Error("boom")));
    expect(await screen.findByText("Wardyn isn't answering. Try again.")).toBeInTheDocument();
    expect(screen.getByText("Your runs · 8")).toBeInTheDocument();
  });

  it("a poll's answer that comes back after a navigation never shows", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const late = deferred<RunsListFilteredResult>();
    listRunsFilteredMock
      .mockResolvedValueOnce(answer([run("r1", "First board")]))
      .mockReturnValueOnce(late.promise)
      .mockResolvedValue(answer([run("r2", "Second board")]));
    renderBoard();
    await advance(0);
    await advance(3500);
    expect(listRunsFilteredMock.mock.calls.length).toBe(2);
    fireEvent.click(screen.getByText("go runs"));
    await advance(0);
    expect(screen.getAllByText("Second board").length).toBeGreaterThan(0);
    await act(async () => late.resolve(answer([run("r9", "Late poll")])));
    expect(screen.queryAllByText("Late poll")).toHaveLength(0);
    expect(screen.getAllByText("Second board").length).toBeGreaterThan(0);
  });

  it("a poll between full reads skips the counts and keeps the last ones", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    listRunsFilteredMock.mockImplementation((f: { skipCounts?: boolean }) =>
      Promise.resolve(
        f.skipCounts
          ? answer([run("r1", "First board")], { countsRead: false })
          : answer([run("r1", "First board")], { hiddenOlder: 4 }),
      ),
    );
    renderBoard();
    await advance(0);
    expect(screen.getByText(/4 older runs are hidden/)).toBeInTheDocument();
    expect(sent(0).skipCounts).toBe(false);
    await advance(3500);
    expect(sent(1).skipCounts).toBe(true);
    expect(screen.getByText(/4 older runs are hidden/)).toBeInTheDocument();
  });

  it("a Services poll between full reads keeps the older service the delta left out", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const service = (id: string, task: string, endedSecondsAgo?: number): AgentRun =>
      makeRun({
        ...run(id, task),
        shape: "application",
        agent: "",
        service: { restart: "on_failure" },
        ...(endedSecondsAgo === undefined ? {} : { state: "COMPLETED" as const, ended_at: new Date(Date.now() - endedSecondsAgo * 1000).toISOString() }),
      });
    const liveService = service("s-live", "Live service");
    const newService = service("s-new", "Newly ended service", 5);
    const oldService = service("s-old", "Older ended service", 600);
    listRunsFilteredMock.mockImplementation((f: { service?: boolean; endedAfter?: string }) =>
      Promise.resolve(
        !f.service
          ? answer([run("r1", "Plain run")])
          : f.endedAfter
            ? answer([liveService, newService], { endedAfter: f.endedAfter, countsRead: false })
            : answer([liveService, newService, oldService]),
      ),
    );
    render(
      <MemoryRouter initialEntries={["/runs?segment=services"]}>
        <RunsScreen />
      </MemoryRouter>,
    );
    await advance(0);
    expect(screen.getAllByText("Older ended service").length).toBeGreaterThan(0);
    await advance(3500);
    const servicePolls = listRunsFilteredMock.mock.calls.map((c) => c[0] as { service?: boolean; endedAfter?: string }).filter((f) => f.service && f.endedAfter);
    expect(servicePolls.length).toBeGreaterThan(0);
    expect(screen.getAllByText("Older ended service").length).toBeGreaterThan(0);
  });

  it("a remount right after an unmount shows the skeleton", async () => {
    listRunsFilteredMock.mockResolvedValue(answer([run("r1", "First board")]));
    const first = renderBoard();
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
    first.unmount();
    const gate = deferred<RunsListFilteredResult>();
    listRunsFilteredMock.mockReturnValueOnce(gate.promise);
    renderBoard();
    expect(screen.getByLabelText("Loading runs")).toBeInTheDocument();
    await act(async () => gate.resolve(answer([run("r1", "First board")])));
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
  });

  it("three navigations leave one board key in the cache", async () => {
    listRunsFilteredMock.mockResolvedValue(answer([run("r1", "First board")]));
    renderBoard();
    expect((await screen.findAllByText("First board")).length).toBeGreaterThan(0);
    for (let i = 0; i < 3; i++) {
      fireEvent.click(screen.getByText("go runs"));
      await waitFor(() => expect(screen.queryByLabelText("Loading runs")).not.toBeInTheDocument());
    }
    expect(listRunsFilteredMock.mock.calls.length).toBeGreaterThanOrEqual(4);
    expect(queryClient.getQueryCache().findAll({ queryKey: ["runs", "board"] })).toHaveLength(1);
  });
});
