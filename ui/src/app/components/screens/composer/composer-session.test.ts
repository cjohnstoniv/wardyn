/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A composer chat's session lifecycle: every move of the transition table, what each move does, and which answers
// end a session.
import { describe, expect, it, vi } from "vitest";
import { HttpError } from "../../../lib/api/core";
import { isTerminalAnswer, nextLife, SessionLifecycle, type Life, type Signal } from "./composer-session";

function lifecycle() {
  const effects = { retire: vi.fn(), stopReads: vi.fn(), changed: vi.fn() };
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
