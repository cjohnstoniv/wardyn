/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { PolicyRef } from "../api/health";
import type { RunnerOwnerKind } from "./runners";

// Approval requests — human-gated credential/egress/tool decisions.
// credential_reauth (0.7.6): the run's OWN model credential lapsed mid-run and
// the proxy is holding its next credential exchange while the credential's
// owner signs in again. It is a REQUEST, never a decision — see
// canDecideApproval below and internal/types/types.go ApprovalCredentialReauth.
// push_content (#181/#494): a brokered git push matched push_rules.
// require_review_paths and is parked at the proxy for an admin's decision —
// see PushContentScope below and internal/types/push_content.go.
// human_takeover (#2963, "Needs you"): the run's agent asked a person to take over its desktop or
// terminal. Answered with take-over / hand-back / decline, never approve/deny.
// file_download: a person asked to download one file from a run whose desktop.download is review. Its scope
// is FileDownloadScope below (name, size, hash, who asked), never the content (internal/types/file_download.go).
// Mirrors Go's types.WallsBlock* consts: the layer an approval's walls_block_layer names, each with the reason an
// approve it blocks answers (boundary_host, restriction_host, wall_preset_host, agent_rules_host, runner_walls_host,
// personal_walls_host).
export type WallsBlockLayer = "boundary" | "unit" | "preset" | "agent_rules" | "runner" | "own";

// Mirrors Go's types.WallsBlockRunner: the runner whose walls deny an approval's host. owner is empty for an
// organisation's runner.
export interface WallsBlockRunner {
  id: string;
  name: string;
  owner_kind: RunnerOwnerKind;
  owner?: string;
}

export type ApprovalKind = "credential" | "egress_domain" | "tool_call" | "credential_reauth" | "push_content" | "human_takeover" | "file_download";

// Mirrors Go's types.FileDownloadScope: the requested_scope of a file_download row.
export interface FileDownloadScope {
  name: string;
  bytes: number;
  sha256: string;
  requested_by: string;
}

// CANCELLED is the terminal state a run's own end writes: the run reached
// COMPLETED/FAILED/STOPPED/KILLED while this approval was still PENDING, so
// nobody decided it (internal/types/types.go ApprovalCancelled). Mirrors the Go
// union; hand-maintained, so a value added there and not here is silent drift.
export type ApprovalState = "PENDING" | "APPROVED" | "DENIED" | "EXPIRED" | "CANCELLED";

// How far a human's approve/deny decision reaches — egress_domain carries all
// four; a credential carries only "run" (the per-run lease: a git_pat approved
// once is re-mintable for the rest of the run); a tool_call is clamped and
// carries none. Mirrors internal/types/types.go's ApprovalScope
// EXACTLY (Valid()'s four values) — hand-maintained, no parity test, so a
// value added on the Go side and not here is a silent client-side drift.
export type ApprovalScope = "once" | "run" | "until" | "always";

