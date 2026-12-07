/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// SummaryHeader — run-detail's header, directly above run-detail-command-bar.tsx's
// tabs row. Two rows: the title with its actions, then the run's state once
// and the facts about it as plain, visible text (nothing hides in a tooltip).
import { WallPresetQueuedChanged } from "./run-detail/wall-preset-run-lines";
import * as React from "react";
import { Link } from "react-router-dom";
import { ChevronDown, Laptop, Layers, MoreHorizontal, Pencil, RotateCcw, ShieldAlert, Skull, TerminalSquare } from "lucide-react";
import type { RunDetail } from "../../lib/types";
import { runHeadline } from "../../lib/types";
import { formatDuration, shortTime } from "../../lib/format";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { scheduledBadgeWord } from "./runs/scheduled-state";
import { isPausedRun } from "./runs/runs-model";
import { RUN_PAUSED } from "../wardyn/copy/run-paused";
import { RUNS_ROW_WORD } from "../wardyn/copy/runs-landing";
import { AutonomyChip, Chip, ConfinementChip, RunStateBadge } from "../wardyn/primitives";
import { RUN, RUN_COCKPIT } from "../wardyn/copy";
import { waitingAdoConsent, waitingReauth } from "../../lib/reauth-waiting-copy";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../ui/dropdown-menu";
import { RUN_HEADER } from "../wardyn/copy/run-header";
import { WORKLOAD_CHIP } from "../wardyn/copy/workloads";
import { useConsoleMode } from "../wardyn/console-view";
import { serviceBadge } from "../wardyn/copy/run-service";
import { END_RUN } from "../wardyn/copy/run-lifetime";
import { KillRunDialog } from "../wardyn/kill-run-dialog";
import { RunEndsControls } from "./run-detail/run-ends-row";
import { useOperator, useOperatorResolved, usePrincipal } from "../wardyn/operator-context";
import { useSupportHelper } from "../wardyn/support-helper-context";
import { mayEnterRunOrUnknown } from "../../lib/run-entry";
import { RUN_FACTS } from "../wardyn/copy/door";
import { RUN_PLACEMENT, runnerLabel } from "../wardyn/copy/runners";
import { PENDING_NO_DETAIL, statusDetailSentence } from "./run-status-detail";
import { titleFromTask } from "../../lib/run-title";
import { PROVIDER_MODELS } from "../../lib/provider-models-copy";


