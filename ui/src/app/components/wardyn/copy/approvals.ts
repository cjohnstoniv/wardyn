/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ApprovalKind as WireApprovalKind, ApprovalRequest, ApprovalScope } from "../../../lib/types";
import { isAdoCapabilityRequest, isHostCallRequest } from "../../../lib/types";
import { shortTime } from "../../../lib/format";

// Said once, where a viewer would actually feel the consequence (the run's
// own pending-approval banner) — the read/launch/kill viewer tier still means
// their run blocks on an approval exactly like an admin's does; only the
// deciding is out of reach.
export const VIEWER_APPROVAL_BLOCKS_NOTE =
  "This run is blocked until an admin decides it — you can see the requested scope below, but deciding needs the admin role.";

// The run page's Approvals tab: what needs a decision, apart from what is already decided.
export const APPROVALS_TAB = {
  WAITING: "Waiting on you",
  /** Every decision waits on approval rules that cannot be read. */
  WAITING_RETRY: "You can’t decide this right now",
  /** Every decision waits on a hold no one can decide under its current limit. */
  NO_DECISION: "No one can decide this request right now",
  HISTORY: "History",
} as const;

// Approval blast-radius banners (D1) — every approval kind gets two lines:
// what you're approving, and the worst realistic outcome. The scope-specific
// text is filled by the Approvals screen; these are the fixed labels + intents.
export type ApprovalKind = "tool" | "credential" | "egress" | "reauth" | "push" | "takeover" | "download";
export const APPROVAL_BANNER_LABEL = {
  what: "What you're approving:",
  blast: "Blast radius:",
} as const;
export const APPROVAL_KIND_LABEL: Record<ApprovalKind, string> = {
  tool: "Tool call",
  credential: "Credential",
  egress: "Network egress",
  reauth: "AWS sign-in",
  // Hand-copied literal, not an import of copy/push.ts's PUSH.KIND_LABEL:
  // this file is on the ApprovalKindChip path (primitives.tsx), which the
  // board and the live cockpit strip both reach eagerly, and copy/push.ts's
  // other strings belong to the push card alone — same reasoning
  // approvalScopeBadge's own hand-copied ADO strings give below. Cross-
  // checked against PUSH.KIND_LABEL in push-content-card.test.ts so the two
  // cannot drift.
  push: "Push",
  // "Needs you" (M8-Banner-A's Approvals card chip).
  takeover: "Take over",
  // A reviewed download (desktop.download review).
  download: "Download",
};

// The ONE console label for the CANCELLED approval state (the run ended before
// anyone decided it — internal/types/types.go ApprovalCancelled). Every other
// state is title-cased from the wire value by ApprovalStateBadge; this one is a
// key so the owner's wording lands in one place.
// Frozen by #206 (matches workspace-providers-prompt.md §7.6 verbatim).
export const APPROVAL = {
  STATE_CANCELLED: "Cancelled",
  // B4, console half: what a human reads WHERE the Approve/Deny pair used to
  // be once the run has ended, and on the decided row the cascade wrote. One
  // string for both surfaces on purpose — they state the same fact, and two
  // copies would be two wordings of it.
  CANCELLED_BODY: "The run ended before anyone decided this. Nothing was approved and nothing was denied.",
  // The archive's own line, by the reason the cancellation recorded (internal/api terminalCancelReason): a run that
  // was lost to an outage or a reboot may still be going, so it is not said to have ended; no reason is neutral.
  CANCELLED_LOST: "Wardyn lost contact with the run and cancelled this request. Nothing was approved and nothing was denied.",
  CANCELLED_UNKNOWN: "Cancelled before anyone decided this. Nothing was approved and nothing was denied.",
  cancelledBody: (reason: string | undefined): string => {
    switch (reason) {
      case "run_lost":
        return APPROVAL.CANCELLED_LOST;
      case "run_ended":
      case "run_killed":
      case "run_completed":
      case "run_failed":
      case "run_stopped":
      case "run_terminated":
        return APPROVAL.CANCELLED_BODY;
      default:
        return APPROVAL.CANCELLED_UNKNOWN;
    }
  },
  // P0.3 (R3-F001/F108/F145): an egress_domain approval is HOST-WIDE — the
  // server strips any port before it keys the decision (approvalHostKey,
  // internal/egress/proxy/approvals.go). 0.7.2 aligns the three surfaces to SAY
  // so rather than rely on it quietly; the port-scoped semantic is 0.8's.
  HOST_WIDE_NOTE: "This covers the host, not one port — an approval here answers every port on it.",
} as const;