export interface ApprovalRequest {
  id: string;
  run_id: string;
  grant_id?: string;
  kind: ApprovalKind;
  // Real wire field is free-form JSON; keep `unknown` and let the screens
  // narrow it. Index signature lets UI read arbitrary keys safely.
  requested_scope: Record<string, unknown>;
  state: ApprovalState;
  requested_at: string;
  decided_at?: string;
  decided_by?: string;
  minted_jti?: string;
  // The policy the approval was raised under (internal/types/types.go ApprovalRequest). A run stamp has
  // policy_generation, plus policy_digest when one was recorded; an MCP stamp has policy_mcp_server and
  // policy_digest, with no generation. An exempt or unstamped row has none of the three. policy_changed is
  // true on a PENDING row whose policy has changed.
  policy_generation?: number;
  policy_digest?: string;
  policy_mcp_server?: string;
  policy_changed?: boolean;
  reason?: string;
  // The two fields below are named `decision_*` ON THE WIRE deliberately —
  // NOT `scope`/`expires_at` — because `scope` would collide with
  // requested_scope above (the raised request's own JSON, part of the dedup
  // index) and a bare `expires_at` would collide with this table's existing
  // expiry concept (EXPIRED state, ExpireStale). See internal/types/types.go's
  // ApprovalRequest for the same naming note.
  //
  // Absent on a PENDING row (nothing decided yet) and on any row decided
  // before this feature shipped. Present only on an egress_domain decision.
  decision_scope?: ApprovalScope;
  // Set only when decision_scope is "until". ISO 8601; nothing server-side
  // transitions the row once this passes — the console derives "expired"
  // client-side (see copy.ts's approvalScopeBadge).
  decision_expires_at?: string;
  // human_takeover only: who has control (the latest to take over) and when they handed back.
  takeover_holder?: string;
  handed_back_at?: string;
  // human_takeover only, while someone holds control: where they drive and the UI app a desktop means, the server's
  // own answer as the take over gave it. Absent on every other row, and when the server could not read the run.
  surface?: "desktop" | "terminal";
  app?: string;
  // When a PENDING request stops waiting and the sweep moves it to EXPIRED:
  // min(requested_at + the run's wait, the run's end), computed server-side
  // from the run row (#567). Absent for a run created before run limits; the
  // deployment's approval expiry still applies.
  expires_at?: string;
  // held / held_until (#1197): internal/approval.Hold(this, now),
  // projected at response time — see isHeld below, the ONE reader of these
  // two fields. held is present on every row; held_until only on a row whose
  // hold is bounded (egress wait_for_review, an Azure DevOps capability
  // escalation, push_content) — absent for an unconditional hold (tool_call,
  // credential_reauth) and for any row that is not held. Both are absent on
  // a DECIDED row.
  held?: boolean;
  held_until?: string;
  // escalation_tier / sla_due_at (notify-e4): where a PENDING approval sits on
  // its notification schedule, projected at response time from the outbox and
  // never stored. escalation_tier is the highest tier already due and is absent
  // at tier 0 (the first notice); sla_due_at is when the next tier is due and
  // is absent when none is left. Both are absent on a DECIDED row.
  escalation_tier?: number;
  sla_due_at?: string;
  // call_text: an MCP call row's arguments and extra params as text, made by the server from the canonical bytes. The
  // card and the CLI show and copy these strings as they are: reading the scope's JSON here would round an integer
  // past 2^53 and shorten a long decimal, while the approval binds the exact value. Absent on every other row, and on a
  // row from a server older than this field (the card then offers Deny only).
  call_text?: MCPCallText;
  // decidable (#2604): the list route's verdict on whether THIS caller may approve or deny this PENDING row
  // (kind, ownership, and the egress_host grant for a member's egress_domain row). Absent when the server did not
  // compute it, then canDecideApproval's role-and-kind guess is all there is. Four-eyes is not folded in.
  decidable?: boolean;
  // walls_block: a walls layer of the run denies this PENDING egress_domain row's host, so no approver can admit
  // it; walls_block_layer says which. Absent otherwise; the server never sends false.
  walls_block?: boolean;
  // walls_block_layer: the first layer, in the approve gate's order, whose deny set walls_block. Absent without
  // walls_block.
  walls_block_layer?: WallsBlockLayer;
  // walls_block_policy: the policy the refusal names when walls_block_layer is "unit" or "boundary".
  walls_block_policy?: PolicyRef;
  // walls_block_name: the agent's display name when walls_block_layer is "agent_rules".
  walls_block_name?: string;
  // walls_block_runner: the runner whose walls deny the host when walls_block_layer is "runner".
  walls_block_runner?: WallsBlockRunner;
  // deciders: who may decide this PENDING row under the unit deciders rule that governs it (owner, unit_admins,
  // group:<name>, then security). Absent when no rule governs the row.
  deciders?: string[];
  // max_scope, second_human: that rule's own cap on how far one decision reaches and whether a second person must
  // decide, beside deciders on the same PENDING rows. Absent when no rule governs the row or the rule sets neither.
  max_scope?: ApprovalScope;
  second_human?: boolean;
  // rules_unreadable: true on a PENDING row a deciders rule could govern when the rules, the unit tree or the run could
  // not be read for this response: a security caller then decides it at once at most, with a second person, and anyone
  // else's decision is refused. Absent when the rules were read, and from a server that predates it (read as false).
  rules_unreadable?: boolean;
  // requested_by: the run's creator, on a PENDING row served to a decider who is not that creator
  // (GET /approvals?decidable_by=me). Absent on the creator's own row.
  requested_by?: string;
  // decision_basis: how a DECIDED row was decided under the unit deciders rule that governed it (owner,
  // unit_admin:<unit id>, group:<name>, security, policy or admin_token), and decision_rule_unit the unit id holding
  // that rule. Absent when no rule governed the decision, and on rows decided by an older server.
  decision_basis?: string;
  decision_rule_unit?: string;
}

