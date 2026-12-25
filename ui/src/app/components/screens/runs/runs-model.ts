/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #1197 L3 — the D2 row's pure presentation rule and the page's section
// bucketing. No JSX (so it is cheap to exhaustively vitest) and no fetch: it
// takes the already-server-attention-projected AgentRun[] one GET /runs?view=
// call returns and decides what to render.
//
// The attention field (run.attention, internal/types/attention.go's
// RunAttention, projected server-side per #1197 L1b) is the ONE source of
// truth for "who is waiting on what" — this file never re-derives a hold from
// approvals the way the old board-groups.ts did. See design.md §2.2 for the
// row table this mirrors, and FINAL-PR-1230.md's Q1/Q5 for why `by` already
// encodes the ADO-ceiling nuance ("Waiting for an admin") without this file
// needing to know about ceilings at all.
import type { AgentRun, RunState } from "../../../lib/types";
import { isTerminalRunState } from "../../../lib/types";
import { isBackgroundRun } from "../../../lib/run-entry";
import { waitingAdoConsent, waitingReauth } from "../../../lib/reauth-waiting-copy";
import { RUN_HEADER } from "../../wardyn/copy/run-header";
import { RUN_WAIT } from "../../wardyn/copy/run-wait";
import { RUNS_ROW_WORD, RUNS_SECTION } from "../../wardyn/copy/runs-landing";
import { endsWarningStage, endsWarningWord } from "../../wardyn/copy/run-lifetime";
import { SCHEDULED_RUN } from "../../wardyn/copy/scheduled-runs";
import { statusDetailSentence } from "../run-status-detail";
import { scheduledWait } from "./scheduled-state";
import { ordinal } from "../../../lib/ordinal";

// green, blue, red and grey follow the state badge's success, info, danger and neutral tones (CONSOLE-RULES section 5);
// amber is the needs-you hue and has no badge tone of its own.
export type RowHue = "green" | "blue" | "amber" | "red" | "grey";
export type RowAction = "review" | "sign-in" | "revive" | "take-over" | "cancel" | null;

export interface RowPresentation {
  hue: RowHue;
  word: string;
  /** The held-count subline ("1 waiting · sandbox held") — approval kind only. */
  subword?: string;
  action: RowAction;
  /** Whether THIS viewer can clear the hold — the section-placement fact. */
  needsYou: boolean;
}

const LIVE_STATES: ReadonlySet<RunState> = new Set([
  "QUEUED",
  "PENDING",
  "STARTING",
  "RUNNING",
  "WAITING_FOR_CONFIRMATION",
]);

export function isLiveRunState(state: RunState): boolean {
  return LIVE_STATES.has(state);
}

/**
 * The row's presentation, given its server-projected attention (if any) and
 * its state. Word/hue/action never re-derive `by` — the server already
 * resolved "can THIS viewer act", including the ADO-ceiling gap FINAL-PR-1230
 * documents (mayDecide answers "may act (approve or at least deny)"; the row
 * offers Review either way, and the decision card underneath is where the
 * real ceiling is enforced — same as today).
 */
/** UXR-24: RUNNING with its agent frozen (paused_at set) and no lost reason. A lease-ended or lost run is not paused. */
export function isPausedRun(run: Pick<AgentRun, "state" | "paused_at" | "lost_reason">): boolean {
  return run.state === "RUNNING" && !!run.paused_at && !run.lost_reason;
}

