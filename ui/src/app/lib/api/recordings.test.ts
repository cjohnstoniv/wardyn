/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { CAST_PREVIEW_BYTES, recordings } from "./recordings";
import { HttpError } from "./core";

// parseRecording turns an UNTRUSTED asciicast document (fetched as text from the
// recording store) into the terminal-player shape. It must be robust to garbage:
// a single malformed line, a wrong event op, a truncated frame — none may throw
// or corrupt the render. It had zero coverage. Reached here through its
// only export path, recordings.getRecording, with a stubbed fetch.
describe("recordings.getRecording — asciicast v2 parsing", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  const textResponse = (body: string, status = 200) =>
    new Response(body, { status, headers: { "Content-Type": "text/plain" } });

  it("parses the header line and only the 'o' output events", async () => {
    const cast = [
      JSON.stringify({ version: 2, width: 80, height: 24, title: "demo" }),
      JSON.stringify([0.5, "o", "hello"]),
      JSON.stringify([1, "i", "keystroke ignored"]), // input event: dropped
      JSON.stringify([1.5, "o", "world"]),
    ].join("\n");
    fetchMock.mockResolvedValueOnce(textResponse(cast));

    const rec = await recordings.getRecording("run-1");
    expect(rec).toBeDefined();
    expect(rec!.header).toMatchObject({ version: 2, width: 80, height: 24, title: "demo" });
    expect(rec!.events).toEqual([
      [0.5, "o", "hello"],
      [1.5, "o", "world"],
    ]);
    expect(rec!.cast).toBe(cast); // raw text preserved for re-download
  });

  it("skips garbage/non-JSON lines instead of throwing", async () => {
    const cast = [
      JSON.stringify({ version: 2 }),
      "this is not json at all",
      JSON.stringify([0, "o", "ok"]),
      "{ truncated frame",
      JSON.stringify([2, "o"]), // too short (<3 elems): dropped
    ].join("\n");
    fetchMock.mockResolvedValueOnce(textResponse(cast));

    const rec = await recordings.getRecording("run-2");
    expect(rec!.events).toEqual([[0, "o", "ok"]]);
    // Defaults survive a header line that omits width/height.
    expect(rec!.header).toMatchObject({ version: 2, width: 96, height: 26 });
  });

  it("falls back to default header when the first line is already an event", async () => {
    const cast = JSON.stringify([0.1, "o", "no header here"]);
    fetchMock.mockResolvedValueOnce(textResponse(cast));
    const rec = await recordings.getRecording("run-3");
    expect(rec!.header).toMatchObject({ version: 2, width: 96, height: 26 });
    expect(rec!.events).toEqual([[0.1, "o", "no header here"]]);
  });

  // An attach session's cast lives under the composite `<run-id>~<session-uuid>`
  // key; only the RUN segment is the run id. `~` is unreserved, so it must reach
  // the handler intact rather than percent-encoded into a different key.
  it("addresses the run's own cast by default and an attach session by its composite key", async () => {
    // A fresh Response per call — a Response body can only be read once.
    fetchMock.mockImplementation(async () => textResponse(JSON.stringify([0, "o", "x"])));

    await recordings.getRecording("run-7");
    expect(fetchMock.mock.calls[0][0]).toContain("/runs/run-7/recording/run-7");

    await recordings.getRecording("run-7", "run-7~9f2c");
    expect(fetchMock.mock.calls[1][0]).toContain("/runs/run-7/recording/run-7~9f2c");
  });

  it("returns undefined for a 404 (no recording captured)", async () => {
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 404 }));
    expect(await recordings.getRecording("run-4")).toBeUndefined();
  });

  it("returns undefined for an empty/whitespace-only document", async () => {
    fetchMock.mockResolvedValueOnce(textResponse("   \n  \n"));
    expect(await recordings.getRecording("run-5")).toBeUndefined();
  });

  // a non-404 failure must surface the control plane's `{"error":"…"}`
  // message, not a hardcoded "failed to load recording" string that discards
  // the server's actionable reason.
  it("surfaces the server error message on a 500", async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: "recording store offline" }), {
        status: 500,
        headers: { "Content-Type": "application/json" },
      }),
    );
    const err = await recordings.getRecording("run-6").catch((e) => e);
    expect(err).toBeInstanceOf(HttpError);
    expect((err as HttpError).status).toBe(500);
    expect((err as HttpError).message).toBe("recording store offline");
  });

  // A refusal's machine-readable reason survives, so the run page can tell a held rule from a missing cast.
  it("keeps the reason and sentence of a 403 data_out_blocked", async () => {
    const sentence = "This run's data_out rule keeps its content in: only a super admin can replay its recording.";
    fetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: sentence, reason: "data_out_blocked" }), {
        status: 403,
        headers: { "Content-Type": "application/json" },
      }),
    );
    const err = await recordings.getRecording("run-8").catch((e) => e);
    expect(err).toBeInstanceOf(HttpError);
    expect((err as HttpError).status).toBe(403);
    expect((err as HttpError).reason).toBe("data_out_blocked");
    expect((err as HttpError).message).toBe(sentence);
  });
});

