/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// GovernanceScreen — the security admin's profiles/assignments surface. Every assertion reads its expected
// string from a copy module rather than retyping it: these tests fail the moment a rendered string stops
// coming from the canon.
//
// Four things are pinned here because they are DECISIONS, not rendering:
//   1. exactly one `default` (teal) button per state,
//   2. the add form COLLAPSES while the editor is open — the mechanism that
//      keeps rule 1 true without inventing a modal,
//   3. delete is TWO refusals: a pre-filled, count-bearing one the client can
//      see, and a COUNT-FREE 409 for the race it cannot,
//   4. no component in this directory renders a product string of its own
//      (governance-no-own-copy.test.ts).
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";

// The SafetyMeter (one per profile row, plus the editor's) debounces a
// POST /policies/grade. Stub it so no test touches the network.
const gradePolicyMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({ runs: { gradePolicy: (...a: unknown[]) => gradePolicyMock(...a) } }));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const [getGovernanceMock, createProfileMock, updateProfileMock, deleteProfileMock] = [vi.fn(), vi.fn(), vi.fn(), vi.fn()];
const [upsertAssignmentMock, deleteAssignmentMock, previewGovernanceMock, listChangesMock, getMyAssistantMock] = [vi.fn(), vi.fn(), vi.fn(), vi.fn(), vi.fn()];
vi.mock("../../../lib/api/governance", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/governance")>("../../../lib/api/governance");
  return {
    ...actual,
    governance: {
      getGovernance: () => getGovernanceMock(),
      createProfile: (...a: unknown[]) => createProfileMock(...a),
      updateProfile: (...a: unknown[]) => updateProfileMock(...a),
      deleteProfile: (...a: unknown[]) => deleteProfileMock(...a),
      upsertAssignment: (...a: unknown[]) => upsertAssignmentMock(...a),
      deleteAssignment: (...a: unknown[]) => deleteAssignmentMock(...a),
      previewGovernance: (...a: unknown[]) => previewGovernanceMock(...a),
      listChanges: () => listChangesMock(),
    },
  };
});

// The Who field is a DirectoryCombobox. It defaults here to the
// deployment with NO directory configured (the search reports unconfigured →
// null → the plain text input it has always been, no chrome); the one test
// that wants suggestions overrides it. The combobox's own states are pinned in
// wardyn/directory-combobox.test.tsx.
const directorySearchMock = vi.fn();
vi.mock("../../../lib/api/directory", async () => ({
  ...(await vi.importActual<typeof import("../../../lib/api/directory")>("../../../lib/api/directory")),
  directory: { search: (...a: unknown[]) => directorySearchMock(...a) },
}));

// The assignment form's "User type" branch — permissions.tsx's shared
// UserTypeSubjectSelect, a closed picker rather than the DirectoryCombobox.
const listUserTypesMock = vi.fn();
vi.mock("../../../lib/api/user-types", () => ({ userTypes: { listUserTypes: () => listUserTypesMock() } }));
vi.mock("../../../lib/api/assistant", () => ({ assistant: { getMyAssistant: (...a: unknown[]) => getMyAssistantMock(...a) } }));

