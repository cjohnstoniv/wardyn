/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The sign-in doors keyed by model provider (0.8, MP-13) — behind "Sign in to
// AWS" / "Sign in to Claude" wherever a bedrock_sso or anthropic_subscription
// provider's row appears. Mirrors internal/api/provider_signin.go:
// POST/PUT /model-providers/{id}/sign-in, on the authenticated group, not
// operatorOnly — every person, admins included, signs in for themselves, into
// their own namespace under the provider's UID. These answer only while the
// install has a model-provider block; harness-auth.ts's legacy
// /setup/harness-login door answers only while it does not — the two never
// both apply.
import { asJson, asNoContent, errText, HttpError, wfetch } from "./core";

export interface ProviderSignInStarted {
  flow?: undefined;
  runId: string;
  // The run's state AS ANSWERED — PENDING, because the answer now precedes
  // dispatch (harness-auth.ts's harnessLogin has the same shape and the same
  // reason: poll runs.getRun to RUNNING before attaching, never read here).
  state: string;
}

// The AWS sign-in wardynd runs itself (WARDYN_AWS_SIGNIN=server, internal/api/awssso_signin.go): no run, no
// sandbox. The POST answers the link and code, GET ?sign_in=<id> reports progress. `reason` says why a sign-in
// ended failed, expired or denied.
export type AwsSignInState = "waiting" | "choose" | "done" | "expired" | "denied" | "failed" | "none";

export interface AwsSignInAccount {
  accountId: string;
  accountName: string;
  roles: string[];
}

export interface AwsServerSignIn {
  flow: "server";
  signInId: string;
  state: AwsSignInState;
  verificationUrl: string;
  userCode: string;
  // ISO time the code stops working; "" when the reply carries none.
  expiresAt: string;
  intervalSeconds: number;
  accounts: AwsSignInAccount[];
  reason: string;
  // The code AWS answered when a sign-in ended `failed` with aws_refused; "" when the reply carries none.
  awsCode: string;
  // Set on `done` once the server reports them: the account and role stored, and when the renewal runs out
  // (an RFC3339 time). "" while the reply carries none.
  accountId: string;
  accountName: string;
  roleName: string;
  renewsUntil: string;
}

interface AwsServerSignInWire {
  flow?: string;
  sign_in_id?: string;
  state: AwsSignInState;
  verification_url?: string;
  user_code?: string;
  expires_at?: string;
  interval_seconds?: number;
  accounts?: { account_id: string; account_name: string; roles?: string[] }[];
  reason?: string;
  aws_code?: string;
  account_id?: string;
  account_name?: string;
  role_name?: string;
  renews_until?: string;
}

function awsServerSignIn(w: AwsServerSignInWire): AwsServerSignIn {
  return {
    flow: "server",
    signInId: w.sign_in_id ?? "",
    state: w.state,
    verificationUrl: w.verification_url ?? "",
    userCode: w.user_code ?? "",
    expiresAt: w.expires_at ?? "",
    intervalSeconds: w.interval_seconds ?? 0,
    accounts: (w.accounts ?? []).map((a) => ({ accountId: a.account_id, accountName: a.account_name, roles: a.roles ?? [] })),
    reason: w.reason ?? "",
    awsCode: w.aws_code ?? "",
    accountId: w.account_id ?? "",
    accountName: w.account_name ?? "",
    roleName: w.role_name ?? "",
    renewsUntil: w.renews_until ?? "",
  };
}

// The host a 503 aws_signin_unreachable names, on the envelope beside `reason`; "" when it names none.
export function awsUnreachableHost(e: unknown): string {
  return e instanceof HttpError ? ((e as HttpError & { host?: string }).host ?? "") : "";
}

// asJson, but a 503 aws_signin_unreachable keeps the envelope's `host` on the error it throws.
async function asAwsJson<T>(res: Response): Promise<T> {
  const raw = res.ok ? null : res.clone();
  try {
    return await asJson<T>(res);
  } catch (e) {
    if (raw && e instanceof HttpError && e.reason === "aws_signin_unreachable") {
      const host = await raw.json().then((j: { host?: unknown }) => (typeof j?.host === "string" ? j.host : ""), () => "");
      if (host) Object.assign(e, { host });
    }
    throw e;
  }
}

const signInPath = (id: string) => `/model-providers/${encodeURIComponent(id)}/sign-in`;

export const modelProviderSignIn = {
  // POST /api/v1/model-providers/{id}/sign-in — start the caller's own sign-in
  // for provider `id` (AWS device sign-in for bedrock_sso, the Claude
  // container login for anthropic_subscription). No body: everything the
  // sign-in is seeded with — an AWS start URL, region and account/role pin —
  // is admin-owned, read from the provider record itself. An AWS sign-in
  // wardynd runs itself answers `flow: "server"` with the link and code; any
  // other answers the run its sign-in sandbox started in.
  async startSignIn(id: string): Promise<ProviderSignInStarted | AwsServerSignIn> {
    const res = await wfetch(signInPath(id), { method: "POST" });
    const body = await asAwsJson<AwsServerSignInWire & { run_id?: string }>(res);
    if (body.flow === "server") return awsServerSignIn(body);
    return { runId: body.run_id ?? "", state: body.state };
  },

  // GET /api/v1/model-providers/{id}/sign-in?sign_in=<id> — a server sign-in's
  // state, advanced by the server at most once per interval. 503
  // aws_signin_unreachable keeps the sign-in: ask again.
  async pollSignIn(id: string, signInId: string): Promise<AwsServerSignIn> {
    const res = await wfetch(`${signInPath(id)}?sign_in=${encodeURIComponent(signInId)}`, { method: "GET" });
    return awsServerSignIn(await asAwsJson<AwsServerSignInWire>(res));
  },

  // POST /api/v1/model-providers/{id}/sign-in/choice -> 204 once stored (resolves undefined). A 200
  // carries the sign-in's state instead, and it is not always `done`: `failed` (the provider changed,
  // or the store refused) and `none` (the sign-in is gone) mean nothing was stored, so the caller reads
  // it. 409 signin_not_choosing, 422 signin_choice_not_listed.
  async chooseSignIn(id: string, signInId: string, accountId: string, roleName: string): Promise<AwsServerSignIn | undefined> {
    const res = await wfetch(`${signInPath(id)}/choice`, {
      method: "POST", asPerson: true,
      body: JSON.stringify({ sign_in_id: signInId, account_id: accountId, role_name: roleName }),
    });
    if (res.status === 200) return awsServerSignIn(await asAwsJson<AwsServerSignInWire>(res));
    await asNoContent(res);
    return undefined;
  },

  // PUT /api/v1/model-providers/{id}/sign-in  {"run_id", "token"} -> 204.
  // Stores the caller's own Claude sign-in — the `claude setup-token` output
  // their sign-in sandbox printed — bound to the run startSignIn returned for
  // this same provider. An AWS sign-in is never pasted here: the sandbox's
  // own helper upload stores it directly (this door 422s naming that). 204
  // has no body — do not asJson/res.json() it (matches secrets.ts's
  // setSecret).
  async captureSignIn(id: string, runId: string, token: string): Promise<void> {
    const res = await wfetch(signInPath(id), {
      method: "PUT", asPerson: true,
      body: JSON.stringify({ run_id: runId, token }),
    });
    if (!res.ok) {
      throw new HttpError(res.status, await errText(res));
    }
  },
};
