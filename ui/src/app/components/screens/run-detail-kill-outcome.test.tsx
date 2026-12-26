/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #1487: what the run page says about a KILLED run, end to end through the
// page's own fetches — the latest run.kill row decides the outcome, Kill is
// offered again where the trail does not prove the teardown, and the per-kind
// lines come from the run's credential.mint rows joined to its grants (never
// from the capped general trail, and never a value). The copy itself is pinned
// in run-detail/failure-block.test.tsx.

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import type { AuditEvent } from "../../lib/types";

const getRunMock = vi.fn();
const getGrantsMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => getRunMock(...a),
    getGrants: (...a: unknown[]) => getGrantsMock(...a),
    killRun: vi.fn(),
    getFiles: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getResources: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getModelUsage: vi.fn().mockResolvedValue({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
    getAttachHolder: vi.fn().mockResolvedValue({ held: false }),
    takeoverAttach: vi.fn(),
  },
}));
vi.mock("../../lib/api/approvals", () => ({
  approvals: { listApprovals: vi.fn().mockResolvedValue([]), approve: vi.fn(), deny: vi.fn() },
}));
const listAuditMock = vi.fn();
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api/audit")>()),
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
}));
vi.mock("../../lib/api/recordings", () => ({ recordings: { getRecording: vi.fn().mockResolvedValue(null) } }));
vi.mock("../../lib/api/health", () => ({ health: { health: vi.fn().mockResolvedValue({}) } }));
vi.mock("sonner", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn() } }));

import { RunDetailScreen } from "./run-detail";

const NOW = Date.now();
const RUN = {
  id: "run-1",
  created_at: new Date(NOW - 20 * 60_000).toISOString(),
  updated_at: new Date(NOW - 5 * 60_000).toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "audit the egress proxy",
  confinement_class: "CC2",
  state: "KILLED",
  spiffe_id: "spiffe://wardyn.local/agent-run/run-1",
  runner_target: "docker",
  interactive: false,
};

const kill = (outcome: "success" | "failure", minutesAgo: number): AuditEvent => ({
  id: `k-${outcome}-${minutesAgo}`,
  time: new Date(NOW - minutesAgo * 60_000).toISOString(),
  actor_type: "human",
  actor: "sam@acme.io",
  action: "run.kill",
  outcome,
});
const mint = (grantID: string, extra: Record<string, unknown> = {}): AuditEvent => ({
  id: `m-${grantID}`,
  time: new Date(NOW - 10 * 60_000).toISOString(),
  actor_type: "agent",
  actor: "spiffe://x",
  action: "credential.mint",
  outcome: "success",
  data: { grant_id: grantID, ...extra },
});
const grantRecord = (id: string, kind: string, scope: Record<string, unknown> = {}) => ({
  id,
  created_at: new Date(NOW - 20 * 60_000).toISOString(),
  spec: { kind, scope },
});

// listAudit answers per action filter, as the server does.
function seed(opts: { kills?: AuditEvent[]; mints?: AuditEvent[] | Error; grants?: unknown[] | Error }) {
  getRunMock.mockResolvedValue(RUN);
  getGrantsMock.mockImplementation(async () => {
    if (opts.grants instanceof Error) throw opts.grants;
    // The real client maps records to CredentialGrant; this file mocks the
    // client, so hand back the mapped shape.
    return (opts.grants ?? []).map((g) => {
      const r = g as ReturnType<typeof grantRecord>;
      const scope = r.spec.scope as Record<string, unknown>;
      return { id: r.id, scope: r.spec.kind, audience: r.spec.kind, state: "active", host: scope.host };
    });
  });
  listAuditMock.mockImplementation(async (_id: string, o?: { action?: string }) => {
    if (o?.action === "run.kill") return opts.kills ?? [];
    if (o?.action === "credential.mint") {
      if (opts.mints instanceof Error) throw opts.mints;
      return opts.mints ?? [];
    }
    return [];
  });
}

function renderRun() {
  return render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <Routes>
        <Route path="/runs/:id" element={<RunDetailScreen />} />
      </Routes>
    </MemoryRouter>,
  );
}

const killButton = () => screen.getByRole("button", { name: /^End run/ });
// An ended run with a confirmed teardown has no Kill at all (the approved header drops it).
const noKillButton = () => screen.queryByRole("button", { name: /^End run/ });

beforeEach(() => {
  vi.clearAllMocks();
  getRunMock.mockReset();
  getGrantsMock.mockReset();
  listAuditMock.mockReset();
});

