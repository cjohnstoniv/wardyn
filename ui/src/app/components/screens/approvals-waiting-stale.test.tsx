/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { useWaitingReads } from "./approvals-waiting-stale";

// The poll never overlaps itself, but a mount read, a decision's reload and a refocus can, so the Waiting list is
// stale only by the newest read's own answer.
function setup() {
  const view = renderHook(() => useWaitingReads());
  const ask = () => ++view.result.current.waitingAsked.current;
  // A read that lands moves the landed number as the screen's read does.
  const land = (read: number) => {
    view.result.current.waitingLanded.current = read;
  };
  const watch = (read: number, answer: Promise<boolean>) => {
    const out = view.result.current.watchWaiting(read, answer);
    return out.catch(() => false);
  };
  return { view, ask, land, watch };
}

describe("useWaitingReads", () => {
  it("a failed read after the last one that landed marks the list stale, and the next landed read clears it", async () => {
    const { view, ask, land, watch } = setup();
    const failed = ask();
    await act(() => watch(failed, Promise.reject(new Error("503"))));
    expect(view.result.current.waitingStale).toBe(true);
    const next = ask();
    land(next);
    await act(() => watch(next, Promise.resolve(true)));
    expect(view.result.current.waitingStale).toBe(false);
  });

  it("an older read that fails after a newer one landed leaves the list fresh", async () => {
    const { view, ask, land, watch } = setup();
    const older = ask();
    const newer = ask();
    land(newer);
    await act(() => watch(newer, Promise.resolve(true)));
    await act(() => watch(older, Promise.reject(new Error("503"))));
    expect(view.result.current.waitingStale).toBe(false);
  });

  it("a read a newer one superseded does not clear a stale list", async () => {
    const { view, ask, land, watch } = setup();
    const older = ask();
    const newer = ask();
    await act(() => watch(newer, Promise.reject(new Error("503"))));
    expect(view.result.current.waitingStale).toBe(true);
    land(newer + 1); // another read landed past both
    await act(() => watch(older, Promise.resolve(false))); // the screen answers false for a superseded read
    expect(view.result.current.waitingStale).toBe(true);
  });

  it("a read older than the newest failure may update the data but leaves the warning until a newer success", async () => {
    const { view, ask, land, watch } = setup();
    land(ask()); // list 1 is shown
    const two = ask();
    const three = ask();
    await act(() => watch(three, Promise.reject(new Error("503"))));
    expect(view.result.current.waitingStale).toBe(true);
    land(two); // read 2 lands its rows: newer than list 1
    await act(() => watch(two, Promise.resolve(true)));
    expect(view.result.current.waitingStale).toBe(true);
    const four = ask();
    land(four);
    await act(() => watch(four, Promise.resolve(true)));
    expect(view.result.current.waitingStale).toBe(false);
  });
});
