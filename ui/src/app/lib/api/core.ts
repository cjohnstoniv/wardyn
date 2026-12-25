/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Shared transport for the Wardyn API client — same-origin fetch() against
// /api/v1. Every per-domain module (runs.ts, approvals.ts, …) imports wfetch +
// the JSON helpers from here, so there is exactly ONE fetch wrapper, one auth
// token store, and one 401 handler across the whole client. Split out of the
// former monolithic lib/api.ts so unused domains tree-shake per route chunk.
import { lsGet, lsSet, ssGet, ssSet } from "../storage";
import { CC_ORDER, type ConfinementClass, type GovernanceChange, type SetupItem } from "../types";
import { apiURL } from "../base-path";
import type { PolicyRef } from "./health";
import { announceAuthChange, noteIdentityRead, onRemoteAuthChange, type AuthEventKind } from "./auth-sync";
import { ACTIVITY_HEADER, noteSessionExpiry, recentlyActive, resetSessionExpiry, SESSION_EXPIRES_HEADER } from "./session-activity";

const TOKEN_KEY = "wardyn_admin_token";

// Auth token + 401 handling
// #483: a 401 on a console that WAS signed in keeps the page mounted and opens
// a sign-in dialog over it (App.tsx), so the handler needs no path to return
// to — only whether the refused request was a WRITE, and whose Save it was: a
// save that hit the expiry is never re-sent, and the screen that made it has
// to say so.
export interface Refused {
  write: boolean;
  /** The owning screen's id, when the request was that screen's Save (WfetchInit.save). */
  save?: string;
}
let _unauthorized: ((refused: Refused) => void) | null = null;
let authGeneration = 0;
const authListeners = new Set<() => void>();

function bumpAuthGeneration(): void {
  authGeneration++;
  for (const listener of authListeners) listener();
}

/** Invalidate session reads after an auth event this tab can observe, and tell the other tabs of this
 *  browser (auth-sync.ts): `signed_out` for a deliberate sign-out, `changed` for anything else. */
export function notifyAuthChange(kind: AuthEventKind = "changed"): void {
  bumpAuthGeneration();
  announceAuthChange(kind);
}

// DR-0007: after another tab's auth event the account behind this tab's cookie may be someone else's,
// and nothing here has asked yet. Until the shell's identity check answers, a write waits rather than
// leave under a draft's old owner. The wait is bounded, and the bound fails closed: a check that has not
// answered by then (the daemon down or slow) refuses the write unsent, as a lapsed session does, so the
// sign-in prompt opens and the draft stays on screen. That holds for a write that arrives after the bound
// too: the tab stays unchecked until /me answers (identityCheckSettled), so no write leaves unchecked.
export const IDENTITY_CHECK_WAIT_MS = 4000;
let identityCheckUntil = 0;
let identityCheckWaiters: Array<(settled: boolean) => void> = [];

/** Hold this tab's writes until the next identity check settles (or the bound passes). */
export function holdWritesForIdentityCheck(): void {
  identityCheckUntil = Date.now() + IDENTITY_CHECK_WAIT_MS;
}

/** The identity check has been answered, and acted on: held writes go on (or are refused by the signed-out hold). */
export function identityCheckSettled(): void {
  identityCheckUntil = 0;
  const waiting = identityCheckWaiters;
  identityCheckWaiters = [];
  for (const resume of waiting) resume(true);
}

/** Null when nothing is held, so an ordinary write does not wait a tick. Resolves false at the bound, and
 *  at once for a write that comes after it with the check still unanswered. */
function writesMayLeave(): Promise<boolean> | null {
  if (identityCheckUntil === 0) return null;
  const remaining = identityCheckUntil - Date.now();
  if (remaining <= 0) return Promise.resolve(false);
  return new Promise<boolean>((resume) => {
    identityCheckWaiters.push(resume);
    setTimeout(() => resume(false), remaining);
  });
}

/** Listen for the other tabs' auth events: invalidate this tab's session reads (the shell then asks
 *  /me who is signed in) and hold its writes until that answers. Returns the stop function. */
export function listenForOtherTabs(): () => void {
  return onRemoteAuthChange(() => {
    holdWritesForIdentityCheck();
    bumpAuthGeneration();
  });
}

/** Subscribe to observable auth changes without replacing another consumer. */
export function onAuthChange(fn: () => void): () => void {
  authListeners.add(fn);
  return () => { authListeners.delete(fn); };
}

