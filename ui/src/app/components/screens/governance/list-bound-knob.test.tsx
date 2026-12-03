/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A unit's knob a list source keeps (governance mock States 24 and 26): it renders read-only with its source and
// revision, a failing source says the last list stays in force and never shows the failure's class, and an unkept
// knob is edited as before.
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import userEvent from "@testing-library/user-event";

vi.mock("../../../lib/api/runs", () => ({
  runs: { gradePolicy: vi.fn().mockResolvedValue({ overall_risk: "medium", risk_assessment: [] }) },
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

import type { GovernanceUnit, ListBinding } from "../../../lib/api/governance";
import { runs } from "../../../lib/api/runs";
import { GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { setField } from "../../../../test/set-field";
import { baseStatus } from "../../../lib/test-fixtures";
import { aheadByHours } from "../../../lib/test-clock";
import { mediumDate, shortTime } from "../../../lib/format";
import { LIST_SOURCE as C } from "../../wardyn/copy/list-sources";
import { listBindingLines } from "./list-bound-knob";
import { ProfileEditor } from "./profile-editor";

// Today at local noon plus `hours`: a clock-relative instant that keeps the fetch and the failure on one local day
// (and a later one on another), whatever time the test runs.
const noonPlus = (hours: number) => {
  const d = new Date();
  d.setHours(12, 0, 0, 0);
  return new Date(d.getTime() + hours * 3_600_000).toISOString();
};
const FETCHED = noonPlus(-2);
const KEPT: ListBinding = { knob: "allowed_domains", source: "corp-allow", revision: "sha256:9f3a1c07d2be55aa0123456789abcdef0123456789abcdef0123456789abcdef", fetched_at: FETCHED };
const FAILING: ListBinding = { ...KEPT, failing_since: noonPlus(0) };

const BASE: GovernanceUnit = {
  id: "pb",
  name: "Baseline",
  ceiling: { allowed_domains: ["*"], first_use_approval: "deny_with_review", min_confinement_class: "CC2" },
  limits: {},
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
};

const unit = (bindings: ListBinding[]): GovernanceUnit => ({
  ...BASE,
  id: "u1",
  name: "Payments",
  parent_id: "pb",
  overlay: { allowed_domains: ["api.example.com", "pkgs.example.org"] },
  list_bindings: bindings,
});

function renderEditor(profile: GovernanceUnit) {
  render(<ProfileEditor profile={profile} profiles={[BASE, profile]} disabled={false} onCancel={vi.fn()} onSaved={vi.fn()} onSubmitted={vi.fn()} />);
}

beforeEach(() => {
  vi.mocked(runs.gradePolicy).mockClear();
  getSetupStatusMock.mockReset().mockResolvedValue(baseStatus());
  updateProfileMock.mockReset();
});

describe("listBindingLines", () => {
  it("reads the source, the update time in the reader's locale and a 12-character revision", () => {
    const l = listBindingLines(KEPT);
    expect(l.kept).toBe(C.KEPT("corp-allow"));
    expect(l.updated).toBe(C.UPDATED(C.WHEN(mediumDate(FETCHED), shortTime(FETCHED)), "9f3a1c07d2be"));
    expect(l.updated).not.toContain("sha256");
    expect(l.failed).toBeUndefined();
  });

  it("names the failure's day only when it is not the list's own", () => {
    const from = C.AT(shortTime(FETCHED), mediumDate(FETCHED));
    expect(listBindingLines(FAILING).failed).toBe(C.FAILED("corp-allow", shortTime(FAILING.failing_since!), from));
    const later = noonPlus(72);
    expect(listBindingLines({ ...KEPT, failing_since: later }).failed).toBe(C.FAILED("corp-allow", C.AT(shortTime(later), mediumDate(later)), from));
  });
});

describe("ProfileEditor with a kept knob", () => {
  it("renders a kept knob read-only, with its source and revision, and no switch to narrow it", async () => {
    renderEditor(unit([KEPT]));
    const row = await screen.findByTestId("governance-overlay-allowed_domains");
    expect(row).toHaveTextContent("api.example.com");
    expect(row).toHaveTextContent(C.KEPT("corp-allow"));
    expect(row).toHaveTextContent("(revision 9f3a1c07d2be)");
    expect(within(row).queryByRole("switch")).toBeNull();
    expect(row.querySelector("input, textarea")).toBeNull();
    expect(within(row).queryByTestId("list-bound-failed")).toBeNull();
  });

  it("a failing source says the last list is still in force, in plain words with no class", async () => {
    renderEditor(unit([FAILING]));
    const failed = await screen.findByTestId("list-bound-failed");
    expect(failed.textContent).toBe(listBindingLines(FAILING).failed);
    expect(failed.textContent).not.toMatch(/fetch_failed|_/);
  });

  it("control: an unkept knob keeps its switch and can be narrowed as before", async () => {
    renderEditor(unit([KEPT]));
    const row = await screen.findByTestId("governance-overlay-denied_domains");
    const toggle = within(row).getByRole("switch", { name: `denied_domains ${GOV.OVERLAY_NARROW}` });
    expect(toggle).toBeEnabled();
    expect(within(row).queryByTestId("list-bound-note")).toBeNull();
  });
});

describe("a standalone unit with a kept knob", () => {
  const standalone: GovernanceUnit = { ...BASE, id: "u2", name: "Solo", parent_id: undefined, list_bindings: [KEPT] };

  async function openSource() {
    renderEditor(standalone);
    await screen.findByTestId("governance-ceiling-allowed_domains-kept");
    fireEvent.click(await screen.findByRole("button", { name: "Edit policy" }));
    return (await screen.findAllByRole("textbox")).find((t) => t.id === "policy-spec-policies") as HTMLElement;
  }

  it("names the kept knob and says the other is edited here, in the mock's words", async () => {
    renderEditor(standalone);
    const kept = await screen.findByTestId("governance-ceiling-allowed_domains-kept");
    expect(within(kept).getByText("Allowed hosts")).toBeInTheDocument();
    expect(within(kept).queryByText("allowed_domains")).toBeNull();
    const other = screen.getByTestId("governance-ceiling-denied_domains-not-kept");
    expect(within(other).getByText("Denied hosts")).toBeInTheDocument();
    expect(within(other).getByText("Not kept from a list: edited here as before.")).toBeInTheDocument();
    expect(screen.queryByTestId("governance-ceiling-allowed_domains-not-kept")).toBeNull();
  });

  it("shows each field's entries between its label and its note, as the mock does", async () => {
    renderEditor({ ...standalone, ceiling: { ...standalone.ceiling, denied_domains: ["tracker.example.net", "ads.example.net"] } });
    const other = await screen.findByTestId("governance-ceiling-denied_domains-not-kept");
    expect(within(other).getByTestId("governance-ceiling-denied_domains-entries")).toHaveTextContent("tracker.example.net, ads.example.net");
    const kids = Array.from(other.children).map((e) => e.textContent);
    expect(kids).toEqual(["Denied hosts", "tracker.example.net, ads.example.net", C.NOT_KEPT]);
    expect(within(screen.getByTestId("governance-ceiling-allowed_domains-kept")).getByText("*")).toBeInTheDocument();
  });

  it("leaves the kept knob out of the editable source and keeps the other fields", async () => {
    const source = await openSource();
    const text = (source as HTMLTextAreaElement).value;
    expect(text).not.toContain("allowed_domains");
    expect(text).toContain("first_use_approval");
  });

  it("holds Insert for the kept knob and a template does not bring it back", async () => {
    const source = await openSource();
    const insert = screen.getByRole("button", { name: "Insert allowed_domains" });
    expect(insert).toBeDisabled();
    expect(insert).toHaveAttribute("title", C.KEPT("corp-allow"));
    expect(screen.getByRole("button", { name: "Insert denied_domains" })).toBeEnabled();
    fireEvent.click(insert);
    expect((source as HTMLTextAreaElement).value).not.toContain("allowed_domains");

    await userEvent.click(screen.getByTestId("policy-template-menu"));
    await userEvent.click(await screen.findByTestId("policy-template-model-provider"));
    const text = (source as HTMLTextAreaElement).value;
    expect(text).not.toContain("allowed_domains");
    expect(text).toContain("denied_domains");
  });

  it("saves the stored list for the kept knob even when the source is given another", async () => {
    updateProfileMock.mockResolvedValue({ profile: standalone, warnings: [] });
    const source = await openSource();
    setField(source, "allowed_domains: [evil.example.net]\nfirst_use_approval: deny_with_review\nmin_confinement_class: CC2\n");
    fireEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalled());
    expect(updateProfileMock.mock.calls[0][1].ceiling.allowed_domains).toEqual(["*"]);
  });

  it("grades the stored list for the kept knob, not the one typed", async () => {
    const source = await openSource();
    setField(source, "allowed_domains: [evil.example.net]\nfirst_use_approval: deny_with_review\nmin_confinement_class: CC2\n");
    const grade = vi.mocked(runs.gradePolicy);
    // The initial editor omits the kept list, so the stored one is graded from the start; the typed one never is.
    await waitFor(() => expect(grade).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 700));
    const graded = grade.mock.calls.map((c) => (c[0] as { allowed_domains?: string[] }).allowed_domains);
    expect(graded.length).toBeGreaterThan(0);
    expect(graded).not.toContainEqual(["evil.example.net"]);
    expect(graded[graded.length - 1]).toEqual(["*"]);
  });
});

describe("the list source copy", () => {
  it("is the governance mock's text, byte for byte", () => {
    expect(C.KNOB.allowed_domains).toBe("Allowed hosts");
    expect(C.KNOB.denied_domains).toBe("Denied hosts");
    expect(C.NOT_KEPT).toBe("Not kept from a list: edited here as before.");
    expect(C.KEPT("corp-allow")).toBe("Kept from the list corp-allow. Change the list, not this field.");
    expect(C.UPDATED("29 Nov 2026, 14:05", "9f3a1c07d2be")).toBe("Last updated 29 Nov 2026, 14:05 (revision 9f3a1c07d2be)");
  });
});
