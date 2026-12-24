/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// RUN DETAIL — the addressable lifecycle hub at /runs/:id. Rendered inside the
// AppShell outlet (main content only). Replaces the old slide-over Sheet. Tabs:
// Overview / Approvals / Policy / Audit / Recording, all driven by REAL data (getRun,
// getGrants, getEgress, listApprovals, listAudit, getRecording).
import * as React from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import {
  ArrowRight,
  FileText,
  LayoutDashboard,
  Logs,
  RotateCw,
  ScrollText,
  ShieldCheck,
  Sparkles,
  SquareTerminal,
} from "lucide-react";
import { toast } from "../../lib/account-toasts";
import {
  decisionArgs,
  isAdoConsentRequest,
  runHasWorkspace,
  type ApprovalRequest,
  type ApprovalScope,
  type AuditEvent,
  type DecisionOptions,
  type RunDetail,
  rulesUnreadableOff,
} from "../../lib/types";
import { ERASED_VALUE } from "../../lib/types";
import { isMacOSVM, isVMKind } from "../../lib/types/machine-kind";
import { runs as runsApi } from "../../lib/api/runs";
import { approvals as approvalsApi } from "../../lib/api/approvals";
import { mcpSandboxOf } from "../../lib/api/run-mcp";
import { canonicalAuditAction, exitCodeFromAudit, gatewayCallId } from "../../lib/api/audit";
import { HttpError, isAlreadyDecided, LIST_LIMIT, waitEnded } from "../../lib/api/core";
import { LAUNCH_INTENT_NOT_FOUND } from "../../lib/types/launch-intents";
import { appURL } from "../../lib/base-path";
import { useCopyToClipboard } from "../../lib/use-copy-to-clipboard";
import { absoluteTime, clockTime, getErrorMessage } from "../../lib/format";
import { awsSigningLine, describeAction, describeEvent, describeObject, hasNoCaller, inboundDetail, isInbound, showsOutcome } from "../../lib/audit-copy";
import { Button } from "../ui/button";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/tabs";
import { InboundOutcome, NoCaller } from "../wardyn/audit-inbound";
import { ActorTypeChip, OutcomeBadge } from "../wardyn/primitives";
import {
  AuditDecision,
  ErasedFields,
  isAttributedRefusal,
  RuleSourceChip,
  toolRuleDecision,
} from "../wardyn/audit-decision";
import { PolicyRemedy } from "../wardyn/policy-remedy";
import { CopyButton } from "../wardyn/copy-button";
import { newRunHref } from "./new-run-flow/draft/new-run-url";
import { AUDIT } from "./audit-copy";
import { EmptyState, ErrorState, StaleNote, TableSkeleton, TruncatedNote } from "../wardyn/states";
import { Refusal } from "../wardyn/refusal";
import { REFUSAL, RUN_NOT_FOUND } from "../wardyn/copy/refusal";
import { KUBE_CALL_CARD } from "../wardyn/copy/files-review";
import { afterScopeRefusal, kubeApproveBlocked, sendBlocked } from "../../lib/rules-unreadable";
import { isHeld } from "../wardyn/live-approvals";
import { ReasonDialog, aboveCap } from "../wardyn/reason-dialog";
import { useRefusedApprovals } from "../../lib/hooks/use-refused-approvals";
import { APPROVALS } from "../../lib/approvals-copy";
import { usePrincipal, useSecurityOperator } from "../wardyn/operator-context";
import { useConsoleMode } from "../wardyn/console-view";
import { RUN_COCKPIT, RUN_OUTPUT } from "../wardyn/copy";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";
import { RULES_UNREADABLE } from "../wardyn/copy/approvals";
import { ProfileReview } from "./profile-review";
import { SummaryHeader } from "./run-detail-summary-header";
import { useRunWorkload } from "./workloads/use-run-workload";
import { viewerBlockedOnDecision, viewerRetryOnly } from "./run-detail/viewer-blocked";
import { ApprovalsTab } from "./run-detail-approvals-tab";
import { NeedsYouBanner } from "../wardyn/needs-you-banner";
import { NEEDS_YOU } from "../wardyn/copy/needs-you";
import { RunDetailCommandBar } from "./run-detail-command-bar";
import { LaunchWarningsNote } from "./run-detail/launch-warnings-note";
import { CloneStatusNote } from "./run-detail/clone-status-note";
import { RunLifetimeWithContainment } from "./run-detail/containment-pending";
import { PolicyTab } from "./run-detail/policy-tab";
import { WallPresetRefusalLine } from "./run-detail/wall-preset-run-lines";
import { presetRefusingEveryPush, PUSH_DENY_ALL_SOURCE } from "../../lib/wall-preset-words";
import { usePresetRefusal } from "./run-detail/use-preset-refusal";
import { POLICY_TAB } from "./run-detail/policy-tab-copy";
import { RecordingTab } from "./run-detail/recording-tab";
import { defaultSessionKey } from "./run-detail/recording-tab-copy";
import { desktopSessions } from "./run-detail/desktop-replay";
import { OutputTab } from "./run-detail/output-tab";
import { cloneFromAudit, CLONE_UNREADABLE } from "./new-run-flow/draft/clone-prefill";
import { launchIntentSource } from "./new-run-flow/steps/shape/shape-sources";
import { useRunDetail, type Tab } from "./run-detail/use-run-detail";
import { Cockpit } from "./run-detail/cockpit";
import { RunSupportStrip, useRunSupport } from "./run-detail-support";
import { SupportHelperContext, SupportHelperDoorsContext } from "../wardyn/support-helper-context";
import { COULDNT_END, END_RESULT_UNKNOWN, ENDING, toastRunName } from "../wardyn/copy/run-lifetime";

