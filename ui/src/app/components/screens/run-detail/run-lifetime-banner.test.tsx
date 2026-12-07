/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// RL-15 (#580, #1197 L5): the run page's one lifetime banner — lost/ended/
// paused/ending-soon are mutually exclusive server facts, so this pins each
// state's own copy and actions, and that only one ever renders (the
// tightened note is the one exception, F19).
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { makeRun } from "../../../../test/factories";
import type { ApprovalRequest, RunDetail } from "../../../lib/types";
import { HttpError, setExpectedPrincipal, TIMEOUT_STATUS } from "../../../lib/api/core";
import { OperatorProvider } from "../../wardyn/operator-context";
import { RunLifetimeBanner } from "./run-lifetime-banner";
import { keptUntilText, weekdayClock } from "./run-ends-row";
import { shortTime } from "../../../lib/format";
import { ELEV } from "../../wardyn/copy/elevation";

const reviveRunMock = vi.fn();
const setRunEndAndWaitMock = vi.fn();
const killRunMock = vi.fn();
const resumeRunMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: {
    reviveRun: (...a: unknown[]) => reviveRunMock(...a),
    setRunEndAndWait: (...a: unknown[]) => setRunEndAndWaitMock(...a),
    killRun: (...a: unknown[]) => killRunMock(...a),
    resumeRun: (...a: unknown[]) => resumeRunMock(...a),
  },
}));
// A local run lost to an outage reads its late-stop row; every other case never asks.
const listAuditMock = vi.fn();
vi.mock("../../../lib/api/audit", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api/audit")>()),
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
}));
const listRequestsMock = vi.fn();
vi.mock("../../../lib/api/governance-requests", () => ({
  requests: { list: (...a: unknown[]) => listRequestsMock(...a), create: vi.fn() },
}));
const toastInfoMock = vi.fn();
const toastErrorMock = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastErrorMock(...a), success: vi.fn(), warning: vi.fn(), info: (...a: unknown[]) => toastInfoMock(...a) },
}));

const NOW = Date.now();
const OWNER = "test-user";
const detail = (o: Partial<RunDetail> = {}): RunDetail => makeRun({ created_by: OWNER, ...o }) as RunDetail;

// The default context (DEFAULT_ME_IDENTITY) is fail-open operator:true, which
// is why plain `render` below still sees every action button — this helper
// is only needed where a case cares about a SPECIFIC identity (F16).
function renderBanner(
  run: RunDetail,
  pending: ApprovalRequest[] = [],
  onChanged: () => void = () => {},
  opts: { operator?: boolean; principal?: string } = {},
) {
  return render(
    <OperatorProvider operator={opts.operator ?? true} principal={opts.principal ?? OWNER}>
      <RunLifetimeBanner run={run} pending={pending} onChanged={onChanged} />
    </OperatorProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  reviveRunMock.mockResolvedValue({ run_id: "run-1", denied_added: [], proxy_release: "r1" });
  setRunEndAndWaitMock.mockResolvedValue({ id: "run-1", ends_at: null, wait_budget_sec: 0, capped: [] });
  killRunMock.mockResolvedValue(undefined);
  resumeRunMock.mockResolvedValue(undefined);
  listAuditMock.mockReset().mockResolvedValue([]);
});

describe("RunLifetimeBanner — terminal guard (F3)", () => {
  it.each(["KILLED", "STOPPED", "FAILED", "COMPLETED", "ARCHIVED"])(
    "a %s run that was lost to a reboot renders NOTHING — only a revive clears lost_*, never a terminal transition",
    (state) => {
      const run = detail({ state, lost_reason: "reboot" });
      const { container } = renderBanner(run);
      expect(container).toBeEmptyDOMElement();
    },
  );

  it("a KILLED, lease-ended run also renders nothing (not stuck showing Extend to revive forever)", () => {
    const run = detail({ state: "KILLED", lost_reason: "ended", lost_at: new Date(NOW - 60_000).toISOString() });
    const { container } = renderBanner(run);
    expect(container).toBeEmptyDOMElement();
  });
});

