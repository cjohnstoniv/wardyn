/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A runner_walls_host refusal is kept apart from the other walls refusals, and withWallsRefusal marks each refused
// request with the layer its refusal named.
import { describe, expect, it } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { makeApproval } from "../../../test/factories";
import { HttpError } from "../api/core";
import { useRefusedApprovals } from "./use-refused-approvals";

describe("useRefusedApprovals: runner_walls_host", () => {
  it("is kept apart from the other refusals, and only for a 403", () => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => {
      result.current.noteRefusal("a", new HttpError(403, "x", "runner_walls_host"));
      result.current.noteRefusal("b", new HttpError(403, "x", "personal_walls_host"));
      result.current.noteRefusal("c", new HttpError(409, "x", "runner_walls_host"));
    });
    expect([...result.current.runnerRefused]).toEqual(["a"]);
    expect([...result.current.wallsRefused]).toEqual(["b"]);
    expect([...result.current.presetRefused]).toEqual([]);
  });

  it("marks each refused request with the layer its refusal named, and leaves the rest as they are", () => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => {
      result.current.noteRefusal("a", new HttpError(403, "x", "runner_walls_host"));
      result.current.noteRefusal("b", new HttpError(403, "x", "personal_walls_host"));
      result.current.noteRefusal("c", new HttpError(403, "x", "wall_preset_host"));
    });
    const mark = (id: string) => result.current.withWallsRefusal(makeApproval({ id, kind: "egress_domain" }));
    expect(["a", "b", "c"].map(mark).map((a) => [a.walls_block, a.walls_block_layer])).toEqual([[true, "runner"], [true, "own"], [true, "preset"]]);
    const d = makeApproval({ id: "d", kind: "egress_domain" });
    expect(result.current.withWallsRefusal(d)).toBe(d);
  });

  it("keeps the layer the server already named over a remembered refusal", () => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => result.current.noteRefusal("a", new HttpError(403, "x", "runner_walls_host")));
    const listed = makeApproval({ id: "a", kind: "egress_domain", walls_block: true, walls_block_layer: "unit" });
    expect(result.current.withWallsRefusal(listed)).toBe(listed);
    expect(listed.walls_block_layer).toBe("unit");
  });
});