/** The generation an identity or request was read under. */
export function getAuthGeneration(): number {
  return authGeneration;
}

// DR-0034: the person this tab last confirmed (/me), named on a draft's write
// (asPerson) so a cookie another tab switched to someone else is refused by the
// server (412, nothing written) rather than submitting this draft as the new person.
let _expectedPrincipal = "";
export function setExpectedPrincipal(principal: string): void {
  _expectedPrincipal = principal;
}
/** The person this tab last confirmed; "" before /me has answered. */
export function getExpectedPrincipal(): string {
  return _expectedPrincipal;
}

// #483: while the console is signed out mid-page — the dialog or the
// read-only bar — no write leaves this tab. Whoever holds a session by then
// (another tab can have signed in as someone else) must never receive one
// person's draft; the write is refused here, unsent, and reported as a 401 so
// the dialog asks again. Reads still go out: only the dialog's own principal
// check can end the hold (App.tsx sets it from the reauth phase).
let _signedOutHold = false;
export function setSignedOutHold(on: boolean): void {
  _signedOutHold = on;
}
export function isSignedOutHold(): boolean {
  return _signedOutHold;
}

/** RequestInit plus `save`: the owning screen's id when this request is that
 *  screen's Save, so a refused one is named beside that Save and nowhere else;
 *  `endsSession`: the logout, the one write the signed-out hold lets
 *  through — it ends a session and carries nothing of the page. Per request,
 *  never a global release: a Save clicked during the logout stays held; and
 *  `asPerson` (DR-0034): the request submits a draft composed under the person
 *  this tab confirmed, so it names them and the server refuses it if the shared
 *  cookie now names someone else. A string names the person a save of several
 *  requests began under (getExpectedPrincipal, read before its first request):
 *  a later step must not go out as whoever has signed in since. */
// superseded: true once a newer request has taken over this one's question (a session probe, App.tsx), so its answer,
// a 401 included, is nobody's to act on.
export type WfetchInit = RequestInit & { save?: string; endsSession?: true; asPerson?: true | string; superseded?: () => boolean };

// H2: same-origin PATHNAME only. `internal/api/ui.go`'s catch-all route
// serves index.html with no path cleaning, so `GET //evil.com` 200s and
// `window.location.pathname` reads back exactly `//evil.com` — a
// protocol-relative host a navigation would dial cross-origin. `/\evil.com`
// is the same trick some browsers normalize a backslash into a slash for.
// Neither a bare `/` (the landing decision, not "where you were") nor
// `/setup` (its own gate) is a real place to reload to, in either view.
// Applied where App.tsx turns a reload target into a navigation (#483).
export function safeReturnPath(path: string | null | undefined): string {
  return path &&
    path.startsWith("/") &&
    !path.startsWith("//") &&
    !path.startsWith("/\\") &&
    path !== "/" &&
    path !== "/setup" &&
    path !== "/admin" &&
    path !== "/admin/setup"
    ? path
    : "/runs";
}

// The full sign-in screen's notice for a session that ended (an amber
// warning, not the error box). wfetch cannot tell an expired SSO session from
// a revoked admin token — both arrive as a bare 401 — so this names neither.
export const SESSION_ENDED_REASON = "You were signed out. Sign in again to continue.";

// The admin bearer defaults to sessionStorage (cleared when the tab/browser
// closes) so a full-admin token is not left at rest across restarts. It lands in
// localStorage ONLY when the operator opts into "remember on this device". A
// token stored under an older build (localStorage) keeps working: getToken falls
// back to localStorage, so this change is transparent to existing sessions.
export function getToken(): string | null {
  return ssGet(TOKEN_KEY) ?? lsGet(TOKEN_KEY);
}

// setToken(token, remember): remember=true persists to localStorage (survives
// restart); default (false) uses sessionStorage. Either way the OTHER store is
// cleared so the token lives in exactly one place. token=null clears both.
export function setToken(token: string | null, remember = false): void {
  const previous = getToken();
  if (!token) {
    ssSet(TOKEN_KEY, null);
    lsSet(TOKEN_KEY, null);
  } else if (remember) {
    lsSet(TOKEN_KEY, token);
    ssSet(TOKEN_KEY, null);
  } else {
    ssSet(TOKEN_KEY, token);
    lsSet(TOKEN_KEY, null);
  }
  if (getToken() !== previous) {
    // A token session names no expiry of its own, so one an earlier session named must not stay with it.
    if (token) resetSessionExpiry();
    notifyAuthChange();
  }
}

