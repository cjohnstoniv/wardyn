/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The signed-in person's half of #1508: claim an invitation, and mint, list and revoke the tokens of a
// service identity they sponsor. A claim or a mint answers the token's plaintext once; this module hands it
// to the caller and keeps nothing.
import type {
  ApiToken,
  ClaimInvitationRequest,
  Invitation,
  MintMyTokenRequest,
  MintServiceTokenRequest,
  ServiceIdentity,
} from "../types/service-identities";
import { asJson, asNoContent, LIST_LIMIT, unwrapList, wfetch, withLimit } from "./core";

const tokensPath = (name: string) => `/me/service-identities/${encodeURIComponent(name)}/tokens`;

// Both routes page by limit and offset and set X-Wardyn-Truncated while more remain; a list that stops at one
// page hides active identities behind retired ones.
async function readAll<T>(path: string): Promise<T[]> {
  const all: T[] = [];
  for (;;) {
    const res = await wfetch(`${path}${path.includes("?") ? "&" : "?"}limit=${LIST_LIMIT}&offset=${all.length}`, { method: "GET" });
    const page = unwrapList<T>(await asJson<unknown>(res));
    all.push(...page);
    if (page.length === 0 || res.headers.get("X-Wardyn-Truncated") !== "true") return all;
  }
}

export const serviceIdentities = {
  // GET /api/v1/me/invitations -> the caller's own pending invitations.
  async listMyInvitations(): Promise<Invitation[]> {
    return unwrapList<Invitation>(await asJson<unknown>(await wfetch(withLimit("/me/invitations"), { method: "GET" })));
  },

  // GET /api/v1/me/tokens -> the caller's own tokens (no plaintext). The claim card reads it for the name of
  // the token an invitation replaces, which the invitation carries by id only.
  async listMyTokens(): Promise<ApiToken[]> {
    return readAll<ApiToken>("/me/tokens");
  },

  // POST /api/v1/me/tokens -> 201 with the caller's own new token, `token` holding the plaintext.
  async mintMyToken(body: MintMyTokenRequest): Promise<ApiToken> {
    return asJson<ApiToken>(await wfetch("/me/tokens", { method: "POST", asPerson: true, body: JSON.stringify(body) }));
  },

  // DELETE /api/v1/me/tokens/{id} -> 204; any other answer throws.
  async revokeMyToken(id: string): Promise<void> {
    await asNoContent(await wfetch(`/me/tokens/${encodeURIComponent(id)}`, { method: "DELETE", asPerson: true }));
  },

  // POST /api/v1/me/invitations/{id}/claim -> 201 with the new token, `token` holding the plaintext.
  async claimInvitation(id: string, body: ClaimInvitationRequest): Promise<ApiToken> {
    return asJson<ApiToken>(
      await wfetch(`/me/invitations/${encodeURIComponent(id)}/claim`, { method: "POST", asPerson: true, body: JSON.stringify(body) }),
    );
  },

  // GET /api/v1/me/service-identities -> the identities the caller sponsors, retired ones included.
  async listMine(): Promise<ServiceIdentity[]> {
    return readAll<ServiceIdentity>("/me/service-identities");
  },

  // GET /api/v1/service-identities -> every identity, retired ones included (security tier): the Bind namespace dialog's choices.
  async listAll(): Promise<ServiceIdentity[]> {
    return readAll<ServiceIdentity>("/service-identities");
  },

  // GET /api/v1/service-identities?sponsor= -> every identity that person sponsors or co-sponsors, retired ones
  // included, every page (security tier): the People drawer's sign-out lists them beside the "Also suspend these
  // services" box and suspends them. A daemon older than the filter ignores ?sponsor= and answers every identity, so
  // each row is kept only when the person is its sponsor or one of its co-sponsors.
  async listSponsoredBy(sponsor: string): Promise<ServiceIdentity[]> {
    const rows = await readAll<ServiceIdentity>(`/service-identities?sponsor=${encodeURIComponent(sponsor)}`);
    return rows.filter((r) => r.sponsor === sponsor || (r.co_sponsors ?? []).some((c) => c.sponsor === sponsor));
  },

  // GET /api/v1/service-identities/{name} -> the identity as it stands now (security tier).
  async get(name: string): Promise<ServiceIdentity> {
    return asJson<ServiceIdentity>(await wfetch(`/service-identities/${encodeURIComponent(name)}`, { method: "GET" }));
  },

  // PATCH /api/v1/service-identities/{name} {"suspended":true} -> 200: the existing suspend. It refuses the identity's
  // tokens and ends its runs, running or waiting; a 500 can follow a suspend that committed when ending runs failed.
  async suspend(name: string): Promise<ServiceIdentity> {
    return asJson<ServiceIdentity>(
      await wfetch(`/service-identities/${encodeURIComponent(name)}`, { method: "PATCH", asPerson: true, body: JSON.stringify({ suspended: true }) }),
    );
  },

  // POST /api/v1/me/service-identities/{name}/tokens -> 201 with the new token, `token` holding the plaintext.
  async mintToken(name: string, body: MintServiceTokenRequest): Promise<ApiToken> {
    return asJson<ApiToken>(await wfetch(tokensPath(name), { method: "POST", asPerson: true, body: JSON.stringify(body) }));
  },

  // GET /api/v1/me/service-identities/{name}/tokens -> the identity's tokens, revoked and expired included, newest
  // first, every page: an older active token behind newer history must still be seen and revoked.
  async listTokens(name: string): Promise<ApiToken[]> {
    return readAll<ApiToken>(tokensPath(name));
  },

  // DELETE /api/v1/me/service-identities/{name}/tokens/{id} -> 204; any other answer throws.
  async revokeToken(name: string, id: string): Promise<void> {
    await asNoContent(await wfetch(`${tokensPath(name)}/${encodeURIComponent(id)}`, { method: "DELETE" }));
  },
};
