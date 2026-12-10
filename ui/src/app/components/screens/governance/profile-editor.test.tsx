/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// ProfileEditor standalone (0.7.2 U2) — the three integer LimitNumberRows
// (max_concurrent_runs, MaxEphemeralDiskMiB, MaxDriveSizeMiB) that a Switch
// (LimitRow) can't carry. governance-screen.test.tsx already pins the
// boolean LimitRows and the save/cancel/error plumbing through the whole
// screen; this file mounts the editor directly so the number rows don't need
// a profiles table around them.
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

// SafetyMeter (inside PolicyPanel) debounces a POST /policies/grade — stub it
// so no test touches the network (governance-screen.test.tsx's precedent).
const gradePolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { gradePolicy: (...a: unknown[]) => gradePolicyMock(...a) },
}));

const createProfileMock = vi.fn();
const updateProfileMock = vi.fn();
vi.mock("../../../lib/api/governance", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/governance")>("../../../lib/api/governance");
  return {
    ...actual,
    governance: { ...actual.governance, createProfile: (...a: unknown[]) => createProfileMock(...a), updateProfile: (...a: unknown[]) => updateProfileMock(...a) },
  };
});

const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));

import type { GovernanceUnit } from "../../../lib/api/governance";
import { GOVERNANCE as GOV, RUBRIC, RUN_LIMITS as RL } from "../../../lib/governance-copy";
import { baseStatus } from "../../../lib/test-fixtures";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";
import { AUTONOMY_META } from "../../wardyn/autonomy-meta";
import { ProfileEditor } from "./profile-editor";
import { minimalSpec } from "../../wardyn/policy-panel";
import { specToSource } from "../../wardyn/policy-document/policy-source";
import type { SetupModelProvider } from "../../../lib/types";
import { aheadByHours } from "../../../lib/test-clock";

const GREENFIELD: GovernanceUnit = {
  id: "p1",
  name: "Greenfield contractors",
  ceiling: { allowed_domains: ["api.anthropic.com"], first_use_approval: "deny_with_review", min_confinement_class: "CC2" },
  limits: {},
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
};

function renderEditor(profile: GovernanceUnit | null = GREENFIELD) {
  const onSaved = vi.fn();
  render(<ProfileEditor profile={profile} disabled={false} onCancel={vi.fn()} onSaved={onSaved} onSubmitted={vi.fn()} />);
  return { onSaved };
}

describe("ProfileEditor — the pinned action bar and section anchors", () => {
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("counts the sections that changed, and says nothing before an edit", async () => {
    renderEditor();
    expect(screen.getByTestId("form-actions-unsaved")).toBeEmptyDOMElement();

    await userEvent.type(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL), "5");
    expect(screen.getByTestId("form-actions-unsaved")).toHaveTextContent("1 unsaved change");

    await userEvent.type(screen.getByLabelText(GOV.FIELD_NAME, { exact: false }), " two");
    expect(screen.getByTestId("form-actions-unsaved")).toHaveTextContent("2 unsaved changes");
  });

  it("links to each section by an anchor that exists", () => {
    renderEditor();
    const nav = within(screen.getByTestId("section-anchors"));
    for (const label of [GOV.CEILING_TITLE, GOV.LIMITS_TITLE, GOV.CONTACT_TITLE]) {
      const href = nav.getByRole("link", { name: label }).getAttribute("href")!.slice(1);
      expect(document.getElementById(href)).not.toBeNull();
    }
  });
});