export function onUnauthorized(fn: (refused: Refused) => void): void {
  _unauthorized = fn;
}

// Any 403 may mean this tab's view went stale (another tab switched the session
// under it), so the view re-sync re-reads /me at once (view-switch.tsx).
let _forbidden: (() => void) | null = null;
export function onForbidden(fn: (() => void) | null): void {
  _forbidden = fn;
}

export class HttpError extends Error {
  status: number;
  /** The envelope's machine-readable class, "" when the body carries none.
   *  `model_credential` and `git_credential` (#386) are the create-time
   *  refusals the New Run rail answers with a sign-in/connect dialog
   *  (runs.ts's isCredentialRefusal / isGitCredentialRefusal). */
  reason: string;
  /** The git_credential 422's Azure DevOps org address (#386's launch door,
   *  review finding F1) — "" when the body carries none. The dialog names it
   *  from HERE, not from a preflight fact: a 422 can be the very first thing
   *  a caller hears about the row. */
  org: string;
  /** The model provider a refusal is about (#532), "" when the body names
   *  none. A launch refusal's door is keyed by THIS, never by what the screen
   *  has selected (#146's ruling, #543). */
  provider: string;
  /** The refused provider's kind (#532, #535), "" when the body names none. */
  kind: string;
  /** The included tool (tools[].id) a run refusal is about, "" when the body
   *  names none: New Run attaches the blocker to that harness. */
  tool: string;
  /** Why a git_credential 422's row is unusable beyond "not connected" (token_expired, ended,
   *  consent_needed, blocked, permissions_missing, ado_pat_needs_console_app); "" when the body
   *  names none, which is not connected. */
  cause: string;
  /** The request field a refusal is about (the envelope's `field`, a dotted path such as machine_kind), "" when
   *  the body names none: New Run takes the person to the step that changes it. */
  field: string;
  /** The capability feature a capability_feature refusal is about (such as `inbound`), absent on any
   *  other refusal: the console branches on this, never on the sentence. */
  feature?: string;
  /** The envelope's `detail`, where a reason covers several causes (start_at_invalid's clock_change), absent when
   *  the body carries none: the console branches on this, never on the sentence. */
  detail?: string;
  /** The policy a governance refusal came from and how to ask for a change
   *  (the envelope's `policy`, internal/policyref.Ref). Absent when the body
   *  carries none, which is every refusal that is not a policy decision. */
  policy?: PolicyRef;
  /** The person's own live assistant session a stale Start found (the envelope's `live_session_id`), absent when the
   *  body names none: the Composer offers to take that one over. */
  declare liveSessionId?: string;
  /** The version of the drive a re-home 409 was judged on (the envelope's `drive_updated_at`), kept as the server's
   *  own string (a Date drops its microseconds): the confirmation sends it back. */
  declare driveUpdatedAt?: string;
  /** A refusal's Retry-After, set by the one caller that retries on it (previewRunPolicy). */
  declare retryAfter?: string;
  /** A preflight model_credential refusal's setup rows (runs.preflightRunWire): the checklist the
   *  server resolved before the provider refused, so Review keeps those blockers. */
  declare setupItems?: SetupItem[];
  /** The server's own sentence for this failure, "" when the answer named none (see serverSentence). Set by asJson
   *  and on wfetch's answered 401; undefined on an HttpError built anywhere else, whose message stands as the sentence. */
  declare said?: string;
  constructor(
    status: number,
    message: string,
    reason = "",
    org = "",
    provider = "",
    kind = "",
    policy?: PolicyRef,
    tool = "",
    cause = "",
    field = "",
    feature = "",
    detail = "",
  ) {
    super(message);
    this.status = status;
    this.reason = reason;
    this.org = org;
    this.provider = provider;
    this.kind = kind;
    this.tool = tool;
    this.cause = cause;
    this.field = field;
    if (policy) this.policy = policy;
    if (feature) this.feature = feature;
    if (detail) this.detail = detail;
    this.name = "HttpError";
  }
}

// Rank on the canonical weakest→strongest ladder, for clamping a run's requested
// class up to its policy floor before create (a weaker request 422s server-side).
// Derived from CC_ORDER, never a local copy: an unknown class ranks 0 (below CC1),
// so the clamp stays fail-closed.
export const ccRank = (cc: string): number => CC_ORDER.indexOf(cc as ConfinementClass) + 1;