// Live-ticking duration since `createdAt`, frozen at `endedAt` once the run
// is terminal — a terminal run's elapsed time must not keep growing every
// time someone happens to reopen the page days later. `endedAt` falls back to
// updated_at only when absent: teardown retries bump updated_at long after the end.
function useElapsed(createdAt: string, endedAt: string, terminal: boolean): string {
  const [now, setNow] = React.useState(() => Date.now());
  React.useEffect(() => {
    if (terminal) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [terminal]);
  const end = terminal ? new Date(endedAt).getTime() : now;
  return formatDuration(end - new Date(createdAt).getTime());
}

// The model provider this run chose at create (#543, decision 5) — fixed on the
// run, so it never changes after launch. The server names it and says when it
// is gone (#996); the id stands in only when it has no name, and "(removed)" is
// said only when the server says deleted.
function RunProviderChip({ run }: { run: RunDetail }) {
  const name = run.model_provider_name || run.model_provider_id || "";
  return <Chip tone="neutral">{RUN_FACTS.PROVIDER(name, !!run.model_provider_deleted)}</Chip>;
}

// What the run is doing, as one sentence. A starting run says what it waits on; a run
// with a decision pending says it is waiting on you; every other state says its own fact.
function statusSentence(run: RunDetail, terminal: boolean, pendingApprovalCount: number, viewerBlocked: boolean, retryOnly: boolean): string {
  if (run.state === "PENDING" && !run.status_detail?.trim()) return PENDING_NO_DETAIL;
  if (run.state === "STARTING" || run.state === "PENDING") {
    return statusDetailSentence(run.status_detail, run.status_reason) || RUN_HEADER.STARTING;
  }
  if (!terminal && pendingApprovalCount > 0) return viewerBlocked ? (retryOnly ? RUN_HEADER.WAITING_RETRY : RUN_HEADER.WAITING_FOR_ADMIN) : RUN_HEADER.WAITING;
  // The same pause signal as the state pill and the list: a paused run never says it is working. The sentence
  // states only what is recorded, never what is executing: a resume may have started the agent already.
  if (isPausedRun(run)) return run.paused_reason === "resuming" ? RUN_PAUSED.HEADER_RESUMING_SENTENCE : RUN_PAUSED.HEADER_SENTENCE;
  switch (run.state) {
    case "RUNNING":
      return RUN_HEADER.WORKING;
    case "COMPLETED":
      return RUN_HEADER.FINISHED;
    case "STOPPED":
      return RUN_HEADER.STOPPED;
    case "FAILED":
      return RUN_HEADER.FAILED;
    case "KILLED":
      return RUN_HEADER.KILLED;
    case "ARCHIVED":
      return RUN_HEADER.ARCHIVED;
    case "QUEUED":
      return RUN_HEADER.QUEUED;
    default:
      return "";
  }
}

export function SummaryHeader({
  run,
  terminal,
  exitCode,
  pendingApprovalCount = 0,
  viewerBlocked = false,
  retryOnly = false,
  sandboxHeld = false,
  awaitingReauth = false,
  awaitingAdoConsent = false,
  onGoApprovals,
  onCopyLink,
  onKill,
  onLifetimeChanged,
  canKillAgain,
  onClone,
  onRename,
  workload,
}: {
  run: RunDetail;
  terminal: boolean;
  // The agent's own exit code (audit-derived); undefined when none was recorded.
  exitCode?: number;
  // Count of this run's PENDING approvals (run-detail.tsx already computes
  // this for the Approvals tab badge — same number, surfaced here too so it's
  // visible without switching tabs).
  pendingApprovalCount?: number;
  /** The pending decision is one this viewer cannot make (viewerBlockedOnDecision). */
  viewerBlocked?: boolean;
  /** The blocked decisions all wait on approval rules that cannot be read (viewerRetryOnly). */
  retryOnly?: boolean;
  // At least one of those pending approvals is HOLDING the sandbox right now
  // (a wait_for_review first-use gate — the connection is parked until someone
  // decides). Computed by the parent with live-approvals.tsx's own exported
  // isHeld, so this chip and the strip under the terminal can never disagree.
  sandboxHeld?: boolean;
  // At least one of those pending approvals is a mid-run AWS SIGN-IN request.
  // It gets its own wording because "sandbox held" sends the person looking for
  // an Approve button that does not exist for this kind — and because this is the
  // one hold they can clear themselves. The count rides the sentence, so a
  // co-pending egress approval is not hidden behind the sign-in.
  awaitingReauth?: boolean;
  // The Azure DevOps twin of awaitingReauth (S10 round 2, F13) — the SAME
  // shape (a mid-run sign-in hold this run's owner can clear themselves) for
  // a DIFFERENT provider. Kept as its own prop, never folded into
  // awaitingReauth: the chip below must never say "AWS" for this one.
  awaitingAdoConsent?: boolean;
  // Opens the Approvals tab: the "N waiting" chip becomes a link to it.
  onGoApprovals?: () => void;
  // Copy this run's permalink, from the More menu.
  onCopyLink?: () => void;
  onKill: (runId: string) => void;
  /** Re-reads the run after its end or wait is changed. Without it the lifetime controls are not drawn. */
  onLifetimeChanged?: () => void;
  // A KILLED run whose trail does not prove the teardown (#1487): Kill stays
  // so the person can run the cascade again.
  canKillAgain?: boolean;
  // "Start a run like this one", for EVERY terminal run — the failure block
  // only renders it for a run that ended badly (3 of the 5 terminal states),
  // so it belongs here instead. Optional so the header stays renderable
  // without a parent that owns navigation (the unit tests below).
  onClone?: () => void;
  // Rename (#1197 L2): owner only (this component's own `owned` check below),
  // absent for anyone else — same optional-prop shape as onClone, so the
  // header stays renderable with no parent that owns the write.
  onRename?: (title: string) => void;
  // The workload whose current run this is (the run page asks the list once): a neutral chip that opens its drawer.
  workload?: { name: string; owner: string };
}) {
  const view = useConsoleMode();
  const [confirmId, setConfirmId] = React.useState<string | null>(null);
  // Rename's edit mode: the form renders as its own full-width row under the header.
  const [renaming, setRenaming] = React.useState(false);
  const [draftTitle, setDraftTitle] = React.useState("");
  // Closing the edit row unmounts the field that held focus: hand it back to the Rename button, or to the title
  // when that button is not drawn (phone width, where Rename lives in the More menu).
  const renameButton = React.useRef<HTMLButtonElement>(null);
  const titleHeading = React.useRef<HTMLHeadingElement>(null);
  const wasRenaming = React.useRef(false);
  React.useEffect(() => {
    if (wasRenaming.current && !renaming) {
      const button = renameButton.current;
      const drawn = !!button && getComputedStyle(button).display !== "none";
      (drawn ? button : titleHeading.current)?.focus();
    }
    wasRenaming.current = renaming;
  }, [renaming]);
  // Claim "attachable" only under the SAME entry rule AttachTerminal itself
  // gates the connect on (lib/run-entry.ts) — otherwise a viewer sees this chip
  // promise attachability and then gets a refusal the instant they open the
  // terminal below it (OverviewTab renders <AttachTerminal> whenever
  // `attachable`). #1476: the run's person, or an admin on a run no person owns.
  const operator = useOperator();
  const principal = usePrincipal();
  const owned = !!run.created_by && run.created_by === principal;
  // A support helper whose grant opens the terminal enters through the server's support arm: the same predicate
  // TerminalPane (run-detail/terminal-notice.tsx) opens the terminal on.
  const supportHelper = useSupportHelper();
  const resolved = useOperatorResolved();
  const canAttach = supportHelper || mayEnterRunOrUnknown(run, principal, operator, resolved);
  // A run whose lease ended (a kept run stays RUNNING with no ended_at) ran until lost_at, so its clock stops there:
  // it does not keep growing while the files are kept, and it does not jump to the cleanup time (ended_at) when the
  // grace ends. Any other terminal run keeps its own ended_at.
  const keptEnd = run.lost_reason === "ended" ? run.lost_at : undefined;
  const endedAt = keptEnd ?? run.ended_at ?? run.updated_at;
  const elapsed = useElapsed(run.created_at, endedAt, terminal || !!keptEnd);
  const sentence = statusSentence(run, terminal, pendingApprovalCount, viewerBlocked, retryOnly);
  // The list's chip, so a row and its page say the same thing: a live service's health in place of "Running".
  const paused = isPausedRun(run);
  const health = run.lost_reason === "ended" ? undefined : serviceBadge(run);
  const startRename = () => {
    // F3 (review round 2): never seed from the WHOLE task —
    // runHeadline's own fallback chain (title, then task, then
    // "—") means an untitled run with a long or multi-line task
    // seeded a draft the server would refuse on Save (a title
    // caps at 200 chars and refuses a newline), and a task-less
    // run seeded the literal "—". Same first-line/80-char/
    // word-boundary default New Run itself prefills from, or the
    // run's own trimmed title when it has one.
    setDraftTitle(run.title?.trim() || titleFromTask(run.task ?? ""));
    setRenaming(true);
  };
  const canRename = !!onRename && owned && !renaming;
  const pendingText = awaitingAdoConsent
    ? // Azure DevOps, never AWS (F13) — checked ahead of awaitingReauth, same ownership rule.
      waitingAdoConsent(pendingApprovalCount, owned)
    : awaitingReauth
      ? /* `owned` — the chip says whose sign-in is awaited, and only the run's owner can give it (W6-U SHOULD-1). */
        waitingReauth(pendingApprovalCount, owned)
      : sandboxHeld
        ? RUN_COCKPIT.waitingHeld(pendingApprovalCount)
        : RUN_COCKPIT.waiting(pendingApprovalCount);
  const pendingChip = (
    <Chip tone="warning" className="h-7 gap-1">
      <ShieldAlert className="size-3 shrink-0" />
      <span data-testid="pending-approval-chip-text" className="block min-w-0">
        {onGoApprovals && !viewerBlocked ? `${pendingText} · ${RUN_HEADER.REVIEW}` : pendingText}
      </span>
    </Chip>
  );

  return (
    <>
    {/* A stable e2e hook, scoping "Interactive"/"Fence" text assertions to this header rather than the whole page. */}
    <div
      data-testid="run-summary-header"
      className="flex min-w-0 shrink-0 flex-col gap-2 border-b border-border bg-card px-4 py-2.5"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5">
        <div className="flex basis-full items-center gap-2 sm:basis-auto">
          <Link to="/runs" className="shrink-0 text-sm text-muted-foreground hover:text-foreground">
            Runs
          </Link>
          <span className="shrink-0 text-muted-foreground" aria-hidden="true">/</span>
        </div>
        {/* The page's only h1: for an autonomous run it is the one statement of what the run is doing. */}
        <h1 ref={titleHeading} tabIndex={-1} className="min-w-[8rem] flex-1 truncate text-lg font-semibold text-foreground outline-none sm:text-base" title={run.task || undefined}>
          {runHeadline(run)}
        </h1>
        {canRename && (
          <Button ref={renameButton} variant="ghost" size="sm" className="hidden shrink-0 sm:inline-flex" onClick={startRename}>
            <Pencil className="size-4" /> {RUN_COCKPIT.rename}
          </Button>
        )}
        {/* The primary action leads: Start-a-run-like-this on a run that ended, End run on one that has not.
            Neither is the header's danger colour except End run itself. */}
        {terminal && onClone && (
          <Button variant="outline" size="sm" className="shrink-0" onClick={onClone}>
            <RotateCcw className="size-4" /> {RUN.CLONE_CTA}
          </Button>
        )}
        {(!terminal || canKillAgain) && (
          <Button
            variant="outline"
            size="sm"
            className="shrink-0 text-danger hover:text-danger"
            onClick={() => setConfirmId(run.id)}
          >
            <Skull className="size-4" /> {END_RUN}
          </Button>
        )}
        {(canRename || onCopyLink) && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="sm" className="shrink-0" aria-label={RUN_HEADER.MORE}>
                <span className="hidden sm:inline">{RUN_HEADER.MORE}</span>
                <ChevronDown className="hidden size-4 sm:inline" aria-hidden="true" />
                <MoreHorizontal className="size-5 sm:hidden" aria-hidden="true" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {canRename && (
                <DropdownMenuItem className="sm:hidden" onSelect={startRename}>
                  {RUN_COCKPIT.rename}
                </DropdownMenuItem>
              )}
              {onCopyLink && <DropdownMenuItem onSelect={onCopyLink}>Copy link to this run</DropdownMenuItem>}
            </DropdownMenuContent>
          </DropdownMenu>
        )}
        <KillRunDialog
          runId={confirmId}
          title={run.title?.trim() || run.task}
          onOpenChange={(o) => !o && setConfirmId(null)}
          onConfirm={onKill}
          bothWaysFolder={run.computer_folder?.direction === "both"}
        />
      </div>

      <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 text-sm">
        {paused ? (
          <RunStateBadge state={run.state} word={RUNS_ROW_WORD.PAUSED} tone="neutral" pulse={false} />
        ) : (
          <RunStateBadge state={run.state} word={health?.word ?? scheduledBadgeWord(run)} tone={health?.tone} pulse={health?.pulse} />
        )}
        {sentence && (
          <span data-testid="run-status-sentence" className="min-w-0 text-foreground [overflow-wrap:anywhere]">
            {sentence}
          </span>
        )}
        {pendingApprovalCount > 0 &&
          (onGoApprovals ? (
            <button
              type="button"
              onClick={onGoApprovals}
              className="rounded-md focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
            >
              {pendingChip}
            </button>
          ) : (
            pendingChip
          ))}
        <span className="font-mono text-xs text-foreground" title={run.repo}>
          {run.repo}
        </span>
        {run.workspace_path && (
          <span className="min-w-0 max-w-[220px] truncate font-mono text-xs text-muted-foreground" title={run.workspace_path}>
            {run.workspace_path}
          </span>
        )}
        {/* A FAILED run said nothing about WHY anywhere in the console — the agent's exit code was CLI-only
            (wardyn run --wait). */}
        {exitCode !== undefined && (
          <Chip tone={exitCode === 0 ? "neutral" : "danger"} mono>
            exit {exitCode}
          </Chip>
        )}
        {/* D9: the operator-facing reason a run failed: a start failure (a mount failure, etc.) that never gets an exit code, or why its agent ended.
            Independent of the exit chip: a run can show one, the other, both, or neither. Bare server text,
            no prefix — the state badge already says "Failed". The bare "exit code N" hint is the exit chip's own
            number again, so it is left out when the chip shows it. */}
        {run.failure_hint && run.failure_hint !== `exit code ${exitCode}` && (
          <Chip tone="danger" className="min-w-0 max-w-full" title={run.failure_hint}>
            <span className="block min-w-0 truncate">{run.failure_hint}</span>
          </Chip>
        )}
        {/* P-85: under the queued run's end sentence, when its wall preset changed or went while it waited. */}
        <WallPresetQueuedChanged preset={run.wall_preset} className="basis-full" />
        {run.model_provider_id && <RunProviderChip run={run} />}
        {run.model && <Chip tone="neutral" mono>{PROVIDER_MODELS.RUN_MODEL(run.model)}</Chip>}
        <ConfinementChip value={run.confinement_class} />
        {workload && (
          <Link
            to={`${view === "admin" ? "/admin" : ""}/workloads?${new URLSearchParams({ workload: workload.name, owner: workload.owner })}`}
            className="rounded-md focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
          >
            <Chip tone="neutral" className="gap-1">
              <Layers className="size-3" aria-hidden />
              {WORKLOAD_CHIP(workload.name)}
            </Chip>
          </Link>
        )}
        {/* 0.9 (M-RN-3 RS3): where a LOCAL run is. Neutral, and absent for a remote run, whose default
            place needs no chip (RN-Q14), so an ordinary run's header is what it was. */}
        {run.placement === "local" && (
          <Chip tone="neutral" className="gap-1">
            <Laptop className="size-3" aria-hidden />
            {RUN_PLACEMENT.CHIP(runnerLabel(run))}
          </Chip>
        )}
        {/* run.autonomy_level (#97) freezes the level resolveRunAutonomy capped this run at, at create time.
            Empty for a run under no profile, a profile with no rubric, or one created before this field
            existed. */}
        {run.autonomy_level && <AutonomyChip level={run.autonomy_level} />}
        {run.interactive && (
          <Chip tone="info" className="gap-1">
            <TerminalSquare className="size-3" />
            {run.state === "RUNNING" && canAttach ? "Interactive — attachable" : "Interactive"}
          </Chip>
        )}
        <span className="text-muted-foreground" aria-label={`${terminal || keptEnd ? "Total run time" : "Running for"} ${elapsed}`}>
          {terminal || keptEnd ? RUN_HEADER.RAN(elapsed, shortTime(endedAt)) : elapsed}
        </span>
        {/* #3034: the run's lifetime is two pill menus on the facts row, not a band under the header. */}
        {onLifetimeChanged && <RunEndsControls run={run} onChanged={onLifetimeChanged} />}
      </div>
    </div>
    {/* #1234: how a portal-launched run got here, one thin muted line directly
        under the header. Not a chip: a sentence reads better than a chip for a
        provenance fact. Absent for a self-launched run, so the page is what it
        was. The server names the portal (a revoked one keeps its name); when it
        cannot, the line still says a portal did it. */}
    {run.created_via && (
      <p data-testid="run-launched-via" className="break-words border-b border-border bg-card px-4 py-1 text-xs text-muted-foreground">
        {run.created_via_name ? RUN_FACTS.LAUNCHED_VIA(run.created_via_name) : RUN_FACTS.LAUNCHED_VIA_FALLBACK}
      </p>
    )}
    {/* Rename's edit row (#1197 L2): a FULL-WIDTH row under the header, matching the mock's own layout
        (packet:742, the heading's own slot replaced by a wrapping, width:100% form). */}
    {renaming && onRename && (
      <form
        className="flex flex-wrap items-center gap-2 border-b border-border bg-card px-4 py-2"
        onKeyDown={(e) => {
          if (e.key === "Escape") setRenaming(false);
        }}
        onSubmit={(e) => {
          e.preventDefault();
          // F5 (review round 2): an emptied draft is Cancel, not a "renamed
          // to blank" success — the mock's own handler only submits `if
          // (v)` (packet.js), and a false RENAMED toast for a clear the
          // operator likely did not intend is worse than a quiet close.
          if (draftTitle.trim()) onRename(draftTitle.trim());
          setRenaming(false);
        }}
      >
        <label htmlFor="run-rename-title" className="text-xs font-medium text-muted-foreground">
          Title
        </label>
        <Input
          id="run-rename-title"
          autoFocus
          maxLength={200}
          className="h-8 min-w-[240px] flex-1"
          value={draftTitle}
          onChange={(e) => setDraftTitle(e.target.value)}
        />
        <Button type="submit" size="sm">
          Save
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={() => setRenaming(false)}>
          Cancel
        </Button>
      </form>
    )}
    </>
  );
}
