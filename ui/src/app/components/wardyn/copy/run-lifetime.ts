/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// RL-15 (#580, #1197 L5) — the run lifetime canon strings: Ends, the 24h/1h/
// 10min warnings, ended/lost/revive, pausing and the wait row. Every literal
// here is copied verbatim from the owner-approved packet
// (the approved long-holds packet) and long-holds-design.md
// §6 — a value that differs per run (a date, a count, a duration) is a
// function argument, never re-worded.

// ---- Ends (design.md §2.3) ----

export const ENDS_NONE = "No end";
export function endsHint(days: number): string {
  return `You can set it up to ${days} day${days === 1 ? "" : "s"} ahead and extend it any time.`;
}
// F11 (PR #1317 review): the mock's own admin-set column (packet:249-251)
// shows the value line ("Ends Tue 18:00 (in 8 hours)") ABOVE this hint, so the
// hint itself never repeats the date — only the caller (run-ends-row.tsx),
// which already renders the date in its pill, would.
export function endsLocked(days: number): string {
  return `You can extend it up to ${days} day${days === 1 ? "" : "s"} ahead; your admin sets the rest.`;
}
export function endsCapped(days: number): string {
  return `That's as far as your admin allows (${days} day${days === 1 ? "" : "s"}). You can extend again later.`;
}
// ENDS_CAPPED_LOOSENED (packet:268, design:312) is shown in place of endsCapped
// when the PATCH response says ends_cap_loosened (#1322): the end was capped by
// the limit this run captured at launch, and the launch profile's own limit has
// since been loosened. A live run's captured limit is tightened by the sweep
// (run_limits_reclamp.go) but never loosened, so a new run is what picks the
// new limit up.
export const ENDS_CAPPED_LOOSENED =
  "Your admin loosened this after the run started. Start a new run to get the new limit.";
export function endsTightened(dateText: string): string {
  return `Your admin shortened the limit. This run now ends ${dateText}.`;
}
export const ENDS_EXTEND_1_DAY = "1 more day";
export const ENDS_EXTEND_1_WEEK = "1 more week";
export function endsExtendAsFarAsAllowed(days: number): string {
  return `As far as allowed (${days} day${days === 1 ? "" : "s"})`;
}
export const ENDS_CHANGE = "Change…";
// The dialog's heading names the thing being set; a button label ("Change…", "Set an end…") says nothing as one.
export const ENDS_DIALOG_TITLE = "When this run ends";
export const ENDS_SET_AN_END = "Set an end…";
export const ENDS_NO_END_OPTION = "No end";
// M2 (packet:246): the "No end" state's own hint, shown only where allow_no_end
// is true (the state it always describes — an admin-locked run never reaches
// "No end" in the first place, since Change… is how anyone gets there).
export const NO_END_HINT =
  "Keeps going until you or an admin ends it. It pauses when nobody is here and keeps its memory.";

// #3034 (R6RUN, approved 2026-10-20): the two header controls that replaced the lifetime band. The explanations
// that band spelled out (NO_END_HINT, endsHint, WAIT_LABEL) live in the menus' items.
export const ENDS_EXTEND = "Extend";
export const ENDS_PILL_NEVER = "Ends: never";
export function endsPill(dateText: string): string {
  return `Ends: ${dateText}`;
}
// "Waits up to 24 h": whole hours read as hours; anything else in minutes ("20 min", "1 h 30 min").
export function waitsPill(sec: number): string {
  const mins = Math.max(1, Math.round(sec / 60));
  const h = Math.floor(mins / 60);
  const m = mins % 60;
  return `Waits up to ${h === 0 ? `${m} min` : m === 0 ? `${h} h` : `${h} h ${m} min`}`;
}

// ---- Warnings (design.md §2.3, mock "1 hour before") ----

export type EndsWarningStage = "24h" | "1h" | "10m";

// Every warning fires once the run's remaining time crosses its threshold;
// the 24h stage additionally needs a lease longer than 2 days (design.md
// §2.3's "leases over 2 days") so an 8-hour run doesn't get a redundant 24h
// notice for a lease it never had. approxLeaseMs is created_at -> ends_at:
// the closest proxy this console has to "how far ahead was this end set",
// since neither the original set time nor the pre-extension value is on the
// wire.
export function endsWarningStage(
  endsAtIso: string | null | undefined,
  nowMs: number,
  approxLeaseMs: number,
): EndsWarningStage | null {
  if (!endsAtIso) return null;
  const msLeft = Date.parse(endsAtIso) - nowMs;
  if (msLeft <= 0) return null;
  const minLeft = msLeft / 60000;
  if (minLeft <= 10) return "10m";
  if (minLeft <= 60) return "1h";
  if (minLeft <= 24 * 60 && approxLeaseMs > 2 * 24 * 60 * 60 * 1000) return "24h";
  return null;
}

