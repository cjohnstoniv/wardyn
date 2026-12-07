/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useNavigate } from "react-router-dom";
import { Bot, Check, ChevronRight, Code2, ShieldCheck, X } from "lucide-react";
import {
  canDecideApproval,
  rulesUnreadableOff,
  isAdoCapabilityRequest,
  isAdoConsentRequest,
  isKubeCallRequest,
  isHostCallRequest,
  isMCPCallRequest,
  isTerminalRunState,
  type RunDetail,
  type ApprovalRequest,
  type FileDownloadScope,
  type DecisionOptions,
} from "../../lib/types";
import { capabilityAllowed } from "../../lib/capabilities";
import { DENIED } from "../../lib/permissions-copy";
import type { MeCapabilities } from "../../lib/types";
import { undecidableNow } from "../../lib/rules-unreadable";
import { absoluteTime, relativeTime } from "../../lib/format";
import { Button } from "../ui/button";
import { ApprovalKindChip, ApprovalStateBadge, Chip } from "../wardyn/primitives";
import { RunContextRow } from "../wardyn/run-context-row";
import { RunRef } from "../wardyn/run-ref";
import { JsonBlock } from "../wardyn/yaml-block";
import { AdoCapabilityCard } from "../wardyn/ado-capability-card";
import { isPushContentRequest, PushContentCard } from "../wardyn/push-content-card";
import { McpCallCard } from "../wardyn/mcp-call-card";
import { FileDownloadCard } from "../wardyn/file-download-card";
import { KubeCallCard } from "../wardyn/kube-call-card";
import { HostCallCard } from "../wardyn/host-call-card";
import { isTakeoverRequest, TakeoverCard } from "../wardyn/takeover-card";
import { OIDC_HOLD_LANE, REAUTH_ROW, oidcHoldProvider, reauthAudience } from "../wardyn/model-access-copy";
import { OIDC_SIGN_IN } from "../wardyn/copy/oidc-signin";
import { useClaimModelAccessDoor, useModelAccessDoor, useShellSetupStatus } from "../wardyn/model-access-context";
import { resolveDoor } from "../../lib/model-access";
import { isBackgroundRun } from "../../lib/run-entry";
import { usePrincipal, useSecurityOperator } from "../wardyn/operator-context";
import { OpenInUserView, runPath, useConsoleMode } from "../wardyn/console-view";
import { PUSH } from "../wardyn/copy/push";
import { APPROVAL_WALLS } from "../wardyn/copy/personal-walls";
import { PolicyRemedy, personalOwn } from "../wardyn/policy-remedy";
import { useOwnerName } from "../../lib/use-owner-name";
import type { PolicyRef } from "../../lib/api/health";
import { WHY_CARD } from "../../lib/why-card-copy";
import { wallPresetApprovalSentence } from "./run-detail/wall-preset-run-lines";
import { APPROVAL, APPROVAL_BANNER_LABEL, SECURITY_ONLY_REASON, approvalScopeBadge } from "../wardyn/copy";
import { APPROVAL_ASKED, APPROVAL_ESCALATION, APPROVAL_POLICY, RULES_UNREADABLE } from "../wardyn/copy/approvals";
import { PolicyChangedBanner, PolicyGate, PolicyStampLine, policyStale } from "../wardyn/policy-changed-banner";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";
import { DecidedByLine, RequestedByRow, SecondPersonLine, basisSentence } from "../wardyn/decider-lines";
import { useAgentName } from "../wardyn/use-agent-name";
import { mcpSandboxOf } from "../../lib/api/run-mcp";
import { MCP_ROW } from "../wardyn/copy/run-detail/mcp-servers";
import { KIND_ICON, capabilityLabel, deriveTitle, deriveBanner, str } from "./approvals";

/**
 * The one card for a request waiting on a person: the Approvals screen and a run's Approvals tab both render it.
 * `run` is passed by a caller that already holds the run (the run page); the card then drops its run row and
 * reads the ended-run rule off it instead of fetching.
 */
