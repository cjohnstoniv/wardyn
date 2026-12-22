/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Download } from "lucide-react";
import * as AsciinemaPlayer from "asciinema-player";
import "asciinema-player/dist/bundle/asciinema-player.css";
import { toast } from "../../lib/account-toasts";
import { recordings } from "../../lib/api/recordings";
import type { Recording } from "../../lib/types";
import { RECORDING_DOWNLOAD_FAILED, RECORDING_PREVIEW_TRUNCATED } from "./copy/recording-disabled";
import { Notice } from "./notice";
import { RadioGroup, RadioGroupItem } from "../ui/radio-group";
import { TerminalTitleBar } from "./terminal-title-bar";

// TerminalPlayer renders a recorded PTY session through the real asciinema
// player, which embeds a terminal emulator. That is what makes escape
// sequences (cursor moves, color, screen clears, mouse / bracketed-paste mode
// toggles like the ones Claude Code emits on exit) render as a live terminal
// instead of literal garbage text — a plain <pre> dump cannot interpret them.
// The raw asciicast text is fed verbatim so playback is byte-faithful, and
// play / pause / seek / speed controls come for free.
// The replay speeds on offer. 1× is fidelity; 2×/4× exist because a replay is
// usually watched to find out WHAT happened, not to relive it in real time —
// a long agent session at 1× is minutes of watching text arrive.
const SPEEDS = [1, 2, 4] as const;

export function TerminalPlayer({ recording }: { recording: Recording }) {
  const ref = React.useRef<HTMLDivElement>(null);
  const [speed, setSpeed] = React.useState<(typeof SPEEDS)[number]>(1);
  // Where the last player stood when it was torn down, for the same recording: a speed change rebuilds the player
  // (speed is a creation-time option), and the new one seeks back there and plays on if the old one was playing.
  const place = React.useRef<{ cast: string; at: number; playing: boolean } | null>(null);

  React.useEffect(() => {
    const el = ref.current;
    if (!el || !recording.cast) return;

    // The capture may report 0x0 (no TTY size on the docker-exec PTY); fall
    // back to a sensible terminal size so the emulator has real dimensions.
    const cols = recording.header.width && recording.header.width > 0 ? recording.header.width : 100;
    const rows = recording.header.height && recording.header.height > 0 ? recording.header.height : 28;

    const player = AsciinemaPlayer.create({ data: recording.cast }, el, {
      cols,
      rows,
      fit: "width",
      terminalFontSize: "13px",
      theme: "asciinema",
      idleTimeLimit: 2, // compress long gaps of inactivity
      controls: true,
      autoPlay: false,
      speed,
    });
    let playing = false;
    player.addEventListener("playing", () => {
      playing = true;
    });
    player.addEventListener("pause", () => {
      playing = false;
    });
    player.addEventListener("ended", () => {
      playing = false;
    });
    // Seek in the player's own timeline (getCurrentTime's), not startAt, which counts the idle time idleTimeLimit cut.
    const was = place.current?.cast === recording.cast ? place.current : null;
    place.current = null;
    if (was && was.at > 0) void player.seek(was.at).catch(() => undefined);
    if (was?.playing) void player.play().catch(() => undefined);

    return () => {
      try {
        place.current = { cast: recording.cast, at: player.getCurrentTime(), playing };
      } catch {
        place.current = null;
      }
      try {
        player.dispose();
      } catch {
        /* already torn down */
      }
    };
  }, [recording.run_id, recording.cast, recording.header.width, recording.header.height, speed]);

  // Hand the operator the .cast itself — the console could only replay it, so
  // taking a session off-box meant curling the API by hand. Served from the
  // bytes already in memory unless the preview was cut short, when the whole
  // recording is fetched now: /runs/{id}/recording/{id} is bearer-authed and a
  // plain <a href> navigation can't carry the Authorization header (401).
  const download = async () => {
    let cast = recording.cast;
    if (recording.truncated) {
      try {
        const full = await recordings.getFullCast(recording.run_id, recording.key ?? recording.run_id);
        if (full === undefined) throw new Error("no recording");
        cast = full;
      } catch {
        toast.error(RECORDING_DOWNLOAD_FAILED);
        return;
      }
    }
    const url = URL.createObjectURL(
      new Blob([cast], { type: "application/x-asciicast" }),
    );
    const a = document.createElement("a");
    a.href = url;
    a.download = `${recording.run_id}.cast`;
    a.click();
    // Next tick: Safari cancels the in-flight download if the object URL is
    // revoked synchronously after the click.
    setTimeout(() => URL.revokeObjectURL(url), 0);
  };

  return (
    <div className="overflow-hidden rounded-lg border border-border bg-terminal">
      <TerminalTitleBar title={recording.header.title || undefined}>
        <span className="ml-auto font-mono text-meta text-white/60">
          {recording.truncated ? `first ${recording.events.length} events` : `${recording.events.length} events`}
        </span>
        <RadioGroup
          aria-label="Playback speed"
          value={String(speed)}
          onValueChange={(v) => setSpeed(Number(v) as (typeof SPEEDS)[number])}
          className="ml-2 flex items-center gap-0.5"
        >
          {SPEEDS.map((x) => (
            <RadioGroupItem
              key={x}
              variant="plain"
              value={String(x)}
              aria-label={`${x}x speed`}
              className={
                speed === x
                  ? "rounded px-1.5 py-0.5 font-mono text-meta bg-white/15 text-white"
                  : "rounded px-1.5 py-0.5 font-mono text-meta text-white/50 hover:text-white"
              }
            >
              {x}×
            </RadioGroupItem>
          ))}
        </RadioGroup>
        <button
          type="button"
          onClick={() => void download()}
          aria-label="Download recording (.cast)"
          className="inline-flex items-center text-white/60 hover:text-white"
        >
          <Download className="size-3.5" aria-hidden />
        </button>
      </TerminalTitleBar>
      <div ref={ref} />
      {recording.truncated && (
        <Notice tone="info" compact live className="m-2">
          {RECORDING_PREVIEW_TRUNCATED}
        </Notice>
      )}
    </div>
  );
}