describe("ProfileEditor — the three integer LimitNumberRows", () => {
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("renders all three rows with label, hint and the leave-blank-for-unlimited wording", async () => {
    renderEditor();

    expect(screen.getByText(GOV.LIMIT_CONCURRENT_LABEL)).toBeInTheDocument();
    expect(screen.getByText(GOV.LIMIT_CONCURRENT_HINT)).toBeInTheDocument();
    expect(screen.getByText(GOV.LIMIT_EPHEMERAL_LABEL)).toBeInTheDocument();
    expect(screen.getByText(GOV.LIMIT_EPHEMERAL_HINT)).toBeInTheDocument();
    expect(screen.getByText(GOV.LIMIT_DRIVE_SIZE_LABEL)).toBeInTheDocument();
    expect(screen.getByText(GOV.LIMIT_DRIVE_SIZE_HINT)).toBeInTheDocument();

    // F4-F8 (Appendix A V8, reclassified Low copy): numberField renders 0 as
    // an EMPTY field, so "0 means…" named a value the control can't display.
    // Every hint states the same corrected zero rule — one across all three,
    // not three different sentences a reader has to reconcile.
    for (const hint of [GOV.LIMIT_CONCURRENT_HINT, GOV.LIMIT_EPHEMERAL_HINT, GOV.LIMIT_DRIVE_SIZE_HINT]) {
      expect(hint).toMatch(/leave blank for no limit/i);
    }
  });

  it("a profile with no limits renders every number row blank — 0/absent is unlimited", () => {
    renderEditor({ ...GREENFIELD, limits: {} });
    expect(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(GOV.LIMIT_EPHEMERAL_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(GOV.LIMIT_DRIVE_SIZE_LABEL)).toHaveValue(null);
  });

  it("a saved limit shows in its own row, and editing writes the field on save", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: { max_concurrent_runs: 5 } });

    expect(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL)).toHaveValue(5);

    const ephemeral = screen.getByLabelText(GOV.LIMIT_EPHEMERAL_LABEL);
    await userEvent.clear(ephemeral);
    await userEvent.type(ephemeral, "4096");
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));

    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({ limits: { max_concurrent_runs: 5, max_ephemeral_disk_mib: 4096 } }),
    );
  });

  it("a model budget is set in its two rows and written on save, and a stored one shows", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: { max_run_model_requests_per_minute: 30 } });

    expect(screen.getByText(GOV.LIMIT_MODEL_TOKENS_HINT)).toBeInTheDocument();
    expect(screen.getByLabelText(GOV.LIMIT_MODEL_RPM_LABEL)).toHaveValue(30);
    expect(screen.getByLabelText(GOV.LIMIT_MODEL_TOKENS_LABEL)).toHaveValue(null);

    await userEvent.type(screen.getByLabelText(GOV.LIMIT_MODEL_TOKENS_LABEL), "50000");
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));

    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({ limits: { max_run_model_requests_per_minute: 30, max_run_model_tokens: 50000 } }),
    );
  });

  it("is read-only while the save is in flight, so an edit made then does not vanish with the editor", async () => {
    updateProfileMock.mockReturnValue(new Promise(() => {}));
    renderEditor();
    await userEvent.type(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL), "5");
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(updateProfileMock).toHaveBeenCalled();
    expect(document.getElementById("governance-profile-name")).toBeDisabled();
    expect(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL)).toBeDisabled();
    expect(screen.getByLabelText(GOV.LIMIT_EPHEMERAL_LABEL)).toBeDisabled();
  });

  it("keeps the ceiling policy read-only while the save is in flight, open or not", async () => {
    updateProfileMock.mockReturnValue(new Promise(() => {}));
    renderEditor();
    await userEvent.type(screen.getByLabelText(GOV.LIMIT_CONCURRENT_LABEL), "5");
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(updateProfileMock).toHaveBeenCalled();
    expect(screen.getByLabelText(/^Spec \(YAML\)/)).toBeDisabled();
    expect(screen.getByRole("button", { name: "Done editing" })).toBeDisabled();
  });

  it("shows the Docker uncapped warning under the ephemeral row only, and only for `none`", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ runner: { driver: "docker", confinement_classes: ["CC1"], ephemeral_disk_enforcement: "none" } }));
    renderEditor();

    const warning = await screen.findByText(PROVIDERS.DOCKER_UNCAPPED_WARN);
    expect(warning).toBeInTheDocument();

    // It sits under the ephemeral row, not the concurrent or drive-size rows.
    expect(within(screen.getByTestId("governance-limit-ephemeral")).getByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).toBeInTheDocument();
    expect(within(screen.getByTestId("governance-limit-concurrent")).queryByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).not.toBeInTheDocument();
    expect(within(screen.getByTestId("governance-limit-drive-size")).queryByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).not.toBeInTheDocument();
  });

  it("shows no Docker warning when the driver can enforce (filesystem)", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ runner: { driver: "docker", confinement_classes: ["CC1"], ephemeral_disk_enforcement: "filesystem" } }));
    renderEditor();

    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalled());
    expect(screen.queryByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).not.toBeInTheDocument();
  });

  it("shows no Docker warning on Kubernetes (eviction) — the pod binds the size", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ runner: { driver: "kubernetes", confinement_classes: ["CC2"], ephemeral_disk_enforcement: "eviction" } }));
    renderEditor();

    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalled());
    expect(screen.queryByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).not.toBeInTheDocument();
  });

  it("shows no Docker warning when the daemon reports no enforcement word at all", async () => {
    getSetupStatusMock.mockResolvedValue(baseStatus({ runner: { driver: "docker", confinement_classes: ["CC1"] } }));
    renderEditor();

    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalled());
    expect(screen.queryByText(PROVIDERS.DOCKER_UNCAPPED_WARN)).not.toBeInTheDocument();
  });
});

