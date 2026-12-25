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
vi.mock("../../../lib/api/runs", () => ({ runs: { killRun: (...a: unknown[]) => killRun(...a), getRun: vi.fn() } }));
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