// Every console request is bounded. A daemon that ACCEPTS a connection and
// never writes a response is not hypothetical here — internal/db/db.go:110-121
// describes reaching it with no Wardyn bug at all (one idle psql transaction
// exhausts the pool, "every other query in the process starts blocking"
// against an http.Server that "deliberately sets no WriteTimeout") — and an
// un-bounded fetch() waits for it forever. Forever is not a slow screen: the
// shell gates EVERY route behind health()+whoami() settling (app-shell's
// useMeta -> App.tsx's roleResolved), so one stalled read is a permanent
// spinner with no error, no retry and nothing a reload changes. The deadline
// turns that into the rejection every caller already handles: the shell's
// "Control plane not available" banner, sign-in's "Could not reach the control
// plane.", a launch button that un-disables.
//
// 60s, not a snappy 5-10s: this bounds a HANG, it is not a latency budget, and
// the slowest legitimate console call (an import step, a policy verify) must
// still fit under it. A call that genuinely needs longer passes its own
// timeoutMs.
export const WFETCH_TIMEOUT_MS = 60_000;

// LAUNCH_DEADLINE_MS — the floor of the deadline for a console call that brings a SANDBOX up.
//
// The default above bounds a hang; it is not a latency budget, and for these
// calls it was being spent as one. POST /runs is synchronous through
// CreateSandbox (runs.go), which on k8s waits the sandbox start timeout on top
// of a cold image pull — a server-side worst case that legitimately exceeds
// 60s, at which point the console reports the daemon unreachable over a launch
// that is working fine and drops the run id it was about to be handed. Five
// minutes covers the default start timeout (WARDYN_SANDBOX_START_TIMEOUT, 3 min)
// with room to spare. It does NOT cover a run waiting for room: the capacity
// wait (WARDYN_SANDBOX_CAPACITY_WAIT, 15 min default) holds CreateSandbox far
// longer, so a call that waits on it passes launchDeadlineMs(sandbox_start)
// instead, which follows the deployment's real deadlines.
//
// The sign-in launch is NOT on this list: POST /model-providers/{id}/sign-in answers
// before dispatch now (internal/api/harnesscred_launch.go), so it is a fast
// call again and the default bound is the right one for it.
export const LAUNCH_DEADLINE_MS = 300_000;

// How long past the server's own start budget a launch call waits before the console gives up.
export const LAUNCH_SLACK_MS = 90_000;

// launchDeadlineMs is the deadline for a launch call that blocks on CreateSandbox: never
// shorter than LAUNCH_DEADLINE_MS, and past the real start budget plus slack where the
// deployment reports one (a full cluster waits up to start timeout + capacity wait, from
// /setup/status runner.sandbox_start; the run page's startOverdueMs reads the same two numbers).
export function launchDeadlineMs(
  sandboxStart: { start_timeout_seconds: number; capacity_wait_seconds: number } | null | undefined,
): number {
  if (!sandboxStart) return LAUNCH_DEADLINE_MS;
  return Math.max(LAUNCH_DEADLINE_MS, (sandboxStart.start_timeout_seconds + sandboxStart.capacity_wait_seconds) * 1000 + LAUNCH_SLACK_MS);
}

// KILL_DEADLINE_MS: a kill ends the run and then its child runs before it answers, and the server bounds each half at
// 30 seconds (killCascadeTimeout, internal/api/runs_lifecycle.go), so the default above can expire on a kill that works.
export const KILL_DEADLINE_MS = 120_000;

// TIMEOUT_STATUS: no HTTP response ever happened, so there is no status to
// report. Callers that branch on `e.status === 401` are unaffected, and the
// message is the sentence sign-in already shows for an unreachable daemon —
// this path adds no new console copy, it just stops the wait.
export const TIMEOUT_STATUS = 0;
const TIMEOUT_MESSAGE = "Could not reach the control plane.";

// waitEnded: the wait ended with no answer, so the call may still be running on the server. A revive's
// wait is the 60s default, shorter than the server's bound on one (reviveRunnerTimeout, 3 minutes, run_placement_lease.go).
export const waitEnded = (e: unknown): boolean => e instanceof HttpError && e.status === TIMEOUT_STATUS;

// deadlineSignal composes the caller's signal (if any) with our timeout, so a
// caller-driven abort still works and the deadline still applies.
function deadlineSignal(caller: AbortSignal | null | undefined, timeoutMs: number): AbortSignal {
  const deadline = AbortSignal.timeout(timeoutMs);
  return caller ? AbortSignal.any([caller, deadline]) : deadline;
}

