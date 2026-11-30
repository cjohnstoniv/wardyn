/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run view's scrub, under the counters panel's lines: one column for each beat of the last 15 minutes, with a tick
// for each class the beat counted, and a range input that picks one beat. A picked beat pauses the panel's counts on
// it; the scene stays live. It reads the store's beat ring once a second, never once a frame.

import * as React from "react";
import type { WallsAnyCounters, WallsCounters } from "../../../lib/api/walls-view";
import { clockTime } from "../../../lib/format";
import { WALLS_POLISH as P } from "../../wardyn/copy/walls-polish";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { TONE_FILL } from "./legend";
import { counterRows, type CounterRow, type Projection, type RunScene } from "./walls-model";
import { beatRing, type RunBeat } from "./walls-store";

const READ_MS = 1000;
const NONE = {} as WallsAnyCounters;
const STRIPES = "bg-[repeating-linear-gradient(135deg,currentColor_0_2px,transparent_2px_4px)] text-muted-foreground";

const rowsOf = (projection: Projection, beat: RunBeat): CounterRow[] => (beat.stale ? [] : counterRows(projection, beat.counters ?? NONE));

/** A picked beat's counter rows: none for a stale beat, whose counts are not known. */
export function beatRows(scene: RunScene, beat: RunBeat): CounterRow[] {
  return rowsOf(scene.projection, beat);
}

// Only the full view's counters carry `late`; a unit admin's count a late row in its class, so they are never striped.
const isLate = (projection: Projection, beat: RunBeat): boolean => {
  const late = (beat.counters as Partial<WallsCounters> | null)?.late;
  return !beat.stale && projection !== "unit" && typeof late === "number" && late > 0;
};

// Each column takes the projection, not the scene, so a frame's new scene re-renders none of them.
const Column = React.memo(function Column({ projection, beat, picked }: { projection: Projection; beat: RunBeat; picked: boolean }) {
  const ticks = rowsOf(projection, beat).filter((r) => r.value > 0);
  return (
    <span data-beat={beat.t} className={`flex h-full min-w-0 flex-1 flex-col-reverse gap-px ${picked ? "bg-accent" : ""}`}>
      {ticks.map((r) => (
        <span key={r.key} data-traffic={r.key} className={`h-1 w-full ${TONE_FILL[r.tone]}`} />
      ))}
      {isLate(projection, beat) && <span data-late="" className={`h-1 w-full ${STRIPES}`} />}
    </span>
  );
});

export interface ScrubProps {
  scene: RunScene;
  picked: RunBeat | null;
  onPick(beat: RunBeat | null): void;
}

export function Scrub({ scene, picked, onPick }: ScrubProps) {
  const runId = scene.run.id;
  const projection = scene.projection;
  const [beats, setBeats] = React.useState(() => [...beatRing(runId, projection, Date.now())]);
  React.useEffect(() => {
    const timer = window.setInterval(() => setBeats([...beatRing(runId, projection, Date.now())]), READ_MS);
    return () => window.clearInterval(timer);
  }, [runId, projection]);
  const last = Math.max(0, beats.length - 1);
  const at = picked ? beats.findIndex((b) => b.t === picked.t) : -1;
  // Live sits on the newest beat; a picked beat that has left the ring sits on the oldest.
  const value = picked ? Math.max(0, at) : last;
  const pick = (i: number) => {
    const b = beats[Math.min(last, Math.max(0, i))];
    if (b) onPick(b);
  };
  // One beat per arrow key, handled here so every browser moves the same one step.
  const onKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    const step = e.key === "ArrowLeft" || e.key === "ArrowDown" ? -1 : e.key === "ArrowRight" || e.key === "ArrowUp" ? 1 : 0;
    if (step === 0) return;
    e.preventDefault();
    pick(value + step);
  };
  return (
    <div data-testid="walls-scrub" className="mt-3 space-y-2">
      <div aria-hidden className="flex h-6">
        {beats.map((b, i) => (
          <Column key={b.t} projection={projection} beat={b} picked={i === at} />
        ))}
      </div>
      <input
        type="range"
        aria-label={P.scrubLabel}
        min={0}
        max={last}
        step={1}
        value={value}
        disabled={beats.length === 0}
        onChange={(e) => pick(Number(e.target.value))}
        onKeyDown={onKeyDown}
        className="w-full accent-primary"
      />
      {picked && (
        <div className="flex flex-wrap items-center justify-between gap-2 text-meta">
          <span className="text-foreground">{P.scrubPausedAt(clockTime(picked.t))}</span>
          <button type="button" className="rounded border border-border px-2 py-0.5 text-meta text-foreground" onClick={() => onPick(null)}>
            {P.scrubBackToLive}
          </button>
          {picked.stale && <p className="w-full text-info">{C.COUNTS_STALE}</p>}
        </div>
      )}
    </div>
  );
}
