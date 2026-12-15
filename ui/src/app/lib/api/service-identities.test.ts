/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { HttpError } from "./core";
import { serviceIdentities } from "./service-identities";

// Each call is reached through fetch stubbed at the global, so the request the console really sends is pinned.
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

function stub(response: Response) {
  const fetchMock = vi.fn().mockResolvedValue(response);
  vi.stubGlobal("fetch", fetchMock);
  return () => {
    const [url, init] = fetchMock.mock.calls[0];
    return { url: String(url), method: init.method as string, body: init.body as string | undefined };
  };
}

describe("serviceIdentities - request shape", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("listMyInvitations GETs /me/invitations and turns null into []", async () => {
    const sent = stub(json(null));
    expect(await serviceIdentities.listMyInvitations()).toEqual([]);
    expect(sent()).toMatchObject({ url: "/api/v1/me/invitations?limit=1000", method: "GET" });
  });

  it("listSponsoredBy asks the admin list for one sponsor, every page, with the principal escaped", async () => {
    const sent = stub(json([{ name: "nightly-build", sponsor: "dana@corp.example" }]));
    expect(await serviceIdentities.listSponsoredBy("dana@corp.example")).toEqual([{ name: "nightly-build", sponsor: "dana@corp.example" }]);
    expect(sent()).toMatchObject({ url: "/api/v1/service-identities?sponsor=dana%40corp.example&limit=1000&offset=0", method: "GET" });
  });

  // A daemon older than the ?sponsor= filter answers every identity, page by page. Only the person's own identities are
  // kept, as sponsor or co-sponsor, whichever page they are on, so the sign-out never offers or suspends another's.
  it("listSponsoredBy keeps only the person's identities when the daemon ignores the sponsor filter", async () => {
    const others = Array.from({ length: 1000 }, (_, i) => ({ name: `other-${i}`, sponsor: "sam@corp.example" }));
    others[3] = { name: "own-first-page", sponsor: "dana@corp.example" };
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify(others), { status: 200, headers: { "Content-Type": "application/json", "X-Wardyn-Truncated": "true" } }),
      )
      .mockResolvedValueOnce(
        json([
          { name: "later-other", sponsor: "sam@corp.example", co_sponsors: [{ sponsor: "lee@corp.example", since: "2026-11-01T00:00:00Z" }] },
          { name: "later-co", sponsor: "sam@corp.example", co_sponsors: [{ sponsor: "dana@corp.example", since: "2026-11-01T00:00:00Z" }] },
          { name: "later-name-alike", sponsor: "dana@corp.example.evil" },
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);
    const got = await serviceIdentities.listSponsoredBy("dana@corp.example");
    expect(got.map((r) => r.name)).toEqual(["own-first-page", "later-co"]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("suspend PATCHes the existing suspend, and get reads the identity back", async () => {
    const sentPatch = stub(json({ name: "nightly-build", state: "suspended" }));
    expect(await serviceIdentities.suspend("nightly-build")).toMatchObject({ state: "suspended" });
    expect(sentPatch()).toMatchObject({ url: "/api/v1/service-identities/nightly-build", method: "PATCH", body: '{"suspended":true}' });
    const sentGet = stub(json({ name: "nightly-build", state: "active" }));
    expect(await serviceIdentities.get("nightly-build")).toMatchObject({ state: "active" });
    expect(sentGet()).toMatchObject({ url: "/api/v1/service-identities/nightly-build", method: "GET" });
  });

  it("listMyTokens GETs /me/tokens", async () => {
    const sent = stub(json([{ id: "t1", name: "ci-old-key" }]));
    expect(await serviceIdentities.listMyTokens()).toEqual([{ id: "t1", name: "ci-old-key" }]);
    expect(sent()).toMatchObject({ url: "/api/v1/me/tokens?limit=1000&offset=0", method: "GET" });
  });

  // /me/tokens lists newest first and sets X-Wardyn-Truncated while more remain: an active token behind a full page
  // of newer history is on the second page.
  it("listMyTokens reads every page, so an active token past the first page is listed", async () => {
    const newer = Array.from({ length: 1000 }, (_, i) => ({ id: `new-${i}`, revoked_at: "2026-11-01T00:00:00Z" }));
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify(newer), { status: 200, headers: { "Content-Type": "application/json", "X-Wardyn-Truncated": "true" } }),
      )
      .mockResolvedValueOnce(json([{ id: "old-active", name: "ci-old-key" }]));
    vi.stubGlobal("fetch", fetchMock);
    const got = await serviceIdentities.listMyTokens();
    expect(got).toHaveLength(1001);
    expect(got.at(-1)).toEqual({ id: "old-active", name: "ci-old-key" });
    expect(fetchMock.mock.calls.map((c) => String(c[0]))).toEqual(["/api/v1/me/tokens?limit=1000&offset=0", "/api/v1/me/tokens?limit=1000&offset=1000"]);
  });

  it("mintMyToken POSTs to /me/tokens as the person, naming the inbound kind, and returns the plaintext once", async () => {
    const sent = stub(json({ id: "t1", token: "wdy_secret", principal: "dana" }, 201));
    const got = await serviceIdentities.mintMyToken({ name: "hook", ttl_seconds: 86400, kind: "inbound" });
    expect(got.token).toBe("wdy_secret");
    expect(sent()).toEqual({ url: "/api/v1/me/tokens", method: "POST", body: '{"name":"hook","ttl_seconds":86400,"kind":"inbound"}' });
  });

  it("revokeMyToken DELETEs one of the caller's tokens and accepts the 204", async () => {
    const sent = stub(new Response(null, { status: 204 }));
    await expect(serviceIdentities.revokeMyToken("t/1")).resolves.toBeUndefined();
    expect(sent()).toMatchObject({ url: "/api/v1/me/tokens/t%2F1", method: "DELETE" });
  });

  it("claimInvitation POSTs the name and ttl, and returns the plaintext once", async () => {
    const sent = stub(json({ id: "t1", token: "wdy_secret", name: "ci" }, 201));
    const got = await serviceIdentities.claimInvitation("i/1", { name: "ci", ttl_seconds: 3600 });
    expect(got.token).toBe("wdy_secret");
    expect(sent()).toEqual({ url: "/api/v1/me/invitations/i%2F1/claim", method: "POST", body: '{"name":"ci","ttl_seconds":3600}' });
  });

  it("listAll GETs /service-identities, the security tier's whole list", async () => {
    const sent = stub(json([{ name: "billing", state: "active" }]));
    expect(await serviceIdentities.listAll()).toHaveLength(1);
    expect(sent()).toMatchObject({ url: "/api/v1/service-identities?limit=1000&offset=0", method: "GET" });
  });

  it("listMine GETs /me/service-identities", async () => {
    const sent = stub(json([{ name: "ci-nightly", state: "active" }]));
    expect(await serviceIdentities.listMine()).toHaveLength(1);
    expect(sent()).toMatchObject({ url: "/api/v1/me/service-identities?limit=1000&offset=0", method: "GET" });
  });

  // Both routes page by limit and offset and set X-Wardyn-Truncated while more remain; the list includes retired
  // identities, so an active one past the first page must still be read.
  it.each([
    ["listMine", "/api/v1/me/service-identities", () => serviceIdentities.listMine()],
    ["listAll", "/api/v1/service-identities", () => serviceIdentities.listAll()],
  ])("%s reads every page, so an active identity past the first page is listed", async (_name, path, call) => {
    const retired = Array.from({ length: 1000 }, (_, i) => ({ name: `old-${i}`, state: "retired" }));
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify(retired), { status: 200, headers: { "Content-Type": "application/json", "X-Wardyn-Truncated": "true" } }),
      )
      .mockResolvedValueOnce(json([{ name: "zz-active", state: "active" }]));
    vi.stubGlobal("fetch", fetchMock);
    const got = await call();
    expect(got).toHaveLength(1001);
    expect(got.map((r) => r.name)).toContain("zz-active");
    expect(fetchMock.mock.calls.map((c) => String(c[0]))).toEqual([`${path}?limit=1000&offset=0`, `${path}?limit=1000&offset=1000`]);
  });

  it("mintToken POSTs to the identity's tokens and returns the plaintext once", async () => {
    const sent = stub(json({ id: "t1", token: "wdy_secret", principal: "service:ci-nightly" }, 201));
    const got = await serviceIdentities.mintToken("ci-nightly", { name: "deploy", ttl_seconds: 86400 });
    expect(got.token).toBe("wdy_secret");
    expect(sent()).toEqual({
      url: "/api/v1/me/service-identities/ci-nightly/tokens",
      method: "POST",
      body: '{"name":"deploy","ttl_seconds":86400}',
    });
  });

  it("listTokens GETs the identity's tokens", async () => {
    const sent = stub(json([{ id: "t1", name: "deploy" }]));
    expect(await serviceIdentities.listTokens("ci-nightly")).toEqual([{ id: "t1", name: "deploy" }]);
    expect(sent()).toMatchObject({ url: "/api/v1/me/service-identities/ci-nightly/tokens?limit=1000&offset=0", method: "GET" });
  });

  // The route lists newest first and sets X-Wardyn-Truncated while more remain: an active token behind a full page
  // of newer history is on the second page, and the panel must be able to revoke it.
  it("listTokens reads every page, so an active token past the first page is listed", async () => {
    const newer = Array.from({ length: 1000 }, (_, i) => ({ id: `new-${i}`, revoked_at: "2026-11-01T00:00:00Z" }));
    const path = "/api/v1/me/service-identities/ci-nightly/tokens";
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify(newer), { status: 200, headers: { "Content-Type": "application/json", "X-Wardyn-Truncated": "true" } }),
      )
      .mockResolvedValueOnce(json([{ id: "old-active", name: "deploy" }]));
    vi.stubGlobal("fetch", fetchMock);
    const got = await serviceIdentities.listTokens("ci-nightly");
    expect(got).toHaveLength(1001);
    expect(got.at(-1)).toEqual({ id: "old-active", name: "deploy" });
    expect(fetchMock.mock.calls.map((c) => String(c[0]))).toEqual([`${path}?limit=1000&offset=0`, `${path}?limit=1000&offset=1000`]);
  });

  it("revokeToken DELETEs one token and accepts the 204", async () => {
    const sent = stub(new Response(null, { status: 204 }));
    await expect(serviceIdentities.revokeToken("ci-nightly", "t1")).resolves.toBeUndefined();
    expect(sent()).toMatchObject({ url: "/api/v1/me/service-identities/ci-nightly/tokens/t1", method: "DELETE" });
  });

  it("a refusal throws the server's sentence and reason", async () => {
    stub(json({ error: "this service identity is suspended; its tokens cannot be minted", reason: "service_identity_inactive" }, 409));
    const err = await serviceIdentities.mintToken("ci-nightly", { name: "x" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HttpError);
    expect(err).toMatchObject({ status: 409, reason: "service_identity_inactive" });
    expect((err as HttpError).message).toContain("suspended");
  });
});
