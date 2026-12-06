/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import type { ApprovalRequest } from "./types";
import { HttpError } from "./api/core";
import { afterScopeRefusal, sendBlocked } from "./rules-unreadable";
import { RULES_UNREADABLE } from "../components/wardyn/copy/approvals";

const above = new HttpError(403, "above the rule", "decision_scope_above_rule");
const egress = (over: Partial<ApprovalRequest> = {}) => ({ id: "a1", kind: "egress_domain", state: "PENDING", requested_scope: { host: "x.example" }, ...over }) as ApprovalRequest;
const host = (accepts: boolean, over: Partial<ApprovalRequest> = {}) =>
  ({ id: "a1", kind: "tool_call", state: "PENDING", requested_scope: { host: "h.example", method: "POST", path: "/p", call_sha256: "ab", hold_seconds: 90, ...(accepts ? { accepts_once: true } : {}) }, held: true, ...over }) as ApprovalRequest;

describe("afterScopeRefusal", () => {
  it("uses the Once words when the landed row is marked", async () => {
    expect(await afterScopeRefusal(above, "a1", async () => [egress({ rules_unreadable: true, decidable: true })])).toBe(RULES_UNREADABLE.AFTER_REFUSAL);
  });

  it("keeps the server's reason when the read failed or was dropped", async () => {
    expect(await afterScopeRefusal(above, "a1", async () => null)).toBeNull();
    expect(await afterScopeRefusal(above, "a1", () => Promise.reject(new Error("503")))).toBeNull();
  });

  it("keeps the server's reason when the marked row has no server yes for this viewer", async () => {
    expect(await afterScopeRefusal(above, "a1", async () => [egress({ rules_unreadable: true })])).toBeNull();
    expect(await afterScopeRefusal(above, "a1", async () => [egress({ rules_unreadable: true, decidable: false })])).toBeNull();
  });

  it("keeps the server's reason when the landed row is not marked", async () => {
    expect(await afterScopeRefusal(above, "a1", async () => [egress({ decidable: true })])).toBeNull();
  });

  it("gives the Once advice only to a hold that accepts once", async () => {
    expect(await afterScopeRefusal(above, "a1", async () => [host(true, { rules_unreadable: true, decidable: true })])).toBe(RULES_UNREADABLE.AFTER_REFUSAL);
    expect(await afterScopeRefusal(above, "a1", async () => [host(false, { rules_unreadable: true, decidable: true })])).toBeNull();
  });
});

describe("sendBlocked", () => {
  it("leaves a request not listed yet to the server", () => {
    expect(sendBlocked(undefined, "run")).toBe(false);
  });

  it("blocks a marked row with no server yes, a security caller's included", () => {
    expect(sendBlocked(egress({ rules_unreadable: true }), "once")).toBe(true);
    expect(sendBlocked(egress({ rules_unreadable: true, decidable: true }), "once")).toBe(false);
  });

  it("blocks a scope above the fresh row's cap and a run-only host hold under unreadable rules", () => {
    expect(sendBlocked(egress({ rules_unreadable: true, decidable: true }), "run")).toBe(true);
    expect(sendBlocked(egress({ max_scope: "once" }), "run")).toBe(true);
    expect(sendBlocked(host(false, { rules_unreadable: true, decidable: true }))).toBe(true);
    expect(sendBlocked(host(true, { rules_unreadable: true, decidable: true }), "once")).toBe(false);
  });
});