// canDecideApproval mirrors the ROLE and KIND checks of internal/api/approvals.go's decide(): an
// operator/admin may decide anything; a member may decide only an
// egress_domain approval — credential and tool_call stay admin-only
// REGARDLESS of ownership (self-approving your own run's credential mint or
// re-opening the clamp's tool_call bound would be self-authorizing under the
// operator's own ceiling). Both callers (approvals.tsx, run-detail.tsx) already
// only ever render rows the caller owns (the list itself is server-scoped —
// see handleListApprovals's creator-pager branch / a run-detail page's
// getRunForInspectOrStop gate), so ownership is a precondition of the row existing
// at all, not something this predicate needs to re-check. It does NOT know the
// egress_host capability: when an admin withholds that grant the server refuses
// a member's egress_domain decision with capability_egress_host, and the strip
// turns the row's buttons off on that first refusal. One MCP call, held kubectl write or held host request is the one tool_call a member may decide (pass the row).
export function canDecideApproval(
  operator: boolean,
  kind: ApprovalKind,
  row?: Pick<ApprovalRequest, "grant_id" | "requested_scope" | "decidable" | "rules_unreadable">,
): boolean {
  // credential_reauth is NOT DECIDABLE BY ANYONE, security operator included:
  // it is resolved by its owner signing in, and the server answers 409 to an
  // approve or a deny (decide()'s rule 3b). A Deny would read as an act of
  // governance and change nothing — findPendingDup matches PENDING only, so
  // the sidecar's next resolve would raise a fresh row. The console renders a
  // door for this kind instead of an Approve/Deny pair.
  if (kind === "credential_reauth") return false;
  if (rulesUnreadableOff(row)) return false;
  if (operator) return true;
  // One MCP call or one held kubectl write (the server's isExactCallRow): its run's owner decides it too (the list
  // is owner-scoped, so a row on screen is the viewer's own), and the server's per-row verdict leads when it sent
  // one. These are the only tool_calls a member may decide.
  if (row && isExactCallRequest({ kind, ...row })) return row.decidable ?? true;
  return kind === "egress_domain";
}

// A row marked rules_unreadable is actionable only when the server's own verdict on it says the caller may decide: a row
// whose run could not be read is marked with no verdict, even for a security caller, and anyone else is refused. One
// predicate for the strip, the Approvals screen, the run's Approvals tab and the run header.
export const rulesUnreadableOff = (row?: Pick<ApprovalRequest, "rules_unreadable" | "decidable">): boolean =>
  !!row?.rules_unreadable && row.decidable !== true;

// How far one decision on a row reaches: Once while its rules cannot be read, else the governing rule's cap.
export const rowCap = (r: Pick<ApprovalRequest, "rules_unreadable" | "max_scope">): ApprovalScope | undefined => (r.rules_unreadable ? "once" : r.max_scope);

// approve/deny's optional third argument — egress_domain only (the server
// 400s a scope on any other kind; see internal/api/approvals.go's rule 4).
// `until` is an ISO decision_expires_at, required by the server iff scope is
// "until".
export interface DecisionOptions {
  scope?: ApprovalScope;
  until?: string;
}

