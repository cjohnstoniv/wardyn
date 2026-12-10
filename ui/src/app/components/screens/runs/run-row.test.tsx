/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// F1 (#1197 L5, PR #1317 review) — Revive-from-row is the one row action
// that acts IN PLACE (POST /runs/{id}/revive) instead of navigating; this
// pins the click itself. runs-model.test.ts already pins that a lost `by=you`
// row gets action:"revive" in the first place.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { makeRun } from "../../../../test/factories";
import { aheadByHours } from "../../../lib/test-clock";
import type { AgentRun } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";
import { RUNS_ROW_ACTION, RUNS_ROW_WORD } from "../../wardyn/copy/runs-landing";
import { HttpError, TIMEOUT_STATUS } from "../../../lib/api/core";
import { CANCEL_NOT_STARTED } from "../../wardyn/copy/cancel-not-started";
import { RunRow } from "./run-row";
import { rowPresentation } from "./runs-model";
import { REVIVE_RESULT_UNKNOWN } from "../../wardyn/copy/run-lifetime";
import { SERVICE_HEALTH } from "../../wardyn/copy/run-service";

const signInMock = vi.fn();
vi.mock("../../../lib/api/run-sign-in", () => ({ runSignIn: { get: (...a: unknown[]) => signInMock(...a) } }));
const reviveRunMock = vi.fn();
const killRunMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { reviveRun: (...a: unknown[]) => reviveRunMock(...a), killRun: (...a: unknown[]) => killRunMock(...a) },
}));
const toastErrorMock = vi.fn();
const toastInfoMock = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastErrorMock(...a), info: (...a: unknown[]) => toastInfoMock(...a), success: vi.fn() },
}));

function renderRow(run: AgentRun) {
  return render(
    <MemoryRouter initialEntries={["/runs"]}>
      <RunRow run={run} />
    </MemoryRouter>,
  );
}

beforeEach(() => vi.clearAllMocks());

describe("RunRow — Revive (F1)", () => {
  it("a lost row I own offers Revive, and clicking it calls reviveRun — never a navigation", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockResolvedValue({ run_id: "run-1", denied_added: [], proxy_release: "r1" });
    const run = makeRun({ attention: { kind: "lost", by: "you", pending: 0 } });
    renderRow(run);
    const button = screen.getByRole("button", { name: /^Revive/ });
    await user.click(button);
    await waitFor(() => expect(reviveRunMock).toHaveBeenCalledWith(run.id, undefined));
  });

  it("shows Reviving… while the call is in flight, then Revive again on failure", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    let reject!: (e: Error) => void;
    reviveRunMock.mockReturnValue(new Promise((_res, rej) => { reject = rej; }));
    const run = makeRun({ attention: { kind: "lost", by: "you", pending: 0 } });
    renderRow(run);
    await user.click(screen.getByRole("button", { name: /^Revive/ }));
    expect(await screen.findByRole("button", { name: /^Reviving… \(about a minute\)/ })).toBeInTheDocument();
    reject(new Error("boom"));
    expect(await screen.findByRole("button", { name: /^Revive/ })).toBeInTheDocument();
    expect(toastErrorMock).toHaveBeenCalled();
  });

  it("a wait that ended before the runner answered says the result is unknown, not an error", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "Could not reach the control plane."));
    renderRow(makeRun({ attention: { kind: "lost", by: "you", pending: 0 } }));
    await user.click(screen.getByRole("button", { name: /^Revive/ }));
    await waitFor(() => expect(toastInfoMock).toHaveBeenCalledWith(REVIVE_RESULT_UNKNOWN));
    expect(toastErrorMock).not.toHaveBeenCalled();
  });

  it("by=owner (not you): no action button at all", () => {
    const run = makeRun({ attention: { kind: "lost", by: "owner", pending: 0 } });
    renderRow(run);
    expect(screen.queryByRole("button", { name: /^Revive/ })).not.toBeInTheDocument();
  });

  // F12 (PR #1317 round-2 review): the run page's own Revive already reports
  // newly-blocked hosts — the row's Revive is the identical call and owed
  // the same toast, not a silent success.
  it("F12: reports newly-blocked hosts on a successful revive", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockResolvedValue({ run_id: "run-1", denied_added: ["evil.example"], proxy_release: "r1" });
    const run = makeRun({ attention: { kind: "lost", by: "you", pending: 0 } });
    renderRow(run);
    await user.click(screen.getByRole("button", { name: /^Revive/ }));
    await waitFor(() => expect(toastInfoMock).toHaveBeenCalledWith("Policy updated at revive: 1 host now blocked."));
  });

  // F18 (PR #1317 round-2 review): no k8s revive in 0.8 — the run page's own
  // lifetime banner already treats a k8s lost run as not revivable, so the
  // row must not dangle a button the run page itself won't honour.
  it("F18: a k8s lost row I own offers no Revive at all", () => {
    const run = makeRun({ attention: { kind: "lost", by: "you", pending: 0 }, runner_target: "k8s" });
    renderRow(run);
    expect(screen.queryByRole("button", { name: /^Revive/ })).not.toBeInTheDocument();
  });
});