export function rowPresentation(run: AgentRun, adminView = false): RowPresentation {
  // a lease-ended run (lost_reason "ended") stays RUNNING until
  // the ended-run grace stops it, but it has no network and is already OVER
  // — the server excludes it from the live set (store_runs_filtered.go's
  // runLiveSQL) and the cockpit for the same run says "This run ended at its
  // end time". Pre-empts the state switch below, since `state` is still
  // RUNNING. Revive and the run-page copy stay L5; this is the row-anatomy
  // half only (design.md §2.2).
  if (run.lost_reason === "ended") {
    return { hue: "grey", word: "Ended at its end time", action: null, needsYou: false };
  }
  const a = run.attention;
  if (a) {
    const you = a.by === "you";
    switch (a.kind) {
      case "approval":
        // by=none: the hold is open to no one under its cap, so it must not read as waiting for an admin.
        if (a.by === "none") {
          return {
            hue: "amber",
            word: RUNS_ROW_WORD.HELD_NO_DECISION,
            subword: RUN_WAIT.waitingHeld(a.pending),
            action: null,
            needsYou: false,
          };
        }
        // by=admin is a wait this viewer cannot clear: neutral wait copy, never a "needs you".
        if (!you) {
          return {
            hue: "amber",
            word: RUNS_ROW_WORD.WAITING_FOR_ADMIN,
            subword: RUN_WAIT.waitingHeld(a.pending),
            action: null,
            needsYou: false,
          };
        }
        // pending counts the run's requests for every decider, so it is put to this viewer only when there is one.
        return {
          hue: "amber",
          word: adminView || a.pending > 1 ? RUNS_ROW_WORD.NEEDS_YOU : RUN_HEADER.DECISIONS_NEED_YOU(1),
          subword: adminView ? RUNS_ROW_WORD.HELD(a.pending) : RUN_WAIT.waitingHeld(a.pending),
          action: "review",
          needsYou: true,
        };
      case "takeover":
        return {
          hue: "amber",
          word: you ? RUNS_ROW_WORD.NEEDS_TAKEOVER : RUNS_ROW_WORD.WAITING_FOR_TAKEOVER,
          // A background run has no door to take over: its desktop is watched, never driven.
          action: you && !isBackgroundRun(run) ? "take-over" : null,
          needsYou: you,
        };
      case "reauth":
        return {
          hue: "amber",
          word: waitingReauth(a.pending, you),
          action: you ? "sign-in" : null,
          needsYou: you,
        };
      case "ado_consent":
        return {
          hue: "amber",
          word: waitingAdoConsent(a.pending, you),
          action: you ? "sign-in" : null,
          needsYou: you,
        };
      case "lost":
        // #1197 L5 (F1, PR #1317 review): Revive-from-row, reusing RL-15's own
        // run-page action (runs.reviveRun) — offered only to `you` (the
        // owner or a super admin), matching the server's ownsRunOrSuperAdmin
        // gate on POST /runs/{id}/revive; `by=owner` still lands in Needs you
        // with no action, since nobody else can act on it.
        // F18 (PR #1317 round-2 review): no k8s revive in 0.8 (L6) — the run
        // page's own lifetime banner already treats a k8s lost run as not
        // revivable, so the row must not offer a button the run page itself
        // won't honour.
        return {
          hue: "amber",
          word: RUNS_ROW_WORD.SANDBOX_STOPPED,
          action: you && run.runner_target !== "k8s" ? "revive" : null,
          needsYou: you,
        };
    }
  }
  switch (run.state) {
    case "RUNNING": {
      if (isPausedRun(run)) return { hue: "grey", word: RUNS_ROW_WORD.PAUSED, action: null, needsYou: false };
      // RL-15 (design.md §2.3): the board's own "Ends in 1 hour" warning —
      // same three thresholds (24h/1h/10m) the run page's banner uses, from
      // runs-model.ts's one shared rule. A run with no attention and no
      // upcoming warning stays the plain Running word.
      const stage = endsWarningStage(run.ends_at, Date.now(), Date.parse(run.ends_at ?? "") - Date.parse(run.created_at));
      if (stage) return { hue: "amber", word: endsWarningWord(stage), action: null, needsYou: false };
      return { hue: "green", word: RUNS_ROW_WORD.RUNNING, action: null, needsYou: false };
    }
    case "STARTING":
      return {
        hue: "blue",
        word: RUNS_ROW_WORD.STARTING,
        // the substrate's own stage line ("Downloading the
        // image" etc, design.md §2.2's STARTING/PENDING subline) — dropped
        // when the rewrite moved off run-card.tsx, which rendered it.
        subword: statusDetailSentence(run.status_detail, run.status_reason) || undefined,
        action: null,
        needsYou: false,
      };
    case "PENDING":
      return {
        hue: "grey",
        word: RUNS_ROW_WORD.PENDING,
        subword: statusDetailSentence(run.status_detail, run.status_reason) || undefined,
        action: null,
        needsYou: false,
      };
    case "QUEUED": {
      // A scheduled run waits for its time, not for a slot: its own word, and the owner may cancel it from the row. Once
      // due it can wait for the owner's sign-in, which the owner answers from the run page. The Admin view acts on neither.
      const wait = scheduledWait(run);
      if (wait === "scheduled") return { hue: "grey", word: SCHEDULED_RUN.WORD, action: adminView ? null : "cancel", needsYou: false };
      if (wait === "sign_in") return { hue: "amber", word: RUNS_ROW_WORD.WAITING_SIGN_IN, action: adminView ? null : "sign-in", needsYou: !adminView };
      // Waiting for a slot in a capped pool: the same word the run page's badge says, and the place in line the
      // Launched screen tells the person.
      return {
        hue: "grey",
        word: RUNS_ROW_WORD.QUEUED,
        subword: run.queue ? RUNS_ROW_WORD.IN_LINE(ordinal(run.queue.position + 1)) : undefined,
        action: null,
        needsYou: false,
      };
    }
    case "WAITING_FOR_CONFIRMATION":
      // Row 4 (run_attention.go) — "reserved, no producer today": a state
      // reaching here with no attention projected is not currently possible,
      // but degrade to the live word rather than the terminal grey below.
      return { hue: "blue", word: RUNS_ROW_WORD.RUNNING, action: null, needsYou: false };
    case "COMPLETED":
      return { hue: "green", word: "Completed", action: null, needsYou: false };
    case "FAILED":
      return { hue: "red", word: "Failed", action: null, needsYou: false };
    case "KILLED":
      return { hue: "red", word: "Killed", action: null, needsYou: false };
    case "STOPPED":
      return { hue: "grey", word: "Stopped", action: null, needsYou: false };
    case "ARCHIVED":
      return { hue: "grey", word: "Archived", action: null, needsYou: false };
    default:
      return { hue: "grey", word: String(run.state), action: null, needsYou: false };
  }
}