// RL-14 (0.8, #579) — the seven run-limit rows (long-holds-design.md rev 4
// §2.2). Five carry a duration (seconds on the wire, days/hours/minutes in
// the control) and two are switches sharing LimitRow with the doors above.
describe("ProfileEditor — the seven run-limit rows", () => {
  const unitPicker = (label: string) => screen.getByRole("combobox", { name: RL.UNIT_PICKER_LABEL(label) });

  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  // #1486: the duration row's real control is an <Input> inside a flex div, so
  // Field's cloned aria-describedby landed on the div, not the input.
  it("a duration row's input is described by its hint", () => {
    renderEditor();
    expect(within(screen.getByTestId("governance-limit-max-end")).getByRole("spinbutton")).toHaveAccessibleDescription(
      RL.MAX_END_HINT,
    );
  });

  it("renders every label and hint", () => {
    renderEditor();

    expect(screen.getByText(RL.SECTION_TITLE)).toBeInTheDocument();
    expect(screen.getByText(RL.MAX_END_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.MAX_END_HINT)).toBeInTheDocument();
    expect(screen.getByText(RL.DEFAULT_END_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.ALLOW_NO_END_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.ALLOW_NO_END_HINT)).toBeInTheDocument();
    expect(screen.getByText(RL.MAX_WAIT_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.MAX_WAIT_HINT)).toBeInTheDocument();
    expect(screen.getByText(RL.DEFAULT_WAIT_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.USER_CHANGES_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.USER_CHANGES_HINT)).toBeInTheDocument();
    expect(screen.getByText(RL.PAUSE_IDLE_LABEL)).toBeInTheDocument();
    expect(screen.getByText(RL.PAUSE_IDLE_HINT)).toBeInTheDocument();
  });

  it("a profile with no run limits renders every duration row blank and every switch off", () => {
    renderEditor({ ...GREENFIELD, limits: {} });

    expect(screen.getByLabelText(RL.MAX_END_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(RL.DEFAULT_END_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(RL.MAX_WAIT_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(RL.DEFAULT_WAIT_LABEL)).toHaveValue(null);
    expect(screen.getByLabelText(RL.PAUSE_IDLE_LABEL)).toHaveValue(null);
    expect(screen.getByRole("switch", { name: RL.ALLOW_NO_END_LABEL })).not.toBeChecked();
    expect(screen.getByRole("switch", { name: RL.USER_CHANGES_LABEL })).not.toBeChecked();
  });

  it("a saved run limit shows converted to its display unit — days, hours, minutes", () => {
    renderEditor({
      ...GREENFIELD,
      limits: {
        max_end_ahead_sec: 30 * 86400,
        default_end_sec: 86400,
        max_wait_sec: 8 * 3600,
        default_wait_sec: 4 * 3600,
        pause_idle_after_sec: 30 * 60,
        allow_no_end: true,
        user_changes_limits: true,
      },
    });

    expect(screen.getByLabelText(RL.MAX_END_LABEL)).toHaveValue(30);
    expect(screen.getByLabelText(RL.DEFAULT_END_LABEL)).toHaveValue(1);
    expect(screen.getByLabelText(RL.MAX_WAIT_LABEL)).toHaveValue(8);
    expect(screen.getByLabelText(RL.DEFAULT_WAIT_LABEL)).toHaveValue(4);
    expect(screen.getByLabelText(RL.PAUSE_IDLE_LABEL)).toHaveValue(30);
    expect(unitPicker(RL.MAX_END_LABEL)).toHaveTextContent("days");
    expect(unitPicker(RL.DEFAULT_END_LABEL)).toHaveTextContent("days");
    expect(unitPicker(RL.MAX_WAIT_LABEL)).toHaveTextContent("hours");
    expect(unitPicker(RL.DEFAULT_WAIT_LABEL)).toHaveTextContent("hours");
    expect(unitPicker(RL.PAUSE_IDLE_LABEL)).toHaveTextContent("minutes");
    expect(screen.getByRole("switch", { name: RL.ALLOW_NO_END_LABEL })).toBeChecked();
    expect(screen.getByRole("switch", { name: RL.USER_CHANGES_LABEL })).toBeChecked();
  });

  // The API takes any number of seconds, so a stored value need not be a
  // whole number of the row's unit. Rounding it to that unit showed 1800s as
  // "1 hours" and 1200s as blank ("deployment ceiling") — a limit other than
  // the one stored, which a retype would then save.
  it("a stored value that is not a whole number of the row's unit shows in the largest unit it is", () => {
    renderEditor({
      ...GREENFIELD,
      limits: { max_wait_sec: 1800, default_wait_sec: 1200, pause_idle_after_sec: 20 },
    });

    expect(screen.getByLabelText(RL.MAX_WAIT_LABEL)).toHaveValue(30);
    expect(unitPicker(RL.MAX_WAIT_LABEL)).toHaveTextContent("minutes");
    expect(screen.getByLabelText(RL.DEFAULT_WAIT_LABEL)).toHaveValue(20);
    expect(unitPicker(RL.DEFAULT_WAIT_LABEL)).toHaveTextContent("minutes");
    expect(screen.getByLabelText(RL.PAUSE_IDLE_LABEL)).toHaveValue(20);
    expect(unitPicker(RL.PAUSE_IDLE_LABEL)).toHaveTextContent("seconds");
  });

  it("a sub-hour wait is entered with the unit picker, and the number typed is kept", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: {} });

    await userEvent.type(screen.getByLabelText(RL.MAX_WAIT_LABEL), "30");
    await userEvent.click(unitPicker(RL.MAX_WAIT_LABEL));
    // Seconds are offered only when a stored value needs them.
    expect(screen.queryByRole("option", { name: "seconds" })).toBeNull();
    await userEvent.click(await screen.findByRole("option", { name: "minutes" }));
    expect(screen.getByLabelText(RL.MAX_WAIT_LABEL)).toHaveValue(30);
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));

    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({ limits: { max_wait_sec: 30 * 60 } }),
    );
  });

  it("editing a duration row converts back to seconds on save, alongside the switches", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: {} });

    const maxEnd = screen.getByLabelText(RL.MAX_END_LABEL);
    await userEvent.clear(maxEnd);
    await userEvent.type(maxEnd, "14");
    await userEvent.click(screen.getByRole("switch", { name: RL.USER_CHANGES_LABEL }));
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));

    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({ limits: { max_end_ahead_sec: 14 * 86400, user_changes_limits: true } }),
    );
  });
});

