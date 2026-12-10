/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { GitBranch, Globe, KeyRound, SquareTerminal } from "lucide-react";
import { type ApprovalKind } from "../../lib/types";
import { grantsWrite, scopeRepos } from "../../lib/grant-sentence";
import {
  OIDC_HOLD_LANE,
  REAUTH_ROW,
  REAUTH_TITLE,
  reauthRowHint,
  type ReauthAudience,
} from "../wardyn/model-access-copy";
import { OIDC_SIGN_IN } from "../wardyn/copy/oidc-signin";
import { PUSH } from "../wardyn/copy/push";
import { APPROVAL_MCP_CALL } from "../wardyn/copy/approvals";
import { FILE_DOWNLOAD_CARD, HOST_CALL_CARD, KUBE_CALL_CARD } from "../wardyn/copy/files-review";
import { escapeUnsafeRunes } from "../../lib/escape-runes";
import {
  APPROVAL_KIND_LABEL,
  CAPABILITY,
  WIRE_TO_COPY,
  credentialKind,
  egressBlastRadius,
} from "../wardyn/copy";

type Scope = Record<string, unknown>;

// Blast-radius derivation (D1) — every approval kind gets a two-line
// banner built from the real requested_scope. The rule is honesty: we only state
// capabilities the scope actually grants. Where a field is absent we fall back to
// wording keyed on the kind alone (which we always know) and never invent one.
//
// Real scope shapes (from the Go backend):
//   egress_domain — { host }                       (internal/egress/proxy)
//   credential    — the grant spec's kind-specific scope (broker/sql):
//                     github_token { repos, permissions }
//                     api_key      { host, header, format, secret_name }
//                     git_pat      { host, secret_name, username? }
//   tool_call     — { tool, cmd, env } (raised by wardyn-toolgate, via the
//                    proxy's brokered approvals route — the only producer)
// The grant kind is not carried in requested_scope, so we infer the credential
// sub-kind from which keys are present — importantly to keep the git_pat nuance
// (that token is readable by the agent's process, unlike a brokered credential).

export const KIND_ICON: Record<string, React.ElementType> = {
  credential: KeyRound,
  egress_domain: Globe,
  tool_call: SquareTerminal,
  push_content: GitBranch,
};

export function kindLabel(kind: ApprovalKind): string {
  const ck = WIRE_TO_COPY[kind];
  return ck ? APPROVAL_KIND_LABEL[ck] : String(kind);
}

export function str(scope: Scope, ...keys: string[]): string | undefined {
  for (const k of keys) {
    const v = scope[k];
    if (typeof v === "string" && v) return v;
    if (typeof v === "number") return String(v);
  }
  return undefined;
}

export function ttlPhrase(scope: Scope): string {
  const raw = scope.ttl_sec ?? scope.ttl_seconds;
  const sec = typeof raw === "number" ? raw : undefined;
  if (sec == null || sec <= 0) return "";
  const min = Math.round(sec / 60);
  return min >= 1 ? ` for ${min} minute${min === 1 ? "" : "s"}` : ` for ${sec} seconds`;
}

// credentialKind + its CredentialKind type now live in ../wardyn/copy.ts —
// hoisted so live-approvals.tsx's credential filter reads the SAME heuristic
// (see copy.ts's H7 comment on the function itself for the ordering rules).

// The optional amber capability chip — shown only when the scope demonstrably
// grants write (never a reassuring green check, per honesty rule D2).
export function capabilityLabel(kind: ApprovalKind, scope: Scope): string | undefined {
  if (kind !== "credential") return undefined;
  const ck = credentialKind(scope);
  if (ck === "git_pat" || ck === "ssh_key") return "grants git write";
  if (ck === "github_token" && grantsWrite(scope)) return "grants write";
  return undefined;
}

/** `signIn` is the provider's name for an endpoint sign-in's hold, when the caller has mapped the scope's provider
 *  uid to it; without it the title reads as the unnamed provider. */
