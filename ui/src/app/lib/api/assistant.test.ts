/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The assistant client: PUT sends the GET's ETag as If-Match and the block as JSON; a 200 is applied, a 202
// carrying a pending_change is held (never an applied save), and a stale save is an HttpError.
import { describe, it, expect, vi, afterEach, beforeEach } from "vitest";
import { assistant, assistantSessionHeader } from "./assistant";
import { HttpError, setExpectedPrincipal, setToken } from "./core";

afterEach(() => vi.unstubAllGlobals());

const BLOCK = { compose: true, review: false, run_history_counts: false, never_sent_kinds: [], providers: [] };
const CHANGE = { id: "c1", target_kind: "assistant_settings", op: "replace", target_key: "assistant", state: "pending" };

function stubFetch(status: number, body: unknown, headers: Record<string, string> = {}) {
  const fetchMock = vi.fn(async () => new Response(JSON.stringify(body), { status, headers }));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const sent = (fetchMock: ReturnType<typeof stubFetch>) => {
  const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
  return { url, init, headers: new Headers(init.headers) };
};

describe("assistant client", () => {
  it("getAssistantSettings returns the block with the ETag", async () => {
    const f = stubFetch(200, BLOCK, { ETag: '"a1"' });
    await expect(assistant.getAssistantSettings()).resolves.toEqual({ settings: BLOCK, etag: '"a1"' });
    expect(sent(f).url).toContain("/assistant/settings");
  });

  it("putAssistantSettings sends If-Match and the block, and maps a 200 to applied", async () => {
    const f = stubFetch(200, BLOCK, { ETag: '"a2"' });
    await expect(assistant.putAssistantSettings(BLOCK, '"a1"')).resolves.toEqual({ applied: { settings: BLOCK, etag: '"a2"' } });
    const { init, headers } = sent(f);
    expect(init.method).toBe("PUT");
    expect(headers.get("If-Match")).toBe('"a1"');
    expect(JSON.parse(init.body as string)).toEqual(BLOCK);
  });

  it("maps a 202 with a pending_change to held, carrying the change", async () => {
    stubFetch(202, { pending_change: CHANGE });
    const result = await assistant.putAssistantSettings(BLOCK, '"a1"');
    expect(result).toEqual({ held: CHANGE });
    expect("applied" in result).toBe(false);
  });

  it("a stale save is an HttpError, not a result", async () => {
    stubFetch(412, { error: "stale", reason: "assistant_settings_invalid" });
    await expect(assistant.putAssistantSettings(BLOCK, '"old"')).rejects.toBeInstanceOf(HttpError);
  });

  it("getMyAssistant asks for the purpose", async () => {
    const f = stubFetch(200, { state: "off" });
    await expect(assistant.getMyAssistant("review")).resolves.toEqual({ state: "off" });
    expect(sent(f).url).toContain("/me/assistant?purpose=review");
  });
});

describe("assistant client: the editor's calls", () => {
  it("assistantSessionHeader names the session in the one header a save carries", () => {
    expect(assistantSessionHeader("s-1")).toEqual({ "X-Wardyn-Assistant-Session": "s-1" });
  });

  it("postEdits posts the draft and what changed to the session as the person", async () => {
    const f = stubFetch(202, { seq: 4 });
    await expect(assistant.postEdits("s 1", { draft: { allowed_domains: ["a.example"] }, changed: [{ field: "allowed_domains", value: '["a.example"]' }] })).resolves.toEqual({ seq: 4 });
    const { url, init } = sent(f);
    expect(url).toContain("/assistant/sessions/s%201/edits");
    expect(init.method).toBe("POST");
    expect(JSON.parse(init.body as string)).toEqual({ draft: { allowed_domains: ["a.example"] }, changed: [{ field: "allowed_domains", value: '["a.example"]' }] });
  });

  it("postChecks posts the target and the draft, and returns the server's answer as it is", async () => {
    const answer = { valid: true, errors: [], review: null, risk: null, approvals_needed: 2, dropped: [] };
    setExpectedPrincipal("alice@example.com");
    const f = stubFetch(200, answer);
    await expect(assistant.postChecks({ target_kind: "unit", target: "u-1", draft: { name: "Payments" } })).resolves.toEqual(answer);
    const { url, init } = sent(f);
    expect(url).toContain("/assistant/checks");
    expect(JSON.parse(init.body as string)).toEqual({ target_kind: "unit", target: "u-1", draft: { name: "Payments" } });
  });

  it("confirmBuildFiles posts the preview digest to the session's confirm route", async () => {
    const f = stubFetch(200, { id: "s-1", state: "starting", preview_digest: "d2" });
    await expect(assistant.confirmBuildFiles("s-1", "d1")).resolves.toMatchObject({ preview_digest: "d2" });
    const { url, init } = sent(f);
    expect(url).toContain("/assistant/sessions/s-1/build-files/confirm");
    expect(JSON.parse(init.body as string)).toEqual({ preview_digest: "d1" });
  });

  it("confirmBuildFiles keeps the stale preview's reason on a 409", async () => {
    stubFetch(409, { error: "changed", reason: "assistant_preview_stale" });
    await expect(assistant.confirmBuildFiles("s-1", "old")).rejects.toMatchObject({ status: 409, reason: "assistant_preview_stale" });
  });

  it("createSession sends the workspace and repository source and no address", async () => {
    const f = stubFetch(200, { id: "s-1", state: "fetching", provider: "p", model: "m", letters: {} });
    await assistant.createSession({ purpose: "compose", target: { kind: "template" }, preview_digest: "d1", workspace_id: "w-1", repo: "github.com/example-org/payments-ledger" });
    const body = JSON.parse(sent(f).init.body as string) as Record<string, unknown>;
    expect(body).toMatchObject({ workspace_id: "w-1", repo: "github.com/example-org/payments-ledger" });
    expect(Object.keys(body)).not.toContain("url");
  });

  it("postReplay posts the draft to /assistant/replay as the person and reads the answer by the server's own field names", async () => {
    const answer = { RunsInScope: 5, RunsCounted: 4, Truncated: false, WouldRefuse: 1, WouldAllow: 0, NotComparable: 0, Hosts: null, Runs: null, computed: true, basis: "proposed_rules_only" };
    setExpectedPrincipal("alice@example.com");
    const f = stubFetch(200, answer);
    await expect(assistant.postReplay({ target_kind: "unit", target: "u1", draft: { name: "n" } })).resolves.toEqual(answer);
    const { url, init, headers } = sent(f);
    expect(url).toMatch(/\/assistant\/replay$/);
    expect(init.method).toBe("POST");
    expect(headers.get("X-Wardyn-Expected-Principal")).toBe(encodeURIComponent("alice@example.com"));
    setExpectedPrincipal("");
    expect(JSON.parse(init.body as string)).toEqual({ target_kind: "unit", target: "u1", draft: { name: "n" } });
  });
});

describe("assistant.streamEvents on a console signed in with a bearer token and no cookie", () => {
  const enc = new TextEncoder();
  interface Live {
    init: RequestInit;
    send(chunk: string): void;
    end(): void;
  }
  let lives: Live[];
  let fetchMock: ReturnType<typeof vi.fn>;
  const live = (init: RequestInit): Response => {
    let ctl!: ReadableStreamDefaultController<Uint8Array>;
    const body = new ReadableStream<Uint8Array>({ start: (c) => void (ctl = c) });
    init.signal?.addEventListener("abort", () => ctl.error(new DOMException("aborted", "AbortError")));
    lives.push({ init, send: (chunk) => ctl.enqueue(enc.encode(chunk)), end: () => ctl.close() });
    return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
  };
  const block = (seq: number, kind: string) => `id: ${seq}\nevent: ${kind}\ndata: ${JSON.stringify({ seq, kind })}\n\n`;
  const headerOf = (name: string) => new Headers((fetchMock.mock.calls[0][1] as RequestInit).headers).get(name);

  beforeEach(() => {
    lives = [];
    setToken("tok-123");
    fetchMock = vi.fn(async (_url: string, init: RequestInit) => live(init));
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => {
    setToken(null);
    delete document.documentElement.dataset.wardynBase;
  });

  it("sends the token in a header and none in the URL, delivers each event by its type, and close aborts the request", async () => {
    document.documentElement.dataset.wardynBase = "/wardyn";
    const es = assistant.streamEvents("s 1", 4);
    const got: string[] = [];
    es.onopen = () => void got.push("open");
    es.onerror = () => void got.push("error");
    es.addEventListener("text", (m) => void got.push(`text:${(m as MessageEvent<string>).data}`));
    es.addEventListener("turn_end", (m) => void got.push(`turn_end:${(m as MessageEvent<string>).data}`));
    await vi.waitFor(() => expect(got).toEqual(["open"]));
    expect(String(fetchMock.mock.calls[0][0])).toBe("/wardyn/api/v1/assistant/sessions/s%201/events?after=4");
    expect(String(fetchMock.mock.calls[0][0])).not.toMatch(/tok|token/i);
    expect(headerOf("Authorization")).toBe("Bearer tok-123");
    expect(headerOf("Accept")).toBe("text/event-stream");
    lives[0].send(`${block(5, "text")}: keepalive\n\n${block(6, "turn_end")}event: other\ndata: {}\n\n`);
    await vi.waitFor(() => expect(got).toEqual(["open", `text:${JSON.stringify({ seq: 5, kind: "text" })}`, `turn_end:${JSON.stringify({ seq: 6, kind: "turn_end" })}`]));
    expect(lives[0].init.signal?.aborted).toBe(false);
    es.close();
    expect(lives[0].init.signal?.aborted).toBe(true);
    await new Promise((r) => setTimeout(r, 20));
    expect(got).toHaveLength(3);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("delivers a stored event named error as an event, keeps the stream open and delivers the text after it", async () => {
    const es = assistant.streamEvents("s1", 0);
    const got: string[] = [];
    es.onerror = () => void got.push("onerror");
    es.addEventListener("error", (m) => void got.push(`error:${(m as MessageEvent<string>).data}`));
    es.addEventListener("text", (m) => void got.push(`text:${(m as MessageEvent<string>).data}`));
    await vi.waitFor(() => expect(lives).toHaveLength(1));
    lives[0].send(block(1, "error") + block(2, "text"));
    await vi.waitFor(() => expect(got).toHaveLength(2));
    expect(got).toEqual([`error:${JSON.stringify({ seq: 1, kind: "error" })}`, `text:${JSON.stringify({ seq: 2, kind: "text" })}`]);
    expect(lives[0].init.signal?.aborted).toBe(false);
    await new Promise((r) => setTimeout(r, 30));
    expect([got.includes("onerror"), fetchMock.mock.calls.length]).toEqual([false, 1]);
    es.close();
  });

  it("a stream that ends says so once, and does not reopen by itself", async () => {
    const es = assistant.streamEvents("s1", 0);
    const errors: number[] = [];
    es.onerror = () => void errors.push(1);
    await vi.waitFor(() => expect(lives).toHaveLength(1));
    lives[0].end();
    await vi.waitFor(() => expect(errors).toEqual([1]));
    await new Promise((r) => setTimeout(r, 30));
    expect([errors, fetchMock.mock.calls.length]).toEqual([[1], 1]);
  });

  it.each([
    ["a 401", () => new Response(JSON.stringify({ error: "no" }), { status: 401, headers: { "Content-Type": "application/json" } })],
    ["a 403", () => new Response("no", { status: 403 })],
    ["a 200 that is not a stream", () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })],
  ])("%s is one error and no reopen", async (_name, refuse) => {
    fetchMock.mockImplementation(async () => refuse());
    const es = assistant.streamEvents("s1", 0);
    const log: string[] = [];
    es.onopen = () => void log.push("open");
    es.onerror = () => void log.push("error");
    await vi.waitFor(() => expect(log).toEqual(["error"]));
    await new Promise((r) => setTimeout(r, 30));
    expect([log, fetchMock.mock.calls.length]).toEqual([["error"], 1]);
  });

  it("a listener that throws does not stop the events after it", async () => {
    const es = assistant.streamEvents("s1", 0);
    const seen: string[] = [];
    es.addEventListener("text", (m) => {
      seen.push((m as MessageEvent<string>).data);
      if (seen.length === 1) throw new Error("boom");
    });
    await vi.waitFor(() => expect(lives).toHaveLength(1));
    // The runtime reports a listener's throw to the window; the test keeps it from failing the run.
    const swallow = (e: ErrorEvent) => e.preventDefault();
    window.addEventListener("error", swallow);
    lives[0].send(block(1, "text") + block(2, "text"));
    await vi.waitFor(() => expect(seen).toHaveLength(2));
    window.removeEventListener("error", swallow);
    es.close();
  });
});