// Central fetch wrapper:
//  (a) attaches Bearer token when a wardyn_admin_token is set,
//  (b) always sends the OIDC session cookie (credentials: 'include'),
//  (c) routes HTTP 401 to the module-level onUnauthorized handler,
//  (d) bounds the request — see WFETCH_TIMEOUT_MS,
//  (e) marks a request the person's own input led to, and reads the session
//      expiry the answer names — see session-activity.ts.
// drainBody — read and discard a response body no caller will ever read.
//
// A fetch Response whose body is never consumed leaves its stream open, so the
// request never completes: it holds its connection until the deadline aborts
// it, and the document never reaches network-idle. Nothing else drains it —
// securityHeaders answers every API route Cache-Control: no-store, so no cache
// layer is reading the body on the console's behalf either.
//
// Swallows its own failure: a truncated or already-consumed body must never
// change the verdict the caller already read off the status.
async function drainBody(res: Response): Promise<void> {
  try {
    await res.text();
  } catch {
    /* nothing to discard */
  }
}

export async function wfetch(
  path: string,
  { save, endsSession, asPerson, superseded, ...init }: WfetchInit = {},
  timeoutMs: number = WFETCH_TIMEOUT_MS,
): Promise<Response> {
  const method = (init.method ?? "GET").toUpperCase();
  const refused: Refused = { write: method !== "GET" && method !== "HEAD", save };
  // Read before the hold below: a write held for an identity check names the person this tab had confirmed when it
  // was made, not whoever is confirmed by the time it leaves. "" is a save begun before /me had answered: it names
  // whoever is confirmed when this request is made, as `true` does, never nobody.
  const madeAs = asPerson === true || asPerson === "" ? _expectedPrincipal : asPerson;
  // Already refused by the signed-out hold: no waiting on a check that cannot change that.
  if (refused.write && !endsSession && !_signedOutHold) {
    const held = writesMayLeave();
    if (held && !(await held)) {
      _unauthorized?.(refused);
      throw new HttpError(401, "Unauthorized");
    }
  }
  if (refused.write && _signedOutHold && !endsSession) {
    _unauthorized?.(refused);
    throw new HttpError(401, "Unauthorized");
  }
  const headers = new Headers(init.headers);
  const token = getToken();
  if (token) headers.set("Authorization", `Bearer ${token}`);
  if (init.body != null && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }
  headers.set("Accept", headers.get("Accept") ?? "application/json");
  const person = madeAs || (asPerson === undefined ? "" : _expectedPrincipal);
  if (person) headers.set("X-Wardyn-Expected-Principal", encodeURIComponent(person));
  if (recentlyActive()) headers.set(ACTIVITY_HEADER, "1");

  let res: Response;
  const generation = authGeneration;
  const startedAt = Date.now();
  let answered = false;
  try {
    res = await fetch(apiURL(path), {
      ...init,
      headers,
      credentials: "include",
      signal: deadlineSignal(init.signal, timeoutMs),
    });
    answered = true;
    // Optional: a test's stand-in Response may carry no headers.
    noteSessionExpiry(res.headers?.get(SESSION_EXPIRES_HEADER), startedAt);
  } catch (e) {
    // A caller's OWN abort stays an abort (it is their control flow, not a
    // failure); only the deadline is reported as the unreachable-daemon case.
    if (init.signal?.aborted) throw e;
    // Read .name off the value, not `e instanceof Error`: an aborted fetch
    // rejects with a DOMException, which is not an Error in every runtime the
    // console and its jsdom test env run in.
    const name = (e as { name?: unknown } | null)?.name;
    // fetch rejects with a TypeError when the network fails ("Failed to fetch"): no response, so the same case.
    if (name === "TimeoutError" || name === "AbortError" || e instanceof TypeError) {
      throw new HttpError(TIMEOUT_STATUS, TIMEOUT_MESSAGE);
    }
    throw e;
  } finally {
    if (method === "POST" && (endsSession || path === "/me/view")) {
      // The ended session's expiry is not the next one's: a token sign-in names none of its own.
      if (endsSession) resetSessionExpiry();
      bumpAuthGeneration();
      // The other tabs hear of it only once the server has answered: a request that never got there changed nothing.
      if (answered) announceAuthChange(endsSession ? "signed_out" : "changed");
    }
  }

  // A read of who is signed in has seen every auth event that finished before it began.
  if (path === "/me" && method === "GET" && (res.status === 200 || res.status === 401)) noteIdentityRead(startedAt);

  if (res.status === 401) {
    // The body is read, which also completes the request (drainBody); the reason rides the error.
    const { reason } = await errEnvelope(res);
    // A read sent before an auth event (a sign-out, the next sign-in, another tab's) answers for that earlier
    // session, so its 401 is its caller's alone: the session signed in now is not signed out by it.
    // A refused write still belongs to its caller, even after an auth change.
    const stale =
      (!refused.write && generation !== authGeneration) || (path === "/me" && method === "GET" && !!init.signal?.aborted) || !!superseded?.();
    // A REAL 401 means the bearer THIS REQUEST sent was rejected
    // (expired/revoked/foreign admin token) — leaving it stored would replay
    // the same rejected credential on every request from here to sign-in.
    // Scoped to exactly this branch: a store-independent 5xx (adminAuth
    // checks the bearer before the store is ever touched, so a Postgres
    // blip never 401s a good token) never reaches here.
    //
    // Compare against `token` (captured above, BEFORE this request went out)
    // rather than re-reading storage here: a slow/stale request sent with NO
    // token (or an OLD one) can resolve its 401 AFTER a newer token has
    // already been stored — e.g. an unauthenticated mount probe still in
    // flight when sign-in stores a fresh token a moment later. Clearing on
    // the FRESH read would wipe that newer, perfectly valid credential out
    // from under the request that just set it. Only a 401 whose storage
    // STILL holds the exact token it was sent with is the real rejection.
    if (!stale) {
      if (token && getToken() === token) setToken(null);
      _unauthorized?.(refused);
    }
    // "Unauthorized" is the status word, not a sentence: a site that words its own failure shows its line.
    const err = new HttpError(401, "Unauthorized", reason);
    err.said = "";
    throw err;
  }
  if (res.status === 403) _forbidden?.();
  return res;
}

