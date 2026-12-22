/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Session recordings (asciicast). The recording document is fetched as text and
// parsed into the Recording shape the terminal player renders.
//
// R4-F077: this used to also export probeRecording()/parseCast() — the
// Recordings library opened by asking every run whether it had a recording at
// all (downloading the WHOLE document just to read a duration and a byte
// size). has_recording/recording_bytes/recording_duration_sec are now
// projected server-side onto every run listRuns() already returns
// (internal/types.AgentRun), so getRecording is the only fetch left: it is
// called once, for the one cast a viewer actually presses play on.
import type { AsciicastEvent, Recording } from "../types";
import { errEnvelope, errText, HttpError, num, str, wfetch } from "./core";

/** The most of a cast the interactive preview reads. A longer one is cut at its last whole line and flagged `truncated`;
 *  Download fetches the whole recording on its own. */
export const CAST_PREVIEW_BYTES = 8 * 1024 * 1024;

// Parse an asciicast (v2) recording document into the Recording shape.
// Accepts either JSON ({header, events|stdout}) or raw asciicast text
// (header line + one JSON event array per line).
function parseRecording(runId: string, key: string, text: string, truncated: boolean): Recording {
  const events: AsciicastEvent[] = [];
  let header: Recording["header"] = { version: 2, width: 96, height: 26 };

  const lines = text.split("\n").filter((l) => l.trim().length > 0);
  for (let i = 0; i < lines.length; i++) {
    let parsed: unknown;
    try {
      parsed = JSON.parse(lines[i]);
    } catch {
      continue;
    }
    if (i === 0 && parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      const h = parsed as Record<string, unknown>;
      header = {
        version: num(h.version) ?? 2,
        width: num(h.width) ?? 96,
        height: num(h.height) ?? 26,
        title: str(h.title),
      };
      continue;
    }
    if (Array.isArray(parsed) && parsed.length >= 3 && parsed[1] === "o") {
      events.push([Number(parsed[0]) || 0, "o", String(parsed[2])]);
    }
  }

  return { run_id: runId, header, events, cast: text, key, ...(truncated ? { truncated } : {}) };
}

// The document fetch getRecording sits on: undefined for "this run has no
// recording" (404 / empty body). A non-404 failure throws.
async function openCast(runId: string, key: string): Promise<Response | undefined> {
  const res = await wfetch(
    `/runs/${encodeURIComponent(runId)}/recording/${encodeURIComponent(key)}`,
    { method: "GET", headers: { Accept: "text/plain, application/json" } },
  );
  if (res.status === 404) return undefined;
  if (!res.ok) {
    // Keep the reason: a held data_out rule is a refusal, not a missing recording.
    const { message, reason } = await errEnvelope(res);
    throw new HttpError(res.status, message, reason);
  }
  return res;
}

async function fetchCast(runId: string, key: string): Promise<string | undefined> {
  const res = await openCast(runId, key);
  if (!res) return undefined;
  const text = await res.text();
  if (!text.trim()) return undefined;
  return text;
}

// The same fetch, read at most CAST_PREVIEW_BYTES: past that the stream is cancelled and the text is cut back to its last
// whole line, so what is kept is still asciicast lines. The cut is made on bytes, so no character is split. No more than
// the cap is ever kept: a chunk that crosses it is trimmed to what is left, so one huge chunk is not copied whole. A
// capped prefix with no whole line yields empty text (truncated), which shows no events.
async function fetchCastPreview(runId: string, key: string): Promise<{ text: string; truncated: boolean } | undefined> {
  const res = await openCast(runId, key);
  if (!res) return undefined;
  const chunks: Uint8Array[] = [];
  let total = 0;
  let truncated = false;
  if (res.body) {
    const reader = res.body.getReader();
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      const room = CAST_PREVIEW_BYTES - total;
      if (value.length > room) {
        chunks.push(value.subarray(0, room));
        total += room;
        truncated = true;
        await reader.cancel();
        break;
      }
      chunks.push(value);
      total += value.length;
    }
  } else {
    const all = new Uint8Array(await res.arrayBuffer());
    truncated = all.length > CAST_PREVIEW_BYTES;
    total = Math.min(all.length, CAST_PREVIEW_BYTES);
    chunks.push(all.subarray(0, total));
  }
  const bytes = new Uint8Array(total);
  let at = 0;
  for (const c of chunks) {
    bytes.set(c, at);
    at += c.length;
  }
  let end = total;
  if (truncated) {
    const nl = bytes.lastIndexOf(10, CAST_PREVIEW_BYTES - 1);
    end = nl >= 0 ? nl + 1 : 0;
  }
  const text = new TextDecoder().decode(bytes.subarray(0, end));
  if (!truncated && !text.trim()) return undefined;
  return { text, truncated };
}

