/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run view's scrub: the store's beat ring keeps the last 900 beats, the columns draw a tick per counted class, a
// striped tick for late rows in the full view only and a gap for a stale beat, and a picked beat pauses the counters
// panel until Back to live.

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { RunWalls, WallsAnyCounters, WallsCounters, WallsFrame, WallsRunItem, WallsUnitCounters } from "../../../lib/api/walls-view";
import { clockTime } from "../../../lib/format";
import { aheadByHours } from "../../../lib/test-clock";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { CountersPanel } from "./hud";
import { buildRunModel, buildUnitRunModel, withBase, type Projection, type RunScene } from "./walls-model";
import { BEAT_RING_MAX, beatRing, recordBeat } from "./walls-store";

const RUN = "r1";

const fullCounters = (o: Partial<WallsCounters> = {}): WallsCounters => ({
  allowed: 40,
  refused: 4,
  guest: 0,
  held: 2,
  fault: 1,
  fidelity: 0,
  tool_rule: 0,
  unclassified: 0,
  control: 0,
  config: 0,
  late: 0,
  ...o,
});
const unitCounters = (o: Partial<WallsUnitCounters> = {}): WallsUnitCounters => ({
  allowed: 20,
  refused: 3,
  guest: 0,
  held: 2,
  fault: 1,
  fidelity: 0,
  unclassified: 0,
  ...o,
});
const item = (o: Partial<WallsRunItem> = {}): WallsRunItem => ({
  id: RUN,
  unit_id: "u1",
  state: "RUNNING",
  confinement_class: "CC2",
  placement: "remote",
  created_by: "dev@example.com",
  created_at: aheadByHours(-1),
  ...o,
});
const securityScene = (): RunScene => {
  const b: RunWalls = { run: item(), projection: "security", layers: [], paths: [], struck: [], grants: [], holds: [], doors: [], counters: fullCounters() };
  return withBase(buildRunModel(b), b.counters, false);
};
const unitScene = (): RunScene =>
  withBase(
    buildUnitRunModel(
      item({ counters: unitCounters() }),
      [
        { id: "u0", name: "Payments", depth: 0, egress_mode: "allowlist" },
        { id: "u1", name: "Cards", parent_id: "u0", depth: 1, egress_mode: "allowlist" },
      ],
      [{ run_id: RUN, host: "a.example", port: 443, counters: unitCounters() }],
      ["u0"],
    ),
    unitCounters(),
    false,
  );

const at = (s: number): string => new Date(Date.UTC(2026, 10, 29, 12, 0, 0) + s * 1000).toISOString();
const frame = (s: number, counters: WallsAnyCounters | null, stale = false): WallsFrame => ({
  t: at(s),
  window_ms: 1000,
  stale: stale || undefined,
  runs: counters ? [{ run_id: RUN, counters, hosts: [], samples: [] }] : [],
});

// Starts the run's ring afresh under the projection: a beat for another run drops it.
function fill(frames: WallsFrame[], projection: Projection = "security") {
  recordBeat("other", projection, frame(0, null));
  for (const f of frames) recordBeat(RUN, projection, f);
}

