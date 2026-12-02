/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { runSchedules, type RunSchedule } from "./run-schedules";

const row = (id: string, next_at: string): RunSchedule => ({ id, name: id, every: "daily", time: "09:00", time_zone: "UTC", next_at });
const answer = (rows: RunSchedule[], truncated: boolean) =>
  new Response(JSON.stringify(rows), { status: 200, headers: { "Content-Type": "application/json", ...(truncated ? { "X-Wardyn-Truncated": "true" } : {}) } });

afterEach(() => vi.unstubAllGlobals());

describe("runSchedules.list", () => {
  // The server pages in id order (a next_at order moves while the sweep books), each page after the last id of the
  // one before; the assembled list is sorted soonest first for display.
  it("reads every page by id cursor and sorts the whole by next_at, then id", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(answer([row("a", "2026-12-03T09:00:00Z"), row("b", "2026-12-01T09:00:00Z")], true))
      .mockResolvedValueOnce(answer([row("c", "2026-12-01T09:00:00Z"), row("d", "2026-12-02T09:00:00Z")], false));
    vi.stubGlobal("fetch", fetchMock);
    const got = await runSchedules.list(true);
    expect(got.map((r) => r.id)).toEqual(["b", "c", "d", "a"]);
    expect(fetchMock.mock.calls.map((c) => String(c[0]))).toEqual([
      "/api/v1/run-schedules?view=admin&order=id&limit=1000",
      "/api/v1/run-schedules?view=admin&order=id&limit=1000&cursor=b",
    ]);
  });

  it("asks for the caller's own list without the admin view", async () => {
    const fetchMock = vi.fn().mockResolvedValue(answer([row("a", "2026-12-01T09:00:00Z")], false));
    vi.stubGlobal("fetch", fetchMock);
    expect(await runSchedules.list()).toHaveLength(1);
    expect(String(fetchMock.mock.calls[0][0])).toBe("/api/v1/run-schedules?order=id&limit=1000");
  });
});
