/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page reads through TanStack Query: a read after an action or a Retry is answered by its own read, an answer
// for another run never shows, the ending facts are read one set at a time, keep their last-good rows and say when
// their confirm read failed, each page shows only its own approvals, and a remount starts from nothing.
import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalRequest, AuditEvent } from "../../../lib/types";

type Filter = { action?: string; actionPrefix?: string; newest?: boolean; limit?: number } | undefined;
const getRun = vi.hoisted(() => ({
  calls: 0,
  fn: (id: string): Promise<unknown> => Promise.resolve({ id, state: "RUNNING", task: "first", agent: "a" }),
}));
const grants = vi.hoisted(() => ({ fn: (): Promise<unknown[]> => Promise.resolve([]) }));
const audit = vi.hoisted(() => ({ calls: [] as Filter[], fn: (_f: Filter): Promise<unknown[]> => Promise.resolve([]) }));
const asks = vi.hoisted(() => ({ fn: (_runId: string): Promise<unknown[]> => Promise.resolve([]) }));
vi.mock("../../../lib/api/runs", () => ({
  runs: {
    getRun: (id: string) => {
      getRun.calls++;
      return getRun.fn(id);
    },
    getGrants: () => grants.fn(),
  },
}));
vi.mock("../../../lib/api/approvals", () => ({ approvals: { listApprovals: (_q: string, runId: string) => asks.fn(runId) } }));
vi.mock("../../../lib/api/audit", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api/audit")>()),
  audit: {
    listAudit: (_id: string, f?: Filter) => {
      audit.calls.push(f);
      return audit.fn(f);
    },
  },
}));
const cast = vi.hoisted(() => ({ calls: 0, fn: (): Promise<unknown> => Promise.resolve(undefined) }));
vi.mock("../../../lib/api/recordings", () => ({
  recordings: {
    getRecording: () => {
      cast.calls++;
      return cast.fn();
    },
  },
}));
vi.mock("../../../lib/api/health", () => ({ health: { health: () => Promise.resolve({}) } }));

import { HttpError } from "../../../lib/api/core";
import { queryClient } from "../../../lib/query-client";
import { aheadByHours } from "../../../lib/test-clock";
import { useRunDetail } from "./use-run-detail";

const row = (id: string, action: string): AuditEvent =>
  ({ id, time: aheadByHours(-1), actor_type: "system", actor: "wardynd", action, target: "run-1", outcome: "success" }) as AuditEvent;
const ask = (id: string, runId: string): ApprovalRequest =>
  ({ id, run_id: runId, kind: "egress_domain", requested_scope: { host: "h.example" }, state: "PENDING", requested_at: "" }) as ApprovalRequest;
const runIn = (state: string, task = "t") => (id: string) => Promise.resolve({ id, state, task, agent: "a" });
const kills = () => audit.calls.filter((f) => f?.action === "run.kill").length;
const settle = () => act(async () => void (await new Promise((resolve) => setTimeout(resolve, 20))));

function hook(id = "run-1") {
  return renderHook(() => useRunDetail(id), { wrapper: ({ children }) => <MemoryRouter>{children}</MemoryRouter> });
}

beforeEach(() => {
  cast.calls = 0;
  cast.fn = () => Promise.resolve(undefined);
  getRun.calls = 0;
  getRun.fn = runIn("RUNNING", "first");
  grants.fn = () => Promise.resolve([]);
  audit.calls = [];
  audit.fn = () => Promise.resolve([]);
  asks.fn = () => Promise.resolve([]);
});
afterEach(() => {
  audit.fn = () => Promise.resolve([]);
});