// Builds approve/deny's trailing args: NONE for the default "run" scope — a
// literal 2-argument call, byte-identical to the pre-scope wire body — and
// one DecisionOptions object otherwise. Every decision surface (live-
// approvals, run-detail's cockpit, the approvals console) MUST spread this
// rather than pass a possibly-undefined third positional arg: vitest's
// toHaveBeenCalledWith matches call arity exactly, so `approve(id, reason,
// undefined)` is a 3-element call and fails an assertion pinned to 2 — four
// such assertions exist across the suite.
//
// Deliberately in lib/types, NOT lib/api, even though it exists only to feed
// api/approvals.ts's approve/deny: every UI test that decides an approval
// mocks "lib/api/approvals" wholesale (a hand-written factory naming only
// `approvals.{listApprovals,approve,deny}`), so a second named export living
// in that module resolves to undefined under those mocks — the caller's
// `decisionArgs(...)` call throws, caught by the decide() try/catch, and the
// api call it was building never fires. lib/types is never mocked.
export function decisionArgs(scope: ApprovalScope, until?: string): [] | [DecisionOptions] {
  return scope === "run" ? [] : [{ scope, until }];
}

// isHeld
//
// isHeld lives here, not in wardyn/live-approvals.tsx, because
// screens/runs/board-groups.ts is EAGER (the board is the landing route and
// App.tsx's attention badge shares the rule): importing this predicate from
// live-approvals.tsx would hoist the WHOLE strip — Rollup assigns chunks per
// MODULE — and once the strip grows the mid-run sign-in row, wardyn/model-
// access-copy.ts and through it lib/workspace-providers-copy.ts, past
// bundle-split.test.ts's budget. Here it costs the eager graph the predicate
// and nothing else; live-approvals.tsx re-exports it so its own readers keep
// their import path.
//
// This file is the right home for the same reason decisionArgs is: it is the
// module both sides already depend on, and it is never mocked.

// isHeld: a held request is one the sandbox is still parked on. #1197
// moved the rule server-side (internal/approval.Hold — same arm order, same
// three windows, ported verbatim from what this function used to compute
// client-side) and projects its answer onto the wire as `held`/`held_until`
// (ApprovalRequest above). This is now a ONE-LINE reader of those two fields:
// PENDING alone is not enough (a decided row clears both), held answers
// whether the server currently considers this row parked, and held_until —
// present only on a BOUNDED hold (egress wait_for_review, an Azure DevOps
// capability escalation, push_content; absent for the two unconditional
// holds, tool_call and credential_reauth) — is the boundary this reader
// checks itself against, so the UI flips to "not held" the instant the
// window passes rather than waiting for the next poll.
//
// Exported because the run cockpit's command bar and the board's card state
// the same fact ("N waiting · sandbox held"). Two copies of this test would be
// two truths that can disagree, and the disagreement would read as "nothing is
// holding the sandbox" while the sandbox is, in fact, held.
// ─── Azure DevOps capability escalation (plan slice S10) ───────────────────
//
// The canonical scope of a tool_call raised by injection_ado_capability.go's
// answerADOCapability — see that file's adoCapabityScope doc. Cmd and Tool
// are server-COMPOSED (adoCapabilityCmd), never client-derived: the console
// renders them, it does not reconstruct them from the other fields.
export interface AdoCapabilityScope {
  lane: "azure_devops";
  provider_id: string;
  org: string;
  grant_id: string;
  capability: string;
  repo: string;
  // "protected" is the legacy spelling an older row stored for the same case.
  ref_class?: "outside_run_namespace" | "protected" | "";
  tool: string;
  cmd: string;
}

// The canonical scope of an Azure DevOps credential_reauth: raiseADOConsent's
// Entra-consent-missing chain (mechanism entra_consent, with the scopes still
// needed) or holdForADOSignIn's mid-run sign-in request (mechanism
// entra_signin, reason "signin", no scopes) — internal/api's
// injection_ado_capability.go and injection_ado_signin.go.
export interface AdoConsentScope {
  lane: "azure_devops";
  mechanism: "entra_consent" | "entra_signin";
  reason?: "signin";
  owner: string;
  provider_id: string;
  scopes?: string[];
}

