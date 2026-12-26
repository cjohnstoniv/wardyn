/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Name dialog of a run that starts later: the Starts line, the held Launch, the start in the create body, and
// the refusals a start can draw. The rest of the dialog is name-run-dialog.test.tsx's.

import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { HttpError } from "../../../../lib/api/core";
import { runs } from "../../../../lib/api/runs";
import { runSchedules } from "../../../../lib/api/run-schedules";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import { scheduleDaysAhead, whenText, type StartChoice } from "../../../../lib/schedule";
import { SCHEDULE_REFUSAL } from "../../../../lib/schedule-refusals";
import type { PreflightResult } from "../../../../lib/types/preflight";
import { NR_LAUNCH } from "../../../wardyn/copy/new-run/launch";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { RUN_SCHEDULE } from "../../../wardyn/copy/run-schedules";
import { OperatorProvider } from "../../../wardyn/operator-context";
import type { NewRunOrigin, RunIntent } from "../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../new-run-route";
import { NameRunDialog } from "./name-run-dialog";

const shell = vi.hoisted(() => ({ status: {} as Record<string, unknown>, listeners: new Set<() => void>() }));
vi.mock("../../../wardyn/model-access-context", async () => {
  const { useSyncExternalStore } = await import("react");
  const subscribe = (l: () => void) => {
    shell.listeners.add(l);
    return () => void shell.listeners.delete(l);
  };
  return {
    useModelAccessDoor: () => ({ openDoor: vi.fn(), refresh: vi.fn() }),
    useShellSetupStatus: () => ({ status: useSyncExternalStore(subscribe, () => shell.status) }),
  };
});
/** A new setup status reaching an open dialog, as the shell's poll delivers one. */
const setStatus = (status: Record<string, unknown>) =>
  act(() => {
    shell.status = status;
    shell.listeners.forEach((l) => l());
  });

const AUTONOMOUS: RunIntent = { shape: "agent_task", experience: "background", workload: { kind: "agent_task", agent: "claude-code", task: "x" } };
const LIFETIME = { default: { value: 3600 }, cap: { value: 7200 } };
const CLEAR = { ...SCENARIO_PREFLIGHT.member, limits: { lifetime_sec: LIFETIME } } as unknown as PreflightResult;
const tomorrow = (): StartChoice => ({ date: new Date(Date.now() + 86_400_000).toISOString().slice(0, 10), time: "12:00", zone: "UTC" });
const create = vi.fn();
/** A start this many days from now, on its own UTC date and time. */
const inDays = (days: number): StartChoice => {
  const iso = new Date(Date.now() + days * 86_400_000).toISOString();
  return { date: iso.slice(0, 10), time: iso.slice(11, 16), zone: "UTC" };
};
const withWait = (max_wait_sec: number | undefined) =>
  ({ ...CLEAR, runner_pool_slots: max_wait_sec === undefined ? undefined : { used: 1, waiting: 0, verdict: "starts_now", max_wait_sec } }) as PreflightResult;

const SCRATCH: NewRunOrigin = { kind: "scratch" };
function Seeded({ intent, schedule, origin = SCRATCH, children }: { intent: RunIntent; schedule?: StartChoice; origin?: NewRunOrigin; children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const draft = useNewRunDraft();
  React.useEffect(() => {
    dispatch({ type: "seed", origin, intent });
    dispatch({ type: "schedule", schedule });
  }, [dispatch, intent, schedule, origin]);
  return draft.intent === intent ? <>{children}</> : null;
}

function open(schedule: StartChoice | undefined, intent: RunIntent = AUTONOMOUS, origin?: NewRunOrigin) {
  render(
    <MemoryRouter>
      <OperatorProvider operator={false} principal="alice">
        <NewRunDraftProvider owner="alice">
          <Seeded intent={intent} schedule={schedule} origin={origin}>
            <NameRunDialog open onOpenChange={vi.fn()} onCreated={vi.fn()} />
          </Seeded>
        </NewRunDraftProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
}
const launchButton = () => screen.getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) });
const named = async (box: HTMLElement) => {
  await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "Nightly");
  await waitFor(() => expect(within(box).getByText(NR_LAUNCH.CHECKED_JUST_NOW)).toBeInTheDocument());
};

