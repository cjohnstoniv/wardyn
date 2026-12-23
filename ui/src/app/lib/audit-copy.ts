/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The plain-English wording of an audit event, shared by the Audit screen and the run page's Audit tab.
import type { AuditEvent } from "./types";
import { ERASED_VALUE, isNetworkFault } from "./types";
import { AUDIT } from "../components/screens/audit-copy";

// Short, human verbs for the actions we know about. Anything not in this table
// falls back to the raw dotted action — a guess at prose for a backend action we
// don't recognize would be dishonest; the raw verb is always true.
const ACTION_VERB: Record<string, string> = {
  "run.create": "created the run",
  "run.build": "built the sandbox image",
  "run.dispatch": "dispatched the run",
  "run.interactive.start": "started the run idle for attach",
  "run.exec": "executed the agent task",
  // Not "completed": the same action records a run that ended in failure, whose row
  // carries a red failure badge.
  "run.complete": "the run ended",
  "run.revoke": "revoked the run's identity",
  "run.autostop": "auto-stopped the idle run",
  "run.reconcile": "reconciled run state",
  // A service's health read from inside the sandbox, and a restart of its command (rows written by wardynd).
  "run.service.health": "service health changed",
  "run.service.restart": "restarted the service",
  // The EFFECTIVE policy the sandbox was actually given, recorded after every
  // widening phase, so this is what the proxy enforces, not what was asked for.
  "run.policy.resolve": "resolved the policy this run was given",
  // The operator's corporate upstream proxy, resolved per dispatch. A failure
  // row means the run went out with direct egress, not that the run was refused.
  "run.upstream_proxy.resolve": "checked the corporate proxy setting for the run's egress",
  "run.workspace.collide": "detected a workspace directory collision",
  "run.requirement.allow": "applied a workspace's required egress to the run",
  "run.requirement.grant": "granted a workspace's required secret to the run",
  "run.requirement.inject": "applied a workspace's required integration to the run",
  "run.record.synthesize": "synthesized a least-privilege profile from the recording",
  "credential.mint": "minted a credential",
  // What an admin does to people, tokens, templates and the audit log. The raw key stays in the row's title.
  "person.create": "added a person",
  "person.erasure": "erased a person's data",
  "credential.erase": "erased a person's stored credentials",
  "session.revoke": "signed a person out everywhere",
  "token.create": "created an API token",
  "token.revoke": "revoked an API token",
  "invitation.create": "invited a person to create an API token",
  "invitation.claim": "claimed an invitation",
  "service_identity.create": "created a service identity",
  "service_identity.retire": "retired a service identity",
  "service_identity.token.create": "created a service identity token",
  // Inbound federation: the switch and the trusts that let an outside provider sign in as a service identity.
  "inbound_federation.update": "turned inbound federation on or off",
  "inbound_trust.create": "added an inbound trust",
  "inbound_trust.confirm": "confirmed an inbound trust again",
  "inbound_trust.delete": "removed an inbound trust",
  "access.role_mapping.write": "mapped a role",
  "access.role_mapping.delete": "removed a role mapping",
  "scim.user.deactivate": "deactivated by your identity provider",
  "person.deprovision": "deprovisioned a person",
  "template.create": "created a template",
  "template.update": "changed a template",
  "template.delete": "deleted a template",
  "audit.retention.partition_dropped": "dropped an audit partition",
  "identity.mint": "minted a workload identity",
  "identity.revoke": "revoked a workload identity",
  "run.bedrock.configure": "configured Bedrock model access for the run",
  "run.aws_cli.configure": "configured the AWS CLI for the run",
  // Deliberately NOT "the managed subscription credential": the same action
  // fires for source="subscription" (the operator's own resident Anthropic
  // OAuth token) as for source="managed" (the Wardyn-captured one), and only
  // the event's data carries which — naming one mode would be false on half
  // the rows.
  "run.subscription.inject": "injected the subscription credential at the proxy",
  "secret.read": "read a secret into the run",
  "secret.write": "stored a secret",
  "secret.delete": "deleted a secret",
  "approval.decide": "decided an approval request",
  "approval.expire": "an approval request expired",
  "policy.create": "created a policy",
  "policy.update": "updated a policy",
  "policy.delete": "deleted a policy",
  "policy.inline.apply": "applied an inline policy",
  "session.attach": "attached to the run's terminal",
  // One row per Pause-to-Resume session in a VM's desktop (#2972, board R11-2972-DesktopSignIns).
  "desktop.sign_in.pause": "paused the agent to sign in inside the desktop",
  "session.detach": "detached from the run's terminal",
  "session.recording.write": "recorded the terminal session",
  "recording.upload": "uploaded the run recording",
  "ssh.authenticate": "an ssh authentication attempt against a run's terminal",
  "ssh.exec": "ran a command over the run's ssh channel",
  "ssh.sftp.transfer": "an sftp session against the run's sandbox",
  // pending H11-P2: recommended text until the owner answers; the packet names no label for wardyn sync's own row.
  "ssh.sync.transfer": "a wardyn sync session against the run's sandbox",
  "ssh.forward": "an ssh port forward into the run's sandbox",
  "run.port.forward": "a port forward into the run's sandbox through the organisation",
  "kernel.process.exec": "observed a process exec",
  "kernel.network.connect": "observed a network connect",
  "kernel.file.write": "observed a write to a sensitive path",
  "kernel.sensor.ping": "sensor heartbeat",
  "kernel.sensor.bypass": "kernel sensor blind — no ground truth for this run",
  "kernel.enforce.blocked": "kernel enforcement refused a call",
  "kernel.enforce.killed_after": "kernel enforcement killed a process after its call",
  // DEADCODE-4: the tier-1/tier-2/integration surfaces' own actions — shipped
  // with zero rows here, so they rendered as raw dotted strings.
  "source.write": "added a source",
  "source.delete": "removed a source",
  "source.scan": "scanned a source",
  "base_image.write": "added a base image",
  "base_image.admit": "checked a prewrapped image",
  "base_image.delete": "removed a base image",
  "integration.write": "stored an integration",
  "integration.delete": "deleted an integration",
  "workspace.requirement.write": "added a workspace requirement",
  "workspace.create": "created a workspace",
  "setup.onboarding.complete": "finished setup",
  "authz.denied": "was refused access to",
  "auth.fail": "failed to sign in to",
};

