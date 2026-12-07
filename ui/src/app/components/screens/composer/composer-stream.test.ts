/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composer's event stream: which session and cursor the stream is opened with, where it resumes
// after a drop, when it hands over to the long-poll, and how events fold into what the screen shows.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { assistant, type AssistantEvent, type AssistantEventsPage } from "../../../lib/api/assistant";
import { EMPTY_COMPOSER, foldEvents, openComposerStream, restoreLetters } from "./composer-stream";

class FakeSource {
  static all: FakeSource[] = [];
  closed = false;
  onerror: (() => void) | null = null;
  private handlers = new Map<string, ((m: { data: string }) => void)[]>();
  constructor(public url: string) {
    FakeSource.all.push(this);
  }
  addEventListener(kind: string, fn: (m: { data: string }) => void) {
    this.handlers.set(kind, [...(this.handlers.get(kind) ?? []), fn]);
  }
  close() {
    this.closed = true;
  }
  emit(ev: AssistantEvent) {
    for (const fn of this.handlers.get(ev.kind) ?? []) fn({ data: JSON.stringify(ev) });
  }
  onopen: (() => void) | null = null;
  drop() {
    this.onerror?.();
  }
}

const ev = (seq: number, kind: string, payload: Record<string, unknown> = {}): AssistantEvent => ({ seq, kind, payload, created_at: new Date(0).toISOString() });
const ID = "5b1d2f3a-0000-4000-8000-000000000001";

beforeEach(() => {
  FakeSource.all = [];
  vi.spyOn(assistant, "streamEvents").mockImplementation((id, after) => new FakeSource(`${id}?after=${after}`) as unknown as EventSource);
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  delete document.documentElement.dataset.wardynBase;
});

describe("what the stream is opened with", () => {
  it("asks for the session and the cursor it holds", () => {
    const stop = openComposerStream({ sessionId: ID, after: 7, onEvents: () => {}, delayMs: () => 0 });
    expect(FakeSource.all[0].url).toBe(`${ID}?after=7`);
    stop();
  });
});

