/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The approval rows land when their own answer arrives, and only the newest answer lands: an older answer that comes
// back late never undoes a narrowing, and a slow pane does not hold the rows back.
import * as React from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { ApprovalRequest } from "../../../lib/types";

const answers = vi.hoisted(() => ({ next: (): Promise<unknown[]> => Promise.resolve([]) }));
const getRun = vi.hoisted(() => ({ fn: (id: string): Promise<unknown> => Promise.resolve({ id, state: "RUNNING", task: "t", agent: "a" }) }));
vi.mock("../../../lib/api/runs", () => ({
  runs: { getRun: (id: string) => getRun.fn(id), getGrants: () => Promise.resolve([]) },
}));
vi.mock("../../../lib/api/approvals", () => ({ approvals: { listApprovals: () => answers.next() } }));
vi.mock("../../../lib/api/audit", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api/audit")>()),
  audit: { listAudit: () => Promise.resolve([]) },
}));
vi.mock("../../../lib/api/recordings", () => ({ recordings: { getRecording: () => Promise.resolve(null) } }));
vi.mock("../../../lib/api/health", () => ({ health: { health: () => Promise.resolve({}) } }));

import { useRunDetail } from "./use-run-detail";

const egress = (maxScope?: ApprovalRequest["max_scope"]): ApprovalRequest =>
  ({ id: "e1", run_id: "run-1", kind: "egress_domain", requested_scope: { host: "h.example" }, state: "PENDING", requested_at: "", ...(maxScope ? { max_scope: maxScope } : {}) }) as ApprovalRequest;
const other = { ...egress("once"), id: "e2", run_id: "run-2" } as ApprovalRequest;

function hook() {
  return renderHook(() => useRunDetail("run-1"), { wrapper: ({ children }) => <MemoryRouter>{children}</MemoryRouter> });
}

beforeEach(() => {
  answers.next = () => Promise.resolve([]);
  getRun.fn = (id) => Promise.resolve({ id, state: "RUNNING", task: "t", agent: "a" });
});

describe("useRunDetail approval rows", () => {
  it("keeps the newer answer when an older one comes back late", async () => {
    const { result } = hook();
    await waitFor(() => expect(result.current.status).toBe("ready"));
    let older: (rows: unknown[]) => void = () => {};
    let newer: (rows: unknown[]) => void = () => {};
    answers.next = () => new Promise((res) => (older = res));
    act(() => void result.current.load(false));
    answers.next = () => new Promise((res) => (newer = res));
    act(() => void result.current.load(false));

    await act(async () => newer([egress("once")]));
    expect(result.current.approvalsRef.current[0]?.max_scope).toBe("once");
    await act(async () => older([egress()]));
    expect(result.current.approvalsRef.current[0]?.max_scope).toBe("once");
    expect(result.current.approvals[0]?.max_scope).toBe("once");
  });

  it("lands the approval rows, and the ref, before a slower pane has answered, and keeps another run's rows out", async () => {
    getRun.fn = () => new Promise(() => {});
    answers.next = () => Promise.resolve([egress("once"), other]);
    const { result } = hook();
    await waitFor(() => expect(result.current.approvals).toHaveLength(1));
    expect(result.current.status).toBe("loading");
    expect(result.current.approvalsRef.current.map((a) => a.id)).toEqual(["e1"]);
    expect(result.current.approvals[0].max_scope).toBe("once");
  });
});
void React;