// Thrown by asJson for a 202 whose body carries `pending_change`: a covered governance write that was held
// for a second human, not saved. It is an error on purpose, so no write site, present or later, can read a
// held change as a save: each one catches it and shows the submitted-for-approval state.
export class PendingChangeError extends Error {
  change: GovernanceChange;
  constructor(change: GovernanceChange) {
    super("Submitted for approval");
    this.name = "PendingChangeError";
    this.change = change;
  }
}

export async function asJson<T>(res: Response): Promise<T> {
  if (!res.ok) {
    const { envelope, said } = await readFailure(res);
    const { message, reason, org, provider, kind, policy, tool, cause, field, feature, detail } = envelope;
    const err = new HttpError(res.status, message, reason, org, provider, kind, policy, tool, cause, field, feature, detail);
    err.said = said;
    if (envelope.liveSessionId) err.liveSessionId = envelope.liveSessionId;
    if (envelope.driveUpdatedAt) err.driveUpdatedAt = envelope.driveUpdatedAt;
    throw err;
  }
  const body = await res.json();
  if (res.status === 202 && body && typeof body === "object" && (body as { pending_change?: unknown }).pending_change) {
    throw new PendingChangeError((body as { pending_change: GovernanceChange }).pending_change);
  }
  return body as T;
}

// A route that answers 2xx with no body (a DELETE's 204): a refusal throws the same HttpError asJson
// does, reason included, so the console can match on it instead of on the text.
export async function asNoContent(res: Response): Promise<void> {
  if (!res.ok) await asJson<never>(res);
}

// The delete routes answer 204 and read no body, so a held delete's 202 would pass for success. This is
// asJson's 202 rule for them.
export async function throwIfPending(res: Response): Promise<void> {
  if (res.status === 202) await asJson<unknown>(res);
}

// The ONE parser for the control plane's `{"error":"<human message>"}` envelope:
// surface that message verbatim (readable in a toast / inline error), fall back to
// the raw body, then the status text. It returns rather than throws, so it serves
// both the paths where a non-2xx is an EXPECTED, actionable outcome the caller
// renders inline (e.g. verifyWorkspace's 422/503/409) and asJson, which wraps it
// in an HttpError. Change the envelope here and both follow. `reason` is the
// envelope's optional machine-readable class ("" when absent or not a string),
// carried only on the envelope path — a raw body has no class to read.
// Readability/DoS, not injection — React escapes whatever this
// returns either way. But a misrouted request can land on a web server or
// proxy in front of wardynd instead of the daemon itself, and that answer's
// body is neither ours nor small (an nginx/ALB error page, a captive-portal
// interstitial). Surfacing it verbatim in a toast is a body-of-unknown-size
// rendered as text; the guard below caps what the raw-body fallback will
// ever hand back, in bytes and in shape (never something that opens like a
// markup document). The `{"error":"…"}` envelope is unaffected — a real API
// error message is always small and is extracted before the guard runs.
const RAW_BODY_MAX_CHARS = 500;
function isRawBodyDisplayable(body: string): boolean {
  return body.length <= RAW_BODY_MAX_CHARS && !/^\s*</.test(body);
}

