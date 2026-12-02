/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's wire: every struct in internal/api's walls_types.go and walls_stream.go has a TS mirror in
// walls-view.ts with the same json tags, and each call reaches its route with GET. The Go side is read from source.

import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setToken } from "./core";
import { wallsRateLimited, wallsView } from "./walls-view";

function repoRoot(): string {
  let dir = resolve(process.cwd());
  for (let i = 0; i < 8; i++) {
    if (existsSync(join(dir, "go.mod"))) return dir;
    dir = dirname(dir);
  }
  throw new Error("go.mod not found");
}

const root = repoRoot();
const read = (p: string) => readFileSync(join(root, p), "utf8");

function goJSONTags(src: string, structName: string): string[] {
  const m = new RegExp(`type\\s+${structName}\\s+struct\\s*\\{([\\s\\S]*?)\\n\\}`).exec(src);
  if (!m) throw new Error(`struct ${structName} not found`);
  return [...m[1].matchAll(/json:"([^",]+)(?:,[^"]*)?"/g)].map((t) => t[1]).filter((t) => t !== "-");
}

// The tags a struct marks omitempty: exactly the keys its mirror makes optional.
function goOmitEmpty(src: string, structName: string): string[] {
  const m = new RegExp(`type\\s+${structName}\\s+struct\\s*\\{([\\s\\S]*?)\\n\\}`).exec(src)!;
  return [...m[1].matchAll(/json:"([^",]+),[^"]*omitempty[^"]*"/g)].map((t) => t[1]);
}

const stripComments = (src: string) => src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/\/\/.*$/gm, "");

function tsBody(src: string, iface: string): string {
  const m = new RegExp(`export\\s+interface\\s+${iface}\\b[^{]*\\{([\\s\\S]*?)\\n\\}`).exec(stripComments(src));
  if (!m) throw new Error(`interface ${iface} not found`);
  return m[1];
}
const tsKeys = (src: string, iface: string): string[] => [...tsBody(src, iface).matchAll(/^\s*([a-z0-9_]+)\??\s*:/gm)].map((k) => k[1]);
const tsOptional = (src: string, iface: string): string[] => [...tsBody(src, iface).matchAll(/^\s*([a-z0-9_]+)\?\s*:/gm)].map((k) => k[1]);

const TYPES_GO = "internal/api/walls_types.go";
const STREAM_GO = "internal/api/walls_stream.go";
const STRUCTS: [string, string[]][] = [
  [
    TYPES_GO,
    [
      "WallsTopology",
      "WallsTopologyPage",
      "WallsRuns",
      "WallsEdges",
      "WallsEdge",
      "WallsHost",
      "WallsUnit",
      "WallsUnitCandidate",
      "WallsSubject",
      "WallsUnitRuns",
      "WallsRunItem",
      "WallsCounters",
      "WallsUnitCounters",
      "WallsElsewhere",
      "WallsBoundary",
      "WallsRestrictionRef",
      "WallsDevices",
      "WallsPool",
      "WallsSite",
      "WallsGate",
      "RunWalls",
      "RunWallsLayer",
      "RunWallsPath",
      "RunWallsPathReason",
      "RunWallsStruck",
      "RunWallsRemovedBy",
      "RunWallsGrant",
      "RunWallsHold",
      "RunWallsDoor",
      "RunWallsExit",
      "RunWallsInner",
    ],
  ],
  [STREAM_GO, ["WallsFrame", "WallsFrameRun", "WallsFrameHost", "WallsFrameSample", "WallsFrameOverflow", "WallsFrameFidelity", "WallsNotice"]],
];
const TS = read("ui/src/app/lib/api/walls-view.ts");

describe("walls view wire: json tags", () => {
  it("covers every wire struct the two Go files declare", () => {
    for (const [file, names] of STRUCTS) {
      const declared = [...read(file).matchAll(/^type\s+([A-Z]\w*)\s+struct\b/gm)].map((m) => m[1]);
      expect(new Set(declared), file).toEqual(new Set(names));
    }
  });

  for (const [file, names] of STRUCTS) {
    for (const name of names) {
      it(`${name}: the Go tag set equals the TS key set, optional exactly where omitempty`, () => {
        const src = read(file);
        const tags = goJSONTags(src, name);
        expect(tags.length).toBeGreaterThan(0);
        expect(new Set(tsKeys(TS, name))).toEqual(new Set(tags));
        expect(new Set(tsOptional(TS, name))).toEqual(new Set(goOmitEmpty(src, name)));
      });
    }
  }
});

