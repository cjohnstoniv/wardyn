/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { AgentRun, AuditEvent, RunDetail } from "../../../../lib/types";

const getFilesMock = vi.fn();
const getResourcesMock = vi.fn();
vi.mock("../../../../lib/api/runs", () => ({
  runs: {
    getFiles: (...a: unknown[]) => getFilesMock(...a),
    getResources: (...a: unknown[]) => getResourcesMock(...a),
    getModelUsage: () => Promise.resolve({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
  },
}));

// The Sync rows ask /healthz whether SSH is on; every other suite here answers "no SSH".
const healthMock = vi.fn();
vi.mock("../../../../lib/api/health", () => ({ health: { health: (...a: unknown[]) => healthMock(...a) } }));

// The Sync rows read their audit rows by action too; every other suite here has none.
const listAuditMock = vi.fn();
vi.mock("../../../../lib/api/audit", async (importOriginal) => {
  const m = await importOriginal<Record<string, unknown>>();
  return { ...m, audit: { ...(m.audit as object), listAudit: (...a: unknown[]) => listAuditMock(...a) } };
});

import { fmtBytes } from "../../../../lib/format";
import { IdentityWidget } from "./identity";
import { SYNC_REREAD_MS } from "./identity-sync";
import { aheadByHours } from "../../../../lib/test-clock";
import { OperatorProvider } from "../../../wardyn/operator-context";

beforeEach(() => {
  getFilesMock.mockReset();
  getResourcesMock.mockReset();
  healthMock.mockReset().mockResolvedValue({ status: "ok" });
  listAuditMock.mockReset().mockResolvedValue([]);
});

// 0.9.1: the Identity widget says where the run ran for every run that has it, a successful one included.
describe("IdentityWidget: where the run ran", () => {
  const run = {
    id: "run-1",
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
    created_by: "me",
    agent: "claude-code",
    repo: "acme/widgets",
    task: "",
    confinement_class: "CC2",
    state: "COMPLETED",
    spiffe_id: "spiffe://x",
    runner_target: "docker",
    placement: "",
  } as RunDetail;
  const rows = (over: Partial<RunDetail>) => {
    render(<IdentityWidget run={{ ...run, ...over }} onGoPolicy={() => {}} />);
    const read = (label: string) => screen.queryByText(label)?.nextElementSibling?.textContent ?? null;
    return { placement: read("Runs on"), runner: read("Runner"), pool: read("Pool") };
  };

  it("names the remote-hosted runner and its pool on a completed run that was not filled", () => {
    expect(rows({ placement: "remote", remote_runner_id: "k8s", runner_name: "Cluster A", runner_pool_id: "p1", runner_pool_name: "Build farm" })).toEqual({
      placement: "Kubernetes cluster",
      runner: "Cluster A",
      pool: "Build farm",
    });
  });

  it.each([
    ["docker", "Docker host"],
    ["k8s", "Kubernetes cluster"],
    ["", "Remote-hosted runner"],
  ])("a remote run on runner_target %j reads %j", (runner_target, expected) => {
    expect(rows({ placement: "remote", runner_target }).placement).toBe(expected);
  });

  it("prefers the substrate the run was placed on over the deployment's runner_target", () => {
    expect(rows({ placement: "remote", runner_target: "docker", remote_runner_id: "k8s" }).placement).toBe("Kubernetes cluster");
  });

  it("names the person's own computer, and falls back to the ids when no names are known", () => {
    expect(rows({ placement: "local", runner_id: "7c1d2e3f-aaaa", runner_pool_id: "p2" })).toEqual({
      placement: "Runner 7c1d2e3f · me's runner",
      runner: "7c1d2e3f-aaaa",
      pool: "p2",
    });
  });

  it("shows no Runs on or Pool row for a run with no recorded place, and keeps the Runner row", () => {
    expect(rows({})).toEqual({ placement: null, runner: "docker", pool: null });
  });
});

// The Identity widget's Sync rows. Ended sessions are the run's
// ssh.sync.transfer audit rows (bytes_in is INTO the sandbox); open ones are RunDetail.sync.open.
describe("IdentityWidget: Sync rows", () => {
  const run: RunDetail = {
    id: "run-1",
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
    created_by: "me",
    agent: "claude-code",
    repo: "acme/widgets",
    task: "",
    confinement_class: "CC2",
    state: "RUNNING",
    spiffe_id: "spiffe://x",
    runner_target: "docker",
    placement: "remote",
  };
  const transfer = (dir: string, bytesIn: number, bytesOut: number, hoursAgo = 1, extra: Record<string, unknown> = {}): AuditEvent => ({
    id: `${dir}-${bytesIn}-${hoursAgo}`,
    time: aheadByHours(-hoursAgo),
    actor_type: "human",
    actor: "me",
    action: "ssh.sync.transfer",
    outcome: "success",
    data: { dir, direction: "push", bytes_in: bytesIn, bytes_out: bytesOut, ...extra },
  });
  const renderRows = (over: Partial<RunDetail> = {}, audit: AuditEvent[] = [], onGoAudit = () => {}) =>
    render(<IdentityWidget run={{ ...run, ...over }} audit={audit} onGoPolicy={() => {}} onGoAudit={onGoAudit} />);

  it("shows per directory the bytes to and from the sandbox and the last activity, summed over ended sessions", () => {
    renderRows({}, [transfer("/workspace/app", 4_000_000, 1000), transfer("/workspace/app", 200_000, 0, 2)]);
    expect(screen.getByText("Sync")).toBeInTheDocument();
    expect(screen.getByText("/workspace/app")).toBeInTheDocument();
    // 4,200,000 B into the sandbox, 1,000 B out: the direction is the contract.
    expect(screen.getByText(`${fmtBytes(4_200_000)} to the sandbox · ${fmtBytes(1000)} from the sandbox`)).toBeInTheDocument();
    expect(screen.getByText(/^Last activity /)).toBeInTheDocument();
    expect(screen.queryByText("Byte counts update when a session ends.")).not.toBeInTheDocument();
  });

  it("an open session says since when, with the note, and a directory never synced before is only that (RS1b)", () => {
    renderRows({ sync: { open: [{ dir: "/workspace/new-dir", opened_at: aheadByHours(-0.5) }] } });
    expect(screen.getByText("/workspace/new-dir")).toBeInTheDocument();
    expect(screen.getByText(/^Open since /)).toBeInTheDocument();
    expect(screen.getByText("Byte counts update when a session ends.")).toBeInTheDocument();
    expect(screen.queryByText(/to the sandbox/)).not.toBeInTheDocument();
    expect(screen.queryByText(/^Last activity/)).not.toBeInTheDocument();
  });

  it("merges an open session into its directory's ended totals", () => {
    renderRows({ sync: { open: [{ dir: "/w", opened_at: aheadByHours(-0.1) }] } }, [transfer("/w", 10, 20)]);
    expect(screen.getAllByText("/w")).toHaveLength(1);
    expect(screen.getByText(/^Open since /)).toBeInTheDocument();
    expect(screen.getByText(`${fmtBytes(10)} to the sandbox · ${fmtBytes(20)} from the sandbox`)).toBeInTheDocument();
  });

  it("reads the sync rows by action, so syncs past the page trail's row cap still show and never 'nothing synced'", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true } });
    listAuditMock.mockImplementation((_id: string, f?: { action?: string }) =>
      Promise.resolve(f?.action === "ssh.sync.transfer" ? [transfer("/workspace/app", 4_000_000, 1000)] : []),
    );
    // The page's trail is full of other rows; the sync row sits past its cap.
    renderRows({}, [{ ...transfer("/x", 0, 0), id: "egress", action: "egress.allow" }]);
    expect(await screen.findByText(`${fmtBytes(4_000_000)} to the sandbox · ${fmtBytes(1000)} from the sandbox`)).toBeInTheDocument();
    expect(listAuditMock).toHaveBeenCalledWith("run-1", { action: "ssh.sync.transfer" });
    expect(screen.queryByText("Nothing synced yet.")).not.toBeInTheDocument();
  });

  it("reads the sync rows again while the run is live, for a session that opened and ended between two polls (DR-0167)", async () => {
    vi.useFakeTimers();
    try {
      healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true } });
      listAuditMock.mockResolvedValue([]);
      renderRows({});
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      const syncReads = () => listAuditMock.mock.calls.filter((c) => (c[1] as { action?: string } | undefined)?.action === "ssh.sync.transfer").length;
      const first = syncReads();
      expect(first).toBeGreaterThan(0);
      await act(async () => { await vi.advanceTimersByTimeAsync(SYNC_REREAD_MS); });
      expect(syncReads()).toBe(first + 1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("a re-read that fails keeps the rows the last good read found (FR-0113)", async () => {
    vi.useFakeTimers();
    try {
      healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true } });
      listAuditMock.mockImplementation((_id: string, f?: { action?: string }) =>
        Promise.resolve(f?.action === "ssh.sync.transfer" ? [transfer("/workspace/app", 4_000_000, 1000)] : []),
      );
      renderRows({});
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      const line = `${fmtBytes(4_000_000)} to the sandbox · ${fmtBytes(1000)} from the sandbox`;
      expect(screen.getByText(line)).toBeInTheDocument();
      listAuditMock.mockRejectedValue(new Error("offline"));
      await act(async () => { await vi.advanceTimersByTimeAsync(SYNC_REREAD_MS); });
      expect(screen.getByText(line)).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("an ended session's error is shown verbatim under its directory", () => {
    renderRows({}, [transfer("/w", 0, 0, 1, { error: "sftp-server exited 3" })]);
    expect(screen.getByText("Last session ended with an error: sftp-server exited 3")).toBeInTheDocument();
  });

  it("shows at most three directories, most recent first, then a link to the Audit tab for the rest", () => {
    const onGoAudit = vi.fn();
    renderRows({}, [transfer("/d1", 1, 1, 5), transfer("/d2", 1, 1, 4), transfer("/d3", 1, 1, 3), transfer("/d4", 1, 1, 2), transfer("/d5", 1, 1, 1)], onGoAudit);
    expect(["/d5", "/d4", "/d3"].every((d) => screen.queryByText(d))).toBe(true);
    expect(screen.queryByText("/d2")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "and 2 more in the Audit tab" }));
    expect(onGoAudit).toHaveBeenCalledTimes(1);
  });

  it("a plain sftp session is its own row with its own bytes", () => {
    renderRows({}, [{ ...transfer("", 0, 0), action: "ssh.sftp.transfer", data: { bytes: 512, bytes_in: 2_100_000, bytes_out: 512 } }]);
    expect(screen.getByText("sftp")).toBeInTheDocument();
    expect(screen.getByText(`${fmtBytes(2_100_000)} to the sandbox · ${fmtBytes(512)} from the sandbox`)).toBeInTheDocument();
    expect(screen.queryByText("Sync")).not.toBeInTheDocument();
  });

  it("says Nothing synced yet only for a live run while /healthz reports SSH on", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true } });
    renderRows();
    expect(await screen.findByText("Nothing synced yet.")).toBeInTheDocument();
  });

  it.each<[string, Record<string, unknown>, Partial<RunDetail>, number]>([
    ["SSH off", { status: "ok", ssh: { enabled: false } }, {}, 1],
    ["no answer from /healthz", {}, {}, 1],
    ["a finished run", { status: "ok", ssh: { enabled: true } }, { state: "SUCCEEDED" }, 0],
  ])("shows nothing at all when there is nothing synced and: %s", async (_name, health, over, asked) => {
    healthMock.mockResolvedValue(health);
    renderRows(over);
    await waitFor(() => expect(healthMock).toHaveBeenCalledTimes(asked));
    expect(screen.queryByText("Sync")).not.toBeInTheDocument();
    expect(screen.queryByText("Nothing synced yet.")).not.toBeInTheDocument();
  });

  it("a local run has no Sync rows, whatever its audit trail holds", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true } });
    renderRows({ placement: "local", sync: { open: [{ dir: "/w", opened_at: aheadByHours(-1) }] } }, [transfer("/w", 1, 1)]);
    expect(screen.queryByText("Sync")).not.toBeInTheDocument();
    expect(screen.queryByText("/w")).not.toBeInTheDocument();
    expect(healthMock).not.toHaveBeenCalled();
  });
});