// Approval escalation chips (notify-e4, packet M6 S2, approved 2026-10-03):
// pending cards only. Level counts from 1; tier 0 (the first notice) shows no chip.
export const APPROVAL_ESCALATION = {
  ESCALATED: (n: number) => `Escalated · level ${n}`,
  ESCALATES: (rel: string) => `Escalates ${rel}`,
  ESCALATED_TITLE: "Sent to the next contacts on the list your admin set.",
} as const;

// Egress-approval decision scopes — egress_domain only. Canon strings from
// egress-scopes-PHASE0-COPY.md (the sign-off artifact; the mock/copy spec is
// UI source of truth in this repo — do not paraphrase these). Consumed by the
// three decision surfaces (live-approvals.tsx, reason-dialog.tsx) plus the
// blast-radius banner and decided-row badge (approvals.tsx, run-detail.tsx).
export const APPROVAL_SCOPE_ORDER: ApprovalScope[] = ["once", "run", "until", "always"];

// Menu label, approve flavor.
export const APPROVAL_SCOPE_LABEL: Record<ApprovalScope, string> = {
  once: "Once",
  run: "This run",
  until: "Until…",
  always: "Always",
};
// The honest sub-label under each approve option — Phase 0 §1. "Once"
// deliberately says CONNECTION, not request: on HTTPS the proxy sees one
// CONNECT tunnel and everything inside it rides one decision; on plain HTTP it
// re-decides per request. "Connection" is true for the first and understates
// the second, which is the safe direction.
export const APPROVAL_SCOPE_HINT: Record<ApprovalScope, string> = {
  once: "This one connection, or one retry within 60 seconds if it was HTTPS and got nothing back. Then it asks again.",
  run: "Every attempt until this run ends. (default)",
  until: "Every attempt until a time you pick, or this run ends.",
  always: "Also saves it to the workspace — future runs start with it.",
};
// Menu label, deny flavor — Phase 0 §2.
export const DENY_SCOPE_LABEL: Record<ApprovalScope, string> = {
  once: "Deny once",
  run: "Deny for this run",
  until: "Deny until…",
  always: "Deny always",
};
export const DENY_SCOPE_HINT: Record<ApprovalScope, string> = {
  once: "Blocks this one connection. The next attempt asks again.",
  run: "Blocks it for the rest of this run.",
  until: "Blocks it until a time you pick.",
  always: "Also saves the block to the workspace — future runs start blocked.",
};

// Preset durations behind "Until…" (Phase 0's control shape). ms, not sec —
// callers do `new Date(Date.now() + ms)`.
// Shown beside a picked time that has already passed; the server refuses it with decision_expires_at in the past.
export const UNTIL_PAST = "That time has already passed. Pick a later one.";
// Beside the time picker while "Until…" is chosen and no time is, which is why the confirm button is off.
export const UNTIL_MISSING = "Pick a time for this to run until, or choose another scope.";

export const UNTIL_PRESETS: { label: string; ms: number }[] = [
  { label: "15 minutes", ms: 15 * 60_000 },
  { label: "1 hour", ms: 60 * 60_000 },
  { label: "8 hours", ms: 8 * 60 * 60_000 },
  { label: "24 hours", ms: 24 * 60 * 60_000 },
];