let fetchMock: ReturnType<typeof vi.fn>;
const ok = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });
beforeEach(() => {
  fetchMock = vi.fn().mockImplementation(async () => ok({}));
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => vi.unstubAllGlobals());

const sentPath = (call = 0): string => String(fetchMock.mock.calls[call][0]);
const sentMethod = (call = 0): string => String(fetchMock.mock.calls[call][1]?.method);

describe("walls view calls", () => {
  it("topology: GET /walls/topology with its query", async () => {
    await wallsView.topology({ window: "15m", edges: "full", limit: 200 });
    expect(sentPath()).toBe("/api/v1/walls/topology?window=15m&edges=full&limit=200");
    expect(sentMethod()).toBe("GET");
  });

  it("topologyPage: GET /walls/topology with the cursor", async () => {
    await wallsView.topologyPage("c/1+2", "full");
    expect(sentPath()).toBe("/api/v1/walls/topology?cursor=c%2F1%2B2&edges=full");
    expect(sentMethod()).toBe("GET");
  });

  it("run: GET /runs/{id}/walls, the cursor only when given", async () => {
    await wallsView.run("run/1");
    await wallsView.run("r1", "40");
    expect(sentPath(0)).toBe("/api/v1/runs/run%2F1/walls");
    expect(sentPath(1)).toBe("/api/v1/runs/r1/walls?cursor=40");
    expect(sentMethod(0)).toBe("GET");
    expect(sentMethod(1)).toBe("GET");
  });

  // A walls stream answered through the mocked fetch: each call to `answer` makes a live response whose body the test
  // writes to, and which errors when the request is aborted, as a real fetch's does.
  const enc = new TextEncoder();
  interface Live {
    init: RequestInit;
    send(chunk: string): void;
    end(): void;
  }
  const lives: Live[] = [];
  const answer = (init: RequestInit): Response => {
    let ctl!: ReadableStreamDefaultController<Uint8Array>;
    const body = new ReadableStream<Uint8Array>({ start: (c) => void (ctl = c) });
    init.signal?.addEventListener("abort", () => ctl.error(new DOMException("aborted", "AbortError")));
    lives.push({ init, send: (chunk) => ctl.enqueue(enc.encode(chunk)), end: () => ctl.close() });
    return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
  };
  const handlers = () => {
    const got: string[] = [];
    return {
      got,
      on: {
        frame: (f: { window_ms: number }) => got.push(`frame:${f.window_ms}`),
        notice: (n: { action: string }) => got.push(`notice:${n.action}`),
        gap: () => got.push("gap"),
        open: () => got.push("open"),
        error: (closed: boolean) => got.push(`error:${closed}`),
      },
    };
  };
  const frameBlock = (id: string) => `id: ${id}\nevent: frame\ndata: ${JSON.stringify({ t: "x", window_ms: 1000, runs: [] })}\n\n`;
  const headerOf = (call: number, name: string) => new Headers(fetchMock.mock.calls[call][1]?.headers).get(name);

  describe("on a console signed in with a bearer token and no cookie", () => {
    beforeEach(() => {
      lives.length = 0;
      setToken("tok-123");
      fetchMock.mockImplementation(async (_url: string, init: RequestInit) => answer(init));
    });
    afterEach(() => setToken(null));

    it("openRunStream: the request carries the token, its URL none, frames reach the handlers, and close aborts it", async () => {
      const { got, on } = handlers();
      const close = wallsView.openRunStream("r 1", on);
      await vi.waitFor(() => expect(got).toEqual(["open"]));
      expect(sentPath()).toBe("/api/v1/runs/r%201/walls/stream");
      expect(sentPath()).not.toMatch(/tok|token/i);
      expect(headerOf(0, "Authorization")).toBe("Bearer tok-123");
      expect(headerOf(0, "Accept")).toBe("text/event-stream");
      expect(fetchMock.mock.calls[0][1]?.credentials).toBe("include");
      lives[0].send(`${frameBlock("1")}event: frame\ndata: {not json\n\nevent: notice\ndata: ${JSON.stringify({ action: "decide", run_id: "r 1" })}\n\n: keepalive\n\nevent: gap\ndata: {}\n\n`);
      await vi.waitFor(() => expect(got).toEqual(["open", "frame:1000", "notice:decide", "gap"]));
      expect(lives[0].init.signal?.aborted).toBe(false);
      close();
      expect(lives[0].init.signal?.aborted).toBe(true);
      await new Promise((r) => setTimeout(r, 20));
      expect(got).toEqual(["open", "frame:1000", "notice:decide", "gap"]);
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    it("openOrgStream: the same, on /walls/stream", async () => {
      const { got, on } = handlers();
      const close = wallsView.openOrgStream(on);
      await vi.waitFor(() => expect(got).toEqual(["open"]));
      expect(sentPath()).toBe("/api/v1/walls/stream");
      expect(headerOf(0, "Authorization")).toBe("Bearer tok-123");
      lives[0].send(frameBlock("1"));
      await vi.waitFor(() => expect(got).toEqual(["open", "frame:1000"]));
      close();
      expect(lives[0].init.signal?.aborted).toBe(true);
    });

    it("a stream that ends reports a reconnect, reopens after the server's retry from the last id, and opens again", async () => {
      const { got, on } = handlers();
      const close = wallsView.openRunStream("r1", on);
      await vi.waitFor(() => expect(got).toEqual(["open"]));
      lives[0].send(`retry: 5\n${frameBlock("7")}`);
      lives[0].end();
      await vi.waitFor(() => expect(got).toEqual(["open", "frame:1000", "error:false", "open"]));
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(headerOf(0, "Last-Event-ID")).toBeNull();
      expect(headerOf(1, "Last-Event-ID")).toBe("7");
      expect(headerOf(1, "Authorization")).toBe("Bearer tok-123");
      close();
    });

    it.each([
      ["a 403", () => new Response(JSON.stringify({ error: "no" }), { status: 403, headers: { "Content-Type": "application/json" } })],
      ["a 401", () => new Response(JSON.stringify({ error: "no" }), { status: 401, headers: { "Content-Type": "application/json" } })],
      ["a 429", () => new Response("slow", { status: 429, headers: { "Retry-After": "5" } })],
      ["a 200 that is not a stream", () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })],
    ])("%s is a closed stream, and it is not reopened by itself", async (_name, refuse) => {
      fetchMock.mockImplementation(async () => refuse());
      const { got, on } = handlers();
      wallsView.openOrgStream(on);
      await vi.waitFor(() => expect(got).toEqual(["error:true"]));
      await new Promise((r) => setTimeout(r, 30));
      expect([got, fetchMock.mock.calls.length]).toEqual([["error:true"], 1]);
    });

    it("a handler that throws is reported and the stream carries on: later frames arrive, with no reopen", async () => {
      const log = vi.spyOn(console, "error").mockImplementation(() => {});
      const seen: number[] = [];
      let first = true;
      const close = wallsView.openRunStream("r1", {
        frame: (f) => {
          if (first) {
            first = false;
            throw new Error("boom");
          }
          seen.push(f.window_ms);
        },
        notice() {},
        gap() {},
        open() {},
        error: () => seen.push(-1),
      });
      await vi.waitFor(() => expect(lives).toHaveLength(1));
      lives[0].send(frameBlock("1") + frameBlock("2"));
      await vi.waitFor(() => expect(seen).toEqual([1000]));
      expect(log).toHaveBeenCalledTimes(1);
      expect(fetchMock).toHaveBeenCalledTimes(1);
      close();
      log.mockRestore();
    });

    it("a network failure is a reconnect, not a closed stream", async () => {
      fetchMock.mockRejectedValueOnce(new TypeError("Failed to fetch")).mockImplementation(async (_url: string, init: RequestInit) => answer(init));
      const { got, on } = handlers();
      const close = wallsView.openRunStream("r1", on);
      await vi.waitFor(() => expect(got).toEqual(["error:false"]));
      close();
    });
  });
});

describe("wallsRateLimited", () => {
  const limited = (headers: Record<string, string>) =>
    new Response(JSON.stringify({ error: "Too many requests", reason: "walls_rate_limited" }), {
      status: 429,
      headers: { "content-type": "application/json", ...headers },
    });

  it("a 429 with Retry-After: 10 waits 10 seconds; one with no header waits 60", async () => {
    fetchMock.mockImplementationOnce(async () => limited({ "Retry-After": "10" }));
    const e10 = await wallsView.topology().catch((e: unknown) => e);
    expect(wallsRateLimited(e10)).toBe(10);
    fetchMock.mockImplementationOnce(async () => limited({}));
    const e60 = await wallsView.run("r1").catch((e: unknown) => e);
    expect(wallsRateLimited(e60)).toBe(60);
  });

  it("anything else is not a rate limit", async () => {
    fetchMock.mockImplementationOnce(async () => new Response(JSON.stringify({ error: "no", reason: "walls_view_unavailable" }), { status: 503 }));
    const e = await wallsView.topology().catch((x: unknown) => x);
    expect(wallsRateLimited(e)).toBeNull();
    expect(wallsRateLimited(new Error("x"))).toBeNull();
  });
});