// An admin verb that destroys something is worded by its outcome, so a failed or refused row never reads as done
// above its own badge. `partial` is for a success row that carries data.not_erased (some of it was kept).
interface OutcomeWords {
  done: string;
  failed: string;
  refused: string;
  partial?: string;
}
const DESTRUCTIVE: Record<string, OutcomeWords> = {
  "person.erasure": {
    done: "Erased a person's data",
    failed: "Person data erasure failed",
    refused: "Person data erasure refused",
    partial: "Erased part of a person's data",
  },
  "credential.erase": {
    done: "Erased a person's stored credentials",
    failed: "Credential erasure failed",
    refused: "Credential erasure refused",
  },
  "session.revoke": {
    done: "Signed a person out everywhere",
    failed: "Signing a person out failed",
    refused: "Signing a person out refused",
  },
  "token.revoke": { done: "Revoked an API token", failed: "Revoking an API token failed", refused: "Revoking an API token refused" },
  "person.deprovision": {
    done: "Deprovisioned a person",
    failed: "Person deprovisioning failed",
    refused: "Person deprovisioning refused",
    partial: "Deprovisioned a person; some data was kept",
  },
  "service_identity.retire": {
    done: "Retired a service identity",
    failed: "Retiring a service identity failed",
    refused: "Retiring a service identity refused",
  },
  "inbound_trust.delete": {
    done: "Removed an inbound trust",
    failed: "Removing an inbound trust failed",
    refused: "Removing an inbound trust refused",
  },
  "access.role_mapping.delete": {
    done: "Removed a role mapping",
    failed: "Removing a role mapping failed",
    refused: "Removing a role mapping refused",
  },
  "template.delete": { done: "Deleted a template", failed: "Deleting a template failed", refused: "Deleting a template refused" },
  "audit.retention.partition_dropped": {
    done: "Dropped an audit partition",
    failed: "Dropping an audit partition failed",
    refused: "Dropping an audit partition refused",
  },
  "scim.user.deactivate": {
    done: "Deactivated by your identity provider",
    failed: "Deactivation by your identity provider failed",
    refused: "Deactivation by your identity provider refused",
  },
};

