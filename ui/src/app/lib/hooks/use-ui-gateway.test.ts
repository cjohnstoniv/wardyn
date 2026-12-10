/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";

const healthRead = vi.fn();
vi.mock("../api/health", () => ({ health: { health: (...a: unknown[]) => healthRead(...a) } }));

import { useUIGateway } from "./use-ui-gateway";

describe("useUIGateway", () => {
  it("reads the gateway's setting from a /healthz that says ok", async () => {
    healthRead.mockResolvedValue({ status: "ok", ui_sandbox: { enabled: true } });
    const { result } = renderHook(() => useUIGateway());
    expect(result.current.on).toBeUndefined();
    await waitFor(() => expect(result.current.on).toBe(true));
  });

  it("stays unknown when /healthz did not answer", async () => {
    healthRead.mockResolvedValue({});
    const { result } = renderHook(() => useUIGateway());
    await waitFor(() => expect(healthRead).toHaveBeenCalled());
    expect(result.current.on).toBeUndefined();
  });

  it("keeps the last answer when a recheck gets none, and takes a later one", async () => {
    healthRead.mockReset();
    healthRead.mockResolvedValueOnce({ status: "ok", ui_sandbox: { enabled: true } });
    const { result } = renderHook(() => useUIGateway());
    await waitFor(() => expect(result.current.on).toBe(true));
    healthRead.mockResolvedValueOnce({});
    act(() => result.current.recheck());
    await waitFor(() => expect(healthRead).toHaveBeenCalledTimes(2));
    expect(result.current.on).toBe(true);
    healthRead.mockResolvedValueOnce({ status: "ok" });
    act(() => result.current.recheck());
    await waitFor(() => expect(result.current.on).toBe(false));
  });

  it("sends a fresh read on a recheck while the first is still out, and drops the first", async () => {
    healthRead.mockReset();
    let late: (v: unknown) => void = () => undefined;
    healthRead.mockImplementationOnce(() => new Promise((r) => { late = r; }));
    const { result } = renderHook(() => useUIGateway());
    await waitFor(() => expect(healthRead).toHaveBeenCalledTimes(1));
    healthRead.mockResolvedValueOnce({ status: "ok", ui_sandbox: { enabled: true } });
    act(() => result.current.recheck());
    await waitFor(() => expect(healthRead).toHaveBeenCalledTimes(2), { timeout: 1000 });
    await waitFor(() => expect(result.current.on).toBe(true));
    late({ status: "ok" });
    await new Promise((r) => setTimeout(r, 20));
    expect(result.current.on).toBe(true);
  });
});
