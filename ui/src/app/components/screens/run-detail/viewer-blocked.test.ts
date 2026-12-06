/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import type { ApprovalRequest } from "../../../lib/types";
import { viewerBlockedOnDecision, viewerNoDecision, viewerRetryOnly } from "./viewer-blocked";

const kubeWrite = {
  id: "ap-1",
  kind: "tool_call",
  requested_scope: { call_sha256: "ab12", cluster: "dev" },
} as unknown as ApprovalRequest;

describe("viewerBlockedOnDecision on a held kubectl write", () => {
  it("does not call the run's owner blocked when the row leaves the verdict to ownership", () => {
    expect(viewerBlockedOnDecision([kubeWrite], false, true)).toBe(false);
  });

  it("calls a viewer who does not own the run blocked", () => {
    expect(viewerBlockedOnDecision([kubeWrite], false, false)).toBe(true);
  });

  it("follows the server's per-row verdict over ownership", () => {
    expect(viewerBlockedOnDecision([{ ...kubeWrite, decidable: false } as ApprovalRequest], false, true)).toBe(true);
  });
});

describe("viewerBlockedOnDecision on a row whose rules cannot be read", () => {
  const marked = { id: "ap-2", kind: "egress_domain", requested_scope: { host: "x.example" }, rules_unreadable: true } as unknown as ApprovalRequest;

  it("calls a member blocked until the server says they may decide", () => {
    expect(viewerBlockedOnDecision([marked], false, true)).toBe(true);
    expect(viewerBlockedOnDecision([{ ...marked, decidable: true }], false, true)).toBe(false);
  });

  it("calls a security caller blocked when the row has no server yes, and not when it has one", () => {
    expect(viewerBlockedOnDecision([marked], true, false)).toBe(true);
    expect(viewerBlockedOnDecision([{ ...marked, decidable: true }], true, false)).toBe(false);
  });

  it("calls a legacy run-only host hold blocked for a security caller with the server's yes, and says to retry", () => {
    const legacy = {
      id: "h1",
      kind: "tool_call",
      requested_scope: { host: "h.example", method: "POST", path: "/p", call_sha256: "ab", hold_seconds: 90 },
      held: true,
      rules_unreadable: true,
      decidable: true,
    } as unknown as ApprovalRequest;
    expect(viewerBlockedOnDecision([legacy], true, false)).toBe(true);
    expect(viewerRetryOnly([legacy])).toBe(true);
    const once = { ...legacy, requested_scope: { ...legacy.requested_scope, accepts_once: true } } as unknown as ApprovalRequest;
    expect(viewerBlockedOnDecision([once], true, false)).toBe(false);
    expect(viewerRetryOnly([once])).toBe(false);
  });

  it("says retry only while every blocked row waits on the rules, not when a plain admin-only row is among them", () => {
    expect(viewerRetryOnly([marked])).toBe(true);
    expect(viewerRetryOnly([marked, { id: "ap-9", kind: "credential", requested_scope: {} } as unknown as ApprovalRequest])).toBe(false);
  });

  it("is not blocked while another row on the run is decidable", () => {
    expect(viewerBlockedOnDecision([marked, { ...marked, id: "ap-3", rules_unreadable: undefined }], false, false)).toBe(false);
  });
});

describe("viewerNoDecision", () => {
  const hold = (over: Record<string, unknown> = {}) =>
    ({
      id: "h1",
      kind: "tool_call",
      requested_scope: { host: "h.example", method: "POST", path: "/p", call_sha256: "ab", hold_seconds: 90 },
      held: true,
      rules_unreadable: true,
      decidable: true,
      ...over,
    }) as unknown as ApprovalRequest;
  const once = (over: Record<string, unknown> = {}) => hold({ requested_scope: { host: "h.example", method: "POST", path: "/p", call_sha256: "ab", hold_seconds: 90, accepts_once: true }, ...over });

  it("is true for a sole legacy run-only hold under unreadable rules, whatever the verdict", () => {
    expect(viewerNoDecision([hold()])).toBe(true);
    expect(viewerNoDecision([hold({ decidable: undefined })])).toBe(true);
  });

  it("is false for a hold that takes Once, an unmarked hold, or when another hold can be decided", () => {
    expect(viewerNoDecision([once()])).toBe(false);
    expect(viewerNoDecision([hold({ rules_unreadable: undefined })])).toBe(false);
    expect(viewerNoDecision([hold(), once({ id: "h2" })])).toBe(false);
  });
});