export function deriveTitle(kind: ApprovalKind, scope: Scope, signIn?: string): string {
  switch (kind) {
    case "egress_domain": {
      const host = str(scope, "host", "domain");
      return host ? `Reach ${host}` : "Open a network egress";
    }
    case "credential": {
      const ck = credentialKind(scope);
      const host = str(scope, "host");
      if (ck === "git_pat") return host ? `Hand git a token for ${host}` : "Hand git an access token";
      if (ck === "ssh_key") return host ? `Sign Git's SSH sign-in for ${host}` : "Sign Git's SSH sign-in";
      if (ck === "github_token") {
        const repos = scopeRepos(scope);
        return repos.length ? `Mint a GitHub token for ${repos[0]}` : "Mint a GitHub token";
      }
      if (ck === "api_key") return host ? `Mint an API credential for ${host}` : "Mint an API credential";
      return "Mint a scoped credential";
    }
    case "file_download":
      return FILE_DOWNLOAD_CARD.LIST_TITLE(escapeUnsafeRunes(str(scope, "name") ?? ""));
    case "tool_call": {
      // One held kubectl write (a call_sha256 and a cluster): the list names its method and namespace.
      if (str(scope, "call_sha256") && str(scope, "cluster")) {
        return KUBE_CALL_CARD.LIST_TITLE(escapeUnsafeRunes(str(scope, "method") ?? ""), escapeUnsafeRunes(str(scope, "namespace") ?? ""));
      }
      // One held host request (a call_sha256 and a host, no cluster): the list names its method, path and host.
      if (str(scope, "call_sha256") && str(scope, "host")) {
        return HOST_CALL_CARD.LIST_TITLE(escapeUnsafeRunes(str(scope, "method") ?? ""), escapeUnsafeRunes(str(scope, "path") ?? ""), escapeUnsafeRunes(str(scope, "host") ?? ""));
      }
      // One MCP call (call_sha256 and a server): the list names the tool and the server it was for.
      if (str(scope, "call_sha256") && str(scope, "mcp_server")) {
        return APPROVAL_MCP_CALL.LIST_TITLE(escapeUnsafeRunes(str(scope, "tool") ?? ""), escapeUnsafeRunes(str(scope, "mcp_server") ?? ""));
      }
      const cmd = str(scope, "cmd", "command", "tool");
      return cmd ? `Run ${cmd}` : "Run a tool call";
    }
    // The re-auth request is not a mint and not a decision (UX round B3):
    // mapping it to "credential" titled it "Mint a scoped credential" and
    // painted a blast-radius banner over a row that grants nothing.
    case "credential_reauth":
      // An endpoint's sign-in is not AWS's: its hold names its own lane.
      return scope.lane === OIDC_HOLD_LANE ? OIDC_SIGN_IN.APPROVAL_LABEL(signIn || OIDC_SIGN_IN.APPROVAL_UNNAMED) : REAUTH_TITLE;
    // Only reached by DecidedRow — ApprovalCard's own push_content branch
    // returns before this function is ever called (it renders PUSH.CARD_TITLE
    // directly, which is PENDING-tense and would read wrong on a decided row).
    case "push_content": {
      const repo = str(scope, "repo");
      return repo ? PUSH.LIST_TITLE(repo) : PUSH.KIND_LABEL;
    }
    default:
      return kindLabel(kind);
  }
}

interface Banner {
  what: string;
  blast: string;
}

// The fail-closed audience: no viewer in hand is "this is not yours to clear".
const NO_REAUTH_AUDIENCE: ReauthAudience = { canAct: false, shared: false, owner: "", provider: "", mine: false, oidc: false, holdUID: "" };