describe("resuming", () => {
  it("reopens after a drop from the last seq it delivered, and delivers no event twice", async () => {
    vi.useFakeTimers();
    const seen: number[] = [];
    const stop = openComposerStream({ sessionId: ID, onEvents: (e) => seen.push(...e.map((x) => x.seq)), delayMs: () => 0 });
    FakeSource.all[0].emit(ev(1, "text", { text: "a" }));
    FakeSource.all[0].emit(ev(2, "text", { text: "b" }));
    FakeSource.all[0].drop();
    expect(FakeSource.all[0].closed).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(FakeSource.all).toHaveLength(2);
    expect(FakeSource.all[1].url).toBe(`${ID}?after=2`);
    // A replay of what was already delivered is dropped.
    FakeSource.all[1].emit(ev(2, "text", { text: "b" }));
    FakeSource.all[1].emit(ev(3, "text", { text: "c" }));
    expect(seen).toEqual([1, 2, 3]);
    stop();
    vi.useRealTimers();
  });

  it("keeps the connection open for a stored error event and delivers the text that follows it", async () => {
    vi.useFakeTimers();
    const seen: string[] = [];
    const stop = openComposerStream({ sessionId: ID, onEvents: (e) => seen.push(...e.map((x) => `${x.seq}:${x.kind}`)), delayMs: () => 0 });
    FakeSource.all[0].emit(ev(1, "error", { code: "provider_unreachable", message: "The model did not answer." }));
    FakeSource.all[0].emit(ev(2, "text", { text: "back again" }));
    await vi.advanceTimersByTimeAsync(0);
    expect(seen).toEqual(["1:error", "2:text"]);
    expect(FakeSource.all).toHaveLength(1);
    expect(FakeSource.all[0].closed).toBe(false);
    stop();
    vi.useRealTimers();
  });

  it("falls back to the poll when a stream opens and drops at once twice, as an ended session's does, and the poll tells it ended", async () => {
    const poll = vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [], state: "ended", letters: {} });
    const ended = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onEnded: ended, delayMs: () => 0 });
    for (let i = 0; i < 2; i++) {
      const src = FakeSource.all[FakeSource.all.length - 1];
      src.onopen?.();
      src.drop();
      await new Promise((r) => setTimeout(r, 5));
    }
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(poll).toHaveBeenCalled();
    expect(FakeSource.all).toHaveLength(2);
    stop();
  });

  it("does not count a stream that was held open for a minute and then dropped as a failure", () => {
    vi.useFakeTimers();
    const poll = vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [], state: "ended", letters: {} });
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, delayMs: () => 0 });
    for (let i = 0; i < 4; i++) {
      const src = FakeSource.all[FakeSource.all.length - 1];
      src.onopen?.();
      vi.advanceTimersByTime(300_000);
      src.drop();
      vi.advanceTimersByTime(10);
    }
    expect(FakeSource.all).toHaveLength(5);
    expect(poll).not.toHaveBeenCalled();
    stop();
    vi.useRealTimers();
  });

  it("says the session ended at an end event on the stream, reads what the server stored after it, and stops once a poll says ended", async () => {
    const poll = vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [], state: "ended", letters: {} });
    const seen: number[] = [];
    const ending = vi.fn();
    const ended = vi.fn(() => expect(seen).toEqual([1, 2, 3]));
    const stop = openComposerStream({ sessionId: ID, onEvents: (e) => seen.push(...e.map((x) => x.seq)), onEnding: ending, onEnded: ended, delayMs: () => 0 });
    FakeSource.all[0].emit(ev(1, "text", { text: "the last reply" }));
    expect(ending).not.toHaveBeenCalled();
    FakeSource.all[0].emit(ev(2, "notice", { notice: "idle" }));
    expect(ending).toHaveBeenCalledTimes(1);
    expect(FakeSource.all[0].closed).toBe(false);
    // A message the server took between storing its idle notice and ending the session.
    FakeSource.all[0].emit(ev(3, "user_message", { text: "one more thing" }));
    // The server closes the stream once the session is ended with nothing left.
    FakeSource.all[0].drop();
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(poll).toHaveBeenCalledWith(ID, 3);
    expect(FakeSource.all).toHaveLength(1);
    expect(ending).toHaveBeenCalledTimes(1);
    stop();
  });

  it("closes its source when stopped", () => {
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, delayMs: () => 0 });
    stop();
    expect(FakeSource.all[0].closed).toBe(true);
  });
});