beforeEach(() => {
  shell.status = { features: { scheduled_runs: true } };
  create.mockReset().mockResolvedValue({ id: "run-1", state: "QUEUED" });
  vi.spyOn(runs, "preflightRunWire").mockResolvedValue(CLEAR);
  vi.spyOn(runs, "previewRunPolicyWire").mockResolvedValue({} as never);
  vi.spyOn(runs, "createRunWire").mockImplementation(create);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("Name this run: a start later", () => {
  it("says when it starts and creates with start_at and start_time_zone, which the check never carried", async () => {
    const schedule = tomorrow();
    open(schedule);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.STARTS(whenText(Date.parse(`${schedule.date}T12:00:00Z`), "UTC")))).toBeInTheDocument();
    expect(vi.mocked(runs.preflightRunWire).mock.calls[0][0]).not.toHaveProperty("start_at");
    await userEvent.click(launchButton());
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    expect(create.mock.calls[0][0]).toMatchObject({ title: "Nightly", start_at: `${schedule.date}T12:00`, start_time_zone: "UTC" });
  });

  it("holds Launch on a start in the past, with the board's sentence, and sends nothing", async () => {
    open({ date: "2020-01-01", time: "12:00", zone: "UTC" });
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.START_PAST)).toHaveAttribute("role", "status");
    expect(within(box).queryByRole("alert")).not.toBeInTheDocument();
    expect(launchButton()).toBeDisabled();
    expect(launchButton()).toHaveAttribute("aria-describedby", "name-run-start");
    expect(create).not.toHaveBeenCalled();
  });

  it("holds Launch once the chosen start passes under the open dialog", async () => {
    // Ten seconds before the chosen minute, so the start passes well before any minute-old check is asked again.
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(new Date("2026-06-10T11:59:40Z"));
    try {
      open({ date: "2026-06-10", time: "12:00", zone: "UTC" });
      const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
      await named(box);
      expect(launchButton()).toBeEnabled();
      await act(() => vi.advanceTimersByTimeAsync(25_000));
      expect(within(box).getByText(NR_RUN.START_PAST)).toBeInTheDocument();
      expect(launchButton()).toBeDisabled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("holds Launch on a start past 7 days less a background run's 24 hours, in the board's sentence", async () => {
    open(inDays(6.5));
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.START_FAR(scheduleDaysAhead()))).toHaveAttribute("role", "status");
    expect(launchButton()).toBeDisabled();
    expect(create).not.toHaveBeenCalled();
  });

  it("takes a start just inside that, whatever max_wait_sec the preflight answered: the server ignores it", async () => {
    vi.spyOn(runs, "preflightRunWire").mockResolvedValue(withWait(3600));
    open(inDays(5.9));
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).queryByRole("alert")).not.toBeInTheDocument();
    expect(launchButton()).toBeEnabled();
  });

  it("holds a Later start when the switch turns off with the dialog open, and starts the run now only on Run now", async () => {
    const schedule = tomorrow();
    open(schedule);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.STARTS(whenText(Date.parse(`${schedule.date}T12:00:00Z`), "UTC")))).toBeInTheDocument();
    setStatus({});
    expect(within(box).queryByText(/^Starts /)).not.toBeInTheDocument();
    expect(within(box).getByText(SCHEDULE_REFUSAL.OFF())).toBeInTheDocument();
    expect(launchButton()).toBeDisabled();
    expect(launchButton()).toHaveAttribute("aria-describedby", "name-run-start");
    await userEvent.click(launchButton());
    expect(create).not.toHaveBeenCalled();
    await userEvent.click(within(box).getByRole("button", { name: NR_RUN.TIMING_NOW }));
    expect(within(box).queryByText(SCHEDULE_REFUSAL.OFF())).not.toBeInTheDocument();
    await userEvent.click(launchButton());
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    expect(create.mock.calls[0][0]).not.toHaveProperty("start_at");
  });

  it("says the held row politely, not as an alert, and gives focus to Launch when Run now goes", async () => {
    open(tomorrow());
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    setStatus({});
    expect(within(box).getByText(SCHEDULE_REFUSAL.OFF())).toHaveAttribute("role", "status");
    // The sentence gives way from 20rem, so Run now sits beside it in the dialog and wraps under it on a phone.
    expect(within(box).getByText(SCHEDULE_REFUSAL.OFF())).toHaveClass("min-w-0", "flex-[1_1_20rem]");
    expect(within(box).queryByRole("alert")).not.toBeInTheDocument();
    await userEvent.click(within(box).getByRole("button", { name: NR_RUN.TIMING_NOW }));
    await waitFor(() => expect(launchButton()).toHaveFocus());
  });

  it("says a start the clocks skip politely, not as an alert, and holds Launch on it", async () => {
    open({ date: "2025-03-30", time: "01:30", zone: "Europe/London" });
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.START_CLOCK)).toHaveAttribute("role", "status");
    expect(within(box).queryByRole("alert")).not.toBeInTheDocument();
    expect(launchButton()).toBeDisabled();
  });

  it("holds a Later start as not known, never as off, until the server says the switch is on", async () => {
    shell.status = { unreachable: true };
    const schedule = tomorrow();
    open(schedule);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).getByText(NR_RUN.START_HELD_UNKNOWN)).toHaveAttribute("role", "status");
    expect(within(box).queryByText(SCHEDULE_REFUSAL.OFF())).not.toBeInTheDocument();
    expect(launchButton()).toBeDisabled();
    setStatus({ features: { scheduled_runs: true } });
    expect(within(box).queryByText(NR_RUN.START_HELD_UNKNOWN)).not.toBeInTheDocument();
    expect(within(box).getByText(NR_RUN.STARTS(whenText(Date.parse(`${schedule.date}T12:00:00Z`), "UTC")))).toBeInTheDocument();
    expect(launchButton()).toBeEnabled();
  });

  it("starts now, with no line and no start in the body, when the switch is off and nothing was scheduled, or the run is Interactive", async () => {
    shell.status = {};
    open(undefined);
    let box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).queryByText(/^Starts /)).not.toBeInTheDocument();
    expect(within(box).queryByRole("alert")).not.toBeInTheDocument();
    await userEvent.click(launchButton());
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    expect(create.mock.calls[0][0]).not.toHaveProperty("start_at");
    cleanup();

    shell.status = { features: { scheduled_runs: true } };
    create.mockClear();
    open(tomorrow(), { shape: "agent_task", experience: "interactive" });
    box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    expect(within(box).queryByText(/^Starts /)).not.toBeInTheDocument();
  });

  it("shows a start refusal as a sentence and never as its code", async () => {
    create.mockRejectedValue(new HttpError(422, "start_at_past", "start_at_past"));
    open(tomorrow());
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    await userEvent.click(launchButton());
    expect(await within(box).findByText(NR_RUN.START_PAST, { selector: "#name-run-sentence p" })).toBeInTheDocument();
    expect(within(box).queryByText("start_at_past")).not.toBeInTheDocument();
    create.mockRejectedValue(new HttpError(422, SCHEDULE_REFUSAL.UNAVAILABLE(), "scheduled_runs_unavailable"));
    await userEvent.click(launchButton());
    expect(await within(box).findByText(SCHEDULE_REFUSAL.UNAVAILABLE())).toBeInTheDocument();
  });
});

