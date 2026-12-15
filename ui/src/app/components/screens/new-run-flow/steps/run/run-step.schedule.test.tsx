/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, isInaccessible, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { setField } from "../../../../../../test/set-field";
import { SCENARIO_POOLS } from "../../../../../lib/new-run-fixtures/scenarios/pools";
import { HttpError } from "../../../../../lib/api/core";
import { SCHEDULE_REFUSAL } from "../../../../../lib/schedule-refusals";
import type { RunnerPoolList } from "../../../../../lib/types/runner-pools";
import { NR_RUN } from "../../../../wardyn/copy/new-run/run";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import { SERVICE_FORM, SERVICE_FORM_ERRORS, SERVICE_PAUSE_WARNING } from "../../../../wardyn/copy/run-service";
import { NR_MACHINE } from "../../../../wardyn/copy/new-run/machine";
import { NR_WINDOW } from "../../../../wardyn/copy/new-run/window";
import { ModelAccessProvider } from "../../../../wardyn/model-access-context";
import { browserZone, scheduleDaysAhead, todayDate, type StartChoice } from "../../../../../lib/schedule";
import type { SetupStatus } from "../../../../../lib/types/setup";
import type { RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../../new-run-route";
import { RunStep } from "./run-step";

// The Run step asks the policy preview about a service through the shared checks hook; what it answered is the test's to say.
const checks = vi.hoisted(() => ({ warnings: [] as string[], error: null as unknown }));
vi.mock("../../draft/use-intent-checks", async (orig) => ({
  ...(await orig<typeof import("../../draft/use-intent-checks")>()),
  useDraftIdentity: () => ({ principal: "alice", resolved: true, revision: 1, authGeneration: 0 }),
  useIntentChecks: () => ({ preview: { result: { warnings: checks.warnings }, error: checks.error } }),
}));

const AGENT: RunIntent = { shape: "agent_task", experience: "interactive" };
const MEMBER = SCENARIO_POOLS.member;

// Text queries ignore CSS display; the barrier table renders a table and a card set and CSS shows one.
const WIDE = ".hidden{display:none}.md\\:block{display:block}.md\\:hidden{display:none}";
const sheet = document.createElement("style");
sheet.textContent = WIDE;

function Seeded({ intent, schedule, children }: { intent: RunIntent; schedule?: StartChoice; children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const [ready, setReady] = React.useState(false);
  React.useEffect(() => {
    dispatch({ type: "edit", apply: () => intent });
    if (schedule) dispatch({ type: "schedule", schedule });
    setReady(true);
  }, [dispatch, intent, schedule]);
  return ready ? children : null;
}
const Probe = () => <p data-testid="intent">{JSON.stringify(useNewRunDraft().intent)}</p>;
const ScheduleProbe = () => <p data-testid="schedule">{JSON.stringify(useNewRunDraft().schedule ?? null)}</p>;
const scheduleNow = () => JSON.parse(screen.getByTestId("schedule").textContent ?? "null");
const intentNow = (): RunIntent => JSON.parse(screen.getByTestId("intent").textContent ?? "{}");

function show(intent: RunIntent, list: RunnerPoolList = MEMBER, status: SetupStatus | null = null, schedule?: StartChoice) {
  document.head.append(sheet);
  const go = vi.fn();
  const load = vi.fn(async () => list);
  render(
    <MemoryRouter>
      <ModelAccessProvider status={status} onRefresh={() => {}}>
        <NewRunDraftProvider owner="alice">
          <Seeded intent={intent} schedule={schedule}>
            <RunStep location={{ screen: "step", step: "run" }} go={go} startFromScratch={() => {}} deps={{ load }} />
            <Probe />
            <ScheduleProbe />
          </Seeded>
        </NewRunDraftProvider>
      </ModelAccessProvider>
    </MemoryRouter>,
  );
  return { go, load };
}
// The select is on screen while the answer is still loading; it is enabled once the answer is in.
const poolSelect = async () => {
  const select = await screen.findByRole("combobox", { name: NR_RUN.POOL_LABEL });
  await waitFor(() => expect(select).toBeEnabled());
  return select;
};
const barrierRadio = (barrier: string) => screen.getAllByRole("radio", { name: barrier }).find((r) => !isInaccessible(r)) as HTMLInputElement;

afterEach(() => {
  cleanup();
  sheet.remove();
});

describe("Run step: machine kind (M5-Revised)", () => {
  it("starts on Container, with the barriers, and writes nothing until the person picks", async () => {
    show(AGENT);
    await poolSelect();
    expect(screen.getByRole("button", { name: NR_MACHINE.CONTAINER })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByText(NR_MACHINE.CONTAINER_HELP)).toBeInTheDocument();
    expect(barrierRadio("Wall")).toBeInTheDocument();
    expect(intentNow().machine_kind).toBeUndefined();
  });

  it("a virtual machine names Linux, says the VM is the barrier, drops the container barrier and comes back", async () => {
    show({ ...AGENT, confinement_class: "CC3" });
    await poolSelect();
    await userEvent.click(screen.getByRole("button", { name: NR_MACHINE.VM }));
    expect(intentNow().machine_kind).toBe("linux_vm");
    expect(intentNow().confinement_class).toBeUndefined();
    expect(screen.getByText(NR_MACHINE.VM_HELP)).toBeInTheDocument();
    expect(screen.getByText(NR_MACHINE.OS_LINUX_HELP)).toBeInTheDocument();
    expect(within(screen.getByRole("group", { name: NR_MACHINE.OS_LABEL })).getByRole("button", { name: NR_MACHINE.OS_LINUX })).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByText(NR_WINDOW.OS_WINDOWS_LATER)).toBeInTheDocument();
    const fact = screen.getByTestId("nr-vm-barrier");
    expect(within(fact).getByText(NR_MACHINE.BARRIER_VM)).toBeInTheDocument();
    expect(within(fact).getByText(NR_MACHINE.BARRIER_VM_WHY)).toBeInTheDocument();
    const changes = screen.getByRole("region", { name: NR_MACHINE.CHANGES_TITLE });
    expect(within(changes).getByText(NR_MACHINE.CHANGES_NETWORK_BODY)).toBeInTheDocument();
    expect(within(changes).getByText(NR_MACHINE.CHANGES_CLIPBOARD_BODY)).toBeInTheDocument();
    expect(screen.queryAllByRole("radio", { name: "Wall" }).filter((r) => !isInaccessible(r))).toHaveLength(0);
    // The pool stays: a VM still lands on a pool.
    expect(await poolSelect()).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: NR_MACHINE.CONTAINER }));
    expect(intentNow().machine_kind).toBeUndefined();
    expect(barrierRadio("Wall")).toBeInTheDocument();
  });
});