const slider = () => screen.getByRole("slider", { name: P.scrubLabel });
const column = (s: number) => document.querySelector(`[data-beat="${at(s)}"]`) as HTMLElement;
const countOf = (key: string) => document.querySelector(`li[data-traffic="${key}"]`)?.lastChild?.textContent ?? "";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("the run view's scrub", () => {
  it("the ring keeps 900 beats and drops the oldest, and the scrub reads it once a second", () => {
    fill(Array.from({ length: BEAT_RING_MAX + 1 }, (_, i) => frame(i, fullCounters())));
    const ring = beatRing(RUN, "security");
    expect(ring).toHaveLength(BEAT_RING_MAX);
    expect(ring[0].t).toBe(at(1));
    expect(ring[BEAT_RING_MAX - 1].t).toBe(at(BEAT_RING_MAX));
    expect(beatRing("other", "security")).toHaveLength(0);
    // A frame at the newest beat's time replaces it.
    recordBeat(RUN, "security", frame(BEAT_RING_MAX, fullCounters({ allowed: 7 })));
    expect(beatRing(RUN, "security")).toHaveLength(BEAT_RING_MAX);
    expect(beatRing(RUN, "security")[BEAT_RING_MAX - 1].counters?.allowed).toBe(7);

    vi.useFakeTimers();
    fill([frame(0, fullCounters())]);
    render(<CountersPanel scene={securityScene()} />);
    expect(document.querySelectorAll("[data-beat]")).toHaveLength(1);
    recordBeat(RUN, "security", frame(1, fullCounters()));
    expect(document.querySelectorAll("[data-beat]")).toHaveLength(1);
    act(() => void vi.advanceTimersByTime(1000));
    expect(document.querySelectorAll("[data-beat]")).toHaveLength(2);
  });

  it("a beat with late rows draws a striped tick", () => {
    fill([frame(0, fullCounters()), frame(1, fullCounters({ late: 3 }))]);
    render(<CountersPanel scene={securityScene()} />);
    expect(column(0).querySelector("[data-late]")).toBeNull();
    expect(column(1).querySelectorAll("[data-late]")).toHaveLength(1);
    // One tick for each class counted above 0: allowed, refused, failed and held.
    expect([...column(1).querySelectorAll("[data-traffic]")].map((e) => e.getAttribute("data-traffic"))).toEqual(["allowed", "refused", "fault", "held"]);
  });

  it("the unit view draws no striped tick and no red or amber", () => {
    fill([frame(0, unitCounters()), frame(1, { ...unitCounters(), late: 3 } as WallsAnyCounters)], "unit");
    const { container } = render(<CountersPanel scene={unitScene()} />);
    expect(container.querySelectorAll("[data-beat] [data-traffic]").length).toBeGreaterThan(0);
    expect(container.querySelectorAll("[data-late]")).toHaveLength(0);
    expect(container.querySelectorAll('[class*="danger"],[class*="warning"]')).toHaveLength(0);
  });

  it("beats read under one projection are never shown under another", () => {
    fill([frame(0, fullCounters({ late: 3 }))]);
    expect(beatRing(RUN, "security")).toHaveLength(1);
    expect(beatRing(RUN, "unit")).toHaveLength(0);
    render(<CountersPanel scene={unitScene()} />);
    expect(document.querySelectorAll("[data-beat]")).toHaveLength(0);
    // Recording under another projection for the same run starts the ring afresh.
    recordBeat(RUN, "unit", frame(1, unitCounters()));
    expect(beatRing(RUN, "unit")).toHaveLength(1);
    expect(beatRing(RUN, "security")).toHaveLength(0);
  });

  it("a stale beat is a gap", () => {
    fill([frame(0, fullCounters()), frame(1, fullCounters(), true), frame(2, fullCounters())]);
    render(<CountersPanel scene={securityScene()} />);
    expect(column(0).childElementCount).toBeGreaterThan(0);
    expect(column(1).childElementCount).toBe(0);
    expect(column(2).childElementCount).toBeGreaterThan(0);
  });

  it("a picked beat pauses the counts on it, and Back to live returns to the base", () => {
    fill([frame(0, fullCounters({ allowed: 5, refused: 1 })), frame(1, fullCounters())]);
    const scene = securityScene();
    render(<CountersPanel scene={scene} />);
    expect(screen.queryByText(/^Paused at /)).toBeNull();
    expect(countOf("allowed")).toBe("40");
    fireEvent.change(slider(), { target: { value: "0" } });
    expect(screen.getByText(P.scrubPausedAt(clockTime(at(0))))).toBeTruthy();
    expect(countOf("allowed")).toBe("5");
    expect(countOf("refused")).toBe("1");
    expect(column(0).className).toContain("bg-accent");
    fireEvent.click(screen.getByRole("button", { name: P.scrubBackToLive }));
    expect(screen.queryByText(/^Paused at /)).toBeNull();
    expect(screen.queryByRole("button", { name: P.scrubBackToLive })).toBeNull();
    expect(countOf("allowed")).toBe(String(scene.counters.find((r) => r.key === "allowed")?.value));
  });

  it("the range input has a name and an arrow key moves one beat", () => {
    fill([0, 1, 2, 3].map((s) => frame(s, fullCounters({ allowed: 10 + s }))));
    render(<CountersPanel scene={securityScene()} />);
    const input = slider();
    expect(input.getAttribute("aria-label")).toBe(P.scrubLabel);
    expect((input as HTMLInputElement).value).toBe("3");
    fireEvent.keyDown(input, { key: "ArrowLeft" });
    expect(screen.getByText(P.scrubPausedAt(clockTime(at(2))))).toBeTruthy();
    expect(countOf("allowed")).toBe("12");
    fireEvent.keyDown(input, { key: "ArrowLeft" });
    expect(screen.getByText(P.scrubPausedAt(clockTime(at(1))))).toBeTruthy();
    fireEvent.keyDown(input, { key: "ArrowRight" });
    expect(screen.getByText(P.scrubPausedAt(clockTime(at(2))))).toBeTruthy();
    // A stale beat's counts are not known.
    fill([frame(0, fullCounters()), frame(1, fullCounters(), true)]);
    cleanup();
    render(<CountersPanel scene={securityScene()} />);
    fireEvent.keyDown(slider(), { key: "ArrowRight" });
    expect(screen.getByText(P.scrubPausedAt(clockTime(at(1))))).toBeTruthy();
    expect(screen.getByText(C.COUNTS_STALE)).toBeTruthy();
    expect(document.querySelectorAll("li[data-traffic]")).toHaveLength(0);
  });
});
