/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// LiveApprovals — an inline approve/deny strip co-located with the run's live
// view (the attached terminal on run detail, or the verify panel during a
// recording). It polls the run's PENDING approvals every 2s and decides them in
// place, so a human watching the terminal never has to leave it to unblock an
// off-policy egress request.
//
// It highlights a HELD request (first_use mode wait_for_review): the sandbox
// connection is parked live waiting for this decision, so approving it lets the
// request through transparently. A passive deny_with_review pending is shown too,
// but without the "waiting" urgency.
//
// It also carries the run's tool_call holds (a `tool_approvals: hold` run parks
// the agent on every mutating tool call), which is why some rows here have no
// scope caret — see decide().
import * as React from "react";
import { AlertTriangle, ShieldAlert, Clock, Check, Loader2, X } from "lucide-react";
import { toast } from "../../lib/account-toasts";
import {
  canDecideApproval,
  rowCap,
  rulesUnreadableOff,
  isKubeCallRequest,
  isMCPCallRequest,
  isHostCallRequest,
  decisionArgs,
  isAdoCapabilityRequest,
  isAdoConsentRequest,
  isHeld,
  type ApprovalRequest,
  type ApprovalScope,
  type DecisionOptions,
} from "../../lib/types";
import { AdoCapabilityCard, type AdoCardRun } from "./ado-capability-card";
import { isPushContentRequest, PushContentCard } from "./push-content-card";
import { McpCallCard } from "./mcp-call-card";
import { KubeCallCard } from "./kube-call-card";
import { KUBE_CALL_CARD } from "./copy/files-review";
import { clip, isKnownTelemetryHost, rowLabel } from "./live-approvals-labels";
import { HostCallCard } from "./host-call-card";
import { ADO } from "../../lib/ado-entra-copy";
import { APPROVALS } from "../../lib/approvals-copy";
import { OIDC_HOLD_LANE, REAUTH_HEADING, REAUTH_SIGNED_IN_TOAST } from "./model-access-copy";
import { OIDC_SIGN_IN } from "./copy/oidc-signin";
import { aboveCap } from "./reason-dialog";
import { useShellSetupStatus } from "./model-access-context";
import { approvals as api } from "../../lib/api/approvals";
import { HttpError, isAlreadyDecided } from "../../lib/api/core";
import { getErrorMessage } from "../../lib/format";
import { usePoll } from "../../lib/use-poll";
import { useDeferredBusy } from "../../lib/use-deferred-busy";
import { WALLS_REFUSAL_LAYER } from "../../lib/hooks/use-refused-approvals";
import { Button } from "../ui/button";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../ui/alert-dialog";
import { Mono } from "./code-block";

// isHeld now lives in lib/types/approvals.ts (see its doc there for why);
// re-exported so this module stays the place a reader of the strip looks.
export { isHeld };

// Whether the strip renders this pending request as a row of its own. The run page's decision bar covers
// the rest, so the two together account for every pending request.
export function stripCarries(a: ApprovalRequest): boolean {
  return (
    a.kind === "egress_domain" ||
    a.kind === "tool_call" ||
    // credential_reauth is raised MID-RUN, about THIS run's own model credential, and the surface the
    // person is already watching is where the sign-in belongs.
    a.kind === "credential_reauth" ||
    // #181 — a held push parks git on the open connection for at most push_rules.hold_seconds (isHeld's own
    // push_content doc, lib/types/approvals.ts), and the row then stays a decidable passive pending the rest
    // of the way; a retry of the same push rejoins this same row and re-enters the hold.
    a.kind === "push_content" ||
    (a.kind === "credential" && credentialKind(a.requested_scope) === "api_key")
  );
}
import { Chip, SectionLabel } from "./primitives";
import { useSecurityOperator, usePrincipal } from "./operator-context";
import { APPROVAL_ASKED, APPROVAL_POLICY, RULES_UNREADABLE } from "./copy/approvals";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { CardShell, useStripFocus } from "./live-approvals-focus";
import { RulesUnreadableNotice } from "./rules-unreadable-notice";
import { afterScopeRefusal, kubeApproveBlocked, sendBlocked } from "../../lib/rules-unreadable";
import { isApprovalPolicyChanged, PolicyChangedBanner, PolicyGate, PolicyStampLine, policyStale } from "./policy-changed-banner";
import { useAgentName } from "./use-agent-name";
import { attentionRank } from "./run-state-glyph";
import {
  SECURITY_ONLY_REASON,
  TELEMETRY_TAG,
  credentialKind,
  denyDialogCopy,
} from "./copy";
import { ScopeMenu, ReauthRow } from "./live-approvals-rows";
import { mcpSandboxOf } from "../../lib/api/run-mcp";
import { MCP_ROW } from "./copy/run-detail/mcp-servers";
import { deriveBanner, deriveTitle } from "../screens/approvals";

const POLL_MS = 2000;

// A pending deny, carrying the scope the caret menu picked (or "run", the
// bare Deny button's default — today's behavior). Deny always confirms
// regardless of scope, so picking a scope from the menu
// opens this same dialog rather than deciding immediately — unlike Approve,
// where a non-default scope decides on the spot (see decide() below).
interface DenyTarget {
  request: ApprovalRequest;
  scope: ApprovalScope;
  until?: string;
}

// The proxy's hold (ResolveWait, internal/egress/proxy/approvals.go) parks a
// wait_for_review connection for defaultHoldTimeout (30s) and then fails the
// request closed — the approval row itself stays PENDING for up to 24h
// (approvalExpiryAfter), so nothing server-side flips the mode once the real
// hold has already timed out.
// ponytail: hardcoded mirror of the server DEFAULT, not a config read — a
// policy's first_use_hold_seconds CAN override it (configureHold), so under
// a longer hold this chip stops flagging at 30s; wire the policy value
// through if anyone ships a policy that sets it.

// Two rows, then the overflow link — the strip sits UNDER the terminal it
// belongs to and must never grow past it. A fifth held row pushing the session
// off the screen is the strip defeating the surface it exists to serve.
const STRIP_ROWS = 2;