// M2: the Runs row reads a sign-in for the viewer's own RUNNING sign-in runs only.
describe("RunRow — a waiting sign-in (M2)", () => {
  const signInRun = (o: Partial<AgentRun> = {}) =>
    makeRun({ task: "harness login", agent: "aws-sso", state: "RUNNING", created_by: "me", ...o });
  const renderMine = (run: AgentRun, principal = "me") =>
    render(
      <OperatorProvider operator={false} principal={principal}>
        <MemoryRouter initialEntries={["/runs"]}>
          <RunRow run={run} />
        </MemoryRouter>
      </OperatorProvider>,
    );

  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());
  // The read loop is a lazy chunk: let its import land, then its first read.
  const flush = () =>
    act(async () => {
      await vi.dynamicImportSettled();
      await vi.advanceTimersByTimeAsync(0);
    });

  it("answers waiting: the amber word and the Sign in action, in the Running section", async () => {
    signInMock.mockResolvedValue({
      state: "waiting",
      verification_url: "https://device.sso.us-east-1.amazonaws.com/?user_code=ABCD-EFGH",
      user_code: "ABCD-EFGH",
    });
    renderMine(signInRun());
    await flush();
    expect(screen.getByText(RUNS_ROW_WORD.WAITING_SIGN_IN)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: new RegExp(`^${RUNS_ROW_ACTION.SIGN_IN}`) })).toBeInTheDocument();
    expect(screen.getByTestId("run-row")).not.toHaveAttribute("data-attention");
  });

  it("names the Sign in button after its run, so a list of them is not N identical buttons", async () => {
    signInMock.mockResolvedValue({ state: "waiting", verification_url: "https://device.sso.us-east-1.amazonaws.com/?user_code=ABCD-EFGH", user_code: "ABCD-EFGH" });
    const run = signInRun();
    renderMine(run);
    await flush();
    const button = screen.getByRole("button", { name: new RegExp(`^${RUNS_ROW_ACTION.SIGN_IN}`) });
    expect(button.getAttribute("aria-label")).toMatch(new RegExp(`^${RUNS_ROW_ACTION.SIGN_IN}: .+`));
    expect(button).toHaveTextContent(RUNS_ROW_ACTION.SIGN_IN);
  });

  it("answers not_waiting: the row is the plain Running row", async () => {
    signInMock.mockResolvedValue({ state: "not_waiting" });
    renderMine(signInRun());
    await flush();
    expect(signInMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText(RUNS_ROW_WORD.RUNNING)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: new RegExp(`^${RUNS_ROW_ACTION.SIGN_IN}`) })).not.toBeInTheDocument();
  });

  it("a run that queued for minutes still gets its grace once it is RUNNING: not_waiting, then waiting", async () => {
    signInMock
      .mockResolvedValueOnce({ state: "not_waiting" })
      .mockResolvedValue({ state: "waiting", verification_url: "https://device.sso.us-east-1.amazonaws.com/?user_code=ABCD-EFGH", user_code: "ABCD-EFGH" });
    renderMine(signInRun({ created_at: new Date(Date.now() - 10 * 60_000).toISOString() }));
    await flush();
    expect(screen.queryByText(RUNS_ROW_WORD.WAITING_SIGN_IN)).not.toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(screen.getByText(RUNS_ROW_WORD.WAITING_SIGN_IN)).toBeInTheDocument();
  });

  it("a failed read draws nothing on the row", async () => {
    signInMock.mockRejectedValue(new Error("503"));
    renderMine(signInRun());
    await flush();
    expect(signInMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText(RUNS_ROW_WORD.RUNNING)).toBeInTheDocument();
  });

  it.each([
    ["someone else's sign-in run", signInRun({ created_by: "someone-else" }), "me"],
    ["an unresolved identity", signInRun(), ""],
    ["a run that is not a sign-in", makeRun({ created_by: "me" }), "me"],
    ["a sign-in run that is not running", signInRun({ state: "COMPLETED" }), "me"],
  ])("reads nothing for %s", async (_n, run, principal) => {
    renderMine(run, principal);
    await flush();
    expect(signInMock).not.toHaveBeenCalled();
  });
});

