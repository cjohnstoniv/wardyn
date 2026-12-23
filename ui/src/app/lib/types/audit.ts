/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Audit events + the run-detail supporting shapes projected from them.
export type ActorType = "human" | "agent" | "system" | "service";

export type Outcome = "success" | "failure" | "denied";

export interface AuditEvent {
  id: string;
  time: string;
  run_id?: string;
  actor_type: ActorType;
  actor: string;
  action: string;
  target?: string;
  outcome: Outcome;
  source_ip?: string;
  data?: Record<string, unknown>;
  // The tamper-evidence chain (internal/types/types.go's AuditEvent.PrevHash/
  // RowHash, migration 0047): row_hash = SHA-256(prev_hash || canonical
  // serialization of the fields above), computed BY POSTGRES on insert.
  // Populated on the WRITE path only — the paginated GET /audit read
  // deliberately does not select them, so both are absent on everything this
  // console renders from that endpoint. The chain itself is verified through
  // GET /api/v1/audit/chain/verify, never by reading these back off a row.
  prev_hash?: string;
  row_hash?: string;
  // The enrolled device that forwarded this row (AuditEvent.DeviceID), read
  // from the stored row; absent on rows this control plane wrote itself.
  device_id?: string;
}

// Whose refusal an `egress.deny` audit row records (pkg/client.EgressRefusal), read
// off the row's `data`. Absent keys mean the row is not classified, which is not
// the same as by = "unknown". `layer`/`layer_name` ride by = "wardyn" only.
export type EgressRefusedBy = "wardyn" | "outside" | "unknown";
export interface EgressRefusal {
  by: EgressRefusedBy;
  refusal_reason: string;
  layer?: string;
  layer_name?: string;
}

// A sealed audit field whose person was erased reads this string on the wire
// (internal/audit/seal.go's ErasedValue), in the feed and in every export.
export const ERASED_VALUE = "[erased]";

/** The names of an event's fields that were erased on request: `target`, and
 *  every leaf of `data` (at any depth) that carries the erased value. */
export function erasedFieldNames(e: AuditEvent): string[] {
  const out: string[] = [];
  if (e.target === ERASED_VALUE) out.push("target");
  const walk = (v: unknown, key: string) => {
    if (v === ERASED_VALUE) out.push(key);
    else if (v && typeof v === "object") {
      for (const [k, child] of Object.entries(v as Record<string, unknown>)) walk(child, k);
    }
  };
  for (const [k, v] of Object.entries(e.data ?? {})) walk(v, k);
  return out;
}

// Audit retention (internal/types/audit_retention.go): GET /audit/retention
// and POST /audit/retention/drop, security tier only.
export interface AuditRetentionPolicy {
  days: number;
  /** What the drop applies now; 0 is forever. */
  effective_days: number;
  /** Set together, for a decrease that has not taken effect yet. */
  pending_days?: number;
  pending_effective_at?: string;
}

export interface AuditRetentionPartition {
  name: string;
  /** Absent for the legacy partition, which starts at the beginning of the log. */
  lo?: string;
  hi?: string;
  rows: number;
  state: "closed" | "open" | "future";
  /** The server's answer: would a drop take this partition now. Never computed in the browser. */
  eligible: boolean;
  /** When not eligible, the reason a drop would refuse with (an audit_retention_* wire reason). */
  refusal?: string;
}

export interface AuditRetentionStatus {
  policy: AuditRetentionPolicy;
  cutover: string;
  partitions: AuditRetentionPartition[];
  months_ahead: number;
}

export interface AuditRetentionDrop {
  partition: string;
  rows: number;
  seq_lo: number;
  seq_hi: number;
  digest: string;
  event_seq: number;
}

// Tool-rule decisions
// tool_rules lets a policy answer a tool call without waking anyone
// (internal/egress/proxy/tool_rules.go). An `allow` or a `deny` creates NO
// approval card, so the audit trail is the only place that decision is ever
// visible — and it rides an egress.allow / egress.deny event whose target is
// the CONTROL PLANE, because emitLocalDecision logs against controlPlaneURL's
// host (local_routes.go). data.rule_source is what makes it distinguishable
// from real network egress at all.
//
// The one runtime export in this file, and deliberately here: BOTH the egress
// projection that must exclude these rows (lib/api/audit.ts) and the component
// that relabels them (wardyn/audit-decision.tsx) read it, and lib/api must not
// import from components/.
const TOOL_RULE_SOURCES: Record<string, "allow" | "deny"> = {
  "policy:tool-allow": "allow",
  "policy:tool-deny": "deny",
};

export interface RuleDecision {
  /** The effect the rule applied. */
  effect: "allow" | "deny";
  /** The wire rule_source, verbatim — the audit trail's "which rule". */
  source: string;
}

// toolRuleDecision reports whether this event is a tool call the run's own
// tool_rules answered, and which rule did it. Null for everything else —
// including a human's approval.decide, which the row already describes in its
// own words, and real egress, which names a host.
//
// Deliberately keyed on rule_source, not on the action alone: egress.allow is
// also every ordinary allowed connection.
export function toolRuleDecision(e: AuditEvent): RuleDecision | null {
  const source = e.data?.rule_source;
  if (typeof source !== "string") return null;
  const effect = TOOL_RULE_SOURCES[source];
  return effect ? { effect, source } : null;
}