// The egress.* actions that record a decision. The others under that prefix record how a request went.
const EGRESS_DECISION: Record<string, string> = {
  "egress.allow": "Allowed egress to",
  "egress.deny": "Denied egress to",
  "egress.hold": "Deferred egress to",
  "egress.pending": "Deferred egress to",
};
export const isEgressDecision = (e: AuditEvent): boolean => e.action in EGRESS_DECISION;

// Worded by the recorded outcome; an outcome with no words here reads as the raw action.
const EGRESS_RECORD: Record<string, Partial<Record<string, string>>> = {
  "egress.git.transfer": { success: "Completed git transfer with", failure: "Interrupted git transfer with" },
  "egress.call.end": { success: "Completed call to", failure: "Failed call to" },
  "egress.reserve": { success: "Kept a record ahead of a request to" },
};

// run.exec and run.build record a failed step under the same action as a done one. run.exec's data.reason names
// the step; a row with no reason keeps ACTION_VERB when it succeeded.
const EXEC_STEP: Record<string, { done?: string; failed: string }> = {
  // A lost reply to the start call records this too, so the row cannot say the agent did not begin.
  agent_start: { failed: "Could not confirm the agent task started" },
  agent_track: { failed: "Started the agent task but could not track it" },
  seed_release: { done: "Released the held agent task", failed: "Could not release the held agent task" },
  interactive_prepare: { done: "Prepared the sandbox", failed: "Could not prepare the sandbox" },
};
const isFailedRunStep = (e: AuditEvent): boolean => (e.action === "run.exec" || e.action === "run.build") && e.outcome !== "success";

function runStepWords(e: AuditEvent): string | undefined {
  if (e.action === "run.build") return isFailedRunStep(e) ? "Sandbox image build failed" : undefined;
  if (e.action !== "run.exec") return undefined;
  const step = EXEC_STEP[String(e.data?.reason)];
  if (!isFailedRunStep(e)) return step?.done;
  // The stop that follows a failed step writes a row of its own when it fails too (teardownOrAudit).
  if (e.data?.teardown_error) return "Could not confirm the sandbox stopped";
  return step?.failed ?? "Could not start or track the agent task";
}

// A run.build failure row the run carried on past (a dropped base image, an unbuilt SSH devcontainer): its reason is
// the row's detail line (inboundDetail), and the failure badge stays.
const SKIPPED_BUILD = "Skipped part of the sandbox image build";
const isSkippedBuild = (e: AuditEvent): boolean => e.action === "run.build" && e.data?.skipped === true;

// A session.recording.write failure row: a recording that was owed and not stored (an agent output cast that was
// declined or could not be saved). Its reason is the row's detail line (inboundDetail), and the failure badge shows.
const AUDIT_RECORDING_NOT_SAVED = "could not save the terminal recording";
const isFailedRecordingWrite = (e: AuditEvent): boolean => e.action === "session.recording.write" && e.outcome === "failure";

/** A row of a run's Audit tab that shows its recorded outcome as a badge. */
export const showsOutcome = (e: AuditEvent): boolean => isFailedRecordingWrite(e) || isFailedRunStep(e) || e.action in EGRESS_RECORD;