import { HttpError } from "../../../lib/api/core";
import type { DirectoryEntry } from "../../../lib/api/directory";
import type { GovernanceUnit, GovernanceSnapshot } from "../../../lib/api/governance";
import { DIRECTORY, GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { PREVIEW } from "../../../lib/people-access-copy";
import { PERM } from "../../../lib/permissions-copy";
// The drives templates flow through the SAME question() helper, so the
// hostile-name pin covers all four here rather than in two half-suites.
import { DRIVES } from "../../../lib/user-drives-copy";
import type { RunPolicySpec } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";
import { question } from "./display";
import { GovernanceScreen } from "./governance-screen";
import { aheadByHours } from "../../../lib/test-clock";

const SPEC: RunPolicySpec = {
  allowed_domains: ["api.anthropic.com"],
  first_use_approval: "deny_with_review",
  min_confinement_class: "CC2",
};

function profile(over: Partial<GovernanceUnit> = {}): GovernanceUnit {
  return {
    id: "p1",
    name: "Greenfield contractors",
    ceiling: SPEC,
    limits: {},
    created_at: aheadByHours(-1),
    updated_at: aheadByHours(-1),
    ...over,
  };
}

const GREENFIELD = profile();
const PLATFORM = profile({ id: "p2", name: "Platform" });

function snapshot(over: Partial<GovernanceSnapshot> = {}): GovernanceSnapshot {
  return {
    profiles: [GREENFIELD, PLATFORM],
    assignments: [
      {
        id: "a1",
        subject_type: "group",
        subject: "wardyn.platform",
        unit_id: PLATFORM.id,
        priority: 10,
        created_at: aheadByHours(-1),
      },
    ],
    ...over,
  };
}

// Each test awaits its own first findBy*, so this only primes the fetch.
function renderScreen(snap: GovernanceSnapshot | null = snapshot()) {
  if (snap) getGovernanceMock.mockResolvedValue(snap);
  else getGovernanceMock.mockRejectedValue(new Error("boom"));
  render(
    <MemoryRouter>
      <GovernanceScreen />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  getMyAssistantMock.mockReset().mockResolvedValue({ state: "off" });
  gradePolicyMock.mockReset();
  gradePolicyMock.mockResolvedValue({ overall_risk: "medium", risk_assessment: [] });
  getGovernanceMock.mockReset();
  createProfileMock.mockReset();
  updateProfileMock.mockReset();
  deleteProfileMock.mockReset();
  upsertAssignmentMock.mockReset();
  deleteAssignmentMock.mockReset();
  previewGovernanceMock.mockReset();
  previewGovernanceMock.mockResolvedValue({});
  listChangesMock.mockReset();
  listChangesMock.mockResolvedValue([]);
  directorySearchMock.mockReset();
  directorySearchMock.mockResolvedValue(null);
  listUserTypesMock.mockReset().mockResolvedValue([
    { id: "portfolio-manager", name: "Portfolio manager", description: "", priority: 10, built_in: false, created_at: "", updated_at: "" },
  ]);
});

describe("GovernanceScreen — assignments and the resolved preview", () => {
  it("priority is shown only inside the group tier — a user row reads PRIORITY_NA", async () => {
    renderScreen(
      snapshot({
        assignments: [
          {
            id: "a2",
            subject_type: "user",
            subject: "alice@corp.example",
            unit_id: GREENFIELD.id,
            priority: 7,
            created_at: aheadByHours(-1),
          },
        ],
      }),
    );
    await screen.findByText("alice@corp.example");
    expect(screen.getByText(GOV.PRIORITY_NA)).toBeInTheDocument();
  });

  it("unassign confirms with the frozen sentence and removes", async () => {
    deleteAssignmentMock.mockResolvedValue(undefined);
    renderScreen();
    await screen.findByText("wardyn.platform");

    await userEvent.click(screen.getByRole("button", { name: `${PERM.REMOVE} wardyn.platform` }));
    const dialog = await screen.findByRole("alertdialog");
    const [head, body] = question(GOV.UNASSIGN_CONFIRM("wardyn.platform", PLATFORM.name));
    expect(within(dialog).getByText(head)).toBeInTheDocument();
    expect(within(dialog).getByText(body)).toBeInTheDocument();

    await userEvent.click(within(dialog).getByRole("button", { name: PERM.REMOVE }));
    expect(deleteAssignmentMock).toHaveBeenCalledWith("a1");
  });

  // The swap, end to end: the Who field is the same free-text box it was,
  // and what a picked row puts in it — and therefore on the wire — is the
  // CLAIM VALUE, never the display name. A group's `groups` claim carries the
  // object id, so assigning "Platform Engineering" would bind nobody.
  it("a picked suggestion assigns the claim value, not the name shown", async () => {
    const GROUP: DirectoryEntry = {
      display_name: "Platform Engineering",
      claim_value: "8f3c1a2b-0000-4d1e-9f00-abcdef012345",
      kind: "group",
      detail: "group · 8f3c1a2b",
    };
    directorySearchMock.mockResolvedValue([GROUP]);
    upsertAssignmentMock.mockResolvedValue(undefined);
    renderScreen();
    await screen.findByText(GOV.ASSIGN_TITLE);

    const who = screen.getByRole("textbox", { name: PERM.FIELD_WHO });
    await userEvent.type(who, "plat");
    await userEvent.click(
      await screen.findByRole("button", { name: DIRECTORY.SUGGEST_ROW(GROUP.display_name, GROUP.detail!) }),
    );
    expect(who).toHaveValue(GROUP.claim_value);
    // The kind the segmented control names is the kind the search asked for.
    expect(directorySearchMock).toHaveBeenCalledWith("plat", "group");

    await userEvent.click(screen.getByRole("combobox", { name: GOV.FIELD_PROFILE })); // the profile Select
    await userEvent.click(await screen.findByRole("option", { name: PLATFORM.name }));
    await userEvent.click(screen.getByRole("button", { name: GOV.ADD_CTA }));

    expect(upsertAssignmentMock).toHaveBeenCalledWith({
      subject_type: "group",
      subject: GROUP.claim_value,
      unit_id: PLATFORM.id,
      priority: 0,
    });
  });

  // A user type is a bounded, admin-authored set — no directory search,
  // a closed picker of the org's types instead.
  it("an assignment for a user type reads by the type's name, not its id", async () => {
    renderScreen(
      snapshot({
        assignments: [
          { id: "a2", subject_type: "user_type", subject: "portfolio-manager", unit_id: PLATFORM.id, priority: 0, created_at: aheadByHours(-1) },
        ],
      }),
    );
    expect(await screen.findByText("Portfolio manager")).toBeInTheDocument();
    expect(screen.queryByText("portfolio-manager")).toBeNull();
  });

  it("User type swaps the Who field for UserTypeSubjectSelect", async () => {
    upsertAssignmentMock.mockResolvedValue(undefined);
    renderScreen();
    await screen.findByText(GOV.ASSIGN_TITLE);

    await userEvent.click(screen.getByRole("button", { name: PERM.SUBJECT_USER_TYPE }));
    expect(screen.queryByRole("textbox", { name: PERM.FIELD_WHO })).toBeNull();
    await userEvent.click(screen.getByRole("combobox", { name: PERM.FIELD_WHO }));
    await userEvent.click(await screen.findByRole("option", { name: "Portfolio manager" }));

    await userEvent.click(screen.getByRole("combobox", { name: GOV.FIELD_PROFILE }));
    await userEvent.click(await screen.findByRole("option", { name: PLATFORM.name }));
    await userEvent.click(screen.getByRole("button", { name: GOV.ADD_CTA }));

    expect(upsertAssignmentMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject_type: "user_type", subject: "portfolio-manager", unit_id: PLATFORM.id }),
    );
  });

  it("the preview takes CLAIMS (the People step's own field) and names the matching row's tier", async () => {
    previewGovernanceMock.mockResolvedValue({
      unit_id: PLATFORM.id,
      unit_name: PLATFORM.name,
      matched_tier: "group",
    });
    renderScreen();
    await screen.findByText(GOV.PREVIEW_TITLE);
    expect(screen.getByText(PREVIEW.FIELD_CLAIMS_HINT)).toBeInTheDocument();

    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "wardyn.platform");
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));

    expect(
      await screen.findByText(GOV.PREVIEW_RESULT(PLATFORM.name, GOV.MATCHED_GROUP)),
    ).toBeInTheDocument();
    expect(screen.getByText(GOV.PREVIEW_NOT_SAVED)).toBeInTheDocument();
  });

  // THE thing that replaced a client-side ORDER BY: this screen ships claims
  // and renders an answer. The precedence itself is pinned server-side, against
  // a real Postgres, in internal/api/governance_preview_test.go — where every
  // case is asserted equal to a direct ResolveGovernanceUnit call.
  //
  // What is still THIS file's to pin is the one mapping the client owns: a
  // kind-less textarea onto two typed wire lists. Every line reaches BOTH (the
  // server offers each to both tiers and its answer names the one that
  // matched), and user_subjects arrives sign-in-subject-first so the resolver's
  // array_position tie-break agrees with capabilitySubjects.
  it("offers every claim to both tiers, sign-in subject before email, with the standard user type", async () => {
    renderScreen();
    await screen.findByText(GOV.PREVIEW_TITLE);
    await userEvent.type(
      screen.getByLabelText(PREVIEW.FIELD_CLAIMS),
      "alice@corp.example{enter}8f2c-sub-id{enter}eng",
    );
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));

    expect(previewGovernanceMock).toHaveBeenCalledWith({
      user_subjects: ["8f2c-sub-id", "eng", "alice@corp.example"],
      groups: ["alice@corp.example", "8f2c-sub-id", "eng"],
      user_type: "standard",
    });
  });

  it("claims that match nothing resolve to the deployment ceiling", async () => {
    renderScreen();
    await screen.findByText(GOV.PREVIEW_TITLE);
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));
    expect(await screen.findByText(GOV.PREVIEW_RESULT_DEFAULT)).toBeInTheDocument();
  });

  it("says a portal person's preview leaves out portal pins, and says nothing for anyone else", async () => {
    previewGovernanceMock.mockResolvedValueOnce({ portal_pins_not_included: true });
    renderScreen();
    await screen.findByText(GOV.PREVIEW_TITLE);
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "delegate:person:k1:abc");
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));
    expect(await screen.findByText(GOV.PREVIEW_PORTAL_PINS)).toBeInTheDocument();
    await userEvent.clear(screen.getByLabelText(PREVIEW.FIELD_CLAIMS));
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));
    expect(await screen.findByText(GOV.PREVIEW_RESULT_DEFAULT)).toBeInTheDocument();
    expect(screen.queryByText(GOV.PREVIEW_PORTAL_PINS)).not.toBeInTheDocument();
  });

  it("a failed preview is the one honest cause of PREVIEW_RESULT_UNKNOWN", async () => {
    renderScreen();
    await screen.findByText(GOV.PREVIEW_TITLE);
    previewGovernanceMock.mockRejectedValueOnce(new Error("boom"));
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "wardyn.platform");
    await userEvent.click(screen.getByRole("button", { name: GOV.PREVIEW_RUN_CTA }));
    expect(await screen.findByText(GOV.PREVIEW_RESULT_UNKNOWN)).toBeInTheDocument();
  });
});