describe("RunLifetimeBanner — lost (reboot)", () => {
  it("a Claude Code run lost to a reboot: LOST_TITLE, the Claude-continues body, Revive/Extend/End run", () => {
    const run = detail({ lost_reason: "reboot", ends_at: new Date(NOW + 3600_000).toISOString(), agent: "claude-code" });
    renderBanner(run);
    expect(screen.getByText("This run's sandbox stopped")).toBeInTheDocument();
    expect(screen.getByText(/continues the Claude Code conversation/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Extend" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
    // Reboot, not outage: the outage-only sentence must not appear.
    expect(screen.queryByText(/unreachable for over an hour/)).not.toBeInTheDocument();
  });

  it("clicking Revive calls reviveRun and reports newly-blocked hosts, then refreshes", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockResolvedValue({ run_id: "run-1", denied_added: ["a.com", "b.com"], proxy_release: "r1" });
    const onChanged = vi.fn();
    const run = detail({ lost_reason: "reboot" });
    renderBanner(run, [], onChanged);
    await user.click(screen.getByRole("button", { name: "Revive" }));
    await waitFor(() => expect(reviveRunMock).toHaveBeenCalledWith("run-1", undefined));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(toastInfoMock).toHaveBeenCalledWith("Policy updated at revive: 2 hosts now blocked.");
  });

  it("a failed Revive stays under the banner, not in a toast", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockRejectedValueOnce(new Error("runner offline"));
    renderBanner(detail({ lost_reason: "reboot" }));
    await user.click(screen.getByRole("button", { name: "Revive" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't revive this run: runner offline");
    expect(toastErrorMock).not.toHaveBeenCalled();
  });

  it("a failed Extend stays under the banner, not in a toast", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    setRunEndAndWaitMock.mockRejectedValueOnce(new Error("no answer"));
    renderBanner(detail({ lost_reason: "reboot" }));
    await user.click(screen.getByRole("button", { name: "Extend" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't extend this run: no answer");
    expect(toastErrorMock).not.toHaveBeenCalled();
  });

  it("a wait that ended before the runner answered says the result is unknown, not an error", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "Could not reach the control plane."));
    renderBanner(detail({ lost_reason: "reboot" }));
    await user.click(screen.getByRole("button", { name: "Revive" }));
    await waitFor(() => expect(toastInfoMock).toHaveBeenCalledWith("No answer from the runner yet, so the revive may still be starting. Check the run's state before you try again."));
    expect(toastErrorMock).not.toHaveBeenCalled();
  });

  // F8 (PR #1317 review): one shared `busy` boolean used to relabel EVERY
  // button "Reviving…" while any action was in flight.
  it("F8: clicking Extend never relabels the Revive button as Reviving…", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    let resolveExtend!: () => void;
    setRunEndAndWaitMock.mockReturnValue(new Promise((r) => { resolveExtend = () => r({ id: "run-1", ends_at: null, wait_budget_sec: 0, capped: [] }); }));
    const run = detail({ lost_reason: "reboot" });
    renderBanner(run);
    await user.click(screen.getByRole("button", { name: "Extend" }));
    // Still mid-flight (the promise above hasn't resolved) — Revive must
    // still read "Revive", and reviveRun must never have been called.
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(reviveRunMock).not.toHaveBeenCalled();
    resolveExtend();
    await waitFor(() => expect(setRunEndAndWaitMock).toHaveBeenCalled());
  });
});

// F18 (PR #1317 round-2 review): no k8s revive in 0.8 (L6) — Revive/Extend
// stay Docker-only, but End run must still work regardless of substrate.
describe("RunLifetimeBanner — lost on k8s (F18)", () => {
  it("shows the k8s line and End run, but never Revive or Extend", () => {
    const run = detail({ lost_reason: "reboot", runner_target: "k8s" });
    renderBanner(run);
    expect(screen.getByText("This run's sandbox stopped")).toBeInTheDocument();
    expect(screen.getByText("The node it ran on restarted. Files on your drive are kept; the rest is gone.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Revive" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });
});

describe("RunLifetimeBanner — lost (outage): F5, one sentence, no contradiction", () => {
  it("shows ONLY LOST_OUTAGE — never the reboot body or the harness-continuity line", () => {
    const run = detail({ lost_reason: "outage", agent: "claude-code", ends_at: new Date(NOW + 3600_000).toISOString() });
    renderBanner(run);
    expect(screen.getByText(/unreachable for over an hour/)).toBeInTheDocument();
    expect(screen.queryByText(/machine it ran on restarted/)).not.toBeInTheDocument();
    expect(screen.queryByText(/continues the Claude Code conversation/)).not.toBeInTheDocument();
    expect(screen.queryByText(/starts a new session/)).not.toBeInTheDocument();
  });

  it("still offers Revive/Extend/End run", () => {
    const run = detail({ lost_reason: "outage" });
    renderBanner(run);
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Extend" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });
});

describe("RunLifetimeBanner — a lease-ended run", () => {
  it("ENDED_TITLE, ONLY the approved no-date sentence when the server sent no kept_until (R2-1), never the lost copy", () => {
    const run = detail({ lost_reason: "ended", lost_at: new Date(NOW - 60_000).toISOString(), interactive: true });
    renderBanner(run);
    expect(screen.getByText("This run ended at its end time")).toBeInTheDocument();
    // R2-1: "before its files are cleaned up" was unapproved copy nobody
    // drew — only the two sentences the owner actually approved render.
    expect(screen.getByText("It has no network. Extend to revive it.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Extend and revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
    expect(screen.queryByText("This run's sandbox stopped")).not.toBeInTheDocument();
  });

  // The ended run is read just after it ended, so kept_until is the grace less a
  // minute away. weekday + clock alone would repeat the moment it ended.
  const DAY = 24 * 3600_000;
  const clock = shortTime;
  const keptRun = (graceDays: number) => {
    const keptUntil = new Date(NOW + graceDays * DAY - 60_000).toISOString();
    return { keptUntil, run: detail({ lost_reason: "ended", lost_at: new Date(NOW - 60_000).toISOString(), interactive: true, kept_until: keptUntil }) };
  };
  const body = (dateText: string) => `It has no network. Its files are kept until ${dateText}. Extend to revive it.`;

  it("#1320: a 1-day grace says the weekday and clock", () => {
    const { keptUntil, run } = keptRun(1);
    renderBanner(run);
    expect(screen.getByText(body(weekdayClock(keptUntil)))).toBeInTheDocument();
    expect(screen.queryByText(/next week/)).not.toBeInTheDocument();
    expect(screen.queryByText("It has no network. Extend to revive it.")).not.toBeInTheDocument();
  });

  it("#1320: the default 7-day grace says 'next week', not a bare weekday that repeats the end", () => {
    const { keptUntil, run } = keptRun(7);
    renderBanner(run);
    expect(screen.getByText(body(`${weekdayClock(keptUntil)} next week`))).toBeInTheDocument();
  });

  it("#1320: a 14-day grace says the full date with the clock", () => {
    const { keptUntil, run } = keptRun(14);
    renderBanner(run);
    const d = new Date(keptUntil);
    const date = d.toLocaleDateString(undefined, { day: "numeric", month: "short" });
    expect(screen.getByText(body(`${date} ${clock(keptUntil)}`))).toBeInTheDocument();
    expect(screen.queryByText(/next week/)).not.toBeInTheDocument();
  });

  it("#1320: a task run keeps ENDED_BODY_TASK even when kept_until is present", () => {
    const keptUntil = new Date(NOW + 5 * 24 * 3600_000).toISOString();
    renderBanner(detail({ lost_reason: "ended", interactive: false, kept_until: keptUntil }));
    expect(screen.getByText("It has no network.")).toBeInTheDocument();
    expect(screen.queryByText(/files are kept until/)).not.toBeInTheDocument();
  });

  // The banner compares the cap with the clock, so these run on a fixed one: the cap is past at the instant it
  // names and not before, whatever the machine's own clock says.
  describe("against a fixed clock", () => {
    const T0 = Date.UTC(2026, 11, 1, 12, 0, 0);
    const iso = (ms: number) => new Date(ms).toISOString();
    const keptRun = (capAt: number) =>
      detail({ lost_reason: "ended", lost_at: iso(T0 - 3_600_000), interactive: true, kept_until: iso(T0 + 3 * 86_400_000), lifetime_cap_at: iso(capAt) });
    beforeEach(() => {
      vi.useFakeTimers({ toFake: ["Date"] });
      vi.setSystemTime(T0);
    });
    afterEach(() => vi.useRealTimers());

    it("a kept run past its maximum lifetime shows the retention deadline, no revival, and keeps End run", () => {
      const keptUntil = iso(T0 + 3 * 86_400_000);
      renderBanner(keptRun(T0 - 60_000));
      expect(screen.queryByRole("button", { name: "Extend and revive" })).toBeNull();
      expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
      expect(screen.getByTestId("run-lifetime-ended")).toHaveTextContent(`Its files are kept until ${keptUntilText(keptUntil)}`);
      expect(screen.getByTestId("run-lifetime-ended")).toHaveTextContent("cannot be revived");
    });

    it("a kept run whose cap is still ahead keeps Extend and revive (control)", () => {
      renderBanner(keptRun(T0 + 86_400_000));
      expect(screen.getByRole("button", { name: "Extend and revive" })).toBeInTheDocument();
    });

    it("the cap is past at the very instant it names, and not a millisecond before", () => {
      renderBanner(keptRun(T0));
      expect(screen.queryByRole("button", { name: "Extend and revive" })).toBeNull();
      cleanup();
      renderBanner(keptRun(T0 + 1));
      expect(screen.getByRole("button", { name: "Extend and revive" })).toBeInTheDocument();
    });
  });

  it("Extend and revive sets a fresh future end BEFORE reviving, in order", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const order: string[] = [];
    setRunEndAndWaitMock.mockImplementation(async () => {
      order.push("end");
      return { id: "run-1", ends_at: null, wait_budget_sec: 0, capped: [] };
    });
    reviveRunMock.mockImplementation(async () => {
      order.push("revive");
      return { run_id: "run-1", denied_added: [], proxy_release: "r1" };
    });
    const run = detail({ lost_reason: "ended", interactive: true });
    renderBanner(run);
    await user.click(screen.getByRole("button", { name: "Extend and revive" }));
    await waitFor(() => expect(order).toEqual(["end", "revive"]));
    const [, patchBody] = setRunEndAndWaitMock.mock.calls[0];
    expect(Date.parse(patchBody.endsAt)).toBeGreaterThan(Date.now());
  });

  it("Extend and revive: the revive after another person signed in still names the person who clicked", async () => {
    // The server then refuses the revive rather than make it as the next person.
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    let moved!: (v: unknown) => void;
    setRunEndAndWaitMock.mockImplementationOnce(() => new Promise((done) => (moved = done)));
    reviveRunMock.mockResolvedValue({ run_id: "run-1", denied_added: [], proxy_release: "r1" });
    renderBanner(detail({ lost_reason: "ended", interactive: true }));
    setExpectedPrincipal("a@example.com");
    await user.click(screen.getByRole("button", { name: "Extend and revive" }));
    await waitFor(() => expect(setRunEndAndWaitMock).toHaveBeenCalledTimes(1));

    setExpectedPrincipal("b@example.com");
    moved({ id: "run-1", ends_at: null, wait_budget_sec: 0, capped: [] });
    await waitFor(() => expect(reviveRunMock).toHaveBeenCalledWith("run-1", "a@example.com"));
    setExpectedPrincipal("");
  });

  it("Extend and revive: a revive whose wait ended says the result is unknown, and the page still refreshes for the moved end", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "Could not reach the control plane."));
    const onChanged = vi.fn();
    renderBanner(detail({ lost_reason: "ended", interactive: true }), [], onChanged);
    await user.click(screen.getByRole("button", { name: "Extend and revive" }));
    await waitFor(() => expect(toastInfoMock).toHaveBeenCalledWith("No answer from the runner yet, so the revive may still be starting. Check the run's state before you try again."));
    expect(toastErrorMock).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalled();
  });

  it("Extend and revive: a revive that fails outright still refreshes the page, because the end already moved", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    reviveRunMock.mockRejectedValueOnce(new Error("boom"));
    const onChanged = vi.fn();
    renderBanner(detail({ lost_reason: "ended", interactive: true }), [], onChanged);
    await user.click(screen.getByRole("button", { name: "Extend and revive" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't extend and revive this run: boom");
    expect(toastErrorMock).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalled();
  });

  // R2-2 (PR #1317 round-2 review, F9 REJECTED): reviveEligible always
  // refuses a task run's revive, AND run_end_wait.go is explicit that
  // extending an already-ended run changes nothing observable — no network,
  // no revive, no extra file time (the grace counts from lost_at, never from
  // a later PATCH). Round 1's "Extend alone" fix was a button that does
  // nothing; the only real action left is End run.
  it("R2-2: a non-interactive (task) run offers End run ONLY — no Extend, no revive sentence", () => {
    const run = detail({ lost_reason: "ended", interactive: false });
    renderBanner(run);
    expect(screen.getByText("This run ended at its end time")).toBeInTheDocument();
    expect(screen.getByText("It has no network.")).toBeInTheDocument();
    expect(screen.queryByText(/Extend to revive it/)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend and revive" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });
});

describe("RunLifetimeBanner — End run asks first (UXR-15)", () => {
  const ended = () => detail({ lost_reason: "ended", lost_at: new Date(NOW - 60_000).toISOString(), interactive: true, title: "nightly build" });

  it("opens the shared confirm and kills nothing until it is confirmed", async () => {
    const user = userEvent.setup();
    const onChanged = vi.fn();
    renderBanner(ended(), [], onChanged);
    await user.click(screen.getByRole("button", { name: "End run" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveAccessibleName("End nightly build?");
    expect(dialog).toHaveTextContent("This cannot be undone.");
    expect(killRunMock).not.toHaveBeenCalled();
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(killRunMock).not.toHaveBeenCalled();

    await user.click(screen.getByRole("button", { name: "End run" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "End run" }));
    await waitFor(() => expect(killRunMock).toHaveBeenCalledWith("run-1"));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
  });

  it("a failed kill names the run by its title, not its id, under the banner with End run still offered", async () => {
    const user = userEvent.setup();
    killRunMock.mockRejectedValue(new Error("boom"));
    renderBanner(ended());
    await user.click(screen.getByRole("button", { name: "End run" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "End run" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't end nightly build: boom");
    expect(screen.getByTestId("run-lifetime-failure")).toHaveAttribute("role", "alert");
    expect(toastErrorMock).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "End run" })).toBeEnabled();
  });
});

describe("RunLifetimeBanner — paused", () => {
  it("waiting on a decision: reads the open request's own expires_at, offers Resume now", () => {
    const until = new Date(NOW + 3600_000).toISOString();
    const run = detail({ paused_at: new Date(NOW - 60_000).toISOString(), paused_reason: "waiting" });
    const pending: ApprovalRequest[] = [
      { id: "a1", run_id: "run-1", kind: "egress_domain", requested_scope: {}, state: "PENDING", requested_at: NOW.toString(), expires_at: until },
    ];
    renderBanner(run, pending);
    expect(screen.getByText("Paused while waiting for approval")).toBeInTheDocument();
    expect(screen.getByText(/The request stays open until/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Resume now" })).toBeInTheDocument();
  });

  it("idle: the minutes come from the run's OWN captured pause_idle_after_sec, above the floor", () => {
    const run = detail({
      paused_at: new Date(NOW - 60_000).toISOString(),
      paused_reason: "idle",
      run_limits: { pause_idle_after_sec: 1800 },
    });
    renderBanner(run);
    expect(screen.getByText("Paused — nobody's been here for 30 minutes")).toBeInTheDocument();
  });

  it.each([
    ["manual", "Paused by a person", true],
    ["stopped", "Paused by a person, agent stop requested", true],
    ["resuming", "Resuming", true], // a resume that ended before the agent started leaves this row, for the owner to retry
  ] as const)("a RUNNING run paused for reason %s reads as paused, never as idle time, with Resume offered", (reason, title, resumable) => {
    renderBanner(detail({ paused_at: new Date(NOW - 60_000).toISOString(), paused_reason: reason }));
    expect(screen.getByTestId("run-lifetime-paused")).toBeInTheDocument();
    expect(screen.getByText(title)).toBeInTheDocument();
    expect(screen.queryByText(/nobody's been here/)).not.toBeInTheDocument();
    // The banner states what a person did, never what is executing: a frozen sandbox keeps its proxy, a resume may have started the agent.
    expect(screen.getByTestId("run-lifetime-paused")).not.toHaveTextContent(/is frozen|nothing is running|keeps its memory/i);
    expect(screen.queryByRole("button", { name: "Resume now" }) !== null).toBe(resumable);
  });

  // F14 (PR #1317 review): the server never pauses an idle run sooner than
  // pauseDelayFloor (630s / 10.5 min), even under a profile that sets less.
  it("F14: a setting BELOW the server's 630s floor reads the floor, not the raw setting", () => {
    const run = detail({
      paused_at: new Date(NOW - 60_000).toISOString(),
      paused_reason: "idle",
      run_limits: { pause_idle_after_sec: 300 },
    });
    renderBanner(run);
    expect(screen.getByText("Paused — nobody's been here for 11 minutes")).toBeInTheDocument();
    expect(screen.queryByText(/5 minutes/)).not.toBeInTheDocument();
  });

  it("a failed Resume stays under the banner until the next try, which clears it", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    resumeRunMock.mockRejectedValueOnce(new Error("runner offline"));
    renderBanner(detail({ paused_at: new Date(NOW - 60_000).toISOString(), paused_reason: "idle" }));
    await user.click(screen.getByRole("button", { name: "Resume now" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't resume this run: runner offline");
    expect(toastErrorMock).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Resume now" }));
    await waitFor(() => expect(screen.queryByTestId("run-lifetime-failure")).toBeNull());
  });

  describe("a failed Resume belongs to the pause it was sent for", () => {
    const pausedAt = new Date(NOW - 60_000).toISOString();
    const inProgress = () => new HttpError(409, "a resume is already under way", "run_resume_in_progress");
    const failed = async (run: RunDetail) => {
      const user = userEvent.setup({ pointerEventsCheck: 0 });
      resumeRunMock.mockRejectedValueOnce(inProgress());
      const view = renderBanner(run);
      await user.click(screen.getByRole("button", { name: "Resume now" }));
      expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't resume this run");
      const again = (next: RunDetail) =>
        view.rerender(
          <OperatorProvider operator principal={OWNER}>
            <RunLifetimeBanner run={next} pending={[]} onChanged={() => {}} />
          </OperatorProvider>,
        );
      return again;
    };

    it("stays while the fetched record still holds that pause", async () => {
      const run = detail({ paused_at: pausedAt, paused_reason: "manual" });
      const again = await failed(run);
      again({ ...run });
      expect(screen.getByTestId("run-lifetime-failure")).toBeInTheDocument();
    });

    it("goes when the fetched record shows the run resumed", async () => {
      const run = detail({ paused_at: pausedAt, paused_reason: "manual" });
      const again = await failed(run);
      again(detail({ paused_at: undefined, paused_reason: undefined }));
      expect(screen.queryByTestId("run-lifetime-failure")).toBeNull();
    });

    it("goes when the run is lost, though its pause markers stay", async () => {
      const run = detail({ paused_at: pausedAt, paused_reason: "manual" });
      const again = await failed(run);
      again({ ...run, lost_at: new Date(NOW - 1_000).toISOString(), lost_reason: "outage" });
      expect(screen.queryByTestId("run-lifetime-failure")).toBeNull();
    });

    it("does not come back for a later pause, and goes for it", async () => {
      const run = detail({ paused_at: pausedAt, paused_reason: "idle" });
      const again = await failed(run);
      again(detail({ paused_at: new Date(NOW - 5_000).toISOString(), paused_reason: "idle" }));
      expect(screen.queryByTestId("run-lifetime-failure")).toBeNull();
    });
  });

  it("clicking Resume now calls resumeRun", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const onChanged = vi.fn();
    const run = detail({ paused_at: new Date(NOW - 60_000).toISOString(), paused_reason: "idle" });
    renderBanner(run, [], onChanged);
    await user.click(screen.getByRole("button", { name: "Resume now" }));
    await waitFor(() => expect(resumeRunMock).toHaveBeenCalledWith("run-1"));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
  });
});

describe("RunLifetimeBanner — ending soon (M1: Change end… joins Extend 1 day/Dismiss)", () => {
  it("10 minutes left: the warning banner, with Change end… and Dismiss", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const run = detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString() });
    renderBanner(run);
    expect(screen.getByText("This run ends in 10 minutes")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Change end…" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText("This run ends in 10 minutes")).not.toBeInTheDocument();
  });

  it("#2532: dismissing one stage does not silence the next one", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const inAnHour = detail({ ends_at: new Date(NOW + 30 * 60_000).toISOString() });
    const { rerender } = renderBanner(inAnHour);
    expect(screen.getByText("This run ends in 1 hour")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText("This run ends in 1 hour")).not.toBeInTheDocument();
    const soon = detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString() });
    rerender(
      <OperatorProvider operator={true} principal={OWNER}>
        <RunLifetimeBanner run={soon} pending={[]} onChanged={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("This run ends in 10 minutes")).toBeInTheDocument();
  });

  it("#2596: the warning does not promise a number of days the admin may have changed", () => {
    renderBanner(detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString() }));
    const banner = screen.getByTestId("run-lifetime-warning");
    expect(banner).toHaveTextContent("your admin sets how long");
    expect(banner).not.toHaveTextContent(/\d+ days/);
  });

  it("M1: Change end… opens the SAME Change… dialog the Ends row uses, and Save PATCHes", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const run = detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString(), run_limits: { user_changes_limits: true } });
    renderBanner(run);
    await user.click(screen.getByRole("button", { name: "Change end…" }));
    expect(await screen.findByRole("dialog")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(setRunEndAndWaitMock).toHaveBeenCalledTimes(1));
  });

  it("a banner failure clears once a change saved in the Change end dialog works", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    setRunEndAndWaitMock.mockRejectedValueOnce(new Error("no answer"));
    renderBanner(detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString(), run_limits: { user_changes_limits: true } }));
    await user.click(screen.getByRole("button", { name: "Extend 1 day" }));
    expect(await screen.findByTestId("run-lifetime-failure")).toHaveTextContent("Couldn't extend this run: no answer");
    await user.click(screen.getByRole("button", { name: "Change end…" }));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByTestId("run-lifetime-failure")).toBeNull());
  });

  // R2-3 (PR #1317 round-2 review): Change end… used to show for ANY
  // canAct, skipping the captured user_changes_limits gate run-ends-row.tsx's
  // own Change… honours — the server refuses an earlier end or No end
  // without it (run_end_wait.go), so a locked member got a dialog whose only
  // live options always 403.
  it("R2-3: a locked member (no user_changes_limits) never sees Change end…", () => {
    const run = detail({
      ends_at: new Date(NOW + 9 * 60_000).toISOString(),
      run_limits: { user_changes_limits: false },
    });
    renderBanner(run, [], () => {}, { operator: false, principal: OWNER });
    expect(screen.getByText("This run ends in 10 minutes")).toBeInTheDocument();
    // Extend is still offered — extending within the max is always allowed.
    expect(screen.getByRole("button", { name: "Extend 1 day" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change end…" })).not.toBeInTheDocument();
  });

  it("R2-3: a member the gate DOES admit sees Change end…", () => {
    const run = detail({
      ends_at: new Date(NOW + 9 * 60_000).toISOString(),
      run_limits: { user_changes_limits: true },
    });
    renderBanner(run, [], () => {}, { operator: false, principal: OWNER });
    expect(screen.getByRole("button", { name: "Change end…" })).toBeInTheDocument();
  });

  // #2112: the server refuses No end on a run with a lifetime cap, an operator included.
  const openChangeEnd = async (over: Partial<RunDetail>) => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderBanner(
      detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString(), run_limits: { allow_no_end: true }, ...over }),
      [],
      () => {},
      { operator: true, principal: OWNER },
    );
    await user.click(screen.getByRole("button", { name: "Change end…" }));
    await screen.findByRole("dialog");
  };

  it("#2112: Change end… offers No end when the run has no lifetime cap", async () => {
    await openChangeEnd({});
    expect(screen.getByRole("checkbox", { name: "No end" })).toBeInTheDocument();
  });

  it("#2112: Change end… leaves No end out when the run has a lifetime cap", async () => {
    await openChangeEnd({ lifetime_cap_at: new Date(NOW + 24 * 3600_000).toISOString() });
    expect(screen.queryByRole("checkbox", { name: "No end" })).not.toBeInTheDocument();
  });
});

describe("RunLifetimeBanner — F19: the tightened note sits ALONGSIDE the primary banner", () => {
  it("a tightened note renders together with the paused banner, not in place of it", () => {
    const run = detail({
      paused_at: new Date(NOW - 60_000).toISOString(),
      paused_reason: "idle",
      ends_at: new Date(NOW + 5 * 24 * 3600_000).toISOString(),
      end_tightened_at: new Date(NOW - 60_000).toISOString(),
    });
    renderBanner(run);
    expect(screen.getByText(/nobody's been here/)).toBeInTheDocument();
    expect(screen.getByText(/Your admin shortened the limit/)).toBeInTheDocument();
  });

  it("alone, when nothing more urgent is going on", () => {
    const run = detail({
      ends_at: new Date(NOW + 5 * 24 * 3600_000).toISOString(),
      end_tightened_at: new Date(NOW - 60_000).toISOString(),
    });
    renderBanner(run);
    expect(screen.getByText(/Your admin shortened the limit/)).toBeInTheDocument();
  });

  it("nothing lost, ended, paused, ending-soon or tightened: renders nothing", () => {
    const run = detail({ ends_at: new Date(NOW + 30 * 24 * 3600_000).toISOString() });
    const { container } = renderBanner(run);
    expect(container).toBeEmptyDOMElement();
  });

  it("lost always wins over a simultaneous ending-soon window", () => {
    const run = detail({ lost_reason: "reboot", ends_at: new Date(NOW + 9 * 60_000).toISOString() });
    renderBanner(run);
    expect(screen.getByText("This run's sandbox stopped")).toBeInTheDocument();
    expect(screen.queryByText(/This run ends in/)).not.toBeInTheDocument();
  });
});

// F16 (PR #1317 review): every action here is owner-or-super-admin on the
// server — a security admin (operator:false) who neither owns nor
// superadmins this run gets a 403 on all of them.
describe("RunLifetimeBanner — F16: a non-owner, non-operator viewer gets no action buttons", () => {
  it("lost: the situation still reads, but no Revive/Extend/End run", () => {
    const run = detail({ lost_reason: "reboot" });
    renderBanner(run, [], () => {}, { operator: false, principal: "a-security-admin" });
    expect(screen.getByText("This run's sandbox stopped")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Revive" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "End run" })).not.toBeInTheDocument();
  });

  it("paused: no Resume now", () => {
    const run = detail({ paused_at: new Date(NOW - 60_000).toISOString(), paused_reason: "idle" });
    renderBanner(run, [], () => {}, { operator: false, principal: "a-security-admin" });
    expect(screen.queryByRole("button", { name: "Resume now" })).not.toBeInTheDocument();
  });

  it("ending soon: Dismiss still works (it's local-only), but no Extend 1 day or Change end…", () => {
    const run = detail({ ends_at: new Date(NOW + 9 * 60_000).toISOString() });
    renderBanner(run, [], () => {}, { operator: false, principal: "a-security-admin" });
    expect(screen.getByRole("button", { name: "Dismiss" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend 1 day" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change end…" })).not.toBeInTheDocument();
  });
});

// 0.9 (M-RN-3 RS4): a run on a person's own computer. The banner is chosen from server facts only: the runner's
// liveness (runner_online, projected by the server), the run's lost_reason and the late-stop audit row. The
// remote sentences ("Wardyn was unreachable") are false for it and are never shown.
describe("RunLifetimeBanner: a local run (RS4)", () => {
  const local = (o: Partial<RunDetail> = {}) =>
    detail({
      state: "RUNNING",
      placement: "local",
      runner_id: "11111111-2222-3333-4444-555555555555",
      runner_name: "laptop-7",
      runner_online: true,
      runner_last_seen_at: new Date(NOW - 3_600_000).toISOString(),
      ...o,
    });
  const LOST_AT = new Date(NOW - 60_000).toISOString();
  const lost = (o: Partial<RunDetail> = {}) => local({ lost_reason: "outage", lost_at: LOST_AT, ...o });
  const lateRow = (lostAt: string) => ({ id: "a1", action: "run.containment.reassert", data: { containment: "late", lost_at: lostAt } });

  it("RS4a: a running run on an offline computer says it goes on there, with no buttons", () => {
    renderBanner(local({ runner_online: false }));
    const banner = screen.getByTestId("run-lifetime-local-offline");
    expect(banner).toHaveTextContent("laptop-7 is offline");
    expect(banner).toHaveTextContent("This run keeps going there under the policy it started with.");
    expect(banner).toHaveTextContent("Egress decisions it makes meanwhile appear here when it reconnects.");
    expect(banner.querySelector("button")).toBeNull();
  });

  it("RS4a is absent while the computer is online or its liveness is unknown", () => {
    const online = renderBanner(local());
    expect(online.container).toBeEmptyDOMElement();
    online.unmount();
    const { container } = renderBanner(local({ runner_online: undefined }));
    expect(container).toBeEmptyDOMElement();
  });

  it("RS4b: lost to an outage while the computer is offline cannot confirm the stop, and offers End run only", async () => {
    renderBanner(lost({ runner_online: false }));
    const banner = await screen.findByTestId("run-lifetime-local-lapse");
    expect(banner).toHaveTextContent("laptop-7 has been offline for over an hour");
    expect(banner).toHaveTextContent("so it can't confirm that yet.");
    expect(banner).toHaveTextContent("You can revive it once laptop-7 is back online.");
    expect(screen.queryByRole("button", { name: "Revive" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Extend 1 day" })).toBeNull();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });

  // FR-0114 (WARDYN_HA): the replica asked may not hold the runner's connection, so it reports nothing. That is not
  // "offline for over an hour": the banner says it cannot tell, and Revive and Extend stay, as the only way to act.
  it("lost to an outage with the computer's connection unreported says it cannot tell, and keeps Revive, Extend and End run", async () => {
    renderBanner(lost({ runner_online: undefined }));
    const banner = await screen.findByTestId("run-lifetime-local-unknown");
    expect(banner).toHaveTextContent("Wardyn can't tell from here whether laptop-7 is connected");
    expect(banner).toHaveTextContent("this server can't say whether it is online now.");
    expect(banner).toHaveTextContent("If you revive it while laptop-7 is out of reach, Wardyn says so.");
    expect(banner).not.toHaveTextContent("has been offline for over an hour");
    expect(banner).not.toHaveTextContent("You can revive it once");
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Extend" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
    expect(screen.queryByTestId("run-lifetime-local-lapse")).toBeNull();
  });

  it("an unreported connection still gives way to the late-stop row, which is evidence the stop happened", async () => {
    listAuditMock.mockResolvedValue([lateRow(LOST_AT)]);
    renderBanner(lost({ runner_online: undefined }));
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByTestId("run-lifetime-local-unknown")).toBeNull();
  });

  it("RS4c: lost to an outage with the computer back and no late stop reports the stop, with Revive, Extend and End run", async () => {
    renderBanner(lost());
    const banner = await screen.findByTestId("run-lifetime-local-stopped");
    expect(banner).toHaveTextContent("This run's network was stopped");
    expect(banner).toHaveTextContent("laptop-7 reports its runner stopped this run's network after an hour offline.");
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
    expect(listAuditMock).toHaveBeenCalledWith(expect.any(String), { action: "run.containment.reassert" });
  });

  it("a Kubernetes runner run its owner may copy from says so and offers no Revive", async () => {
    renderBanner(lost({ kept_copy_out: true }));
    const banner = await screen.findByTestId("run-lifetime-local-stopped");
    expect(banner).toHaveTextContent("You can copy your work out with the terminal, SSH or the Files panel's download");
    expect(banner).toHaveTextContent("A run on a Kubernetes runner can't be revived.");
    expect(screen.queryByRole("button", { name: "Revive" })).toBeNull();
    expect(screen.getByRole("button", { name: "Extend" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });

  it("without kept_copy_out the stopped banner keeps Revive", async () => {
    renderBanner(lost());
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.queryByText(/copy your work out/)).toBeNull();
  });

  it("kept_copy_out does not override a containment pending run", async () => {
    render(
      <OperatorProvider operator principal={OWNER}>
        <RunLifetimeBanner run={lost({ kept_copy_out: true })} pending={[]} onChanged={() => {}} containmentPending />
      </OperatorProvider>,
    );
    const banner = await screen.findByTestId("run-lifetime-local-stopped");
    expect(banner).not.toHaveTextContent("copy your work out");
    expect(banner).not.toHaveTextContent("reports its runner stopped this run's network");
  });

  it("kept_copy_out with a failed late-stop read still says the run can be copied from", async () => {
    listAuditMock.mockRejectedValue(new Error("audit down"));
    renderBanner(lost({ kept_copy_out: true }));
    const banner = await screen.findByTestId("run-lifetime-local-stopped");
    expect(banner).toHaveTextContent("You can copy your work out");
    expect(screen.queryByRole("button", { name: "Revive" })).toBeNull();
  });

  it("RS4d: a late-stop row says Wardyn had the runner stop the network when it came back", async () => {
    listAuditMock.mockResolvedValue([lateRow(LOST_AT)]);
    renderBanner(lost());
    expect(await screen.findByText(/was still on when it came back, so Wardyn had its runner stop it then\./)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
  });

  it("says nothing about the stop until the late-stop row has been read", async () => {
    let settle: (v: unknown) => void = () => {};
    listAuditMock.mockReturnValueOnce(new Promise((r) => (settle = r)));
    const { container } = renderBanner(lost());
    expect(container).toBeEmptyDOMElement();
    settle([]);
    await screen.findByTestId("run-lifetime-local-stopped");
  });

  // DR-0261: a read that failed is not evidence of an on-time stop, but it must not take the actions away either.
  it("a failed read keeps the title and Revive, Extend and End run, and claims neither on time nor late", async () => {
    listAuditMock.mockRejectedValue(new Error("audit down"));
    renderBanner(lost());
    const banner = await screen.findByTestId("run-lifetime-local-stopped");
    expect(banner).toHaveTextContent("This run's network was stopped");
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Extend" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
    expect(screen.queryByText(/reports its runner stopped this run's network/)).toBeNull();
    expect(screen.queryByText(/was still on when it came back/)).toBeNull();
  });

  it("a late-stop row from an earlier loss of this run does not make this loss late", async () => {
    listAuditMock.mockResolvedValue([lateRow(new Date(NOW - 86_400_000).toISOString())]);
    renderBanner(lost());
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByText(/was still on when it came back/)).toBeNull();
  });

  it("a late-stop row that names no loss proves nothing", async () => {
    listAuditMock.mockResolvedValue([{ id: "a1", action: "run.containment.reassert", data: { containment: "late" } }]);
    renderBanner(lost());
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByText(/was still on when it came back/)).toBeNull();
  });

  it("a new loss starts unknown again: the previous loss's answer is not shown while the next is read", async () => {
    const NEXT = new Date(NOW - 30_000).toISOString();
    listAuditMock.mockResolvedValueOnce([lateRow(LOST_AT)]);
    const ui = (run: RunDetail) => (
      <OperatorProvider operator principal={OWNER}>
        <RunLifetimeBanner run={run} pending={[]} onChanged={() => {}} />
      </OperatorProvider>
    );
    const { rerender, container } = render(ui(lost()));
    expect(await screen.findByText(/was still on when it came back/)).toBeInTheDocument();
    let settle: (v: unknown) => void = () => {};
    listAuditMock.mockReturnValueOnce(new Promise((r) => (settle = r)));
    rerender(ui(lost({ lost_at: NEXT })));
    expect(container).toBeEmptyDOMElement();
    settle([]);
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByText(/was still on when it came back/)).toBeNull();
  });

  // C3: the remote sentence is not for a local run, and a remote run still gets it.
  it("a local lost run never shows the remote outage sentence; a remote one still does", async () => {
    const localRun = renderBanner(lost());
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByText(/Wardyn was unreachable/)).toBeNull();
    expect(screen.queryByTestId("run-lifetime-lost")).toBeNull();
    localRun.unmount();
    listAuditMock.mockClear();
    renderBanner(detail({ state: "RUNNING", placement: "remote", lost_reason: "outage", lost_at: new Date(NOW - 60_000).toISOString() }));
    expect(screen.getByTestId("run-lifetime-lost")).toHaveTextContent("Wardyn was unreachable for over an hour");
    expect(listAuditMock).not.toHaveBeenCalled();
  });

  // RN3-D6: a local run never shows the remote Lost sentence, whatever the lost reason.
  it.each(["outage", "reboot"] as const)("a local run lost to a %s never shows the remote Lost title", async (reason) => {
    renderBanner(lost({ lost_reason: reason }));
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByTestId("run-lifetime-lost")).toBeNull();
    expect(screen.queryByText("This run's sandbox stopped")).toBeNull();
    expect(screen.queryByText(/The machine it ran on restarted/)).toBeNull();
  });

  it("a local run lost to a reboot with its computer offline cannot confirm the stop, with End run only", async () => {
    renderBanner(lost({ lost_reason: "reboot", runner_online: false }));
    await screen.findByTestId("run-lifetime-local-lapse");
    expect(screen.queryByRole("button", { name: "Revive" })).toBeNull();
    expect(screen.getByRole("button", { name: "End run" })).toBeInTheDocument();
  });

  // WARDYN_HA: the server leaves runner_online unset when it cannot know; unset is unknown, never offline.
  it("an unknown liveness (runner_online unset) shows no offline banner on a running local run", () => {
    const { container } = renderBanner(local({ runner_online: undefined }));
    expect(container).toBeEmptyDOMElement();
  });

  it("a local run on an online computer, running normally, has no local banner", () => {
    const { container } = renderBanner(local());
    expect(container).toBeEmptyDOMElement();
  });
});

describe("RunLifetimeBanner: a run that ends with its elevation", () => {
  const killed = (o: Partial<RunDetail> = {}) =>
    detail({ state: "KILLED", status_reason: "max_lifetime_reached", lifetime_cap_at: new Date(NOW - 60_000).toISOString(), lifetime_cap_source: "elevation", ...o });

  it("the elevation warning has Dismiss only and the elevation sentence", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const cap = new Date(NOW + 9 * 60_000).toISOString();
    renderBanner(detail({ ends_at: cap, lifetime_cap_at: cap, lifetime_cap_source: "elevation", run_limits: { user_changes_limits: true } }));
    const banner = screen.getByTestId("run-lifetime-warning");
    expect(banner).toHaveTextContent("This run ends in 10 minutes");
    expect(banner).toHaveTextContent(`At ${weekdayClock(cap)} the run stops, because your elevation ends then. Push or save anything you need before then.`);
    expect(banner).not.toHaveTextContent("files are kept");
    expect(screen.queryByRole("button", { name: "Extend 1 day" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change end…" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByTestId("run-lifetime-warning")).not.toBeInTheDocument();
  });

  it("the warning counts down to the cap when the run has no end of its own", () => {
    const cap = new Date(NOW + 9 * 60_000).toISOString();
    renderBanner(detail({ lifetime_cap_at: cap, lifetime_cap_source: "elevation" }));
    expect(screen.getByTestId("run-lifetime-warning")).toHaveTextContent("This run ends in 10 minutes");
  });

  it("a pool-capped run keeps Extend 1 day and the files sentence", () => {
    const cap = new Date(NOW + 9 * 60_000).toISOString();
    renderBanner(detail({ ends_at: cap, lifetime_cap_at: cap, lifetime_cap_source: "pool" }));
    expect(screen.getByRole("button", { name: "Extend 1 day" })).toBeInTheDocument();
    expect(screen.getByTestId("run-lifetime-warning")).toHaveTextContent("Its files are kept for a while after that");
  });

  it("a run KILLED at its elevation's end shows the elevation-ended banner", () => {
    renderBanner(killed());
    const banner = screen.getByTestId("run-lifetime-elevation-ended");
    expect(banner).toHaveTextContent("This run ended when your elevation ended");
    expect(banner).toHaveTextContent("To keep working, ask for elevation again and start a new run.");
    expect(within(banner).getByRole("button", { name: "Request elevation" })).toBeInTheDocument();
    for (const name of ["Revive", "Extend", "End run"]) expect(screen.queryByRole("button", { name })).not.toBeInTheDocument();
  });

  it("Request elevation opens the request dialog for the run's unit and reads the offers once", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    let resolve!: (v: unknown) => void;
    listRequestsMock.mockReturnValue(new Promise((r) => (resolve = r)));
    renderBanner(killed({ unit_id: "u1" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Request elevation" }));
    expect(await screen.findByRole("dialog", { name: ELEV.TITLE })).toBeInTheDocument();
    expect(listRequestsMock).toHaveBeenCalledTimes(1);
    resolve({ offered: [{ unit_id: "u1", unit_name: "Payments", max_elevation: "4h" }] });
    expect(await screen.findByText("Payments")).toBeInTheDocument();
  });

  it("an operator viewing another person's run sees the ended banner without the button; the owner sees it with the button", () => {
    const view = renderBanner(killed({ created_by: "someone-else" }), [], () => {}, { operator: true, principal: OWNER });
    expect(screen.getByTestId("run-lifetime-elevation-ended")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Request elevation" })).not.toBeInTheDocument();
    view.unmount();
    renderBanner(killed({ created_by: OWNER }), [], () => {}, { operator: false, principal: OWNER });
    expect(screen.getByRole("button", { name: "Request elevation" })).toBeInTheDocument();
  });

  it("an operator viewing another person's run reads 'the elevation', never 'your elevation', on the ended banner", () => {
    renderBanner(killed({ created_by: "someone-else" }), [], () => {}, { operator: true, principal: OWNER });
    const banner = screen.getByTestId("run-lifetime-elevation-ended");
    expect(banner).toHaveTextContent("This run ended when the elevation ended");
    expect(banner).toHaveTextContent("To keep working, ask for elevation again and start a new run.");
    expect(banner).not.toHaveTextContent("your elevation");
  });

  it("an operator viewing another person's run reads 'the elevation' in the warning", () => {
    const cap = new Date(NOW + 9 * 60_000).toISOString();
    renderBanner(detail({ created_by: "someone-else", ends_at: cap, lifetime_cap_at: cap, lifetime_cap_source: "elevation" }), [], () => {}, { operator: true, principal: OWNER });
    const banner = screen.getByTestId("run-lifetime-warning");
    expect(banner).toHaveTextContent(`At ${weekdayClock(cap)} the run stops, because the elevation ends then. Push or save anything you need before then.`);
    expect(banner).not.toHaveTextContent("your elevation");
  });

  it("a viewer who cannot act sees the elevation-ended banner without the button", () => {
    renderBanner(killed(), [], () => {}, { operator: false, principal: "someone-else" });
    expect(screen.getByTestId("run-lifetime-elevation-ended")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Request elevation" })).not.toBeInTheDocument();
  });

  it("a run KILLED max_lifetime_reached under a pool cap shows nothing", () => {
    const { container } = renderBanner(killed({ lifetime_cap_source: "pool" }));
    expect(container).toBeEmptyDOMElement();
  });

  it("a run KILLED by a person shows nothing", () => {
    const { container } = renderBanner(killed({ status_reason: "killed_by_user" }));
    expect(container).toBeEmptyDOMElement();
  });
});
