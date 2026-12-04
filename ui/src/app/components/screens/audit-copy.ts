/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { AuditEvent } from "../../lib/types";
import { ERASED_VALUE, isNetworkFault } from "../../lib/types";

// #459 — docs/design/announced-failures-canon.md's AUDIT.MEMBER_FEED_TITLE.
// Pulled out of audit.tsx's inline JSX literal (W25-W25.2-3's member-feed
// EmptyState title) into its own constant, byte-identical, so it can be
// pinned against the canon doc (owner ruling 2026-09-25, #726).
export const AUDIT = {
  MEMBER_FEED_TITLE: "The full audit feed is admin-only.",
  // Mock packet M4 (approved 2026-10-03), surface D: a sealed field whose key
  // was destroyed.
  ERASED: "Erased",
  ERASED_HINT: "Erased on request. The event and its place in the log remain.",
  // What a credential.* row says about a person's stored sign-in. A
  // credential.revoke row records the end of a run's OWN credentials and
  // touches no stored sign-in, with or without its `scope` field (rows written
  // before it existed are the ones that misled).
  REVOKE_RUN_CREDENTIALS: "Recorded the end of this run's own credentials. The person's sign-in is not affected.",
  EXPIRED_DELETE_REFUSED: "Removed a stored sign-in the provider refused",
  EXPIRED_DELETE_LOST_REPLY:
    "Removed a stored sign-in: the provider may have accepted a renewal whose reply was lost",
  EXPIRED_DELETE_EXPIRED: "Removed a stored sign-in that had expired",
  // The same three rows with a failure outcome: the deletion did not happen
  // and the sign-in is still stored.
  EXPIRED_DELETE_REFUSED_FAILED: "Could not remove a stored sign-in the provider refused",
  EXPIRED_DELETE_LOST_REPLY_FAILED:
    "Could not remove a stored sign-in after a renewal whose reply may have been lost",
  EXPIRED_DELETE_EXPIRED_FAILED: "Could not remove a stored sign-in that had expired",
  // A run.build row the image cache answered (data.cache_hit): nothing was built.
  REUSED_IMAGE: "Reused the cached sandbox image",
  // Mock packet rc.6 §2b (approved 2026-10-28): how dispatch set an AWS sign-in lane up, from the
  // run.bedrock.configure / run.aws_cli.configure row (aws_signing, and the recorded mode).
  AWS_SIGNING_PROXY: "AWS signing set up at the proxy: the sandbox gets no role credentials",
  AWS_SIGNING_SANDBOX: (reason: string) => `AWS signing set up in the sandbox, which gets role credentials: ${reason}`,
  AWS_SIGNING_SANDBOX_SESSION: (reason: string) =>
    `AWS signing set up in the sandbox, which gets the sign-in session and role credentials: ${reason}`,
  AWS_SIGNING_REASON: {
    off: "signing at the proxy is off on this deployment",
    sso_proxy_inject_off: "proxy-side AWS sign-in is off on this deployment",
    endpoint_override: "this deployment uses its own AWS sign-in endpoint",
    no_aws_host: "the run names no AWS host",
  } as Record<string, string>,
  AWS_SIGNING_PORT: (host: string) => `${host} is not on port 443`,
  AWS_SIGNING_UNSIGNED_HOST: (host: string) => `the proxy can't sign for ${host}`,
  AWS_SIGNING_NOT_RECORDED: "fallback reason not recorded",
  // A run.end.set row with reason service_renewed: wardynd moved a healthy service's end forward by its lease.
  SERVICE_RENEWED: "renewed the service's lease",
  // inbound.allow / inbound.deny (r15 T2-f): a call to an app the run declares inbound, one row per request; the
  // object is the app. The unnamed app is for a row whose target was lost.
  INBOUND_ALLOW: "Allowed inbound",
  INBOUND_DENY: "Denied inbound",
  INBOUND_NO_APP: "an unknown app",
  // An inbound.deny of a request that showed no valid credential has no actor to name (r15 T2-f).
  NO_CALLER: "no caller",
  // Where a service row's fact came from (r15 T2-f): read inside the sandbox, or decided by the server.
  SOURCE_SANDBOX: "sandbox",
  SOURCE_SERVER: "server",
  // The call id on an egress.allow / egress.deny row that went to a gateway with identity on (data.gateway_call_id),
  // the value a line in the gateway's log carries. "Call id", not "Gateway call id": a row to an MCP server has one too.
  CALL_ID_LINE: (id: string) => `Call id ${id}`,
  COPY_CALL_ID: "Copy call id",
  // gateway_identity.mint: a run's proxy asked for a gateway token. A mint row carries no call id.
  MINT_SIGNED: "Signed a gateway token",
  MINT_REFUSED: "Refused a gateway token",
  MINT_NO_PROVIDER: "an unknown provider",
  // llm.scan.skip with data.deferred_to: a prompt left to the provider's gateway, which checks prompts itself.
  SCAN_LEFT_TO: "Left prompt checks to",
  OUTCOME_ALLOW: "allow",
  OUTCOME_DENY: "deny",
  // A unit admin (not a security admin): the Audit page lists the rows of the runs in their units, and the
  // changes made to those units. The note names the units `/me` serves, as served.
  UNIT_DESCRIPTION:
    "Append-only. Recorded egress decisions, brokered credentials, approvals and enforcement actions, across the runs in your units.",
  UNIT_NOTE_TITLE: "Runs in your units",
  unitNoteBody: (names: string[]): string => piecesText(unitNotePieces(names)),
  UNIT_EMPTY_TITLE: "No runs in your units yet.",
  unitEmptyBody: (unit: string): string => piecesText(unitEmptyPieces(unit)),
  UNIT_DRILL_TITLE: "This run is in your unit",
  UNIT_DRILL_BODY: "Its page isn't open to you. The trail below is what the audit view can show.",
  UNIT_DRILL_BACK: "Back to all runs in your units",
} as const;

