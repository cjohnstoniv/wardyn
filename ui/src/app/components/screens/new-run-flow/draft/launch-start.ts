/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Whether this draft starts later, and what that start reads like. Only an Autonomous agent run can be
// scheduled, and only while the setup status carries features.scheduled_runs; anything else starts now. A Later
// start the draft still holds while the switch is off, or not known, is never started now unasked: the Run step,
// Review and the Name dialog say why it is held (startHeldText), and the dialog holds Launch until the person
// chooses Run now.

import { firstRepeatStart, firstStartText, repeatProblem, scheduleDaysAhead, startProblem, weekdayName, zoneWeekday, type StartChoice, type StartProblem } from "../../../../lib/schedule";
import { SCHEDULE_REFUSAL } from "../../../../lib/schedule-refusals";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { RUN_SCHEDULE } from "../../../wardyn/copy/run-schedules";
import type { NewRunDraft } from "./run-intent";

export interface LaunchStart {
  choice: StartChoice;
  problem: StartProblem | null;
}

type Draft = Pick<NewRunDraft, "intent" | "schedule">;

// The Later start an Autonomous agent run's draft holds, whatever the switch says.
const laterStart = ({ intent, schedule }: Draft): StartChoice | undefined =>
  schedule && intent.shape === "agent_task" && intent.experience === "background" ? schedule : undefined;

/** The start the draft asks for, or undefined when it starts now. `on` is scheduledRuns(setup status). */
export function launchStart(draft: Draft, on: boolean | undefined, now: number): LaunchStart | undefined {
  const choice = on === true ? laterStart(draft) : undefined;
  return choice && { choice, problem: choice.repeat ? repeatProblem(choice) : startProblem(choice, now) };
}

/** What a start that cannot be sent says, wherever the draft shows it. */
export const startProblemText = (problem: StartProblem, repeat: StartChoice["repeat"]): string =>
  repeat ? RUN_SCHEDULE.REPEAT_MISSING
    : ({ missing: NR_RUN.START_MISSING, clock: NR_RUN.START_CLOCK, past: NR_RUN.START_PAST, far: NR_RUN.START_FAR(scheduleDaysAhead()) })[problem];

/**
 * The line a repeating start reads as: "Repeats every weekday at 09:00 Europe/London; first start Mon 30 Nov". null
 * for a one-time start, or until a time is typed. `serverFirst` is the first start the server named for a weekly start
 * when it refused the weekday confirmed: the line then names that start's weekday, and its date only when this clock
 * finds the same first start. A clock that disagrees cannot say which date the server will book, so it names none.
 */
export function repeatLine(choice: StartChoice, now: number, serverFirst?: number): string | null {
  const first = choice.repeat ? firstRepeatStart(choice, now) : null;
  if (!choice.repeat || first === null) return null;
  const shown = choice.repeat === "weekly" && serverFirst !== undefined ? serverFirst : first;
  const date = shown === first ? firstStartText(first, choice.time, choice.zone) : undefined;
  return RUN_SCHEDULE.REPEATS(choice.repeat, choice.time, weekdayName(zoneWeekday(shown, choice.zone)), choice.zone, date);
}

/**
 * The weekday (0 is Sunday) a weekly start's line names at `now`: the one the person confirms, which the create sends so
 * the server refuses a schedule whose first start has since fallen on another day. undefined for any other start.
 */
export function repeatWeekday(choice: StartChoice, now: number): number | undefined {
  const first = choice.repeat === "weekly" ? firstRepeatStart(choice, now) : null;
  return first === null ? undefined : zoneWeekday(first, choice.zone);
}

/** Why a Later start is held: the switch is off, or the server has not said whether it is on. */
export type StartHeld = "off" | "unknown";

/** Why the Later start `later` is held, or null when there is none or the switch keeps it. `on` is scheduledRuns(setup status). */
export const heldStart = (later: StartChoice | undefined, on: boolean | undefined): StartHeld | null =>
  later === undefined || on === true ? null : on === false ? "off" : "unknown";

/** Why the draft's Later start is held, or null. */
export const startHeld = (draft: Draft, on: boolean | undefined): StartHeld | null => heldStart(laterStart(draft), on);

/** What a held start says wherever the draft shows it: the server's own off sentence, or that the switch is not known. */
export const startHeldText = (held: StartHeld): string => (held === "off" ? SCHEDULE_REFUSAL.OFF() : NR_RUN.START_HELD_UNKNOWN);
