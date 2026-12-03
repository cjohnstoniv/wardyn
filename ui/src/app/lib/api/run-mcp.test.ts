/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { HttpError } from "./core";
import { mcpSandboxOf, runMcp } from "./run-mcp";
import { aheadByHours } from "../test-clock";

afterEach(() => vi.unstubAllGlobals());

const ROW = { key: "docs-search", state: "ready", restarts: 1, updated_at: aheadByHours(-2) };

function stub(status: number, body: unknown) {
  const fn = vi.fn(async (_url: RequestInfo | URL, _init?: RequestInit) => new Response(JSON.stringify(body), { status }));
  vi.stubGlobal("fetch", fn);
  return fn;
}

describe("runMcp", () => {
  it("lists the run's servers", async () => {
    const fn = stub(200, { mcp_servers: [ROW] });
    await expect(runMcp.list("run 1")).resolves.toEqual([ROW]);
    const [url, init] = fn.mock.calls[0];
    expect(String(url)).toContain("/runs/run%201/mcp-servers");
    expect(init?.method).toBe("GET");
  });

  it("posts Restart and Stop to the server's own route and answers the list", async () => {
    const fn = stub(200, { mcp_servers: [ROW] });
    await expect(runMcp.restart("r1", "docs-search")).resolves.toEqual([ROW]);
    await expect(runMcp.stop("r1", "docs-search")).resolves.toEqual([ROW]);
    expect(String(fn.mock.calls[0][0])).toContain("/runs/r1/mcp-servers/docs-search/restart");
    expect(String(fn.mock.calls[1][0])).toContain("/runs/r1/mcp-servers/docs-search/stop");
    expect(fn.mock.calls.map((c) => c[1]?.method)).toEqual(["POST", "POST"]);
  });

  it("throws the served sentence and its reason on a refusal", async () => {
    stub(409, { error: "The sentence the server serves.", reason: "mcp_sandbox_run_ended" });
    const err = await runMcp.restart("r1", "docs-search").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HttpError);
    expect((err as HttpError).message).toBe("The sentence the server serves.");
    expect((err as HttpError).reason).toBe("mcp_sandbox_run_ended");
  });
});

describe("mcpSandboxOf", () => {
  it("reads the label of a row a server's sandbox made, and nothing for the agent's own", () => {
    expect(mcpSandboxOf({ host: "files.example.com", mcp_sandbox: "docs-search" })).toBe("docs-search");
    expect(mcpSandboxOf({ host: "files.example.com", mcp_server: "docs-search" })).toBe("");
    expect(mcpSandboxOf(undefined)).toBe("");
  });
});
