/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// RL-15 (#580, #1197 L5) — the run page's ONE lifetime banner (long-holds
// design rev 4 §2.3/§3/§4.1, mock "Before and at the end" / "Paused, and
// lost then revived"). Exactly one of Lost, Ended, Paused or the 24h/1h/10m
// warning renders at a time — they describe mutually exclusive server facts
// (lost_reason, paused_at, the ends_at countdown), never a client-side mode
// switch. The tightened note (F19, PR #1317 review) is a separate "why did
// this change" fact and DOES render alongside whichever of those is primary —
// see renderPrimary below, which the terminal guard and the tightened note
// both wrap, rather than joining the same if/else chain.
import * as React from "react";
import { toast } from "../../../lib/account-toasts";
import type { ApprovalRequest, RunDetail } from "../../../lib/types";
import { isTerminalRunState } from "../../../lib/types";
import { audit as auditApi } from "../../../lib/api/audit";
import { runs as runsApi } from "../../../lib/api/runs";
import { getExpectedPrincipal, waitEnded } from "../../../lib/api/core";
import { absoluteTime, getErrorMessage } from "../../../lib/format";
import { useOperator, usePrincipal } from "../../wardyn/operator-context";
import { Button } from "../../ui/button";
import { KillRunDialog } from "../../wardyn/kill-run-dialog";
import * as RL from "../../wardyn/copy/run-lifetime";
import { RUN_PAUSED } from "../../wardyn/copy/run-paused";
import { LOCAL_RUN, runnerLabel } from "../../wardyn/copy/runners";
import { elevationCapAt, keptUntilText, weekdayClock } from "./run-ends-row";
import { ChangeEndDialog } from "./change-end-dialog";
import { reviveWithToasts } from "../runs/revive-run";
import { ElevationRequestDialog } from "../elevation/elevation-request-dialog";
import { Notice } from "../../wardyn/notice";

// Same three thresholds the board row's own chip warns at (runs-model.ts).
function endsWarningStageNow(run: RunDetail): RL.EndsWarningStage | null {
  const end = elevationCapAt(run) ?? run.ends_at;
  const approxLeaseMs = end ? Date.parse(end) - Date.parse(run.created_at) : 0;
  return RL.endsWarningStage(end, Date.now(), approxLeaseMs);
}

// Claude Code continues its conversation on revive; every other harness
// starts a new session with just its files back (design.md §4, LOST_BODY_*).
function isClaudeCode(agent: string): boolean {
  return agent === "claude-code" || agent === "claude_code";
}

// F8 (PR #1317 review): one shared `busy` boolean made EVERY button read
// "Reviving…" while any of the four actions below was in flight — clicking
// Extend on the Lost banner relabelled Revive too. Track WHICH action is
// running instead.
type Action = "revive" | "extend" | "endRun" | "resume" | null;

// Whether a local run lost to an outage or a reboot was stopped LATE: its runner came back with the network still on and
// the org had it stopped then (a run.containment.reassert row with containment "late"). Only that row tells the
// two stopped sentences apart, so it is read for a local outage-lost run alone.
//
// null means "not read yet" (or read for a different loss than this one): the banner stays silent. "failed" means the
// read was made and failed: the stop's timing is unknown, so the banner keeps its title and its actions but claims
// neither sentence. Only a read that succeeded may answer false, because false is what lets the banner say the stop
// was on time. A late row counts only
// when it names this loss (its lost_at is the run's current one), so a row left by an earlier loss of a revived run
// proves nothing about this one.
function useStoppedLate(run: RunDetail): boolean | "failed" | null {
  const applies = run.placement === "local" && (run.lost_reason === "outage" || run.lost_reason === "reboot");
  const loss = `${run.id}@${run.lost_at ?? ""}`;
  const [read, setRead] = React.useState<{ loss: string; late: boolean | "failed" } | null>(null);
  React.useEffect(() => {
    if (!applies) return;
    let live = true;
    const lostAt = Date.parse(run.lost_at ?? "");
    auditApi
      .listAudit(run.id, { action: "run.containment.reassert" })
      .then(
        (rows) =>
          live &&
          setRead({
            loss,
            late: rows.some((r) => r.data?.containment === "late" && Date.parse(String(r.data?.lost_at)) === lostAt),
          }),
      )
      .catch(() => live && setRead({ loss, late: "failed" }));
    return () => {
      live = false;
    };
  }, [applies, run.id, run.lost_at, run.runner_online, loss]);
  return applies && read?.loss === loss ? read.late : null;
}