type ErrEnvelope = {
  message: string;
  reason: string;
  org: string;
  provider: string;
  kind: string;
  policy?: PolicyRef;
  tool: string;
  cause: string;
  field: string;
  feature?: string;
  detail?: string;
  liveSessionId?: string;
  driveUpdatedAt?: string;
};

// The envelope's `policy` object, kept only when it is an object naming its
// source; every contact field is kept only when it is a string.
function policyField(v: unknown): PolicyRef | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as Record<string, unknown>;
  if (typeof o.source !== "string" || !o.source) return undefined;
  const ref: PolicyRef = { source: o.source };
  for (const k of ["name", "owner", "email", "request_url", "request_text", "layer"] as const) {
    const x = o[k];
    if (typeof x === "string" && x) ref[k] = x;
  }
  return ref;
}

export async function errEnvelope(res: Response): Promise<ErrEnvelope> {
  const bare = (message: string): ErrEnvelope => ({ message, reason: "", org: "", provider: "", kind: "", tool: "", cause: "", field: "" });
  const field = (v: unknown) => (typeof v === "string" ? v : "");
  try {
    const body = await res.text();
    if (!body) return bare(res.statusText);
    try {
      const j = JSON.parse(body) as {
        error?: unknown;
        reason?: unknown;
        org?: unknown;
        provider?: unknown;
        kind?: unknown;
        policy?: unknown;
        tool?: unknown;
        cause?: unknown;
        field?: unknown;
        feature?: unknown;
        detail?: unknown;
        live_session_id?: unknown;
        drive_updated_at?: unknown;
        message?: unknown;
      };
      // The host-capacity 503 keeps its older shape (error = the code, reason = the measured
      // limits) and adds the sentence as message, so it is read here the way every other refusal is.
      if (j.error === "host_capacity_refused" && typeof j.message === "string" && j.message) {
        return { ...bare(j.message), reason: j.error };
      }
      if (typeof j.error === "string" && j.error) {
        return {
          message: j.error,
          reason: field(j.reason),
          org: field(j.org),
          provider: field(j.provider),
          kind: field(j.kind),
          policy: policyField(j.policy),
          tool: field(j.tool),
          cause: field(j.cause),
          field: field(j.field),
          feature: field(j.feature) || undefined,
          detail: field(j.detail) || undefined,
          liveSessionId: field(j.live_session_id) || undefined,
          driveUpdatedAt: field(j.drive_updated_at) || undefined,
        };
      }
    } catch {
      // not JSON — fall through to the raw-body guard below
    }
    return bare(isRawBodyDisplayable(body) ? body : res.statusText);
  } catch {
    return bare(res.statusText);
  }
}

export async function errText(res: Response): Promise<string> {
  return (await errEnvelope(res)).message;
}

// A failed answer, read once: its envelope, and the sentence the envelope named, or "" when the body was empty, not
// JSON (markup included) or only the status text: a raw body or a bare status text is not shown as Wardyn's words.
// Nor is an unclassified 500's message: internal_error carries the handler's name ("list api tokens"), not a sentence
// (internal/api/writeservererror.go), the rule failureSentence already keeps.
async function readFailure(res: Response): Promise<{ envelope: ErrEnvelope; said: string }> {
  let body = "";
  try {
    body = await res.text();
  } catch {
    /* no body to read */
  }
  const envelope = await errEnvelope({ text: async () => body, statusText: res.statusText } as Response);
  const unworded = envelope.message === body || envelope.message === res.statusText || envelope.reason === "internal_error";
  return { envelope, said: unworded ? "" : envelope.message };
}

export async function serverSentence(res: Response): Promise<string> {
  return (await readFailure(res)).said;
}