// #93/#96 — the rubric round-trips through the editor: a saved row shows its
// level, and editing a DIFFERENT row on save carries both, so the write is a
// merge onto the loaded rubric rather than a fresh object with everything but
// the one field just touched dropped.
describe("ProfileEditor — the autonomy rubric round-trips", () => {
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("shows a saved row's level and writes an edited row's on save, alongside it", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: { autonomy_rubric: { secrets_powerful: "L1" } } });

    expect(screen.getByText(RUBRIC.HEADING)).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: `${RUBRIC.ROWS.secrets_powerful[0]} caps autonomy at` })).toHaveTextContent(
      AUTONOMY_META.L1.label,
    );
    // An untouched row reads "No cap" — the wire's absent field, not L0.
    expect(screen.getByRole("combobox", { name: `${RUBRIC.ROWS.confinement_cc1[0]} caps autonomy at` })).toHaveTextContent(RUBRIC.NOCAP);

    await userEvent.click(screen.getByRole("combobox", { name: `${RUBRIC.ROWS.confinement_cc1[0]} caps autonomy at` }));
    await userEvent.click(await screen.findByRole("option", { name: AUTONOMY_META.L2.label }));
    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));

    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({
        limits: expect.objectContaining({
          autonomy_rubric: expect.objectContaining({ secrets_powerful: "L1", confinement_cc1: "L2" }),
        }),
      }),
    );
  });

  it("a profile with no rubric at all leaves every row at No cap and saves no autonomy_rubric untouched", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor({ ...GREENFIELD, limits: {} });

    expect(screen.getByRole("combobox", { name: `${RUBRIC.ROWS.egress_open[0]} caps autonomy at` })).toHaveTextContent(RUBRIC.NOCAP);
    expect(screen.getByText(RUBRIC.EMPTY_NOTE)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    const call = updateProfileMock.mock.calls[0][1];
    expect(call.limits.autonomy_rubric).toBeUndefined();
  });
});