// What a run.kill row recorded, by the fields the server writes on it: `outcome` ("failure" when any teardown or
// revocation step failed, internal/api/runs_lifecycle.go), `data.sandbox_stop` ("queued" or "confirming", same
// function) and `data.queued` (a run that never started, killQueuedTail in internal/api/run_queue.go). A row that
// carries none of them is the completed kill; a row with no recognised outcome is an older row, which says only that
// a kill was asked for.
interface KillWords {
  chip: string;
  sentence: string;
}
export function killWords(e: AuditEvent): KillWords {
  const asked = { chip: "Kill requested", sentence: "asked to kill the run" };
  if (e.outcome === "failure") return { chip: "Kill failed", sentence: "tried to kill the run, but part of the operation failed" };
  if (e.outcome !== "success") return asked;
  if (e.data?.queued === true) return { chip: "Cancelled", sentence: "cancelled the run before it started" };
  const stop = e.data?.sandbox_stop;
  if (stop === undefined) return { chip: "Killed", sentence: "killed the run" };
  if (stop === "queued" || stop === "confirming") return { chip: "Stop pending", sentence: "requested a stop and is waiting for confirmation" };
  // Any other value (the sweep's "runner_revoked") is not a confirmed stop.
  return asked;
}

function capitalize(s: string): string {
  return s.length ? s[0].toUpperCase() + s.slice(1) : s;
}

/** A sentence in two parts: `lead` reads alone, `object` is the target it is about (empty when none). */
interface AuditParts {
  lead: string;
  sep: string;
  object: string;
}

const whole = (lead: string): AuditParts => ({ lead, sep: "", object: "" });

// Human description built ONLY from real fields (action + target, and the outcome or reason where one action
// covers more than one result). llm.scan.* is a dynamic family (the suffix is the scan outcome), so it is
// handled directly rather than enumerated in ACTION_VERB.
function describeParts(e: AuditEvent): AuditParts {
  // An erased target reads as erased, never as the sentinel (surface D).
  if (e.target === ERASED_VALUE) e = { ...e, target: AUDIT.ERASED };
  // #3036: a target that is the row's own run id says nothing the run reference beside it doesn't.
  if (e.target && e.target === e.run_id) e = { ...e, target: "" };
  const egress = isEgressDecision(e) ? (isNetworkFault(e) ? "Failed egress to" : EGRESS_DECISION[e.action]) : EGRESS_RECORD[e.action]?.[e.outcome];
  if (egress) return { lead: egress, sep: " ", object: e.target || "an unknown host" };
  if (e.action === "llm.scan.skip" && typeof e.data?.deferred_to === "string" && e.data.deferred_to) {
    return { lead: AUDIT.SCAN_LEFT_TO, sep: " ", object: e.data.deferred_to };
  }
  if (e.action.startsWith("llm.scan.")) {
    return { lead: `LLM content scan (${e.action.slice("llm.scan.".length)}) for`, sep: " ", object: e.target || "an unknown host" };
  }
  if (e.action === "inbound.allow" || e.action === "inbound.deny") {
    const verb = e.action === "inbound.allow" ? AUDIT.INBOUND_ALLOW : AUDIT.INBOUND_DENY;
    return { lead: `${verb} to`, sep: " ", object: e.target || AUDIT.INBOUND_NO_APP };
  }
  if (e.action === "gateway_identity.mint" && (e.outcome === "success" || e.outcome === "denied")) {
    return { lead: `${e.outcome === "success" ? AUDIT.MINT_SIGNED : AUDIT.MINT_REFUSED} for`, sep: " ", object: e.target || AUDIT.MINT_NO_PROVIDER };
  }
  if (e.action === "credential.revoke") return whole(AUDIT.REVOKE_RUN_CREDENTIALS);
  if (e.action === "run.end.set" && e.data?.reason === "service_renewed") {
    return { lead: capitalize(AUDIT.SERVICE_RENEWED), sep: " — ", object: e.target ?? "" };
  }
  // "Removed" only on a row whose deletion happened; a failure row says what
  // was not removed. Any other outcome reads as the raw line.
  if (e.action === "credential.expired.delete" && (e.outcome === "success" || e.outcome === "failure")) {
    const ok = e.outcome === "success";
    const reason = e.data?.reason;
    if (reason === "invalid_grant") {
      if (e.data?.after_lost_reply === true) {
        return whole(ok ? AUDIT.EXPIRED_DELETE_LOST_REPLY : AUDIT.EXPIRED_DELETE_LOST_REPLY_FAILED);
      }
      return whole(ok ? AUDIT.EXPIRED_DELETE_REFUSED : AUDIT.EXPIRED_DELETE_REFUSED_FAILED);
    }
    if (reason === "expired") return whole(ok ? AUDIT.EXPIRED_DELETE_EXPIRED : AUDIT.EXPIRED_DELETE_EXPIRED_FAILED);
  }
  const destructive = DESTRUCTIVE[e.action];
  if (destructive) {
    const kept = e.outcome === "success" && !!e.data?.not_erased;
    const lead = e.outcome === "success" ? (kept && destructive.partial ? destructive.partial : destructive.done) : e.outcome === "denied" ? destructive.refused : destructive.failed;
    return { lead, sep: " — ", object: e.target ?? "" };
  }
  if (isSkippedBuild(e)) return { lead: SKIPPED_BUILD, sep: " — ", object: e.target ?? "" };
  const step = runStepWords(e);
  if (step) return { lead: step, sep: " — ", object: e.target ?? "" };
  if (e.action === "run.build" && e.data?.cache_hit === true) {
    return { lead: AUDIT.REUSED_IMAGE, sep: " — ", object: e.target ?? "" };
  }
  if (isFailedRecordingWrite(e)) return { lead: capitalize(AUDIT_RECORDING_NOT_SAVED), sep: " — ", object: e.target ?? "" };
  const verb = e.action === "run.kill" ? killWords(e).sentence : ACTION_VERB[e.action];
  return { lead: verb ? capitalize(verb) : e.action, sep: " — ", object: e.target ?? "" };
}

