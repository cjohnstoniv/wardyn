/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// /api/v1/run-schedules: a person's repeating schedules (internal/api/run_schedule_repeat.go). pkg/client has no
// methods for them yet. A refusal throws an HttpError carrying the server's sentence and reason.
import type { ScheduleEvery } from "../schedule";
import { asJson, asNoContent, LIST_LIMIT, wfetch } from "./core";

/** A schedule as the server answers it (runScheduleView). It never carries the stored request. */
export interface RunSchedule {
  id: string;
  name: string;
  every: ScheduleEvery;
  /** 0 is Sunday; weekly schedules only. */
  weekday?: number;
  time: string;
  time_zone: string;
  next_at: string;
  paused?: { at: string; reason: string };
  last?: { due_at: string; run_id?: string; outcome: string };
  /** The owner's principal, in the admin view only. */
  owner?: string;
}

export interface NewRunSchedule {
  name: string;
  every: ScheduleEvery;
  /** The weekday (0 is Sunday) the person confirmed, for a weekly schedule: the server refuses the create when its first start no longer falls on it. */
  weekday?: number;
  time: string;
  time_zone: string;
  /** A POST /runs body without start_at or start_time_zone. */
  request: Record<string, unknown>;
}

const path = (id: string, verb = "") => `/run-schedules/${encodeURIComponent(id)}${verb ? `/${verb}` : ""}`;

/** The list's order: soonest next start first, then by id. */
export const soonestFirst = (a: RunSchedule, b: RunSchedule): number =>
  Date.parse(a.next_at) - Date.parse(b.next_at) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);

export const runSchedules = {
  /**
   * The caller's own schedules, or everyone's in an operator's admin view: every page, soonest first. The server's
   * next_at order moves as the sweep books a schedule, so the pages are read in id order, each after the last id of
   * the one before (X-Wardyn-Truncated says another follows), and sorted here.
   */
  list: async (admin = false): Promise<RunSchedule[]> => {
    const all: RunSchedule[] = [];
    for (;;) {
      const cursor = all.length ? `&cursor=${encodeURIComponent(all[all.length - 1].id)}` : "";
      const res = await wfetch(`/run-schedules?${admin ? "view=admin&" : ""}order=id&limit=${LIST_LIMIT}${cursor}`, { method: "GET" });
      const page = (await asJson<RunSchedule[] | null>(res)) ?? [];
      all.push(...page);
      if (page.length === 0 || res.headers.get("X-Wardyn-Truncated") !== "true") {
        return all.sort(soonestFirst);
      }
    }
  },
  /** `headers` names the assistant session a draft came from (assistantSessionHeader); the server marks the schedule's create row. */
  create: async (body: NewRunSchedule, headers?: Record<string, string>): Promise<RunSchedule> =>
    asJson<RunSchedule>(await wfetch("/run-schedules", { method: "POST", body: JSON.stringify(body), asPerson: true, ...(headers ? { headers } : {}) })),
  pause: async (id: string): Promise<RunSchedule> => asJson<RunSchedule>(await wfetch(path(id, "pause"), { method: "POST", asPerson: true })),
  resume: async (id: string): Promise<RunSchedule> =>
    asJson<RunSchedule>(await wfetch(path(id, "resume"), { method: "POST", asPerson: true })),
  remove: async (id: string): Promise<void> => asNoContent(await wfetch(path(id), { method: "DELETE" })),
};