const WARNING_REL_TEXT: Record<EndsWarningStage, string> = {
  "24h": "24 hours",
  "1h": "1 hour",
  "10m": "10 minutes",
};

// The board/table row chip (design.md §2.3: "a board chip 'Ends in 1 hour'")
// and the warning banner's own title share this exact phrase.
export function endsWarningWord(stage: EndsWarningStage): string {
  return `Ends in ${WARNING_REL_TEXT[stage]}`;
}
export function warnTitle(stage: EndsWarningStage): string {
  return `This run ends in ${WARNING_REL_TEXT[stage]}`;
}
export function warnBody(dateText: string): string {
  return `At ${dateText} the run stops. Its files are kept for a while after that (your admin sets how long); push or save anything you need before then.`;
}
// A run launched under an elevation ends when the elevation does, and nothing here can move that end.
// `mine` is false for someone looking at another person's run, who reads "the elevation" where its owner reads "your elevation".
export function endsElevation(dateText: string, mine = true): string {
  return `This run ends when ${mine ? "your" : "the"} elevation ends, ${dateText}. It can't be extended.`;
}
export function warnBodyElevation(dateText: string, mine = true): string {
  return `At ${dateText} the run stops, because ${mine ? "your" : "the"} elevation ends then. Push or save anything you need before then.`;
}
// A run the server ended at its elevation's end. It is gone, so the only way on is a new request and a new run.
export const ELEVATION_ENDED_TITLE = "This run ended when your elevation ended";
export const ELEVATION_ENDED_TITLE_OTHER = "This run ended when the elevation ended";
export const ELEVATION_ENDED_BODY = "To keep working, ask for elevation again and start a new run.";
export const REQUEST_ELEVATION = "Request elevation";
export const WARN_EXTEND_1_DAY = "Extend 1 day";
export const WARN_CHANGE_END = "Change end…";
export const WARN_DISMISS = "Dismiss";

// ---- Ended (design.md §2.3, mock "after the end") ----

export const ENDED_TITLE = "This run ended at its end time";
export function endedBody(dateText: string): string {
  return `It has no network. Its files are kept until ${dateText}. Extend to revive it.`;
}
// F4/R2-1 (PR #1317 review, rounds 1-2): endedBody renders the server's
// kept_until (#1320), the moment the files go away, never lost_at, which is the
// moment the run ENDED. ENDED_BODY_NO_DATE is what an interactive run shows when
// the response carries no kept_until (a grace of 0, or a run not kept): it
// renders only the two approved sentences that need no date.
export const ENDED_BODY_NO_DATE = "It has no network. Extend to revive it.";
// R2-2 (PR #1317 round-2 review, F9 rejected): a task run's own agent ran
// once, at dispatch — reviveEligible always refuses one ("task run's agent
// cannot be started again", run_revive.go), and run_end_wait.go is explicit
// that extending an ended run changes nothing observable (no network, no
// revive, no extra file time — the grace counts from lost_at, never from a
// later PATCH). "Extend to revive it" would be false for this run, so this
// sentence stops at the one fact that's actually true.
export const ENDED_BODY_TASK = "It has no network.";
// A run its own end kept, whose maximum lifetime has since passed: the lease will not extend it, so revival is not
// offered. The files stay until the retention deadline.
export function endedPastCapBody(dateText: string): string {
  return `It has no network. It is past its maximum lifetime, so it cannot be revived. Its files are kept until ${dateText}.`;
}
export const ENDED_PAST_CAP_BODY_NO_DATE = "It has no network. It is past its maximum lifetime, so it cannot be revived.";
export const ENDED_EXTEND_AND_REVIVE = "Extend and revive";
// UXR-15: one verb for stopping a run on the run page. The header's End run and the banner's button both open the same
// confirm, whose own button says "End run".
export const END_RUN = "End run";
/** The toast names the run by its title (else its task), one line, bounded: a task can be a paragraph. */
export function toastRunName(run: { title?: string; task?: string }): string {
  const line = ((run.title ?? "").trim() || run.task || "").trim().split("\n")[0];
  return line.length > 80 ? `${line.slice(0, 79)}…` : line || "this run";
}
export const ENDING = (name: string) => `Ending ${name}`;
export const COULDNT_END = (name: string) => `Couldn't end ${name}`;
// No answer came: the server finishes a kill it has begun, so the page neither says it worked nor that it failed.
export const END_RESULT_UNKNOWN = "No answer from the control plane, so the run may still be ending. Check its state before you try again.";