// No precedence table lives here, deliberately: a TypeScript mirror of
// ResolveGovernanceUnit's ORDER BY would be a second implementation of the
// answer. The preview POSTs /governance/check and the server runs the real
// resolver. The four ranks — tier, sub-over-email, priority DESC, name ASC —
// are pinned in internal/api/governance_preview_test.go against a real
// Postgres, every case asserted equal to a direct ResolveGovernanceUnit
// call, plus the store's own governance_pg_test.go. Re-adding a client-side
// table here would re-create exactly that second matcher.

describe("GovernanceScreen — composed profiles", () => {
  const BASE = profile({ id: "pb", name: "Baseline" });
  const CHILD = profile({ id: "pc", name: "Team A", ceiling: {} as RunPolicySpec, parent_id: "pb", overlay: {} });
  const ON_DEPLOYMENT = profile({ id: "pd", name: "Division", ceiling: {} as RunPolicySpec, overlay: {} });
  const composed = () => snapshot({ profiles: [BASE, CHILD, ON_DEPLOYMENT], assignments: [] });

  it("marks a composed row with its base, and a deployment-based one with the deployment", async () => {
    renderScreen(composed());
    await screen.findByText(CHILD.name);
    expect(screen.getByText(GOV.BASE_CHIP(BASE.name))).toBeInTheDocument();
    expect(screen.getByText(GOV.BASE_CHIP(GOV.BASE_DEPLOYMENT))).toBeInTheDocument();
    // The standalone row carries no chip.
    expect(screen.getAllByText(/^Base ·/)).toHaveLength(2);
  });

  it("a base with children opens its delete PRE-FILLED, confirm disabled, nothing attempted", async () => {
    renderScreen(composed());
    await screen.findByText(BASE.name);
    await userEvent.click(screen.getByRole("button", { name: `${GOV.DELETE} ${BASE.name}` }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(GOV.REFUSED_HAS_CHILDREN)).toBeInTheDocument();
    expect(within(dialog).getByText(CHILD.name)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: GOV.DELETE })).toBeDisabled();
    expect(deleteProfileMock).not.toHaveBeenCalled();
  });

  it("the race: a 409 on a profile the list saw no children for keeps the restrict heading", async () => {
    deleteProfileMock.mockRejectedValue(new HttpError(409, "this governance profile is the base of X", "governance_unit_in_use"));
    renderScreen(composed());
    await screen.findByText(ON_DEPLOYMENT.name);
    await userEvent.click(screen.getByRole("button", { name: `${GOV.DELETE} ${ON_DEPLOYMENT.name}` }));
    const dialog = await screen.findByRole("alertdialog");
    await userEvent.click(within(dialog).getByRole("button", { name: GOV.DELETE }));
    expect(await within(dialog).findByText(GOV.DELETE_RESTRICT_TITLE)).toBeInTheDocument();
    expect(within(dialog).getByText("this governance profile is the base of X")).toBeInTheDocument();
  });
});

