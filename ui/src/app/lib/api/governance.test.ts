/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A profile save names the assistant session its draft came from, and only when there is one.
import { afterEach, describe, expect, it, vi } from "vitest";
import { assistantSessionHeader } from "./assistant";
import { setExpectedPrincipal } from "./core";
import { governance, type GovernanceUnitInput } from "./governance";

afterEach(() => {
  vi.unstubAllGlobals();
  setExpectedPrincipal("");
});

const INPUT: GovernanceUnitInput = { name: "Payments", ceiling: { allowed_domains: [], first_use_approval: "deny_with_review", min_confinement_class: "CC2" }, limits: {} };
const stub = () => {
  const fetchMock = vi.fn(async () => new Response(JSON.stringify({ unit: { id: "u1" }, warnings: [] }), { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
};
const headersOf = (f: ReturnType<typeof stub>, i: number) => new Headers((f.mock.calls[i] as unknown as [string, RequestInit])[1].headers);

describe("profile saves", () => {
  it.each([
    ["createProfile", (h?: Record<string, string>) => governance.createProfile(INPUT, h)],
    ["updateProfile", (h?: Record<string, string>) => governance.updateProfile("u1", INPUT, h)],
  ])("%s carries the session header when given and none otherwise, and still names the person", async (_name, save) => {
    setExpectedPrincipal("alice@example.com");
    const f = stub();
    await save(assistantSessionHeader("s-1"));
    await save();
    expect(headersOf(f, 0).get("X-Wardyn-Assistant-Session")).toBe("s-1");
    expect(headersOf(f, 0).get("X-Wardyn-Expected-Principal")).toBe(encodeURIComponent("alice@example.com"));
    expect(headersOf(f, 1).has("X-Wardyn-Assistant-Session")).toBe(false);
  });
});