// A sentence as the pieces it is rendered from: a plain string, or a name (a unit) that renders mono. The
// copy functions above return the same sentence as text, with each name in backticks.
export type CopyPiece = string | { mono: string };

function piecesText(pieces: CopyPiece[]): string {
  return pieces.map((p) => (typeof p === "string" ? p : `\`${p.mono}\``)).join("");
}

/** Up to three unit names, comma separated, then " and N more" (the sentence goes on after a comma then). */
function unitNamePieces(names: string[]): CopyPiece[] {
  const shown = names.slice(0, 3);
  const out: CopyPiece[] = [];
  shown.forEach((n, i) => {
    if (i > 0) out.push(", ");
    out.push({ mono: n });
  });
  if (names.length > shown.length) out.push(` and ${names.length - shown.length} more`);
  return out;
}

export function unitNotePieces(names: string[]): CopyPiece[] {
  return [
    "Showing runs in ",
    ...unitNamePieces(names),
    names.length === 1 ? " and the units below it" : names.length > 3 ? ", and the units below them" : " and the units below them",
    ", and the changes made to those units. Sign-ins aren't listed here, and a run's row leaves out names, paths and error text.",
  ];
}

export function unitEmptyPieces(unit: string): CopyPiece[] {
  return [
    "Recorded egress decisions, brokered credentials, approvals and enforcement actions of a run in ",
    { mono: unit },
    " or below it appears here once that run starts.",
  ];
}

// Short, human verbs for the actions we know about, shared by the Audit screen
// and a run's own Audit tab. Anything not in this table falls back to the raw
// dotted action — a guess at prose for a backend action we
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
  "run.kill": "killed the run",
  // Not "confirmed": the same action records a stop that could not be confirmed, with a red failure badge.
  "run.kill.confirm": "checked that the killed run's sandbox stopped",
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
  "session.detach": "detached from the run's terminal",
  "session.recording.write": "recorded the terminal session",
  "recording.upload": "uploaded the run recording",
  "ssh.authenticate": "an ssh authentication attempt against a run's terminal",
  "ssh.exec": "ran a command over the run's ssh channel",
  "ssh.sftp.transfer": "an sftp session against the run's sandbox",
  // pending H11-P2: recommended text until the owner answers; the packet names no label for wardyn sync's own row.
  "ssh.sync.transfer": "a wardyn sync session against the run's sandbox",
  "ssh.forward": "an ssh port forward into the run's sandbox",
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

function capitalize(s: string): string {
  return s.length ? s[0].toUpperCase() + s.slice(1) : s;
}