// #1200 §3a — "Allowed barriers": one radio over the SAME min_confinement_class
// field the policy source authors, so the two controls can never disagree.
describe("ProfileEditor — Allowed barriers (T-7)", () => {
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
  });

  it("reads the loaded profile's floor and shows its summary sentence", () => {
    // GREENFIELD's ceiling carries min_confinement_class: "CC2".
    renderEditor();
    expect(screen.getByRole("button", { name: "Wall", pressed: true })).toBeInTheDocument();
    expect(
      screen.getByText("Wall and Vault are allowed under this profile; Fence is not."),
    ).toBeInTheDocument();
  });

  it("a new profile's starter (Minimal template) floors at Wall", () => {
    renderEditor(null);
    expect(screen.getByRole("button", { name: "Wall", pressed: true })).toBeInTheDocument();
  });

  it("picking Vault writes CC3 into the same source the editor shows, and saves it", async () => {
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
    renderEditor();

    await userEvent.click(screen.getByRole("button", { name: "Vault" }));
    expect(screen.getByRole("button", { name: "Vault", pressed: true })).toBeInTheDocument();
    expect(
      screen.getByText("Only Vault is allowed under this profile — every run is forced onto it."),
    ).toBeInTheDocument();
    // The read view says so in the console's words, and the source (YAML, behind
    // "Edit policy") carries the same write.
    expect(screen.getByText("Minimum").nextElementSibling).toHaveTextContent("Vault");
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    expect((screen.getByLabelText(/^Spec \(YAML\)/) as HTMLTextAreaElement).value).toContain(
      "min_confinement_class: CC3",
    );

    await userEvent.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(updateProfileMock).toHaveBeenCalledWith(
      GREENFIELD.id,
      expect.objectContaining({ ceiling: expect.objectContaining({ min_confinement_class: "CC3" }) }),
    );
  });

  it("disables the control while the source is unparseable, rather than silently no-oping a click", async () => {
    renderEditor();
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalled());
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    const textarea = screen.getByLabelText(/^Spec \(YAML\)/);
    fireEvent.change(textarea, { target: { value: "{ not json" } });
    expect(screen.getByRole("button", { name: "Vault" })).toBeDisabled();
  });

  // #1921: the ceiling reads first; editing is a step, and an invalid source is never saved.
  it("opens the ceiling as a read view, edits it as YAML, and returns to the button that opened it", async () => {
    renderEditor();
    expect(screen.getByRole("button", { name: "Summary", pressed: true })).toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: /^Spec/ })).toBeNull();

    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    const textarea = screen.getByLabelText(/^Spec \(YAML\)/);
    await waitFor(() => expect(textarea).toHaveFocus());
    expect(screen.getByText("Editing")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Done editing" }));
    expect(screen.queryByLabelText(/^Spec \(YAML\)/)).toBeNull();
    await waitFor(() => expect(screen.getByRole("button", { name: "Edit policy" })).toHaveFocus());
  });

  it("holds Save while the ceiling does not parse, and sends nothing", async () => {
    updateProfileMock.mockReset();
    renderEditor();
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    fireEvent.change(screen.getByLabelText(/^Spec \(YAML\)/), { target: { value: "a: [" } });
    expect(screen.getByRole("button", { name: GOV.SAVE })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Done editing" }));
    // Out of the editor the read view still says the source is not valid.
    expect(screen.getByText("The policy spec isn't valid YAML or JSON.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: GOV.SAVE })).toBeDisabled();
    expect(updateProfileMock).not.toHaveBeenCalled();
  });
});

// deny-f4 (mock packet M3 S5): the four access-request fields.
// Each case renders the whole editor (policy panel, limit and run-limit rows,
// rubric); that is about 1 s on a dev box and several times that on a loaded CI
// runner, so this block gets an explicit budget instead of the 5 s default.
describe("ProfileEditor — the Access requests section", { timeout: 20_000 }, () => {
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue(baseStatus());
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
    createProfileMock.mockReset();
    updateProfileMock.mockReset();
    updateProfileMock.mockResolvedValue({ profile: GREENFIELD, warnings: [] });
  });

  const WITH_CONTACT: GovernanceUnit = {
    ...GREENFIELD,
    contact: { owner: "Platform Security", email: "access@example.com", request_url: "https://example.com/access", request_text: "Include the run id." },
  };

  it("shows the stored contact under M3's labels", () => {
    renderEditor(WITH_CONTACT);
    expect(screen.getByRole("heading", { name: GOV.CONTACT_TITLE })).toBeInTheDocument();
    expect(screen.getByText(GOV.CONTACT_LEAD)).toBeInTheDocument();
    expect(screen.getByLabelText(GOV.CONTACT_OWNER)).toHaveValue("Platform Security");
    expect(screen.getByLabelText(GOV.CONTACT_EMAIL)).toHaveValue("access@example.com");
    expect(screen.getByLabelText(GOV.CONTACT_URL)).toHaveValue("https://example.com/access");
    expect(screen.getByLabelText(GOV.CONTACT_TEXT)).toHaveValue("Include the run id.");
  });

  it("describes the request link by its scheme hint", () => {
    renderEditor(GREENFIELD);
    expect(screen.getByLabelText(GOV.CONTACT_URL)).toHaveAccessibleDescription(expect.stringContaining("An https: page"));
  });

  it("saves the four fields as typed, trimmed", async () => {
    renderEditor(GREENFIELD);
    const user = userEvent.setup();
    // Set in one act, not typed key by key: every keystroke re-renders the
    // whole editor, which is what pushed this past the test timeout on a
    // loaded CI runner.
    act(() => {
      fireEvent.change(screen.getByLabelText(GOV.CONTACT_OWNER), { target: { value: "  Platform Security " } });
      fireEvent.change(screen.getByLabelText(GOV.CONTACT_URL), { target: { value: "https://example.com/access" } });
    });
    await user.click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalledTimes(1));
    expect(updateProfileMock.mock.calls[0][1].contact).toEqual({
      owner: "Platform Security",
      request_url: "https://example.com/access",
    });
  });

  it("refuses a javascript: request link client-side, before the server sees it", async () => {
    renderEditor(GREENFIELD);
    const user = userEvent.setup();
    fireEvent.change(screen.getByLabelText(GOV.CONTACT_URL), { target: { value: "javascript:alert(1)" } });
    await user.click(screen.getByRole("button", { name: GOV.SAVE }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Use an https: link or a single mailto: address, with nothing after it.");
    expect(updateProfileMock).not.toHaveBeenCalled();
    expect(createProfileMock).not.toHaveBeenCalled();
  });

  it("clears a stored contact with null when every field is emptied, and omits it when there was none", async () => {
    renderEditor(WITH_CONTACT);
    const user = userEvent.setup();
    // Emptied in one act, so the heavy editor re-renders once, not four times.
    act(() => {
      for (const label of [GOV.CONTACT_OWNER, GOV.CONTACT_EMAIL, GOV.CONTACT_URL, GOV.CONTACT_TEXT]) {
        fireEvent.change(screen.getByLabelText(label), { target: { value: "" } });
      }
    });
    await user.click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalledTimes(1));
    expect(updateProfileMock.mock.calls[0][1].contact).toBeNull();
  });

  it("leaves contact off the request for a profile that never had one", async () => {
    renderEditor(GREENFIELD);
    await userEvent.setup().click(screen.getByRole("button", { name: GOV.SAVE }));
    await waitFor(() => expect(updateProfileMock).toHaveBeenCalledTimes(1));
    expect(updateProfileMock.mock.calls[0][1]).not.toHaveProperty("contact");
  });
});

