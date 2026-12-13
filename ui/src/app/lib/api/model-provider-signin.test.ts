/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { aheadByHours } from "../test-clock";
import { awsUnreachableHost, modelProviderSignIn } from "./model-provider-signin";

const RENEWS = aheadByHours(10);
const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

describe("the server sign-in's answers", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("maps a done reply's account, role and renewal, and a failed one's AWS code", async () => {
    fetchMock.mockResolvedValueOnce(
      json(200, { flow: "server", state: "done", account_id: "4821", account_name: "prod", role_name: "Invoke", renews_until: RENEWS }),
    );
    const done = await modelProviderSignIn.pollSignIn("p", "s1");
    expect([done.state, done.accountId, done.accountName, done.roleName, done.renewsUntil]).toEqual(["done", "4821", "prod", "Invoke", RENEWS]);
    fetchMock.mockResolvedValueOnce(json(200, { flow: "server", state: "failed", reason: "aws_refused", aws_code: "InvalidGrantException" }));
    expect((await modelProviderSignIn.pollSignIn("p", "s1")).awsCode).toBe("InvalidGrantException");
  });

  it("keeps the host a 503 aws_signin_unreachable names, from the poll and from the POST", async () => {
    const body = { error: "unreachable", reason: "aws_signin_unreachable", host: "oidc.us-east-1.amazonaws.com" };
    fetchMock.mockResolvedValueOnce(json(503, body)).mockResolvedValueOnce(json(503, body));
    const polled = await modelProviderSignIn.pollSignIn("p", "s1").catch((e: unknown) => e);
    const posted = await modelProviderSignIn.startSignIn("p").catch((e: unknown) => e);
    expect(awsUnreachableHost(polled)).toBe("oidc.us-east-1.amazonaws.com");
    expect(awsUnreachableHost(posted)).toBe("oidc.us-east-1.amazonaws.com");
  });

  it("names no host when the envelope names none", async () => {
    fetchMock.mockResolvedValueOnce(json(503, { error: "unreachable", reason: "aws_signin_unreachable" }));
    expect(awsUnreachableHost(await modelProviderSignIn.pollSignIn("p", "s1").catch((e: unknown) => e))).toBe("");
  });
});
