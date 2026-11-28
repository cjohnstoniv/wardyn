/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The MCP servers panel: one test for each state, who sees which button, and the Restart and Stop confirms.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpError } from "../../../lib/api/core";
import type { RunMCPServer } from "../../../lib/api/run-mcp";
import { OperatorProvider } from "../../wardyn/operator-context";
import { MCP_CONFIRM, MCP_SERVERS as T } from "../../wardyn/copy/run-detail/mcp-servers";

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

const row = (key: string, state: string, over: Partial<RunMCPServer> = {}): RunMCPServer => ({
  key, state, restarts: 0, updated_at: "2026-11-27T10:00:00Z", ...over,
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