export function ApprovalCard({
  item,
  caps,
  run: runProp,
  tokenWidens,
  onAct,
  onAdoDecide,
  onPushDecide,
  onTakeOver,
  onDecline,
  refused = false,
  decidersRefused = false,
  presetBlocked = false,
  waiting = false,
  onStaleClosed,
}: {
  item: ApprovalRequest;
  /** On the Waiting on you tab: the server listed this row because the caller may decide it now. */
  waiting?: boolean;
  run?: RunDetail;
  /** The server refused this approve because the run's wall preset denies the host (wall_preset_host). */
  presetBlocked?: boolean;
  // A run that holds Azure DevOps tokens widens one when access is approved.
  tokenWidens?: boolean;
  // The viewer's own capability set, or null when the question doesn't apply
  // (an admin, or an answer still in flight).
  caps: MeCapabilities | null;
  onAct: (action: "approve" | "deny") => void;
  // S10 — the Azure DevOps capability card's own decide path; see
  // decideAdoDirect's doc above for why it bypasses onAct/ReasonDialog.
  onAdoDecide: (id: string, approve: boolean, opts: [DecisionOptions]) => Promise<void>;
  // #181 — the push_content card's own decide path; see decidePushDirect's
  // doc above for why it bypasses onAct/ReasonDialog too, minus the scope.
  /** `callSha256` names the held kubectl write an approval was drawn for, so the send can check the newest row still shows it. */
  onPushDecide: (id: string, approve: boolean, callSha256?: string) => Promise<void>;
  // #2963 — a "Needs you" request's Decline (Take over opens the run instead).
  onDecline?: (id: string) => Promise<void>;
  // A caller on the run's own page opens its Overview for Take over instead of navigating.
  onTakeOver?: () => void;
  // The server refused this viewer's decision with capability_egress_host: the caps read cannot see it
  // (the run page passes none), so the refusal itself turns the buttons off.
  refused?: boolean;
  // The server refused this viewer's decision with not_a_decider (a unit's deciders rule leaves them out): the row's
  // controls go off and the card says so, as on the live strip.
  decidersRefused?: boolean;
  // A row whose policy changed gets a Close for a viewer who could have decided it; this reads the caller's list and
  // count again once it is closed.
  onStaleClosed?: (id: string) => void | Promise<void>;
}) {
  const scope = item.requested_scope ?? {};
  const KindIcon = KIND_ICON[item.kind] ?? ShieldCheck;
  const cap = capabilityLabel(item.kind, scope);
  // ONE ownership rule, shared with the cockpit row (live-approvals.tsx's
  // ReauthRow): the door renders only for the viewer whose own sign-in the
  // server would accept for THIS row. door.operator / door.principal rather
  // than useOperator() / usePrincipal(), because those answer the fail-open
  // default in exactly the window the answer is audience-dependent and the
  // audience is unknown.
  const door = useModelAccessDoor();
  const view = useConsoleMode();
  const reauth = reauthAudience(item, { operator: door.operator, principal: door.principal, view });
  const { status } = useShellSetupStatus();
  // The run this approval gates, from the context row below's own fetch (B4 below says why it is read).
  const [fetchedRun, setRun] = React.useState<RunDetail | null | undefined>(undefined);
  const run = runProp ?? fetchedRun;
  // A decider's card (requested_by set) names who asked: the run is not theirs to read, so no run row and no fetch.
  const runRow = runProp ? null : item.requested_by ? (
    <RequestedByRow who={item.requested_by} runId={item.run_id} />
  ) : (
    <RunContextRow runId={item.run_id} onRun={setRun} />
  );
  // An endpoint sign-in's hold names its provider row by uid, which setup status maps to the provider: no match
  // (not loaded, removed, or not this person's) reads as the generic wording with no door.
  const oidcHold = oidcHoldProvider(reauth, status);
  const holdAudience = oidcHold ? { ...reauth, signIn: oidcHold.name || oidcHold.id } : reauth;
  // M-7 (admin-member-modes-design.md §4.6, §6): the admin queue carries no
  // personal reauth door either, even on the admin's own row — same rule as
  // the cockpit's ReauthRow, with a switch link back to it there instead. The
  // shared lane (an admin-mode control until MP-4b) is unaffected.
  const reauthCanAct = view === "admin" && !reauth.shared ? false : reauth.canAct;
  const reauthOwnRow = view === "admin" && !reauth.shared && reauth.mine;
  // A hold whose provider this person has no door for any more (removed, or no
  // agent of theirs uses it) gets its hint alone, never a button that opens
  // nothing — the failure block's rule (ProviderDoor).
  const reauthDoor =
    reauthCanAct &&
    (reauth.oidc
      ? !!oidcHold && !!resolveDoor(status, { provider: oidcHold.id }, "user")
      : !reauth.provider || !!resolveDoor(status, { provider: reauth.provider }, "user"));
  const banner = deriveBanner(
    item.kind,
    scope,
    reauthCanAct === reauth.canAct ? holdAudience : { ...holdAudience, canAct: reauthCanAct },
  );
  // Deciding an egress_domain approval on an owned run is a MEMBER act (B3,
  // decide() in approvals.go); credential and tool_call stay admin-only
  // regardless of ownership — see canDecideApproval's doc for why. This list
  // is already scoped to rows the caller owns (or every row, for an admin),
  // so ownership itself needs no re-check here.
  // useSecurityOperator, not useOperator (0.7 §B): authorizeUserDecision
  // early-returns for isSecurityOperator (approvals.go:392) — the security
  // tier decides ANY kind on ANY run, org-wide. Deciding a verdict is that
  // tier's whole purpose; the caps fetch above stays on useOperator because
  // capAllowed does (capabilities.go).
  const securityOperator = useSecurityOperator();
  const kindDecidable = canDecideApproval(securityOperator, item.kind, item);
  // The `egress_host` capability bounds which hosts a member may DECIDE on —
  // the authorizeUserDecision seam (approvals.go). Advisory here: the server
  // refuses it anyway, this just says so before the click instead of after.
  // Guarded on the security tier in the same ORDER the server checks: its
  // early return happens BEFORE this capability leg, so a security admin is
  // never bounded by it.
  const host = item.kind === "egress_domain" ? str(scope, "host", "domain") : undefined;
  const hostUngranted = refused || (!securityOperator && !!host && !capabilityAllowed(caps, "egress_host", host));
  // B4 — the run this approval gates, from the context row below's OWN fetch.
  // A run that has ended cancels its PENDING approvals (types.ApprovalCancelled;
  // the finalizeRunTail / handleKillRun cascade), so Approve and Deny here
  // answer a question nobody is waiting on: the sandbox is torn down, the
  // identity revoked, and the server refuses the decision. A dead control on a
  // governance surface is worse than no control — it reads as the system still
  // being in your hands.
  //
  // undefined (still fetching) and null (gone, or unreadable by this caller)
  // both leave the controls exactly as they were: the screen withdraws them on
  // a KNOWN terminal state, never on a guess, which is the same direction the
  // rest of this card errs in.
  // The hold's provider is the run's own, so its name rides the run read (#996,
  // model_provider_name) for a viewer whose setup status does not list it. It is
  // not on the hold: that scope is the dedup key, identity only.
  const reauthProvider = reauth.oidc
    ? (oidcHold?.name ?? oidcHold?.id ?? "")
    : reauth.provider
    ? status?.model_providers?.find((p) => p.id === reauth.provider)?.name ||
      (run?.model_provider_id === reauth.provider ? run.model_provider_name : "") ||
      reauth.provider
    : "";
  const runEnded = !!run && isTerminalRunState(run.state);
  // A hold raised by an MCP server's sandbox, not by the agent.
  const mcpSandbox = item.kind === "egress_domain" ? mcpSandboxOf(scope) : "";
  // Only a tool or MCP call on a run with two or more agents says which one asked; plain network
  // egress has no per-harness credential, so an egress row never names an agent.
  const agentName = useAgentName();
  const agentCount = run?.agents?.length ?? 0;
  const asker = item.kind === "tool_call" && agentCount >= 2 && typeof scope.harness === "string" && scope.harness ? scope.harness : undefined;
  // Every row on the Waiting on you tab is one the server says the caller may decide (approvals_decidable_by.go), so
  // the role-and-kind guess and the host grant do not gate it there. On the Pending tab an own card whose rule leaves
  // the owner out is not the owner's to decide, unless the viewer is the security tier.
  const ownerLeftOut = !waiting && !securityOperator && !item.requested_by && !!item.deciders && !item.deciders.includes("owner");
  // A row marked rules_unreadable is actionable only with the server's own yes, on either tab (rulesUnreadableOff).
  const mayDecide = !decidersRefused && (waiting ? !rulesUnreadableOff(item) : kindDecidable);
  const canDecide = waiting ? mayDecide && !runEnded : mayDecide && !hostUngranted && !runEnded && !ownerLeftOut;
  // A row whose policy changed cannot be decided by anyone: the banner says so and the buttons stay drawn, off.
  const stale = policyStale(item);
  // Approve and Deny stay off on a stale row; Close ends it with a deny the server answers by closing it (409).
  const closeStale = stale && canDecide ? onStaleClosed : undefined;
  // T4-c: the requester's own walls deny this host, so no approver can admit it: Approve is off before the click,
  // Deny stays, and the sentence and Why card say whose walls they are. Drawn once the run read has settled, since
  // the owner is the run's creator and "Your walls" would otherwise flash on an approver who is not the owner.
  const wallsBlocked = !!item.walls_block && !runEnded;
  // walls_block_layer names the walls that deny the host. Without it (an older server) the card guesses as before: the
  // run's wall preset when that is what refused, else the run owner's walls. The preset is named by the run read,
  // which a non-owner reading a personal preset gets without a name; the card then speaks of the preset and its Why
  // card says who chose it.
  const wallsLayer = item.walls_block_layer;
  const blockPolicy = item.walls_block_policy;
  const blockRunner = item.walls_block_runner;
  // A unit or an agent's rules the row does not name draws no sentence, as a failed run read does: whose walls they
  // are is not known. The server names both.
  const wallsUnnamed = (wallsLayer === "unit" && !blockPolicy?.name) || (wallsLayer === "agent_rules" && !item.walls_block_name);
  const presetLayer = wallsLayer ? wallsLayer === "preset" : presetBlocked;
  const presetName = presetLayer ? run?.wall_preset?.name : undefined;
  // owner_kind decides whose runner it is: an organisation's runner lists no owner, whatever the row says.
  const runnerOwner = blockRunner?.owner_kind === "person" ? blockRunner.owner : undefined;
  const wallsPolicy: PolicyRef =
    wallsLayer === "runner" ? { source: "runner_walls", layer: "runner_walls", ...(runnerOwner && { owner: runnerOwner }) }
    : wallsLayer === "agent_rules" ? { source: "agent_rules", layer: "agent_rules", name: item.walls_block_name }
    : wallsLayer === "unit" ? (blockPolicy ?? { source: "unit", layer: "unit" })
    : wallsLayer === "boundary" ? (blockPolicy ?? { source: "deployment", layer: "deployment" })
    : presetLayer && run?.wall_preset ? { source: "wall_preset", layer: "wall_preset", owner: run.created_by, ...(presetName && { name: presetName }) }
    : { source: "personal", layer: "personal", owner: run?.created_by };
  // The sentence's two halves around the host, for the walls that are not the run owner's.
  const wallsSentence =
    wallsPolicy.layer === "runner_walls" ? [APPROVAL_WALLS.RUNNER_BEFORE, APPROVAL_WALLS.AFTER]
    : wallsPolicy.layer === "agent_rules" ? [APPROVAL_WALLS.AGENT_RULES_BEFORE(wallsPolicy.name ?? ""), APPROVAL_WALLS.AFTER]
    : wallsPolicy.layer === "unit" ? [APPROVAL_WALLS.UNIT_BEFORE(wallsPolicy.name ?? ""), APPROVAL_WALLS.UNIT_AFTER]
    : wallsPolicy.layer === "deployment" ? [APPROVAL_WALLS.BOUNDARY_BEFORE, APPROVAL_WALLS.AFTER]
    : null;
  const boundary = wallsPolicy.layer === "deployment";

  // S10 — an Azure DevOps escalation (or the Entra-consent chain it can
  // raise) gets ITS OWN card, not this generic one: it needs fields
  // (repository, ref class, the composed command) and a scope control (Once
  // / This run only, never until/always) that deriveBanner/canDecideApproval
  // above don't model — see AdoCapabilityCard's own doc comment. `run` is
  // handed through AS-IS (undefined/null/loaded) — the card itself renders
  // the loading/error states now (round-2 fix F10), rather than this caller
  // collapsing "still loading" into "not yours".
  // usePrincipal(), not door.principal: the consent door's ownership question
  // here is "is the viewer the row's OWNER subject" (adoConsentScopeBody.Owner
  // on the wire), a plain identity comparison, not the model-access door's
  // own audience predicate.
  const principal = usePrincipal();
  const wallsOwnerName = useOwnerName(wallsPolicy.owner, wallsBlocked && !wallsSentence && !personalOwn(wallsPolicy, principal));
  // "approve" | "deny" while that decision is in flight, else null (#458) —
  // see AdoCapabilityCard's own `busy` doc for why a single boolean isn't
  // enough to spin only the pressed button. The push card follows the same rule.
  const [adoBusy, setAdoBusy] = React.useState<"approve" | "deny" | null>(null);
  const [pushBusy, setPushBusy] = React.useState<"approve" | "deny" | null>(null);
  const [takeoverBusy, setTakeoverBusy] = React.useState(false);
  const navigate = useNavigate();
  // N1 (round 2): ApprovalCard only ever receives PENDING rows today
  // (pendingItems is fetched via api.listApprovals("PENDING")), but the
  // state check is explicit here too — defense-in-depth against this
  // component ever being reused for a broader list, and the single rule
  // "AdoCapabilityCard only ever renders a PENDING row" stays true
  // everywhere it mounts, not just by construction at the one caller that
  // happens to pre-filter today.
  if ((isAdoCapabilityRequest(item) || isAdoConsentRequest(item)) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <PolicyGate item={item} onClosed={closeStale}>
        <AdoCapabilityCard
          item={item}
          securityOperator={securityOperator}
          listed={waiting}
          viewerPrincipal={principal}
          run={run}
          decideOff={decidersRefused || undecidableNow(item)}
          tokenWidens={tokenWidens}
          busy={adoBusy}
          onApprove={async (opts) => {
            setAdoBusy("approve");
            await onAdoDecide(item.id, true, opts);
            setAdoBusy(null);
          }}
          onDeny={async (opts) => {
            setAdoBusy("deny");
            await onAdoDecide(item.id, false, opts);
            setAdoBusy(null);
          }}
        />
        </PolicyGate>
      </div>
    );
  }

  // #181 — a held push gets its OWN card too: it needs fields (repository,
  // branch, the paths under review) this generic card has no slot for, and
  // an admin-only decide with no scope menu (see push-content-card.tsx's own
  // doc). Same "PENDING only" defense-in-depth as the ADO branch above.
  // #2963 — a "Needs you" request is answered on its run: Take over opens it there, where the
  // banner drives the takeover; Decline answers it here.
  if (isTakeoverRequest(item) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <TakeoverCard
          item={item}
          busy={takeoverBusy}
          canTakeOver={!(run && isBackgroundRun(run))}
          onTakeOver={() => (onTakeOver ? onTakeOver() : void navigate(runPath(view, item.run_id)))}
          onDecline={async () => {
            setTakeoverBusy(true);
            await onDecline?.(item.id);
            setTakeoverBusy(false);
          }}
        />
      </div>
    );
  }

  // One MCP call gets its own card too: it shows the call's exact arguments and approves that one call, with no scope
  // menu. Its Approve and Deny take the push card's direct path (no reason dialog, no scope).
  if (isMCPCallRequest(item) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <PolicyGate item={item} onClosed={closeStale}>
        <McpCallCard
          item={item}
          canDecide={mayDecide && !runEnded}
          rulesRefused={decidersRefused}
          run={run}
          busy={pushBusy}
          onApprove={async () => {
            setPushBusy("approve");
            await onPushDecide(item.id, true);
            setPushBusy(null);
          }}
          onDeny={async () => {
            setPushBusy("deny");
            await onPushDecide(item.id, false);
            setPushBusy(null);
          }}
        />
        </PolicyGate>
      </div>
    );
  }

  // One reviewed file download and one held kubectl write each get their own card, on the MCP card's direct path: no
  // scope menu and no reason dialog.
  if (item.kind === "file_download" && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <FileDownloadCard
          item={item as ApprovalRequest & { requested_scope: FileDownloadScope }}
          canDecide={mayDecide && !runEnded}
          run={run}
          busy={pushBusy}
          onApprove={async () => {
            setPushBusy("approve");
            await onPushDecide(item.id, true);
            setPushBusy(null);
          }}
          onDeny={async () => {
            setPushBusy("deny");
            await onPushDecide(item.id, false);
            setPushBusy(null);
          }}
        />
      </div>
    );
  }

  if (isKubeCallRequest(item) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <PolicyGate item={item} onClosed={closeStale}>
        <KubeCallCard
          item={item}
          canDecide={mayDecide && !runEnded}
          run={run}
          busy={pushBusy}
          onApprove={async () => {
            setPushBusy("approve");
            await onPushDecide(item.id, true, item.requested_scope.call_sha256);
            setPushBusy(null);
          }}
          onDeny={async () => {
            setPushBusy("deny");
            await onPushDecide(item.id, false);
            setPushBusy(null);
          }}
        />
        </PolicyGate>
      </div>
    );
  }

  if (isHostCallRequest(item) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <HostCallCard
          item={item}
          canDecide={mayDecide && !runEnded}
          rulesRefused={decidersRefused}
          run={run}
          busy={pushBusy}
          onStaleClosed={stale && (mayDecide && !runEnded) ? onStaleClosed : undefined}
          onApprove={async (scope) => {
            setPushBusy("approve");
            if (scope) await onAdoDecide(item.id, true, [{ scope }]);
            else await onPushDecide(item.id, true);
            setPushBusy(null);
          }}
          onDeny={async (scope) => {
            setPushBusy("deny");
            if (scope) await onAdoDecide(item.id, false, [{ scope }]);
            else await onPushDecide(item.id, false);
            setPushBusy(null);
          }}
        />
      </div>
    );
  }

  if (isPushContentRequest(item) && item.state === "PENDING") {
    return (
      <div className="space-y-2">
        {runRow}
        <PolicyGate item={item} onClosed={closeStale}>
        <PushContentCard
          item={item}
          securityOperator={securityOperator}
          listed={waiting}
          run={run}
          decideOff={decidersRefused || undecidableNow(item)}
          busy={pushBusy}
          onApprove={async () => {
            setPushBusy("approve");
            await onPushDecide(item.id, true);
            setPushBusy(null);
          }}
          onDeny={async () => {
            setPushBusy("deny");
            await onPushDecide(item.id, false);
            setPushBusy(null);
          }}
        />
        </PolicyGate>
      </div>
    );
  }

  return (
    <div className="rounded-xl border border-warning/30 bg-warning/5 p-4">
      <div className="flex flex-wrap items-center gap-2">
        <ApprovalKindChip kind={item.kind} scope={scope} />
        <span className="inline-flex items-center gap-1.5 text-sm font-semibold text-foreground">
          <KindIcon className="size-3.5 text-muted-foreground" />
          {reauth.oidc && holdAudience.signIn ? OIDC_SIGN_IN.APPROVAL_LABEL(holdAudience.signIn) : deriveTitle(item.kind, scope)}
        </span>
        {cap && <Chip tone="warning">{cap}</Chip>}
        {mcpSandbox && <Chip tone="neutral">{MCP_ROW.chip(mcpSandbox)}</Chip>}
        {/* notify-e4 (packet M6 S2): where this request sits on its notification
            schedule. The server sets both fields on PENDING rows only; tier 0
            (the first notice) sends neither, so either, both or no chip. */}
        {(item.escalation_tier ?? 0) >= 1 && (
          <Chip tone="warning" title={APPROVAL_ESCALATION.ESCALATED_TITLE}>
            {APPROVAL_ESCALATION.ESCALATED(item.escalation_tier!)}
          </Chip>
        )}
        {item.sla_due_at && <Chip tone="neutral">{APPROVAL_ESCALATION.ESCALATES(relativeTime(item.sla_due_at))}</Chip>}
        {/* #3031: a Pending-tab card does not wear the name of its tab. Decided rows keep their state chip. */}
        {item.state !== "PENDING" && (
          <span className="ml-auto">
            <ApprovalStateBadge state={item.state} />
          </span>
        )}
      </div>

      {/* #543: which AWS provider the hold is for — a sign-in to another
          one cannot clear it. */}
      {item.kind === "credential_reauth" && reauthProvider && (
        <p className="mt-1 text-xs text-muted-foreground">{REAUTH_ROW.PROVIDER(reauthProvider)}</p>
      )}

      {runProp ? null : item.requested_by ? (
        runRow
      ) : (
        <RunContextRow runId={item.run_id} onRun={setRun} askedBy={asker} />
      )}
      <DecidedByLine item={item} />
      <SecondPersonLine item={item} />
      {mcpSandbox && <p className="mt-2 text-sm text-muted-foreground">{MCP_ROW.source(mcpSandbox)}</p>}
      <PolicyStampLine item={item} className="mt-1" />
      <PolicyChangedBanner item={item} className="mt-3" onClosed={closeStale} />
      {asker && (
        <p className="mt-2 flex items-center gap-2 text-sm">
          <Bot className="size-3.5 shrink-0 text-info" aria-hidden="true" />
          <span>
            {APPROVAL_ASKED.LINE_PRE}<strong>{agentName(asker)}</strong>{APPROVAL_ASKED.LINE_POST(agentCount)}
          </span>
        </p>
      )}

      {/* Blast-radius banner (D1) — derived from the real scope above. */}
      <div className="mt-3 space-y-1 rounded-lg border border-border bg-background px-3 py-2.5 text-sm leading-relaxed">
        <p className="text-foreground">
          <span className="font-semibold">{APPROVAL_BANNER_LABEL.what}</span> {banner.what}
        </p>
        {/* No blast radius for a re-auth request (UX ruling B3, general S4):
            the row grants nothing — it asks its owner to sign in again to a
            credential the deployment already configured — and "Blast radius:"
            over the row's own both-branches hint claimed a capability that does
            not exist. The hint still renders; only the label that made it a
            capability claim is gone. */}
        <p className="text-muted-foreground">
          {item.kind !== "credential_reauth" && (
            <span className="font-semibold text-foreground/80">{APPROVAL_BANNER_LABEL.blast}</span>
          )}{" "}
          {banner.blast}
        </p>
        {item.minted_jti && (
          <p className="pt-0.5 font-mono text-xs text-muted-foreground">minted jti: {item.minted_jti}</p>
        )}
      </div>

      <details className="group mt-2.5">
        <summary className="inline-flex cursor-pointer list-none items-center gap-1 text-xs text-muted-foreground hover:text-foreground [&::-webkit-details-marker]:hidden">
          <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" />
          <Code2 className="size-3.5" /> View requested scope
        </summary>
        {/* Wrapped, never cut off: the command is what the person is deciding on (#2924). */}
        <JsonBlock value={scope} className="mt-2 [&_pre]:whitespace-pre-wrap [&_pre]:break-all" />
      </details>

      {/* P0.3 (R3-F001/F108/F145) — an egress_domain approval is host-wide, and
          has been all along: the proxy strips any port before it keys the
          decision (approvalHostKey). The UI must say so rather than rely on
          it quietly, because "allow api.example.com" reads as the one
          connection in front of you. The scope words above are canon and
          not paraphrased, so this is its own line. */}
      {item.kind === "egress_domain" && (
        <p className="mt-2.5 text-xs text-muted-foreground">{APPROVAL.HOST_WIDE_NOTE}</p>
      )}

      {/* B4 — the decision pair is GONE, not merely disabled, once the run has
          ended: there is nothing left to decide and no state a retry could
          reach. A disabled Approve would still read as "this is yours to
          answer". */}
      <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3">
        {runEnded ? (
          <p className="text-xs text-muted-foreground">{APPROVAL.CANCELLED_BODY}</p>
        ) : (
          item.kind === "credential_reauth" ? (
          /* A door, not a decision (UX round B3). The pair is removed, not
             disabled: a disabled Approve reads as "an admin can do this", and
             no tier can — the server answers 409 to either verb. The one
             control opens the same dialog every other sign-in surface opens. */
          reauthDoor ? (
            <ReauthAction provider={oidcHold?.id ?? reauth.provider} name={oidcHold ? oidcHold.name || oidcHold.id : undefined} />
          ) : reauthOwnRow ? (
            <OpenInUserView />
          ) : null
        ) : (
          <>
            <Button size="sm" variant="info" onClick={() => onAct("approve")} disabled={!canDecide || stale || wallsBlocked}>
              <Check className="size-4" /> Approve
            </Button>
            <Button variant="outline" size="sm" onClick={() => onAct("deny")} disabled={!canDecide || stale}>
              <X className="size-4" /> Deny
            </Button>
            {/* ui-member-cluster review finding: this fallback is reached
                only via kindDecidable = canDecideApproval(securityOperator,
                kind) — a SECURITY-tier gate, not an operator-tier one (a
                security admin decides any kind). OPERATOR_ONLY_REASON named
                a role the caller may not need. */}
            {!canDecide && (
              <Chip tone="neutral">
                {rulesUnreadableOff(item) ? RULES_UNREADABLE.RETRY_ONLY : decidersRefused ? DECIDERS_INBOX.NOT_ONE_OF_DECIDERS : ownerLeftOut ? DECIDERS_INBOX.SOMEONE_ELSE : hostUngranted ? DENIED.APPROVE_CHIP : SECURITY_ONLY_REASON}
              </Chip>
            )}
          </>
          )
        )}
        <span className="ml-auto text-xs text-muted-foreground" title={absoluteTime(item.requested_at)}>
          requested {relativeTime(item.requested_at)}
        </span>
      </div>

      {wallsBlocked && host && run && !wallsUnnamed && (
        <div className="mt-2.5 space-y-2" data-testid="approval-walls-block">
          {wallsSentence ? (
            <p className="text-sm text-foreground">
              {wallsSentence[0]}
              <span className="font-mono">{host}</span>
              {wallsSentence[1]}
            </p>
          ) : presetName ? (
            <p className="text-sm text-foreground">
              {wallPresetApprovalSentence({ name: presetName, host, ownRun: personalOwn(wallsPolicy, principal), owner: wallsOwnerName }).map((part, i) => (i === 1 ? <span key={i} className="font-mono">{part}</span> : part))}
            </p>
          ) : (
            <p className="text-sm text-foreground">
              {personalOwn(wallsPolicy, principal) ? APPROVAL_WALLS.OWN_BEFORE : APPROVAL_WALLS.OTHER_BEFORE(wallsOwnerName)}
              <span className="font-mono">{host}</span>
              {personalOwn(wallsPolicy, principal) ? APPROVAL_WALLS.OWN_AFTER : APPROVAL_WALLS.OTHER_AFTER}
            </p>
          )}
          <PolicyRemedy
            policy={wallsPolicy}
            canChange={boundary ? WHY_CARD.CAN_CHANGE_BOUNDARY : undefined}
            ask={boundary ? WHY_CARD.ASK_BOUNDARY : undefined}
            copyable
          />
        </div>
      )}

      {/* Say what the denial costs and the way out, at the moment it happens —
          and that a grant would still not hand this member the Always scope. */}
      {hostUngranted && host && (
        <>
          <p className="mt-2.5 text-xs text-muted-foreground">{DENIED.APPROVE_BODY(host)}</p>
          <p className="mt-1.5 text-xs text-muted-foreground">{DENIED.ALWAYS_STILL_ADMIN}</p>
        </>
      )}
    </div>
  );
}