// The deny confirm dialog's description (Phase 0 §3) must not read "Denying
// blocks this host for the rest of the session — there is no undo and no
// re-raise once it's denied" — that is wrong for `once` (which re-raises on
// the next attempt) and wrong for `always` (which outlives "the session" AND
// can be undone in the workspace's egress settings). `until` must render the
// honest reason it's missing a time rather than silently rendering
// "undefined".
export function denyDialogCopy(scope: ApprovalScope, opts: { until?: string } = {}): string {
  switch (scope) {
    case "once":
      return "Denying blocks this one connection. The agent can try again, and you'll be asked again.";
    case "until":
      return `Denying blocks this host until ${opts.until ? shortTime(opts.until) : "the time you pick"}. After that you'll be asked again.`;
    case "always":
      return "Denying blocks this host for the rest of this run and saves the block to the workspace, so future runs start blocked. You can undo it in the workspace's egress settings.";
    case "run":
    default:
      return "Denying blocks this host for the rest of this run. The agent won't be able to reach it, and you won't be asked again.";
  }
}

// The blast-radius banner's egress_domain case (Phase 0 §4) — consumed by
// approvals.tsx's deriveBanner ONLY, always called with the "run" scope: the
// PENDING card previews what a plain Approve does, before any scope is
// chosen, and that preview never sees the scope picker inside ReasonDialog
// (a separate component). reason-dialog.tsx does NOT read this function — its
// own live per-option comparison is APPROVAL_SCOPE_HINT/DENY_SCOPE_HINT below,
// a deliberately shorter, host-less copy family (all four scopes shown side
// by side, so brevity matters more than the fuller prose here). The two
// families are NOT single-sourced and can drift; keep them saying the same
// thing about each scope by hand when either changes.
//
// The Phase 0 spec interpolates a {workspace} name into the `always` case;
// this console has no workspace-name lookup in hand on either call site (only
// workspace_ids — see runs.ts), so it says "the workspace" rather than
// inventing or fetching one. Upgrade path: thread a name through once a
// caller actually has one resolved.
export function egressBlastRadius(scope: ApprovalScope, host: string, until?: string): { what: string; blast: string } {
  switch (scope) {
    case "once":
      return {
        what: `One outbound connection to ${host}.`,
        blast: "That one connection. The next attempt stops and asks you again.",
      };
    case "until":
      return {
        what: `Outbound access to ${host} until ${until ? shortTime(until) : "the time you choose"}.`,
        blast: `The run can reach ${host} until then; after that it asks again.`,
      };
    case "always":
      return {
        what: `Outbound access to ${host}, saved to the workspace.`,
        blast: `This run and every future run of the workspace can reach ${host} without asking. Undo it in the workspace's egress settings.`,
      };
    case "run":
    default:
      return {
        what: `Outbound access to ${host} from this run.`,
        blast: `The run can reach ${host} until it ends. No other new domain opens.`,
      };
  }
}

// Disabled-`Always` reason, no-workspace case (Phase 0 §5) — the OTHER gate,
// non-operator, reuses OPERATOR_ONLY_REASON below rather than a second string.
export const ALWAYS_NEEDS_WORKSPACE = "Always needs a workspace — this run isn't attached to one.";

