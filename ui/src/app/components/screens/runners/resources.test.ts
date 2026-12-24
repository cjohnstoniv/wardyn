/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { aheadByHours } from "../../../lib/test-clock";
import type { RemoteRunnerView, RunnerPool, RunnerPoolMemberView } from "../../../lib/types/runner-pools";
import type { RunnerLimits, RunnerUsage, RunnerView } from "../../../lib/types/runners";
import {
  amountsText, barriersText, fmtAmount, fmtInUse, membersOf, narrowShort, narrowText, perRunShare, poolRes, proposeLimits, runnerRes, runTypesText, usedPct,
} from "./resources";
import { POOL_DRAWER, POOLS } from "../../wardyn/copy/runner-pools";

const G = 1024;
const limits = (runs: number, tc: number, tm: number, td: number, pc: number, pm: number, pd: number): RunnerLimits => ({
  runs_at_once: runs,
  total: { cpu_millis: tc * 1000, memory_mib: tm * G, disk_mib: td * G },
  per_run: { cpu_millis: pc * 1000, memory_mib: pm * G, disk_mib: pd * G },
});
const usage = (online: boolean, l: RunnerLimits, runs: number, c: number, m: number, d: number): RunnerUsage => ({
  online,
  in_use: { runs, cpu_millis: c * 1000, memory_mib: m * G, disk_mib: d * G },
  available: online
    ? { runs: l.runs_at_once - runs, cpu_millis: l.total.cpu_millis - c * 1000, memory_mib: l.total.memory_mib - m * G, disk_mib: l.total.disk_mib - d * G }
    : { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 },
  disk_capped: true,
});
const laptop = limits(3, 6, 12, 200, 2, 4, 50);
const shared = limits(6, 24, 96, 1000, 4, 16, 100);
const member = (id: string, kind: RunnerPoolMemberView["kind"], l: RunnerLimits | null, u: RunnerUsage): RunnerPoolMemberView => ({ kind, id, name: id, online: u.online, limits: l, usage: u });
const pool = (over: Partial<RunnerPool> = {}): RunnerPool => ({
  id: "p1", name: "Laptop", scope: "user", owner: "dana@example.com", state: "active", revision: 4, created_at: aheadByHours(-12 * 24), updated_at: aheadByHours(-24), ...over,
});

describe("a runner's resources", () => {
  it("reads Total, Per run, In use and Available from its limits and usage", () => {
    const r = runnerRes(laptop, usage(true, laptop, 2, 4, 8, 100))!;
    expect(r.counted).toBe(true);
    expect(r.rows.cpu).toEqual({ total: 6, perRun: 2, inUse: 4, available: 2 });
    expect(r.rows.runs).toEqual({ total: 3, perRun: null, inUse: 2, available: 1 });
    expect(fmtInUse("cpu", r.rows.cpu)).toBe("4 of 6 CPUs");
    expect(fmtInUse("mem", r.rows.mem)).toBe("8 GiB of 12 GiB");
    expect(fmtInUse("runs", r.rows.runs)).toBe("2 of 3");
    expect(fmtAmount("disk", r.rows.disk.available)).toBe("100 GiB");
    expect(usedPct(r.rows.cpu)).toBe(67);
  });

  it("is not counted while offline, and has no table without limits", () => {
    expect(runnerRes(laptop, usage(false, laptop, 0, 0, 0, 0))!.counted).toBe(false);
    expect(runnerRes(null, usage(true, laptop, 0, 0, 0, 0))).toBeNull();
  });

  it("writes amounts in CPUs and GiB, one CPU in the singular", () => {
    expect(amountsText({ cpu_millis: 8000, memory_mib: 16 * G, disk_mib: 500 * G })).toBe("8 CPUs · 16 GiB memory · 500 GiB disk");
    expect(amountsText({ cpu_millis: 1000, memory_mib: 1536, disk_mib: G })).toBe("1 CPU · 1.5 GiB memory · 1 GiB disk");
  });
});