describe("RunDetailScreen — a KILLED run says only what the trail proves", () => {
  it("failure then success is confirmed: the clean copy, and Kill stays disabled", async () => {
    seed({ kills: [kill("failure", 15), kill("success", 6)] });
    renderRun();
    expect(await screen.findByText(/Wardyn stopped and removed the sandbox/)).toBeInTheDocument();
    expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", "confirmed");
    expect(noKillButton()).toBeNull();
  });

  it("success then failure is partial: teardown unconfirmed, and Kill is offered again", async () => {
    seed({ kills: [kill("success", 15), kill("failure", 6)] });
    renderRun();
    expect(await screen.findByText(/teardown is not confirmed/)).toBeInTheDocument();
    expect(screen.queryByText(/scratch is gone/)).not.toBeInTheDocument();
    expect(killButton()).toBeEnabled();
  });

  it("no kill row is unknown on the first paint (never a flash of the clean claim), and Kill is offered", async () => {
    seed({ kills: [] });
    renderRun();
    expect(await screen.findByText(/audit trail has no kill record/)).toBeInTheDocument();
    expect(screen.queryByText(/stopped and removed the sandbox/)).not.toBeInTheDocument();
    expect(killButton()).toBeEnabled();
  });
});

describe("RunDetailScreen — what a killed run held that Wardyn cannot revoke", () => {
  const GH = "A GitHub token it already held stays valid until it expires, within an hour.";

  it("reads the mint rows with their own action filter, and joins them to the grants for kind and host", async () => {
    seed({
      kills: [kill("success", 6)],
      grants: [grantRecord("g1", "github_token", { repo: "acme/widgets" }), grantRecord("g2", "git_pat", { host: "dev.azure.com" })],
      mints: [mint("g1"), mint("g2", { jti: "J-SECRET", token: "T-SECRET" })],
    });
    renderRun();
    expect(await screen.findByText(GH)).toBeInTheDocument();
    expect(
      screen.getByText("Wardyn can't revoke the git token this run used — it stays live until you rotate it on dev.azure.com."),
    ).toBeInTheDocument();
    expect(listAuditMock).toHaveBeenCalledWith("run-1", { action: "credential.mint" });
    // Only kind and host reach the DOM.
    expect(document.body.textContent).not.toMatch(/J-SECRET|T-SECRET/);
  });

  it("an api_key-only run gets no per-kind line", async () => {
    seed({ kills: [kill("success", 6)], grants: [grantRecord("g1", "api_key")], mints: [mint("g1")] });
    renderRun();
    await screen.findByText(/Wardyn stopped and removed the sandbox/);
    expect(screen.queryByText(GH)).not.toBeInTheDocument();
    expect(screen.queryByText(/couldn't read which credentials/)).not.toBeInTheDocument();
    expect(screen.queryByText(/can't revoke/)).not.toBeInTheDocument();
  });

  it("the same lines show on a partial kill", async () => {
    seed({ kills: [kill("failure", 6)], grants: [grantRecord("g1", "github_token")], mints: [mint("g1")] });
    renderRun();
    expect(await screen.findByText(GH)).toBeInTheDocument();
  });

  it("an environment-secret grant gets the rotation line without any mint row", async () => {
    seed({ kills: [kill("success", 6)], grants: [grantRecord("g1", "env_secret")], mints: [] });
    renderRun();
    expect(await screen.findByText(/received as an environment variable/)).toBeInTheDocument();
  });

  it("a file-secret grant gets the rotation line without any mint row", async () => {
    seed({ kills: [kill("success", 6)], grants: [grantRecord("g1", "file_secret")], mints: [] });
    renderRun();
    expect(await screen.findByText(/received as a file/)).toBeInTheDocument();
  });

  it("a failed mint fetch says Wardyn couldn't read which credentials the run held", async () => {
    seed({ kills: [kill("success", 6)], grants: [grantRecord("g1", "github_token")], mints: new Error("audit store degraded") });
    renderRun();
    expect(await screen.findByText("Wardyn couldn't read which credentials this run held.")).toBeInTheDocument();
    expect(screen.queryByText(GH)).not.toBeInTheDocument();
  });

  it("a failed grants fetch says the same, rather than reading as 'held nothing'", async () => {
    seed({ kills: [kill("success", 6)], grants: new Error("grants down"), mints: [mint("g1")] });
    renderRun();
    await waitFor(() => expect(screen.getByText("Wardyn couldn't read which credentials this run held.")).toBeInTheDocument());
  });
});

// Review F2: the server marks a run KILLED before it writes the run.kill row, so
// a poll can land in between. The page used to stop polling the moment the run
// was terminal and stay on "no kill record" until a reload.
describe("RunDetailScreen — a kill seen mid-teardown settles without a reload", () => {
  beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
  afterEach(() => vi.useRealTimers());

  it("no kill row on the first read, a row on the next tick: unknown becomes confirmed, then polling stops", async () => {
    let rows: AuditEvent[] = [];
    seed({ kills: [] });
    getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date(Date.now() - 2_000).toISOString() });
    listAuditMock.mockImplementation(async (_id: string, o?: { action?: string }) => (o?.action === "run.kill" ? rows : []));
    renderRun();
    expect(await screen.findByText(/audit trail has no kill record/)).toBeInTheDocument();
    expect(killButton()).toBeEnabled();
    rows = [kill("success", 0)];
    await vi.advanceTimersByTimeAsync(4100);
    expect(await screen.findByText(/Wardyn stopped and removed the sandbox/)).toBeInTheDocument();
    expect(screen.queryByText(/audit trail has no kill record/)).not.toBeInTheDocument();
    expect(noKillButton()).toBeNull();
    // Confirmed: nothing more to wait for.
    const calls = getRunMock.mock.calls.length;
    await vi.advanceTimersByTimeAsync(20_000);
    expect(getRunMock.mock.calls.length).toBe(calls);
  });

  // Review G2: the bound is the client's own clock from when THIS page first saw
  // an unconfirmed KILLED run, never the server's ended_at against Date.now().
  for (const [label, endedAt] of [
    ["long ago", () => new Date(Date.now() - 365 * 86_400_000).toISOString()],
    ["in the future (a skewed clock)", () => new Date(Date.now() + 365 * 86_400_000).toISOString()],
  ] as const) {
    it(`ended_at ${label}: still settles for about two minutes, then stops`, async () => {
      seed({ kills: [] });
      getRunMock.mockResolvedValue({ ...RUN, ended_at: endedAt() });
      renderRun();
      await screen.findByText(/audit trail has no kill record/);
      const first = getRunMock.mock.calls.length;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(getRunMock.mock.calls.length).toBeGreaterThan(first + 5);
      await vi.advanceTimersByTimeAsync(80_000);
      const stopped = getRunMock.mock.calls.length;
      await vi.advanceTimersByTimeAsync(30_000);
      expect(getRunMock.mock.calls.length).toBe(stopped);
    });
  }
});

// Review F3: a terminal run's page used to wait on four audit calls (60s on a
// hang) before drawing anything.
describe("RunDetailScreen — the run renders at once; the outcome waits for its facts", () => {
  it("one hanging run.kill read still renders the run, and the outcome block stays hidden rather than guessing", async () => {
    seed({ kills: [] });
    listAuditMock.mockImplementation((_id: string, o?: { action?: string }) =>
      o?.action === "run.kill" ? new Promise(() => {}) : Promise.resolve([]),
    );
    renderRun();
    expect((await screen.findAllByText(RUN.task)).length).toBeGreaterThan(0);
    expect(screen.queryByTestId("run-failure-block")).not.toBeInTheDocument();
    expect(screen.queryByText(/audit trail has no kill record/)).not.toBeInTheDocument();
  });

  it("the transition tick does not hold the poll's guard on those calls", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      seed({ kills: [] });
      getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date().toISOString() });
      listAuditMock.mockImplementation((_id: string, o?: { action?: string }) =>
        o?.action === "run.kill" ? new Promise(() => {}) : Promise.resolve([]),
      );
      renderRun();
      await screen.findAllByText(RUN.task);
      const calls = getRunMock.mock.calls.length;
      await vi.advanceTimersByTimeAsync(9_000);
      expect(getRunMock.mock.calls.length).toBeGreaterThan(calls);
    } finally {
      vi.useRealTimers();
    }
  });
});