export const recordings = {
  // GET /api/v1/runs/{id}/recording/{key}  (asciicast text)
  //
  // key defaults to the run id — the agent's own session, stored under the bare
  // run id. An interactive ATTACH session is stored under the COMPOSITE key
  // `<run-id>~<session-uuid>` (recording.CastKey), which the run's audit trail
  // carries as session.recording.write's target; those casts were unreachable while
  // this only ever asked for the bare id.
  //
  // Only the first CAST_PREVIEW_BYTES are read (see fetchCastPreview); `truncated` says there is more.
  async getRecording(runId: string, key: string = runId): Promise<Recording | undefined> {
    const got = await fetchCastPreview(runId, key);
    return got === undefined ? undefined : parseRecording(runId, key, got.text, got.truncated);
  },

  // The whole cast as text, for Download: never the capped preview. undefined is 404 / empty.
  async getFullCast(runId: string, key: string = runId): Promise<string | undefined> {
    return fetchCast(runId, key);
  },

  // A desktop's screen recording (#2968), stored under the composite key desktop.recording.write
  // names: noVNC playback frames and the pause gaps (Go: recording.RFBPlayback). undefined is 404.
  async getDesktopRecording(runId: string, key: string): Promise<{ playback: DesktopPlayback; raw: string } | undefined> {
    const text = await fetchCast(runId, key);
    return text === undefined ? undefined : { playback: JSON.parse(text) as DesktopPlayback, raw: text };
  },

  // GET /api/v1/runs/{id}/recording-chain: whether the audit chain verifies over a desktop
  // recording's stretch of the log, from `from` (its started_at) to its desktop.recording.write row.
  async verifyChain(runId: string, key: string, from: string): Promise<AuditChainRange> {
    const qs = new URLSearchParams({ key, from });
    const res = await wfetch(`/runs/${encodeURIComponent(runId)}/recording-chain?${qs}`, { method: "GET" });
    if (!res.ok) throw new HttpError(res.status, await errText(res));
    return (await res.json()) as AuditChainRange;
  },
};

/** Go: store.AuditChainMark. */
export interface AuditChainMark {
  id: string;
  seq: number;
}

/** Go: store.AuditChainRange. */
export interface AuditChainRange {
  ok: boolean;
  first_seq: number;
  last_seq: number;
  checked: number;
  broken_seq?: number;
  reason?: string;
  marks: AuditChainMark[];
}

/** Go: recording.RFBGap. */
export interface DesktopGap {
  start_ms: number;
  end_ms?: number;
  reason: string;
}

/** Go: recording.RFBPlayback. */
export interface DesktopPlayback {
  version: number;
  format: string;
  encoding: string;
  started_at: string;
  frames: string[];
  gaps?: DesktopGap[];
  truncated?: boolean;
  /** Clipboard messages the desktop sent that the frames leave out. */
  clipboard_omitted?: number;
  /** When the stream stopped being one the recorder could follow; nothing after it is kept. */
  stopped_ms?: number;
  /** Why the relay stopped the recording at stopped_ms (what it refused); unset when the recorder stopped it. */
  stop_reason?: string;
}