// `showRun` is false on a run's own page, where the run is the context and a link back to it is noise.
export function DecidedRow({
  item,
  showRun = true,
  runTitle,
  unitNames,
}: {
  item: ApprovalRequest;
  showRun?: boolean;
  runTitle?: string;
  /** Unit names by id, for the basis line of a decision made as a unit admin. */
  unitNames?: Record<string, string>;
}) {
  const scope = item.requested_scope ?? {};
  // A CANCELLED row carries decided_by="system" (the terminal-run cascade wrote
  // it), so it reads with the same "by …" prefix an expiry-with-a-writer does —
  // honest: something, not someone, ended it.
  const who = item.decided_by || (item.state === "EXPIRED" ? "unanswered" : "system");
  const when = relativeTime(item.decided_at ?? item.requested_at);
  const meta = item.state === "EXPIRED" && !item.decided_by ? `${who} · ${when}` : `by ${who} · ${when}`;
  // egress_domain only, and only when a decision actually recorded one (Phase
  // 0 §6) — undefined for EXPIRED (ExpireStale deliberately writes no scope:
  // an expiry is a sweep nobody decided) and for every other kind.
  const scopeBadge = approvalScopeBadge(item);
  const view = useConsoleMode();
  // A decided endpoint sign-in names its provider like the pending one does: the scope's uid, through setup status.
  const { status } = useShellSetupStatus();
  const hold = oidcHoldProvider({ oidc: scope.lane === OIDC_HOLD_LANE, holdUID: String(scope.provider_id ?? "") }, status);
  const basis = basisSentence(item.decision_basis, unitNames);
  const title = deriveTitle(item.kind, scope, hold ? hold.name || hold.id : undefined);

  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 border-t border-border px-4 py-3 first:border-t-0">
      <ApprovalKindChip kind={item.kind} scope={scope} />
      {/* The title takes the first row at phone width and a 12rem floor from sm up, so the chips and the meta wrap
          before it is cut down to a few characters; what was decided is also in the tooltip. */}
      <span
        className={`min-w-0 grow basis-full text-sm text-foreground sm:min-w-[12rem] sm:basis-0 ${isHostCallRequest(item) ? "break-all" : "truncate"}`}
        title={title}
      >
        {title}
      </span>
      {showRun && <RunRef runId={item.run_id} title={runTitle} to={runPath(view, item.run_id)} className="max-w-[16rem]" />}
      <ApprovalStateBadge state={item.state} />
      {scopeBadge && <Chip tone="neutral">{scopeBadge}</Chip>}
      <span className="whitespace-nowrap text-xs text-muted-foreground">{meta}</span>
      {/* B4 — CANCELLED is the one archived state whose badge does not explain
          itself: "by system · 3h ago" beside a word that could mean anybody
          withdrew it. The row says which of the three things happened, because
          none of them did: nothing was approved, nothing was denied, and the
          run ended first. Full width (basis-full) so it reads as a sentence
          under the row rather than a fourth column. */}
      <PolicyStampLine item={item} className="basis-full" />
      {item.state === "CANCELLED" && (
        <p className="basis-full text-xs text-muted-foreground">
          {item.reason === "policy_changed"
            ? (item.decision_scope ? APPROVAL_POLICY.ENDED : APPROVAL_POLICY.CLOSED)
            : APPROVAL.cancelledBody(item.reason)}
        </p>
      )}
      {/* How the decision was made, under the row like the sentences above and below it. */}
      {basis && <p className="basis-full text-xs text-muted-foreground">{basis}</p>}
      {/* #181 — a held push that timed out: refused, and honest about why
          (nobody answered), same "basis-full sentence under the row" shape
          the CANCELLED case above uses. */}
      {item.kind === "push_content" && item.state === "EXPIRED" && (
        <p className="basis-full text-xs text-muted-foreground">{PUSH.TIMEOUT_BODY}</p>
      )}
    </div>
  );
}


/**
 * ReauthAction — the /approvals card's control for a mid-run AWS sign-in
 * request: ONE button, opening the same dialog every other sign-in surface
 * opens, and claiming the door while it renders so the global strip drops its
 * own button on this page.
 *
 * No Approve, no Deny, no disabled pair: the server answers 409 to either verb
 * (decide()'s rule 3b), and a disabled control would name a role that could
 * decide it — none can.
 *
 * Rendered ONLY for a viewer reauthAudience grades as able to clear the row;
 * everyone else reads the card's hint, which names whose sign-in is awaited,
 * and gets no control at all.
 */
function ReauthAction({ provider, name }: { provider: string; name?: string }) {
  const door = useModelAccessDoor();
  useClaimModelAccessDoor(true);
  // The hold's OWN provider's door (#543): the claude-code default may be
  // another AWS provider, whose sign-in cannot clear it.
  const open = () => door.openDoor(provider ? { for: { provider } } : undefined);
  return (
    <Button size="sm" variant="info" aria-label={name ? OIDC_SIGN_IN.BUTTON(name) : REAUTH_ROW.ariaLabel} onClick={open}>
      {name ? OIDC_SIGN_IN.BUTTON(name) : REAUTH_ROW.action}
    </Button>
  );
}
