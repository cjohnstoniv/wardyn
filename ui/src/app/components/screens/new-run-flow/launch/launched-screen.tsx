/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Launched: where a create lands, at ?launched=<id>. It reads the run by its id,
// so a reload shows the same screen and the draft is not involved. Starting shows
// an indeterminate bar; Waiting shows the place in line, since when and when the
// run gives up, and Cancel run cancels it after the kill confirm.

import * as React from "react";
import { Check } from "lucide-react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { toast } from "../../../../lib/account-toasts";
import { waitEnded } from "../../../../lib/api/core";
import { isKillStartedRefusal } from "../../../../lib/api/kill-started";
import { runs } from "../../../../lib/api/runs";
import { getErrorMessage } from "../../../../lib/format";
import { runHeadline } from "../../../../lib/types/runs";
import { useGuardedNavClick } from "../../../../lib/use-unsaved-guard";
import { Button, buttonVariants } from "../../../ui/button";
import { NR_LAUNCH, NR_LAUNCH_STALE } from "../../../wardyn/copy/new-run/launch";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { KillRunDialog } from "../../../wardyn/kill-run-dialog";
import { Chip, RunStateBadge } from "../../../wardyn/primitives";
import { ErrorState } from "../../../wardyn/states";
import { Refusal } from "../../../wardyn/refusal";
import { REFUSAL, RUN_NOT_FOUND } from "../../../wardyn/copy/refusal";
import { useRequestIdentity } from "../../../wardyn/operator-context";
import { newRunHref } from "../draft/new-run-url";
import { isDirty } from "../draft/draft-reducer";
import { useNewRunDispatch, useNewRunDraft, type LaunchedState, type NewRunScreenProps } from "../new-run-route";
import { givesUp, placeInLine, waitingBody, waitingSince, type LaunchedRun } from "./launched-model";
import { useLaunchedRun } from "./use-launched-run";
import { SCHEDULED_RUN } from "../../../wardyn/copy/scheduled-runs";
import { signInBody, startsLine } from "../../run-detail/scheduled-lines";
import { scheduledWait } from "../../runs/scheduled-state";
import { CANCEL_NOT_STARTED } from "../../../wardyn/copy/cancel-not-started";
import { END_RESULT_UNKNOWN, toastRunName } from "../../../wardyn/copy/run-lifetime";

/** The create this person just made for this run, or none: another person's, or another run's, is never shown. */
function createdFor(state: unknown, principal: string, runId: string): LaunchedRun | undefined {
  const s = state as Partial<LaunchedState> | null;
  return s?.created?.id === runId && s.owner === principal ? (s.created as LaunchedRun) : undefined;
}

export function LaunchedScreen({ location, go, draftFrom }: NewRunScreenProps) {
  return location.screen === "launched" ? <Launched runId={location.runId} draftFrom={draftFrom} startAnother={() => go({ screen: "start" })} /> : null;
}

