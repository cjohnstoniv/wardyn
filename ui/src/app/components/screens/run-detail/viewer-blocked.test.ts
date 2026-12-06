/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import type { ApprovalRequest } from "../../../lib/types";
import { viewerBlockedOnDecision } from "./viewer-blocked";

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

  it("is not blocked while another row on the run is decidable", () => {
    expect(viewerBlockedOnDecision([marked, { ...marked, id: "ap-3", rules_unreadable: undefined }], false, false)).toBe(false);
  });
});
