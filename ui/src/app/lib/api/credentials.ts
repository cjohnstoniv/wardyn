/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Admin view: who holds a credential for each model provider (design F-1/F-2,
// CS-6 PR #1164 — internal/api/credential_inventory.go) and erasing a
// person's whole namespace (CS-5, design F-5/F-6 — internal/api/credential_erase.go).
// Both admin tiers read/act (K5-A); a member is refused at the route.
import type { TokenDisposition } from "../types/service-identities";
import { asJson, errText, HttpError, LIST_LIMIT, unwrapList, wfetch } from "./core";
import { readEveryPage } from "./pages";

export interface CredentialRow {
  person: string;
  /** The paired email (design F-2); absent when none is known. */
  email?: string;
  provider: string;
  /** The provider's display name (design F-2); absent for a provider the
   *  server no longer has a name for. */
  provider_name?: string;
  state: "stored" | "expired";
  store: "pg" | "vaultkv" | "azurekv";
  added_at: string;
  last_used_at?: string;
  expires_at?: string;
  /** The key domain the person's NEXT key is made in (M5 S3); absent when the deployment has no key-domain service. */
  key_domain?: string;
  /** Why: "user" | "group" | "all" | "default", or "conflict" when two groups name different domains. */
  key_domain_source?: "user" | "group" | "all" | "default" | "conflict";
  /** The group that named the domain, when key_domain_source is "group". */
  key_domain_group?: string;
}

export interface CredentialInventory {
  credentials: CredentialRow[];
  counts: { people: number; credentials: number; by_provider: Record<string, number> };
}

/** One token an admin created for another person (#1477): metadata only, never a value. */
export interface AdminMintedToken {
  id: string;
  principal: string;
  /** The owner's email; absent when none is known. */
  email?: string;
  /** The token's name. */
  name: string;
  /** The admin who created it. */
  minted_by: string;
  created_at: string;
  last_used_at?: string;
  revoked_at?: string;
  /** When the token stops authenticating; absent when it never expires. */
  expires_at?: string;
  /** Where the token stands (#1508); absent from a daemon that predates the field. */
  disposition?: TokenDisposition;
  /** The service identity the token was linked to, set on a moved token. */
  service_identity?: string;
  /** Set on a live token that authentication refuses for its owner: it authenticates nothing now. */
  owner_refused?: boolean;
}

/** An erasure's `not_erased`: names the erasure left out. A name can be another principal that has, or had, the person's tenant and object id, or an unbound name that more than one person may match; none is shown as a person or account of its own. */
export interface NotErased {
  subjects: string[];
  note: string;
}

export interface EraseResult {
  count: number;
  /** Rows under the person's destroyed principal key, unreadable now. */
  crypto_erased?: number;
  /** The rest of `count`: deleted only, gone to the backup horizon. */
  deleted?: number;
  store?: string;
  purged?: boolean;
  recoverable_days?: number;
  not_erased?: NotErased;
  /** An Azure DevOps token the erase tried to revoke may still work (Azure DevOps refused the revoke); detail says so. */
  tokens_revocation_failed?: boolean;
  detail?: string;
}

/** The credentials scope's sentence that an Azure DevOps token may still work, from either erase answer's credentials data. */
export function tokensNotRevoked(data: unknown): string | undefined {
  const c = data as { tokens_revocation_failed?: unknown; detail?: unknown } | undefined;
  return c?.tokens_revocation_failed === true && typeof c.detail === "string" ? c.detail : undefined;
}

/** The scopes POST /people/{principal}/erasure takes (internal/erasure). */
export type ErasureScope =
  | "credentials"
  | "audit_personal_fields"
  | "run_tasks"
  | "run_outputs"
  | "components"
  | "mask_copies"
  | "recordings"
  | "run_setups"
  | "runner_pools"
  | "member_drives";

/** The 200: every scope asked for finished. `outcome` maps each to "done". */
export interface PersonErasureResult {
  person: string;
  scopes: ErasureScope[];
  outcome: Record<string, string>;
  /** What each finished scope reported, keyed by scope. */
  detail: Record<string, unknown>;
  not_erased?: NotErased;
}

const TOKENS_NOT_REVOKED = "credential_erase_revoke_unfinished";

/** The 500 `erasure_incomplete` or the 503 `credential_erase_revoke_unfinished`: what finished and what is left,
 *  so a retry names the same scopes. */
export class ErasureIncomplete extends HttpError {
  done: string[];
  remaining: string[];
  /** Azure DevOps tokens made for the person's runs are still live; the message says so. */
  get tokensNotRevoked(): boolean {
    return this.reason === TOKENS_NOT_REVOKED;
  }
  constructor(message: string, done: string[], remaining: string[], status = 500, reason = "erasure_incomplete") {
    super(status, message, reason);
    this.done = done;
    this.remaining = remaining;
    this.name = "ErasureIncomplete";
  }
}

export const credentials = {
  // GET /api/v1/model-providers/credentials -> the inventory. 503
  // (credInventoryNoMeta) when the configured secret store keeps no
  // credential metadata at all — the body's `error` names it verbatim.
  // The route pages its rows by limit and offset, so this reads every page; the
  // counts are the whole fleet's on each, so the first page's stand.
  async listInventory(): Promise<CredentialInventory> {
    const pages = await readEveryPage<CredentialInventory>(
      "/model-providers/credentials",
      { method: "GET" },
      async (res) => {
        if (!res.ok) throw new HttpError(res.status, await errText(res));
        return asJson<CredentialInventory>(res);
      },
      (page) => unwrapList<CredentialRow>(page.credentials).length,
    );
    // The pages are not a snapshot, so a row a stored credential shifted onto the next page is kept once, by person and provider.
    const byKey = new Map<string, CredentialRow>();
    for (const r of pages.flatMap((p) => unwrapList<CredentialRow>(p.credentials))) {
      const key = `${r.person}\u0000${r.provider}`;
      if (!byKey.has(key)) byKey.set(key, r);
    }
    return { ...pages[0], credentials: [...byKey.values()] };
  },

  // GET /api/v1/tokens?minted_for_others=true (#1477): the unrevoked tokens an
  // admin created for someone else, metadata only — the response never carries
  // a token value. Both admin tiers read it. With includeRevoked it also sends
  // &include_revoked=true (#1508), so a finished claim or move stays visible;
  // each row carries its `disposition`. The filter is the server's, and is
  // applied again here: a daemon that predates the parameter answers with EVERY
  // token, and the console must never call a person's own token one an admin
  // created for them.
  async listAdminMintedTokens(includeRevoked = false): Promise<AdminMintedToken[]> {
    // The route pages newest first and sets X-Wardyn-Truncated while more remain, so this reads every page. The
    // window is over stored rows and rows whose owner is refused are then left out, so a page can be short: the
    // next one starts a whole limit on, not at the count of rows received.
    // The pages are not a snapshot, so a token that moved between reads is kept once, by id.
    const byId = new Map<string, AdminMintedToken>();
    for (let offset = 0; ; offset += LIST_LIMIT) {
      const res = await wfetch(`/tokens?minted_for_others=true${includeRevoked ? "&include_revoked=true" : ""}&limit=${LIST_LIMIT}&offset=${offset}`, { method: "GET" });
      if (!res.ok) throw new HttpError(res.status, await errText(res));
      for (const t of unwrapList<AdminMintedToken>(await asJson<unknown>(res))) if (!byId.has(t.id)) byId.set(t.id, t);
      if (res.headers.get("X-Wardyn-Truncated") !== "true") break;
    }
    // The same older daemon lists expired tokens too, so with the toggle off both revoked and lapsed rows go.
    const now = Date.now();
    const lapsed = (t: AdminMintedToken) => !!t.expires_at && Date.parse(t.expires_at) <= now;
    return [...byId.values()].filter((t) => !!t.minted_by && t.minted_by !== t.principal && (includeRevoked || (!t.revoked_at && !lapsed(t))));
  },

  // DELETE /api/v1/tokens/{id}: revoke anyone's token (the existing admin
  // power). 204; any other answer throws, so a token that is still live is
  // never reported revoked.
  async revokeToken(id: string): Promise<void> {
    const res = await wfetch(`/tokens/${encodeURIComponent(id)}`, { method: "DELETE", asPerson: true });
    if (!res.ok) throw new HttpError(res.status, await errText(res));
  },

  // DELETE /api/v1/people/{principal}/credentials -> the erase result.
  // `principal` resolves exactly as the secrets routes' ?owner= does — an
  // email, an OIDC subject, or the bare subject an inventory row names.
  async erase(principal: string): Promise<EraseResult> {
    const res = await wfetch(`/people/${encodeURIComponent(principal)}/credentials`, { method: "DELETE", asPerson: true });
    if (!res.ok) {
      throw new HttpError(res.status, await errText(res));
    }
    return asJson<EraseResult>(res);
  },
  // POST /api/v1/people/{principal}/erasure (security tier): erase a person's
  // records by explicit scope, in one audited act. A partial run names what
  // finished (ErasureIncomplete); any other refusal is an HttpError carrying
  // the server's sentence.
  async erasePerson(principal: string, scopes: ErasureScope[]): Promise<PersonErasureResult> {
    const res = await wfetch(`/people/${encodeURIComponent(principal)}/erasure`, {
      method: "POST",
      asPerson: true,
      body: JSON.stringify({ scopes }),
    });
    if (res.status === 500 || res.status === 503) {
      const body = (await res.clone().json().catch(() => null)) as {
        error?: string;
        reason?: string;
        done?: unknown;
        remaining?: unknown;
      } | null;
      if ((body?.reason === "erasure_incomplete" || body?.reason === TOKENS_NOT_REVOKED) && Array.isArray(body.remaining)) {
        const names = (v: unknown) => (Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : []);
        throw new ErasureIncomplete(body.error ?? "", names(body.done), names(body.remaining), res.status, body.reason);
      }
    }
    return asJson<PersonErasureResult>(res);
  },
};