describe("useRunDetail reads", () => {
  it("a failed first read shows the error, and a Retry shows loading, then the run", async () => {
    getRun.fn = () => Promise.reject(new HttpError(500, "Your sentence from the server.", "load_failed"));
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("error"));
    expect(result.current.loadMessage).toBe("Your sentence from the server.");
    let answer: (r: unknown) => void = () => {};
    getRun.fn = () => new Promise((res) => (answer = res));
    act(() => void result.current.load(true));
    await waitFor(() => expect(result.current.status).toBe("loading"));
    await act(async () => answer({ id: "run-1", state: "RUNNING", task: "t", agent: "a" }));
    await waitFor(() => expect(result.current.status).toBe("ready"));
  });

  it("a failed read with the page shown keeps the run and stays ready", async () => {
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    getRun.fn = () => Promise.reject(new Error("boom"));
    await act(async () => {
      await result.current.load(false);
    });
    expect(result.current.status).toBe("ready");
    expect(result.current.run?.task).toBe("first");
  });

  it("an answer for another run with nothing shown keeps the page on loading", async () => {
    getRun.fn = () => Promise.resolve({ id: "run-2", state: "RUNNING", task: "other", agent: "a" });
    const { result } = hook();
    await waitFor(() => expect(getRun.calls).toBe(1));
    await settle();
    expect(result.current.status).toBe("loading");
    expect(result.current.run).toBeUndefined();
  });

  it("an answer for another run with the page shown changes nothing", async () => {
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    getRun.fn = () => Promise.resolve({ id: "run-2", state: "RUNNING", task: "other", agent: "a" });
    await act(async () => {
      await result.current.load(false);
    });
    expect(result.current.status).toBe("ready");
    expect(result.current.run?.task).toBe("first");
  });

  it("a read after an action is answered by its own read, not by one begun before it", async () => {
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    let older: (r: unknown) => void = () => {};
    let newer: (r: unknown) => void = () => {};
    getRun.fn = () => new Promise((res) => (older = res));
    act(() => void result.current.load(false));
    getRun.fn = () => new Promise((res) => (newer = res));
    act(() => void result.current.load(false));
    expect(getRun.calls).toBe(3);
    await act(async () => newer({ id: "run-1", state: "RUNNING", task: "newer", agent: "a" }));
    await waitFor(() => expect(result.current.run?.task).toBe("newer"));
    await act(async () => older({ id: "run-1", state: "RUNNING", task: "older", agent: "a" }));
    await settle();
    expect(result.current.run?.task).toBe("newer");
  });

  it("a read asked for while the first read is out starts its own read, and its answer stays", async () => {
    let first: (r: unknown) => void = () => {};
    getRun.fn = () => new Promise((res) => (first = res));
    const { result } = hook();
    await waitFor(() => expect(getRun.calls).toBe(1));
    getRun.fn = runIn("RUNNING", "second");
    act(() => void result.current.load(false));
    await waitFor(() => expect(getRun.calls).toBe(2));
    await waitFor(() => expect(result.current.run?.task).toBe("second"));
    await act(async () => first({ id: "run-1", state: "RUNNING", task: "first", agent: "a" }));
    await settle();
    expect(result.current.run?.task).toBe("second");
  });

  it("a failed trail read keeps the last trail", async () => {
    audit.fn = (f) => Promise.resolve(f === undefined ? [row("a1", "egress.allow")] : []);
    const { result } = hook();
    await waitFor(() => expect(result.current.audit.map((e) => e.id)).toEqual(["a1"]));
    audit.fn = (f) => (f === undefined || f.newest ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    await act(async () => {
      await result.current.load(false);
    });
    expect(result.current.status).toBe("ready");
    expect(result.current.audit.map((e) => e.id)).toEqual(["a1"]);
    expect([result.current.auditFailed, result.current.auditGap]).toEqual([true, true]);
  });

  it("a trail kept through a failed run read is marked as not refreshed, until a good read", async () => {
    audit.fn = (f) => Promise.resolve(f === undefined ? [row("a1", "egress.allow")] : []);
    const { result } = hook();
    await waitFor(() => expect(result.current.audit.map((e) => e.id)).toEqual(["a1"]));
    const good = getRun.fn;
    getRun.fn = () => Promise.reject(new Error("control plane down"));
    audit.fn = () => Promise.reject(new Error("audit store down"));
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(result.current.auditFailed).toBe(true));
    expect([result.current.status, result.current.auditGap, result.current.audit.length]).toEqual(["ready", true, 1]);
    getRun.fn = good;
    audit.fn = (f) => Promise.resolve(f === undefined || f.newest ? [row("a1", "egress.allow")] : []);
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(result.current.auditFailed).toBe(false));
  });

  it("a first trail read that failed is not an empty trail, and the next good read clears it", async () => {
    audit.fn = (f) => (f === undefined ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    expect([result.current.audit.length, result.current.auditFailed, result.current.auditGap]).toEqual([0, true, true]);
    audit.fn = () => Promise.resolve([]);
    await act(async () => {
      await result.current.load(false);
    });
    expect([result.current.audit.length, result.current.auditFailed, result.current.auditGap]).toEqual([0, false, false]);
  });

  it("a failed grants read keeps the last grants", async () => {
    grants.fn = () => Promise.resolve([{ id: "g1" }]);
    const { result } = hook();
    await waitFor(() => expect(result.current.grants.map((g) => g.id)).toEqual(["g1"]));
    grants.fn = () => Promise.reject(new Error("boom"));
    await act(async () => {
      await result.current.load(false);
    });
    expect(result.current.status).toBe("ready");
    expect(result.current.grants.map((g) => g.id)).toEqual(["g1"]);
  });

  it("a poll that skips the recording reads keeps the recording rows it read", async () => {
    const a1 = row("a1", "egress.allow");
    const a2 = row("a2", "egress.allow");
    audit.fn = (f) =>
      Promise.resolve(
        f?.actionPrefix === "session.recording" ? [row("s1", "session.recording.write")] : f === undefined ? [a1] : f.newest ? [a1, a2] : [],
      );
    const sessions = () => audit.calls.filter((f) => f?.actionPrefix === "session.recording").length;
    const { result } = hook();
    await waitFor(() => expect(result.current.recordingAudit.map((e) => e.id)).toEqual(["s1"]));
    // The first poll reads them again (the first read was whole); the window it reads holds no recording row, so the
    // next two skip them.
    for (let i = 0; i < 3; i++) {
      await act(async () => {
        await result.current.load(false);
      });
    }
    expect(sessions()).toBe(2);
    expect(result.current.recordingAudit.map((e) => e.id)).toEqual(["s1"]);
    expect(result.current.recordingIndex).toBe("complete");
  });

  it("an empty id reads nothing, and load returns nothing", async () => {
    const { result } = renderHook(() => useRunDetail(""), { wrapper: ({ children }) => <MemoryRouter>{children}</MemoryRouter> });
    await settle();
    expect(getRun.calls).toBe(0);
    expect(result.current.status).toBe("loading");
    expect(result.current.load(false)).toBeUndefined();
  });

  it("a remount right after an unmount starts on loading", async () => {
    const first = hook();
    await waitFor(() => expect(first.result.current.status).toBe("ready"));
    first.unmount();
    // The page's reads leave the cache with it, not on a later collection.
    expect(queryClient.getQueryCache().findAll({ queryKey: ["run", "run-1"] })).toEqual([]);
    getRun.fn = () => new Promise(() => {});
    const second = hook();
    expect(second.result.current.status).toBe("loading");
    expect(second.result.current.run).toBeUndefined();
  });
});

