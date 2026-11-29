/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The written reason for broad allowlist entries on a unit's editor: which entries get a box, the map a save sends,
// the entries a refusal names, and an entry saved before reasons were required.
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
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

import { setField } from "../../../../test/set-field";
import { HttpError } from "../../../lib/api/core";
import type { GovernanceUnit } from "../../../lib/api/governance";
import { GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { baseStatus } from "../../../lib/test-fixtures";
import { aheadByHours } from "../../../lib/test-clock";
import { DOMAIN_REASONS as C } from "../../wardyn/copy/domain-reasons";
import { hasReason, looksBroad, reasonsToSend, refusedEntries } from "./domain-reasons";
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
  it("is a wildcard or a built-in shared host exactly, as the server's rule is", () => {
    expect(looksBroad("*.example.com")).toBe(true);
    expect(looksBroad("*.example.com:8443")).toBe(true);
    expect(looksBroad("s3.amazonaws.com:443")).toBe(true);
    expect(looksBroad(" S3.AMAZONAWS.COM.")).toBe(true);
    // The server trims every trailing dot, takes a valid port off, and trims the host's dots again.
    expect(looksBroad("s3.amazonaws.com:443.")).toBe(true);
    expect(looksBroad("s3.amazonaws.com..")).toBe(true);
    expect(looksBroad("s3.amazonaws.com.:443")).toBe(true);
    expect(looksBroad("*.example.com.:443.")).toBe(true);
    // strconv.Atoi reads a sign, and net.SplitHostPort takes the brackets off any host.
    expect(looksBroad("s3.amazonaws.com:+443")).toBe(true);
    expect(looksBroad("[s3.amazonaws.com]:443")).toBe(true);
    expect(looksBroad("[*.example.com]:443")).toBe(true);
    // A negative port is out of range, and brackets with no port are no split: both stay attached.
    expect(looksBroad("s3.amazonaws.com:-443")).toBe(false);
    expect(looksBroad("[s3.amazonaws.com]")).toBe(false);
    // An invalid port stays attached, so the entry is an exact host that is not shared.
    expect(looksBroad("s3.amazonaws.com:0")).toBe(false);
    expect(looksBroad("s3.amazonaws.com:65536")).toBe(false);
    expect(looksBroad("bucket.s3.amazonaws.com")).toBe(false);
    expect(looksBroad("api.example.com")).toBe(false);
    expect(looksBroad("nots3.amazonaws.com")).toBe(false);
  });

  it("sends the trimmed reasons of listed entries only", () => {
    expect(reasonsToSend(["*.a.example", "b.example"], { "*.a.example": "  why  ", "b.example": " ", "gone.example": "x" })).toEqual({
      "*.a.example": "why",
    });
  });

  it("reads an entry named like an Object.prototype member by its own key only", () => {
    expect(reasonsToSend(["constructor", "toString"], {})).toEqual({});
    const own: Record<string, string> = JSON.parse('{"constructor":" own ","__proto__":"proto"}');
    const sent = reasonsToSend(["constructor", "__proto__"], own);
    expect(Object.keys(sent).sort()).toEqual(["__proto__", "constructor"]);
    expect(sent.constructor).toBe("own");
    expect(JSON.stringify(sent)).toBe('{"constructor":"own","__proto__":"proto"}');
    expect(hasReason({}, "constructor")).toBe(false);
  });

  it("reads the entries of a domain_reason_required refusal and nothing from another error", () => {
    const e = new HttpError(400, "these allowlist entries need a written reason (a wildcard or shared host): *.a.example, s3.amazonaws.com", "domain_reason_required");
    expect(refusedEntries(e)).toEqual(["*.a.example", "s3.amazonaws.com"]);
    expect(refusedEntries(new HttpError(400, "x: y", "governance_unit_invalid"))).toEqual([]);
    expect(refusedEntries(new Error("a: b"))).toEqual([]);
  });
});

