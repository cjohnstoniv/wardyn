/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which edits the checks have answered for, per session: the chat's line says "checked again" only after this.
import { afterEach, describe, expect, it } from "vitest";
import { act, cleanup, renderHook } from "@testing-library/react";
import { checksKept, noteAnswer, noteChange, releaseChecked, setChecked, tickOf, useChecked } from "./checked-edits";

afterEach(cleanup);

describe("the fields checked again", () => {
  it("is empty for a session with no answer, and for no session at all", () => {
    expect([...renderHook(() => useChecked("s-ce-none")).result.current]).toEqual([]);
    expect([...renderHook(() => useChecked(undefined)).result.current]).toEqual([]);
  });

  it("follows what was set, per session, and tells a watcher of that session when it changes", () => {
    const mine = renderHook(() => useChecked("s-ce-a"));
    const other = renderHook(() => useChecked("s-ce-b"));
    act(() => setChecked("s-ce-a", ["ceiling", "limits"]));
    expect([...mine.result.current].sort()).toEqual(["ceiling", "limits"]);
    expect([...other.result.current]).toEqual([]);
    act(() => setChecked("s-ce-a", []));
    expect([...mine.result.current]).toEqual([]);
  });

  it("keeps the same set when the same fields are set again, so nothing re-renders for it", () => {
    const view = renderHook(() => useChecked("s-ce-c"));
    act(() => setChecked("s-ce-c", ["name"]));
    const first = view.result.current;
    act(() => setChecked("s-ce-c", ["name"]));
    expect(view.result.current).toBe(first);
  });

  it("marks a field checked once an answer for its latest change has come, and not before", () => {
    const view = renderHook(() => useChecked("s-ce-d"));
    act(() => noteChange("s-ce-d", "ceiling"));
    expect([...view.result.current]).toEqual([]);
    const asked = tickOf("s-ce-d");
    act(() => noteChange("s-ce-d", "ceiling"));
    // An answer for the earlier ask does not cover the later change.
    act(() => noteAnswer("s-ce-d", asked));
    expect([...view.result.current]).toEqual([]);
    act(() => noteAnswer("s-ce-d", tickOf("s-ce-d")));
    expect([...view.result.current]).toEqual(["ceiling"]);
  });

  it("keeps what was checked when the sheet that reads it is closed and opened again", () => {
    const first = renderHook(() => useChecked("s-ce-e"));
    act(() => noteChange("s-ce-e", "name"));
    act(() => noteAnswer("s-ce-e", tickOf("s-ce-e")));
    first.unmount();
    const again = renderHook(() => useChecked("s-ce-e"));
    expect([...again.result.current]).toEqual(["name"]);
    // A later answer for an older ask must not take the mark back.
    act(() => noteAnswer("s-ce-e", 0));
    expect([...again.result.current]).toEqual(["name"]);
  });

  it("keeps nothing for a released session, and an answer that comes after does not make it again", () => {
    const view = renderHook(() => useChecked("s-ce-f"));
    act(() => noteChange("s-ce-f", "name"));
    const asked = tickOf("s-ce-f");
    act(() => noteAnswer("s-ce-f", asked));
    expect([...view.result.current]).toEqual(["name"]);
    act(() => noteChange("s-ce-f", "ceiling"));
    const late = tickOf("s-ce-f");
    act(() => releaseChecked("s-ce-f"));
    expect(checksKept("s-ce-f")).toBe(false);
    expect([...view.result.current]).toEqual([]);
    act(() => noteAnswer("s-ce-f", late));
    expect(tickOf("s-ce-f")).toBe(0);
    expect(checksKept("s-ce-f")).toBe(false);
    expect([...view.result.current]).toEqual([]);
  });
});
