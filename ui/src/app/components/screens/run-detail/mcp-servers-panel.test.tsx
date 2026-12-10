/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The MCP servers panel: one test for each state, who sees which button, and the Restart and Stop confirms.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { notifyManager } from "@tanstack/react-query";
import { HttpError } from "../../../lib/api/core";
import type { RunMCPServer } from "../../../lib/api/run-mcp";
import { OperatorProvider } from "../../wardyn/operator-context";
import { MCP_CONFIRM, MCP_SERVERS as T } from "../../wardyn/copy/run-detail/mcp-servers";
import { shownState } from "./mcp-servers-panel";

const listMock = vi.fn();
const restartMock = vi.fn();
const stopMock = vi.fn();
vi.mock("../../../lib/api/run-mcp", () => ({
  runMcp: { list: (...a: unknown[]) => listMock(...a), restart: (...a: unknown[]) => restartMock(...a), stop: (...a: unknown[]) => stopMock(...a) },
}));
const getRunMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({ runs: { getRun: (...a: unknown[]) => getRunMock(...a) } }));
const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastError(...a) } }));

import { McpServersPanel } from "./mcp-servers-panel";
import { aheadByHours } from "../../../lib/test-clock";

const row = (key: string, state: string, over: Partial<RunMCPServer> = {}): RunMCPServer => ({
  key, state, restarts: 0, updated_at: aheadByHours(-2), ...over,
});
const ROWS = [
  row("docs-index", "starting"),
  row("docs-search", "ready"),
  row("docs-sync", "restarting", { restarts: 2 }),
  row("docs-lint", "stopped", { restarts: 3, last_cause: "restart_limit" }),
  row("docs-graph", "failed", { restarts: 1, last_cause: "create" }),
];

function show(rows: RunMCPServer[], who: { operator: boolean; securityOperator: boolean; principal?: string }, live = true) {
  listMock.mockResolvedValue(rows);
  render(
    <OperatorProvider {...who}>
      <McpServersPanel runId="run-1" live={live} />
    </OperatorProvider>,
  );
}
const SUPER = { operator: true, securityOperator: true };
const SECURITY = { operator: false, securityOperator: true, principal: "sam" };
const shownWord = (state: string) => shownState(row("x", state)).word;
const rowOf = (key: string) => screen.findByTestId(`mcp-server-row-${key}`);

beforeEach(() => {
  listMock.mockReset();
  restartMock.mockReset();
  stopMock.mockReset();
  getRunMock.mockReset().mockResolvedValue({ created_by: "ana" });
  toastError.mockReset();
});

describe("the state table", () => {
  it.each([
    ["starting", "docs-index", "Starting", undefined],
    ["ready", "docs-search", "Ready", undefined],
    ["restarting", "docs-sync", T.STATE_RESTARTING, undefined],
    ["stopped", "docs-lint", "Stopped", T.LINE_RESTART_LIMIT],
    ["failed", "docs-graph", "Failed", T.LINE_FAILED],
  ])("%s reads as its word, with its line when it has one", async (_state, key, word, line) => {
    show(ROWS, SUPER);
    const r = await rowOf(key);
    expect(within(r).getByText(word)).toBeInTheDocument();
    expect(within(r).getByText(T.WHERE_OWN_SANDBOX)).toBeInTheDocument();
    if (line) expect(within(r).getByText(line)).toBeInTheDocument();
    else expect(within(r).queryByText(/restarts in|not running/)).toBeNull();
  });

  it("says nothing extra for a server a person stopped", async () => {
    show([row("docs-lint", "stopped", { last_cause: "person" })], SUPER);
    expect(within(await rowOf("docs-lint")).queryByText(T.LINE_RESTART_LIMIT)).toBeNull();
  });

  it("renders nothing for a run with no server in a sandbox of its own", async () => {
    show([], SUPER);
    await waitFor(() => expect(listMock).toHaveBeenCalled());
    expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
  });
});

describe("the size", () => {
  it("shows a server's size from the cpu and memory the route serves, and nothing when it serves none", async () => {
    show([row("docs-search", "ready", { cpu_millis: 500, memory_mib: 512 }), row("docs-sync", "ready")], SUPER);
    expect(within(await rowOf("docs-search")).getByText("0.5 CPU, 512 MiB")).toBeTruthy();
    expect(within(await rowOf("docs-sync")).queryByText(/CPU/)).toBeNull();
  });
});

