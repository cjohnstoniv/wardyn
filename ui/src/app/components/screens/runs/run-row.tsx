/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #1197 L3 — the D2 row: one anatomy everywhere (design.md §1). A glyph, the
// title (a real link, §5), a muted meta line, the status word, and at most
// one action button. Review and Sign in both resolve to the SAME place —
// the run's own cockpit (its decision card, or the sign-in door already on
// the run header) — so the action navigates there too, but design.md §5 is
// explicit: "the single action is a sibling <button>", not a second link
// (also keeps it out of getByRole("link") queries elsewhere on the page —
// the shell's own "Review" link, model-access-copy.ts's BANNER.REVIEW,
// shares the word).
import * as React from "react";
import { Link, useNavigate } from "react-router-dom";
import { toast } from "../../../lib/account-toasts";
import type { AgentRun } from "../../../lib/types";
import { isTerminalRunState } from "../../../lib/types/runs";
import { formatDuration, relativeTime } from "../../../lib/format";
import { OpenInUserViewMenu, runPath, useConsoleMode } from "../../wardyn/console-view";
import { ownerLabel } from "../../wardyn/copy/console-view";
import { useOperator, usePrincipal } from "../../wardyn/operator-context";
import { Button } from "../../ui/button";
import { Chip, RunStateBadge } from "../../wardyn/primitives";
import { repoLabel, rowHeadline, WorkspaceNamesContext } from "./board-groups";
import { glyphKindFor, RowGlyph } from "./row-glyph";
import { isPausedRun, rowPresentation, waitingSignInPresentation } from "./runs-model";
import { mayReadSignIn } from "../run-detail/sign-in-run";
import { RUNS_ROW_ACTION, RUNS_ROW_WORD } from "../../wardyn/copy/runs-landing";
import { serviceBadge } from "../../wardyn/copy/run-service";
import { SCHEDULED_RUN } from "../../wardyn/copy/scheduled-runs";
import { scheduledMeta, signInTimedOut } from "./scheduled-state";
import { REVIVE, REVIVING, toastRunName } from "../../wardyn/copy/run-lifetime";
import { CANCEL_NOT_STARTED } from "../../wardyn/copy/cancel-not-started";
import { reviveWithToasts } from "./revive-run";
import { RUNNER_OFFLINE_WORD, runnerLabel, runOnChip } from "../../../lib/nav-copy";

// Lazy: the read loop is for the rare sign-in row, so it stays out of the entry
// chunk. The gate (sign-in-run) is eager, and decides whether this loads at all.
const RowSignInProbe = React.lazy(() => import("../run-detail/row-sign-in-probe"));
// Lazy for the same reason: the confirm is for the rare scheduled row.
const CancelRunDialog = React.lazy(() => import("../run-detail/cancel-run-dialog"));

function metaLine(run: AgentRun, adminView: boolean, own: boolean, names: Readonly<Record<string, string>>): string {
  const parts: string[] = [repoLabel(run, names).text];
  // UXR-31: a VM run says which kind; a container run says nothing, as before.
  if (run.machine_kind === "macos_vm") parts.push(RUNS_ROW_WORD.MACOS_VM);
  else if (run.machine_kind === "linux_vm") parts.push(RUNS_ROW_WORD.LINUX_VM);
  // 0.9 (M-RN-3 RS8): a local run names its computer, and says so while it is offline, in neutral words in
  // the meta line; the row's hue, word and action are rowPresentation's and unchanged.
  if (run.placement === "local") {
    parts.push(runOnChip(runnerLabel(run)));
    if (run.runner_online === false) parts.push(RUNNER_OFFLINE_WORD);
  }
  if (adminView) parts.push(ownerLabel(run.created_by, own));
  // A lease-ended run (lost_reason "ended") has no ended_at — its
  // own end time is lost_at (runs-model.ts's endedAtMs makes the same
  // choice, for the same reason) — so without this it still reads "started
  // …" like a live run, even though rowPresentation already renders it grey.
  // After the grace the cleanup sets ended_at too, but the run ended at lost_at, so that wins.
  const endedIso = (run.lost_reason === "ended" ? run.lost_at : undefined) ?? run.ended_at;
  const scheduled = scheduledMeta(run);
  if (signInTimedOut(run)) {
    // The sentence replaces the times: the run never started, so "ended … · ran …" would say otherwise.
    parts.push(SCHEDULED_RUN.SIGN_IN_TIMED_OUT);
  } else if (scheduled) {
    parts.push(scheduled);
  } else if (endedIso) {
    parts.push(`ended ${relativeTime(endedIso)} · ran ${formatDuration(Date.parse(endedIso) - Date.parse(run.created_at))}`);
  } else {
    parts.push(`started ${relativeTime(run.created_at)}`);
  }
  return parts.join(" · ");
}