// ---- Lost and revive (design.md §4.1, mock "Paused, and lost then revived") ----

export const LOST_TITLE = "This run's sandbox stopped";
export function lostBody(dateText: string): string {
  return `The machine it ran on restarted, so the run has no network. Its files are kept until it ends (${dateText}).`;
}
export const LOST_BODY_CLAUDE =
  "Revive starts it again and continues the Claude Code conversation. Programs that were running are not restored.";
export const LOST_BODY_OTHER = "Revive starts it again with its files. The agent starts a new session.";
export const LOST_OUTAGE =
  "Wardyn was unreachable for over an hour, so this run's network was stopped. Revive reconnects it; the terminal stays as it was.";
// M4 (design:336, packet:287): no k8s revive in 0.8 (L6) — a node-restarted
// run only ever keeps what a drive holds.
export const LOST_K8S = "The node it ran on restarted. Files on your drive are kept; the rest is gone.";
export const REVIVE = "Revive";
export const REVIVING = "Reviving… (about a minute)";
export const REVIVE_RESULT_UNKNOWN = "No answer from the runner yet, so the revive may still be starting. Check the run's state before you try again.";
export function revivePolicy(hostsBlocked: number): string {
  return `Policy updated at revive: ${hostsBlocked} host${hostsBlocked === 1 ? "" : "s"} now blocked.`;
}

// ---- Paused (design.md §3, mock "Paused, and lost then revived") ----

export const PAUSED_WAITING_TITLE = "Paused while waiting for approval";
export function pausedWaitingBody(untilText: string): string {
  return `Resumes when someone decides, or when you type in the terminal. The request stays open until ${untilText}.`;
}
export function pausedIdleTitle(minutes: number): string {
  return `Paused — nobody's been here for ${minutes} minute${minutes === 1 ? "" : "s"}`;
}
export const PAUSED_IDLE_BODY = "It stopped using CPU and kept its memory. Type or press Resume; it's back in a second or two.";
export const RESUME_NOW = "Resume now";

// ---- Wait row (design.md §2.3) ----

export const WAIT_LABEL = "If this run waits for a decision";
export function waitValueHours(hours: number): string {
  return `Keep it for up to ${hours} hour${hours === 1 ? "" : "s"}`;
}
// A profile sets the budget in seconds, so it can be under an hour or not a
// whole number of hours: say minutes rather than round to the nearest hour.
function waitSpan(sec: number): string {
  const mins = Math.max(1, Math.round(sec / 60));
  const h = Math.floor(mins / 60);
  const m = mins % 60;
  const hours = `${h} hour${h === 1 ? "" : "s"}`;
  const minutes = `${m} minute${m === 1 ? "" : "s"}`;
  return h === 0 ? minutes : m === 0 ? hours : `${hours} ${minutes}`;
}
export function waitLocked(sec: number): string {
  return `Kept for up to ${waitSpan(sec)}. Your admin sets this.`;
}

// F14 (PR #1317 review, run_pause.go's pauseDelayFloor): the server never
// pauses an idle run sooner than 630s, even when a profile sets less — the
// banner must say the time it ACTUALLY pauses at, not the raw setting.
export const PAUSE_IDLE_FLOOR_SEC = 630;

// ---- Admin: older limits + bulk restart (design.md §2.2, mock "Admin") ----

export const OLDER_LIMITS_CHIP = "Older limits";
export const RESTART_WITH_CURRENT_LIMITS = "Restart with current limits";
/** Lead wording 2026-10-17 (FR-0163): how far a bulk restart has come, shown while it runs. */
export const RESTART_PROGRESS = (done: number, total: number) => `${done} of ${total}`;
export const RESTART_HINT =
  "Restarts each run's network proxy with its owner's current limits. Terminals stay open; requests in flight fail once.";
