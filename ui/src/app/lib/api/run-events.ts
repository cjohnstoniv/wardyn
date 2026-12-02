/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Follows a run's event stream (GET /runs/{id}/events, server-sent events) through wfetch, so it carries a stored
// admin token as well as the session cookie; EventSource sends only the cookie. Each event names a change in the
// run, and the caller reads the run again. A dropped stream reopens from the last event id. A refusal, the run's
// end, or two streams in a row that end at once with no event stop it, and the caller's own poll carries on.

import { HttpError, wfetch } from "./core";

/** Longer than the server's 5-minute hold, so the server, not wfetch's deadline, ends a quiet stream. */
export const RUN_EVENTS_STREAM_MS = 6 * 60_000;
/** A stream held open this long counts as healthy even when no event came. */
const HELD_OPEN_MS = 60_000;
/** Streams in a row that ended at once with no event before following stops. */
const STREAM_FAILURES = 2;

/** One server-sent event block: its `event`, `id`, joined `data` lines and `retry` (milliseconds, or null). */
export interface SseEvent {
  type: string;
  id: string;
  data: string;
  retry: number | null;
}

/** Reads a server-sent event stream block by block until it ends, or until `onEvent` returns true. A block that is only
 *  a comment (the keepalive) is not passed on. */
export async function readEventStream(body: ReadableStream<Uint8Array>, onEvent: (e: SseEvent) => boolean): Promise<void> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  // A line ends in LF, CRLF or a lone CR. A CR ends its line at once; if the next byte, even the first of the next
  // chunk, is an LF, it belongs to that CR and is dropped. Nothing is held back.
  let afterCR = false;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return;
    let text = decoder.decode(value, { stream: true });
    if (text === "") continue;
    const last = text.endsWith("\r");
    if (afterCR && text.startsWith("\n")) text = text.slice(1);
    afterCR = last;
    buf += text.replace(/\r\n?/g, "\n");
    for (let cut = buf.indexOf("\n\n"); cut >= 0; cut = buf.indexOf("\n\n")) {
      const block = buf.slice(0, cut);
      buf = buf.slice(cut + 2);
      const e: SseEvent = { type: "", id: "", data: "", retry: null };
      const data: string[] = [];
      let seen = false;
      for (const line of block.split("\n")) {
        if (line.startsWith(":")) continue;
        const at = line.indexOf(":");
        const field = at < 0 ? line : line.slice(0, at);
        const v = at < 0 ? "" : line.slice(line[at + 1] === " " ? at + 2 : at + 1);
        if (field === "event") e.type = v;
        else if (field === "id") e.id = v;
        else if (field === "data") data.push(v);
        else if (field === "retry" && /^\d+$/.test(v)) e.retry = Number(v);
        else continue;
        seen = true;
      }
      if (!seen) continue;
      e.data = data.join("\n");
      if (onEvent(e)) return void (await reader.cancel().catch(() => {}));
    }
  }
}

/** Calls onEvent with each event's type until the run ends, the stream is refused, or the returned close is called. */
export function followRunEvents(runId: string, onEvent: (type: string) => void, retryMs = 1000): () => void {
  const ctrl = new AbortController();
  void (async () => {
    let lastId = "";
    let failures = 0;
    while (!ctrl.signal.aborted && failures < STREAM_FAILURES) {
      const opened = Date.now();
      let got = false;
      try {
        const headers: Record<string, string> = { Accept: "text/event-stream" };
        if (lastId) headers["Last-Event-ID"] = lastId;
        const res = await wfetch(
          `/runs/${encodeURIComponent(runId)}/events`,
          { method: "GET", headers, signal: ctrl.signal },
          RUN_EVENTS_STREAM_MS,
        );
        if (!res.ok || !res.body || !(res.headers.get("Content-Type") ?? "").startsWith("text/event-stream")) {
          await res.body?.cancel();
          return;
        }
        await readEventStream(res.body, (e) => {
          if (e.id) lastId = e.id;
          // A block with no event line is the keepalive comment.
          if (!e.type) return false;
          got = true;
          onEvent(e.type);
          if (e.type === "ended") {
            ctrl.abort();
            return true;
          }
          return false;
        });
        if (ctrl.signal.aborted) return;
      } catch (e) {
        if (ctrl.signal.aborted || (e instanceof HttpError && e.status === 401)) return;
      }
      failures = got || Date.now() - opened >= HELD_OPEN_MS ? 0 : failures + 1;
      await new Promise<void>((resolve) => {
        const t = setTimeout(resolve, retryMs);
        ctrl.signal.addEventListener("abort", () => {
          clearTimeout(t);
          resolve();
        });
      });
    }
  })();
  return () => ctrl.abort();
}