// The interactive preview reads at most CAST_PREVIEW_BYTES; Download fetches the whole cast on its own.
describe("recordings.getRecording — the preview cap", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  const header = JSON.stringify({ version: 2, width: 80, height: 24 });
  // Lines of a known size, so the cut is predictable: each is 1023 bytes + "\n".
  const line = (i: number) => JSON.stringify([i, "o", "x".repeat(1000 - String(i).length)]) + "\n";
  const castOf = (n: number) => header + "\n" + Array.from({ length: n }, (_, i) => line(i)).join("");

  it("is 8 MiB", () => expect(CAST_PREVIEW_BYTES).toBe(8 * 1024 * 1024));

  it("shows a cast under the cap whole, not truncated", async () => {
    const cast = castOf(50);
    fetchMock.mockResolvedValueOnce(new Response(cast, { status: 200 }));
    const rec = await recordings.getRecording("run-1", "run-1~abc");
    expect(rec!.cast).toBe(cast);
    expect(rec!.truncated).toBeUndefined();
    expect(rec!.events).toHaveLength(50);
    expect(rec!.key).toBe("run-1~abc");
  });

  it("cuts a cast over the cap at its last whole line", async () => {
    const cast = castOf(Math.ceil(CAST_PREVIEW_BYTES / 1000) + 200);
    fetchMock.mockResolvedValueOnce(new Response(cast, { status: 200 }));
    const rec = await recordings.getRecording("run-1");
    expect(rec!.truncated).toBe(true);
    expect(rec!.cast.length).toBeLessThanOrEqual(CAST_PREVIEW_BYTES);
    expect(rec!.cast.endsWith("\n")).toBe(true);
    expect(cast.startsWith(rec!.cast)).toBe(true);
    // Every kept line is a whole event: the count is the lines kept.
    expect(rec!.events).toHaveLength(rec!.cast.split("\n").length - 2);
    expect(rec!.cast.length).toBeGreaterThan(CAST_PREVIEW_BYTES - 2000);
  });

  it("cancels the stream once the cap is reached, without reading the rest", async () => {
    const chunk = new TextEncoder().encode(line(1).repeat(1000));
    let pulls = 0;
    const cancel = vi.fn();
    const stream = new ReadableStream<Uint8Array>({
      start: (c) => c.enqueue(new TextEncoder().encode(header + "\n")),
      pull: (c) => {
        pulls++;
        c.enqueue(chunk);
      },
      cancel,
    });
    fetchMock.mockResolvedValueOnce(new Response(stream, { status: 200 }));
    const rec = await recordings.getRecording("run-1");
    expect(rec!.truncated).toBe(true);
    expect(cancel).toHaveBeenCalledTimes(1);
    expect(pulls).toBeLessThan(Math.ceil(CAST_PREVIEW_BYTES / chunk.length) + 5);
  });

  it("keeps no more than the cap from one huge chunk, and cancels", async () => {
    const big = new TextEncoder().encode(line(1).repeat(Math.ceil((20 * 1024 * 1024) / line(1).length) + 1));
    expect(big.length).toBeGreaterThanOrEqual(20 * 1024 * 1024);
    const cancel = vi.fn();
    const stream = new ReadableStream<Uint8Array>({
      start: (c) => c.enqueue(big),
      cancel,
    });
    fetchMock.mockResolvedValueOnce(new Response(stream, { status: 200 }));
    // Bytes copied into the retained buffer: never the whole 20 MiB chunk.
    const set = vi.spyOn(Uint8Array.prototype, "set");
    const rec = await recordings.getRecording("run-1");
    const copied = set.mock.calls.reduce((n, c) => n + (c[0] as ArrayLike<number>).length, 0);
    set.mockRestore();
    expect(copied).toBeLessThanOrEqual(CAST_PREVIEW_BYTES);
    expect(rec!.truncated).toBe(true);
    expect(new TextEncoder().encode(rec!.cast).length).toBeLessThanOrEqual(CAST_PREVIEW_BYTES);
    expect(rec!.cast.endsWith("\n")).toBe(true);
    expect(cancel).toHaveBeenCalledTimes(1);
  });

  it("shows no event when the capped prefix holds no whole line, but still flags it truncated", async () => {
    const noNewline = "x".repeat(CAST_PREVIEW_BYTES + 1000);
    fetchMock.mockResolvedValueOnce(new Response(noNewline, { status: 200 }));
    const rec = await recordings.getRecording("run-1");
    expect(rec).toBeDefined();
    expect(rec!.truncated).toBe(true);
    expect(rec!.cast).toBe("");
    expect(rec!.events).toEqual([]);
  });

  it("getFullCast reads the whole cast, never the capped preview", async () => {
    const cast = castOf(Math.ceil(CAST_PREVIEW_BYTES / 1000) + 200);
    fetchMock.mockResolvedValueOnce(new Response(cast, { status: 200 }));
    expect(await recordings.getFullCast("run-1", "run-1~abc")).toBe(cast);
    expect(String(fetchMock.mock.calls[0][0])).toContain("/runs/run-1/recording/run-1~abc");
  });
});