// Decided-row scope badge (Phase 0 §6) — "once" / "this run" / "until 5:04 PM"
// / "always" / "expired". undefined for a non-egress_domain kind, a row with
// no recorded decision (PENDING, or decided before this feature shipped), or
// EXPIRED (ExpireStale writes the zero scope deliberately — see
// internal/approval/approval.go — an expiry is a sweep nobody decided, not a
// scope worth badging). Callers pair this with the existing
// ApprovalStateBadge, which already says Approved/Denied — this is just the
// "· once" half.
export function approvalScopeBadge(
  item: Pick<ApprovalRequest, "kind" | "state" | "decision_scope" | "decision_expires_at" | "grant_id" | "requested_scope">,
): string | undefined {
  // S10 round 2 (F11): a decided ADO escalation reads the canon
  // OUTCOME_ALLOWED_ONCE/RUN phrase (§7.6), not the lowercase word every
  // other kind shares — adoDecisionRule never produces until/always, and a
  // DENIED row needs no extra badge (#414: every ado deny means the same
  // thing regardless of scope). Hand-copied literals, not an ADO import
  // (round 3): this file is EAGER (primitives.tsx), and ado-entra-copy.ts is
  // #415's full ~300-line canon — importing it here blew the entry-chunk
  // budget. Cross-checked in copy-approval-scope-badge.test.ts, same
  // discipline lib/reauth-waiting-copy.ts's own hand-copied strings follow.
  if (isAdoCapabilityRequest(item)) {
    if (item.state !== "APPROVED" || !item.decision_scope) return undefined;
    return item.decision_scope === "once" ? "Allowed once" : "Allowed for this run";
  }
  // A held host request (B5): approving covers the method and path for the rest of the run in this proxy, unless the
  // row's proxy accepts once and the decision recorded once. An earlier row may record once though its proxy kept the
  // answer for the run, so once alone does not narrow the badge. A denial needs no badge.
  if (isHostCallRequest(item)) {
    if (item.state !== "APPROVED") return undefined;
    return item.decision_scope === "once" && item.requested_scope.accepts_once === true ? "Allowed once" : "Allowed in this proxy";
  }
  if (item.kind !== "egress_domain") return undefined;
  if (item.state !== "APPROVED" && item.state !== "DENIED") return undefined;
  const scope = item.decision_scope;
  if (!scope) return undefined;
  if (scope === "until") {
    const expired = !!item.decision_expires_at && new Date(item.decision_expires_at).getTime() <= Date.now();
    return expired ? "expired" : item.decision_expires_at ? `until ${shortTime(item.decision_expires_at)}` : "until";
  }
  return APPROVAL_SCOPE_LABEL[scope].toLowerCase();
}

// D7 — the tag LiveApprovals shows on a pending row whose host matches the
// agent CLI's own known telemetry endpoint (WARDYN_ALLOW_AGENT_TELEMETRY
// opt-in, or a historical run from before that switch defaulted to
// suppressing it). Cockpit-adjacent, not a screen of its own — kept beside
// RUN_COCKPIT rather than folded into it.
export const TELEMETRY_TAG = {
  label: "Agent telemetry",
  title: "The agent CLI's usual diagnostics endpoint. Approve or deny it like any other host.",
};


// ui-approvals-2: the wire kind (ApprovalRequest.kind, e.g. "egress_domain")
// -> this file's copy-vocabulary kind (ApprovalKind above). Hoisted from
// approvals.tsx (its own kindLabel() reads it via APPROVAL_KIND_LABEL) so
// ApprovalKindChip (primitives.tsx) renders the SAME human label as every
// title/banner derived from APPROVAL_KIND_LABEL, instead of keeping a
// second, wire-shaped label table of its own.
export const WIRE_TO_COPY: Record<WireApprovalKind, ApprovalKind> = {
  credential: "credential",
  egress_domain: "egress",
  tool_call: "tool",
  // Its OWN kind, not "credential" (UX round B3): mapping it there would make
  // /approvals title the row "Mint a scoped credential" and paint the
  // blast-radius banner over a request that mints nothing.
  credential_reauth: "reauth",
  push_content: "push",
  human_takeover: "takeover",
  file_download: "download",
};