// This is a PRE-decision preview, not a live readout of a scope in progress:
// ApprovalCard calls it before any scope has been chosen (the picker lives
// inside ReasonDialog, a separate component this one never sees into), so it
// always previews what a plain Approve — today's, and the default's,
// behavior — actually grants. There is deliberately no decisionScope
// parameter here: an earlier draft threaded one through for a "live" banner
// that would track the dialog's in-progress selection, but that would need
// lifting scope state out of ReasonDialog into this screen for no real gain —
// ReasonDialog already shows every scope's own honest one-liner side by side
// (APPROVAL_SCOPE_HINT/DENY_SCOPE_HINT in copy.ts), which is a better compare-
// before-you-pick UX than one line that changes under you. If a live banner is
// ever wanted here, it belongs inside ReasonDialog itself, driven by its own
// `scope` state — not bolted onto this pre-decision preview.
export function deriveBanner(kind: ApprovalKind, scope: Scope, reauth?: ReauthAudience): Banner {
  const ttl = ttlPhrase(scope);
  switch (kind) {
    // No blast radius, because nothing is granted: this row asks its owner to
    // sign in again to a credential the deployment already configured. The
    // "what" states the need and the both-branches hint the row's own copy
    // carries — never a promise that a run will continue (Codex #5).
    case "credential_reauth":
      // The hint is AUDIENCE-DEPENDENT and the audience is the viewer, not the
      // scope: the door's own both-branches sentence for the person whose
      // sign-in clears it, and the sentence naming who CAN clear it for
      // everybody else (W6-U BLOCKER-1/BLOCKER-2). `reauth` is undefined only
      // for a caller with no viewer in hand, which grades as "not yours".
      return {
        what: (reauth?.oidc ? OIDC_SIGN_IN.APPROVAL_LABEL(reauth.signIn ?? OIDC_SIGN_IN.APPROVAL_UNNAMED) : REAUTH_ROW.label) + ".",
        blast: reauthRowHint(reauth ?? NO_REAUTH_AUDIENCE),
      };
    case "egress_domain": {
      const host = str(scope, "host", "domain");
      // egressBlastRadius (copy.ts) is scope-aware — honesty rule: "we only
      // state capabilities the scope actually grants… never invent one." A
      // hardcoded "for its remaining lifetime" claim would be wrong for
      // `once` and would hide `always`'s durability entirely, so this always
      // passes "run" here: see this function's own doc for why that's
      // correct, not a shortcut.
      return egressBlastRadius("run", host ?? "the requested host");
    }
    case "credential": {
      const ck = credentialKind(scope);
      const host = str(scope, "host");
      if (ck === "git_pat") {
        return {
          // #381 F3: this card is MEMBER-facing and this screen has no access
          // to the deployment's WARDYN_GIT_PAT_BROKER switch (the providers
          // endpoint it would read from is operator-only) — so it must never
          // assert a residency it cannot know. "authenticates" is true either
          // way; CAPABILITY.gitPatLine is deliberately NOT reused here (that
          // constant states the broker-ON default only).
          what: `A stored git access token${host ? ` for ${host}` : ""} authenticates this clone${ttl}.`,
          // The git_pat nuance: unlike a minted/scoped credential, the PAT
          // itself is a long-lived operator secret Wardyn cannot expire or
          // down-scope from its side — never claim otherwise here, and say
          // "stored" so this reads as the stored-PAT lane's limit, not every
          // credential kind's. The residency sentence names BOTH postures
          // rather than picking one this screen can't verify (#381 F3).
          blast: `Depending on this deployment's PAT broker setting, the token is attached to the request by the proxy on the outbound leg, or handed to git inside the sandbox where the process running there can read it. Either way, Wardyn can't expire or down-scope a stored PAT — it stays live until you revoke it on ${host ?? "the git host"}.`,
        };
      }
      if (ck === "ssh_key") {
        return {
          what: `Approving lets the proxy sign this run's Git SSH sign-in${host ? ` for ${host}` : ""}${ttl}; the key stays at the proxy.`,
          // ssh_key has no credential-helper seam (git's SSH transport can't
          // take an injected credential), so the proxy holds the key and signs
          // the sign-in as the sandbox's ssh agent — and, like a PAT, Wardyn
          // can't expire or down-scope it from its side.
          blast: `${CAPABILITY.sshKeyLine} Wardyn can't expire or down-scope it — it stays live until you revoke it on ${host ?? "the git host"}.`,
        };
      }
      if (ck === "github_token") {
        const repos = scopeRepos(scope);
        const write = grantsWrite(scope);
        return {
          what: `The broker mints a short-lived GitHub token${repos.length ? ` scoped to ${repos.join(", ")}` : ""}${ttl}. The agent never sees your stored key.`,
          blast: `${write ? "It can push to the listed repos" : "It's limited to the listed read permissions"} until it expires — it can't mint a wider scope, and no other repo is reachable.`,
        };
      }
      if (ck === "api_key") {
        // Nothing short-lived is minted for api_key: the proxy fetches the
        // long-lived stored key once at startup and injects it per-request for
        // the run's whole lifetime — no brokerLine, no TTL claim.
        return {
          what: `Your stored key is injected proxy-side${host ? ` for ${host}` : ""} — it never enters the sandbox.`,
          blast: `The agent can call ${host ?? "the target API"} with it for the run's lifetime; no other host receives the key, and the scope can't widen.`,
        };
      }
      return {
        what: `Wardyn mints a credential bound to this run's identity${ttl}. The grant's kind says whether it enters the sandbox.`,
        blast: `${CAPABILITY.brokerLine} The minted scope is exactly what's shown below — the broker can't widen it.`,
      };
    }
    case "tool_call": {
      const cmd = str(scope, "cmd", "command", "tool");
      const env = str(scope, "env", "environment", "target");
      // No backend component enforces a tool_call approval — the requesting
      // process reads the decision and proceeds. Never claim "once" or "only
      // this command"; both the cmd string and any execution guarantee are
      // requester-supplied.
      //
      // STAYS TRUE HERE: an Azure DevOps escalation never reaches this
      // branch — isAdoCapabilityRequest routes it to AdoCapabilityCard
      // before deriveBanner is ever called (see ApprovalCard below), because
      // for THAT one lane the claim above is false (ADO.
      // TOOL_CALL_NOTE, rendered once on this screen, says why). Every other
      // tool_call still lands here, and the sentence below is still honest
      // for all of them.
      return {
        what: cmd
          ? `The run asks permission to run ${cmd}${env ? ` against ${env}` : ""} (as reported by the requester).`
          : "The run asks permission to run a tool call.",
        blast:
          "Wardyn records your decision for this tool call; the requesting process reads it and proceeds. Wardyn does not itself run, restrict, or re-execute the command — the run's existing egress and credential policy still gates everything it does.",
      };
    }
    default:
      return {
        what: `Approving grants the ${kindLabel(kind)} scope shown below to this run.`,
        blast: "The granted scope is exactly what's shown — nothing wider.",
      };
  }
}