// Review G1: a failed read of the ending facts must not hide an outcome the main
// trail already proves, and must be retried while the page is still settling.
describe("RunDetailScreen — a failed ending read", () => {
  beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
  afterEach(() => vi.useRealTimers());

  it("with a run.kill success in the main trail: the confirmed outcome shows and Kill stays off", async () => {
    getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date().toISOString() });
    getGrantsMock.mockResolvedValue([]);
    listAuditMock.mockImplementation(async (_id: string, o?: { action?: string; actionPrefix?: string }) => {
      if (o?.action) throw new Error("audit store degraded");
      return o?.actionPrefix ? [] : [kill("success", 6)];
    });
    renderRun();
    expect(await screen.findByText(/Wardyn stopped and removed the sandbox/)).toBeInTheDocument();
    expect(noKillButton()).toBeNull();
  });

  it("with no row anywhere: hidden and Kill on, then the next tick retries and recovers", async () => {
    let failing = true;
    getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date().toISOString() });
    getGrantsMock.mockResolvedValue([]);
    listAuditMock.mockImplementation(async (_id: string, o?: { action?: string }) => {
      if (o?.action && failing) throw new Error("audit store degraded");
      return o?.action === "run.kill" ? [kill("success", 0)] : [];
    });
    renderRun();
    await screen.findAllByText(RUN.task);
    await waitFor(() => expect(killButton()).toBeEnabled());
    expect(screen.queryByTestId("run-failure-block")).not.toBeInTheDocument();
    failing = false;
    await vi.advanceTimersByTimeAsync(4100);
    expect(await screen.findByText(/Wardyn stopped and removed the sandbox/)).toBeInTheDocument();
    expect(noKillButton()).toBeNull();
  });
});