describe("Name this run: a repeating start from an assistant draft", () => {
  const WEEKLY: StartChoice = { date: "", time: "09:00", zone: "UTC", repeat: "weekly" };
  const SESSION = "6f1c2f6e-5d2a-4a43-9a53-0f0f6a1b2c3d";
  const origin: NewRunOrigin = { kind: "assistant", assistantSession: SESSION };
  const made = { id: "s-1", name: "Nightly", every: "weekly", time: "09:00", time_zone: "UTC", next_at: "2026-11-29T09:00:00Z" } as never;
  // Monday, a minute past 09:00 UTC: the weekly start this clock names is Tuesday (2).
  const MONDAY_0901 = Date.UTC(2026, 10, 30, 9, 1);

  it("names the assistant session on the schedule's create, as a run's create does", async () => {
    const createSchedule = vi.spyOn(runSchedules, "create").mockResolvedValue(made);
    open(WEEKLY, AUTONOMOUS, origin);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
    await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(1));
    expect(createSchedule.mock.calls[0][1]).toEqual({ "X-Wardyn-Assistant-Session": SESSION });
    expect(create).not.toHaveBeenCalled();
  });

  it("sends the weekday its line names, so the server can ask again when the first start has moved", async () => {
    const createSchedule = vi.spyOn(runSchedules, "create").mockResolvedValue(made);
    // 09:00 has passed, so the weekly start is Tuesday and the line says so.
    const now = vi.spyOn(Date, "now").mockReturnValue(MONDAY_0901);
    try {
      open(WEEKLY);
      const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
      await named(box);
      expect(within(box).getByText(/Repeats every week on Tuesday/)).toBeInTheDocument();
      await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
      await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(1));
      expect(createSchedule.mock.calls[0][0]).toMatchObject({ every: "weekly", weekday: 2 });
    } finally {
      now.mockRestore();
    }
  });

  it("shows the server's sentence and weekday after run_schedule_weekday_moved, and a second Create sends that weekday", async () => {
    // The server's clock puts the first start on Wednesday 2 December where this one says Tuesday 1 December: a skew that
    // must not ask the same question twice, nor promise a date this clock cannot vouch for.
    const sentence = "The first start now falls on Wednesday, not the weekday you confirmed. Check the schedule and create it again.";
    const createSchedule = vi
      .spyOn(runSchedules, "create")
      .mockRejectedValueOnce(new HttpError(409, sentence, "run_schedule_weekday_moved", "", "", "", undefined, "", "", "", "", "2026-12-02T09:00:00Z"))
      .mockResolvedValue(made);
    const now = vi.spyOn(Date, "now").mockReturnValue(MONDAY_0901);
    try {
      open(WEEKLY);
      const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
      await named(box);
      expect(within(box).getByText(/Repeats every week on Tuesday/)).toBeInTheDocument();
      await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
      expect(await within(box).findByText(sentence)).toBeInTheDocument();
      expect(createSchedule.mock.calls[0][0]).toMatchObject({ every: "weekly", weekday: 2 });
      // The line now names the server's day and no first date, and nothing was made or left the dialog.
      expect(within(box).getByText("Repeats every week on Wednesday at 09:00 UTC")).toBeInTheDocument();
      expect(within(box).queryByText(/Repeats every week on Tuesday/)).not.toBeInTheDocument();
      expect(createSchedule).toHaveBeenCalledTimes(1);
      await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
      await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(2));
      expect(createSchedule.mock.calls[1][0]).toMatchObject({ every: "weekly", weekday: 3 });
    } finally {
      now.mockRestore();
    }
  });

  it("names the server's day and no date when this clock is ahead of the server's across the start time", async () => {
    // This clock reads Tuesday 1 December 09:00:30 UTC, so its first start is Wednesday; the server's, 40 seconds behind,
    // still has Tuesday 09:00 to come. Searching on from this clock for a Tuesday would promise Tuesday 8 December.
    const sentence = "The first start now falls on Tuesday, not the weekday you confirmed. Check the schedule and create it again.";
    const createSchedule = vi
      .spyOn(runSchedules, "create")
      .mockRejectedValueOnce(new HttpError(409, sentence, "run_schedule_weekday_moved", "", "", "", undefined, "", "", "", "", "2026-12-01T09:00:00Z"))
      .mockResolvedValue(made);
    const now = vi.spyOn(Date, "now").mockReturnValue(Date.UTC(2026, 11, 1, 9, 0, 30));
    try {
      open(WEEKLY);
      const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
      await named(box);
      expect(within(box).getByText(/Repeats every week on Wednesday/)).toBeInTheDocument();
      await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
      expect(await within(box).findByText(sentence)).toBeInTheDocument();
      expect(createSchedule.mock.calls[0][0]).toMatchObject({ every: "weekly", weekday: 3 });
      expect(within(box).getByText("Repeats every week on Tuesday at 09:00 UTC")).toBeInTheDocument();
      expect(within(box).queryByText(/8 Dec/)).not.toBeInTheDocument();
      await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
      await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(2));
      expect(createSchedule.mock.calls[1][0]).toMatchObject({ every: "weekly", weekday: 2 });
    } finally {
      now.mockRestore();
    }
  });

  it("sends no weekday for a daily or weekdays schedule", async () => {
    const createSchedule = vi.spyOn(runSchedules, "create").mockResolvedValue(made);
    open({ ...WEEKLY, repeat: "daily" });
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
    await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(1));
    expect(createSchedule.mock.calls[0][0]).not.toHaveProperty("weekday");
  });

  it("sends no session header for a draft that did not come from an assistant", async () => {
    const createSchedule = vi.spyOn(runSchedules, "create").mockResolvedValue(made);
    open(WEEKLY);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await named(box);
    await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${RUN_SCHEDULE.CREATE}$`) }));
    await waitFor(() => expect(createSchedule).toHaveBeenCalledTimes(1));
    expect(createSchedule.mock.calls[0]).toHaveLength(1);
  });
});