// NETWORK_FAULT_SOURCES are the egress.deny rows that are not a refusal: the
// proxy let the connection through its guards and the network then failed it
// (the dial never completed, or the tunnel died after it opened).
const NETWORK_FAULT_SOURCES = new Set(["builtin:dial-failed", "builtin:tunnel-failed"]);

// isNetworkFault reports whether an egress.deny row records a connection that
// failed rather than one Wardyn refused. Keyed on rule_source, never on label
// text, so a copy change cannot silently turn a fault back into a denial.
export function isNetworkFault(e: AuditEvent): boolean {
  const source = e.data?.rule_source;
  return e.action === "egress.deny" && typeof source === "string" && NETWORK_FAULT_SOURCES.has(source);
}

// rule_source console labels (6a): ruleSourceLabel and RuleSourceLabel moved
// to wardyn/audit-decision.tsx (bundle-split fix, #181) — unlike
// toolRuleDecision above, RuleSourceChip (audit-decision.tsx) is its ONLY
// reader; lib/api/audit.ts's egress projection keys on toolRuleDecision alone
// (see audit.test.ts's 6a negative control) and never called this one. So it
// carried no lib-must-not-import-components constraint, and living here only
// hoisted an always-lazy label table (plus #181's five push_* branches) into
// the eager entry chunk for nothing — see push-content-card.tsx's
// isPushContentRequest for the identical pattern.

// Run detail supporting shapes (UI-side, projected from audit events)
export interface CredentialGrant {
  id: string;
  scope: string;
  audience: string;
  state: "active" | "expired" | "revoked";
  minted_at?: string;
  expires_at?: string;
  jti?: string;
  /** The host the grant's scope names (git_pat, ssh_key); absent for other kinds. */
  host?: string;
  /** The grant's scope as the server sent it, for the sentence the console reads it as. */
  scopeData?: Record<string, unknown>;
}

export interface EgressDecision {
  id: string;
  time: string;
  domain: string;
  decision: "allow" | "deny" | "pending" | "failed";
  bytes?: number;
  // B3: the approval an `egress.hold` row raised (the audit row's own
  // data.approval_id — docs/AUDIT-ACTIONS.md). Absent on allow rows, on a deny row
  // unless its failed connection gave a once approval back, and on an older trail. It exists because a pending ROW is history, not state — the
  // hold it records may have been approved a minute later — so this is the only
  // link from a row the held-count no longer counts to what was decided.
  approval_id?: string;
}

// Why a run ended badly (M7(b))
// The console half of the CLI's runFailureReason (cmd/wardyn/commands.go): the
// reason a run FAILED, was KILLED, or was auto-stopped is only ever in its
// audit trail, and the run page already fetches that trail. No new endpoint.
//
// The set is deliberately small and closed. A cause this build does not
// recognise is "unknown" — the block then renders the state and a link to the
// trail and says nothing more, rather than inventing advice (CONSOLE-RULES §10:
// never overclaim).
export type RunEndingKind =
  | "image" // run.build failed: the sandbox image could not be built, so nothing ran
  | "selftest" // run.selftest failed CLOSED: the wrapped image was refused before any task
  | "killed" // an operator killed it (see RunEnding.evidence for what the trail proves)
  | "auto_stop" // the idle reaper stopped it — the policy working, not a fault
  // the dispatch-time model-credential refusal (0.7.6 Finding 3): the declared
  // model-access lane could not carry this run. The SERVER's sentence is the
  // whole explanation — there is no ENDING_COPY row for it — and the console's
  // only addition is the sign-in itself, where a sign-in this viewer can
  // complete would repair it.
  | "credential"
  // run.create/failure stamped reason "sandbox_create": the runner could not
  // create the sandbox, so nothing ran.
  | "sandbox_create"
  // run.create/failure stamped reason "relay_ip_fenced": a Kubernetes runner gave the run's proxy a pod
  // IP it still fences for an earlier run whose termination is unknown, so it stopped this one first.
  | "relay_ip_fenced"
  // run.exec/failure stamped reason "agent_start": the sandbox exists but the
  // start call failed. The agent may have begun unless run.complete says exec_started false.
  | "agent_start"
  | "unknown";

export interface RunEnding {
  kind: RunEndingKind;
  /** The audit action carrying the evidence ("run.kill", "run.build", …). */
  action: string;
  outcome?: Outcome;
  /** Who the audit row names — the killer, or wardynd for a system event. */
  actor?: string;
  /** When that event was recorded. */
  time?: string;
  /**
   * The failing step's own reason, verbatim off the audit row — the same
   * error/reason/detail keys, in the same order, the CLI's runFailureReason
   * reads (cmd/wardyn/commands.go). Absent when the row carried none.
   */
  detail?: string;
  /**
   * For `credential`: the model provider the refusal names (`data.provider`,
   * #532). A provider run's door is keyed by this alone (#543).
   */
  provider?: string;
  /**
   * For `killed`: what the trail proves about the kill (#1487). The LATEST
   * run.kill row decides — success is `confirmed`, a success whose sandbox stop
   * was queued for an offline runner (`data.sandbox_stop` "queued") is `queued`,
   * any other outcome is `partial` (a teardown step failed), and no row at all
   * is `unknown`. A success whose stop was still being confirmed
   * (`"confirming"`) waits for the run.kill.confirm row: success is
   * `confirmed`, failure is `partial`, none yet is `confirming`, and none once
   * the page's wait is over is `unconfirmed`. Any other `sandbox_stop` value is
   * `unconfirmed`.
   */
  evidence?: "confirmed" | "queued" | "confirming" | "unconfirmed" | "partial" | "unknown";
}
