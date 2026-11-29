/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's wire: every struct in internal/api's walls_types.go and walls_stream.go has a TS mirror in
// walls-view.ts with the same json tags, and each call reaches its route with GET. The Go side is read from source.

import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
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

  it("openRunStream: one EventSource on the run's stream, no token, closed only by its caller", () => {
    const made: FakeSource[] = [];
    class FakeSource extends EventTarget {
      static CLOSED = 2;
      readyState = 0;
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      closed = 0;
      constructor(public url: string) {
        super();
        made.push(this);
      }
      close() {
        this.closed++;
      }
    }
    vi.stubGlobal("EventSource", FakeSource);
    const got: string[] = [];
    const close = wallsView.openRunStream("r 1", {
      frame: (f) => got.push(`frame:${f.window_ms}`),
      notice: (n) => got.push(`notice:${n.action}`),
      gap: () => got.push("gap"),
      open: () => got.push("open"),
      error: (closed) => got.push(`error:${closed}`),
    });
    const es = made[0];
    expect(made).toHaveLength(1);
    expect(es.url).toBe("/api/v1/runs/r%201/walls/stream");
    expect(es.url).not.toMatch(/token/i);
    es.onopen?.();
    es.dispatchEvent(new MessageEvent("frame", { data: JSON.stringify({ t: "x", window_ms: 1000, runs: [] }) }));
    es.dispatchEvent(new MessageEvent("frame", { data: "{not json" }));
    es.dispatchEvent(new MessageEvent("notice", { data: JSON.stringify({ action: "decide", run_id: "r 1" }) }));
    es.dispatchEvent(new MessageEvent("gap", { data: "{}" }));
    es.onerror?.();
    es.readyState = FakeSource.CLOSED;
    es.onerror?.();
    expect(got).toEqual(["open", "frame:1000", "notice:decide", "gap", "error:false", "error:true"]);
    expect(es.closed).toBe(0);
    close();
    expect(es.closed).toBe(1);
  });

  it("openOrgStream: one EventSource whose URL ends with /walls/stream, closed only by its caller", () => {
    const made: { url: string; closed: number; close(): void }[] = [];
    class FakeSource extends EventTarget {
      static CLOSED = 2;
      readyState = 0;
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      closed = 0;
      constructor(public url: string) {
        super();
        made.push(this);
      }
      close() {
        this.closed++;
      }
    }
    vi.stubGlobal("EventSource", FakeSource);
    const close = wallsView.openOrgStream({ frame() {}, notice() {}, gap() {}, open() {}, error() {} });
    expect(made).toHaveLength(1);
    expect(made[0].url).toMatch(/\/walls\/stream$/);
    expect(made[0].url).not.toMatch(/runs|token/i);
    expect(made[0].closed).toBe(0);
    close();
    expect(made[0].closed).toBe(1);
  });

  it("openRunStream: with no EventSource it reports a closed stream and returns a no-op", () => {
    vi.stubGlobal("EventSource", undefined);
    const errors: boolean[] = [];
    const close = wallsView.openRunStream("r1", { frame() {}, notice() {}, gap() {}, open() {}, error: (c) => errors.push(c) });
    expect(errors).toEqual([true]);
    expect(() => close()).not.toThrow();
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