export function RunLifetimeBanner({
  run,
  pending,
  onChanged,
  containmentPending = false,
}: {
  run: RunDetail;
  pending: ApprovalRequest[];
  onChanged: () => void;
  /** The runner holds the run as containment pending: its proxy is not proven stopped, so no stopped sentence. */
  containmentPending?: boolean;
}) {
  const [action, setAction] = React.useState<Action>(null);
  // The last action's failure, under the banner until the next action: a toast alone was gone before it could be
  // read, and the banner's buttons stay to try again.
  // A failed resume belongs to the pause it was sent for (pause), and is not shown once the fetched record no longer
  // holds that pause: the run has resumed, or been paused again. Every other action's failure carries none.
  const [failureState, setFailureState] = React.useState<{ text: string; pause?: string } | null>(null);
  const setFailure = React.useCallback((text: string | null) => setFailureState(text === null ? null : { text }), []);
  // Only an active pause counts: a run that was lost keeps its paused_at, but its banner offers Revive, not Resume.
  const activePause = run.state === "RUNNING" && !!run.paused_at && !run.lost_at && !run.lost_reason;
  const pauseKey = activePause ? `${run.paused_at}|${run.paused_reason ?? ""}` : "";
  const failure = failureState === null || (failureState.pause !== undefined && failureState.pause !== pauseKey) ? null : failureState.text;
  React.useEffect(() => {
    setFailureState((f) => (f?.pause !== undefined && f.pause !== pauseKey ? null : f));
  }, [pauseKey]);
  // The stage and end it was dismissed at: a later stage or an extended end warns again.
  const [dismissed, setDismissed] = React.useState<string | null>(null);
  const [changeOpen, setChangeOpen] = React.useState(false);
  // UXR-15: End run asks first, through the same confirm as the header's Kill.
  const [confirmEnd, setConfirmEnd] = React.useState(false);
  const [requestOpen, setRequestOpen] = React.useState(false);
  const operator = useOperator();
  const principal = usePrincipal();
  // F16 (PR #1317 review): every action here is owner-or-super-admin on the
  // server (run_revive.go, run_pause.go, run_end_wait.go) — a security admin
  // looking at a foreign run must not be offered a button that always 403s.
  const canAct = operator || run.created_by === principal;
  // A request for elevation is made for whoever sends it, so only the run's owner is offered one for this run.
  const isOwner = run.created_by === principal;
  // R2-3 (PR #1317 round-2 review): the SAME formula run-ends-row.tsx's own
  // Change…/Set an end… gate uses — Change end… (and its dialog's No end
  // option) needs the captured user_changes_limits gate too, not just
  // ownership; the server refuses an earlier end or No end without it
  // (run_end_wait.go), regardless of who is asking.
  const limits = run.run_limits;
  const mayChange = canAct && (operator || !!limits?.user_changes_limits);
  const allowNoEnd = canAct && !run.lifetime_cap_at && (operator || !!limits?.allow_no_end);

  const revive = async () => {
    setAction("revive");
    setFailure(null);
    try {
      if (await reviveWithToasts(run.id, "Couldn't revive this run", undefined, setFailure)) onChanged();
    } finally {
      setAction(null);
    }
  };

  // A run with no end has nothing to extend: an end of now plus a day would shorten its life.
  const canExtend = !!run.ends_at;
  const extend = async (ms: number) => {
    setAction("extend");
    setFailure(null);
    try {
      const base = run.ends_at && Date.parse(run.ends_at) > Date.now() ? Date.parse(run.ends_at) : Date.now();
      await runsApi.setRunEndAndWait(run.id, { endsAt: new Date(base + ms).toISOString() });
      onChanged();
    } catch (err) {
      setFailure(`Couldn't extend this run: ${getErrorMessage(err)}`);
    } finally {
      setAction(null);
    }
  };

  // "Extend and revive" (mock, Ended state): a lease-ended run needs a new,
  // future end before a revive request can succeed — extendRefusal would
  // otherwise 400 on an end still in the past. Uses the run's own captured
  // default when it has one, falling back to a day (the same span the
  // warning banner's own "Extend 1 day" always offers).
  const extendAndRevive = async () => {
    setAction("revive");
    // The revive waits on the end change: it goes out as the person who clicked, never as whoever signs in meanwhile.
    const person = getExpectedPrincipal();
    setFailure(null);
    try {
      const defaultMs = (run.run_limits?.default_end_sec ?? 24 * 60 * 60) * 1000;
      try {
        await runsApi.setRunEndAndWait(run.id, { endsAt: new Date(Date.now() + defaultMs).toISOString() });
      } catch (err) {
        setFailure(`Couldn't extend and revive this run: ${getErrorMessage(err)}`);
        return;
      }
      await reviveWithToasts(run.id, "Couldn't extend and revive this run", person, setFailure);
      // The end has moved whatever the revive did, so the page re-reads either way.
      onChanged();
    } finally {
      setAction(null);
    }
  };

  const endRun = async () => {
    setAction("endRun");
    setFailure(null);
    try {
      await runsApi.killRun(run.id);
      toast.success(RL.ENDING(RL.toastRunName(run)));
      onChanged();
    } catch (err) {
      if (waitEnded(err)) {
        toast.info(RL.END_RESULT_UNKNOWN);
        onChanged();
      } else setFailure(`${RL.COULDNT_END(RL.toastRunName(run))}: ${getErrorMessage(err)}`);
    } finally {
      setAction(null);
    }
  };

  const resume = async () => {
    setAction("resume");
    setFailure(null);
    // The pause this resume is for, taken now: the record may move on while the request is out.
    const pause = pauseKey;
    try {
      await runsApi.resumeRun(run.id);
      onChanged();
    } catch (err) {
      setFailureState({ text: `Couldn't resume this run: ${getErrorMessage(err)}`, pause });
    } finally {
      setAction(null);
    }
  };

  const busy = action !== null;
  const stoppedLate = useStoppedLate(run);
  const local = run.placement === "local";
  const runner = runnerLabel(run);

  // renderPrimary — the Lost/Ended/Paused/warning priority chain, as its own
  // function (not a component-level early return) so the tightened note
  // below can still render alongside whichever of these wins (F19).
  function renderPrimary(): React.ReactNode {
    // ---- A local run its runner lost contact with, whatever the lost reason (RS4b/c/d, RN3-D6): what the runner did, as it reported it ----
    // The remote sentences say Wardyn was unreachable; for a computer that went offline that is false, and
    // whether the network was stopped is the runner's report, not Wardyn's own act. Chosen from server facts
    // only: the runner's liveness and the late-stop row, never elapsed time.
    if (local && (run.lost_reason === "outage" || run.lost_reason === "reboot")) {
      // Only a runner that is known to be connected can have confirmed the stop. One reported offline cannot, and one the
      // server cannot report on (WARDYN_HA: this replica may not hold its connection) is neither: it keeps Revive and
      // Extend, since they are the only way to act, and a revive the server cannot serve says why.
      const offline = run.runner_online === false && stoppedLate !== true;
      const unknown = run.runner_online === undefined && stoppedLate !== true;
      // Online and the late-stop row not read yet: say nothing rather than the wrong stopped sentence. A read that
      // failed is different: the title and Revive / Extend / End run stay (they are the only way to act on the run),
      // and only the on-time / late sentence is left out.
      if (!offline && !unknown && stoppedLate === null) return null;
      const seen = run.runner_last_seen_at ? absoluteTime(run.runner_last_seen_at) : "—";
      const copyOut = run.kept_copy_out === true;
      return (
        <Banner
          data-testid={unknown ? "run-lifetime-local-unknown" : offline ? "run-lifetime-local-lapse" : "run-lifetime-local-stopped"}
          tone="danger"
          title={unknown ? LOCAL_RUN.UNKNOWN_TITLE(runner) : offline ? LOCAL_RUN.LAPSE_TITLE(runner) : LOCAL_RUN.STOPPED_TITLE}
          body={
            unknown
              ? LOCAL_RUN.UNKNOWN_BODY(runner, seen)
              : offline
                ? LOCAL_RUN.LAPSE_BODY(runner, seen)
                : containmentPending
                  ? undefined
                  : copyOut
                    ? LOCAL_RUN.COPY_OUT_BODY(runner)
                    : stoppedLate === "failed"
                      ? undefined
                      : stoppedLate
                        ? LOCAL_RUN.STOPPED_LATE(runner)
                        : LOCAL_RUN.STOPPED_BODY(runner)
          }
        >
          {offline && <p className="mt-1 text-xs text-muted-foreground">{LOCAL_RUN.REVIVE_WHEN_BACK(runner)}</p>}
          {canAct && (
            <div className="mt-2.5 flex flex-wrap gap-2">
              {!offline && (
                <>
                  {!copyOut && (
                    <Button size="sm" onClick={() => void revive()} disabled={busy}>
                      {action === "revive" ? RL.REVIVING : RL.REVIVE}
                    </Button>
                  )}
                  {canExtend && (
                    <Button size="sm" variant="outline" onClick={() => void extend(24 * 60 * 60 * 1000)} disabled={busy}>
                      {RL.ENDS_EXTEND}
                    </Button>
                  )}
                </>
              )}
              <Button size="sm" variant="outline" onClick={() => setConfirmEnd(true)} disabled={busy}>
                {RL.END_RUN}
              </Button>
            </div>
          )}
        </Banner>
      );
    }

    // ---- Lost (reboot / outage): kept, no network, Revive as the owner ----
    if (run.lost_reason === "reboot" || run.lost_reason === "outage") {
      const outage = run.lost_reason === "outage";
      // A node restart on Kubernetes keeps only what a drive holds, so there is nothing to revive. A run lost
      // to an outage there keeps its agent pod and can be.
      const k8s = !outage && run.runner_target === "k8s";
      return (
        <Banner data-testid="run-lifetime-lost" tone="danger" title={RL.LOST_TITLE} body={outage || k8s ? undefined : run.ends_at ? RL.lostBody(weekdayClock(run.ends_at)) : undefined}>
          {k8s ? (
            <p className="mt-1 text-xs text-muted-foreground">{RL.LOST_K8S}</p>
          ) : outage ? (
            // F5 (PR #1317 review): the design gives the outage its own single
            // sentence (LOST_OUTAGE) — nothing rebooted, so LOST_BODY's "the
            // machine it ran on restarted" and the harness-continuity line
            // (which answers a question about a restart that never happened)
            // both give way to it, rather than all three stacking as
            // contradictory sentences.
            <p className="mt-1 text-xs text-muted-foreground">{RL.LOST_OUTAGE}</p>
          ) : (
            <p className="mt-1 text-xs text-muted-foreground">{isClaudeCode(run.agent) ? RL.LOST_BODY_CLAUDE : RL.LOST_BODY_OTHER}</p>
          )}
          {canAct && (
            <div className="mt-2.5 flex flex-wrap gap-2">
              {!k8s && (
                <>
                  <Button size="sm" onClick={() => void revive()} disabled={busy}>
                    {action === "revive" ? RL.REVIVING : RL.REVIVE}
                  </Button>
                  {canExtend && (
                    <Button size="sm" variant="outline" onClick={() => void extend(24 * 60 * 60 * 1000)} disabled={busy}>
                      {RL.ENDS_EXTEND}
                    </Button>
                  )}
                </>
              )}
              <Button size="sm" variant="outline" onClick={() => setConfirmEnd(true)} disabled={busy}>
                {RL.END_RUN}
              </Button>
            </div>
          )}
        </Banner>
      );
    }

    // ---- Ended: the lease ran out; kept for the grace, Extend + revive or End ----
    if (run.lost_reason === "ended") {
      // R2-2 (PR #1317 round-2 review, F9 rejected): a task (non-interactive)
      // run's agent ran once at dispatch — reviveEligible always refuses one
      // ("task run's agent cannot be started again", run_revive.go), and
      // run_end_wait.go is explicit that extending an already-ended run
      // changes nothing observable (no network, no revive, no extra file
      // time — the grace is counted from lost_at, not from a later PATCH).
      // Offering Extend here would be a button that does nothing; End run is
      // the only real action left.
      // Past its maximum lifetime the run only waits out its files: a revival is refused, so none is offered.
      const pastCap = !!run.lifetime_cap_at && Date.parse(run.lifetime_cap_at) <= Date.now();
      const keptBody = run.kept_until ? RL.endedBody(keptUntilText(run.kept_until)) : RL.ENDED_BODY_NO_DATE;
      const pastCapBody = run.kept_until ? RL.endedPastCapBody(keptUntilText(run.kept_until)) : RL.ENDED_PAST_CAP_BODY_NO_DATE;
      return (
        <Banner
          data-testid="run-lifetime-ended"
          tone="plain"
          title={RL.ENDED_TITLE}
          body={run.interactive ? (pastCap ? pastCapBody : keptBody) : RL.ENDED_BODY_TASK}
        >
          {canAct && (
            <div className="mt-2.5 flex flex-wrap gap-2">
              {run.interactive && !pastCap && (
                <Button size="sm" onClick={() => void extendAndRevive()} disabled={busy}>
                  {RL.ENDED_EXTEND_AND_REVIVE}
                </Button>
              )}
              <Button size="sm" variant="outline" onClick={() => setConfirmEnd(true)} disabled={busy}>
                {RL.END_RUN}
              </Button>
            </div>
          )}
        </Banner>
      );
    }

    // ---- Paused: frozen because nobody is there, or on an open request ----
    if (run.paused_at) {
      if (run.paused_reason === "waiting") {
        // ApprovalRequest.expires_at (#567): min(requested_at + wait, ends_at),
        // computed server-side from the run row — the earliest one open is the
        // moment this pause itself gives up.
        const until = pending
          .map((p) => p.expires_at)
          .filter((v): v is string => !!v)
          .sort()[0];
        return (
          <Banner data-testid="run-lifetime-paused" tone="plain" title={RL.PAUSED_WAITING_TITLE} body={until ? RL.pausedWaitingBody(weekdayClock(until)) : undefined}>
            {canAct && (
              <div className="mt-2.5">
                <Button size="sm" onClick={() => void resume()} disabled={busy}>
                  {RL.RESUME_NOW}
                </Button>
              </div>
            )}
          </Banner>
        );
      }
      // A person's pause, and the Resume that is starting a stopped agent again: none of them is idle time.
      const byPerson = {
        manual: { title: RUN_PAUSED.MANUAL_TITLE, body: RUN_PAUSED.MANUAL_BODY },
        stopped: { title: RUN_PAUSED.STOPPED_TITLE, body: RUN_PAUSED.STOPPED_BODY },
        resuming: { title: RUN_PAUSED.RESUMING_TITLE, body: RUN_PAUSED.RESUMING_BODY },
      }[run.paused_reason as "manual" | "stopped" | "resuming"];
      if (byPerson) {
        return (
          <Banner data-testid="run-lifetime-paused" tone="plain" title={byPerson.title} body={byPerson.body}>
            {canAct && (
              <div className="mt-2.5">
                <Button size="sm" onClick={() => void resume()} disabled={busy}>
                  {RL.RESUME_NOW}
                </Button>
              </div>
            )}
          </Banner>
        );
      }
      // F14 (PR #1317 review): the server never pauses an idle run sooner than
      // pauseDelayFloor (630s), even under a profile that sets less — showing
      // the raw setting understated how long it actually takes.
      const minutes = Math.round(Math.max(run.run_limits?.pause_idle_after_sec ?? 0, RL.PAUSE_IDLE_FLOOR_SEC) / 60);
      return (
        <Banner data-testid="run-lifetime-paused" tone="plain" title={RL.pausedIdleTitle(minutes)} body={RL.PAUSED_IDLE_BODY}>
          {canAct && (
            <div className="mt-2.5">
              <Button size="sm" onClick={() => void resume()} disabled={busy}>
                {RL.RESUME_NOW}
              </Button>
            </div>
          )}
        </Banner>
      );
    }

    // ---- A local run on a computer that is offline (RS4a): the run goes on there ----
    // Only the runner's own liveness says so; nothing is inferred from time. No buttons: Kill stays in the
    // command bar, and nothing can be sent to the computer until it reconnects.
    if (local && run.state === "RUNNING" && run.runner_online === false) {
      return (
        <Banner
          data-testid="run-lifetime-local-offline"
          tone="warn"
          title={LOCAL_RUN.OFFLINE_TITLE(runner)}
          body={`${LOCAL_RUN.OFFLINE_BODY(runner, run.runner_last_seen_at ? absoluteTime(run.runner_last_seen_at) : "—")} ${LOCAL_RUN.OFFLINE_SPOOL}`}
        />
      );
    }

    // ---- Ending soon: the 24h/1h/10m warning (design.md §2.3) ----
    const stage = endsWarningStageNow(run);
    const cap = elevationCapAt(run);
    const end = cap ?? run.ends_at;
    if (stage && dismissed !== `${stage}@${end}`) {
      // An elevation's end cannot be moved, so its warning offers Dismiss alone.
      if (cap) {
        return (
          <Banner data-testid="run-lifetime-warning" tone="warn" title={RL.warnTitle(stage)} body={RL.warnBodyElevation(weekdayClock(cap), isOwner)}>
            <div className="mt-2.5 flex flex-wrap gap-2">
              <Button size="sm" variant="ghost" onClick={() => setDismissed(`${stage}@${cap}`)}>
                {RL.WARN_DISMISS}
              </Button>
            </div>
          </Banner>
        );
      }
      return (
        <Banner data-testid="run-lifetime-warning" tone="warn" title={RL.warnTitle(stage)} body={run.ends_at ? RL.warnBody(weekdayClock(run.ends_at)) : undefined}>
          <div className="mt-2.5 flex flex-wrap gap-2">
            {canAct && (
              <Button size="sm" onClick={() => void extend(24 * 60 * 60 * 1000)} disabled={busy}>
                {RL.WARN_EXTEND_1_DAY}
              </Button>
            )}
            {/* R2-3 (PR #1317 round-2 review): Change end… needs the SAME
                user_changes_limits gate run-ends-row.tsx's own Change… does —
                the server refuses an earlier end or No end without it
                (run_end_wait.go), so offering the dialog to a locked member
                would open one whose only live options always 403. */}
            {mayChange && (
              <Button size="sm" variant="outline" onClick={() => setChangeOpen(true)} disabled={busy}>
                {RL.WARN_CHANGE_END}
              </Button>
            )}
            <Button size="sm" variant="ghost" onClick={() => setDismissed(`${stage}@${run.ends_at}`)}>
              {RL.WARN_DISMISS}
            </Button>
          </div>
        </Banner>
      );
    }

    return null;
  }

  // F3 (PR #1317 review): the server never clears lost_*/paused_* on a
  // terminal transition (store.go, store_run_lease.go) — only a revive does.
  // Without this guard, a KILLED run that was lost or lease-ended kept
  // showing Revive/Extend/End run forever after End run, and every
  // lease-ended run the grace eventually stops did the same.
  // The one terminal run that still speaks: the server killed it at its elevation's end, so a new request is the way on.
  if (run.state === "KILLED" && run.status_reason === "max_lifetime_reached" && run.lifetime_cap_source === "elevation") {
    return (
      <>
        <Banner data-testid="run-lifetime-elevation-ended" tone="plain" title={isOwner ? RL.ELEVATION_ENDED_TITLE : RL.ELEVATION_ENDED_TITLE_OTHER} body={RL.ELEVATION_ENDED_BODY}>
          {isOwner && (
            <div className="mt-2.5">
              <Button size="sm" onClick={() => setRequestOpen(true)}>
                {RL.REQUEST_ELEVATION}
              </Button>
            </div>
          )}
        </Banner>
        {isOwner && <ElevationRequestDialog open={requestOpen} onOpenChange={setRequestOpen} unitId={run.unit_id} />}
      </>
    );
  }
  if (isTerminalRunState(run.state)) return null;

  return (
    <>
      {renderPrimary()}
      {failure !== null && (
        <Notice tone="danger" compact role="alert" data-testid="run-lifetime-failure" className="mx-4 mt-2 shrink-0">
          {failure}
        </Notice>
      )}
      <KillRunDialog
        runId={confirmEnd ? run.id : null}
        title={run.title?.trim() || run.task}
        onOpenChange={(o) => !o && setConfirmEnd(false)}
        onConfirm={() => void endRun()}
        bothWaysFolder={run.computer_folder?.direction === "both"}
      />
      {run.end_tightened_at && run.ends_at && (
        <Notice tone="warning" compact data-testid="run-lifetime-tightened" className="mx-4 mt-2 shrink-0">
          {RL.endsTightened(weekdayClock(run.ends_at))}
        </Notice>
      )}
      <ChangeEndDialog
        open={changeOpen}
        onOpenChange={setChangeOpen}
        run={run}
        onChanged={() => {
          // A change saved in the dialog supersedes a banner action's earlier failure.
          setFailure(null);
          onChanged();
        }}
        maxDays={limits?.max_end_ahead_sec ? Math.ceil(limits.max_end_ahead_sec / (24 * 3600)) : undefined}
        allowNoEnd={allowNoEnd}
      />
    </>
  );
}

function Banner({
  tone,
  title,
  body,
  children,
  "data-testid": testId,
}: {
  tone: "warn" | "danger" | "plain";
  title: string;
  body?: string;
  children?: React.ReactNode;
  "data-testid": string;
}) {
  if (tone === "plain") {
    return (
      <div data-testid={testId} className="mx-4 mt-2 shrink-0 rounded-md border border-border-strong bg-surface-2 px-3 py-2.5 text-xs">
        <h3 className="text-sm font-medium text-foreground">{title}</h3>
        {body && <p className="mt-1 text-muted-foreground">{body}</p>}
        {children}
      </div>
    );
  }
  return (
    <Notice tone={tone === "warn" ? "warning" : "danger"} data-testid={testId} className="mx-4 mt-2 shrink-0">
      <h3 className="font-medium">{title}</h3>
      {body && <p className="mt-1">{body}</p>}
      {children}
    </Notice>
  );
}