describe("the long-poll fallback", () => {
  it("takes over after a stream that gives nothing twice, resumes from the cursor and stops when the session ended", async () => {
    vi.useFakeTimers();
    const poll = vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [ev(4, "text", { text: "d" })], state: "ended", letters: { "Person A": "Alice" } });
    const seen: number[] = [];
    const ended = vi.fn();
    const letters = vi.fn();
    const stop = openComposerStream({ sessionId: ID, after: 3, onEvents: (e) => seen.push(...e.map((x) => x.seq)), onEnded: ended, onLetters: letters, delayMs: () => 0 });
    FakeSource.all[0].drop();
    await vi.advanceTimersByTimeAsync(0);
    FakeSource.all[1].drop();
    await vi.advanceTimersByTimeAsync(0);
    expect(poll).toHaveBeenCalledWith(ID, 3);
    expect(seen).toEqual([4]);
    expect(ended).toHaveBeenCalledTimes(1);
    expect(letters).toHaveBeenCalledWith({ "Person A": "Alice" });
    stop();
    vi.useRealTimers();
  });

  it("keeps reading while an ended session's pages are full, and says it ended on the short one", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    const full = Array.from({ length: 48 }, (_, i) => ev(i + 1, "text", { text: `m${i + 1}` }));
    const last = [ev(49, "text", { text: "the last message" })];
    const poll = vi
      .spyOn(assistant, "pollEvents")
      .mockResolvedValueOnce({ events: full, state: "ended", letters: {} })
      .mockResolvedValueOnce({ events: last, state: "ended", letters: {} });
    const seen: number[] = [];
    const ended = vi.fn(() => expect(seen).toContain(49));
    const stop = openComposerStream({ sessionId: ID, onEvents: (e) => seen.push(...e.map((x) => x.seq)), onEnded: ended, delayMs: () => 0 });
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(poll.mock.calls.map((c) => c[1])).toEqual([0, 48]);
    expect(seen).toHaveLength(49);
    stop();
  });

  it("says the session ended at the first ended page, full or not, while the next page is still on its way", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    const full = Array.from({ length: 48 }, (_, i) => ev(i + 1, "text", { text: `m${i + 1}` }));
    let last: (page: AssistantEventsPage) => void = () => undefined;
    const poll = vi
      .spyOn(assistant, "pollEvents")
      .mockResolvedValueOnce({ events: full, state: "ended", letters: {} })
      .mockImplementationOnce(() => new Promise((ok) => (last = ok)));
    const ending = vi.fn();
    const ended = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onEnding: ending, onEnded: ended, delayMs: () => 0 });
    await vi.waitFor(() => expect(poll).toHaveBeenCalledTimes(2));
    // Nothing more may be sent to it, and the last reply is still to be read.
    expect(ending).toHaveBeenCalledTimes(1);
    expect(ended).not.toHaveBeenCalled();
    last({ events: [ev(49, "text", { text: "the last message" })], state: "ended", letters: {} });
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(ending).toHaveBeenCalledTimes(1);
    stop();
  });

  it("says the session ended at a page with its end event while the server still calls it live, and reads on until the server says ended", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    let next: (page: AssistantEventsPage) => void = () => undefined;
    const poll = vi
      .spyOn(assistant, "pollEvents")
      .mockResolvedValueOnce({ events: [ev(1, "notice", { notice: "idle" })], state: "ready", letters: {} })
      .mockImplementationOnce(() => new Promise((ok) => (next = ok)));
    const seen: number[] = [];
    const ending = vi.fn();
    const ended = vi.fn(() => expect(seen).toEqual([1, 2]));
    const stop = openComposerStream({ sessionId: ID, onEvents: (e) => seen.push(...e.map((x) => x.seq)), onEnding: ending, onEnded: ended, delayMs: () => 0 });
    await vi.waitFor(() => expect(poll).toHaveBeenCalledTimes(2));
    expect(ending).toHaveBeenCalledTimes(1);
    expect(ended).not.toHaveBeenCalled();
    // A message the server took between storing its idle notice and ending the session.
    next({ events: [ev(2, "user_message", { text: "one more thing" })], state: "ended", letters: {} });
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(poll.mock.calls.map((c) => c[1])).toEqual([0, 1]);
    stop();
  });

  it("polls straight away when the browser has no streaming fetch", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    const poll = vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [], state: "ended", letters: {} });
    const ended = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onEnded: ended, delayMs: () => 0 });
    await vi.waitFor(() => expect(ended).toHaveBeenCalled());
    expect(poll).toHaveBeenCalledWith(ID, 0);
    stop();
  });

  it("reads a poll answer whose letters are null as no letters", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    vi.spyOn(assistant, "pollEvents").mockResolvedValue({ events: [], state: "ended", letters: null });
    const letters = vi.fn();
    const ended = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onLetters: letters, onEnded: ended, delayMs: () => 0 });
    await vi.waitFor(() => expect(ended).toHaveBeenCalledTimes(1));
    expect(letters).toHaveBeenCalledWith({});
    stop();
  });

  it("reports a poll that keeps failing instead of looping forever", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    vi.spyOn(assistant, "pollEvents").mockRejectedValue(new Error("down"));
    const failed = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onFailed: failed, delayMs: () => 0 });
    await vi.waitFor(() => expect(failed).toHaveBeenCalledTimes(1));
    stop();
  });

  it("says where it stopped when the poll gives up, so a new read picks up there", async () => {
    vi.stubGlobal("ReadableStream", undefined);
    vi.spyOn(assistant, "pollEvents")
      .mockResolvedValueOnce({ events: [ev(3, "state", { state: "starting" })], state: "starting", letters: {} })
      .mockRejectedValue(new Error("down"));
    const failed = vi.fn();
    const stop = openComposerStream({ sessionId: ID, onEvents: () => {}, onFailed: failed, delayMs: () => 0 });
    await vi.waitFor(() => expect(failed).toHaveBeenCalledTimes(1));
    expect(failed).toHaveBeenCalledWith(expect.any(Error), 3);
    stop();
  });
});