describe("a pool's resources", () => {
  const members = [member("laptop-7", "self_hosted", laptop, usage(true, laptop, 2, 4, 8, 100)), member("shared-docker", "remote_hosted", shared, usage(true, shared, 1, 4, 16, 100))];

  it("adds its runners up and takes the biggest per-run limit", () => {
    const r = poolRes(pool(), members);
    expect(r.rows.cpu).toEqual({ total: 30, perRun: 4, inUse: 8, available: 22 });
    expect(r.rows.runs).toEqual({ total: 9, perRun: null, inUse: 3, available: 6 });
    expect(r).toMatchObject({ runners: 2, offline: 0, narrowed: [], counted: true });
    expect(narrowShort(pool(), r)).toBe("");
    expect(narrowText(pool(), r)).toBe(POOL_DRAWER.NO_OWN_LIMITS);
  });

  it("narrows the biggest run by the pool's own smaller maximum, and never widens it", () => {
    const narrow = pool({
      limits: { barriers: ["CC1"], max_concurrent_runs: 10, background: { memory_mib: { default: 4 * G, cap: 8 * G }, cpu_millis: { default: 2000, cap: 64000 } } },
    });
    const r = poolRes(narrow, members);
    expect(r.narrowed).toEqual(["mem"]);
    // The CPU maximum is wider than any runner's: it is the pool's own all the same, and its default applies.
    expect(r.set).toEqual(["cpu"]);
    expect(r.rows.mem.perRun).toBe(8);
    expect(r.rows.cpu.perRun).toBe(4);
    expect(narrowShort(narrow, r)).toBe("Pool limits: memory per run narrowed; 10 runs maximum");
    expect(narrowText(narrow, r)).toBe("Pool limits: memory per run narrowed by this pool; cpu per run set by this pool; 10 runs maximum in this pool. Otherwise from its runners.");
    // A maximum equal to its runners' narrows nothing and is still a limit of the pool's own.
    const equal = pool({ limits: { barriers: ["CC1"], background: { memory_mib: { default: 2 * G, cap: 16 * G } } } });
    const e = poolRes(equal, members);
    expect(e).toMatchObject({ narrowed: [], set: ["mem"] });
    expect(e.rows.mem.perRun).toBe(16);
    expect(narrowText(equal, e)).toBe("Pool limits: memory per run set by this pool. Otherwise from its runners.");
    expect(narrowShort(equal, e)).toBe("");
  });

  it("takes the biggest run from one runner, never the CPU of one with the memory of another", () => {
    const cpuHeavy = limits(2, 16, 8, 100, 8, 4, 50);
    const memHeavy = limits(2, 4, 32, 100, 2, 16, 50);
    const mixed = [member("mem", "self_hosted", memHeavy, usage(true, memHeavy, 0, 0, 0, 0)), member("cpu", "self_hosted", cpuHeavy, usage(true, cpuHeavy, 0, 0, 0, 0))];
    const perRun = (p: RunnerPool) => { const { cpu, mem } = poolRes(p, mixed).rows; return [cpu.perRun, mem.perRun]; };
    expect(perRun(pool())).toEqual([8, 4]);
    // The pool's own CPU maximum makes both run 2 CPUs, so the one with more memory takes the bigger run.
    expect(perRun(pool({ limits: { barriers: ["CC1"], background: { cpu_millis: { default: 1000, cap: 2000 } } } }))).toEqual([2, 16]);
  });

  it("names a lifetime and an idle stop the pool sets among its own limits", () => {
    const timed = pool({ limits: { barriers: ["CC1"], background: { lifetime: { default_sec: 3600, max_sec: 86400 } }, interactive: { idle: { default_sec: 1800, max_sec: 7200 } } } });
    expect(narrowText(timed, poolRes(timed, members))).toBe("Pool limits: lifetime, idle stop per run set by this pool. Otherwise from its runners.");
  });

  it("counts nothing as available while switched off, and counts its offline runners", () => {
    const off = poolRes(pool({ state: "disabled" }), members);
    expect(off.counted).toBe(false);
    expect(off.rows.cpu.available).toBe(0);
    const one = poolRes(pool(), [member("lab-vm-1", "self_hosted", laptop, usage(false, laptop, 0, 0, 0, 0)), members[1]]);
    expect(one.offline).toBe(1);
    expect(one.rows.cpu).toMatchObject({ total: 30, available: 20 });
  });

  it("names run types and barriers, both when the pool sets none", () => {
    expect(runTypesText(undefined)).toBe(POOLS.RUN_TYPES_BOTH);
    expect(runTypesText({ barriers: ["CC2"], background: {} })).toBe("Background only");
    expect(runTypesText({ barriers: ["CC1"], interactive: {} })).toBe("Interactive only");
    expect(barriersText({ barriers: ["CC1", "CC2"] })).toBe("Fence, Wall");
    expect(barriersText(undefined)).toBe("Fence, Wall, Vault");
  });
});