// Explicit page size for the console's list polls. wardynd paginates every list
// endpoint (default 200, hard max 1000); the console asks for the max so its
// Runs / Audit / Workspaces views and the attention-badge poll keep showing the
// full recent set instead of silently inheriting — and being reshaped by — a
// change to the server default. If a deployment ever outgrows 1000 rows in one
// view, move that view onto real ?offset= paging (the server + SDK already
// support it; the response sets X-Wardyn-Truncated when more rows exist).
export const LIST_LIMIT = 1000;

// withLimit appends ?limit= (merging with an existing query string) so a poll
// sends an explicit page size rather than relying on the server default.
export function withLimit(path: string, limit: number = LIST_LIMIT): string {
  return `${path}${path.includes("?") ? "&" : "?"}limit=${limit}`;
}

// A nil Go slice encodes as JSON null, not [] — coerce so list callers always get
// an array to map over. ponytail: one backend, no envelope; if a wrapped shape ever
// ships, read its named key at that call site (see secrets.ts's `{names: […]}`).
export function unwrapList<T>(payload: unknown): T[] {
  return Array.isArray(payload) ? (payload as T[]) : [];
}

// The three answers a mount-time auth probe can honestly give. R4/F027: a
// plain boolean here would make a daemon 5xx and a dead network both return
// exactly `false` — indistinguishable from a real 401 — so App.tsx would turn
// that single bit into "unauthed" and render the sign-in gate with no hint
// that anything was down. sign-in.tsx:116-123 already makes this split by hand
// for submitToken, for the same reason and in the same words ("probeAuth
// collapsed every failure ... to the same boolean `false`"). Splitting it HERE
// is the one place both call sites can share, rather than a third hand-rolled
// copy.
//
//   "authed"      the protected row came back — this caller is signed in.
//   "unauthed"    a REAL 401: no session cookie, or a rejected admin token.
//   "unreachable" the daemon did not answer the question (any other non-2xx,
//                 or a transport failure). NOT a statement about the caller's
//                 credentials, and must never be reported as one.
export type AuthProbe = "authed" | "unauthed" | "unreachable";

// The 401 reasons (internal/api/auth_status.go) that mean a session this browser held has ended; the
// cold load says so (App.tsx) instead of showing a bare sign-in screen.
const SESSION_ENDED_REASONS = new Set(["expired_session", "revoked_session", "role_stamp_stale", "invalid_session", "identity_deactivated"]);
export const isSessionEnded = (reason: string): boolean => SESSION_ENDED_REASONS.has(reason);

// The server's 409 for a decision on an approval that is no longer pending (internal/api/approvals.go, writeDecideError;
// approvals_takeover.go for a Decline): someone else decided it, or it ended. A screen that sent it reads its list at once.
export const isAlreadyDecided = (e: unknown): boolean => e instanceof HttpError && e.reason === "approval_already_decided";

// Probe auth by hitting a protected endpoint. It needs only a yes/no on the
// response status, so it asks for a single row (?limit=1) rather than pulling
// the whole runs list just to discard it.
export async function probeAuth(): Promise<AuthProbe> {
  return (await probeAuthWithReason()).probe;
}

/** probeAuth plus the reason a 401 named ("" when it named none, or the probe was not a 401), and whether an
 *  "unreachable" is worth asking again: a network error, a timeout, a 5xx or a 429. A 403 or another 4xx is
 *  "unreachable" too but final, so a caller that retries must read `transient`, not `probe`. */
export async function probeAuthWithReason(superseded?: () => boolean): Promise<{ probe: AuthProbe; reason: string; transient: boolean }> {
  try {
    const res = await wfetch(withLimit("/runs", 1), { method: "GET", superseded });
    // wfetch has already thrown HttpError(401) for a real rejection, so a
    // non-ok response here is a 403/5xx: the request carried whatever
    // credentials the caller has and the daemon still could not answer.
    const verdict: AuthProbe = res.ok ? "authed" : "unreachable";
    // The probe wants the STATUS and nothing else — but the row it asked for
    // still arrived, and an unread body never completes the request (see
    // drainBody). This one fires on EVERY cold document load, so an unread
    // body here would leak on every route and in every role.
    await drainBody(res);
    return { probe: verdict, reason: "", transient: !res.ok && (res.status >= 500 || res.status === 429) };
  } catch (e) {
    if (e instanceof HttpError && e.status === 401) return { probe: "unauthed", reason: e.reason, transient: false };
    return { probe: "unreachable", reason: "", transient: true };
  }
}

// Small typed coercion helpers shared by the audit/grant/recording projections.
export function str(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined;
}
export function num(v: unknown): number | undefined {
  return typeof v === "number" ? v : undefined;
}