export function describeEvent(e: AuditEvent): string {
  const { lead, sep, object } = describeParts(e);
  return object ? `${lead}${sep}${object}` : lead;
}

/** The sentence without its target, for a row that shows the target in a column of its own. */
export function describeAction(e: AuditEvent): string {
  return describeParts(e).lead;
}

/** The target for its own column: the row's target as it is, or the sentence's stand-in ("an unknown host"). */
export function describeObject(e: AuditEvent): string {
  return e.target || describeParts(e).object;
}

export const isInbound = (e: AuditEvent): boolean => e.action === "inbound.allow" || e.action === "inbound.deny";

/** An inbound.deny that carries no actor: the request showed no valid credential, so there is no caller to name. */
export const hasNoCaller = (e: AuditEvent): boolean => e.action === "inbound.deny" && !e.actor;

/** Where a service row's fact came from: "sandbox" for what wardynd read inside the run, "server" for a lease it renewed itself. Null for any other row. */
export function serviceSource(e: AuditEvent): string | null {
  if (e.action === "run.service.health" || e.action === "run.service.restart") return AUDIT.SOURCE_SANDBOX;
  return e.action === "run.end.set" && e.data?.reason === "service_renewed" ? AUDIT.SOURCE_SERVER : null;
}

// inboundDetail is the second line of an inbound.allow / inbound.deny row, from what the row recorded: the request
// (method and path, never the query), how the caller came (a token or a session) and who they matched, or why they
// were refused. `withRun` ends the line with the run's short id, for the Audit page, which lists several runs; a run's
// own Audit tab leaves it off. A skipped run.build row's line is its recorded reason, and so is a failed
// session.recording.write row's ("reason: mask_gap"), and a failed run.exec or run.build row's is its recorded
// error or exit code. Null for any other row; a field
// the row lacks is left out, never guessed.
export function inboundDetail(e: AuditEvent, withRun = false): string | null {
  if (isSkippedBuild(e)) return typeof e.data?.reason === "string" && e.data.reason ? e.data.reason : null;
  if (isFailedRecordingWrite(e)) return typeof e.data?.reason === "string" && e.data.reason ? `reason: ${e.data.reason}` : null;
  if (isFailedRunStep(e)) {
    const code = typeof e.data?.exit_code === "number" ? `exit code ${e.data.exit_code}` : "";
    const stop = typeof e.data?.teardown_error === "string" ? e.data.teardown_error : "";
    const recorded = typeof e.data?.error === "string" && e.data.error ? e.data.error : stop || code;
    const advice = e.action === "run.exec" && e.data?.reason === "agent_start" ? "Check what the run did before starting it again." : stop ? "The sandbox may still be running." : "";
    return [recorded, advice].filter(Boolean).join(" · ") || null;
  }
  if (!isInbound(e)) return null;
  const d = e.data ?? {};
  const text = (k: string) => (typeof d[k] === "string" && d[k] ? (d[k] as string) : "");
  const request = [text("method"), text("path")].filter(Boolean).join(" ");
  const via = text("via") && `via ${text("via")}`;
  const parts =
    e.action === "inbound.allow"
      ? [request, via, text("caller") && `caller ${text("caller")}`]
      : [text("reason") && `reason ${text("reason")}`, via, request];
  const line = parts.filter(Boolean);
  if (line.length && withRun && e.run_id) line.push(e.run_id.replace(/^run_/, "").slice(0, 8));
  return line.join(" · ") || null;
}