// The route's component. KEYED by the route id on both run routes (/runs/:id
// and /admin/runs/:id), so moving from run A to run B REMOUNTS the page: A's
// in-flight load, its poll's in-flight guard, its detached fetches and every
// piece of state it held (grants, approvals, recording, ending audit) die with
// the old instance instead of landing on B (#1483). react-router reuses one
// element across a param change, so without the key nothing resets.
// The TabsList is transparent on the page, so the primitive's light-theme active pill (bg-card) vanishes
// into it and no tab reads as selected; give the active tab a visible fill and the rest a muted label (#2911).
const RUN_TAB =
  "h-7 gap-1.5 text-xs text-muted-foreground data-[state=active]:border-border data-[state=active]:bg-muted data-[state=active]:text-foreground";

// Run again could not read the saved setup of a run that kept one (not the 404 of a run that kept none).
const RUN_AGAIN_UNREADABLE = "Couldn't read this run's saved setup, so Run again was not opened. Try again.";

export function RunDetailScreen() {
  const { id = "" } = useParams();
  return <RunDetailPage key={id} id={id} />;
}

function RunDetailPage({ id }: { id: string }) {
  const navigate = useNavigate();
  const view = useConsoleMode(); // M-7: no relaunch/SSH/credential door in admin view.
  const securityOperator = useSecurityOperator();
  const principal = usePrincipal();

  const {
    run, grants, egress, approvals, approvalsRef, audit, auditFailed, auditGap, trailGap, recordingAudit, recordingIndex, status, loadMessage, tab, setTab,
    recording, recState, recStale, recRefusal, setRecState, recKey, setRecKey, recordingDisabled,
    load, rereadApprovals, terminal, pending, endingEvents, held, killAgain, outcomeReady, killConfirmWaitOver, killConfirmReadFailed,
  } = useRunDetail(id);
  const workload = useRunWorkload(run?.id);
  // Support sessions: nothing is read or drawn unless the setup answer carries support_sessions.
  const sup = useRunSupport(run ?? null);

  // "Make a policy from this run" — the honest home of "write the policy from
  // what actually happened", now that /runs/new's Record radio (which only ever
  // set allow_all_egress) is gone. Same runId-driven ProfileReview sheet
  // workspace-detail.tsx and setup/demos-step.tsx already mount: it POSTs
  // /runs/{id}/profile/synthesize, renders the proposal's inline_policy verbatim, and its
  // own "Save as policy" persists it via POST /policies. Local open-state only.
  const [profileRunId, setProfileRunId] = React.useState<string | null>(null);

  const { copyAsync } = useCopyToClipboard(1400);
  const { refused, presetRefused, wallsHeld, noteRefusal, withWallsRefusal } = useRefusedApprovals();
  const [decide, setDecide] = React.useState<{
    id: string;
    action: "approve" | "deny";
    kind: ApprovalRequest["kind"];
  } | null>(null);

  // A stable prompt: a poll that returns equal approvals must not hand the dialog a new object, so it is memoised on
  // the values read from the row, not on the row.
  const decideRow = approvals.find((a) => a.id === decide?.id);
  const decideHideAlways = !!mcpSandboxOf(decideRow?.requested_scope);
  const decideMaxScope = decideRow?.max_scope;
  const decideUnreadable = !!decideRow?.rules_unreadable;
  // Off when the newest row has lost its server yes under unreadable rules, or when the list has refreshed without it.
  const decideOff = decide && decideRow?.state !== "PENDING" ? DECIDERS_INBOX.REQUEST_GONE : rulesUnreadableOff(decideRow) ? RULES_UNREADABLE.RETRY_ONLY : undefined;
  const decidePrompt = React.useMemo(
    () => (decide ? { ...decide, hideAlways: decideHideAlways, maxScope: decideMaxScope, rulesUnreadable: decideUnreadable, decideOff } : null),
    [decide, decideHideAlways, decideMaxScope, decideUnreadable, decideOff],
  );

  const copyLink = () => {
    if (!run) return;
    const url = `${window.location.origin}${appURL(`/runs/${encodeURIComponent(run.id)}`)}`;
    // Only confirm success if the write actually resolves — writeText rejects
    // asynchronously (a sync try/catch misses it), and navigator.clipboard is
    // undefined in insecure contexts — so a bare success toast would lie.
    void copyAsync(url).then((ok) => {
      if (ok) toast.success("Link copied");
      else toast.error("Couldn't copy the link — copy it from the address bar.");
    });
  };

  // killId is what the confirm dialog NAMED; this sends exactly that id.
  const kill = async (killId: string) => {
    try {
      await runsApi.killRun(killId);
      toast.success(ENDING(run?.id === killId ? toastRunName(run) : killId));
    } catch (err) {
      if (waitEnded(err)) toast.info(END_RESULT_UNKNOWN);
      else
        toast.error(COULDNT_END(run?.id === killId ? toastRunName(run) : killId), {
          description: getErrorMessage(err),
        });
    } finally {
      void load(false);
    }
  };

  // Rename (#1197 L2): PATCH /runs/{id}/title, then re-fetch so the new
  // title renders in place — no reload, same `load(false)` pattern kill and
  // the decision handlers below already use.
  const rename = async (title: string) => {
    if (!run) return;
    try {
      await runsApi.setTitle(run.id, title);
      toast.success(RUN_COCKPIT.renamed);
    } catch (err) {
      toast.error(`Couldn't rename this run`, { description: getErrorMessage(err) });
    } finally {
      void load(false);
    }
  };

  // The header's clone door. A run that kept its setup opens through Run again; a failed read of a kept
  // setup toasts and stays. Only a run that kept none falls back to what its row and audit trail hold,
  // and with no run.create row there is nothing honest to clone: it toasts and stays.
  const onClone = async () => {
    if (!run) return;
    try {
      await launchIntentSource.read(run.id);
      void navigate(newRunHref({ screen: "review", view: "pretty" }, { again: run.id }));
      return;
    } catch (err) {
      // Only a run that kept no setup falls back to its audit trail: that draft carries no egress overrides, so a
      // failed read of a kept setup stays here and says so, and the next click reads it again.
      if (!(err instanceof HttpError && err.status === 404 && err.reason === LAUNCH_INTENT_NOT_FOUND)) {
        toast.error(RUN_AGAIN_UNREADABLE, { description: getErrorMessage(err) });
        return;
      }
    }
    const prefill = cloneFromAudit(run, audit);
    if (!prefill) {
      toast.warning(CLONE_UNREADABLE);
      return;
    }
    void navigate("/runs/new", { state: { prefill } });
  };

  const submitDecision = async (reason: string, scope: ApprovalScope, until?: string): Promise<boolean> => {
    if (!decide) return false;
    // The cap as of the newest answer received, not the last render: a scope above it is not sent, the dialog narrows on
    // its next render, and a second click sends the narrowed one. A click that lands before the answer has returned is
    // covered by the server's own cap only.
    if (decide.kind === "egress_domain" && aboveCap(scope, approvalsRef.current.find((a) => a.id === decide.id)?.max_scope)) return false;
    // The list also carries decided rows under the same id: a request someone else has decided is not sent again.
    if (approvalsRef.current.find((a) => a.id === decide.id)?.state !== "PENDING") {
      toast.error(DECIDERS_INBOX.REQUEST_GONE);
      return false;
    }
    if (sendBlocked(approvalsRef.current.find((a) => a.id === decide.id), decide.kind === "egress_domain" ? scope : undefined)) return false;
    try {
      const args = decisionArgs(scope, until);
      if (decide.action === "approve") await approvalsApi.approve(decide.id, reason, ...args);
      else await approvalsApi.deny(decide.id, reason, ...args);
      toast.success(decide.action === "approve" ? APPROVALS.TOAST_APPROVED : APPROVALS.TOAST_DENIED);
      // A late answer closes only its own request's dialog, never one opened since for another request.
      setDecide((cur) => (cur?.id === decide.id ? null : cur));
      void load(false);
      return true;
    } catch (err) {
      noteRefusal(decide.id, err);
      const description = (await afterScopeRefusal(err, decide.id, rereadApprovals)) ?? getErrorMessage(err);
      toast.error(decide.action === "approve" ? APPROVALS.TOAST_APPROVE_FAILED : APPROVALS.TOAST_DENY_FAILED, { description });
      // Someone else decided it first: the card is stale, so the list is read at once and the dialog closes with it.
      if (isAlreadyDecided(err)) {
        await load(false);
        setDecide((cur) => (cur?.id === decide.id ? null : cur));
      }
      return false;
    }
  };

  // decideAdoDirect — the Approvals tab's own Azure DevOps decide path (S10
  // round 2, F2). Bypasses ReasonDialog/submitDecision entirely, same reason
  // screens/approvals.tsx's decideAdoDirect does: the card's own control
  // carries no reason field, and `opts` ALWAYS carries an explicit
  // decision_scope — decisionArgs()'s omit-for-"run" shape would collide
  // with adoDecisionRule's different bodyless default (see ado-capability-
  // card.tsx's adoDecisionArgs). The push card passes no opts at all.
  const decideAdoDirect = async (id: string, approve: boolean, opts: [] | [DecisionOptions], callSha256?: string): Promise<void> => {
    const newest = approvalsRef.current.find((a) => a.id === id);
    // The list also carries decided rows under the same id: only a row that is still pending is sent.
    if (newest?.state !== "PENDING" || sendBlocked(newest, opts[0]?.scope)) return;
    // An approval of a held kubectl write goes only while the newest row still shows that call and its exact body.
    if (approve && callSha256 !== undefined && kubeApproveBlocked(newest, callSha256)) {
      if (newest) toast.error(KUBE_CALL_CARD.NO_TEXT);
      return;
    }
    try {
      if (approve) await approvalsApi.approve(id, "approved", ...opts);
      else await approvalsApi.deny(id, "denied", ...opts);
      toast.success(approve ? APPROVALS.TOAST_APPROVED : APPROVALS.TOAST_DENIED);
      void load(false);
    } catch (err) {
      const description = (await afterScopeRefusal(err, id, rereadApprovals)) ?? getErrorMessage(err);
      toast.error(approve ? APPROVALS.TOAST_APPROVE_FAILED : APPROVALS.TOAST_DENY_FAILED, { description });
      if (isAlreadyDecided(err)) await load(false);
    }
  };

  // decidePushDirect — the Approvals tab's own push_content decide path
  // (#181, review finding 3). Same reason decideAdoDirect bypasses
  // ReasonDialog/submitDecision: the card's own control carries no reason
  // field — but unlike ADO, NO opts at all (decide's rule 4 refuses a
  // decision_scope on this kind).
  const decidePushDirect = (id: string, approve: boolean, callSha256?: string): Promise<void> => decideAdoDirect(id, approve, [], callSha256);

  // #2963 — a "Needs you" request's Decline from the Approvals tab.
  const declineTakeover = async (approvalId: string): Promise<void> => {
    try {
      await approvalsApi.decline(approvalId);
      void load(false);
    } catch (err) {
      toast.error(NEEDS_YOU.failed.decline, { description: getErrorMessage(err) });
      if (isAlreadyDecided(err)) await load(false);
    }
  };

  // A macOS VM run stores nothing under its own key, so its Recording tab opens on its newest agent output cast
  // (else its newest session) as soon as the run's recording rows are indexed; every other run opens on its own.
  const macOSRun = !!run && isMacOSVM(run);
  const defaultKey = defaultSessionKey(id, macOSRun, attachSessions(recordingAudit), desktopSessions(recordingAudit).map((e) => e.target!));
  React.useEffect(() => {
    if (macOSRun && recKey === id && defaultKey !== id) {
      setRecKey(defaultKey);
      setRecState("idle");
    }
  }, [macOSRun, recKey, id, defaultKey, setRecKey, setRecState]);

  // The page does not scroll. `h-full min-h-0 flex flex-col` fills
  // app-shell's <main> exactly — main is flex-1 inside a h-screen column, so
  // its height is definite and this resolves against it; overflow-y-auto up
  // there then never fires (measured at 1280x720: main scrollHeight ===
  // clientHeight, terminal body clipping 6000px into 464px). app-shell.tsx
  // needs no change for this — every OTHER screen still scrolls.
  //
  // The non-Overview tabs DO scroll, individually — Audit renders up to 1000
  // rows and has to go somewhere.
  return (
    <div className="flex h-full min-h-0 min-w-0 flex-col">
      {status === "loading" ? (
        <div className="space-y-4 p-6">
          <div className="rounded-xl border border-border bg-card p-5">
            <div className="h-6 w-72 animate-pulse rounded bg-muted" />
            <div className="mt-3 h-4 w-96 animate-pulse rounded bg-muted" />
          </div>
          <div className="rounded-xl border border-border bg-card">
            <TableSkeleton rows={6} cols={3} />
          </div>
        </div>
      ) : status === "error" ? (
        <div className="m-6 rounded-xl border border-border bg-card">
          <ErrorState
            message={loadMessage}
            action={
              <Button variant="outline" size="sm" onClick={() => load(true)}>
                <RotateCw className="size-3.5" /> Retry
              </Button>
            }
          />
        </div>
      ) : !run ? (
        <div className="flex justify-center p-6">
          <Refusal
            tone="absent"
            ariaLabel={RUN_NOT_FOUND.TITLE}
            title={RUN_NOT_FOUND.TITLE}
            chip={RUN_NOT_FOUND.CHIP}
            body={RUN_NOT_FOUND.BODY}
            rows={[
              { label: REFUSAL.WALL, value: RUN_NOT_FOUND.WALL, muted: true },
              { label: REFUSAL.CAN_CHANGE, value: RUN_NOT_FOUND.CAN_CHANGE },
            ]}
          >
            <Button size="sm" onClick={() => navigate("/runs")}>
              {RUN_NOT_FOUND.CTA}
            </Button>
          </Refusal>
        </div>
      ) : (
        <Tabs
          value={tab}
          onValueChange={(v) => setTab(v as Tab)}
          className="flex min-h-0 flex-1 flex-col"
        >
          {/* A support helper's terminal: the header's attachable chip and the cockpit's terminal read the same answer. */}
          <SupportHelperContext.Provider value={sup.helperTerminal}>
          <SupportHelperDoorsContext.Provider value={sup.helperDoors}>
          <SummaryHeader
            run={run}
            terminal={terminal}
            exitCode={run.exit_code ?? exitCodeFromAudit(endingEvents)}
            pendingApprovalCount={pending.length}
            viewerBlocked={viewerBlockedOnDecision(pending, securityOperator, run.created_by === principal)}
            retryOnly={viewerRetryOnly(pending)}
            sandboxHeld={pending.some(isHeld)}
            // F13 — split, so the AWS-named chip never fires for an Azure
            // DevOps consent row (isAdoConsentRequest is also credential_reauth).
            awaitingReauth={pending.some((p) => p.kind === "credential_reauth" && !isAdoConsentRequest(p))}
            awaitingAdoConsent={pending.some(isAdoConsentRequest)}
            onGoApprovals={() => setTab("approvals")}
            onCopyLink={copyLink}
            onKill={kill}
            canKillAgain={killAgain}
            onClone={view === "user" ? () => void onClone() : undefined}
            onRename={view === "user" ? rename : undefined}
            onLifetimeChanged={() => load(false)}
            workload={workload}
          />

          <LaunchWarningsNote />
          <CloneStatusNote />
          {/* RL-15 (#580, #1197 L5): one lifetime banner (lost/ended/paused/
              ending-soon — mutually exclusive server facts), self-contained per the LaunchWarningsNote pattern
              above. The Ends and wait controls live in the header's facts row (#3034). */}
          <RunLifetimeWithContainment run={run} pending={pending} onChanged={() => load(false)} />
          {/* "Needs you" (#2963, mock M8 Option A): the agent's takeover request on the run. */}
          <NeedsYouBanner
            run={run}
            approvals={approvals}
            onChanged={() => void load(false)}
            onOpenTerminal={() => setTab("overview")}
            onGoAudit={() => setTab("audit")}
          />

          <RunSupportStrip run={run} sup={sup} />

          <RunDetailCommandBar
            tabs={
              <TabsList className="h-7 bg-transparent p-0">
                <TabsTrigger value="overview" className={RUN_TAB}>
                  <LayoutDashboard className="size-3.5" /> Overview
                </TabsTrigger>
                <TabsTrigger value="approvals" className={RUN_TAB}>
                  <ShieldCheck className="size-3.5" /> Approvals
                  {pending.length > 0 && (
                    <span className="rounded-full bg-warning-subtle px-1.5 text-meta font-semibold text-warning">
                      {pending.length}
                    </span>
                  )}
                </TabsTrigger>
                <TabsTrigger value="policy" className={RUN_TAB}>
                  <FileText className="size-3.5" /> {POLICY_TAB.tab}
                </TabsTrigger>
                <TabsTrigger value="audit" className={RUN_TAB}>
                  <ScrollText className="size-3.5" /> Audit
                </TabsTrigger>
                <TabsTrigger value="recording" className={RUN_TAB}>
                  <SquareTerminal className="size-3.5" /> Recording
                </TabsTrigger>
                <TabsTrigger value="output" className={RUN_TAB}>
                  <Logs className="size-3.5" /> {RUN_OUTPUT.tab}
                </TabsTrigger>
              </TabsList>
            }
          />

          {/* Overview is the cockpit: it fills, and the CANVAS owns the only
              scroll inside it (run-detail/canvas.tsx) — <main> still never
              scrolls, which e2e asserts. */}
          <TabsContent value="overview" className="mt-0 flex min-h-[20rem] flex-1 flex-col">
            <Cockpit
              run={run} view={view}
              terminal={terminal}
              grants={grants}
              egress={egress}
              audit={endingEvents}
              auditGap={auditGap}
              held={held}
              outcomeReady={outcomeReady}
              killConfirmWaitOver={killConfirmWaitOver}
              killConfirmReadFailed={killConfirmReadFailed}
              pending={pending}
              recording={recording}
              recState={recState}
              recordingDisabled={recordingDisabled}
              onGoAudit={() => setTab("audit")}
              onGoPolicy={() => setTab("policy")}
              onGoRecording={() => setTab("recording")}
              onGoOutput={() => setTab("output")}
              onGoApprovals={() => setTab("approvals")}
              wallsHeld={wallsHeld}
              onWallsRefusal={noteRefusal}
            />
          </TabsContent>

          <TabsContent value="approvals" className="scroll-thin mt-0 min-h-[12rem] flex-1 overflow-y-auto p-4">
            <ApprovalsTab
              approvals={approvals.map(withWallsRefusal)}
              presetRefused={presetRefused}
              run={run}
              viewerBlocked={viewerBlockedOnDecision(pending, securityOperator, run.created_by === principal)}
              retryOnly={viewerRetryOnly(pending)}
              onDecide={(approvalId, action, kind) => setDecide({ id: approvalId, action, kind })}
              onAdoDecide={decideAdoDirect}
              onPushDecide={decidePushDirect}
              onTakeOver={() => setTab("overview")}
              onDecline={declineTakeover}
              refused={refused}
              onStaleClosed={() => load(false)}
            />
          </TabsContent>

          <TabsContent value="policy" className="scroll-thin mt-0 min-h-[12rem] flex-1 overflow-y-auto p-4">
            <PolicyTab run={run} />
          </TabsContent>

          <TabsContent value="audit" className="scroll-thin mt-0 min-h-[12rem] flex-1 overflow-y-auto p-4">
            <AuditTab events={audit} failed={auditFailed} gap={trailGap} onRetry={() => void load(false)} runId={run.id} policy={run.policy} hasWallPreset={!!run.wall_preset} onMakePolicy={() => setProfileRunId(run.id)} />
          </TabsContent>

          <TabsContent value="recording" className="scroll-thin mt-0 min-h-[12rem] flex-1 overflow-y-auto p-4">
            <RecordingTab
              state={recState}
              refusal={recRefusal}
              recording={recording}
              stale={recStale}
              recordingDisabled={recordingDisabled}
              runId={id}
              sessions={attachSessions(recordingAudit)}
              recordingAudit={recordingAudit}
              recordingIndex={recordingIndex}
              onRetryIndex={() => void load(false)}
              level={run.recording_level}
              notRecorded={run.not_recorded}
              macOS={isMacOSVM(run)}
              screen={isVMKind(run.machine_kind)}
              interactive={!!run.interactive}
              ended={terminal}
              selected={recKey || id}
              onSelect={(key) => {
                setRecKey(key);
                setRecState("idle");
              }}
              onRetry={() => setRecState("idle")}
              onGoAudit={() => setTab("audit")}
              watermark={run.desktop_watermark}
            />
          </TabsContent>

          <TabsContent value="output" className="scroll-thin mt-0 min-h-[12rem] flex-1 overflow-y-auto p-4">
            <OutputTab
              runId={run.id}
              live={!terminal}
              state={run.state}
              endedAt={run.ended_at}
              agents={run.agents}
              runAgent={run.agent}
              runTask={run.task}
              onGoRecording={() => setTab("recording")}
            />
          </TabsContent>
          </SupportHelperDoorsContext.Provider>
          </SupportHelperContext.Provider>
        </Tabs>
      )}

      <ProfileReview runId={profileRunId} onClose={() => setProfileRunId(null)} />

      <ReasonDialog
        prompt={decidePrompt}
        // Always is greyed out when THIS run resolves to no onboarded
        // workspace (a read-only denormalization) — see reason-dialog.tsx's
        // own doc for why the default is false.
        // runHasWorkspace also covers workspace_id, not just workspace_ids:
        // a record/verify step run carries the former only.
        hasWorkspace={!!run && runHasWorkspace(run)}
        onClose={() => setDecide(null)}
        onSubmit={submitDecision}
      />
    </div>
  );
}