/**
 * A RUNNING sign-in run whose read answered `waiting`: the amber "needs you"
 * word and glyph with the Sign in action, and nothing else. It stays in the
 * Running section (placement reads run.attention only; M2 D3).
 */
export function waitingSignInPresentation(): RowPresentation {
  return { hue: "amber", word: RUNS_ROW_WORD.WAITING_SIGN_IN, action: "sign-in", needsYou: false };
}

export interface RunSections {
  decide: AgentRun[];
  // H-3: an owner's own sign-in hold or lost run (the Admin view, or a sponsor's User view) — nobody
  // but the owner can act, so this section never carries a button (rowPresentation
  // already answers `action: null` for by=owner; this is only the section
  // placement half of that same fact).
  waitingOwner: AgentRun[];
  running: AgentRun[];
  endedToday: AgentRun[];
  earlier: AgentRun[];
  older: { label: string; runs: AgentRun[] }[];
}

// Which of the two attention sections (if either) a run belongs in. `by ===
// "admin"` (H-3a: a member's run held on an admin-only approval) answers
// null here — it stays in the ordinary running/ended flow, unchanged from L3.
function attentionSection(run: AgentRun): "decide" | "waitingOwner" | null {
  const by = run.attention?.by;
  if (by === "you") return "decide";
  if (by === "owner") return "waitingOwner";
  return null;
}

// The flat, non-attention run list — running/starting/ended, in the server's
// own order — that "Group by Workspace/Title" (H-6, runs-groups.ts) buckets
// instead of the fixed time sections. Needs-you and Waiting-on-the-owner
// always render as their own sections regardless of the group-by option
// (design.md §6's own mock: only the "everything else" portion regroups).
export function nonAttentionRuns(runs: readonly AgentRun[]): AgentRun[] {
  return runs.filter((r) => attentionSection(r) === null);
}

function endedAtMs(run: AgentRun): number {
  // A lease-ended run's own end time is lost_at (the lease end), never
  // ended_at — the ended-run grace that eventually stops it for real would
  // set ended_at LATER, at the wrong moment (design.md §2.2's own note).
  if (run.lost_reason === "ended" && run.lost_at) return Date.parse(run.lost_at);
  return Date.parse(run.ended_at ?? run.updated_at ?? run.created_at);
}

function isSameCalendarDay(aMs: number, bMs: number): boolean {
  const a = new Date(aMs);
  const b = new Date(bMs);
  return a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate();
}

/**
 * The page's fixed section order (design.md §1/§6 H-1/H-6): needs, then
 * running, then ended-by-recency. `now` is injectable for tests.
 *
 * Grouping stops at "Last 7 days": anything older only appears once a
 * filter widens the ended-within window past 7 days, bucketed by day
 * (Last 30 days / Older) — the fixed L3 scope; per-workspace/per-title
 * grouping is L4 (design.md §6 build plan).
 */
export function sectionRuns(runs: readonly AgentRun[], now: number = Date.now()): RunSections {
  const decide: AgentRun[] = [];
  const waitingOwner: AgentRun[] = [];
  const running: AgentRun[] = [];
  const over: AgentRun[] = [];
  for (const run of runs) {
    const section = attentionSection(run);
    if (section === "decide") {
      decide.push(run);
    } else if (section === "waitingOwner") {
      waitingOwner.push(run);
    } else if (run.lost_reason === "ended") {
      // over, even though `state` is still RUNNING (see
      // rowPresentation's own note above).
      over.push(run);
    } else if (!isTerminalRunState(run.state)) {
      running.push(run);
    } else {
      over.push(run);
    }
  }
  const endedToday: AgentRun[] = [];
  const earlier: AgentRun[] = [];
  const month: AgentRun[] = [];
  const older: AgentRun[] = [];
  const DAY_MS = 24 * 60 * 60 * 1000;
  for (const run of over) {
    const ms = endedAtMs(run);
    const ageMs = now - ms;
    if (isSameCalendarDay(ms, now)) endedToday.push(run);
    else if (ageMs <= 7 * DAY_MS) earlier.push(run);
    else if (ageMs <= 30 * DAY_MS) month.push(run);
    else older.push(run);
  }
  const olderBuckets: { label: string; runs: AgentRun[] }[] = [];
  if (month.length) olderBuckets.push({ label: RUNS_SECTION.EARLIER_MONTH, runs: month });
  if (older.length) olderBuckets.push({ label: "Older", runs: older });
  return { decide, waitingOwner, running, endedToday, earlier, older: olderBuckets };
}

// "All quiet" (design.md §2.1) is a fact about the TOP of the page only —
// nothing needs you and nothing is running. Ended sections still render
// below the dashed line, so this deliberately ignores endedToday/earlier/older.
// waitingOwner counts too (Admin view): a page with only owner sign-in holds
// showing is not quiet, even though nothing on it is THIS viewer's to clear.
export function isTopQuiet(sections: RunSections): boolean {
  return sections.decide.length === 0 && sections.waitingOwner.length === 0 && sections.running.length === 0;
}
