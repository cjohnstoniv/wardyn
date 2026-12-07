/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { approvalNotify } from "./approval-notify";
import { setExpectedPrincipal } from "./core";

// A test send is a write: it names the person this tab confirmed, so a cookie another tab switched to someone else is
// refused by the server before anything is sent. An answer that does not read as a test result is rejected rather
// than shown as one.
describe("approvalNotify.sendTest", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  const ok = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
  const at = new Date().toISOString();

  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    setExpectedPrincipal("");
  });

  it("POSTs the channel's id with the expected-principal header", async () => {
    setExpectedPrincipal("alice@example.com");
    fetchMock.mockResolvedValue(ok({ channel: "sec-oncall", accepted: true, at }));
    expect(await approvalNotify.sendTest("sec-oncall")).toEqual({ channel: "sec-oncall", accepted: true, at });
    const [url, init] = fetchMock.mock.calls[0];
    expect(new URL(String(url), "http://x").pathname).toMatch(/\/approval-notify\/channels\/sec-oncall\/test$/);
    expect(init.method).toBe("POST");
    expect(new Headers(init.headers).get("X-Wardyn-Expected-Principal")).toBe(encodeURIComponent("alice@example.com"));
  });

  it("encodes the id in the path", async () => {
    fetchMock.mockResolvedValue(ok({ channel: "a/b", accepted: true, at }));
    await approvalNotify.sendTest("a/b");
    expect(String(fetchMock.mock.calls[0][0])).toContain("/channels/a%2Fb/test");
  });

  it.each([
    ["no accepted", { channel: "ops", at }],
    ["a non-boolean accepted", { channel: "ops", accepted: "yes", at }],
    ["no timestamp", { channel: "ops", accepted: true }],
    ["an unreadable timestamp", { channel: "ops", accepted: true, at: "soon" }],
    ["another channel", { channel: "other", accepted: true, at }],
    ["a non-string error", { channel: "ops", accepted: false, error: 503, at }],
    ["null", null],
  ])("rejects a 200 with %s as an unreadable answer", async (_name, body) => {
    fetchMock.mockResolvedValue(ok(body));
    await expect(approvalNotify.sendTest("ops")).rejects.toBeInstanceOf(SyntaxError);
  });
});