describe("restoreLetters", () => {
  it("leaves the text alone when the session has no letters", () => {
    expect(restoreLetters("Person A asked", null)).toBe("Person A asked");
  });

  it("puts names back for display, longest label first, and leaves other text alone", () => {
    const letters = { "Person A": "Alice", "Person AA": "Zed" };
    expect(restoreLetters("Person A asked, Person AA agreed, Person B stayed", letters)).toBe("Alice asked, Zed agreed, Person B stayed");
  });
});

describe("foldEvents", () => {
  it("builds the chat, joins a turn's text pieces, pairs a tool call with its result and its dry-run mark", () => {
    const s = foldEvents(EMPTY_COMPOSER, [
      ev(1, "state", { state: "ready" }),
      ev(2, "user_message", { text: "hello", turn: "x" }),
      ev(3, "text", { text: "Hel" }),
      ev(4, "text", { text: "lo" }),
      ev(5, "tool_call", { name: "read", input: "unit Payments" }),
      ev(6, "tool_record", { name: "read", ok: true, dry_run: true }),
      ev(7, "tool_result", { name: "read", ok: true, summary: "1 ceiling" }),
      ev(8, "turn_end", { usage: { input_tokens: 10, output_tokens: 4 } }),
    ]);
    expect(s.ready).toBe(true);
    expect(s.items.map((i) => i.kind)).toEqual(["user", "assistant", "tool"]);
    expect(s.items[1]).toMatchObject({ text: "Hello" });
    expect(s.items[2]).toMatchObject({ name: "read", args: "unit Payments", result: "1 ceiling", ok: true, dryRun: true });
    expect(s.turns).toEqual([{ gen: 0, seq: 8, usage: { input_tokens: 10, output_tokens: 4 } }]);
    expect(s.lastSeq).toBe(8);
  });

  it("reads a turn end's usage from its nested counts, or the flat form's published counts, never its turn_seq", () => {
    const s = foldEvents(EMPTY_COMPOSER, [
      ev(1, "turn_end", { turn_seq: 17 }),
      ev(2, "turn_end", { turn_seq: 18, input_tokens: 4, output_tokens: 2, cache_read_input_tokens: 1 }),
      ev(3, "turn_end", { turn_seq: 19, usage: { input_tokens: 9 } }),
    ]);
    expect(s.turns.map((t) => t.usage)).toEqual([{}, { input_tokens: 4, output_tokens: 2, cache_read_input_tokens: 1 }, { input_tokens: 9 }]);
  });

  it("keeps a proposal, replaces it with the next, and notes the provider error, the tools error and the end", () => {
    let s = foldEvents(EMPTY_COMPOSER, [ev(1, "proposal", { parts: [{ section: "image", value: "node-20-dev" }], dropped: [{ host: "a.example", unit: "Payments" }] })]);
    expect(s.proposal).toEqual({ parts: [{ section: "image", value: "node-20-dev" }], dropped: [{ host: "a.example", field: undefined, unit: "Payments" }] });
    s = foldEvents(s, [ev(2, "proposal", { parts: [], dropped: [] }), ev(3, "notice", { notice: "provider_error" }), ev(4, "error", { code: "tools_unavailable", status: 404 }), ev(5, "state", { state: "ended" })]);
    expect(s.proposal).toEqual({ parts: [], dropped: [] });
    expect([s.providerError, s.toolsUnavailable, s.ended]).toEqual([true, true, true]);
  });

  it("keeps a carried chat apart from the next session: its seqs restart at 1 and nothing joins or pairs across them", () => {
    const first = foldEvents(EMPTY_COMPOSER, [
      ev(1, "user_message", { text: "one" }),
      ev(2, "text", { text: "old reply" }),
      ev(3, "tool_call", { name: "read", input: "a" }),
      ev(4, "turn_end", { usage: { input_tokens: 1 } }),
    ]);
    const next = foldEvents({ ...EMPTY_COMPOSER, gen: first.gen + 1, items: first.items }, [
      ev(1, "user_message", { text: "two" }),
      ev(2, "text", { text: "new reply" }),
      ev(3, "tool_result", { name: "read", ok: true, summary: "late" }),
    ]);
    expect(next.items.map((i) => `${i.gen}-${i.kind}-${i.seq}`)).toEqual(["0-user-1", "0-assistant-2", "0-tool-3", "1-user-1", "1-assistant-2", "1-tool-3"]);
    expect(next.items[1]).toMatchObject({ text: "old reply" });
    expect(next.items[2]).toMatchObject({ result: "", ok: null });
    expect(new Set(next.items.map((i) => `${i.gen}-${i.kind}-${i.seq}`)).size).toBe(next.items.length);
  });

  it("ignores an event at or before its cursor", () => {
    const s = foldEvents(EMPTY_COMPOSER, [ev(2, "text", { text: "a" })]);
    expect(foldEvents(s, [ev(2, "text", { text: "a" }), ev(1, "text", { text: "z" })]).items).toHaveLength(1);
  });
});

