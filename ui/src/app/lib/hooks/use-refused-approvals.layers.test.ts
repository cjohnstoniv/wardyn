/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Every walls refusal names a layer. The boundary, a restriction and an agent's rules mark a refused row as the
// runner's, the preset's and the owner's walls do, so a stale row stays unapprovable on the cards. wallsHeld holds
// every walls-refused row, whatever its layer, for the run page's live strip.
import { describe, expect, it } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { makeApproval } from "../../../test/factories";
import { HttpError } from "../api/core";
import type { WallsBlockLayer } from "../types";
import { useRefusedApprovals, WALLS_REFUSAL_LAYER } from "./use-refused-approvals";

describe("useRefusedApprovals: every walls layer", () => {
  it("pairs each walls reason with the layer Go's types.WallsBlock* name", () => {
    expect([...WALLS_REFUSAL_LAYER]).toEqual([
      ["boundary_host", "boundary"],
      ["restriction_host", "unit"],
      ["wall_preset_host", "preset"],
      ["agent_rules_host", "agent_rules"],
      ["runner_walls_host", "runner"],
      ["personal_walls_host", "own"],
    ]);
  });

  it.each<[string, WallsBlockLayer]>([
    ["boundary_host", "boundary"],
    ["restriction_host", "unit"],
    ["agent_rules_host", "agent_rules"],
  ])("marks a row refused with %s as blocked by the %s layer, and keeps it out of the other sets", (reason, layer) => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => result.current.noteRefusal("a", new HttpError(403, "x", reason)));
    const marked = result.current.withWallsRefusal(makeApproval({ id: "a", kind: "egress_domain" }));
    expect([marked.walls_block, marked.walls_block_layer]).toEqual([true, layer]);
    expect([result.current.refused.size, result.current.wallsRefused.size, result.current.presetRefused.size, result.current.runnerRefused.size]).toEqual([0, 0, 0, 0]);
  });

  it.each([
    ["a 409", new HttpError(409, "x", "boundary_host")],
    ["a reason that is no walls layer's", new HttpError(403, "x", "capability_egress_host")],
    ["a reason named like an object's built-in key", new HttpError(403, "x", "toString")],
    ["an error that is not the server's", new Error("boundary_host")],
  ])("leaves the row as it was for %s", (_name, e) => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => result.current.noteRefusal("a", e));
    const row = makeApproval({ id: "a", kind: "egress_domain" });
    expect(result.current.withWallsRefusal(row)).toBe(row);
  });

  it("holds every row a walls refusal named in wallsHeld, and no other", () => {
    const { result } = renderHook(() => useRefusedApprovals());
    act(() => {
      ["boundary_host", "restriction_host", "wall_preset_host", "agent_rules_host", "runner_walls_host", "personal_walls_host"].forEach((reason, i) =>
        result.current.noteRefusal(`w${i}`, new HttpError(403, "x", reason)),
      );
      result.current.noteRefusal("c", new HttpError(403, "x", "capability_egress_host"));
      result.current.noteRefusal("n", new HttpError(409, "x", "runner_walls_host"));
    });
    expect([...result.current.wallsHeld].sort()).toEqual(["w0", "w1", "w2", "w3", "w4", "w5"]);
  });
});