export function RunRow({ run }: { run: AgentRun }) {
  const navigate = useNavigate();
  const workspaceNames = React.useContext(WorkspaceNamesContext);
  const view = useConsoleMode();
  const adminView = view === "admin";
  const principal = usePrincipal();
  const own = !!principal && run.created_by === principal;
  // M2 D4: the one row read, for this viewer's own RUNNING sign-in runs only. An
  // attention row or a lease-ended run already says what it needs to. A failed
  // read draws nothing.
  const operator = useOperator();
  const eligible = mayReadSignIn(run, principal, operator) && !run.attention && run.lost_reason !== "ended";
  const [waitingSignIn, setWaitingSignIn] = React.useState(false);
  const p = eligible && waitingSignIn ? waitingSignInPresentation() : rowPresentation(run, adminView);
  const glyph = glyphKindFor(p.hue, p.word, run.state);
  const title = rowHeadline(run);
  const href = runPath(view, run.id);
  // F1 (#1197 L5, PR #1317 review): Revive is the one row action that acts
  // IN PLACE rather than navigating — Review/Sign-in both open the run's own
  // cockpit, but "Revive moves it to Running" (design.md's own L5 row) means
  // right here, on the board, with the next poll redrawing the row.
  const [reviving, setReviving] = React.useState(false);
  const revive = async (e: React.MouseEvent) => {
    e.stopPropagation();
    setReviving(true);
    try {
      await reviveWithToasts(run.id, "Couldn't revive this run");
    } finally {
      setReviving(false);
    }
  };
  const [cancelling, setCancelling] = React.useState(false);
  // The Cancel confirm says nothing was set up, which holds only while the run waits: a poll that finds it started closes
  // the confirm and says so, and the End run confirm on its page is the one that warns what ending it tears down. A run
  // that ended while the confirm was open has no End run: the confirm closes and the row says how it ended.
  const waiting = run.state === "QUEUED";
  const ended = isTerminalRunState(run.state);
  React.useEffect(() => {
    if (!cancelling || waiting) return;
    setCancelling(false);
    if (!ended) toast.info(CANCEL_NOT_STARTED.STARTED(toastRunName({ title })), { description: CANCEL_NOT_STARTED.STARTED_NEXT });
  }, [cancelling, waiting, ended, title]);
  const actionLabel =
    p.action === "review"
      ? RUNS_ROW_ACTION.REVIEW
      : p.action === "sign-in"
        ? RUNS_ROW_ACTION.SIGN_IN
        : p.action === "take-over"
          ? RUNS_ROW_ACTION.TAKE_OVER
          : p.action === "cancel"
            ? SCHEDULED_RUN.CANCEL_RUN
            : p.action === "revive"
              ? reviving
                ? REVIVING
                : REVIVE
              : null;
  const meta = metaLine(run, adminView, own, workspaceNames);
  // A live service says its health in place of "Running". Unhealthy is a warning chip on the same row, under Running:
  // a report is not a request, so the row never moves to Needs you or borrows its glyph.
  const health = p.word === RUNS_ROW_WORD.RUNNING ? serviceBadge(run) : undefined;

  return (
    <div
      data-testid="run-row"
      data-attention={p.needsYou ? "needs-you" : undefined}
      // §5/mock (:176, .frame.phone/max-width:640px): below `sm` (640px) the
      // side column moves under the title instead of shrinking it to 0 —
      // mobile-first here (base = narrow, `sm:` = the desktop 3-column grid).
      className="grid grid-cols-[auto_minmax(0,1fr)] items-start gap-x-2.5 gap-y-0.5 border-t border-border px-3 py-2.5 first:border-t-0 hover:bg-surface-2/60 cursor-pointer sm:grid-cols-[auto_minmax(0,1fr)_auto]"
      onClick={(e) => {
        // §5: the row itself is not role=button (no nested interactive
        // widget) — this is a pointer-only convenience the mock's own row
        // also offers (:573,:866). A real link/button inside handles its
        // own click and navigation; skip so this doesn't double-fire it.
        if ((e.target as HTMLElement).closest("a,button")) return;
        void navigate(href);
      }}
    >
      <span className="pt-0.5">
        <RowGlyph hue={p.hue} kind={glyph} />
      </span>
      <div className="min-w-0">
        <Link to={href} className="block text-sm font-medium text-foreground hover:underline sm:truncate">
          {title}
        </Link>
        <div className="text-meta text-muted-foreground sm:truncate" title={meta}>
          {meta}
        </div>
      </div>
      <div className="col-start-2 flex flex-wrap items-center justify-start gap-2 text-left sm:col-auto sm:flex-col sm:items-end sm:justify-normal sm:gap-1 sm:text-right">
        {/* #3039: the run header's own pill, so a row and its page say the same thing. An attention row keeps an amber
            chip, because "Needs you" is not a run state; a lease-ended RUNNING run is over, so it gets a neutral one. */}
        <span className="sm:whitespace-nowrap">
          {p.hue === "amber" ? (
            <Chip tone="warning" dot>
              {p.word}
            </Chip>
          ) : run.lost_reason === "ended" ? (
            <Chip tone="neutral">{p.word}</Chip>
          ) : health ? (
            <RunStateBadge state={run.state} word={health.word} tone={health.tone} pulse={health.pulse} />
          ) : isPausedRun(run) && p.word === RUNS_ROW_WORD.PAUSED ? (
            <RunStateBadge state={run.state} word={p.word} tone="neutral" pulse={false} />
          ) : (
            <RunStateBadge state={run.state} word={p.word} />
          )}
        </span>
        {/* The held-count subline (design.md §2.2) — its own line under the
            status word, always muted (the word already carries the hue). */}
        {p.subword && <span className="text-meta text-muted-foreground sm:whitespace-nowrap">{p.subword}</span>}
        {/* M-7 (admin-member-modes-design.md §4.6/§6): the admin's own run,
            seen in the Admin view, carries a switch link to its own User-view
            cockpit — the Admin view has no personal doors of its own. Not
            the row's "action" (that stays Review/Sign-in only); a separate,
            always-available navigation affordance. */}
        {adminView && own && <OpenInUserViewMenu runId={run.id} />}
        {actionLabel && (
          <Button
            size="sm"
            variant="outline"
            className="h-7 shrink-0"
            disabled={p.action === "revive" && reviving}
            // The visible word first, then which run it acts on, so a list of buttons is not N copies of "Review".
            aria-label={`${actionLabel}: ${title}`}
            onClick={(e) => {
              e.stopPropagation();
              if (p.action === "revive") void revive(e);
              else if (p.action === "cancel") setCancelling(true);
              // Review lands on the decision, not on an Overview with nothing to decide.
              else void navigate(p.action === "review" ? `${href}?tab=approvals` : href);
            }}
          >
            {actionLabel}
          </Button>
        )}
      </div>
      {cancelling && waiting && (
        <React.Suspense fallback={null}>
          <CancelRunDialog runId={run.id} title={title} onClose={() => setCancelling(false)} />
        </React.Suspense>
      )}
      {eligible && (
        <React.Suspense fallback={null}>
          <RowSignInProbe runId={run.id} onChange={setWaitingSignIn} />
        </React.Suspense>
      )}
    </div>
  );
}

export function RunRowList({ runs }: { runs: AgentRun[] }) {
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-card">
      {runs.map((run) => (
        <RunRow key={run.id} run={run} />
      ))}
    </div>
  );
}
