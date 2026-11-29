/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A composer chat's session lifecycle: every move of the transition table, what each move does, End owed until the
// server takes one, and which answers end a session.
import { describe, expect, it, vi } from "vitest";
import { HttpError } from "../../../lib/api/core";
import { isTerminalAnswer, nextLife, SessionLifecycle, type Life, type Signal } from "./composer-session";

function lifecycle() {
  const effects = { retire: vi.fn(), stopReads: vi.fn(), changed: vi.fn(), askEnd: vi.fn(() => Promise.resolve()) };
  return { s: new SessionLifecycle<string>("s-1", effects), ...effects };
}

// Drives a fresh lifecycle to `life` by the table's own signals.
function at(life: Life) {
  const l = lifecycle();
  if (life === "closing") l.s.signal("ended");
  if (life === "over") l.s.signal("left");
  vi.clearAllMocks();
  return l;
}

describe("the session lifecycle", () => {
  it.each<[Life, Signal, Life, { retire: boolean; stopReads: boolean }]>([
    ["live", "ended", "closing", { retire: true, stopReads: false }],
    ["live", "drained", "over", { retire: true, stopReads: true }],
    ["live", "left", "over", { retire: true, stopReads: true }],
    ["closing", "ended", "closing", { retire: false, stopReads: false }],
    ["closing", "drained", "over", { retire: false, stopReads: true }],
    ["closing", "left", "over", { retire: false, stopReads: true }],
    ["over", "ended", "over", { retire: false, stopReads: false }],
    ["over", "drained", "over", { retire: false, stopReads: false }],
    ["over", "left", "over", { retire: false, stopReads: false }],
  ])("moves %s on %s to %s, retiring writes and stopping reads only as it crosses", (from, signal, to, does) => {
    expect(nextLife(from, signal)).toBe(to);
    const { s, retire, stopReads, changed } = at(from);
    s.signal(signal);
    expect(s.life).toBe(to);
    expect(s.writable).toBe(to === "live");
    expect(retire).toHaveBeenCalledTimes(does.retire ? 1 : 0);
    expect(stopReads).toHaveBeenCalledTimes(does.stopReads ? 1 : 0);
    expect(changed).toHaveBeenCalledTimes(from === to ? 0 : 1);
  });

  it("keeps the reason of the answer that ended a live session, and no later one", () => {
    const { s } = lifecycle();
    s.signal("ended", "off");
    s.signal("ended", "role denied");
    s.signal("drained", "gone");
    expect(s.why).toBe("off");
    const read = lifecycle().s;
    read.signal("ended");
    read.signal("ended", "off");
    expect(read.why).toBeNull();
  });

  it("holds End's failure until End is answered, whatever the life", () => {
    const { s, changed } = lifecycle();
    s.signal("drained");
    s.endAnswered("The run could not be stopped.");
    expect(s.endFailed).toBe("The run could not be stopped.");
    s.endAnswered(null);
    expect(s.endFailed).toBeNull();
    expect(changed).toHaveBeenCalledTimes(3);
  });
});

describe("End", () => {
  const down = () => new HttpError(500, "The run could not be stopped.");

  it("sends one DELETE at a time, and owes nothing once one is taken or the session is gone", async () => {
    const { s, askEnd } = lifecycle();
    let answer: (e?: Error) => void = () => undefined;
    askEnd.mockImplementationOnce(() => new Promise<void>((ok, no) => (answer = (e) => (e ? no(e) : ok()))));
    const first = s.end();
    const second = s.end();
    expect(askEnd).toHaveBeenCalledTimes(1);
    expect(s.endOwed).toBe(true);
    answer();
    expect(await first).toBeNull();
    expect(await second).toBeNull();
    expect(s.endOwed).toBe(false);
    const gone = new HttpError(404, "Session not found.", "assistant_session_not_found");
    askEnd.mockRejectedValueOnce(gone);
    expect(await s.end()).toBe(gone);
    expect(s.endOwed).toBe(false);
    expect(s.endFailed).toBeNull();
  });

  it("keeps End owed after a failure: on screen it waits for End, and once let go it is asked again after a wait until taken", async () => {
    vi.useFakeTimers();
    try {
      const { s, askEnd } = lifecycle();
      askEnd.mockRejectedValueOnce(down()).mockRejectedValueOnce(down()).mockRejectedValueOnce(down());
      await s.end();
      expect(s.endOwed).toBe(true);
      expect(s.endFailed).toBe("The run could not be stopped.");
      await vi.advanceTimersByTimeAsync(120_000);
      expect(askEnd).toHaveBeenCalledTimes(1);
      s.signal("left");
      await s.end();
      expect(askEnd).toHaveBeenCalledTimes(2);
      await vi.advanceTimersByTimeAsync(2000);
      expect(askEnd).toHaveBeenCalledTimes(3);
      await vi.advanceTimersByTimeAsync(3999);
      expect(askEnd).toHaveBeenCalledTimes(3);
      await vi.advanceTimersByTimeAsync(1);
      expect(askEnd).toHaveBeenCalledTimes(4);
      expect(s.endOwed).toBe(false);
      expect(s.endFailed).toBeNull();
      await vi.advanceTimersByTimeAsync(600_000);
      expect(askEnd).toHaveBeenCalledTimes(4);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("a terminal answer", () => {
  it.each([
    [404, "assistant_session_not_found", true],
    [409, "assistant_session_not_found", true],
    [409, "assistant_off", true],
    [409, "assistant_session_provider_changed", true],
    [409, "assistant_kind_never_sent", true],
    [403, "assistant_role_denied", true],
    [409, "assistant_build_files_pending", false],
    [429, "assistant_rate_limited", false],
    [500, "", false],
    [404, "", false],
  ])("%i %s is terminal: %s", (status, reason, terminal) => {
    expect(isTerminalAnswer(new HttpError(status, "said", reason))).toBe(terminal);
  });

  it("is never an error that is not the server's answer", () => {
    expect(isTerminalAnswer(new Error("network"))).toBe(false);
  });
});