describe("useRunDetail own recording", () => {
  const CAST = { run_id: "run-1", events: [] };
  const openedEmpty = async () => {
    const h = hook();
    await waitFor(() => expect(h.result.current.status).toBe("ready"));
    act(() => h.result.current.setTab("recording"));
    await waitFor(() => expect(h.result.current.recState).toBe("ready"));
    await settle();
    expect(h.result.current.recording).toBeNull();
    return h;
  };

  it("one that was not there yet is read again when the run ends", async () => {
    const { result } = await openedEmpty();
    cast.fn = () => Promise.resolve(CAST);
    getRun.fn = runIn("COMPLETED", "first");
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(result.current.recording).toEqual(CAST));
  });

  it("one that was not there yet is read again when the tab is opened again, and a found one is not", async () => {
    getRun.fn = runIn("COMPLETED", "first");
    const { result } = await openedEmpty();
    act(() => result.current.setTab("audit"));
    cast.fn = () => Promise.resolve(CAST);
    act(() => result.current.setTab("recording"));
    await waitFor(() => expect(result.current.recording).toEqual(CAST));
    const calls = cast.calls;
    act(() => result.current.setTab("audit"));
    act(() => result.current.setTab("recording"));
    await settle();
    expect(cast.calls).toBe(calls);
  });

  it("one first read while the run lived is read again when it ends, and a session chosen instead is left alone", async () => {
    const PART = { run_id: "run-1", events: [], cast: "part one" };
    const WHOLE = { ...PART, cast: "part one, part two" };
    for (const chosen of [false, true]) {
      getRun.fn = runIn("RUNNING", "first");
      cast.fn = () => Promise.resolve(PART);
      const { result, unmount } = hook();
      await waitFor(() => expect(result.current.status).toBe("ready"));
      act(() => result.current.setTab("recording"));
      await waitFor(() => expect(result.current.recording).toEqual(PART));
      if (chosen) {
        act(() => {
          result.current.setRecKey("run-1~s1");
          result.current.setRecState("idle");
        });
        await waitFor(() => expect(result.current.recState).toBe("ready"));
      }
      const calls = cast.calls;
      cast.fn = () => Promise.resolve(WHOLE);
      getRun.fn = runIn("COMPLETED", "first");
      await act(async () => {
        await result.current.load(false);
      });
      await settle();
      expect(result.current.recording).toEqual(chosen ? PART : WHOLE);
      expect(cast.calls).toBe(calls + (chosen ? 0 : 1));
      unmount();
    }
  });

  it("a failed read again is a load error, not no recording, and a later good one clears it", async () => {
    getRun.fn = runIn("COMPLETED", "first");
    const { result } = await openedEmpty();
    const reopen = async () => {
      act(() => result.current.setTab("audit"));
      act(() => result.current.setTab("recording"));
      await settle();
    };
    cast.fn = () => Promise.reject(new Error("store down"));
    await reopen();
    expect(result.current.recState).toBe("error");
    cast.fn = () => Promise.resolve(CAST);
    await reopen();
    expect([result.current.recState, result.current.recording]).toEqual(["ready", CAST]);
  });

  it("a failed read again of a recording on screen keeps it and says so", async () => {
    const PART = { run_id: "run-1", events: [], cast: "part one" };
    cast.fn = () => Promise.resolve(PART);
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    act(() => result.current.setTab("recording"));
    await waitFor(() => expect(result.current.recording).toEqual(PART));
    cast.fn = () => Promise.reject(new Error("store down"));
    getRun.fn = runIn("COMPLETED", "first");
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(result.current.recStale).toBe(true));
    expect([result.current.recState, result.current.recording]).toEqual(["ready", PART]);
  });

  it("one uploaded just after the end is found by the poll, and a run that ended long ago is not polled", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const endedAgo = (ms: number) => (id: string) =>
        Promise.resolve({ id, state: "COMPLETED", task: "first", agent: "a", ended_at: new Date(Date.now() - ms).toISOString() });
      getRun.fn = endedAgo(600_000);
      const old = await openedEmpty();
      const calls = cast.calls;
      await act(async () => void (await vi.advanceTimersByTimeAsync(9_000)));
      expect(cast.calls).toBe(calls);
      old.unmount();

      getRun.fn = endedAgo(1_000);
      const { result } = await openedEmpty();
      cast.fn = () => Promise.resolve(CAST);
      await act(async () => void (await vi.advanceTimersByTimeAsync(5_000)));
      expect(result.current.recording).toEqual(CAST);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("useRunDetail ending facts", () => {
  it("are read one set at a time: a read asked for while a set is out joins it", async () => {
    getRun.fn = runIn("COMPLETED");
    const { result } = hook();
    await waitFor(() => expect(result.current.held).toBeDefined());
    expect(kills()).toBe(1);
    let hang: (rows: unknown[]) => void = () => {};
    audit.fn = (f) => (f?.action === "run.kill" ? new Promise((res) => (hang = res)) : Promise.resolve([]));
    await act(async () => {
      await result.current.load(false);
    });
    expect(kills()).toBe(2);
    await act(async () => {
      await result.current.load(false);
    });
    expect(kills()).toBe(2);
    await act(async () => hang([]));
    await act(async () => {
      await result.current.load(false);
    });
    expect(kills()).toBe(3);
  });

  it("keep the last ending rows through a failed read", async () => {
    getRun.fn = runIn("COMPLETED");
    audit.fn = (f) => Promise.resolve(f?.action === "run.complete" ? [row("c1", "run.complete")] : []);
    const { result } = hook();
    await waitFor(() => expect(result.current.endingEvents.map((e) => e.id)).toContain("c1"));
    audit.fn = (f) => (f?.action === "run.kill" ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(kills()).toBe(2));
    await settle();
    expect(result.current.endingEvents.map((e) => e.id)).toContain("c1");
  });

  it("keep the last confirm rows through a failed confirm read", async () => {
    getRun.fn = runIn("COMPLETED");
    audit.fn = (f) => Promise.resolve(f?.action === "run.kill.confirm" ? [row("k1", "run.kill.confirm")] : []);
    const { result } = hook();
    await waitFor(() => expect(result.current.endingEvents.map((e) => e.id)).toContain("k1"));
    audit.fn = (f) => (f?.action === "run.kill.confirm" ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(kills()).toBe(2));
    await settle();
    expect(result.current.endingEvents.map((e) => e.id)).toContain("k1");
  });

  it("say the confirm read failed while it fails, and stop saying so once it answers", async () => {
    getRun.fn = runIn("KILLED");
    audit.fn = (f) => (f?.action === "run.kill.confirm" ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    const { result } = hook();
    expect(result.current.killConfirmReadFailed).toBe(false);
    await waitFor(() => expect(result.current.killConfirmReadFailed).toBe(true));
    audit.fn = () => Promise.resolve([]);
    await act(async () => {
      await result.current.load(false);
    });
    await waitFor(() => expect(kills()).toBe(2));
    await waitFor(() => expect(result.current.killConfirmReadFailed).toBe(false));
  });

  it("a killed run offers nothing while its first ending read is out", async () => {
    getRun.fn = runIn("KILLED");
    audit.fn = (f) => (f?.action === "run.kill" ? new Promise(() => {}) : Promise.resolve([]));
    const { result } = hook();
    await waitFor(() => expect(kills()).toBe(1));
    await settle();
    expect(result.current.killAgain).toBe(false);
    expect(result.current.outcomeReady).toBe(false);
  });

  it("a killed run whose first ending read failed offers Kill again and holds the outcome", async () => {
    getRun.fn = runIn("KILLED");
    audit.fn = (f) => (f?.action === "run.kill" ? Promise.reject(new Error("audit store down")) : Promise.resolve([]));
    const { result } = hook();
    await waitFor(() => expect(result.current.killAgain).toBe(true));
    expect(result.current.outcomeReady).toBe(false);
  });

  it("a killed run whose ending read answered offers Kill again and shows the outcome", async () => {
    getRun.fn = runIn("KILLED");
    const { result } = hook();
    await waitFor(() => expect(result.current.outcomeReady).toBe(true));
    expect(result.current.killAgain).toBe(true);
  });
});
describe("useRunDetail approvals", () => {
  it("two pages shown at once each show only their own run's approvals", async () => {
    asks.fn = (runId) => Promise.resolve([ask(`ask-${runId}`, runId)]);
    const one = hook("run-1");
    await waitFor(() => expect(one.result.current.approvals.map((a) => a.id)).toEqual(["ask-run-1"]));
    const two = hook("run-2");
    await waitFor(() => expect(two.result.current.approvals.map((a) => a.id)).toEqual(["ask-run-2"]));
    expect(one.result.current.approvals.map((a) => a.id)).toEqual(["ask-run-1"]);
    await act(async () => {
      await one.result.current.load(false);
    });
    await settle();
    expect(one.result.current.pending.map((a) => a.id)).toEqual(["ask-run-1"]);
    expect(two.result.current.pending.map((a) => a.id)).toEqual(["ask-run-2"]);
  });

  it("a poll that cancels the first approvals read still out keeps the rows empty, and its own answer shows", async () => {
    const answers: ((rows: unknown[]) => void)[] = [];
    asks.fn = () => new Promise((res) => answers.push(res));
    const { result } = hook();
    await waitFor(() => expect(answers).toHaveLength(1));
    // With no answer yet, the tick cancels the read that is out (the query goes back to holding nothing) and starts its own.
    act(() => void result.current.load(false));
    await waitFor(() => expect(answers).toHaveLength(2));
    await settle();
    expect(result.current.approvals).toEqual([]);
    expect(result.current.pending).toEqual([]);
    await act(async () => answers[0]([ask("old", "run-1")]));
    await settle();
    expect(result.current.approvals).toEqual([]);
    await act(async () => answers[1]([ask("new", "run-1")]));
    await waitFor(() => expect(result.current.approvals.map((a) => a.id)).toEqual(["new"]));
  });
});
void React;
