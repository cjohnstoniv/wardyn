/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { buildRunModel, buildUnitRunModel, MAX_PATHS } from "../walls-model";
import { SCALE_SEED, scaleFrame, scaleIds, scaleRunWalls, scaleTopology, scaleUnitEdges } from "./scale";

describe("scale fixtures", () => {
  it("scale fixture 1: a second call is equal byte for byte", () => {
    expect(JSON.stringify(scaleRunWalls())).toBe(JSON.stringify(scaleRunWalls(SCALE_SEED)));
    expect(JSON.stringify(scaleTopology())).toBe(JSON.stringify(scaleTopology()));
    expect(JSON.stringify(scaleFrame(3, ["a", "b"]))).toBe(JSON.stringify(scaleFrame(3, ["a", "b"])));
  });

  it("scale fixture 2: the counts and cursors hold", () => {
    const w = scaleRunWalls();
    expect(w.paths).toHaveLength(MAX_PATHS);
    expect(new Set(w.paths.map((p) => p.kind))).toEqual(new Set(["host", "wildcard", "allow_all"]));
    expect(w.gates).toHaveLength(8);
    expect(w.inner).toHaveLength(16);
    expect(w.struck).toHaveLength(256);
    expect(w.holds).toHaveLength(16);
    expect(new Set(w.layers.map((l) => l.layer)).size).toBe(9);

    const { first, pages } = scaleTopology();
    expect(pages).toHaveLength(4);
    const all = [first, ...pages];
    expect(all.reduce((n, p) => n + p.runs.items.length, 0)).toBe(5000);
    expect(first.hosts).toHaveLength(500);
    expect(first.units).toHaveLength(50);
    expect(first.runners).toHaveLength(2000);
    expect(first.gates).toHaveLength(1);
    const runHost = all.flatMap((p) => p.edges.run_host ?? []);
    expect(runHost).toHaveLength(5000 * 8);
    expect(first.runs.next_cursor).toBe("c2");
    expect(first.edges.next_cursor).toBe("c2");
    pages.forEach((p, i) => {
      const k = i + 2;
      expect(p.runs.next_cursor).toBe(k < 5 ? `c${k + 1}` : undefined);
      expect(p.edges.next_cursor).toBe(k < 5 ? `c${k + 1}` : undefined);
    });
    expect(scaleFrame(0, first.runs.items.map((r) => r.id)).runs).toHaveLength(500);
    expect(scaleUnitEdges(w.run.id)).toHaveLength(500);
  });

  it("scale fixture 3: both models build", () => {
    const { runId, unitRunId, adminUnitIds } = scaleIds();
    const body = scaleRunWalls();
    expect(body.run.id).toBe(runId);
    expect(() => buildRunModel(body)).not.toThrow();
    const { first } = scaleTopology();
    const run0 = first.runs.items.find((r) => r.id === unitRunId);
    expect(run0).toBeDefined();
    const scene = buildUnitRunModel(run0!, first.units, first.edges.run_host ?? [], adminUnitIds);
    expect(scene.paths).toHaveLength(8);
    expect(scene.strata.length).toBeGreaterThan(0);
  });
});
