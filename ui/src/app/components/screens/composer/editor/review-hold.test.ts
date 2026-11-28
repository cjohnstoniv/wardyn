/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Whether the saved body sets a field the server clamped. The server names the field by its policy key: a run's body is
// its policy, and a template's is its document's intent.inline_policy, so only that is searched.
import { describe, expect, it } from "vitest";
import { draftSets, heldEntries } from "./review-hold";

const TEMPLATE = {
  scope: "group",
  name: "Frontend",
  document: { kind: "RunTemplate", intent: { inline_policy: { first_use_approval: "wait_for_review" }, resources: { cpu: "2" }, grants: [{ kind: "git_pat", host: "github.com" }] } },
};

describe("draftSets", () => {
  it("finds a field in a template's inline policy, and in a run's own body", () => {
    expect(draftSets(TEMPLATE, "first_use_approval")).toBe(true);
    expect(draftSets({ first_use_approval: "wait_for_review" }, "first_use_approval")).toBe(true);
  });

  it("does not take a template's own fields, or its intent's, for the policy's", () => {
    // The intent's resources is the run's size request; the server's default fills inline_policy.resources.
    expect(draftSets(TEMPLATE, "resources")).toBe(false);
    expect(draftSets(TEMPLATE, "name")).toBe(false);
    expect(draftSets(TEMPLATE, "host")).toBe(false);
    expect(draftSets({ document: { intent: {} } }, "first_use_approval")).toBe(false);
  });

  it("does not find a field nothing sets, or one set to nothing", () => {
    expect(draftSets(TEMPLATE, "allowed_methods")).toBe(false);
    expect(draftSets({ document: { intent: { inline_policy: { first_use_approval: null, other: undefined } } } }, "first_use_approval")).toBe(false);
    expect(draftSets(TEMPLATE, undefined)).toBe(false);
  });
});

describe("heldEntries", () => {
  const clamped = { field: "first_use_approval", code: "clamped", unit: "Payments", admin_change_approvals: 0 };
  it("holds a clamped field the template's policy sets, and lets a default through when nothing sets it", () => {
    expect(heldEntries([clamped], TEMPLATE)).toHaveLength(1);
    expect(heldEntries([clamped], { scope: "person" })).toHaveLength(0);
    expect(heldEntries([{ ...clamped, field: "resources" }], TEMPLATE)).toHaveLength(0);
  });

  it("holds a clamped entry that names no field, since nothing says it is a default", () => {
    expect(heldEntries([{ code: "clamped", admin_change_approvals: 0 }], {})).toHaveLength(1);
  });

  it("holds every other entry", () => {
    expect(heldEntries([{ field: "x", code: "invalid", admin_change_approvals: 0 }, { host: "h.example", code: "clamped", admin_change_approvals: 0 }, { field: "y", code: "new_code", admin_change_approvals: 0 }], {})).toHaveLength(3);
  });
});
