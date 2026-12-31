/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Audit log + the egress projection derived from audit events (the backend has
// no /egress endpoint — egress decisions are read off audit rows).
import type {
  AuditEvent,
  AuditRetentionDrop,
  AuditRetentionStatus,
  EgressDecision,
  Outcome,
  RunEnding,
  RunEndingKind,
  RunState,
} from "../types";
// The tool-rule decision lives with the audit shapes it reads (lib/types/audit.ts)
// so both the egress projection below and wardyn/audit-decision.tsx take it from
// one place — lib/api must not import from components/.
import { isNetworkFault, toolRuleDecision } from "../types";
import { asJson, errEnvelope, HttpError, num, str, unwrapList, wfetch, withLimit } from "./core";

// The SOLE named table of pre-0.8 audit action names Wardyn's OWN readers of
// PERSISTED rows still accept (owner ruling, 2026-09-25, #1062 — the TS twin
// of internal/api/audit_legacy.go's legacyAuditActions; same law, one table
// per language, because there is no read-time query that can canonicalize a
// name at the database level).
//
// READ-SIDE ONLY. Audit rows are hashed and append-only — a row written
// under the old name is never rewritten — so a reader of history has to keep
// recognising both spellings forever. NEVER pass one of these old names to
// an emitter; canonicalAuditAction only widens what a reader accepts, it
// never changes what gets written. See docs/AUDIT-ACTIONS.md's "Renamed in
// 0.8" appendix for the full rename list; this table holds only the pairs a
// console reader actually has to compare against.
export const LEGACY_AUDIT_ACTIONS: Record<string, string> = {
  "session.recording": "session.recording.write",
  "egress.pending": "egress.hold",
};

// canonicalAuditAction returns the 0.8 name a reader should compare against.
// An action already on the 0.8 grammar, or one this table does not know,
// passes through unchanged.
export function canonicalAuditAction(a: string): string {
  return LEGACY_AUDIT_ACTIONS[a] ?? a;
}

// An egress row that came through a runner's spool (0.9, M-RN-3 RS7), which carries every decision, not only
// those made while the runner was disconnected: its own time is `observed_at` (spooled_at), not the arrival
// time the chain records; and a `builtin:spool-full` denial is the runner refusing because its offline log was full
// (spool_full), not a policy decision. Both are absent on every other row.
// A run ending, with the one fact a runner's revocation adds: the runner was revoked, and was connected or
// not when it happened (the run.kill row's runner_online). Absent on every other ending.
export type RunEndingFacts = RunEnding & {
  runnerRevoked?: { online: boolean };
  /** For a `partial` kill: the failed step is on the run.kill.confirm row, not the run.kill row. */
  confirmFailed?: boolean;
  /** For an `unconfirmed` kill: the run.kill row records a sandbox_stop other than one still being confirmed. */
  otherStop?: boolean;
  /** For `killed`: the id of the run.kill row that decided it, so each kill gets its own wait on the run page. */
  killId?: string;
};

export type SpooledEgressDecision = EgressDecision & {
  spooled_at?: string;
  spool_full?: boolean;
  /** The MCP server whose sandbox made the connection (the row's `mcp_sandbox` datum); absent for the agent's own. */
  mcp_sandbox?: string;
  /** A call the agent made to an MCP server whose sandbox was not running (rule_source brokered:mcp:relay-down): the server's key, "" when the row's path does not name one. Absent on every other row. */
  mcp_relay_down?: string;
};

// The rule_source of the refusal a runner records when its offline log is full (internal/runnerspool).
const SPOOL_FULL_RULE = "builtin:spool-full";
// The rule_source of a call the MCP proxy never took, and the path the proxy records for it: /wardyn/mcp/<redacted:harness>/<server key>
// (mcp_broker.go routeMCPBroker, mcpRedactedPath, mcpServerKeyRE). A key that is not well formed is left off the path.
const MCP_RELAY_DOWN_RULE = "brokered:mcp:relay-down";
const MCP_BROKER_PATH = /^\/wardyn\/mcp\/<redacted(?::[^>]*)?>\/([a-z0-9][a-z0-9-]{0,31})$/;

// Project egress.allow / egress.deny / egress.hold audit events into
// the EgressDecision shape the run-detail screen renders. Exported so callers
// that already hold a run's audit events can derive egress WITHOUT a second
// /audit round-trip.
export function egressFromAudit(events: AuditEvent[]): SpooledEgressDecision[] {
  const map: Record<string, EgressDecision["decision"]> = {
    "egress.allow": "allow",
    "egress.deny": "deny",
    "egress.hold": "pending",
  };
  return events
    // A tool call the run's own tool_rules answered is NOT a connection: its
    // target is the control plane, so it rendered in the Egress tile as
    // "Deny · wardynd" — a host the sandbox never dialled — while the Audit
    // tab described the same event as "Decided by rule". One event, two
    // stories. The tile drops exactly the rows that surface relabels.
    .filter((e) => canonicalAuditAction(e.action) in map && !toolRuleDecision(e))
    .map((e) => {
      const action = canonicalAuditAction(e.action);
      const d = (e.data ?? {}) as Record<string, unknown>;
      // Prefer an explicit domain in data; otherwise strip a :port off target.
      const domain =
        str(d.domain) ?? (e.target ? e.target.replace(/:\d+$/, "") : "—");
      return {
        id: e.id,
        time: e.time,
        domain,
        // A dial-failed / tunnel-failed row is an egress.deny on the wire but a
        // network fault, not a refusal: it reads "failed".
        decision: isNetworkFault(e) ? "failed" : map[action],
        bytes: num(d.bytes),
        // B3: egress.hold stamps one, and so does a deny row whose failed connection
        // gave a once approval back (docs/AUDIT-ACTIONS.md); str() answers undefined
        // otherwise and for an older trail.
        approval_id: str(d.approval_id),
        ...(d.spooled === true && str(d.observed_at) ? { spooled_at: str(d.observed_at) } : {}),
        ...(str(d.rule_source) === SPOOL_FULL_RULE ? { spool_full: true } : {}),
        ...(str(d.mcp_sandbox) ? { mcp_sandbox: str(d.mcp_sandbox) } : {}),
        ...(str(d.rule_source) === MCP_RELAY_DOWN_RULE ? { mcp_relay_down: MCP_BROKER_PATH.exec(str(d.path) ?? "")?.[1] ?? "" } : {}),
      } satisfies SpooledEgressDecision;
    });
}

// The secrets-section demos widen the inline audit panel beyond egress: an
// api_key grant's mint/injection is credentialed via secret.read +
// credential.mint audit rows, which carry an OUTCOME + a secret/grant TARGET
// instead of a domain — they don't fit EgressDecision at all (audit-visibility
// note in the demos plan). DemoAuditRow is the union the secrets demos' panel
// renders; egress-section demos keep the untouched EgressDecision-only look
// (egressFromAudit, unchanged) rather than routing through this union.
export type CredentialAuditRow = {
  kind: "credential";
  id: string;
  time: string;
  action: string; // "secret.read" | "credential.mint"
  target: string;
  outcome: Outcome;
};
export type DemoAuditRow = ({ kind: "egress" } & EgressDecision) | CredentialAuditRow;

const CREDENTIAL_AUDIT_ACTIONS = new Set(["secret.read", "credential.mint"]);

export function demoAuditRows(events: AuditEvent[]): DemoAuditRow[] {
  const egressRows: DemoAuditRow[] = egressFromAudit(events).map((d) => ({ kind: "egress", ...d }));
  const credentialRows: DemoAuditRow[] = events
    .filter((e) => CREDENTIAL_AUDIT_ACTIONS.has(e.action))
    .map((e) => ({
      kind: "credential",
      id: e.id,
      time: e.time,
      action: e.action,
      target: e.target ?? "—",
      outcome: e.outcome,
    }));
  return [...egressRows, ...credentialRows];
}

// The agent's exit code: the run's own exit_code (AgentRun.exit_code) is read
// first by the screen; this is the fallback for a run that record never carried
// it for (one an older writer ended), read off run.complete's data.exit_code on
// the audit trail the run-detail screen already holds. Mirrors the CLI's
// completionOf fold (cmd/wardyn/run_wait_completion.go): keep the LAST row that
// carries the agent's own numeric code, because a later run.complete can be pure
// forensics ({"error":…}/{"panic":…}) with no code, and "the last run.complete"
// would then hide a code that WAS recorded. Not the agent's exit, so skipped: a
// diagnostic row (an error or panic and no state: written without ending the
// run), a row that says the agent never started (exec_started false), a driver's
// negative stand-in, and the code of a lost or unconfirmed kernel policy (reason
// kernel_enforce_lost or kernel_enforce_unknown). A bare numeric code from an older
// writer still counts.
// undefined = never recorded (killed, or finalized by the boot reconciler, which
// emits run.reconcile instead).
export function exitCodeFromAudit(events: AuditEvent[]): number | undefined {
  let code: number | undefined;
  for (const e of events) {
    if (e.action !== "run.complete") continue;
    const d = e.data;
    const neverStarted = d?.exec_started === false;
    const diagnostic = !d?.state && (d?.error != null || d?.panic != null) && !neverStarted;
    if (neverStarted || diagnostic || d?.reason === "kernel_enforce_lost" || d?.reason === "kernel_enforce_unknown") continue;
    const c = num(d?.exit_code);
    if (c !== undefined && c >= 0) code = c;
  }
  return code;
}

// B4b — every REQUEST-SCOPED field of a run, read back off its `run.create`
// audit row.
//
// This REPLACES taskModeFromAudit, which read one field of this row the same
// way (its last caller, run-detail.tsx, reads `.task_mode` off this instead —
// there is no wrapper, because one would be a second name for the same read).
// The reason the shape had to widen is the one that reshaped B4b: "everything
// the run record already holds" is not enough to re-run a run. AgentRun
// (lib/types/runs.ts) carries no task_mode, no
// interactive_start, no seed_auto_tools and no tool_approvals — createRunAuditData
// (internal/api/runs.go) stamps all four onto the run.create event precisely
// BECAUSE none of them is stored on the row, which makes that event their only
// durable record. A clone that read the row alone would silently drop a
// tool-approval posture, and "silently" is the whole problem: the second run
// would be less supervised than the one it copied.
//
// Each field is optional on the wire (the Go side omits a zero value), so each
// is optional here. Absent = the server never stamped it: an older trail, or a
// run that did not ask for it. Never guessed.
export type CreateRequestFromAudit = {
  /** "exec" — the run was a plain shell command, no agent harness. */
  task_mode?: string;
  /** What an interactive run's session opened with: "agent" or "shell". */
  interactive_start?: string;
  /** The boot seed was allowed tools before a human attached. */
  seed_auto_tools?: boolean;
  /** "hold" — an autonomous run's tool calls were routed to approvals. */
  tool_approvals?: string;
  /** The policy was written INLINE, and inline policies are never persisted
   *  (internal/api/inline_policy.go attaches with a nil id) — so this is the
   *  one thing a clone knows it cannot carry, and must say so. */
  inline_policy?: boolean;
  /** Every way launch NARROWED the request (resolveRunPolicy's clamp). Read
   *  back so a clone can say what the original was already held to. */
  clamp_warnings?: string[];
};

export function createRequestFromAudit(events: AuditEvent[]): CreateRequestFromAudit {
  const e = events.find((x) => x.action === "run.create");
  const d = (e?.data ?? {}) as Record<string, unknown>;
  const bool = (v: unknown) => (typeof v === "boolean" ? v : undefined);
  return {
    task_mode: str(d.task_mode),
    interactive_start: str(d.interactive_start),
    seed_auto_tools: bool(d.seed_auto_tools),
    tool_approvals: str(d.tool_approvals),
    inline_policy: bool(d.inline_policy),
    clamp_warnings: Array.isArray(d.clamp_warnings)
      ? d.clamp_warnings.filter((w): w is string => typeof w === "string")
      : undefined,
  };
}

// Which audit action is the ROOT cause of a FAILED run, in the order a run
// hits them. Read as: the sandbox image, then the image's own selftest. Any
// other failing action stays "unknown" on purpose — run.dispatch/failure alone
// covers a concurrent kill, a sandbox-create error and a teardown error, and
// naming one of those as the cause would be a guess dressed as a diagnosis.
const FAILED_CAUSE: Record<string, RunEndingKind> = {
  "run.build": "image",
  "run.selftest": "selftest",
};

// The machine-readable class the dispatch-time model-credential refusal stamps
// on the run.create/failure row it already writes
// (internal/api/runs_dispatch_llm_mechanism.go's llmRefusalAuditReason). It is
// the ONLY thing that distinguishes that refusal from every other run.create
// failure, which is why it is matched exactly and never by sniffing the
// sentence.
const CREDENTIAL_REASON = "model_credential";

// The reasons dispatch stamps on the sandbox-create and agent-start failure
// rows (internal/api/runs_dispatch.go). Matched exactly, never by message text:
// a provider refusal also writes run.create/failure and must stay unclassified.
const SANDBOX_CREATE_REASON = "sandbox_create";
const AGENT_START_REASON = "agent_start";
const RELAY_IP_FENCED_REASON = "relay_ip_fenced";

/** The FIRST event matching `pick` — the root cause, not the last symptom. */
function firstEvent(events: AuditEvent[], pick: (e: AuditEvent) => boolean): AuditEvent | undefined {
  return events.find(pick);
}

/** The newest event matching `pick` by timestamp; a tie goes to the later row. */
function latestEvent(events: AuditEvent[], pick: (e: AuditEvent) => boolean): AuditEvent | undefined {
  let best: AuditEvent | undefined;
  for (const e of events) {
    if (!pick(e)) continue;
    if (!best || Date.parse(e.time) >= Date.parse(best.time) || Number.isNaN(Date.parse(best.time))) best = e;
  }
  return best;
}

// Why a run ended badly, from the trail the run page already holds. The console
// half of the CLI's runFailureReason (cmd/wardyn/commands.go), which scans the
// same events FORWARD for the first failure — the earliest failure is the
// cause; everything after it is fallout.
//
// The run STATE picks the family and the audit picks the specifics, because
// the two answer different questions: KILLED is never a build problem, and a
// STOPPED run is only worth explaining when the reaper stopped it (a run
// someone stopped on purpose is not a failure and gets no block at all).
// Returns undefined for every state that ended fine — the block must not
// appear on a run that completed.
export function runEndingFromAudit(
  state: RunState,
  events: AuditEvent[],
  // The page's kill wait has run out (use-run-detail.ts): a stop still being confirmed with no result is unconfirmed.
  opts: { confirmWaitOver?: boolean } = {},
): RunEndingFacts | undefined {
  const from = (kind: RunEndingKind, e: AuditEvent | undefined, action: string): RunEnding => ({
    kind,
    action: e?.action ?? action,
    outcome: e?.outcome,
    actor: e?.actor,
    time: e?.time,
    detail: str(e?.data?.error) ?? str(e?.data?.reason) ?? str(e?.data?.detail),
  });
  if (state === "KILLED") {
    // The kill event carries WHO and WHEN. The LATEST one by its own timestamp,
    // not the first and not "whichever the fetch happened to list last": the
    // server exempts an already-KILLED run from the terminal guard precisely so
    // a kill whose teardown failed can be retried (runs_lifecycle.go), so the
    // most recent attempt is this run's containment truth. What the trail
    // PROVES is `evidence` (#1487): a success row confirms the teardown (or,
    // when its sandbox stop was still being confirmed, its run.kill.confirm row
    // does), any other outcome says a step failed, and NO row (an older trail, or one
    // truncated by the 1000-row cap) proves nothing — the state alone is the
    // fact, and the block says so rather than inventing who or how.
    const kill = latestEvent(events, (e) => e.action === "run.kill");
    // A runner's revocation kills the runs on it (internal/api/runner_revoke.go) and writes the reason and
    // whether the runner was connected at the time. That is not an operator's kill: there is no killer to name.
    if (kill && str(kill.data?.reason) === "runner_revoked") {
      return {
        kind: "killed",
        action: kill.action,
        outcome: kill.outcome,
        actor: kill.actor,
        time: kill.time,
        evidence: kill.outcome === "success" ? "confirmed" : "partial",
        runnerRevoked: { online: kill.data?.runner_online === true },
        killId: kill.id,
      };
    }
    const base: RunEndingFacts = { ...from("killed", kill, "run.kill"), killId: kill?.id };
    if (!kill) return { ...base, evidence: "unknown" };
    if (kill.outcome !== "success") return { ...base, evidence: "partial" };
    // A success with no sandbox_stop is a stop the kill saw finish.
    if (kill.data?.sandbox_stop === undefined) return { ...base, evidence: "confirmed" };
    const stop = kill.data.sandbox_stop;
    // The credentials are revoked; the offline runner removes the sandbox when it reconnects.
    if (stop === "queued") return { ...base, evidence: "queued" };
    // Any other value claims nothing about the sandbox (a revoked runner's sweep writes "runner_revoked"):
    // fail closed rather than say it stopped.
    if (stop !== "confirming") return { ...base, evidence: "unconfirmed", otherStop: true };
    // The sandbox was still stopping when the kill finished, and Wardyn confirms the stop later on its own
    // run.kill.confirm row (internal/api/run_kill_confirm.go). Only a row at or after this kill answers it: a
    // kill made during a confirm writes no new confirm row, and that confirm's row still lands after it. No
    // row (none yet, or a read that failed) never proves the stop.
    const killAt = Date.parse(kill.time);
    const confirm = latestEvent(events, (e) => e.action === "run.kill.confirm" && Date.parse(e.time) >= killAt);
    if (confirm?.outcome === "success") return { ...base, evidence: "confirmed" };
    if (confirm) return { ...base, evidence: "partial", confirmFailed: true };
    return { ...base, evidence: opts.confirmWaitOver ? "unconfirmed" : "confirming" };
  }
  if (state === "STOPPED") {
    const stop = firstEvent(events, (e) => e.action === "run.autostop");
    return stop ? from("auto_stop", stop, "run.autostop") : undefined;
  }
  if (state !== "FAILED") return undefined;
  // fail_closed:false is a WARN-ONLY selftest — an interactive BYOI run runs it
  // for the warning and carries on (runs_dispatch_byoi.go's byoiSelftest(…, false)).
  // Its run.selftest/failure row is not why a run that later failed for its own
  // reason failed, and "refused before any task ran" would be a false diagnosis
  // of a run that ran. Only an explicit false disqualifies a row: the key is
  // absent on run.build and on older trails.
  const cause = firstEvent(
    events,
    (e) => e.outcome === "failure" && e.action in FAILED_CAUSE && e.data?.fail_closed !== false,
  );
  if (cause) return from(FAILED_CAUSE[cause.action], cause, cause.action);
  // AFTER the image/selftest scan, deliberately: those are earlier causes, and a
  // credential refusal that followed one of them is fallout.
  const credential = firstEvent(
    events,
    (e) => e.action === "run.create" && e.outcome === "failure" && str(e.data?.reason) === CREDENTIAL_REASON,
  );
  if (credential) {
    return {
      kind: "credential",
      action: credential.action,
      outcome: credential.outcome,
      actor: credential.actor,
      time: credential.time,
      // NO detail: this row's `error` is byte-identical to the run's own
      // failure_hint, which the failure block already renders for an ending
      // with no copy of its own — printing it here would say it twice.
      // The provider the refusal names (#532); absent on a row that names none.
      ...(str(credential.data?.provider) ? { provider: str(credential.data?.provider) } : {}),
    };
  }
  const dispatch = firstEvent(
    events,
    (e) =>
      e.outcome === "failure" &&
      ((e.action === "run.create" && (str(e.data?.reason) === SANDBOX_CREATE_REASON || str(e.data?.reason) === RELAY_IP_FENCED_REASON)) ||
        (e.action === "run.exec" && str(e.data?.reason) === AGENT_START_REASON)),
  );
  if (dispatch) {
    const kind =
      dispatch.action === "run.exec" ? "agent_start" : str(dispatch.data?.reason) === RELAY_IP_FENCED_REASON ? "relay_ip_fenced" : "sandbox_create";
    return from(kind, dispatch, dispatch.action);
  }
  return { kind: "unknown", action: "" };
}

// A partition export streams every row of it: far past the default 60s bound
// for the legacy partition of a long-lived install.
const EXPORT_DEADLINE_MS = 600_000;

export type PartitionExportForm = "readable" | "raw";

export type AuditListFilter = {
  action?: string;
  actionPrefix?: string;
  /** A run's newest page instead of its oldest (`order=desc`), handed back oldest-first like any other read. */
  newest?: boolean;
  /** The page size (`limit`); the default is LIST_LIMIT. The run page's poll reads a small newest window with it. */
  limit?: number;
};

// The call id a row was sent to the gateway under (data.gateway_call_id), on an egress.allow or egress.deny row only.
// It is text the proxy wrote, so a value that is not a UUID is not returned, and callers render it only as text.
const CALL_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
export function gatewayCallId(e: AuditEvent): string | null {
  if (e.action !== "egress.allow" && e.action !== "egress.deny") return null;
  const id = e.data?.gateway_call_id;
  return typeof id === "string" && CALL_ID.test(id) ? id : null;
}

// A whole partition export starts with its manifest line and ends with its footer line, as the CLI checks
// (cmd/wardyn/audit_cmd.go partitionExportCheck). An empty 200 (a caller below the security tier) or a cut body is
// not an archive, so nothing is handed to the browser. Only the two ends are read.
export const EXPORT_NONE = "The server sent no archive: only a security operator is sent one.";
export const EXPORT_INCOMPLETE =
  "The archive does not start with its manifest line and end with its footer line, so it is incomplete. Nothing was saved.";
const EXPORT_CHECK_BYTES = 64 << 10;
const lineType = (line: string | undefined): string => {
  try {
    const t = (JSON.parse(line ?? "") as { type?: unknown }).type;
    return typeof t === "string" ? t : "";
  } catch {
    return "";
  }
};
async function exportIncomplete(blob: Blob): Promise<string | undefined> {
  if (blob.size === 0) return EXPORT_NONE;
  const head = await blob.slice(0, EXPORT_CHECK_BYTES).text();
  const tail = await blob.slice(Math.max(0, blob.size - EXPORT_CHECK_BYTES)).text();
  if (!tail.endsWith("\n")) return EXPORT_INCOMPLETE;
  const first = head.split("\n", 1)[0];
  const last = tail.slice(0, -1).split("\n").at(-1);
  return lineType(first) === "manifest" && lineType(last) === "footer" ? undefined : EXPORT_INCOMPLETE;
}

export const audit = {
  // GET /api/v1/audit?run_id=&action=|action_prefix=   (all optional;
  // server-side filter — see parseAuditFilter, internal/api/audit.go). Either
  // narrows the 1000-row cap to just the matching rows instead of spending
  // the whole budget on every action a chatty run logged: a run-scoped list
  // is returned OLDEST-first, so a single wide fetch can cap out before it
  // ever reaches a later action's events. `actionPrefix` is a plain STRING
  // prefix match (strings.HasPrefix / starts_with, internal/store/auditfilter.go)
  // — not "any dotted child" — so "session.recording" also matches
  // "session.recording.write" only because that string literally starts with
  // it, the same coincidence that makes it match "session.recording.other" too.
  async listAudit(runId?: string, filter?: AuditListFilter): Promise<AuditEvent[] & { truncated?: boolean }> {
    const params = new URLSearchParams();
    if (runId) params.set("run_id", runId);
    if (filter?.action) params.set("action", filter.action);
    if (filter?.actionPrefix) params.set("action_prefix", filter.actionPrefix);
    if (filter?.newest && runId) params.set("order", "desc");
    const qs = params.toString() ? `?${params.toString()}` : "";
    const res = await wfetch(withLimit(`/audit${qs}`, filter?.limit), { method: "GET" });
    const rows = unwrapList<AuditEvent>(await asJson<unknown>(res));
    const out = filter?.newest && runId ? rows.reverse() : rows;
    return res.headers?.get("X-Wardyn-Truncated") === "true" ? Object.assign(out, { truncated: true }) : out;
  },
  // GET /api/v1/audit/retention (security tier): the policy, the cutover, the
  // partitions with the server's own eligibility, and the months ahead.
  async getRetention(): Promise<AuditRetentionStatus> {
    return asJson<AuditRetentionStatus>(await wfetch("/audit/retention", { method: "GET" }));
  },

  // POST /api/v1/audit/retention/drop. A refusal is a 409 whose `reason` is
  // the rule that refused (audit_retention_*); the HttpError carries it.
  async dropPartition(partition: string, digest: string): Promise<AuditRetentionDrop> {
    const res = await wfetch("/audit/retention/drop", {
      method: "POST",
      asPerson: true,
      body: JSON.stringify({ partition, digest }),
    });
    return asJson<AuditRetentionDrop>(res);
  },

  // GET /api/v1/audit/export?partition=&form=: one closed partition as NDJSON,
  // manifest first and the digest fold in the footer.
  async exportPartition(partition: string, form: PartitionExportForm): Promise<Blob> {
    const res = await wfetch(
      `/audit/export?partition=${encodeURIComponent(partition)}&form=${form}`,
      { method: "GET", headers: { Accept: "application/x-ndjson" } },
      EXPORT_DEADLINE_MS,
    );
    if (!res.ok) {
      const { message, reason } = await errEnvelope(res);
      throw new HttpError(res.status, message, reason);
    }
    const blob = await res.blob();
    const missing = await exportIncomplete(blob);
    if (missing) throw new Error(missing);
    return blob;
  },
};