// 0.9 (M-RN-3 RS8): a run on a person's own computer names it in the meta line, and says Offline while it is
// offline: neutral words, never the row's accent. rowPresentation (hue, word, action) is runs-model.test.ts's.
describe("RunRow — a local run's meta line (RS8)", () => {
  const local = (over: Partial<AgentRun> = {}) =>
    makeRun({ repo: "acme/payments", state: "RUNNING", placement: "local", runner_id: "11111111-2222-3333-4444-555555555555", runner_name: "laptop-7", runner_online: true, ...over });
  const metaOf = () => screen.getByTestId("run-row").querySelector("[title]")?.textContent ?? "";

  it("adds 'On {name}' after the repo", () => {
    renderRow(local());
    expect(metaOf()).toMatch(/^acme\/payments · On laptop-7 · started /);
  });

  it("adds Offline while the computer is offline, and not while it is online or unknown", () => {
    const offline = renderRow(local({ runner_online: false }));
    expect(metaOf()).toMatch(/^acme\/payments · On laptop-7 · Offline · started /);
    offline.unmount();
    renderRow(local({ runner_online: undefined }));
    expect(metaOf()).not.toMatch(/Offline/);
  });

  it("leaves a remote run's meta line as it was", () => {
    renderRow(makeRun({ repo: "acme/payments", state: "RUNNING", placement: "remote", runner_online: false }));
    expect(metaOf()).toMatch(/^acme\/payments · started /);
  });
});

describe("RunRow — the machine kind in the meta line (UXR-31)", () => {
  const metaOf = () => screen.getByTestId("run-row").querySelector("[title]")?.textContent ?? "";

  it("names a macOS VM and a Linux VM after the repo, and says nothing for a container", () => {
    const mac = renderRow(makeRun({ repo: "acme/payments", state: "RUNNING", machine_kind: "macos_vm" }));
    expect(metaOf()).toMatch(/^acme\/payments · macOS VM · started /);
    mac.unmount();
    const linux = renderRow(makeRun({ repo: "acme/payments", state: "RUNNING", machine_kind: "linux_vm" }));
    expect(metaOf()).toMatch(/^acme\/payments · Linux VM · started /);
    linux.unmount();
    renderRow(makeRun({ repo: "acme/payments", state: "RUNNING" }));
    expect(metaOf()).toMatch(/^acme\/payments · started /);
  });
});

describe("RunRow — a paused run (UXR-24)", () => {
  it("says Paused in a neutral chip, not Running", () => {
    renderRow(makeRun({ state: "RUNNING", paused_at: aheadByHours(-1), paused_reason: "idle" }));
    const pill = screen.getByText("Paused").closest("span[class*='rounded']") as HTMLElement;
    expect(pill.className).not.toMatch(/info|success|warning|danger/);
    expect(screen.queryByText("Running")).toBeNull();
  });
});