// Hoisted from approvals.tsx (kept out of live-approvals.tsx's own module,
// which is a static import — see live-approvals.tsx's H2 comment for why the
// screen module itself can't be the source instead) so both files read the
// SAME kind-sniffing heuristic rather than keeping two that could drift.
export type CredentialKind = "git_pat" | "github_token" | "api_key" | "ssh_key" | "generic";
// H7 fix: requested_scope never carries the grant KIND (ApprovalRequest.kind is
// only the wire-level "credential"/"egress_domain"/"tool_call"), so this stays a
// key-sniffing heuristic. Order matters:
//  - key_secret_ref is UNIQUE to ssh_key (broker.sshKeyScope) — must be checked
//    before the git_pat fallback, or every ssh_key approval (a PRIVATE KEY
//    the proxy signs with, not a PAT) rendered the git_pat banner.
//  - api_key's scope ALSO carries secret_name (the broker requires it), so the
//    api_key discriminators (header/format) must be checked before the git_pat
//    fallback — otherwise every api_key approval renders the git_pat banner,
//    which claims the agent's process can read the key (the opposite of
//    api_key's proxy-side injection design).
// a MINIMAL api_key scope ({host,secret_name} only, header/format
// omitted since the broker defaults them) is indistinguishable from a minimal
// git_pat scope ({host,secret_name}, username omitted) by keys alone — genuine
// wire-format ambiguity, not fixable client-side. We bias the fallback toward
// git_pat: it's the safer direction (never under-claim exposure) and the only
// in-app path that produces a truly minimal scope today (git_pat with a blank
// username field). Upgrade path: expose the real GrantKind on ApprovalRequest.
export function credentialKind(scope: Record<string, unknown>): CredentialKind {
  if ("repos" in scope || "permissions" in scope) return "github_token";
  if ("key_secret_ref" in scope) return "ssh_key";
  if ("header" in scope || "format" in scope) return "api_key";
  if ("secret_name" in scope || "username" in scope) return "git_pat";
  return "generic";
}


// F2MULTI-4: which agent raised an approval on a run with two or more agents. The card's line is
// LINE_PRE + the agent's name (bold) + LINE_POST(n); the run page strip's is STRIP(agent).
export const APPROVAL_ASKED = {
  LINE_PRE: "Asked by ",
  LINE_POST: (n: number) => `, one of ${n} agents in this run`,
  STRIP: (agent: string) => `· Asked by ${agent}`,
} as const;

// One MCP call's approval card (wardyn/mcp-call-card.tsx). The arguments are shown as the server's exact text.
export const APPROVAL_MCP_CALL = {
  TITLE: "Approve one MCP tool call",
  ONCE: "Once",
  FIELD_SERVER: "Server",
  FIELD_TOOL: "Tool",
  FIELD_SERVER_TOOL: "Server tool",
  WHAT: (tool: string, server: string) => `the run calls ${tool} on ${server} with the arguments below.`,
  BLAST:
    "the server receives exactly these arguments and does what the tool does there. A call with different arguments is not covered.",
  ARGUMENTS: "Arguments",
  EXTRA: "Other parameters",
  COPY_ARGUMENTS: "Copy arguments",
  COPY_EXTRA: "Copy other parameters",
  FINGERPRINT: (hex: string) => `Call ${hex}`,
  APPROVE_NOTE: "Approves this one call with exactly these arguments. A different call asks again.",
  DENY_NOTE: "Rejects this request and identical retries.",
  APPROVE: "Approve once",
  DENY: "Deny",
  HELD_NOTE:
    "The agent's call is waiting at the proxy for a short time. Approving sends it now, or the next time the run makes this same call.",
  HELD_EXPIRED: "No longer waiting. Approving lets the next identical call through, once.",
  NO_TEXT: "This server did not send the call's exact arguments, so Approve is off. Deny stays available.",
  CANNOT_DECIDE: "Only the run's owner or an admin can decide this.",
  LIST_TITLE: (tool: string, server: string) => `Call ${tool} on ${server}`,
} as const;

