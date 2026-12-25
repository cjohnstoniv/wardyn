/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi } from "vitest";
import { asJson, asNoContent, errEnvelope, errText, HttpError, wfetch } from "./core";

// The envelope's second field. `{"error":"…"}` is what every non-2xx carries;
// a few refusals a console surface ACTS on add `"reason":"<class>"` —
// `model_credential` and `git_credential` (#386), the create-time refusals
// the New Run rail answers with a sign-in/connect dialog. The class has to
// survive asJson's HttpError, and a body without one has to read as ""
// (never undefined) so callers compare with === and nothing else changes for
// the ten errText callers. `org` (#386, review finding F1) is the same shape,
// carried only by the git_credential envelope.
describe("errEnvelope / asJson — the envelope's machine-readable reason", () => {
  it('{"error":"x","reason":"model_credential"} -> an HttpError carrying both', async () => {
    const res = new Response(JSON.stringify({ error: "x", reason: "model_credential" }), { status: 422 });
    const err = await asJson(res).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(HttpError);
    expect((err as HttpError).status).toBe(422);
    expect((err as HttpError).message).toBe("x");
    expect((err as HttpError).reason).toBe("model_credential");
  });

  it("asJson keeps the envelope's sentence as `said`, and none for a raw body or a bare status text", async () => {
    const said = async (res: Response) => ((await asJson(res).catch((e: unknown) => e)) as HttpError).said;
    expect(await said(new Response(JSON.stringify({ error: "Token store is restarting." }), { status: 503 }))).toBe("Token store is restarting.");
    expect(await said(new Response("upstream timed out", { status: 504 }))).toBe("");
    expect(await said(new Response("", { status: 403, statusText: "Forbidden" }))).toBe("");
    // An unclassified 500 names its handler ("list elevation offers"), not a sentence.
    expect(await said(new Response(JSON.stringify({ error: "list elevation offers", reason: "internal_error" }), { status: 500 }))).toBe("");
  });

  it("wfetch's answered 401 carries no sentence: \"Unauthorized\" is the status word", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({ error: "session expired" }), { status: 401 })));
    try {
      const err = (await wfetch("/governance/requests").catch((e: unknown) => e)) as HttpError;
      expect(err.message).toBe("Unauthorized");
      expect(err.said).toBe("");
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('{"error":"x"} -> reason "" (the envelope every other refusal sends)', async () => {
    const res = new Response(JSON.stringify({ error: "x" }), { status: 422 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.message).toBe("x");
    expect(err.reason).toBe("");
  });

  it("a git_credential refusal's cause rides the HttpError; absent is empty", async () => {
    const withCause = new Response(JSON.stringify({ error: "x", reason: "git_credential", cause: "token_expired" }), { status: 422 });
    expect(((await asJson(withCause).catch((e: unknown) => e)) as HttpError).cause).toBe("token_expired");
    const bare = new Response(JSON.stringify({ error: "x", reason: "git_credential" }), { status: 422 });
    expect(((await asJson(bare).catch((e: unknown) => e)) as HttpError).cause).toBe("");
  });

  it("a refusal's detail rides the HttpError; absent is absent", async () => {
    const withDetail = new Response(JSON.stringify({ error: "x", reason: "start_at_invalid", detail: "clock_change" }), { status: 400 });
    expect(((await asJson(withDetail).catch((e: unknown) => e)) as HttpError).detail).toBe("clock_change");
    const bare = new Response(JSON.stringify({ error: "x", reason: "start_at_invalid" }), { status: 400 });
    expect(((await asJson(bare).catch((e: unknown) => e)) as HttpError).detail).toBeUndefined();
  });

  it("a non-string reason is ignored, never rendered", async () => {
    const res = new Response(JSON.stringify({ error: "x", reason: 42 }), { status: 422 });
    expect(await errEnvelope(res)).toEqual({ message: "x", reason: "", org: "", provider: "", kind: "", tool: "", cause: "", field: "" });
  });

  it("a raw (non-envelope) body carries no reason", async () => {
    const res = new Response("plain", { status: 500 });
    expect(await errEnvelope(res)).toEqual({ message: "plain", reason: "", org: "", provider: "", kind: "", tool: "", cause: "", field: "" });
  });

  it('{"error":"…","reason":"git_credential","org":"…"} -> an HttpError carrying the org', async () => {
    // ticket: F1
    const res = new Response(
      JSON.stringify({ error: "not connected", reason: "git_credential", org: "https://dev.azure.com/contoso" }),
      { status: 422 },
    );
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.reason).toBe("git_credential");
    expect(err.org).toBe("https://dev.azure.com/contoso");
  });

  it("a non-string org is ignored, never rendered", async () => {
    const res = new Response(JSON.stringify({ error: "x", org: 42 }), { status: 422 });
    expect(await errEnvelope(res)).toEqual({ message: "x", reason: "", org: "", provider: "", kind: "", tool: "", cause: "", field: "" });
  });

  it('{"error":"…","provider":"corp","kind":"custom_endpoint"} -> an HttpError naming the refused provider and kind (#532, #535, #543)', async () => {
    const res = new Response(
      JSON.stringify({ error: "refused", reason: "model_credential", provider: "corp", kind: "custom_endpoint" }),
      { status: 422 },
    );
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.provider).toBe("corp");
    expect(err.kind).toBe("custom_endpoint");
    expect(new HttpError(422, "x").provider).toBe("");
    expect(new HttpError(422, "x").kind).toBe("");
  });

  it('{"error":"…","tool":"claude-code"} -> an HttpError naming the harness the refusal is about', async () => {
    const res = new Response(JSON.stringify({ error: "refused", reason: "harness_not_installed", tool: "claude-code" }), { status: 422 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.tool).toBe("claude-code");
    expect(new HttpError(422, "x").tool).toBe("");
  });

  it('{"error":"…","field":"machine_kind"} -> an HttpError naming the request field the refusal is about', async () => {
    const res = new Response(JSON.stringify({ error: "refused", reason: "placement_capability", field: "machine_kind" }), { status: 422 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.field).toBe("machine_kind");
    const bad = new Response(JSON.stringify({ error: "refused", field: 7 }), { status: 422 });
    expect(((await asJson(bad).catch((e: unknown) => e)) as HttpError).field).toBe("");
    expect(new HttpError(422, "x").field).toBe("");
  });

  it('{"error":"…","feature":"inbound"} -> an HttpError naming the capability feature the refusal is about', async () => {
    const res = new Response(JSON.stringify({ error: "refused", reason: "capability_feature", feature: "inbound" }), { status: 403 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.feature).toBe("inbound");
    const bad = new Response(JSON.stringify({ error: "refused", feature: 7 }), { status: 403 });
    expect(((await asJson(bad).catch((e: unknown) => e)) as HttpError).feature).toBeUndefined();
    expect(new HttpError(403, "x").feature).toBeUndefined();
  });

  it("errText is the envelope's message, byte for byte", async () => {
    const res = new Response(JSON.stringify({ error: "x", reason: "model_credential" }), { status: 422 });
    expect(await errText(res)).toBe("x");
  });

  it("an HttpError built without a reason reads \"\"", () => {
    expect(new HttpError(404, "gone").reason).toBe("");
  });
});

// deny-f4: a governance refusal's `policy` rides the envelope into the HttpError.
describe("errEnvelope / asJson — the envelope's policy reference", () => {
  it("parses policy into the HttpError", async () => {
    const policy = { source: "unit", name: "Contractors", owner: "Platform Security", request_url: "https://example.com/a" };
    const res = new Response(JSON.stringify({ error: "x", reason: "governance_unit", policy }), { status: 403 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.policy).toEqual(policy);
  });

  it("is absent when the envelope has none, or carries a malformed one", async () => {
    for (const body of [{ error: "x" }, { error: "x", policy: "nope" }, { error: "x", policy: { owner: "o" } }]) {
      const err = (await asJson(new Response(JSON.stringify(body), { status: 403 })).catch((e: unknown) => e)) as HttpError;
      expect(err.policy).toBeUndefined();
    }
  });

  it("keeps only string contact fields", async () => {
    const res = new Response(JSON.stringify({ error: "x", policy: { source: "deployment", owner: 7, email: "a@example.com" } }), { status: 403 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.policy).toEqual({ source: "deployment", email: "a@example.com" });
  });
});

describe("asNoContent — a 2xx with no body", () => {
  it("passes a 204", async () => {
    await expect(asNoContent(new Response(null, { status: 204 }))).resolves.toBeUndefined();
  });

  it("throws the refusal as asJson does, reason included", async () => {
    const res = new Response(JSON.stringify({ error: "nope", reason: "runner_pools_unavailable" }), { status: 501 });
    const err = (await asNoContent(res).catch((e: unknown) => e)) as HttpError;
    expect(err).toBeInstanceOf(HttpError);
    expect(err.status).toBe(501);
    expect(err.message).toBe("nope");
    expect(err.reason).toBe("runner_pools_unavailable");
  });
});

describe("errEnvelope — the host-capacity 503", () => {
  it("shows the sentence and carries the code as the reason", async () => {
    const res = new Response(
      JSON.stringify({ error: "host_capacity_refused", reason: "load1=150.00 > 100", message: "this host is too busy (load1=150.00 > 100) — retry in 30 seconds" }),
      { status: 503 },
    );
    const env = await errEnvelope(res);
    expect(env.message).toBe("this host is too busy (load1=150.00 > 100) — retry in 30 seconds");
    expect(env.reason).toBe("host_capacity_refused");
  });
});

describe("asJson — a re-home 409's drive version", () => {
  it("keeps drive_updated_at as the server's own string", async () => {
    const version = "2026-01-02T03:04:05.123456Z";
    const res = new Response(JSON.stringify({ error: "x", reason: "user_drive_rehome_invalid", drive_updated_at: version }), { status: 409 });
    const err = (await asJson(res).catch((e: unknown) => e)) as HttpError;
    expect(err.driveUpdatedAt).toBe(version);
  });
});