describe("RunRow — a scheduled run", () => {
  const queued = (reason: string, over: Partial<AgentRun> = {}) =>
    makeRun({
      id: "run-9", state: "QUEUED", title: "Nightly dependency bump", repo: "acme/web-app", created_by: "me",
      queue: { pool_id: "p", queued_at: "", deadline_at: "", position: 0, reason, start_at: "2026-10-21T02:00:00Z", time_zone: "UTC" },
      ...over,
    });

  it("reads Scheduled with starts {when} in its meta line, and Cancel run asks before it kills", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    killRunMock.mockResolvedValue(undefined);
    renderRow(queued("scheduled"));
    expect(screen.getByText("Scheduled")).toBeInTheDocument();
    expect(screen.getByTitle(/· starts Wed 21 Oct, 02:00 \(UTC\)$/)).toBeInTheDocument();
    expect(screen.queryByText(/started/)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^Cancel run/ }));
    expect(killRunMock).not.toHaveBeenCalled();
    // A scheduled run has no sandbox, so the question is a plain cancel and does not talk about tearing one down.
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(CANCEL_NOT_STARTED.BODY);
    expect(dialog).not.toHaveTextContent(/sandbox|credentials/i);
    expect(screen.queryByRole("button", { name: "End run" })).toBeNull();
    await user.click(within(dialog).getByRole("button", { name: CANCEL_NOT_STARTED.CONFIRM }));
    await waitFor(() => expect(killRunMock).toHaveBeenCalledWith("run-9", { notStarted: true }));
  });

  // The run starts while its Cancel confirm is open: the confirm said nothing was set up, so it closes, and the toast
  // says the run started and was not cancelled. Nothing is sent: ending a started run is the End run confirm's.
  it("closes the Cancel confirm and says so when the same row's run starts while it is open", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const view = renderRow(queued("scheduled"));
    await user.click(screen.getByRole("button", { name: /^Cancel run/ }));
    expect(await screen.findByRole("alertdialog")).toHaveTextContent(CANCEL_NOT_STARTED.BODY);
    view.rerender(
      <MemoryRouter initialEntries={["/runs"]}>
        <RunRow run={queued("scheduled", { state: "RUNNING", queue: undefined })} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(screen.queryByText(CANCEL_NOT_STARTED.BODY)).toBeNull();
    expect(toastInfoMock).toHaveBeenCalledWith(CANCEL_NOT_STARTED.STARTED("Nightly dependency bump"), { description: CANCEL_NOT_STARTED.STARTED_NEXT });
    expect(killRunMock).not.toHaveBeenCalled();
  });

  // The run ended while its Cancel confirm was open: it has no End run to point to, so the confirm closes with no
  // "has started" toast, and nothing is sent.
  it("closes the Cancel confirm without the started toast when the same row's run ended while it is open", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const view = renderRow(queued("scheduled"));
    await user.click(screen.getByRole("button", { name: /^Cancel run/ }));
    expect(await screen.findByRole("alertdialog")).toHaveTextContent(CANCEL_NOT_STARTED.BODY);
    view.rerender(
      <MemoryRouter initialEntries={["/runs"]}>
        <RunRow run={queued("scheduled", { state: "KILLED", queue: undefined })} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(toastInfoMock).not.toHaveBeenCalled();
    expect(killRunMock).not.toHaveBeenCalled();
  });

  it("reads Waiting for sign-in with was due {when}, and a Sign in button that goes to the run", async () => {
    renderRow(queued("owner_sign_in"));
    expect(screen.getByText(RUNS_ROW_WORD.WAITING_SIGN_IN)).toBeInTheDocument();
    expect(screen.getByTitle(/· was due Wed 21 Oct, 02:00 \(UTC\)$/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: new RegExp(`^${RUNS_ROW_ACTION.SIGN_IN}`) })).toBeInTheDocument();
  });

  it("says a run that waited out its sign-in was not started, in place of its times", () => {
    renderRow(makeRun({ state: "FAILED", title: "Nightly dependency bump", repo: "acme/web-app", status_reason: "queue_sign_in_timeout" }));
    expect(screen.getByText("Failed")).toBeInTheDocument();
    expect(screen.getByTitle(/This run waited too long for your sign-in and was not started\.$/)).toBeInTheDocument();
    expect(screen.queryByTitle(/ran /)).not.toBeInTheDocument();
  });

  it("keeps started … for a run that is only queued for a slot", () => {
    renderRow(queued("runner_pool_at_capacity"));
    expect(screen.getByText("Queued")).toBeInTheDocument();
    expect(screen.getByTitle(/· started /)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Cancel run/ })).not.toBeInTheDocument();
  });
});

// #3039: the row's status is the run header's pill, so Completed and Killed no longer read as the same grey word.
describe("RunRow — the status pill", () => {
  const pillOf = (word: string) => screen.getByText(word).closest("span[class*='rounded']") as HTMLElement;

  it("renders the status as the badge, and Completed and Killed differ", () => {
    const killed = renderRow(makeRun({ state: "KILLED", title: "Reindex search", ended_at: "2026-10-20T10:00:00Z" }));
    expect(pillOf("Killed").className).toMatch(/bg-danger/);
    killed.unmount();
    renderRow(makeRun({ state: "COMPLETED", title: "Migrate invoices", ended_at: "2026-10-20T10:00:00Z" }));
    expect(pillOf("Completed").className).not.toMatch(/bg-danger/);
  });

  it("keeps an amber chip on an attention row", () => {
    const run = makeRun({ attention: { kind: "approval", by: "you", pending: 1 } });
    renderRow(run);
    expect(pillOf(rowPresentation(run).word).className).toMatch(/warning/);
  });
});

// Mock r15 T1-b: a live service says its health in place of Running, on the same row and under the same group.
describe("RunRow — the glyph and the chip are one colour", () => {
  const glyphOf = (container: HTMLElement) => container.querySelector("svg[aria-hidden='true']") as SVGElement;

  it.each([
    ["RUNNING", "text-success"],
    ["COMPLETED", "text-success"],
    ["KILLED", "text-danger"],
    ["PENDING", "text-muted-foreground"],
  ] as const)("a %s row draws its glyph in %s", (state, cls) => {
    const { container } = renderRow(makeRun({ state }));
    expect(glyphOf(container).getAttribute("class")).toContain(cls);
  });
});