describe("who sees which button", () => {
  it("a super admin: Restart on every row, Stop on a running one", async () => {
    show(ROWS, SUPER);
    for (const key of ["docs-index", "docs-search", "docs-sync"]) {
      const r = await rowOf(key);
      expect(within(r).getByRole("button", { name: T.restartLabel(key) })).toHaveTextContent("Restart");
      expect(within(r).getByRole("button", { name: T.stopLabel(key) })).toHaveTextContent("Stop");
    }
    for (const key of ["docs-lint", "docs-graph"]) {
      const r = await rowOf(key);
      expect(within(r).getByRole("button", { name: T.restartLabel(key) })).toBeInTheDocument();
      expect(within(r).queryByRole("button", { name: T.stopLabel(key) })).toBeNull();
    }
  });

  it("a security admin: Stop only, and nothing on a stopped or failed row", async () => {
    show(ROWS, SECURITY);
    const r = await rowOf("docs-search");
    expect(within(r).getByRole("button", { name: T.stopLabel("docs-search") })).toBeInTheDocument();
    expect(within(r).queryByRole("button", { name: /^Restart/ })).toBeNull();
    for (const key of ["docs-lint", "docs-graph"]) expect(within(await rowOf(key)).queryAllByRole("button")).toHaveLength(0);
  });

  it("the run's owner who is no admin: both", async () => {
    getRunMock.mockResolvedValue({ created_by: "ana" });
    show(ROWS, { operator: false, securityOperator: false, principal: "ana" });
    const r = await rowOf("docs-search");
    await waitFor(() => expect(within(r).getByRole("button", { name: T.restartLabel("docs-search") })).toBeInTheDocument());
    expect(within(r).getByRole("button", { name: T.stopLabel("docs-search") })).toBeInTheDocument();
  });

  it("someone else's member: no buttons; an ended run: no buttons", async () => {
    show(ROWS, { operator: false, securityOperator: false, principal: "bob" });
    expect(within(await rowOf("docs-search")).queryAllByRole("button")).toHaveLength(0);
  });

  it("an ended run offers no buttons to anyone", async () => {
    show(ROWS, SUPER, false);
    expect(within(await rowOf("docs-search")).queryAllByRole("button")).toHaveLength(0);
  });
});

describe("Restart and Stop", () => {
  it("Restart confirms first, with its first focus on the confirm button, then shows the list the server answers", async () => {
    show(ROWS, SUPER);
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.restartLabel("docs-search") }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(MCP_CONFIRM.restartTitle("docs-search"))).toBeInTheDocument();
    expect(within(dialog).getByText(MCP_CONFIRM.RESTART_DESCRIPTION)).toBeInTheDocument();
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Restart" })).toHaveFocus());
    expect(restartMock).not.toHaveBeenCalled();
    restartMock.mockResolvedValue([row("docs-search", "restarting", { restarts: 1 })]);
    await user.click(within(dialog).getByRole("button", { name: "Restart" }));
    expect(restartMock).toHaveBeenCalledWith("run-1", "docs-search");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(within(await rowOf("docs-search")).getByText(T.STATE_RESTARTING)).toBeInTheDocument();
    expect(screen.queryByTestId("mcp-server-row-docs-index")).toBeNull();
  });

  it("Cancel sends nothing", async () => {
    show(ROWS, SUPER);
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.stopLabel("docs-search") }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(MCP_CONFIRM.stopTitle("docs-search"))).toBeInTheDocument();
    expect(within(dialog).getByText(MCP_CONFIRM.stopDescription("docs-search"))).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(stopMock).not.toHaveBeenCalled();
  });

  it("a refusal is shown as the server worded it", async () => {
    show(ROWS, SUPER);
    stopMock.mockRejectedValue(new HttpError(409, "The sentence the server serves.", "mcp_sandbox_run_ended"));
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.stopLabel("docs-search") }));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Stop" }));
    await waitFor(() => expect(toastError).toHaveBeenCalledWith("The sentence the server serves."));
  });
});