// A kill whose sandbox was still stopping when it finished writes run.kill success with sandbox_stop
// "confirming"; the stop's result lands later on its own run.kill.confirm row. The page reads that row with
// its own action filter, hides Kill again while the result is on its way, and offers it again once the trail
// says the stop failed or the wait ran out with no result.
describe("RunDetailScreen — a kill whose sandbox stop is still being confirmed", () => {
  beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
  afterEach(() => vi.useRealTimers());

  const confirmingKill = (): AuditEvent => ({ ...kill("success", 0), data: { sandbox_stop: "confirming" } });
  const confirmRow = (outcome: "success" | "failure"): AuditEvent => ({
    id: `c-${outcome}`,
    time: new Date(Date.now() + 1_000).toISOString(),
    actor_type: "system",
    actor: "wardynd",
    action: "run.kill.confirm",
    outcome,
    data: outcome === "failure" ? { step: "kill_sandbox", reason: "pod still terminating" } : undefined,
  });
  // The run.kill and run.kill.confirm reads answer per action filter, as the server does.
  function seedConfirm(kills: AuditEvent[], confirms: () => AuditEvent[]) {
    seed({ kills });
    getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date(Date.now() - 2_000).toISOString() });
    listAuditMock.mockImplementation(async (_id: string, o?: { action?: string }) =>
      o?.action === "run.kill" ? kills : o?.action === "run.kill.confirm" ? confirms() : [],
    );
  }

  it("Kill again follows each row of the trail", async () => {
    const rows: [string, AuditEvent[], AuditEvent[], string, boolean][] = [
      ["E1 queued", [{ ...kill("success", 0), data: { sandbox_stop: "queued" } }], [], "queued", false],
      ["E2 confirming", [confirmingKill()], [], "confirming", false],
      ["E4 confirmed", [confirmingKill()], [confirmRow("success")], "confirmed", false],
      ["E5 confirm failed", [confirmingKill()], [confirmRow("failure")], "partial", true],
      ["E6 no sandbox_stop", [kill("success", 0)], [], "confirmed", false],
      ["E7 other sandbox_stop", [{ ...kill("success", 0), data: { sandbox_stop: "runner_revoked" } }], [], "unconfirmed", true],
      ["E8 failure", [kill("failure", 0)], [], "partial", true],
    ];
    for (const [label, kills, confirms, evidence, offered] of rows) {
      seedConfirm(kills, () => confirms);
      const view = renderRun();
      await waitFor(() => expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", evidence));
      if (offered) expect(killButton(), label).toBeEnabled();
      else expect(noKillButton(), label).toBeNull();
      view.unmount();
    }
  });

  it("E2 → a success row lands → E4: the clean copy, no Kill again, and polling stops", async () => {
    let confirms: AuditEvent[] = [];
    seedConfirm([confirmingKill()], () => confirms);
    // Ended long enough ago that no late-recording read is left to make.
    getRunMock.mockResolvedValue({ ...RUN, ended_at: new Date(Date.now() - 600_000).toISOString() });
    renderRun();
    expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
    expect(noKillButton()).toBeNull();
    // Still polling for the result.
    const before = getRunMock.mock.calls.length;
    await vi.advanceTimersByTimeAsync(9_000);
    expect(getRunMock.mock.calls.length).toBeGreaterThan(before);
    confirms = [confirmRow("success")];
    await vi.advanceTimersByTimeAsync(4_100);
    expect(await screen.findByText(/Wardyn stopped and removed the sandbox/)).toBeInTheDocument();
    expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", "confirmed");
    expect(noKillButton()).toBeNull();
    const calls = getRunMock.mock.calls.length;
    await vi.advanceTimersByTimeAsync(20_000);
    expect(getRunMock.mock.calls.length).toBe(calls);
  });

  it("E2 → a failure row lands → E5: teardown not confirmed, the confirm row named, and Kill again offered", async () => {
    let confirms: AuditEvent[] = [];
    seedConfirm([confirmingKill()], () => confirms);
    renderRun();
    expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
    expect(noKillButton()).toBeNull();
    confirms = [confirmRow("failure")];
    await vi.advanceTimersByTimeAsync(4_100);
    expect(await screen.findByText(/run\.kill\.confirm row names the step that failed/)).toBeInTheDocument();
    expect(screen.getByText(/teardown is not confirmed/)).toBeInTheDocument();
    expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", "partial");
    expect(killButton()).toBeEnabled();
  });

  it("E2 → the wait lapses with no row → E3: unconfirmed, Kill again offered, and polling stopped", async () => {
    seedConfirm([confirmingKill()], () => []);
    renderRun();
    expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
    expect(noKillButton()).toBeNull();
    await vi.advanceTimersByTimeAsync(125_000);
    expect(await screen.findByText(/Wardyn has no record that the sandbox stopped/)).toBeInTheDocument();
    expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", "unconfirmed");
    expect(screen.queryByText(/stopped and removed/)).not.toBeInTheDocument();
    expect(killButton()).toBeEnabled();
    const stopped = getRunMock.mock.calls.length;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(getRunMock.mock.calls.length).toBe(stopped);
  });

  // Each kill gets its own wait: a kill made after the first wait ran out answers 202 confirming too, and its
  // result must be read without a reload.
  for (const outcome of ["success", "failure"] as const) {
    it(`a re-kill after the wait ran out: E3 → E2 (Kill hidden, polling again) → ${outcome === "success" ? "E4" : "E5"}`, async () => {
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
      let kills: AuditEvent[] = [confirmingKill()];
      let confirms: AuditEvent[] = [];
      seedConfirm([], () => confirms);
      listAuditMock.mockImplementation(async (_id: string, o?: { action?: string }) =>
        o?.action === "run.kill" ? kills : o?.action === "run.kill.confirm" ? confirms : [],
      );
      renderRun();
      expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
      await vi.advanceTimersByTimeAsync(125_000);
      expect(await screen.findByText(/Wardyn has no record that the sandbox stopped/)).toBeInTheDocument();
      // The person kills again; the server writes a new run.kill row, still confirming.
      kills = [...kills, { ...confirmingKill(), id: "k-second", time: new Date(Date.now()).toISOString() }];
      await user.click(killButton());
      await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "End run" }));
      expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
      expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", "confirming");
      expect(noKillButton()).toBeNull();
      // Polling again, for the new kill's own wait.
      const before = getRunMock.mock.calls.length;
      await vi.advanceTimersByTimeAsync(9_000);
      expect(getRunMock.mock.calls.length).toBeGreaterThan(before);
      confirms = [confirmRow(outcome)];
      await vi.advanceTimersByTimeAsync(4_100);
      await waitFor(() =>
        expect(screen.getByTestId("run-failure-block")).toHaveAttribute("data-evidence", outcome === "success" ? "confirmed" : "partial"),
      );
      if (outcome === "success") expect(noKillButton()).toBeNull();
      else expect(killButton()).toBeEnabled();
    });
  }

  it("a failed run.kill.confirm read never shows the stop as confirmed", async () => {
    seedConfirm([confirmingKill()], () => {
      throw new Error("audit read failed");
    });
    renderRun();
    expect(await screen.findByText(/Wardyn is confirming the stop/)).toBeInTheDocument();
    expect(screen.queryByText(/stopped and removed/)).not.toBeInTheDocument();
    expect(noKillButton()).toBeNull();
  });
});