function Launched({ runId, draftFrom, startAnother }: { runId: string; draftFrom: NewRunScreenProps["draftFrom"]; startAnother: () => void }) {
  const { principal } = useRequestIdentity();
  const router = useLocation();
  const created = React.useMemo(() => createdFor(router.state, principal, runId), [router.state, principal, runId]);
  const { run, failed, failMessage, now, reload, pool } = useLaunchedRun(runId, created);
  const draft = useNewRunDraft();
  const dispatch = useNewRunDispatch();
  const heading = React.useRef<HTMLHeadingElement>(null);
  const [killing, setKilling] = React.useState<string | null>(null);
  const [killFailed, setKillFailed] = React.useState("");
  // Which confirm was opened: it keeps its question while it is open, so a read that finds the run started cannot turn
  // a cancel that said nothing was set up into an End run under the press.
  const [killNotStarted, setKillNotStarted] = React.useState(false);

  // The create is done with the draft: what was typed does not come back. A draft edited while the create was out is
  // not the one that launched, so it stays.
  const owner = draft.owner;
  const keepDraft = !!(router.state as Partial<LaunchedState> | null)?.keepDraft;
  React.useEffect(() => {
    if (!keepDraft) dispatch({ type: "reset", owner });
  }, [dispatch, owner, keepDraft]);

  const loaded = run?.id === runId;
  const waiting = run?.state === "QUEUED";
  const starting = run !== null && run !== undefined && ["PENDING", "STARTING"].includes(run.state as string);
  const badge = waiting ? NR_LAUNCH.BADGE_WAITING : starting ? NR_LAUNCH.BADGE_STARTING : undefined;
  React.useEffect(() => {
    if (!loaded) return;
    heading.current?.focus();
  }, [loaded]);
  // Cancel run leaves with the waiting state; focus goes to the heading rather than to the body.
  const wasWaiting = React.useRef(false);
  React.useEffect(() => {
    if (wasWaiting.current && !waiting) heading.current?.focus();
    wasWaiting.current = waiting;
  }, [waiting]);

  // A pool wait's sentence is the create's last warning. The run page says why it waits in its own panel, so
  // carrying the create's copy there would show a second sentence that can differ once the wait has changed.
  const carried = created?.warnings ?? [];
  const launchWarnings = created?.state === "QUEUED" && created.queue && !scheduledWait(created) ? carried.slice(0, -1) : carried;
  // A kept draft goes with New Run, so every way out of this screen asks first, and one way leads back to it.
  const navigate = useNavigate();
  const leaveClick = useGuardedNavClick((to) => void navigate(to, { state: { launchWarnings } }));
  const backToDraft = keepDraft && isDirty(draft) && (
    <Link to={newRunHref({ screen: "review", view: "pretty" }, draftFrom)} className={buttonVariants({ variant: "outline", size: "sm" })}>
      {NR_SHARED.REVIEW_RUN}
    </Link>
  );

  // The server answered and has no such run: nothing to retry, so say so and leave through Runs.
  if (run === null) {
    return (
      <div className="flex justify-center">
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
          {backToDraft}
          <Link to="/runs" onClick={leaveClick("/runs")} className={buttonVariants({ size: "sm" })}>
            {RUN_NOT_FOUND.CTA}
          </Link>
        </Refusal>
      </div>
    );
  }
  if (failed && !loaded) {
    return <ErrorState as="h1" message={failMessage} onRetry={reload} />;
  }
  // UXR-48: the badge and the title, drawn as placeholders while the launched run loads, not a blank page.
  if (!loaded) {
    return (
      <section data-testid="launched-loading" aria-busy="true" className="flex flex-col items-center gap-4 text-center">
        <span className="h-5 w-16 animate-pulse rounded-full bg-muted motion-reduce:animate-none" />
        <span className="h-8 w-72 max-w-full animate-pulse rounded bg-muted motion-reduce:animate-none" />
      </section>
    );
  }

  const queue = run.queue;
  // A scheduled run waits for its time, not for a place in line: it says when it starts and what is checked then.
  const scheduled = queue && scheduledWait(run);
  const body = scheduled
    ? undefined
    : waiting ? queue && waitingBody(queue.reason, pool, queue.limit_sentence) : starting ? NR_LAUNCH.STARTING_BODY : undefined;
  // notStarted is the confirm's own mode when it was opened: a cancel that said nothing was set up asks the server to
  // end the run only while it has not started, and a run that started since this screen last read it is left running.
  const kill = async (id: string, notStarted: boolean) => {
    setKilling(null);
    setKillFailed("");
    try {
      await (notStarted ? runs.killRun(id, { notStarted: true }) : runs.killRun(id));
      reload();
    } catch (e) {
      if (isKillStartedRefusal(e)) {
        toast.info(CANCEL_NOT_STARTED.STARTED(toastRunName(run)), { description: CANCEL_NOT_STARTED.STARTED_NEXT });
        reload();
      } else if (waitEnded(e)) {
        toast.info(END_RESULT_UNKNOWN);
        reload();
      } else setKillFailed(getErrorMessage(e));
    }
  };

  return (
    <section className="flex flex-col items-center gap-4 text-center">
      {badge && <span
        aria-hidden="true"
        className={waiting
          ? "grid size-[54px] place-items-center rounded-full border border-info/40 bg-info-subtle text-[22px] text-info"
          : "grid size-[54px] place-items-center rounded-full border border-success/40 bg-success-subtle text-success"}
      >
        {waiting ? "…" : <Check className="size-[26px]" />}
      </span>}
      {badge ? <Chip tone={waiting ? "info" : "success"}>{badge}</Chip> : <RunStateBadge state={run.state} />}
      <h1 ref={heading} tabIndex={-1} className="text-display outline-none">{runHeadline(run)}</h1>
      {failed && (
        <p role="status" data-testid="launched-stale" className="text-meta text-muted-foreground">
          {NR_LAUNCH_STALE}
        </p>
      )}
      {body && <p className="text-muted-foreground">{body}</p>}
      {queue && scheduled === "scheduled" && (
        <div data-testid="launched-scheduled" className="flex flex-col gap-1">
          {startsLine(queue) && <p>{startsLine(queue)}</p>}
          <p className="text-muted-foreground">{SCHEDULED_RUN.PAGE_NOTE}</p>
        </div>
      )}
      {queue && scheduled === "sign_in" && signInBody(queue) && <p className="text-muted-foreground">{signInBody(queue)}</p>}
      {starting && (
        <div role="progressbar" aria-label={NR_LAUNCH.BADGE_STARTING} className="my-4 h-[3px] w-[260px] overflow-hidden bg-muted">
          <div className="h-full w-full animate-pulse rounded-full bg-primary motion-reduce:animate-none" />
        </div>
      )}
      {waiting && (
        <div className="my-4 grid w-full gap-3.5 rounded-lg border border-border bg-card p-4 text-left sm:grid-cols-3">
          {queue && !scheduled && (
            <dl className="contents">
              <div>
                <dt className="text-xs text-muted-foreground">{NR_LAUNCH.POSITION}</dt>
                <dd className="font-medium">{placeInLine(queue)}</dd>
              </div>
              <div>
                <dt className="text-xs text-muted-foreground">{NR_LAUNCH.WAITING_SINCE}</dt>
                <dd className="font-medium">{waitingSince(queue.queued_at, now)}</dd>
              </div>
              <div>
                <dt className="text-xs text-muted-foreground">{NR_LAUNCH.GIVES_UP}</dt>
                <dd className="font-medium">{givesUp(queue.deadline_at, now)}</dd>
              </div>
            </dl>
          )}
          <Button type="button" variant="outline" className="col-span-full border-danger/30 bg-danger-subtle text-danger hover:bg-danger-subtle hover:text-danger dark:border-danger/30 dark:bg-danger-subtle dark:hover:bg-danger-subtle" onClick={() => { setKillNotStarted(!!scheduled || !!queue?.start_at); setKilling(run.id); }}>
            {NR_LAUNCH.CANCEL_RUN}
          </Button>
        </div>
      )}
      {killFailed && (
        <p role="alert" className="text-sm text-danger">
          {killFailed}
        </p>
      )}
      <div className="flex flex-wrap justify-center gap-2">
        <Button type="button" variant="outline" onClick={startAnother}>
          {NR_LAUNCH.START_ANOTHER}
        </Button>
        {backToDraft}
        <Link to={`/runs/${encodeURIComponent(run.id)}`} state={{ launchWarnings }} onClick={leaveClick(`/runs/${encodeURIComponent(run.id)}`)} className={buttonVariants()}>
          {NR_LAUNCH.VIEW_RUN}
        </Link>
      </div>
      <KillRunDialog runId={killing} title={run.title?.trim() || run.task} onOpenChange={(open) => !open && setKilling(null)} onConfirm={(id) => void kill(id, killNotStarted)} notStarted={killNotStarted} />
    </section>
  );
}