describe("what a read may no longer show or write", () => {
  const panel = (who: { operator: boolean; securityOperator: boolean; principal?: string }, live: boolean) => (
    <OperatorProvider {...who}>
      <McpServersPanel runId="run-1" live={live} />
    </OperatorProvider>
  );

  it.each([401, 403, 404])("clears every row and any open confirm when a later read is refused with %i while the run stays readable", async (status) => {
    listMock.mockResolvedValueOnce(ROWS);
    const { rerender } = render(panel(SUPER, true));
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.stopLabel("docs-search") }));
    expect(await screen.findByRole("dialog")).toBeTruthy();
    listMock.mockRejectedValueOnce(new HttpError(status, "refused", ""));
    rerender(panel(SUPER, false));
    await waitFor(() => expect(screen.queryByTestId("mcp-servers-panel")).toBeNull());
    expect(screen.queryByText("docs-search")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("keeps the last list when a read fails for any other reason", async () => {
    listMock.mockResolvedValueOnce(ROWS);
    const { rerender } = render(panel(SUPER, true));
    await rowOf("docs-search");
    listMock.mockRejectedValueOnce(new HttpError(500, "down", ""));
    rerender(panel(SUPER, false));
    await waitFor(() => expect(listMock).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId("mcp-server-row-docs-search")).toBeTruthy();
  });

  it("drops a read that began before a confirmed Stop, even when it lands after the Stop's answer", async () => {
    listMock.mockResolvedValueOnce(ROWS);
    const { rerender } = render(panel(SUPER, true));
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.stopLabel("docs-search") }));
    let answerStop!: (rows: RunMCPServer[]) => void;
    stopMock.mockReturnValue(new Promise<RunMCPServer[]>((r) => (answerStop = r)));
    let answerRead!: (rows: RunMCPServer[]) => void;
    listMock.mockReturnValueOnce(new Promise<RunMCPServer[]>((r) => (answerRead = r)));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Stop" }));
    rerender(panel(SUPER, false));
    await waitFor(() => expect(listMock).toHaveBeenCalledTimes(2));
    const stopped = ROWS.map((r) => (r.key === "docs-search" ? row("docs-search", "stopped") : r));
    answerStop(stopped);
    await waitFor(() => expect(within(screen.getByTestId("mcp-server-row-docs-search")).getByText(shownWord("stopped"))).toBeTruthy());
    await act(async () => {
      answerRead(ROWS);
    });
    expect(within(screen.getByTestId("mcp-server-row-docs-search")).getByText(shownWord("stopped"))).toBeTruthy();
    expect(within(screen.getByTestId("mcp-server-row-docs-search")).queryByText(shownWord("ready"))).toBeNull();
  });

  it("drops a read still in flight for the previous reader when who is reading changes", async () => {
    let answerRead!: (rows: RunMCPServer[]) => void;
    listMock.mockReturnValueOnce(new Promise<RunMCPServer[]>((r) => (answerRead = r)));
    listMock.mockResolvedValue([]);
    const { rerender } = render(panel(SUPER, true));
    rerender(panel(SECURITY, true));
    await waitFor(() => expect(listMock).toHaveBeenCalledTimes(2));
    await act(async () => {
      answerRead(ROWS);
    });
    expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
  });

  const OWNER = { operator: false, securityOperator: true, principal: "ana" };

  it("keeps an owner's Restart and Stop when only the security-admin role goes", async () => {
    listMock.mockResolvedValue(ROWS);
    const { rerender } = render(panel(OWNER, true));
    await rowOf("docs-search");
    rerender(panel({ ...OWNER, securityOperator: false }, true));
    const row = await rowOf("docs-search");
    expect(await within(row).findByRole("button", { name: T.restartLabel("docs-search") })).toBeTruthy();
    expect(within(row).getByRole("button", { name: T.stopLabel("docs-search") })).toBeTruthy();
  });

  it("gives an owner their buttons back when a refused list works again for the same reader", async () => {
    listMock.mockResolvedValueOnce(ROWS);
    const { rerender } = render(panel({ ...OWNER, securityOperator: false }, true));
    await rowOf("docs-search");
    listMock.mockRejectedValueOnce(new HttpError(403, "refused", ""));
    rerender(panel({ ...OWNER, securityOperator: false }, false));
    await waitFor(() => expect(screen.queryByTestId("mcp-servers-panel")).toBeNull());
    listMock.mockResolvedValue(ROWS);
    rerender(panel({ ...OWNER, securityOperator: false }, true));
    const row = await rowOf("docs-search");
    expect(await within(row).findByRole("button", { name: T.restartLabel("docs-search") })).toBeTruthy();
    expect(within(row).getByRole("button", { name: T.stopLabel("docs-search") })).toBeTruthy();
  });

  it("drops an ownership answer that was asked for the previous reader", async () => {
    listMock.mockResolvedValue(ROWS);
    let answerStale!: (run: { created_by: string }) => void;
    getRunMock.mockReturnValueOnce(new Promise((r) => (answerStale = r)));
    getRunMock.mockResolvedValue({ created_by: "zed" });
    const { rerender } = render(panel({ ...OWNER, securityOperator: false }, true));
    await rowOf("docs-search");
    await waitFor(() => expect(getRunMock).toHaveBeenCalledTimes(1));
    rerender(panel({ operator: false, securityOperator: false, principal: "bob" }, true));
    const row = await rowOf("docs-search");
    await waitFor(() => expect(getRunMock).toHaveBeenCalledTimes(2));
    await act(async () => {
      answerStale({ created_by: "ana" });
    });
    expect(within(row).queryByRole("button")).toBeNull();
  });

  it("clears the rows and the open confirm when the run turns out to be gone", async () => {
    listMock.mockResolvedValue(ROWS);
    let answerRun!: (run: null) => void;
    getRunMock.mockReturnValue(new Promise<null>((r) => (answerRun = r)));
    render(panel(SECURITY, true));
    const user = userEvent.setup();
    await user.click(within(await rowOf("docs-search")).getByRole("button", { name: T.stopLabel("docs-search") }));
    expect(await screen.findByRole("dialog")).toBeTruthy();
    await act(async () => {
      answerRun(null);
    });
    expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  const MEMBER = { operator: false, securityOperator: false, principal: "ana" };
  for (const timing of ["microtask", "timer"] as const) {
    it(`(${timing} timing) brings nothing from before a refused list back when the next read fails another way`, async () => {
      if (timing === "timer") notifyManager.setScheduler((cb) => setTimeout(cb, 0));
      try {
        listMock.mockResolvedValueOnce(ROWS);
        const { rerender } = render(panel(SUPER, true));
        await rowOf("docs-search");
        listMock.mockRejectedValueOnce(new HttpError(403, "refused", ""));
        rerender(panel(SUPER, false));
        await waitFor(() => expect(screen.queryByTestId("mcp-servers-panel")).toBeNull());
        listMock.mockRejectedValueOnce(new HttpError(502, "bad gateway", ""));
        rerender(panel(SUPER, true));
        await waitFor(() => expect(listMock).toHaveBeenCalledTimes(3));
        await act(async () => new Promise((r) => setTimeout(r, 20)));
        expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
      } finally {
        notifyManager.setScheduler((cb) => queueMicrotask(cb));
      }
    });

    it(`(${timing} timing) asks a refused ownership read again with a later list read, and gives the owner the panel back`, async () => {
      if (timing === "timer") notifyManager.setScheduler((cb) => setTimeout(cb, 0));
      try {
        listMock.mockResolvedValue(ROWS);
        getRunMock.mockReset().mockRejectedValueOnce(new HttpError(404, "gone", "")).mockResolvedValue({ created_by: "ana" });
        const { rerender } = render(panel(MEMBER, true));
        await waitFor(() => expect(getRunMock).toHaveBeenCalledTimes(1));
        await act(async () => new Promise((r) => setTimeout(r, 20)));
        expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
        rerender(panel(MEMBER, false));
        rerender(panel(MEMBER, true));
        await act(async () => new Promise((r) => setTimeout(r, 30)));
        const r = await rowOf("docs-search");
        expect(within(r).getByRole("button", { name: T.restartLabel("docs-search") })).toBeTruthy();
      } finally {
        notifyManager.setScheduler((cb) => queueMicrotask(cb));
      }
    });

    it(`(${timing} timing) shows the panel to a member refused the run who becomes a super admin under the same name`, async () => {
      if (timing === "timer") notifyManager.setScheduler((cb) => setTimeout(cb, 0));
      try {
        listMock.mockResolvedValue(ROWS);
        getRunMock.mockReset().mockRejectedValue(new HttpError(404, "gone", ""));
        const { rerender } = render(panel(MEMBER, true));
        await waitFor(() => expect(getRunMock).toHaveBeenCalledTimes(1));
        await act(async () => new Promise((r) => setTimeout(r, 20)));
        expect(screen.queryByTestId("mcp-servers-panel")).toBeNull();
        rerender(panel({ ...SUPER, principal: "ana" }, true));
        await act(async () => new Promise((r) => setTimeout(r, 30)));
        const r = await rowOf("docs-search");
        expect(within(r).getByRole("button", { name: T.restartLabel("docs-search") })).toBeTruthy();
      } finally {
        notifyManager.setScheduler((cb) => queueMicrotask(cb));
      }
    });
  }
});

describe("the poll under the browser's own notification timing", () => {
  afterEach(() => {
    vi.useRealTimers();
    notifyManager.setScheduler((cb) => queueMicrotask(cb));
  });

  it("shows each answer of the poll, whether or not it equals the one before", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    notifyManager.setScheduler((cb) => setTimeout(cb, 0));
    const first = [row("docs-search", "ready")];
    listMock.mockResolvedValue(first);
    render(
      <OperatorProvider {...SUPER}>
        <McpServersPanel runId="run-1" live />
      </OperatorProvider>,
    );
    expect(within(await rowOf("docs-search")).getByText("Ready")).toBeInTheDocument();
    // An equal answer, then a changed one, then another: every poll is read, and the last answer is what shows.
    listMock.mockResolvedValue([row("docs-search", "ready")]);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4100);
    });
    const afterEqual = listMock.mock.calls.length;
    expect(afterEqual).toBeGreaterThanOrEqual(2);
    listMock.mockResolvedValue([row("docs-search", "failed", { last_cause: "create" })]);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4100);
    });
    expect(listMock.mock.calls.length).toBeGreaterThan(afterEqual);
    expect(within(screen.getByTestId("mcp-server-row-docs-search")).getByText("Failed")).toBeInTheDocument();
  });
});