describe("membership from the runner reads", () => {
  const view = (id: string, state: RunnerView["state"], pools: string[]) =>
    ({ id, name: id, state, online: true, kind: "self_hosted", limits: laptop, usage: usage(true, laptop, 0, 0, 0, 0), pools: pools.map((p) => ({ id: p, name: p })) }) as RunnerView;
  const remote = (id: string, pools: string[]) =>
    ({ id, name: id, kind: "remote_hosted", online: true, configured: true, limits: shared, usage: usage(true, shared, 0, 0, 0, 0), pools: pools.map((p) => ({ id: p, name: p, scope: "user" })) }) as RemoteRunnerView;

  it("lists a pool's runners of both kinds and leaves a revoked one out", () => {
    const got = membersOf("p1", [view("laptop-7", "claimed", ["p1", "p2"]), view("old", "revoked", ["p1"]), view("desk-2", "claimed", ["p2"])], [remote("shared-docker", ["p1"]), remote("eu", [])]);
    expect(got.map((m) => `${m.kind}:${m.id}`)).toEqual(["self_hosted:laptop-7", "remote_hosted:shared-docker"]);
    expect(got[1].configured).toBe(true);
  });
});

describe("limits setup", () => {
  it("shares a total between runs: at least 1 CPU and 1 GiB, disk in whole GiB, never past the total", () => {
    expect(perRunShare({ cpu: 24, mem: 96, disk: 1000 }, 6)).toEqual({ cpu: 4, mem: 16, disk: 166 });
    expect(perRunShare({ cpu: 6, mem: 12, disk: 200 }, 3)).toEqual({ cpu: 2, mem: 4, disk: 66 });
    expect(perRunShare({ cpu: 2, mem: 2, disk: 3 }, 4)).toEqual({ cpu: 1, mem: 1, disk: 1 });
    expect(perRunShare({ cpu: 0.5, mem: 2, disk: 3 }, 1)).toEqual({ cpu: 0.5, mem: 2, disk: 3 });
    expect(perRunShare({ cpu: 4, mem: 0, disk: 3 }, 2)).toBeNull();
    expect(perRunShare({ cpu: 4, mem: 8, disk: 3 }, 0)).toBeNull();
  });

  it("proposes half of what the computer reports, with Runs at once about half its CPUs", () => {
    const p = proposeLimits({ cpu_millis: 8000, memory_mib: 32 * G, disk_mib: 500 * G });
    expect(p.runs_at_once).toBe(4);
    expect(amountsText(p.total)).toBe("4 CPUs · 16 GiB memory · 250 GiB disk");
    expect(amountsText(p.per_run)).toBe("1 CPU · 4 GiB memory · 62 GiB disk");
  });
});
