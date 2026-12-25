/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Ending a demo with no answer from the server: the result is unknown, not a failure.
import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { toast } from "sonner";
import { HttpError, TIMEOUT_STATUS } from "../../../lib/api/core";
import { END_RESULT_UNKNOWN } from "../../wardyn/copy/run-lifetime";
import { useDemoRuns } from "./demo-runner";

const killRun = vi.fn();
const getRun = vi.fn();
const createRunWire = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { killRun: (...a: unknown[]) => killRun(...a), getRun: (...a: unknown[]) => getRun(...a), createRunWire: (...a: unknown[]) => createRunWire(...a) },
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() } }));

afterEach(() => vi.clearAllMocks());

describe("useDemoRuns end", () => {
  it("says the run may still be ending when no answer came", async () => {
    killRun.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "no answer"));
    const { result } = renderHook(() => useDemoRuns());
    await act(() => result.current.end({ id: "d" } as unknown as Parameters<typeof result.current.end>[0], "run-1"));
    expect(toast.info).toHaveBeenCalledWith(END_RESULT_UNKNOWN);
    expect(toast.error).not.toHaveBeenCalled();
  });
});

describe("useDemoRuns and a late read", () => {
  it("keeps a run started while the saved run was still being read back", async () => {
    localStorage.setItem("wardyn-demo-runs", JSON.stringify({ d: "run-a" }));
    let answer!: (r: unknown) => void;
    getRun.mockImplementationOnce(() => new Promise((resolve) => (answer = resolve)));
    createRunWire.mockResolvedValueOnce({ id: "run-b", state: "PENDING" });
    const { result } = renderHook(() => useDemoRuns());
    await act(() => result.current.start({ id: "d" } as unknown as Parameters<typeof result.current.start>[0]));
    await act(async () => answer({ id: "run-a", state: "COMPLETED" }));
    expect(result.current.runs.d).toEqual({ id: "run-b", state: "PENDING" });
    expect(JSON.parse(localStorage.getItem("wardyn-demo-runs") ?? "{}")).toEqual({ d: "run-b" });
    localStorage.clear();
  });

  it("leaves the card and the saved run of a demo started again while an older run's read was out", async () => {
    const answers: ((r: unknown) => void)[] = [];
    getRun.mockImplementation(() => new Promise((resolve) => answers.push(resolve)));
    createRunWire.mockResolvedValueOnce({ id: "run-a", state: "PENDING" }).mockResolvedValueOnce({ id: "run-b", state: "PENDING" });
    killRun.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "no answer"));
    vi.useFakeTimers();
    try {
      const { result } = renderHook(() => useDemoRuns());
      const demo = { id: "d" } as unknown as Parameters<typeof result.current.start>[0];
      await act(() => result.current.start(demo));
      // The 2s poll, and the read End asks for when it got no answer, are both out for run-a.
      await act(() => vi.advanceTimersByTimeAsync(2000));
      await act(() => result.current.end(demo, "run-a"));
      expect(answers).toHaveLength(2);
      await act(async () => answers[0]({ id: "run-a", state: "COMPLETED" }));
      await act(() => result.current.start(demo));
      await act(async () => answers[1]({ id: "run-a", state: "COMPLETED" }));
      expect(result.current.runs.d).toEqual({ id: "run-b", state: "PENDING" });
      expect(JSON.parse(localStorage.getItem("wardyn-demo-runs") ?? "{}")).toEqual({ d: "run-b" });
    } finally {
      vi.useRealTimers();
    }
  });
});
