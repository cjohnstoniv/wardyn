/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi } from "vitest";
import { renderHook, waitFor } from "@testing-library/react";

const getMine = vi.fn();
vi.mock("../api/scm-access", () => ({ scmAccess: { getMine: (...a: unknown[]) => getMine(...a) } }));

import { useOwnTokenRows } from "./use-own-token-rows";

const own = (org: string) => ({ org, token_mode: "own_pat" });

describe("useOwnTokenRows", () => {
  it("keeps the own-token rows only, and a failed read is none", async () => {
    getMine.mockReset();
    getMine.mockResolvedValueOnce([own("a"), { org: "b", token_mode: "minted_pat" }]);
    const { result, rerender } = renderHook(({ refresh }) => useOwnTokenRows(refresh), { initialProps: { refresh: {} } });
    await waitFor(() => expect(result.current.map((r) => r.org)).toEqual(["a"]));
    getMine.mockRejectedValueOnce(new Error("refused"));
    rerender({ refresh: {} });
    await waitFor(() => expect(result.current).toEqual([]));
  });

  it("re-reads on a new refresh object even when it says the same, and not on a re-render with the same one", async () => {
    getMine.mockReset();
    getMine.mockResolvedValue([own("a")]);
    const status = { same: true };
    const { result, rerender } = renderHook(({ refresh }) => useOwnTokenRows(refresh), { initialProps: { refresh: status } });
    await waitFor(() => expect(result.current).toHaveLength(1));
    rerender({ refresh: status });
    await new Promise((r) => setTimeout(r, 20));
    expect(getMine).toHaveBeenCalledTimes(1);
    rerender({ refresh: { same: true } });
    await waitFor(() => expect(getMine).toHaveBeenCalledTimes(2));
  });

  it("drops a read still out when refresh changes, and shows the fresh one", async () => {
    getMine.mockReset();
    let late: (v: unknown) => void = () => undefined;
    getMine.mockImplementationOnce(() => new Promise((r) => { late = r; }));
    const { result, rerender } = renderHook(({ refresh }) => useOwnTokenRows(refresh), { initialProps: { refresh: {} } });
    await waitFor(() => expect(getMine).toHaveBeenCalledTimes(1));
    getMine.mockResolvedValueOnce([own("fresh")]);
    rerender({ refresh: {} });
    await waitFor(() => expect(getMine).toHaveBeenCalledTimes(2), { timeout: 1000 });
    await waitFor(() => expect(result.current.map((r) => r.org)).toEqual(["fresh"]));
    late([own("stale")]);
    await new Promise((r) => setTimeout(r, 20));
    expect(result.current.map((r) => r.org)).toEqual(["fresh"]);
  });
});