// Every human attach session is recorded under a COMPOSITE cast key the
// console never asked for; the index is the action_prefix="session.recording"
// fetch above (not the capped general trail), keyed on the event's TARGET.
// The filter is an EXACT match on the CANONICAL name (canonicalAuditAction),
// not the prefix — a plain startsWith would also admit session.recording.other.
function attachSessions(audit: AuditEvent[]): AuditEvent[] {
  const seen = new Set<string>(); // dedup, belt-and-braces
  return audit.filter((e) => canonicalAuditAction(e.action) === "session.recording.write" && e.outcome === "success" && e.target && !seen.has(e.id) && seen.add(e.id));
}

// Audit tab (this run's events)
function AuditTab({
  events,
  failed,
  gap,
  onRetry,
  runId,
  policy,
  hasWallPreset,
  onMakePolicy,
}: {
  events: AuditEvent[];
  /** The latest read of the trail failed: `events` may be old, and none is not "no events". */
  failed: boolean;
  /** Rows past the first page were left out of `events`: between its two pages, or after the first. */
  gap: boolean;
  onRetry: () => void;
  runId: string;
  /** The run's own policy (GET /runs/{id}), never /me: an admin viewing someone
   *  else's run must see that run's owner, not their own. */
  policy?: RunDetail["policy"];
  /** The run was launched with a wall preset (GET /runs/{id}): its policy view says whether it refuses every push. */
  hasWallPreset: boolean;
  onMakePolicy: () => void;
}) {
  const securityOperator = useSecurityOperator();
  const presetView = usePresetRefusal(runId, events, hasWallPreset);
  return (
    <div className="max-w-4xl">
      <div className="mb-3 flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
        <ScrollText className="size-3.5" />
        Append-only{failed && events.length === 0 ? "" : ` · ${gap || failed ? `${RUN_COCKPIT.countsFloor} ` : ""}${events.length} event${events.length === 1 ? "" : "s"} for this run`}
        {/* W25-W25.2-3: carry the run, so the full feed opens scoped to it.
            M-1b: the full-page Audit screen is Admin view only now
            (/admin/audit), so the link renders only for the tier that screen
            serves; a user's own events are already inline above. */}
        {securityOperator && (
          <Link
            to={`/admin/audit?run_id=${runId}`}
            className="ml-1 inline-flex items-center gap-1 text-primary hover:underline"
          >
            open full Audit <ArrowRight className="size-3" />
          </Link>
        )}
        {/* Beside the record it is synthesized FROM, not on the command bar:
            what this run actually did is the whole basis of the proposal. */}
        <Button variant="outline" size="sm" className="ml-auto h-7" onClick={onMakePolicy}>
          <Sparkles className="size-3.5" /> Make a policy from this run
        </Button>
      </div>
      {/* A trail past two pages keeps its oldest and its newest (audit-window.ts). */}
      {gap && (
        <TruncatedNote count={1} cap={1}>
          {RUN_COCKPIT.auditGapNote(Math.min(events.length, LIST_LIMIT), events.length - LIST_LIMIT)}
        </TruncatedNote>
      )}
      {failed && events.length === 0 ? (
        <div className="rounded-xl border border-border bg-card">
          <ErrorState message={RUN_COCKPIT.auditLoadError} onRetry={onRetry} />
        </div>
      ) : events.length === 0 ? (
        <div className="rounded-xl border border-border bg-card">
          <EmptyState icon={ScrollText} title="No events yet" description="This run has not recorded any audit events." />
        </div>
      ) : (
        <div className="overflow-hidden rounded-xl border border-border bg-card">
          {failed && <StaleNote onRetry={onRetry} />}
          <div className="divide-y divide-border">
            {events.map((e) => {
              const signing = awsSigningLine(e);
              const inbound = inboundDetail(e);
              const callId = gatewayCallId(e);
              const refusedBy = e.data?.rule_source === PUSH_DENY_ALL_SOURCE ? presetRefusingEveryPush(presetView) : undefined;
              return (
                // One line from sm up; below sm the target drops to a second line of its own (#2917).
                <div key={e.id} data-testid="run-audit-row" className={`flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5 ${(isAttributedRefusal(e) && !toolRuleDecision(e)) || signing || inbound || callId || refusedBy ? "sm:flex-wrap" : "sm:flex-nowrap"}`}>
                  <span
                    data-testid="run-audit-time"
                    className="w-[84px] shrink-0 whitespace-nowrap font-mono text-meta text-muted-foreground"
                    title={absoluteTime(e.time)}
                  >
                    {clockTime(e.time)}
                  </span>
                  {/* A fixed slot, so the action and target columns start at one x for every actor. */}
                  <span className="inline-flex w-[88px] shrink-0">
                    {hasNoCaller(e) ? <NoCaller /> : <ActorTypeChip type={e.actor_type} />}
                  </span>
                  <span
                    data-testid="run-audit-action"
                    className="min-w-0 grow basis-[120px] truncate text-xs text-foreground sm:w-[190px] sm:grow-0 sm:basis-auto sm:shrink-0"
                    title={`${describeEvent(e)}\n${e.action}`}
                  >
                    {describeAction(e)}
                  </span>
                  {/* A tool call the policy's own tool_rules answered rides an
                      egress.allow/deny row whose target is the CONTROL PLANE —
                      so the row says who decided, as the Audit screen does. */}
                  {toolRuleDecision(e) ? (
                    <AuditDecision event={e} className="flex min-w-0 grow basis-full items-center gap-2 text-xs sm:basis-0" />
                  ) : (
                    <span data-testid="run-audit-target" className="flex min-w-0 grow basis-full items-center gap-2 sm:basis-0">
                      {e.target === ERASED_VALUE ? (
                        <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground" title={AUDIT.ERASED_HINT}>
                          {AUDIT.ERASED}
                        </span>
                      ) : (
                        // #3035: the viewed run's own id says nothing the page does not.
                        <span className="min-w-0 flex-1 truncate text-xs text-foreground" title={e.target === runId ? undefined : e.target}>
                          {e.target === runId ? "" : describeObject(e) || "—"}
                        </span>
                      )}
                      <RuleSourceChip event={e} />
                      <ErasedFields event={e} className="shrink-0 text-xs" />
                    </span>
                  )}
                  {isInbound(e) && (
                    <span data-testid="run-audit-outcome" className="ml-auto shrink-0">
                      <InboundOutcome allowed={e.action === "inbound.allow"} />
                    </span>
                  )}
                  {showsOutcome(e) && (
                    <span data-testid="run-audit-outcome" className="ml-auto shrink-0">
                      <OutcomeBadge outcome={e.outcome} />
                    </span>
                  )}
                  {inbound && (
                    <span data-testid="run-audit-detail" className="min-w-0 basis-full truncate font-mono text-xs text-muted-foreground sm:pl-[208px]" title={inbound}>
                      {inbound}
                    </span>
                  )}
                  {refusedBy && <WallPresetRefusalLine name={refusedBy} className="basis-full sm:pl-[208px]" />}
                  {callId && (
                    // Cut at a narrow width, and Copy still takes the whole value.
                    <span data-testid="run-audit-call-id" className="flex min-w-0 basis-full items-center gap-1 font-mono text-xs text-muted-foreground sm:pl-[208px]">
                      <span className="min-w-0 truncate" title={callId}>
                        {AUDIT.CALL_ID_LINE(callId)}
                      </span>
                      <CopyButton
                        text={callId}
                        label={AUDIT.COPY_CALL_ID}
                        iconClassName="size-3"
                        className="shrink-0 rounded-sm p-0.5 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      />
                    </span>
                  )}
                  {!toolRuleDecision(e) && isAttributedRefusal(e) && <PolicyRemedy policy={policy} className="basis-full" />}
                  {/* Mock packet rc.6 §2b: its own wrapping line, so a long endpoint host is never cut. */}
                  {signing && (
                    <span
                      data-testid="run-audit-aws-signing"
                      className={`min-w-0 basis-full text-xs [overflow-wrap:anywhere] sm:pl-[208px] ${signing.sandbox ? "text-warning" : "text-muted-foreground"}`}
                    >
                      {signing.text}
                    </span>
                  )}
                </div>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}