describe("ProfileEditor — the allowlist with its reasons (mock State 22)", () => {
  beforeEach(() => {
    updateProfileMock.mockReset();
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("titles a new unit's section without a separator until the unit has a name", () => {
    render(<ProfileEditor profile={null} disabled={false} onCancel={vi.fn()} onSaved={vi.fn()} onSubmitted={vi.fn()} />);
    const title = () => within(screen.getByTestId("governance-domain-reasons")).getByRole("heading", { level: 4 }).textContent;
    expect(title()).toBe("Allowed hosts");
    fireEvent.change(screen.getByLabelText(GOV.FIELD_NAME), { target: { value: "Payments" } });
    expect(title()).toBe(C.TITLE("Payments"));
  });

  it("lists every entry: a single host needs none, a broad one has its box, one saved without a reason says so", () => {
    renderEditor();
    const section = screen.getByTestId("governance-domain-reasons");
    expect(section).toHaveTextContent(C.TITLE("Payments"));
    expect(section).toHaveTextContent(C.LEAD);
    const rows = within(section).getAllByTestId("domain-reason-row");
    expect(rows.map((r) => r.querySelector("label")!.textContent)).toEqual(["api.example.com", "*.pkgs.example.org", "*.legacy.example.net"]);
    expect(rows[0]).toHaveTextContent(C.SINGLE_HOST);
    expect(within(rows[1]).getByRole("textbox")).toHaveValue(PAYMENTS.domain_reasons!["*.pkgs.example.org"]);
    expect(rows[1]).toHaveTextContent(C.REASON_HINT);
    expect(within(rows[2]).getByRole("button", { name: "*.legacy.example.net" })).toHaveTextContent(C.NO_REASON);
    expect(rows[2]).toHaveTextContent(C.LEGACY_HINT);
  });

  it("opens a legacy entry's box on a click and sends the whole map on save, the new reason trimmed", async () => {
    updateProfileMock.mockResolvedValue({ profile: PAYMENTS, warnings: [] });
    renderEditor();
    fireEvent.click(screen.getByRole("button", { name: "*.legacy.example.net" }));
    setField(screen.getByLabelText("*.legacy.example.net"), " Old vendor mirrors. ");
    fireEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalled());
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

  it("sends no map for a unit with no reasons and none given", async () => {
    const plain: GovernanceUnit = { ...PAYMENTS, ceiling: { ...PAYMENTS.ceiling, allowed_domains: ["api.example.com"] }, domain_reasons: undefined };
    updateProfileMock.mockResolvedValue({ profile: plain, warnings: [] });
    renderEditor(plain);
    expect(screen.getByTestId("governance-domain-reasons")).toHaveTextContent(C.SINGLE_HOST);
    fireEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalled());
    expect(updateProfileMock.mock.calls[0][1]).not.toHaveProperty("domain_reasons");
  });

  it("puts the refusal under each entry it names, a deployment's shared host among them", async () => {
    const shared: GovernanceUnit = { ...PAYMENTS, ceiling: { ...PAYMENTS.ceiling, allowed_domains: ["files.corp.example"] }, domain_reasons: undefined };
    updateProfileMock.mockRejectedValue(
      new HttpError(400, "these allowlist entries need a written reason (a wildcard or shared host): files.corp.example", "domain_reason_required"),
    );
    renderEditor(shared);
    expect(screen.getByTestId("governance-domain-reasons")).toHaveTextContent(C.SINGLE_HOST);
    fireEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    const row = (await screen.findByText(C.REQUIRED_TITLE)).closest("[data-testid=domain-reason-row]") as HTMLElement;
    expect(row).toHaveTextContent(C.REQUIRED_LINE("files.corp.example"));
    expect(within(row).getByLabelText("files.corp.example")).toHaveValue("");
    expect(within(row).getByLabelText("files.corp.example")).toHaveAttribute("placeholder", C.PLACEHOLDER_UNIT);
  });
});