describe("GovernanceScreen — the write gate", () => {
  it("a caller without the security tier gets every write control disabled", async () => {
    // OperatorProvider defaults securityOperator TRUE (fail-open), so the
    // restricted case is the one worth pinning: it must come from the provider,
    // never from an unwrapped default.
    getGovernanceMock.mockResolvedValue(snapshot());
    render(
      <MemoryRouter>
        <OperatorProvider operator={false} securityOperator={false}>
          <GovernanceScreen />
        </OperatorProvider>
      </MemoryRouter>,
    );
    await screen.findByText(GREENFIELD.name);

    expect(screen.getByRole("button", { name: GOV.NEW_CTA })).toBeDisabled();
    expect(screen.getByRole("button", { name: `${GOV.EDIT} ${GREENFIELD.name}` })).toBeDisabled();
    expect(screen.getByRole("button", { name: `${GOV.DELETE} ${GREENFIELD.name}` })).toBeDisabled();
    expect(screen.getByRole("button", { name: GOV.ADD_CTA })).toBeDisabled();
  });
});

// A DISPLAY split, never a rewrite: the dialog titles itself with the question
// and puts the consequence below it, and the two halves rejoin byte for byte.
describe("question — the confirm split", () => {
  it.each([GOV.DELETE_CONFIRM("X"), GOV.UNASSIGN_CONFIRM("who", "X")])("rejoins %s", (s) => {
    const [head, rest] = question(s);
    expect(`${head} ${rest}`).toBe(s);
    expect(head.endsWith("?")).toBe(true);
  });

  // The split must take the LAST "? ", not the first: a profile /
  // drive name is validated only as non-empty, <=128 bytes and
  // control-char-free (maxGovernanceUnitNameLen and controlCharFree, internal/api), so "? " is a
  // legal substring of one. Every one of these templates interpolates a name
  // BEFORE its question mark, so splitting on the first "? " in a name that
  // carries one would truncate the dialog title mid-name and start the
  // description mid-name too — with the profile the operator is about to
  // DELETE only half-named on the screen asking them to confirm it.
  const HOSTILE = 'prod? really';
  it.each([
    ["GOV.DELETE_CONFIRM", GOV.DELETE_CONFIRM(HOSTILE)],
    ["GOV.UNASSIGN_CONFIRM", GOV.UNASSIGN_CONFIRM("wardyn.platform", HOSTILE)],
    ["GOV.UNASSIGN_CONFIRM (name in the subject)", GOV.UNASSIGN_CONFIRM(HOSTILE, "Greenfield")],
    ["DRIVES.DELETE_CONFIRM", DRIVES.DELETE_CONFIRM(HOSTILE)],
    ["DRIVES.REMOVE_CONFIRM", DRIVES.REMOVE_CONFIRM("wardyn.platform", HOSTILE)],
  ])("%s survives a name containing '? '", (_label, s) => {
    const [head, rest] = question(s);
    // Still lossless…
    expect(`${head} ${rest}`).toBe(s);
    // …and now split at the SENTENCE boundary: the whole name is in the title,
    // and the consequence half starts a sentence rather than mid-name.
    expect(head).toContain(HOSTILE);
    expect(head.endsWith("?")).toBe(true);
    expect(rest).not.toContain(HOSTILE);
    expect(rest[0]).toBe(rest[0]?.toUpperCase());
  });

  // The invariant the last-"? " rule rests on: no consequence half is itself a
  // question. If copy ever adds one, THIS fails — visibly, in the copy's own
  // pin — rather than the split silently landing in the wrong sentence.
  it.each([
    ["GOV.DELETE_CONFIRM", GOV.DELETE_CONFIRM("X")],
    ["GOV.UNASSIGN_CONFIRM", GOV.UNASSIGN_CONFIRM("who", "X")],
    ["DRIVES.DELETE_CONFIRM", DRIVES.DELETE_CONFIRM("X")],
    ["DRIVES.REMOVE_CONFIRM", DRIVES.REMOVE_CONFIRM("who", "X")],
  ])("%s's consequence half asks nothing", (_label, s) => {
    expect(question(s)[1]).not.toContain("?");
  });
});