const BEDROCK_SIGNING: Record<string, "proxy" | "role" | "session"> = {
  "sso-sigv4-proxy": "proxy",
  "sso-inject-proxy": "role",
  "sso-inject": "session",
};

// awsSigningLine is how dispatch set a run's AWS sign-in lane up, from its run.bedrock.configure or
// run.aws_cli.configure row, or null for any other row. A Bedrock row is read by its recorded mode (an
// older row carries no aws_signing), so only the three sign-in modes get a line; bearer and an unknown
// mode get none. Where the sign-in session sits comes from the mode, never from the reason.
export function awsSigningLine(e: AuditEvent): { text: string; sandbox: boolean } | null {
  const d = e.data ?? {};
  let where: "proxy" | "role" | "session" | null = null;
  if (e.action === "run.bedrock.configure") {
    where = Object.prototype.hasOwnProperty.call(BEDROCK_SIGNING, String(d.mode)) ? BEDROCK_SIGNING[String(d.mode)] : null;
  } else if (e.action === "run.aws_cli.configure") {
    where = d.aws_signing === "proxy" ? "proxy" : d.aws_signing === "sandbox" ? "role" : null;
  }
  if (where === null) return null;
  if (where === "proxy") return { text: AUDIT.AWS_SIGNING_PROXY, sandbox: false };
  const code = typeof d.aws_signing_reason === "string" ? d.aws_signing_reason : "";
  const host = typeof d.aws_signing_host === "string" ? d.aws_signing_host : "";
  const reason =
    code === ""
      ? AUDIT.AWS_SIGNING_NOT_RECORDED
      : code === "port"
        ? AUDIT.AWS_SIGNING_PORT(host)
        : code === "unsigned_host"
          ? AUDIT.AWS_SIGNING_UNSIGNED_HOST(host)
          : Object.prototype.hasOwnProperty.call(AUDIT.AWS_SIGNING_REASON, code)
            ? AUDIT.AWS_SIGNING_REASON[code]
            : code;
  return { text: where === "session" ? AUDIT.AWS_SIGNING_SANDBOX_SESSION(reason) : AUDIT.AWS_SIGNING_SANDBOX(reason), sandbox: true };
}
