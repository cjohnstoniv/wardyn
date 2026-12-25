/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's one lifetime banner — lost/ended/
// paused/ending-soon are mutually exclusive server facts, so this pins each
// state's own copy and actions, and that only one ever renders (the
// tightened note is the one exception).
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { makeRun } from "../../../../test/factories";
import type { ApprovalRequest, RunDetail } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";
import { RunLifetimeBanner } from "./run-lifetime-banner";
import { weekdayClock } from "./run-ends-row";
import { ELEV } from "../../wardyn/copy/elevation";
import { LOST_TITLE } from "../../wardyn/copy/run-lifetime";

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
// is only needed where a case cares about a SPECIFIC identity.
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

// A run on a person's own computer. The banner is chosen from server facts only: the runner's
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
  const lost = (o: Partial<RunDetail> = {}) => local({ lost_reason: "outage", lost_at: LOST_AT, ends_at: new Date(NOW + 3600_000).toISOString(), ...o });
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

  // With WARDYN_HA the replica asked may not hold the runner's connection, so it reports nothing. That is not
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

  it("a run with no end offers no Extend", async () => {
    renderBanner(lost({ ends_at: undefined }));
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.getByRole("button", { name: "Revive" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Extend" })).toBeNull();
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

  // A read that failed is not evidence of an on-time stop, but it must not take the actions away either.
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

  // The remote sentence is not for a local run, and a remote run still gets it.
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

  // A local run never shows the remote Lost sentence, whatever the lost reason.
  it.each(["outage", "reboot"] as const)("a local run lost to a %s never shows the remote Lost title", async (reason) => {
    renderBanner(lost({ lost_reason: reason }));
    await screen.findByTestId("run-lifetime-local-stopped");
    expect(screen.queryByTestId("run-lifetime-lost")).toBeNull();
    expect(screen.queryByText(LOST_TITLE)).toBeNull();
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