describe("ProfileEditor — a new profile's starter follows the providers' answer", () => {
  const providers: SetupModelProvider[] = [{ id: "oai", kind: "openai_api_key", host: "api.openai.com", harnesses: ["codex-cli"] }];
  const source = () => (screen.getByLabelText(/^Spec \(YAML\)/) as HTMLTextAreaElement).value;
  beforeEach(() => {
    getSetupStatusMock.mockReset();
    gradePolicyMock.mockReset();
    gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  });

  it("re-seeds an untouched starter when the answer lands", async () => {
    expect(specToSource(minimalSpec(providers))).not.toBe(specToSource(minimalSpec()));
    let answer: (v: unknown) => void = () => undefined;
    getSetupStatusMock.mockImplementation(() => new Promise((r) => { answer = r; }));
    renderEditor(null);
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    expect(source()).toBe(specToSource(minimalSpec()));
    act(() => answer(baseStatus({ model_providers: providers })));
    await waitFor(() => expect(source()).toBe(specToSource(minimalSpec(providers))));
    expect(screen.getByTestId("form-actions-unsaved")).toBeEmptyDOMElement();
  });

  it("keeps a starter edited before the answer lands", async () => {
    let answer: (v: unknown) => void = () => undefined;
    getSetupStatusMock.mockImplementation(() => new Promise((r) => { answer = r; }));
    renderEditor(null);
    await userEvent.click(screen.getByRole("button", { name: "Edit policy" }));
    const edited = `${specToSource(minimalSpec())}# kept\n`;
    fireEvent.change(screen.getByLabelText(/^Spec \(YAML\)/), { target: { value: edited } });
    act(() => answer(baseStatus({ model_providers: providers })));
    await new Promise((r) => setTimeout(r, 20));
    expect(source()).toBe(edited);
  });
});
