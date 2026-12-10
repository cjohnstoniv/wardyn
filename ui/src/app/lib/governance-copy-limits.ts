/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { RunLimits } from "./api/governance";

// ---- the profiles list chip (governance-screen.tsx) ----
export const LIMITS_CHIP = {
  // Ruling 2 (#96 review): the STRICTEST cap, on the chip face — not merely
  // that a rubric exists, and not behind a tooltip. `label` is the strictest
  // level's AUTONOMY_META label (e.g. "Attended"), looked up by the caller.
  AUTONOMY: (label: string) => `Autonomy: ${label} at the strictest`,
  // #2111/#2506: the limits the list had no chip for, so a profile bounding only
  // one of them no longer reads "None". New wording (the editor shows these four
  // as mono wire keys); frozen in governance-prompt.md section 7.11, awaiting approval.
  UI_APPS: "Deny UI apps",
  PLACEMENT: (placement: string) => `No ${placement} runs`,
  CPU: "Max CPU (millicores)",
  MEMORY: "Max memory (MiB)",
  // A profile that sets any confinement floor: without it, a profile bounding only floors showed an empty cell.
  CONFINEMENT_FLOORS: "Confinement floors",
} as const;

// RL-14 (0.8, #579) — the profile editor's Run limits section
// (long-holds-design.md rev 4 sections 2.2 and 6, long-holds-packet.html "Run limits for
// a user type"). Transcribed from the mock packet, the same way RUBRIC above
// is: the packet lives in a scratchpad, not docs/, so these are pinned
// directly in governance-copy.test.ts rather than parsed out of a doc.
//
// The seven fields ride on GovernanceLimits (embedding types.RunLimits) via
// the profile a person is assigned to — the packet's "for a user type" is
// where this rides once user types exist (a separate, not-yet-built design);
// today a profile is the only assignable ceiling, so the section is titled
// plainly rather than naming a concept this console doesn't have yet.
export const RUN_LIMITS = {
  SECTION_TITLE: "Run limits",
  MAX_END_LABEL: "Longest a run can be set to last",
  MAX_END_HINT: "Measured from now. People extend before it ends. Leave blank for no limit.",
  DEFAULT_END_LABEL: "Default end",
  ALLOW_NO_END_LABEL: "Allow no end",
  ALLOW_NO_END_HINT:
    "Runs keep going until someone ends them. They still pause when nobody is there, and keep their memory. Set a concurrent-run limit too.",
  MAX_WAIT_LABEL: "Longest wait for a decision",
  MAX_WAIT_HINT:
    "How long a run may keep a request open (a push, a tool call, a new site, a sign-in) before it's refused. Tool calls wait at most 27 hours.",
  DEFAULT_WAIT_LABEL: "Default wait",
  USER_CHANGES_LABEL: "People may change their run's end and wait",
  USER_CHANGES_HINT:
    "Anyone can extend within the limit. This also lets them shorten it, choose no end, and change the wait.",
  PAUSE_IDLE_LABEL: "Pause a run nobody is using after",
  PAUSE_IDLE_HINT:
    "No typing, no network traffic (downloads in progress count), and a quiet CPU. Leave blank to pause only runs waiting for a decision.",
  // The editor's unit picker has no visible label of its own; this is its
  // accessible name, so it never shares the input's.
  UNIT_PICKER_LABEL: (label: string) => `${label}: unit`,
} as const;

// The units a run-limit duration is written in, largest first — the packet's
// own examples ("30 days", "8 hours", "30 minutes"), plus seconds for a value
// only the API can produce. The chip below and the editor's unit picker share
// this one table.
export const RUN_LIMIT_UNITS = [
  { sec: 86400, one: "day", many: "days" },
  { sec: 3600, one: "hour", many: "hours" },
  { sec: 60, one: "minute", many: "minutes" },
  { sec: 1, one: "second", many: "seconds" },
] as const;

export type RunLimitUnit = (typeof RUN_LIMIT_UNITS)[number];

// runLimitUnit is the largest unit a seconds value is a whole number of — so
// 1800 reads "30 minutes", never "1 hour" or "0 hours".
export function runLimitUnit(sec: number): RunLimitUnit {
  return RUN_LIMIT_UNITS.find((u) => sec % u.sec === 0)!;
}

export function humanizeRunLimitSec(sec: number): string {
  const u = runLimitUnit(sec);
  const n = sec / u.sec;
  return `${n} ${n === 1 ? u.one : u.many}`;
}

// setsRunLimits is whether a profile sets ANY of the seven run-limit fields —
// not just the three runLimitsChip names. A profile with only a default end
// still ends every run, so the Limits column must not read "None" for it (the
// R4/F032 class: a limit that binds while the list says there is none).
export function setsRunLimits(l: RunLimits): boolean {
  return !!(
    l.max_end_ahead_sec ||
    l.default_end_sec ||
    l.allow_no_end ||
    l.max_wait_sec ||
    l.default_wait_sec ||
    l.user_changes_limits ||
    l.pause_idle_after_sec
  );
}

// runLimitsChip composes the profiles-list summary chip the packet's
// "Summary chip" line previews ("Ends within 30 days · waits up to 8 hours ·
// people may change these") — the same "category · value" join MEMBER.GS_CHIP
// uses. Only the fields actually SET contribute a clause (0/false is "no
// limit" everywhere else in this module, and a clause claiming a bound that
// doesn't exist would be a lie); null when the profile sets none of the three.
// Whether the list reads "None" is setsRunLimits' call, not this one's.
export function runLimitsChip(l: RunLimits | undefined): string | null {
  if (!l) return null;
  const parts: string[] = [];
  if (l.max_end_ahead_sec) parts.push(`Ends within ${humanizeRunLimitSec(l.max_end_ahead_sec)}`);
  if (l.max_wait_sec) parts.push(`waits up to ${humanizeRunLimitSec(l.max_wait_sec)}`);
  if (l.user_changes_limits) parts.push("people may change these");
  return parts.length ? parts.join(" · ") : null;
}
