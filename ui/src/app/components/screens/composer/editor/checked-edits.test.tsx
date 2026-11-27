/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which edits the checks have answered for, per session: the chat's line says "checked again" only after this.
import { afterEach, describe, expect, it } from "vitest";
import { act, cleanup, renderHook } from "@testing-library/react";
import { setChecked, useChecked } from "./checked-edits";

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
});