// Structural, never scope-key-based (mirrors the server's own
// adoEscalationScope, internal/api/injection_ado_capability.go): a tool_call
// with grant_id set is a control-plane-raised ADO escalation, an older
// console's generic tool_call card is not.
//
// Takes a Pick, not the full ApprovalRequest: copy.ts's approvalScopeBadge
// (F11, round 2) calls this with its own narrower Pick, and a full-shape
// parameter would refuse that caller structurally even though every field
// this function actually reads is present.
export function isAdoCapabilityRequest<T extends Pick<ApprovalRequest, "kind" | "grant_id" | "requested_scope">>(
  a: T,
): a is T & { requested_scope: AdoCapabilityScope } {
  return a.kind === "tool_call" && !!a.grant_id && a.requested_scope?.lane === "azure_devops";
}

// The scope of one MCP call's approval (internal/types/mcp_call.go MCPCallScope). `arguments` and `extra` are here only
// to read their shape: a number in them has already passed through JSON.parse, so nothing renders them. The card
// renders call_text instead.
export interface MCPCallScope {
  tool: string;
  mcp_server: string;
  mcp_host?: string;
  mcp_tool?: string;
  arguments?: unknown;
  extra?: unknown;
  call_sha256: string;
  harness?: string;
  hold_seconds?: number;
}

// MCPCallText mirrors internal/types.MCPCallText: the canonical arguments and extra params, indented, as text.
export interface MCPCallText {
  arguments: string;
  extra?: string;
}

// KubeCallScope mirrors internal/types.KubeCallScope: one kubectl write a person approves with its exact
// request. body is the canonical JSON the request sends.
export interface KubeCallScope {
  cluster: string;
  namespace: string;
  method: string;
  path: string;
  query?: string;
  media_type?: string;
  body?: unknown;
  call_sha256: string;
  hold_seconds?: number;
}

// Structural, like the server's isMCPCallRow: a tool_call with no grant whose scope carries a call_sha256
// and no cluster or host (a scope with a cluster is a kubectl write, isKubeCallRequest; one with a host is a held
// host request, isHostCallRequest).
export function isMCPCallRequest<T extends Pick<ApprovalRequest, "kind" | "grant_id" | "requested_scope">>(
  a: T,
): a is T & { requested_scope: MCPCallScope } {
  const key = a.requested_scope?.call_sha256;
  return a.kind === "tool_call" && !a.grant_id && typeof key === "string" && key !== "" && a.requested_scope?.cluster === undefined && a.requested_scope?.host === undefined;
}

// Structural, like the server's isKubeCallRow: a tool_call with no grant whose scope carries a call_sha256
// and a cluster.
export function isKubeCallRequest<T extends Pick<ApprovalRequest, "kind" | "grant_id" | "requested_scope">>(
  a: T,
): a is T & { requested_scope: KubeCallScope } {
  const key = a.requested_scope?.call_sha256;
  return a.kind === "tool_call" && !a.grant_id && typeof key === "string" && key !== "" && a.requested_scope?.cluster !== undefined;
}

// HostCallScope mirrors internal/types.HostCallScope (lane host-rule-holds, WIRE.md): one held request to a host a
// rule holds. Approving it lets every request with this host, method and path through for the rest of the run in
// that proxy; the query and body are not in the scope. host is lowercase without port; method is upper case; path is
// in normal form (no query, no dot segments). call_sha256 is HostCallKey(host, method, path); hold_seconds is how long
// the proxy holds the open request. accepts_once, set by the server alone, says the proxy that raised it spends a
// "once" decision on the one held request, so the row may be decided once; absent, only the run is offered.
// exact is present on an approve_each hold only (Go: types.HostExactCall): the origin, the proxy instance that would send
// the request, and the hashes and byte counts of what it carries, never the query or body text. Every key is always
// written. Such a row is approved once, for that one request; it has no run choice and accepts_once does not apply.
export interface HostExactCall {
  scheme: string;
  port: number;
  instance: string;
  query_sha256: string;
  query_bytes: number;
  media_type: string;
  content_type_sha256: string;
  content_type_bytes: number;
  content_encoding: string;
  body_sha256: string;
  body_bytes: number;
}