function egressVerb(e: AuditEvent): string {
  const decision = e.action.slice("egress.".length);
  if (isNetworkFault(e)) return "Failed egress";
  if (decision === "allow") return "Allowed egress";
  if (decision === "deny") return "Denied egress";
  return "Deferred egress";
}

// The sentence for a row, plus how the row's target joins it. egress.* and
// llm.scan.* are dynamic families (the suffix is the decision/scan outcome), so
// they're handled directly rather than enumerated in ACTION_VERB.
interface Described {
  head: string;
  join?: { sep: string; fallback?: string };
}

function describe(e: AuditEvent): Described {
  if (e.action.startsWith("egress.")) {
    return { head: egressVerb(e), join: { sep: " to ", fallback: "an unknown host" } };
  }
  if (e.action === "llm.scan.skip" && typeof e.data?.deferred_to === "string" && e.data.deferred_to) {
    return { head: `${AUDIT.SCAN_LEFT_TO} ${e.data.deferred_to}` };
  }
  if (e.action.startsWith("llm.scan.")) {
    return {
      head: `LLM content scan (${e.action.slice("llm.scan.".length)})`,
      join: { sep: " for ", fallback: "an unknown host" },
    };
  }
  if (e.action === "inbound.allow" || e.action === "inbound.deny") {
    return { head: e.action === "inbound.allow" ? AUDIT.INBOUND_ALLOW : AUDIT.INBOUND_DENY, join: { sep: " to ", fallback: AUDIT.INBOUND_NO_APP } };
  }
  if (e.action === "gateway_identity.mint" && (e.outcome === "success" || e.outcome === "denied")) {
    return { head: e.outcome === "success" ? AUDIT.MINT_SIGNED : AUDIT.MINT_REFUSED, join: { sep: " for ", fallback: AUDIT.MINT_NO_PROVIDER } };
  }
  if (e.action === "credential.revoke") return { head: AUDIT.REVOKE_RUN_CREDENTIALS };
  if (e.action === "run.end.set" && e.data?.reason === "service_renewed") return { head: capitalize(AUDIT.SERVICE_RENEWED), join: { sep: " — " } };
  // "Removed" only on a row whose deletion happened; a failure row says what
  // was not removed. Any other outcome reads as the raw line.
  if (e.action === "credential.expired.delete" && (e.outcome === "success" || e.outcome === "failure")) {
    const ok = e.outcome === "success";
    const reason = e.data?.reason;
    if (reason === "invalid_grant") {
      if (e.data?.after_lost_reply === true) {
        return { head: ok ? AUDIT.EXPIRED_DELETE_LOST_REPLY : AUDIT.EXPIRED_DELETE_LOST_REPLY_FAILED };
      }
      return { head: ok ? AUDIT.EXPIRED_DELETE_REFUSED : AUDIT.EXPIRED_DELETE_REFUSED_FAILED };
    }
    if (reason === "expired") return { head: ok ? AUDIT.EXPIRED_DELETE_EXPIRED : AUDIT.EXPIRED_DELETE_EXPIRED_FAILED };
  }
  const join = { sep: " — " };
  if (e.action === "run.build" && e.data?.cache_hit === true) return { head: AUDIT.REUSED_IMAGE, join };
  const verb = ACTION_VERB[e.action];
  return { head: verb ? capitalize(verb) : e.action, join };
}

// An erased target reads as erased, never as the sentinel (surface D).
function shown(e: AuditEvent): AuditEvent {
  return e.target === ERASED_VALUE ? { ...e, target: AUDIT.ERASED } : e;
}

/** The row's sentence with no target: what happened, for a surface that shows
 *  the target in a column of its own. The raw key stays the caller's title=. */
export function describeAction(e: AuditEvent): string {
  return describe(shown(e)).head;
}

/** The row's whole sentence, target included, built only from real fields. */
export function describeEvent(e: AuditEvent): string {
  e = shown(e);
  // #3036: a target that is the row's own run id says nothing the run reference beside it doesn't.
  if (e.target && e.target === e.run_id) e = { ...e, target: "" };
  const { head, join } = describe(e);
  if (!join) return head;
  const target = e.target || join.fallback;
  return target ? `${head}${join.sep}${target}` : head;
}