describe("Run step: Schedule for later", () => {
  const ON = { features: { scheduled_runs: true } } as SetupStatus;
  const AUTONOMOUS: RunIntent = { shape: "agent_task", experience: "background", workload: { kind: "agent_task", task: "x" } };
  const pick = async () => {
    await poolSelect();
    await userEvent.click(screen.getByRole("radio", { name: NR_RUN.TIMING_LATER }));
  };

  it("says Run now as a sentence, with no radio and no fields, when features.scheduled_runs is off or absent", async () => {
    for (const status of [null, { features: { scheduled_runs: false } } as SetupStatus, {} as SetupStatus]) {
      show(AUTONOMOUS, MEMBER, status);
      await poolSelect();
      expect(screen.queryByRole("radio", { name: NR_RUN.TIMING_LATER })).toBeNull();
      expect(screen.getByText(NR_RUN.TIMING_NOW)).toBeInTheDocument();
      expect(screen.queryByLabelText(NR_RUN.START_DATE)).not.toBeInTheDocument();
      cleanup();
    }
  });

  it("says a start the draft still holds as held when the switch is off or not known, never as Run now, and Run now clears it", async () => {
    // Not known: no status yet (null), or the stand-in the console makes up when the server cannot be reached.
    const unreachable = { unreachable: true } as SetupStatus;
    for (const [status, text] of [[{} as SetupStatus, SCHEDULE_REFUSAL.OFF()], [null, NR_RUN.START_HELD_UNKNOWN], [unreachable, NR_RUN.START_HELD_UNKNOWN]] as const) {
      show(AUTONOMOUS, MEMBER, status, { date: "2026-10-21", time: "02:00", zone: "UTC" });
      await poolSelect();
      expect(screen.getByText(text)).toHaveAttribute("role", "status");
      // The sentence gives way from 20rem, so Run now sits beside it on a wide row and wraps under it on a narrow one.
      expect(screen.getByText(text)).toHaveClass("min-w-0", "flex-[1_1_20rem]");
      expect(screen.queryByText(NR_RUN.TIMING_NOW_BODY, { exact: false })).not.toBeInTheDocument();
      expect(screen.queryByLabelText(NR_RUN.START_DATE)).not.toBeInTheDocument();
      await userEvent.click(screen.getByRole("button", { name: NR_RUN.TIMING_NOW }));
      expect(scheduleNow()).toBeNull();
      expect(screen.queryByText(text)).not.toBeInTheDocument();
      const now = screen.getByText(new RegExp(NR_RUN.TIMING_NOW_BODY)).closest("p");
      await waitFor(() => expect(now).toHaveFocus());
      // Not a control: focus lands on it so it does not fall to the page, and no ring says "press this".
      expect(now).toHaveClass("outline-none");
      cleanup();
    }
  });

  it("opens Date, Time and Time zone when on, losing its Coming soon, and tells nothing until a field is touched", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    const later = screen.getByRole("radio", { name: NR_RUN.TIMING_LATER });
    expect(later).toBeEnabled();
    expect(later).toBeChecked();
    expect(within(later.closest("label") as HTMLElement).queryByText(NR_SHARED.COMING_SOON)).not.toBeInTheDocument();
    expect(screen.getByLabelText(NR_RUN.START_DATE)).toBeInTheDocument();
    expect(screen.getByLabelText(NR_RUN.START_TIME)).toBeInTheDocument();
    expect(screen.getByLabelText(NR_RUN.START_ZONE)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    for (const label of [NR_RUN.START_DATE, NR_RUN.START_TIME]) expect(screen.getByLabelText(label)).not.toHaveAttribute("aria-invalid", "true");
    expect(screen.getByText(NR_RUN.START_HELP(scheduleDaysAhead()))).toBeInTheDocument();
    expect(scheduleNow()).toMatchObject({ date: "", time: "" });
  });

  it("tells the missing date once a field is touched, as an alert tied to the date and time by aria-describedby", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    setField(screen.getByLabelText(NR_RUN.START_TIME), "02:00");
    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent(NR_RUN.START_MISSING);
    const help = screen.getByText(NR_RUN.START_HELP(scheduleDaysAhead()));
    for (const label of [NR_RUN.START_DATE, NR_RUN.START_TIME]) {
      const input = screen.getByLabelText(label);
      expect(input).toHaveAttribute("aria-invalid", "true");
      expect(input.getAttribute("aria-describedby")?.split(" ")).toEqual([alert.id, help.id]);
    }
  });

  it("counts a zone changed on its own as touching the picker", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    await userEvent.selectOptions(screen.getByLabelText(NR_RUN.START_ZONE), "Asia/Tokyo");
    expect(screen.getByRole("alert")).toHaveTextContent(NR_RUN.START_MISSING);
  });

  it("ties the help to every field, and the error to none while there is no error", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    const help = screen.getByText(NR_RUN.START_HELP(scheduleDaysAhead()));
    expect(help.id).not.toBe("");
    for (const label of [NR_RUN.START_DATE, NR_RUN.START_TIME, NR_RUN.START_ZONE]) {
      expect(screen.getByLabelText(label).getAttribute("aria-describedby")).toBe(help.id);
    }
  });

  it("comes back with values already typed telling their problem at once, politely, and as an alert only once typed in", async () => {
    show(AUTONOMOUS, MEMBER, ON, { date: "2025-03-30", time: "01:30", zone: "Europe/London" });
    await poolSelect();
    expect(screen.getByText(NR_RUN.START_CLOCK)).toHaveAttribute("role", "status");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    setField(screen.getByLabelText(NR_RUN.START_TIME), "01:45");
    expect(screen.getByRole("alert")).toHaveTextContent(NR_RUN.START_CLOCK);
  });

  it("sets the earliest date from the picked zone's today and keeps the browser's zone first in the list", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    const date = screen.getByLabelText(NR_RUN.START_DATE);
    await userEvent.selectOptions(screen.getByLabelText(NR_RUN.START_ZONE), "Pacific/Kiritimati");
    expect(date).toHaveAttribute("min", todayDate("Pacific/Kiritimati"));
    const east = date.getAttribute("min");
    await userEvent.selectOptions(screen.getByLabelText(NR_RUN.START_ZONE), "Pacific/Pago_Pago");
    expect(date).toHaveAttribute("min", todayDate("Pacific/Pago_Pago"));
    expect(date.getAttribute("min")).not.toBe(east);
    const zone = screen.getByLabelText(NR_RUN.START_ZONE) as HTMLSelectElement;
    expect(zone.value).toBe("Pacific/Pago_Pago");
    expect(zone.options[0].value).toBe(browserZone());
  });

  it("starts the zone at the browser's, and says the start once it is a good one", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    await userEvent.selectOptions(screen.getByLabelText(NR_RUN.START_ZONE), "UTC");
    const date = new Date(Date.now() + 2 * 86_400_000).toISOString().slice(0, 10);
    setField(screen.getByLabelText(NR_RUN.START_DATE), date);
    setField(screen.getByLabelText(NR_RUN.START_TIME), "02:00");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/^Starts [A-Z][a-z]{2} \d{1,2} [A-Z][a-z]{2}, 02:00 \(UTC\)$/);
    expect(scheduleNow()).toEqual({ date, time: "02:00", zone: "UTC" });
  });

  it("refuses a past time and a start past 7 days less a background run's 24 hours, in the board's sentences", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    await userEvent.selectOptions(screen.getByLabelText(NR_RUN.START_ZONE), "UTC");
    setField(screen.getByLabelText(NR_RUN.START_DATE), "2020-01-01");
    setField(screen.getByLabelText(NR_RUN.START_TIME), "02:00");
    expect(screen.getByRole("alert")).toHaveTextContent(NR_RUN.START_PAST);
    expect(screen.getByLabelText(NR_RUN.START_DATE)).toHaveAttribute("aria-invalid", "true");
    setField(screen.getByLabelText(NR_RUN.START_DATE), new Date(Date.now() + 9 * 86_400_000).toISOString().slice(0, 10));
    expect(screen.getByRole("alert")).toHaveTextContent(NR_RUN.START_FAR(scheduleDaysAhead()));
    setField(screen.getByLabelText(NR_RUN.START_DATE), new Date(Date.now() + 5 * 86_400_000).toISOString().slice(0, 10));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("goes back to Run now, dropping the start", async () => {
    show(AUTONOMOUS, MEMBER, ON);
    await pick();
    await userEvent.click(screen.getByRole("radio", { name: NR_RUN.TIMING_NOW }));
    expect(scheduleNow()).toBeNull();
    expect(screen.queryByLabelText(NR_RUN.START_DATE)).not.toBeInTheDocument();
  });
});