// The strip's own precedence, read from the ONE rank table the board's glyph
// reads (run-state-glyph.tsx): a held request — the sandbox is parked on this
// decision right now — is "permission" and outranks a passive pending, which is
// "monitoring". With only two rows shown at a time, the held row must never be
// the one behind "Show all".
function rowRank(a: ApprovalRequest): number {
  return attentionRank(isHeld(a) ? "permission" : "monitoring");
}

export function LiveApprovals({
  runId,
  reasonApprove = "approved live",
  reasonDeny = "rejected live",
  idleHint = "Watching for off-policy egress and held tool calls — anything this run tries that isn't allow-listed surfaces here to approve or deny, live.",
  // Whether THIS run resolves to an onboarded workspace — Always persists
  // there, so it's greyed out without one. Default false so a caller that
  // forgets to pass it shows the option disabled rather than offering a click
  // the server 400s. Every production mount passes it explicitly.
  hasWorkspace = false,
  // S10 round 2 (F2/F3) — the run this strip is mounted on, so an Azure
  // DevOps escalation card can tell its own owner from anyone else. All FOUR
  // real production mounts (run-detail.tsx; demo-runner.tsx; workspace-
  // detail/record-pane.tsx TWICE) pass it explicitly — run-detail.tsx passes
  // its real, already-loaded RunDetail; the other three pass `null` on
  // purpose (see each call site's own comment: none has a real AgentRun in
  // hand, or an ADO row is not expected there at all). Defaults to null, not
  // undefined: this
  // component's own test suite mounts it dozens of times with no ADO row in
  // play, and `null` reads as "no run known" (AdoCapabilityCard treats it
  // exactly like a run it couldn't read: a security operator still decides;
  // anyone else sees the honest "couldn't load this run" state) rather than
  // `undefined`'s "still loading" — a default that would only ever LOOK
  // finished once, and every test mount is exactly that "never resolves"
  // shape if it defaulted to undefined instead.
  run = null,
  // M-7 (admin-member-modes-design.md §4.6): the admin monitor's own mount
  // (run-detail.tsx) passes true. The demo runner is a user act (D5). Record
  // (record-pane.tsx) is an Admin-view sandbox (QM-10) and still passes
  // nothing: its door moves with its dependency line and switch link in M-6
  // (#637).
  adminView = false,
  carryCredentialKinds,
  // The run page's walls refusals (useRefusedApprovals) and where a new one goes. The page holds them above its tabs,
  // so they outlast this strip when the Overview tab unmounts it, and its Approvals tab reads the same ones.
  wallsHeld,
  onWallsRefusal,
}: {
  runId: string;
  reasonApprove?: string;
  reasonDeny?: string;
  idleHint?: string;
  hasWorkspace?: boolean;
  run?: AdoCardRun | null;
  adminView?: boolean;
  // Credential kinds this strip carries beyond what stripCarries admits. Only the demo card sets it, to show its
  // git_pat approval; the run page leaves it unset, so stripCarries alone decides there. A row admitted this way
  // shows the /approvals what and blast lines under its title.
  carryCredentialKinds?: readonly string[];
  wallsHeld?: ReadonlySet<string>;
  onWallsRefusal?: (id: string, e: unknown) => void;
}) {
  const { status: setupStatus } = useShellSetupStatus();
  // Decides here go straight to the API with no ReasonDialog stop, so this is
  // the one gate for all FOUR mount sites (run detail, demo screen, and
  // record-pane.tsx's two) — see approvals.tsx's ApprovalCard for the
  // queue-screen equivalent.
  //
  // useSecurityOperator, not useOperator (0.7 §B): authorizeUserDecision
  // early-returns for isSecurityOperator (approvals.go:392) and
  // decision_scope=always is its lockstep pair (approvals.go:604), so the
  // security tier decides any kind, on any run, at any scope.
  const securityOperator = useSecurityOperator();
  // The signed-in viewer's own subject — see the `run` prop's doc above for
  // why the ADO card needs both.
  const principal = usePrincipal();
  // Only a tool or MCP call on a run with two or more agents says which one asked; plain network
  // egress has no per-harness credential, so an egress row never names an agent.
  const agentName = useAgentName();
  const agentCount = run?.agents?.length ?? 0;
  const asker = (a: ApprovalRequest): string | undefined => {
    const harness = a.requested_scope?.harness;
    return a.kind === "tool_call" && agentCount >= 2 && typeof harness === "string" && harness ? harness : undefined;
  };
  const [pending, setPending] = React.useState<ApprovalRequest[]>([]);
  const cardAction = React.useRef(new Map<string, "approve" | "deny">());
  const [cardBusy, setCardBusy] = React.useState<ReadonlyMap<string, "approve" | "deny">>(new Map());
  // Which of a card row's two actions is in flight, per row (#458): the ADO card's split Approve/Deny needs the
  // distinction, and two cards deciding at once each keep their own. See AdoCapabilityCard's own `busy` doc.
  // A misclick on Deny (any scope) can't silently poison a host the operator
  // meant to keep — a confirm stop, mirroring DeleteConfirmDialog's pattern.
  // Approve's DEFAULT scope stays a single click: it is the low-risk,
  // correctable direction (a wrongly-approved request is still visible in the
  // audit log) — but Approve's non-default scopes (picked from the caret)
  // decide immediately too, same reasoning, one click either way.
  const [denyTarget, setDenyTarget] = React.useState<DenyTarget | null>(null);
  // Rows with a decision outstanding: the ref is what a send checks; the state mirrors it so each row renders its own.
  const inFlight = React.useRef(new Set<string>());
  const [busyRows, setBusyRows] = React.useState<ReadonlySet<string>>(new Set());
  // Rulebook §7: `disabled` already follows `busy` immediately per-row below
  // (`busyRows.has(a.id)`) — only the spinner needs deferring, so only showSpinner
  // is read from the hook.
  const { showSpinner: decidingSpinner } = useDeferredBusy(cardBusy.size > 0 || busyRows.size > 0);
  // A failed poll must not fall silently back to the last
  // snapshot, which for an empty snapshot would render the SAME affirmative
  // "Watching for…" idle text as a confirmed-empty poll — the one state where
  // silence is indistinguishable from "nothing pending." Tracked separately
  // from `pending` so a transient failure doesn't clear rows already shown.
  const [pollError, setPollError] = React.useState(false);
  // The strip caps at STRIP_ROWS; this is the operator asking for the rest.
  const [showAll, setShowAll] = React.useState(false);
  // A REF, not `pending`: refresh is a usePoll callback, and putting state in
  // its dependency list would rebuild the poll on every tick that changed a row.
  const lastReauthIDs = React.useRef<string[]>([]);

  // The newest approvals answer received, kept apart from the rendered rows so a decision can be checked against the
  // latest cap before React has rendered it. Each refresh takes a number when it starts, and its result (the rows, the
  // deny-target filter, the poll warning, lifted refusals and the re-auth history; for a failed read, the warning only)
  // lands only when its number is above the last one that landed, so an older late result never undoes a newer one.
  // A click whose handler runs before the answer has returned is covered by the server's own check only.
  const latestRows = React.useRef<ApprovalRequest[]>([]);
  const refreshSeq = React.useRef(0);
  const landedSeq = React.useRef(0);
  // Refused rows, id → the number of the newest read started at the refusal (only an answer to a later read may lift
  // it). The ref is what a send checks, written before the in-flight id clears; the state mirrors it for the render.
  const refusedAt = React.useRef(new Map<string, number>());
  const [adminOnly, setAdminOnly] = React.useState<ReadonlyMap<string, number>>(new Map());
  // Rows whose approve a walls layer refused: Approve stays off and Deny on, as for a row the list marks walls_block.
  // No read lifts it, since a layer the list could not read leaves the row unmarked while the approve still refuses.
  // Ref and state as above. On the run page, the page's copy (wallsHeld) outlasts this one across a tab switch.
  const wallsRefusedIds = React.useRef(new Set<string>());
  const [wallsRefused, setWallsRefused] = React.useState<ReadonlySet<string>>(new Set());
  // Refused rows whose refusal was not_a_decider (a unit's deciders rule leaves the viewer out), kept apart from the
  // others so the strip does not say the admin role is missing. Lifted with the refusal.
  const decidersRefusedIds = React.useRef(new Set<string>());
  const [decidersRefused, setDecidersRefused] = React.useState<ReadonlySet<string>>(new Set());
  const noteRefusal = (id: string, e: unknown) => {
    if (!(e instanceof HttpError) || e.status !== 403) return;
    // not_a_decider: the unit's deciders rule leaves this viewer out, which the list's `decidable` may not yet say.
    if (e.reason === "capability_egress_host" || e.reason === "not_a_decider") {
      refusedAt.current.set(id, refreshSeq.current);
      setAdminOnly(new Map(refusedAt.current));
      if (e.reason === "not_a_decider") decidersRefusedIds.current.add(id);
      else decidersRefusedIds.current.delete(id);
      setDecidersRefused(new Set(decidersRefusedIds.current));
    } else if (WALLS_REFUSAL_LAYER.has(e.reason)) {
      wallsRefusedIds.current.add(id);
      setWallsRefused(new Set(wallsRefusedIds.current));
      onWallsRefusal?.(id, e);
    }
  };
  const capOf = rowCap;
  const latestCap = (id: string): ApprovalScope | undefined => {
    const r = latestRows.current.find((x) => x.id === id);
    return r && capOf(r);
  };

  const refresh = React.useCallback(async (): Promise<ApprovalRequest[] | null> => {
    const seq = ++refreshSeq.current;
    let all: ApprovalRequest[];
    try {
      // Scoped SERVER-side (?run_id=): the un-scoped PENDING list is capped at
      // LIST_LIMIT over a requested_at DESC read, so filtering it here would
      // lose this run's holds behind a busy fleet — approvals.ts's
      // listApprovals comment and internal/api/approvals.go:56-61.
      all = await api.listApprovals("PENDING", runId);
    } catch {
      // A failed read is a result too: it sets the warning only when no newer read has landed, and keeps the rows shown.
      // Transient poll error — keep the last pending snapshot, but flag it so the idle render doesn't claim a
      // confirmed-empty poll.
      if (seq > landedSeq.current) {
        landedSeq.current = seq;
        setPollError(true);
      }
      return null;
    }
    // run_id is a belt-and-braces no-op now that the fetch above carries ?run_id=; it stays so a backend that
    // ignored the predicate cannot surface another run's holds on this run's strip.
    const rows = all.filter(
      (a) =>
        a.run_id === runId &&
        (stripCarries(a) ||
          (a.kind === "credential" && !!carryCredentialKinds?.includes(credentialKind(a.requested_scope)))),
    );
    // An answer older than the last one landed changes nothing: not the rows, the warning, a refusal or the re-auth history.
    if (seq <= landedSeq.current) return null;
    landedSeq.current = seq;
    latestRows.current = rows;
    // A deny confirmation for a request that is no longer pending (decided elsewhere, expired, run ended) must
    // not wait to reopen for it when the next row arrives.
    setDenyTarget((t) => (t && all.some((a) => a.id === t.request.id) ? t : null));
    setPending(rows);
    setPollError(false);
    // A refused row that a read started after the refusal stamps decidable is live again; the server still checks the click.
    let lifted = false;
    for (const r of rows) {
      const at = refusedAt.current.get(r.id);
      if (r.decidable === true && at !== undefined && at < seq) {
        refusedAt.current.delete(r.id);
        decidersRefusedIds.current.delete(r.id);
        lifted = true;
      }
    }
    if (lifted) {
      setAdminOnly(new Map(refusedAt.current));
      setDecidersRefused(new Set(decidersRefusedIds.current));
    }
    // egress_domain + tool_call: both park the run live, so both belong on the
    // surface the human is already watching. tool_call gained its first
    // producer with the toolgate (a `hold` run raises one per mutating tool
    // call) and this strip is that run's primary decision surface.
    //
    // credential is admitted by stripCarries only for an api_key mint: unlike a
    // dispatch-time grant, it is raised mid-run, over the broker's own mint
    // route — the same decision-visible-where-it-happens principle the
    // egress/tool_call rows already follow, so it belongs on this strip too.
    // git_pat/ssh_key credential approvals stay OUT of stripCarries: those mounts also occur on run-detail and
    // twice in record-pane, where a mid-run mint's blast-radius banner (the
    // git_pat "the agent's process can read this" nuance, the resident-key
    // TTL) is the whole point of deciding it — a bare one-click host row
    // there would be a regression. The run page's decision bar carries those
    // (stripCarries is false for them) and opens the Approvals tab's
    // kind-aware card. The demo card opts git_pat in through carryCredentialKinds, and with the blast line
    // shown, which is what this comment guards.
    // The one "it worked" moment for a re-auth row. The row simply VANISHES
    // from the PENDING list on the next 4s poll — whether the person signed
    // in, the run ended, or the 24h sweeper aged it out — so without this the
    // person who just completed a device flow sees nothing at all.
    //
    // It says "Signed in" and nothing more:
    // APPROVED proves the sign-in landed and proves nothing about the run —
    // the hold may have timed out first, the SDK may have disconnected, or
    // the final resolve may have refused a roster drift. A "the run is
    // continuing" here would be a claim on evidence the console does not have.
    //
    // Only APPROVED toasts: a CANCELLED row (the run ended) or an EXPIRED one
    // is not a success, and the cockpit already says the run ended.
    const vanishedReauth = lastReauthIDs.current.filter((id) => !all.some((a) => a.id === id));
    lastReauthIDs.current = all.filter((a) => a.kind === "credential_reauth").map((a) => a.id);
    if (vanishedReauth.length > 0) {
      try {
        const approved = await api.listApprovals("APPROVED", runId);
        if (approved.some((a) => vanishedReauth.includes(a.id))) {
          toast.success(REAUTH_SIGNED_IN_TOAST);
        }
      } catch {
        // A failed read is not a reason to claim anything happened.
      }
    }
    return rows;
  }, [runId, carryCredentialKinds]);

  // usePoll drives the BACKGROUND refreshes only; the initial load is ours.
  React.useEffect(() => {
    void refresh();
  }, [refresh]);
  usePoll(refresh, POLL_MS, false);

  // scope defaults to "run" — the bare-click behavior, unchanged from before
  // this feature. decisionArgs omits the trailing options arg entirely for
  // "run" so this stays a literal 2-argument api call for the default path
  // (vitest's toHaveBeenCalledWith matches arity exactly).
  //
  // A NON-ADO tool_call row can only ever take that default path: decide
  // rule 4 (approvals.go) 400s ANY explicit decision_scope on a non-egress,
  // non-ADO approval, so the caret is not rendered for those rows and
  // nothing can hand one in. An Azure DevOps escalation (S10) is the ONE
  // tool_call exception — adoDecisionRule accepts once/run — and it never
  // reaches this function: isAdoCapabilityRequest/isAdoConsentRequest rows
  // render <AdoCapabilityCard> below instead, which calls decideAdo (its own
  // function, right after this one) — NOT decide() — because decisionArgs'
  // omit-for-"run" convention would collide with adoDecisionRule's own
  // different bodyless default; see decideAdo's doc.
  // The server's per-row `decidable` (egress_host grant applied) leads; role+kind is only the guess for an
  // unstamped row. A 403 capability_egress_host still turns that row off, for a grant withdrawn since the list.
  const unreadableOff = rulesUnreadableOff;
  const canDecide = (a: ApprovalRequest) => (a.decidable ?? canDecideApproval(securityOperator, a.kind, a)) && !adminOnly.has(a.id) && !unreadableOff(a);
  // The server sends decidable=false on a row whose policy changed, whoever the viewer is, so on such a row the flag says
  // nothing about the viewer's role. The card is drawn as for anyone who could decide it, its controls inert under the
  // banner, and says nothing about roles; only a refusal this strip has seen (adminOnly) turns the controls off.
  const canDecideCard = (a: ApprovalRequest) => (policyStale(a) ? !adminOnly.has(a.id) : canDecide(a));
  // Checked at the moment of sending: the newest answer's row, the refusal map and the outstanding decisions, not the last render.
  const actableNow = (id: string, approve: boolean): boolean => {
    const r = latestRows.current.find((x) => x.id === id);
    if (!r || refusedAt.current.has(id) || inFlight.current.has(id) || (approve && (r.walls_block || wallsRefusedIds.current.has(id) || wallsHeld?.has(id)))) return false;
    return !policyStale(r) && !unreadableOff(r) && (r.decidable ?? canDecideApproval(securityOperator, r.kind, r));
  };
  // The cards' own controls (Azure DevOps, push, host call): off for a refusal this strip has seen, or a row the newest list
  // marks undecidable (a row whose policy changed is marked for everyone, so it is judged by refusals alone).
  const cardOff = (a: ApprovalRequest) => adminOnly.has(a.id) || unreadableOff(a) || (a.decidable === false && !policyStale(a));
  // Checked at the moment of sending, as actableNow is, for the cards' decide path: no second send while one is out, and
  // none for a row whose policy changed.
  const cardActableNow = (id: string): boolean => {
    const r = latestRows.current.find((x) => x.id === id);
    return !!r && !refusedAt.current.has(id) && !inFlight.current.has(id) && !policyStale(r) && !unreadableOff(r) && r.decidable !== false;
  };
  // scope is undefined for the bare Approve, which sends no scope and leaves the choice to the server.
  const decide = async (a: ApprovalRequest, approve: boolean, scope?: ApprovalScope, until?: string) => {
    // Checked at the moment of sending, not from the last render: a stale menu, a same-turn pick or a second click sends nothing.
    if (!actableNow(a.id, approve)) return;
    // The order drawn now, before anything is awaited: where focus goes next is read from it.
    const order = orderIds.current.slice();
    // A chosen scope (an explicit This run too) is checked against the newest cap received: above it, nothing is sent.
    if (scope !== undefined && a.kind === "egress_domain" && aboveCap(scope, latestCap(a.id))) return;
    const seq = begin();
    inFlight.current.add(a.id);
    setBusyRows(new Set(inFlight.current));
    try {
      const args = decisionArgs(scope ?? "run", until);
      if (approve) {
        // The SERVER writes the durable echo: approving a verify session's
        // egress request lands the host as an egress: requirement row in that
        // workspace's contract at the decide() chokepoint. No client-side
        // second write — the old onApproveHost callback wrote the legacy
        // approved_egress lane on top of it, two truths behind one click.
        await api.approve(a.id, reasonApprove, ...args);
      } else {
        await api.deny(a.id, reasonDeny, ...args);
      }
      await refresh();
      decided(a.id, order, seq);
      toast.success(approve ? APPROVALS.TOAST_APPROVED : APPROVALS.TOAST_DENIED);
    } catch (e) {
      noteRefusal(a.id, e);
      const description = (await afterScopeRefusal(e, a.id, refresh)) ?? getErrorMessage(e);
      if (isApprovalPolicyChanged(e)) toast.error(APPROVAL_POLICY.TOAST_CHANGED);
      else toast.error(approve ? APPROVALS.TOAST_APPROVE_FAILED : APPROVALS.TOAST_DENY_FAILED, { description });
      // Someone else decided it first, or the server closed it for a changed policy: the row is stale, so the list is
      // read at once, with the row busy until it answers.
      if (isAlreadyDecided(e) || isApprovalPolicyChanged(e)) await refresh();
    } finally {
      inFlight.current.delete(a.id);
      end(seq);
      setBusyRows(new Set(inFlight.current));
    }
  };

  // decideAdo — the ADO capability card's own decide path (S10), used
  // instead of decide() above for exactly the reason its comment gives: this
  // card ALWAYS sends an explicit decision_scope (adoDecisionArgs in
  // ado-capability-card.tsx), never decisionArgs()'s omit-for-"run" shape.
  const decideAdo = async (a: ApprovalRequest, approve: boolean, opts: [] | [DecisionOptions]) => {
    const newest = latestRows.current.find((x) => x.id === a.id);
    if (!cardActableNow(a.id) || sendBlocked(newest, opts[0]?.scope)) return;
    // A held kubectl write is approved only while the newest row still shows its exact body; a deny needs no body.
    if (approve && isKubeCallRequest(a) && kubeApproveBlocked(newest, a.requested_scope.call_sha256)) return void (newest && toast.error(KUBE_CALL_CARD.NO_TEXT));
    const order = orderIds.current.slice();
    const seq = begin();
    inFlight.current.add(a.id);
    cardAction.current.set(a.id, approve ? "approve" : "deny");
    setCardBusy(new Map(cardAction.current));
    try {
      if (approve) await api.approve(a.id, reasonApprove, ...opts);
      else await api.deny(a.id, reasonDeny, ...opts);
      await refresh();
      decided(a.id, order, seq);
      toast.success(approve ? APPROVALS.TOAST_APPROVED : APPROVALS.TOAST_DENIED);
    } catch (e) {
      noteRefusal(a.id, e);
      const description = (await afterScopeRefusal(e, a.id, refresh)) ?? getErrorMessage(e);
      if (isApprovalPolicyChanged(e)) toast.error(APPROVAL_POLICY.TOAST_CHANGED);
      else toast.error(approve ? APPROVALS.TOAST_APPROVE_FAILED : APPROVALS.TOAST_DENY_FAILED, { description });
      if (isAlreadyDecided(e) || isApprovalPolicyChanged(e)) await refresh();
    } finally {
      inFlight.current.delete(a.id);
      end(seq);
      cardAction.current.delete(a.id);
      setCardBusy(new Map(cardAction.current));
    }
  };

  // decidePush — the push_content card's own decide path (#181), used
  // instead of decide() above for the opposite reason decideAdo is: this kind
  // takes NO decision_scope at all (decide's rule 4 refuses one on
  // push_content — approvals_push.go), so it cannot go through
  // decisionArgs()'s omit-for-"run" convention either — that convention still
  // sends a body, just an empty options list; this card never builds one.
  const decidePush = (a: ApprovalRequest, approve: boolean) => decideAdo(a, approve, []);

  // The dialog's row as the newest poll has it: off once it is marked and the server has not said this viewer may decide.
  const denyOff = !!denyTarget && unreadableOff(pending.find((x) => x.id === denyTarget.request.id) ?? denyTarget.request);
  const confirmDeny = async () => {
    if (!denyTarget) return;
    // The cap may have tightened since the dialog opened: narrow to Once and show its text before anything is sent.
    if (denyTarget.request.kind === "egress_domain" && aboveCap(denyTarget.scope, latestCap(denyTarget.request.id))) {
      setDenyTarget((t) => t && { ...t, scope: "once", until: undefined });
      return;
    }
    // The newest row has lost its server yes under unreadable rules: the dialog stays open and says why.
    const newest = latestRows.current.find((x) => x.id === denyTarget.request.id);
    if (newest && unreadableOff(newest)) {
      toast.error(RULES_UNREADABLE.RETRY_ONLY);
      return;
    }
    await decide(denyTarget.request, false, denyTarget.scope, denyTarget.until);
    setDenyTarget(null);
  };

  // Where focus goes when a menu, a decided row or the Deny confirmation takes it away: see live-approvals-focus.tsx.
  const { headingEl, quietEl, orderIds, rowRef, menuLost, begin, end, decided, denyOpener, denyCaretEls, denyClosed } = useStripFocus(pending);

  if (pending.length === 0) {
    if (pollError) {
      return (
        <p
          ref={quietEl}
          tabIndex={-1}
          className="text-meta text-warning outline-none focus-visible:ring-ring focus-visible:ring-[3px]"
          data-testid="live-approvals-poll-error"
        >
          Couldn't check for pending approvals — retrying…
        </p>
      );
    }
    return (
      <p
        ref={quietEl}
        tabIndex={-1}
        className="text-meta text-muted-foreground outline-none focus-visible:ring-ring focus-visible:ring-[3px]"
        data-testid="live-approvals-idle"
      >
        {idleHint}
      </p>
    );
  }

  // Highest attention first (rowRank), then the API's own order — Array.sort is
  // stable, so equally-ranked rows keep the order the server sent.
  const ordered = [...pending].sort((a, b) => rowRank(a) - rowRank(b));
  const shown = showAll ? ordered : ordered.slice(0, STRIP_ROWS);
  orderIds.current = ordered.map((a) => a.id);
  const hiddenCount = ordered.length - shown.length;

  const anyHeld = pending.some(isHeld);
  // Never claim "egress" over a set that holds a tool call, and never claim
  // "held" over one nothing is waiting on.
  // Three sentences that are false for a re-auth row (UX round B2):
  // "approve to let it through" names a decision nobody makes for this kind;
  // when every pending row is one, the heading names the need instead.
  //
  // S10 round 2 (F3): credential_reauth is not ONE kind of need — an Azure
  // DevOps consent row (isAdoConsentRequest) is a DIFFERENT provider from a
  // mid-run AWS sign-in, and REAUTH_HEADING says "AWS" outright. Both are
  // split out of the generic reauth bucket so neither claims the other's
  // provider; a MIXED set (both present, or reauth alongside something else)
  // falls through to the generic "waiting on you" heading rather than assert
  // either provider by name.
  const isOidcHold = (a: ApprovalRequest) => a.kind === "credential_reauth" && a.requested_scope?.lane === OIDC_HOLD_LANE;
  const allOidcReauth = pending.length > 0 && pending.every(isOidcHold);
  const allAwsReauth =
    pending.length > 0 && pending.every((a) => a.kind === "credential_reauth" && !isAdoConsentRequest(a) && !isOidcHold(a));
  const allAdoConsent = pending.length > 0 && pending.every((a) => isAdoConsentRequest(a));
  // The heading names the provider only when every held request is for the same one; two providers read as unnamed.
  const holdUIDs = new Set(pending.map((a) => String(a.requested_scope?.provider_id ?? "")));
  const oidcName =
    allOidcReauth && holdUIDs.size === 1
      ? setupStatus?.model_providers?.find((p) => p.sign_in === "oidc" && p.uid === [...holdUIDs][0])
      : undefined;
  const heading = allAwsReauth
    ? REAUTH_HEADING
    : allOidcReauth
      ? OIDC_SIGN_IN.APPROVAL_HEADING(oidcName ? oidcName.name || oidcName.id : OIDC_SIGN_IN.APPROVAL_UNNAMED)
      : allAdoConsent
      ? ADO.STRIP_HEADING_CONSENT
      : anyHeld
        ? "Sandbox is waiting — approve to let it through"
        : pending.every((a) => a.kind === "egress_domain")
          ? "Approval needed — off-policy egress"
          : "Approval needed — the agent is waiting on you";

  return (
    <div
      className="space-y-1.5 rounded-lg border border-warning/40 bg-warning-subtle p-2.5"
      data-testid="live-approvals"
    >
      <div
        ref={headingEl}
        tabIndex={-1}
        className="flex items-center gap-2 outline-none focus-visible:ring-ring focus-visible:ring-[3px]"
      >
        {allOidcReauth && <AlertTriangle className="size-4 shrink-0 text-warning" aria-hidden="true" />}
        <SectionLabel>{heading}</SectionLabel>
        {/* Named once for the whole panel, not per row — but only when it's
            actually true: F-12 fixed the row-level gate below to follow
            canDecideApproval (a member CAN decide their own run's
            egress_domain rows), so this hint must not claim "admin only"
            over a strip the viewer can, in fact, act on. Inlined rather than
            OperatorOnlyHint (primitives.tsx): the gate here is
            isSecurityOperator, not isOperator — X3-F6. */}
        {(() => {
          // A refusal that named the deciders rule is not a missing role, so it gets its own line.
          const byRole = (a: ApprovalRequest) => !decidersRefused.has(a.id) && !canDecide(a);
          const roleOff = !securityOperator && pending.some(
            // The re-auth kind is EXCLUDED: "requires the admin role" is false
            // of a row the admin cannot decide either (canDecideApproval is
            // false for it on every tier), and the person it is addressed to is
            // the one who can fix it. Every ADO escalation is ALSO excluded
            // (round-2 F2/N4) — this component's own fetch is ownership-gated
            // server-side at all four of its mount sites (the same
            // `ownershipScopedList` trust the card itself is given below), so
            // a row reaching `pending` at all already proves this viewer may
            // decide it — with or without a `run` object in hand. Without
            // this, a run's own owner read "requires the admin role" on a row
            // their own card lets them decide, on the very same strip.
            (a) => a.kind !== "credential_reauth" && !policyStale(a) && byRole(a) && !isAdoCapabilityRequest(a),
          );
          const decidersOff = !roleOff && pending.some((a) => decidersRefused.has(a.id));
          return (
            (roleOff || decidersOff) && (
              <span className="ml-auto text-meta font-normal normal-case text-muted-foreground">
                {roleOff ? SECURITY_ONLY_REASON : DECIDERS_INBOX.NOT_ONE_OF_DECIDERS}
              </span>
            )
          );
        })()}
      </div>
      {shown.map((a) => {
        // S10 — an Azure DevOps escalation (or its Entra-consent chain) gets
        // the FULL card, not the strip's usual one-liner: it needs fields
        // (repository, ref class, the composed command) and its own Once/
        // This-run scope control the strip's plain row can't show. `run` and
        // `principal` are this component's own props/hook (see the `run`
        // prop's doc) — round 1 hardcoded `operator` to true here on the
        // (wrong, see F2/F12) assumption every mount site gates on
        // ownsRunOrAdmin the way run-detail.tsx's GET /runs/{id} does; two of
        // this component's four real mounts (record-pane.tsx) do not. N1
        // (round 2): `pending` (this component's own state) is already
        // PENDING-only (refresh() fetches listApprovals("PENDING", runId)),
        // but the check is explicit here too — same reasoning as
        // approvals.tsx's ApprovalCard.
        if ((isAdoCapabilityRequest(a) || isAdoConsentRequest(a)) && a.state === "PENDING") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
            <PolicyGate item={a}>
            <AdoCapabilityCard
              item={a}
              securityOperator={securityOperator}
              viewerPrincipal={principal}
              run={run}
              // N4 (round 2): this component's own fetch (listApprovals(state,
              // runId)) is ownership-gated server-side at every one of its
              // four mount sites — a row reaching `pending` at all already
              // proves this viewer may decide it, `run` or no `run`. See the
              // card's own doc for what this does and does not change.
              ownershipScopedList
              decideOff={cardOff(a)}
              busy={cardBusy.get(a.id) ?? null}
              onApprove={(opts: [DecisionOptions]) => decideAdo(a, true, opts)}
              onDeny={(opts: [DecisionOptions]) => decideAdo(a, false, opts)}
            />
            </PolicyGate>
            </CardShell>
          );
        }
        // #181 — a held push gets its own card too, the same reason the ADO
        // escalation does above: it needs fields the strip's plain row can't
        // show. `run` is `AdoCardRun | null`, a strict superset of the card's
        // own `PushCardRun` (state, and interactive when it has one) — structurally assignable as-is.
        if (isPushContentRequest(a) && a.state === "PENDING") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
            <PolicyGate item={a}>
            <PushContentCard
              item={a}
              securityOperator={securityOperator}
              // The server's own yes leads for a viewer without the role; an older server sends none, and the role decides.
              listed={a.decidable === true}
              run={run}
              decideOff={cardOff(a)}
              busy={cardBusy.get(a.id) ?? null}
              onApprove={() => decidePush(a, true)}
              onDeny={() => decidePush(a, false)}
            />
            </PolicyGate>
            </CardShell>
          );
        }
        // One held kubectl write: its own card, which shows the exact body and keeps Approve off when the server sent none
        // (the strip's plain row shows only the method and namespace).
        if (isKubeCallRequest(a) && a.state === "PENDING") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
            <PolicyGate item={a}>
            <KubeCallCard
              item={a}
              canDecide={canDecideCard(a)}
              run={run}
              busy={cardBusy.get(a.id) ?? null}
              onApprove={() => decidePush(a, true)}
              onDeny={() => decidePush(a, false)}
            />
            </PolicyGate>
            </CardShell>
          );
        }
        // One MCP call: its own card, which shows the exact arguments (the strip's plain row has no room for them).
        if (isMCPCallRequest(a) && a.state === "PENDING") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
            <PolicyGate item={a}>
            <McpCallCard
              item={a}
              canDecide={canDecideCard(a)}
              rulesRefused={decidersRefused.has(a.id)}
              run={run}
              busy={cardBusy.get(a.id) ?? null}
              onApprove={() => decidePush(a, true)}
              onDeny={() => decidePush(a, false)}
            />
            </PolicyGate>
            </CardShell>
          );
        }
        // One held request to a rule-held host: its own card, which shows the whole host, method and path and says the
        // approval lasts the run (the strip's plain row clips a long title and offers a bare Approve).
        if (isHostCallRequest(a) && a.state === "PENDING") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
            <HostCallCard
              item={a}
              canDecide={canDecideCard(a)}
              rulesRefused={decidersRefused.has(a.id)}
              run={run}
              busy={cardBusy.get(a.id) ?? null}
              onApprove={(scope) => decideAdo(a, true, scope ? [{ scope }] : [])}
              onDeny={(scope) => decideAdo(a, false, scope ? [{ scope }] : [])}
            />
            </CardShell>
          );
        }
        const label = rowLabel(a);
        const title = deriveTitle(a.kind, a.requested_scope ?? {});
        const held = isHeld(a);
        // A row stripCarries does not admit is here only because carryCredentialKinds named its kind.
        const banner = stripCarries(a) ? null : deriveBanner(a.kind, a.requested_scope ?? {});
        // Only egress decisions carry a scope (decide rule 4) — see decide().
        const scoped = a.kind === "egress_domain";
        const telemetry = scoped && isKnownTelemetryHost(label);
        // A hold raised by an MCP server's sandbox, not by the agent: it is named, and decided for the run at most.
        const mcpSandbox = scoped ? mcpSandboxOf(a.requested_scope) : "";
        if (a.kind === "credential_reauth") {
          return (
            <CardShell key={a.id} shellRef={rowRef(a.id)}>
              <ReauthRow request={a} adminView={adminView} runId={runId} />
            </CardShell>
          );
        }
        // One state per verb for the bare button and its caret, so a menu never offers what its button refuses.
        const walled = !!a.walls_block || wallsRefused.has(a.id) || !!wallsHeld?.has(a.id);
        // A row whose policy changed cannot be decided: the banner says so and both verbs go off.
        const stale = policyStale(a);
        const approveOff = !canDecide(a) || stale || walled || busyRows.has(a.id);
        const denyOff = !canDecide(a) || stale || busyRows.has(a.id);
        return (
          <div
            key={a.id}
            ref={rowRef(a.id)}
            tabIndex={-1}
            className="flex flex-wrap items-center gap-2 outline-none focus-visible:ring-ring focus-visible:ring-[3px]"
            data-testid="live-approval-row"
          >
            {held ? (
              <Clock className="size-3.5 shrink-0 text-warning" aria-label="request held live" />
            ) : (
              <ShieldAlert className="size-3.5 shrink-0 text-warning" />
            )}
            {/* #2912: under 640px the title takes its own line, whole, and the verdict controls sit under it at the right. */}
            <span className="flex min-w-0 flex-1 items-baseline gap-2 max-sm:basis-full">
              {/* #3030: the Approvals screen's own title (deriveTitle), so a request reads the same on the card and the strip. */}
              <span className="min-w-0 text-sm text-foreground sm:truncate" title={title}>
                {clip(title)}
              </span>
              {asker(a) && <span className="text-xs text-muted-foreground">{APPROVAL_ASKED.STRIP(agentName(asker(a)!))}</span>}
              {mcpSandbox && <span className="text-xs text-muted-foreground">{MCP_ROW.source(mcpSandbox)}</span>}
            </span>
            <div className="flex items-center gap-2 max-sm:ml-auto">
            {mcpSandbox && (
              <Chip tone="neutral" className="h-5 shrink-0 px-1.5">
                {MCP_ROW.chip(mcpSandbox)}
              </Chip>
            )}
            {telemetry && (
              <Chip tone="neutral" className="h-5 shrink-0 px-1.5" title={TELEMETRY_TAG.title}>
                {TELEMETRY_TAG.label}
              </Chip>
            )}
            {held && <span className="text-meta uppercase tracking-wide text-warning">waiting</span>}
            {/* Split button: the bare click is "This run" (scope's default,
                unchanged from before this feature existed) — the caret opens
                the other three. Console page confirm buttons stay named
                exactly "Approve"/"Deny" for e2e; this caret's own accessible
                name must never contain "approve" (an unanchored /approve/i
                query in the suite would then match two buttons). */}
            {/* F-12: align with server truth (authorizeUserDecision,
                internal/api/approvals.go) instead of a blanket !operator —
                canDecideApproval mirrors decide() exactly: a member may
                decide an egress_domain approval (this strip only ever shows
                rows on runs the viewer owns — see canDecideApproval's own
                doc), credential and tool_call stay admin-only regardless. */}
            <Button
              size="sm"
              variant="info"
              // Squared on the right only when the scope caret is drawn next to it.
              className={scoped && !walled ? "h-7 rounded-r-none border-r-0" : "h-7"}
              disabled={approveOff}
              // A row marked as unreadable promises one request, so it sends Once itself: an unset scope reads as the run if the
              // rules were read again between this render and the send.
              onClick={() => decide(a, true, scoped && a.rules_unreadable ? "once" : undefined)}
            >
              {busyRows.has(a.id) && decidingSpinner ? (
                <Loader2 className="size-3.5 animate-spin" />
              ) : (
                <Check className="size-3.5" />
              )}{" "}
              Approve
            </Button>
            {scoped && !walled && (
              <ScopeMenu
                verb="approve"
                hasWorkspace={hasWorkspace}
                securityOperator={securityOperator}
                hideAlways={!!mcpSandbox}
                maxScope={capOf(a)}
                rulesUnreadable={!!a.rules_unreadable}
                latestCap={() => latestCap(a.id)}
                triggerClassName="rounded-l-none"
                disabled={approveOff}
                onMenuLost={() => menuLost(a.id)}
                onPick={(scope, until) => decide(a, true, scope, until)}
              />
            )}
            <Button
              size="sm"
              variant="outline"
              className={scoped ? "h-7 ml-1 rounded-r-none border-r-0" : "h-7 ml-1"}
              disabled={denyOff}
              // A row capped below This run is denied for Once: Until would need an expiry the bare button has no picker for.
              onClick={(e) => {
                if (!actableNow(a.id, false)) return;
                denyOpener.current = { id: a.id, el: e.currentTarget };
                setDenyTarget({ request: a, scope: scoped && aboveCap("run", capOf(a)) ? "once" : "run" });
              }}
            >
              {busyRows.has(a.id) && decidingSpinner ? (
                <Loader2 className="size-3.5 animate-spin" />
              ) : (
                <X className="size-3.5" />
              )}{" "}
              Deny
            </Button>
            {scoped && (
              <ScopeMenu
                verb="deny"
                hasWorkspace={hasWorkspace}
                securityOperator={securityOperator}
                hideAlways={!!mcpSandbox}
                maxScope={capOf(a)}
                rulesUnreadable={!!a.rules_unreadable}
                latestCap={() => latestCap(a.id)}
                triggerClassName="rounded-l-none"
                disabled={denyOff}
                triggerRef={(el) => {
                  if (el) denyCaretEls.current.set(a.id, el);
                  else denyCaretEls.current.delete(a.id);
                }}
                onMenuLost={() => menuLost(a.id)}
                onPick={(scope, until) => {
                  if (!actableNow(a.id, false)) return;
                  denyOpener.current = { id: a.id, el: denyCaretEls.current.get(a.id) ?? null };
                  setDenyTarget({ request: a, scope, until });
                }}
              />
            )}
            </div>
            <PolicyStampLine item={a} className="basis-full pl-[22px]" />
            <PolicyChangedBanner item={a} className="basis-full" />
            {scoped && a.rules_unreadable && (
              <RulesUnreadableNotice className="basis-full pl-[22px]" note={approveOff ? undefined : RULES_UNREADABLE.DEFAULT_ONCE_NOTE} />
            )}
            {banner && (
              <div className="basis-full pl-[22px]" data-testid={`live-approval-banner-${a.id}`}>
                <div className="text-meta text-foreground">{banner.what}</div>
                <div className="text-meta text-muted-foreground">{banner.blast}</div>
              </div>
            )}
          </div>
        );
      })}
      {/* The board's own disclosure string, so a strip and a card cannot
          disagree about what "there are more" sounds like. --info, not the teal
          accent (CONSOLE-RULES §2: teal means "press this to act", and showing
          two more rows is not a decision). */}
      {(hiddenCount > 0 || showAll) && (
        <button
          type="button"
          onClick={() => setShowAll((v) => !v)}
          className="text-meta font-semibold text-info hover:underline"
          data-testid="live-approvals-show-all"
        >
          {showAll ? "Show fewer" : `Show all ${ordered.length}`}
        </button>
      )}
      <AlertDialog open={!!denyTarget} onOpenChange={(o) => !o && setDenyTarget(null)}>
        <AlertDialogContent
          onCloseAutoFocus={(e) => {
            e.preventDefault();
            denyClosed();
          }}
        >
          <AlertDialogHeader>
            <AlertDialogTitle>
              Deny <Mono>{denyTarget ? clip(rowLabel(denyTarget.request)) : ""}</Mono>?
            </AlertDialogTitle>
            {/* Scope-dependent — replaces a sentence that was
                false for two of the four scopes: `once` re-raises on the next
                attempt, and `always` outlives "the session" AND can be undone
                in the workspace's egress settings, neither of which "no undo
                and no re-raise" allowed for. */}
            <AlertDialogDescription>
              {/* denyDialogCopy is egress-shaped ("blocks this host…") and every
                  one of its four scopes is false for a tool hold, which has no
                  host and no scope at all: a deny refuses THIS call, the agent
                  is told no, and the run carries on. It is equally false for a
                  credential mint refusal — denying withholds the CREDENTIAL,
                  not the host; the allowlist (unaffected by this decision)
                  still governs what the run can reach. Two strings, two uses —
                  they stay here rather than in copy.ts, same as the tool_call
                  one below. */}
              {denyTarget?.request.kind === "tool_call"
                ? "Denying refuses this tool call. The agent is told no and carries on — its next one asks again."
                : denyTarget?.request.kind === "credential"
                  ? "Denying refuses this credential mint — the agent gets no key. The allowlist still governs what the run can reach; this decision doesn't touch it."
                  : denyDialogCopy(denyTarget?.scope ?? "run", { until: denyTarget?.until })}
              {denyOff && (
                <span className="mt-2 block" data-testid="deny-off-note">
                  {RULES_UNREADABLE.RETRY_ONLY}
                </span>
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              // A double-click (or a second
              // Enter while the first decide() was still in flight) could fire
              // confirmDeny() twice concurrently, same race the row buttons
              // already guard against via busyRows.
              disabled={denyOff || (!!denyTarget && busyRows.has(denyTarget.request.id))}
              onClick={(e) => {
                e.preventDefault();
                void confirmDeny();
              }}
              variant="destructive"
            >
              <X className="size-3.5" /> Deny
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
