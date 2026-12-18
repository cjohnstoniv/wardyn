/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { credentials } from "./credentials";
import { requests } from "./governance-requests";
import { readTemplates } from "./templates-list";

// The three lists the server pages by limit and offset (X-Wardyn-Truncated while more remain) are read to
// their end: the first read sends no query, each later one asks for the largest page from the row after the
// last one read, and what is read once (counts, offers, where to publish) comes from the first page.
function page(body: unknown, more: boolean) {
  return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json", ...(more ? { "X-Wardyn-Truncated": "true" } : {}) } });
}
const urls = (fetchMock: ReturnType<typeof vi.fn>) => fetchMock.mock.calls.map(([u]) => String(u).replace(/^.*\/api\/v1/, ""));

describe("paged list readers", () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("reads every page of the credential inventory and keeps the fleet counts", async () => {
    const counts = { people: 3, credentials: 3, by_provider: { gw: 3 } };
    fetchMock
      .mockResolvedValueOnce(page({ credentials: [{ person: "a" }, { person: "b" }], counts }, true))
      .mockResolvedValueOnce(page({ credentials: [{ person: "c" }], counts }, false));
    const inv = await credentials.listInventory();
    expect(inv.credentials.map((r) => r.person)).toEqual(["a", "b", "c"]);
    expect(inv.counts).toEqual(counts);
    expect(urls(fetchMock)).toEqual(["/model-providers/credentials", "/model-providers/credentials?limit=1000&offset=2"]);
  });

  it("reads every page of the request inbox and keeps the first page's offers", async () => {
    fetchMock
      .mockResolvedValueOnce(page({ requests: [{ id: "r1" }, { id: "r2" }], offered: [{ unit_id: "u1" }], image_offered: true }, true))
      .mockResolvedValueOnce(page({ requests: [{ id: "r3" }], offered: [{ unit_id: "u1" }], image_offered: true }, false));
    const list = await requests.list();
    expect(list?.requests.map((r) => r.id)).toEqual(["r1", "r2", "r3"]);
    expect(list?.offered).toHaveLength(1);
    expect(list?.image_offered).toBe(true);
    expect(urls(fetchMock)).toEqual(["/governance/requests", "/governance/requests?limit=1000&offset=2"]);
  });

  it("keeps a credential once when a write between page reads shifts its row onto the next page", async () => {
    const counts = { people: 2, credentials: 3, by_provider: { gw: 3 } };
    const row = (person: string) => ({ person, provider: "gw" });
    fetchMock
      .mockResolvedValueOnce(page({ credentials: [row("a"), row("b")], counts }, true))
      .mockResolvedValueOnce(page({ credentials: [row("b"), row("c")], counts }, false));
    const inv = await credentials.listInventory();
    expect(inv.credentials.map((r) => r.person)).toEqual(["a", "b", "c"]);
  });

  it("keeps a request once when a new one shifts the last row of a page onto the next", async () => {
    fetchMock
      .mockResolvedValueOnce(page({ requests: [{ id: "r1" }, { id: "r2" }], offered: [], image_offered: false }, true))
      .mockResolvedValueOnce(page({ requests: [{ id: "r2" }, { id: "r3" }], offered: [], image_offered: false }, false));
    const list = await requests.list();
    expect(list?.requests.map((r) => r.id)).toEqual(["r1", "r2", "r3"]);
  });

  it("reads every page of the templates and keeps where the first page says to publish", async () => {
    const publish = { org: true, groups: [], groups_unverified: false };
    fetchMock
      .mockResolvedValueOnce(page({ templates: [{ id: "t1" }, { id: "t2" }], publish }, true))
      .mockResolvedValueOnce(page({ templates: [{ id: "t3" }], publish: { ...publish, org: false } }, false));
    const list = await readTemplates();
    expect(list.templates.map((t) => t.id)).toEqual(["t1", "t2", "t3"]);
    expect(list.publish.org).toBe(true);
    expect(urls(fetchMock)).toEqual(["/templates", "/templates?limit=1000&offset=2"]);
  });

  it("keeps a template once when a new one shifts the last row of a page onto the next", async () => {
    const publish = { org: true, groups: [], groups_unverified: false };
    fetchMock
      .mockResolvedValueOnce(page({ templates: [{ id: "t1" }, { id: "t2" }], publish }, true))
      .mockResolvedValueOnce(page({ templates: [{ id: "t2" }, { id: "t3" }], publish }, false));
    const list = await readTemplates();
    expect(list.templates.map((t) => t.id)).toEqual(["t1", "t2", "t3"]);
    expect(list.publish.org).toBe(true);
  });

  it("stops at a page with no rows even when the server says more remain", async () => {
    fetchMock.mockResolvedValue(page({ templates: [], publish: {} }, true));
    await readTemplates();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });
});
