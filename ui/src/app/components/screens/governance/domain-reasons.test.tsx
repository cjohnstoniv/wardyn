/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The written reason for broad allowlist entries on a unit's editor: which entries get a box, the map a save sends,
// the entries a refusal names, and an entry saved before reasons were required.
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

const gradePolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { gradePolicy: (...a: unknown[]) => gradePolicyMock(...a) },
}));

const updateProfileMock = vi.fn();
vi.mock("../../../lib/api/governance", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/governance")>("../../../lib/api/governance");
  return { ...actual, governance: { ...actual.governance, updateProfile: (...a: unknown[]) => updateProfileMock(...a) } };
});

const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));

import { HttpError } from "../../../lib/api/core";
import type { GovernanceUnit } from "../../../lib/api/governance";
import { GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { baseStatus } from "../../../lib/test-fixtures";
import { aheadByHours } from "../../../lib/test-clock";
import { DOMAIN_REASONS as C } from "../../wardyn/copy/domain-reasons";
import { looksBroad, reasonsToSend, refusedEntries } from "./domain-reasons";
import { ProfileEditor } from "./profile-editor";

const PAYMENTS: GovernanceUnit = {
  id: "u1",
  name: "Payments",
  ceiling: { allowed_domains: ["api.example.com", "*.pkgs.example.org", "*.legacy.example.net"], first_use_approval: "deny_with_review", min_confinement_class: "CC2" },
  limits: {},
  domain_reasons: { "*.pkgs.example.org": "Builds pull release assets from every mirror under this name." },
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
};

function renderEditor(profile: GovernanceUnit = PAYMENTS) {
  render(<ProfileEditor profile={profile} disabled={false} onCancel={vi.fn()} onSaved={vi.fn()} onSubmitted={vi.fn()} />);
}

describe("looksBroad, reasonsToSend and refusedEntries", () => {
  it("tells wildcards and the built-in shared hosts from single hosts", () => {
    expect(looksBroad("*.example.com")).toBe(true);
    expect(looksBroad("s3.amazonaws.com:443")).toBe(true);
    expect(looksBroad("bucket.s3.amazonaws.com")).toBe(true);
    expect(looksBroad("api.example.com")).toBe(false);
    expect(looksBroad("nots3.amazonaws.com")).toBe(false);
  });

  it("sends the trimmed reasons of listed entries only", () => {
    expect(reasonsToSend(["*.a.example", "b.example"], { "*.a.example": "  why  ", "b.example": " ", "gone.example": "x" })).toEqual({
      "*.a.example": "why",
    });
  });

  it("reads the entries of a domain_reason_required refusal and nothing from another error", () => {
    const e = new HttpError(400, "these allowlist entries need a written reason (a wildcard or shared host): *.a.example, s3.amazonaws.com", "domain_reason_required");
    expect(refusedEntries(e)).toEqual(["*.a.example", "s3.amazonaws.com"]);
    expect(refusedEntries(new HttpError(400, "x: y", "governance_unit_invalid"))).toEqual([]);
    expect(refusedEntries(new Error("a: b"))).toEqual([]);
  });
});

describe("ProfileEditor — reasons for broad entries", () => {
  beforeEach(() => {
    updateProfileMock.mockReset();
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("shows a box for each broad entry, none for a single host, and marks the one saved without a reason", () => {
    renderEditor();
    const section = screen.getByTestId("governance-domain-reasons");
    expect(section).toHaveTextContent(C.TITLE);
    expect(screen.getByLabelText("*.pkgs.example.org")).toHaveValue(PAYMENTS.domain_reasons!["*.pkgs.example.org"]);
    expect(screen.getByLabelText("*.legacy.example.net")).toHaveValue("");
    expect(screen.queryByLabelText("api.example.com")).toBeNull();
    expect(section).toHaveTextContent(C.NO_REASON);
    expect(section).toHaveTextContent(C.LEGACY_HINT);
  });

  it("sends the whole map on save, with the new reason trimmed", async () => {
    updateProfileMock.mockResolvedValue({ profile: PAYMENTS, warnings: [] });
    renderEditor();
    await userEvent.type(screen.getByLabelText("*.legacy.example.net"), " Old vendor mirrors. ");
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(updateProfileMock).toHaveBeenCalledWith(
      PAYMENTS.id,
      expect.objectContaining({
        domain_reasons: {
          "*.pkgs.example.org": PAYMENTS.domain_reasons!["*.pkgs.example.org"],
          "*.legacy.example.net": "Old vendor mirrors.",
        },
      }),
    );
  });

  it("sends no map for a unit with no reasons and no broad entry given one", async () => {
    const plain: GovernanceUnit = { ...PAYMENTS, ceiling: { ...PAYMENTS.ceiling, allowed_domains: ["api.example.com"] }, domain_reasons: undefined };
    updateProfileMock.mockResolvedValue({ profile: plain, warnings: [] });
    renderEditor(plain);
    expect(screen.queryByTestId("governance-domain-reasons")).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(updateProfileMock.mock.calls[0][1]).not.toHaveProperty("domain_reasons");
  });

  it("names the entries a refusal says need a reason, a deployment's shared host among them", async () => {
    const shared: GovernanceUnit = { ...PAYMENTS, ceiling: { ...PAYMENTS.ceiling, allowed_domains: ["files.corp.example"] }, domain_reasons: undefined };
    updateProfileMock.mockRejectedValue(
      new HttpError(400, "these allowlist entries need a written reason (a wildcard or shared host): files.corp.example", "domain_reason_required"),
    );
    renderEditor(shared);
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    const alert = await screen.findByText(C.REQUIRED_TITLE);
    expect(alert.closest("[role=alert]")).toHaveTextContent("files.corp.example");
    expect(screen.getByLabelText("files.corp.example")).toHaveValue("");
  });
});