// "Keep it running" under an Automation / script's command.
describe("Run step: Keep it running", () => {
  const SCRIPT: RunIntent = { shape: "application", experience: "background", workload: { kind: "command", command: "./serve --port 8080" } };
  const toggle = () => screen.getByRole("switch", { name: SERVICE_FORM.LABEL });

  it("is off by default, says what it does, and sends no service until it is turned on", async () => {
    show(SCRIPT);
    await poolSelect();
    expect(toggle()).toHaveAttribute("aria-checked", "false");
    expect(screen.getByText(SERVICE_FORM.HELP)).toBeInTheDocument();
    expect(screen.queryByText(SERVICE_FORM.RESTART_LABEL)).not.toBeInTheDocument();
    expect(intentNow()).not.toHaveProperty("service");
  });

  it("turns on with a restart on failure, then names a port with the check's defaults and a path", async () => {
    show(SCRIPT);
    await poolSelect();
    await userEvent.click(toggle());
    expect(intentNow().service).toEqual({ restart: "on_failure" });
    expect(screen.getByLabelText(SERVICE_FORM.PATH_LABEL)).toBeDisabled();
    expect(screen.getByText(SERVICE_FORM.PORT_HELP)).toBeInTheDocument();
    expect(screen.getByText(SERVICE_FORM.PATH_HELP)).toBeInTheDocument();
    setField(screen.getByLabelText(SERVICE_FORM.PORT_LABEL), "8080");
    expect(intentNow().service).toEqual({ restart: "on_failure", port: 8080, health: { interval_sec: 15, failure_threshold: 3 } });
    setField(screen.getByLabelText(SERVICE_FORM.PATH_LABEL), "/healthz");
    setField(screen.getByLabelText(SERVICE_FORM.EVERY_LABEL), "30");
    setField(screen.getByLabelText(SERVICE_FORM.FAILURES_LABEL), "5");
    expect(intentNow().service).toEqual({ restart: "on_failure", port: 8080, health: { path: "/healthz", interval_sec: 30, failure_threshold: 5 } });
    expect(screen.getByText(SERVICE_FORM.SECONDS)).toBeInTheDocument();
    expect(screen.getByText(SERVICE_FORM.FAILED_CHECKS)).toBeInTheDocument();
  });

  it("chooses Don't restart, and clearing the port keeps the typed check for the next port", async () => {
    const health = { path: "/ready", interval_sec: 30, failure_threshold: 5 };
    show({ ...SCRIPT, service: { restart: "on_failure", port: 8080, health } });
    await poolSelect();
    await userEvent.click(screen.getByRole("button", { name: SERVICE_FORM.RESTART_NEVER }));
    expect(intentNow().service?.restart).toBe("never");
    expect(screen.getByRole("button", { name: SERVICE_FORM.RESTART_ON_FAILURE })).toHaveAttribute("aria-pressed", "false");
    setField(screen.getByLabelText(SERVICE_FORM.PORT_LABEL), "");
    expect(intentNow().service).toEqual({ restart: "never", health });
    expect(screen.getByLabelText(SERVICE_FORM.PATH_LABEL)).toBeDisabled();
    setField(screen.getByLabelText(SERVICE_FORM.PORT_LABEL), "9090");
    expect(intentNow().service).toEqual({ restart: "never", port: 9090, health });
    expect(screen.getByLabelText(SERVICE_FORM.PATH_LABEL)).toHaveValue("/ready");
  });

  it("says which field is out of range, beside the field", async () => {
    show({ ...SCRIPT, service: { restart: "on_failure", port: 8080, health: { interval_sec: 15, failure_threshold: 3 } } });
    await poolSelect();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    const cases: [string, string, string][] = [
      [SERVICE_FORM.PORT_LABEL, "70000", SERVICE_FORM_ERRORS.PORT_INVALID],
      [SERVICE_FORM.PATH_LABEL, "healthz", SERVICE_FORM_ERRORS.PATH_INVALID],
      [SERVICE_FORM.EVERY_LABEL, "4", SERVICE_FORM_ERRORS.EVERY_INVALID],
      [SERVICE_FORM.FAILURES_LABEL, "11", SERVICE_FORM_ERRORS.FAILURES_INVALID],
    ];
    for (const [label, typed, text] of cases) {
      setField(screen.getByLabelText(label), typed);
      expect(screen.getByLabelText(label)).toHaveAttribute("aria-invalid", "true");
      expect(screen.getByText(text)).toHaveAttribute("role", "alert");
    }
    setField(screen.getByLabelText(SERVICE_FORM.PORT_LABEL), "8080");
    setField(screen.getByLabelText(SERVICE_FORM.PATH_LABEL), "/healthz");
    setField(screen.getByLabelText(SERVICE_FORM.EVERY_LABEL), "30");
    setField(screen.getByLabelText(SERVICE_FORM.FAILURES_LABEL), "5");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("says the service will be paused when the checks' warnings carry the server's sentence, and not otherwise", async () => {
    checks.warnings = [SERVICE_PAUSE_WARNING];
    show({ ...SCRIPT, service: { restart: "on_failure" } });
    await poolSelect();
    expect(screen.getByText(SERVICE_PAUSE_WARNING)).toBeInTheDocument();
    cleanup();
    checks.warnings = [];
    show({ ...SCRIPT, service: { restart: "on_failure" } });
    await poolSelect();
    expect(screen.queryByText(SERVICE_PAUSE_WARNING)).not.toBeInTheDocument();
    cleanup();
    checks.warnings = [SERVICE_PAUSE_WARNING];
    show(SCRIPT);
    await poolSelect();
    expect(screen.queryByText(SERVICE_PAUSE_WARNING)).not.toBeInTheDocument();
    checks.warnings = [];
  });

  it("draws Ports as an Optional section once it is on, and takes them away when it is turned off", async () => {
    show({ ...SCRIPT, service: { restart: "on_failure" } });
    await poolSelect();
    const ports = screen.getByRole("group", { name: NR_RUN.PORTS_LABEL });
    expect(within(ports.closest("section") as HTMLElement).getByText(NR_SHARED.OPTIONAL)).toBeInTheDocument();
    expect(screen.queryByText(NR_RUN.PORT_REQUIRED)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: NR_RUN.PORT_ADD }));
    await userEvent.click(screen.getByRole("checkbox", { name: NR_RUN.PORT_INBOUND_LABEL }));
    expect(intentNow().inline_policy?.ui_apps).toEqual([{ name: "app1", port: 0, path: "/", inbound: true }]);
    await userEvent.click(toggle());
    expect(screen.queryByText(NR_RUN.PORTS_LABEL)).not.toBeInTheDocument();
    expect(intentNow()).not.toHaveProperty("inline_policy");
  });

  it("says the organisation has not turned on inbound access when the server refuses the inbound port", async () => {
    const inbound: RunIntent = { ...SCRIPT, service: { restart: "on_failure" }, inline_policy: { ui_apps: [{ name: "api", port: 8080, path: "/", inbound: true }] } };
    show(inbound);
    await poolSelect();
    expect(screen.queryByText(NR_RUN.PORT_INBOUND_REFUSED)).not.toBeInTheDocument();
    cleanup();
    // The wire's reason is shared by the feature doors: the envelope's feature says which one.
    checks.error = new HttpError(403, "Custom components aren't turned on for you. Ask your admin.", "capability_feature", "", "", "", undefined, "", "", "", "custom_component");
    show(inbound);
    await poolSelect();
    expect(screen.queryByText(NR_RUN.PORT_INBOUND_REFUSED)).not.toBeInTheDocument();
    cleanup();
    checks.error = new HttpError(403, "Inbound apps aren't turned on for you. Ask your admin, or declare the app without inbound.", "capability_feature", "", "", "", undefined, "", "", "", "inbound");
    show(inbound);
    await poolSelect();
    expect(screen.getByText(NR_RUN.PORT_INBOUND_REFUSED)).toHaveAttribute("role", "alert");
    checks.error = null;
  });

  it("is not offered for an agent task, an application server, or a virtual machine", async () => {
    show({ shape: "application", experience: "interactive", startup: { kind: "command", command: "npm run dev" }, inline_policy: { ui_apps: [{ name: "web", port: 3000, path: "/" }] } });
    await poolSelect();
    expect(screen.queryByRole("switch", { name: SERVICE_FORM.LABEL })).not.toBeInTheDocument();
    cleanup();
    show({ ...SCRIPT, workload: { kind: "agent_task", task: "x" } });
    await poolSelect();
    expect(screen.queryByRole("switch", { name: SERVICE_FORM.LABEL })).not.toBeInTheDocument();
    cleanup();
    show({ ...SCRIPT, machine_kind: "linux_vm" });
    await poolSelect();
    expect(screen.queryByRole("switch", { name: SERVICE_FORM.LABEL })).not.toBeInTheDocument();
  });
});