describe("what the fold carries for the editors", () => {
  it("keeps the server's from_build_file mark on a part, only when it is true", () => {
    const s = foldEvents(EMPTY_COMPOSER, [
      ev(1, "proposal", {
        parts: [
          { section: "image", value: "node", from_build_file: true },
          { section: "tools", value: ["git"], from_build_file: "true" },
          { section: "barrier", value: "vm", note: "from a build file" },
        ],
        dropped: [],
      }),
    ]);
    expect(s.proposal?.parts.map((p) => p.from_build_file)).toEqual([true, undefined, undefined]);
  });

  it("keeps the approvals count a left-out entry carries, and no other value for it", () => {
    const s = foldEvents(EMPTY_COMPOSER, [
      ev(1, "proposal", { parts: [], dropped: [{ host: "a.example", code: "outside_ceiling", unit: "Payments", admin_change_approvals: 2 }, { host: "b.example", admin_change_approvals: "2" }] }),
    ]);
    expect(s.proposal?.dropped.map((d) => d.admin_change_approvals)).toEqual([2, undefined]);
  });

  it("holds the build files an event names, names and sizes only, until the session moves on", () => {
    let s = foldEvents(EMPTY_COMPOSER, [ev(1, "state", { state: "fetching" }), ev(2, "build_files", { files: [{ name: "Dockerfile", bytes: 812, text: "FROM x" }], skipped: ["Makefile"], held_back: [".npmrc"] })]);
    expect(s.buildFiles).toEqual({ files: [{ name: "Dockerfile", bytes: 812 }], skipped: ["Makefile"], held_back: [".npmrc"] });
    s = foldEvents(s, [ev(3, "state", { state: "ready" })]);
    expect(s.buildFiles).toBeNull();
  });

  it("turns a person_edit into one system line naming each field once, with no value", () => {
    const s = foldEvents(EMPTY_COMPOSER, [
      ev(1, "person_edit", { changed: [{ field: "allowed_domains", value: '["secret.example"]' }, { field: "allowed_domains", value: "x" }, { field: "image", value: "y" }] }),
      ev(2, "person_edit", { changed: [] }),
    ]);
    expect(s.items).toEqual([{ kind: "system", gen: 0, seq: 1, fields: ["allowed_domains", "image"] }]);
    expect(JSON.stringify(s.items)).not.toContain("secret.example");
  });

  it("writes the line once when the same event arrives again", () => {
    const e = ev(1, "person_edit", { changed: [{ field: "image", value: "y" }] });
    expect(foldEvents(foldEvents(EMPTY_COMPOSER, [e]), [e]).items).toHaveLength(1);
  });
});