export interface HostCallScope {
  host: string;
  method: string;
  path: string;
  call_sha256: string;
  hold_seconds?: number;
  accepts_once?: boolean;
  exact?: HostExactCall;
}

// Structural, like the server's isHostCallRow: a tool_call with no grant whose scope carries a call_sha256 and a
// host and no cluster (a cluster is a kubectl write). A host call row is never an MCP call row.
export function isHostCallRequest<T extends Pick<ApprovalRequest, "kind" | "grant_id" | "requested_scope">>(
  a: T,
): a is T & { requested_scope: HostCallScope } {
  const key = a.requested_scope?.call_sha256;
  return (
    a.kind === "tool_call" &&
    !a.grant_id &&
    typeof key === "string" &&
    key !== "" &&
    a.requested_scope?.host !== undefined &&
    a.requested_scope?.cluster === undefined
  );
}

// Structural, like the server's isExactCallRow: one MCP call, one held kubectl write or one held host request.
export function isExactCallRequest<T extends Pick<ApprovalRequest, "kind" | "grant_id" | "requested_scope">>(a: T): boolean {
  return isMCPCallRequest(a) || isKubeCallRequest(a) || isHostCallRequest(a);
}

export function isAdoConsentRequest(
  a: ApprovalRequest,
): a is ApprovalRequest & { requested_scope: AdoConsentScope } {
  return (
    a.kind === "credential_reauth" &&
    a.requested_scope?.lane === "azure_devops" &&
    (a.requested_scope?.mechanism === "entra_consent" || a.requested_scope?.mechanism === "entra_signin")
  );
}

// The canonical scope of a push_content approval — mirrors
// internal/types/push_content.go's PushContentScope exactly. ActsAsKind/
// ActsAsLabel are SERVER-SET (the control plane resolves and stamps them
// before the row is stored); a raise that carried either is refused, so
// every row this console ever reads has both. Commits is present on the
// wire but MUST NEVER be rendered as "commits": for an Azure DevOps REST
// push it is the SHA-256 of the request body, not an object id (see
// push_content.go's own field doc).
export interface PushContentScope {
  repo: string;
  branch: string;
  acts_as: string;
  paths: string[];
  paths_total: number;
  commits: string[];
  // Each ref paired with what the push sets it to (all zeros for a delete) —
  // part of the dedup key, never rendered. Absent on a row raised before it.
  updates?: { ref: string; new: string }[];
  paths_digest: string;
  acts_as_kind: "github_app" | "git_pat" | "ado_entra";
  acts_as_label: string;
}

// isPushContentRequest itself lives in push-content-card.tsx, not here, next
// to isHeld's own board-groups.ts precedent: this module is eager (isHeld
// above is imported into the eager runs board), and the type guard is only
// ever called from the three lazy screens that already import
// push-content-card.tsx for the card itself (live-approvals.tsx,
// run-detail-approvals-tab.tsx, screens/approvals.tsx) — bundling it here
// would hoist that dead-in-the-eager-graph function into the entry chunk for
// nothing. isHeld's own push_content branch below checks `a.kind` directly
// and never calls the guard.

// canDecideApproval's ADO carve-out: authorizeUserDecision
// (internal/api/approvals.go) lets the run's OWNER decide their own run's
// escalation, on top of the security-operator tier ownsRunOrAdmin
// (internal/api/helpers.go) already covers — unlike every other tool_call,
// which stays admin-only regardless of ownership. `securityOperator`, not a
// general operator/admin flag: ownsRunOrAdmin bypasses ownership for
// isSecurityOperator only, matching every other decide-path gate in this
// codebase (0.7 §B). Kept as its own function rather than folded into
// canDecideApproval: that one has no ownership parameter today and every
// other kind it decides needs none.
export function canDecideAdoCapability(securityOperator: boolean, isRunOwner: boolean): boolean {
  return securityOperator || isRunOwner;
}

export function isHeld(a: ApprovalRequest): boolean {
  if (a.state !== "PENDING" || !a.held) return false;
  if (!a.held_until) return true; // an unconditional hold (tool_call, credential_reauth)
  const until = Date.parse(a.held_until);
  return Number.isNaN(until) || Date.now() < until;
}
