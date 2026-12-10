/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// F1-F9: RunContextRow kept a LOCAL third copy of the headline fallback chain
// ((run.title ?? "").trim() || run.task || "Interactive session") that ignored
// run.interactive — a nameless NON-interactive run was called "Interactive
// session" on the approval card. The canonical helper (board-groups.ts's
// rowHeadline) already gets this right; this pins that RunContextRow now
// defers to it.
import * as React from "react";
import { describe, it, expect, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { AgentRun } from "../../lib/types";

const getRunMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: (...a: unknown[]) => getRunMock(...a) },
}));

import { RunContextRow } from "./run-context-row";
import { makeRun } from "../../../test/factories";

const RUN = makeRun({
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  interactive: false,
});

function renderRow(run: Partial<AgentRun>) {
  getRunMock.mockResolvedValue({ ...RUN, ...run });
  return render(
    <MemoryRouter>
      <RunContextRow runId="run-1" />
    </MemoryRouter>,
  );
}

describe("RunContextRow — headline defers to the canonical rowHeadline chain", () => {
  // ticket: F1-F9
  it("a nameless NON-interactive run reads as the fallback dash, never 'Interactive session'", async () => {
    renderRow({ title: undefined, task: "", workspace_path: undefined, interactive: false });
    expect(await screen.findByText("—")).toBeInTheDocument();
    expect(screen.queryByText("Interactive session")).not.toBeInTheDocument();
  });

  // Neg: a genuinely interactive run with nothing else to say still gets the
  // "Interactive session" label — the fix must not remove that fallback for
  // the run it actually describes.
  it("neg: a nameless INTERACTIVE run still reads as 'Interactive session'", async () => {
    renderRow({ title: undefined, task: "", workspace_path: undefined, interactive: true });
    expect(await screen.findByText("Interactive session")).toBeInTheDocument();
  });
});

describe("RunContextRow — one read per run, one onRun per answer", () => {
  const row = (runId: string, onRun?: (r: unknown) => void) => (
    <MemoryRouter>
      <RunContextRow runId={runId} onRun={onRun} />
    </MemoryRouter>
  );

  it("keeps the last run on screen while the next loads, without handing it to onRun as the next run's", async () => {
    getRunMock.mockReset();
    let land: (v: unknown) => void = () => undefined;
    getRunMock.mockImplementation((id: string) =>
      id === "run-a" ? Promise.resolve({ ...RUN, id, repo: "acme/a" }) : new Promise((r) => { land = r; }),
    );
    const onRun = vi.fn();
    const repos = () => onRun.mock.calls.map(([r]) => (r === null ? null : (r as { repo: string }).repo));
    const { rerender } = render(row("run-a", onRun));
    expect(await screen.findByText("acme/a")).toBeInTheDocument();
    await waitFor(() => expect(onRun).toHaveBeenCalledTimes(1));
    rerender(row("run-b", onRun));
    await waitFor(() => expect(getRunMock).toHaveBeenCalledWith("run-b"));
    expect(screen.getByText("acme/a")).toBeInTheDocument();
    expect(repos()).toEqual(["acme/a"]);
    land({ ...RUN, id: "run-b", repo: "acme/b" });
    expect(await screen.findByText("acme/b")).toBeInTheDocument();
    await waitFor(() => expect(repos()).toEqual(["acme/a", "acme/b"]));
  });

  it("ignores a late answer for the run it left", async () => {
    getRunMock.mockReset();
    let late: (v: unknown) => void = () => undefined;
    getRunMock.mockImplementation((id: string) =>
      id === "run-a" ? new Promise((r) => { late = r; }) : Promise.resolve({ ...RUN, id, repo: "acme/b" }));
    const onRun = vi.fn();
    const { rerender } = render(row("run-a", onRun));
    await waitFor(() => expect(getRunMock).toHaveBeenCalledWith("run-a"));
    rerender(row("run-b", onRun));
    expect(await screen.findByText("acme/b")).toBeInTheDocument();
    late({ ...RUN, id: "run-a", repo: "acme/a" });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByText("acme/b")).toBeInTheDocument();
    expect(screen.queryByText("acme/a")).not.toBeInTheDocument();
    expect(onRun.mock.calls.map(([r]) => (r as { repo: string }).repo)).toEqual(["acme/b"]);
  });

  it("hands each answer to onRun once, not again on a re-render with a fresh callback", async () => {
    getRunMock.mockReset();
    getRunMock.mockResolvedValue(RUN);
    const first = vi.fn();
    const { rerender } = render(<React.StrictMode>{row("run-1", first)}</React.StrictMode>);
    expect(await screen.findByText("acme/widgets")).toBeInTheDocument();
    await waitFor(() => expect(first).toHaveBeenCalledTimes(1));
    const second = vi.fn();
    rerender(<React.StrictMode>{row("run-1", second)}</React.StrictMode>);
    await new Promise((r) => setTimeout(r, 20));
    expect(first).toHaveBeenCalledTimes(1);
    expect(second).not.toHaveBeenCalled();
  });

  it("hands a gone run to onRun as null, once for each run that is gone", async () => {
    getRunMock.mockReset();
    getRunMock.mockRejectedValue(new Error("gone"));
    const onRun = vi.fn();
    const { rerender } = render(row("run-a", onRun));
    await waitFor(() => expect(onRun).toHaveBeenCalledTimes(1));
    rerender(row("run-b", onRun));
    await waitFor(() => expect(onRun).toHaveBeenCalledTimes(2));
    expect(onRun.mock.calls).toEqual([[null], [null]]);
    expect(screen.getByText("run unavailable")).toBeInTheDocument();
  });
});