describe("RunRow: a live service's health chip", () => {
  const pillOf = (word: string) => screen.getByText(word).closest("span[class*='rounded']") as HTMLElement;
  const service = (service_status?: AgentRun["service_status"], over: Partial<AgentRun> = {}) =>
    makeRun({ service: { restart: "on_failure" }, service_status, ...over });
  const seen = (health: "starting" | "healthy" | "unhealthy" | "unknown", restarts = 0): AgentRun["service_status"] =>
    ({ health, restarts, observed_at: new Date().toISOString() });

  it("says Healthy with the restart suffix, in the success tone", () => {
    renderRow(service(seen("healthy", 3)));
    expect(pillOf("Healthy · 3 restarts").className).toMatch(/success/);
    expect(screen.queryByText(RUNS_ROW_WORD.RUNNING)).not.toBeInTheDocument();
  });

  it("says Unhealthy in the warning tone with the singular suffix, and the row does not move to Needs you", () => {
    const { container } = renderRow(service(seen("unhealthy", 1)));
    expect(pillOf("Unhealthy · 1 restart").className).toMatch(/warning/);
    expect(container.querySelector("[data-attention]")).toBeNull();
  });

  it("says Starting until the first read, Health unknown in a neutral tone, and plain Running for any other run", () => {
    const starting = renderRow(service(undefined, { created_at: aheadByHours(-0.05), admitted_at: aheadByHours(-0.05) }));
    expect(pillOf("Starting").className).toMatch(/info/);
    starting.unmount();
    // no reading and past the ten-minute grace from admission: Health unknown, as renewal reads it
    const lapsed = renderRow(service(undefined, { created_at: aheadByHours(-0.2), admitted_at: aheadByHours(-0.2) }));
    expect(pillOf(SERVICE_HEALTH.unknown.word).className).toMatch(/muted/);
    expect(screen.queryByText("Starting")).not.toBeInTheDocument();
    lapsed.unmount();
    const unknown = renderRow(service(seen("unknown")));
    expect(pillOf(SERVICE_HEALTH.unknown.word).className).toMatch(/muted/);
    unknown.unmount();
    renderRow(makeRun());
    expect(screen.getByText(RUNS_ROW_WORD.RUNNING)).toBeInTheDocument();
  });

  it("with Wardyn's check opted in, a missing check reading past the grace reads Health unknown; the same run without it Healthy", () => {
    const long = { created_at: aheadByHours(-2), admitted_at: aheadByHours(-2) };
    const probe = { restart: "on_failure" as const, port: 8080, health: { interval_sec: 15, failure_threshold: 3, probe: "control_plane" as const } };
    const opted = renderRow(service(seen("healthy"), { ...long, service: probe }));
    expect(pillOf(SERVICE_HEALTH.unknown.word).className).toMatch(/muted/);
    opted.unmount();
    renderRow(service(seen("healthy"), long));
    expect(pillOf("Healthy").className).toMatch(/success/);
  });

  it("keeps an attention row's amber chip and a finished service's own state", () => {
    const attention = renderRow(service(seen("healthy"), { attention: { kind: "approval", by: "you", pending: 1 } }));
    expect(screen.queryByText("Healthy")).not.toBeInTheDocument();
    attention.unmount();
    renderRow(service(seen("healthy"), { state: "FAILED", ended_at: aheadByHours(-2) }));
    expect(screen.getByText("Failed")).toBeInTheDocument();
    expect(screen.queryByText("Healthy")).not.toBeInTheDocument();
  });
});

describe("RunRow: the time a kept run ran", () => {
  const t0 = Math.floor(Date.now() / 1000) * 1000 - 3 * 86_400_000;
  const at = (offsetMs: number) => new Date(t0 + offsetMs).toISOString();
  const kept = { created_at: at(0), lost_reason: "ended", lost_at: at(9 * 60_000) } as const;

  it("reads the same ran time before and after the cleanup that sets ended_at", () => {
    const { unmount } = renderRow(makeRun({ ...kept, state: "RUNNING" }));
    expect(screen.getByTitle(/ · ran 9m 0s$/)).toBeInTheDocument();
    unmount();
    renderRow(makeRun({ ...kept, state: "STOPPED", ended_at: at(2 * 86_400_000) }));
    expect(screen.getByTitle(/ · ran 9m 0s$/)).toBeInTheDocument();
  });

  it("keeps ended_at for an ordinary terminal run", () => {
    renderRow(makeRun({ created_at: at(0), state: "COMPLETED", ended_at: at(5 * 60_000) }));
    expect(screen.getByTitle(/ · ran 5m 0s$/)).toBeInTheDocument();
  });
});