// Where a run runs, and for a local run whose evidence the computer reported, whose word it is.
describe("IdentityWidget: Runs on and Evidence", () => {
  const base: AgentRun = {
    id: "run-1",
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
    created_by: "me",
    agent: "claude-code",
    repo: "acme/widgets",
    task: "",
    confinement_class: "CC2",
    state: "RUNNING",
    spiffe_id: "spiffe://x",
    runner_target: "docker",
    placement: "local",
    runner_id: "11111111-2222-3333-4444-555555555555",
    runner_name: "laptop-7",
    evidence_source: "runner_asserted",
  };
  const renderAs = (run: AgentRun, principal: string) =>
    render(
      <OperatorProvider operator={false} principal={principal}>
        <IdentityWidget run={run} onGoPolicy={() => {}} />
      </OperatorProvider>,
    );

  it("a local run's owner reads 'laptop-7 · your computer', Evidence 'Reported by laptop-7', and the note", () => {
    renderAs(base, "me");
    expect(screen.getByText("Runs on")).toBeInTheDocument();
    expect(screen.getByText("laptop-7 · your computer")).toBeInTheDocument();
    expect(screen.getByText("Evidence")).toBeInTheDocument();
    expect(screen.getByText("Reported by laptop-7")).toBeInTheDocument();
    expect(screen.getByText("laptop-7 is a computer its owner administers, so this run's barrier, egress decisions made on laptop-7, recording, output and exit code are as laptop-7 reported them.")).toBeInTheDocument();
    expect(screen.queryByText("Placement")).not.toBeInTheDocument();
  });

  it("someone else reads whose runner it is", () => {
    renderAs(base, "admin");
    expect(screen.getByText("laptop-7 · me's runner")).toBeInTheDocument();
  });

  it("no Evidence row or note unless the computer vouched for the evidence", () => {
    renderAs({ ...base, evidence_source: "substrate" }, "me");
    expect(screen.queryByText("Evidence")).not.toBeInTheDocument();
    expect(screen.queryByText(/is a computer its owner administers/)).not.toBeInTheDocument();
  });

  it("names a runner the server could not read by a short id, never an empty name", () => {
    renderAs({ ...base, runner_name: undefined }, "me");
    expect(screen.getByText("Runner 11111111 · your computer")).toBeInTheDocument();
  });

  // A remote run says where it ran (placed or not), and never carries the Evidence row or note.
  it.each(["substrate", "runner_asserted"] as const)("a remote run has no Evidence, whatever its evidence_source (%s)", (evidence_source) => {
    renderAs({ ...base, placement: "remote", runner_id: undefined, runner_name: undefined, evidence_source }, "me");
    expect(screen.getByText("Docker host")).toBeInTheDocument();
    expect(screen.queryByText("The only place this run could run.")).not.toBeInTheDocument();
    expect(screen.queryByText("Evidence")).not.toBeInTheDocument();
    expect(screen.queryByText(/your computer/)).not.toBeInTheDocument();
    expect(screen.queryByText(/is a computer its owner administers/)).not.toBeInTheDocument();
  });

  // #2822: the harness's own walls the run launched with sit under its policy row; a run with none
  // recorded (no catalog harness, or created before the field) shows nothing there.
  it("the policy row says the run's inner walls when the run recorded them", () => {
    const view = renderAs({ ...base, inner_walls: { sandbox_mode: "off", approvals: "wardyn" } }, "me");
    expect(screen.getByText("Harness walls: harness sandbox off, approvals in Wardyn")).toBeInTheDocument();
    view.unmount();
    const bound = renderAs({ ...base, inner_walls: { sandbox_mode: "workspace-write", approvals: "none" } }, "me");
    expect(screen.getByText(/^Harness walls: harness sandbox workspace-write, /)).toBeInTheDocument();
    bound.unmount();
    renderAs(base, "me");
    expect(screen.queryByText(/Harness walls/)).not.toBeInTheDocument();
  });

  it("a remote run the resolver placed says where, and that it was the only place", () => {
    renderAs({ ...base, placement: "remote", placement_filled: true, runner_id: undefined, runner_name: undefined, evidence_source: "substrate" }, "me");
    expect(screen.getByText("Docker host")).toBeInTheDocument();
    expect(screen.getByText("The only place this run could run.")).toBeInTheDocument();
  });
});