// The policy a bound approval was raised under, and what a changed policy does to it (console frames 1-4). The run line
// reads "Assigned" because option (ii) of the stamp's start rule stamps the generation Wardyn assigned, not one the
// proxy confirmed; the digest part is dropped when none was recorded.
export const APPROVAL_POLICY = {
  STAMP_RUN: (generation: number, digest12: string) =>
    `Assigned policy generation ${generation}${digest12 ? ` (sha256 ${digest12}…)` : ""}`,
  STAMP_MCP_PRE: "Raised under the policy of MCP server ",
  STAMP_MCP_POST: (digest12: string) => ` (sha256 ${digest12}…)`,
  STAMP_UNKNOWN: "Policy at request time unknown",
  COPY_DIGEST: "Copy the policy's SHA-256",
  BANNER: "Wardyn can't verify that this approval matches the current policy. You can no longer decide it.",
  TOAST_CHANGED: "Wardyn closed this request because it could not verify a current policy match. A later attempt needs a new approval.",
  CLOSED: "Closed because Wardyn could not verify a current policy match. Nobody approved or denied this request.",
  ENDED: "Wardyn ended this earlier approval because it could not verify a current policy match. A later attempt needs a new approval.",
  CLOSE: "Close",
  CLOSE_HINT: "This request is no longer valid under the current policy. Close it to take it off the list.",
  CLOSE_REASON: "Closed from the console: no longer valid under the current policy",
  TOAST_CLOSED: "Request closed. A later attempt needs a new approval.",
  CLOSE_FAILED: "Couldn't close this request",
  CLOSE_UNAVAILABLE: "This server can't close requests yet. The request is unchanged. Try again after the upgrade finishes.",
  NOW_CURRENT: "This request matches the current policy again, so it was not closed. Approve or deny it instead.",
} as const;

// An exact request hold's card (wardyn/host-call-card.tsx, effect approve_each): the origin, the proxy instance and the
// fingerprints of what the request carries. The query and body text are never shown.
export const APPROVAL_HOST_EXACT = {
  TITLE: "Approve one request to one host",
  BADGE: "This exact request, once",
  APPROVE: "Approve this request once",
  INSTANCE: (hex12: string) => `Proxy instance: ${hex12}…`,
  COPY_INSTANCE: "Copy the full proxy instance id",
  QUERY_NONE: "Query: none",
  QUERY: (bytes: string, hex12: string) => `Query: ${bytes} bytes · sha256 ${hex12}…`,
  COPY_QUERY: "Copy the query's SHA-256",
  BODY_EMPTY: "Body: empty",
  BODY: (bytes: string, rounded: string, media: string, hex12: string) =>
    `Body: ${bytes} bytes${rounded ? ` (${rounded})` : ""}${media ? ` · ${media}` : ""} · sha256 ${hex12}…`,
  COPY_BODY: "Copy the body's SHA-256",
  CONTENT_TYPE_NONE: "Content-Type: none",
  CONTENT_TYPE: (bytes: string, hex12: string) => `Content-Type: ${bytes} bytes · sha256 ${hex12}…`,
  COPY_CONTENT_TYPE: "Copy the Content-Type's SHA-256",
  ENCODING: (encoding: string) => `Content-Encoding: ${encoding || "none"}`,
  WHAT: (method: string, path: string, authority: string) =>
    `Allow this proxy instance to send one matching ${method} to ${path} on ${authority}.`,
  BLAST: "Wardyn hides the query and body. Approval lets this proxy send at most one matching request. Other headers are outside this approval and may differ.",
  CHECKED: "Checked before sending: scheme, host, port, method, path, query, body, Content-Type, Content-Encoding, and the proxy that sends it.",
  WAIT_NOTE: (seconds: number) => `The proxy waits up to ${seconds} seconds for this attempt. After that, approval cannot resume this attempt.`,
  DENY_NOTE: "Deny blocks matching requests in this proxy instance for the rest of the run. Another instance can ask again.",
} as const;

// The approval rules for a request cannot be read (the row's rules_unreadable): the decision is capped at Once, and a
// second person decides. Shown with an egress request or a host request that takes Once; the Deny hints stay their own.
export const RULES_UNREADABLE = {
  NOTICE_TITLE: "Wardyn can’t read the approval rules for this request right now.",
  NOTICE_BODY: "Only this request can be approved. Ask someone with approval access who didn’t start the run to decide it, or try again later.",
  SCOPE_HINT: "Choose Once while the approval rules are unavailable.",
  ONCE_HINT: "Allows this one request. The next one asks again.",
  AFTER_REFUSAL: "That choice is unavailable. Choose Once or try again later.",
  DEFAULT_ONCE_NOTE: "Approve allows this request once.",
  // A hold that takes no one-request answer: nothing on it can be decided until the rules can be read.
  RETRY_ONLY: "The approval rules can’t be read right now. Try again later.",
} as const;
