/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// AccessPanel — the People step's role-mappings acting surface (0.7 SSO Phase
// 3). Every assertion reads its expected string from lib/people-access-copy.ts
// rather than retyping it, mirroring permissions.test.tsx's own convention —
// these tests fail the moment a rendered string stops coming from the canon.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

const getAccessMock = vi.fn();
const upsertMappingMock = vi.fn();
const deleteMappingMock = vi.fn();
const previewRoleMock = vi.fn();
vi.mock("../../../lib/api/access", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/access")>("../../../lib/api/access");
  return {
    ...actual,
    access: {
      getAccess: () => getAccessMock(),
      upsertMapping: (...a: unknown[]) => upsertMappingMock(...a),
      deleteMapping: (...a: unknown[]) => deleteMappingMock(...a),
      previewRole: (...a: unknown[]) => previewRoleMock(...a),
    },
  };
});

// The Value field is a DirectoryCombobox. These tests are the deployment
// with NO directory configured — the common one — so the search reports
// unconfigured (null) and the field is the plain text input it has always been.
// The combobox's own behaviour is pinned in wardyn/directory-combobox.test.tsx.
vi.mock("../../../lib/api/directory", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/directory")>("../../../lib/api/directory");
  return { ...actual, directory: { search: async () => null } };
});

import { HttpError, PendingChangeError } from "../../../lib/api/core";
import { CHANGES } from "../../../lib/governance-copy";
import { CHANGE_NOTE } from "../../wardyn/copy/change-note";
import { AccessCollisionError, AccessPostureFlipRequiredError } from "../../../lib/api/access";
import { ACCESS_ERROR, GUARD, PEOPLE, PREVIEW } from "../../../lib/people-access-copy";
import type { AccessResponse } from "../../../lib/types";
import { AccessPanel } from "./access-panel";
import { aheadByHours } from "../../../lib/test-clock";

const orgTypes = [
  { id: "standard", name: "Standard user", description: "", priority: 0, built_in: true },
  { id: "portfolio-manager", name: "Portfolio manager", description: "", priority: 10, built_in: false },
  { id: "analyst", name: "Analyst", description: "", priority: 10, built_in: false },
];

function baseAccess(over: Partial<AccessResponse> = {}): AccessResponse {
  return {
    mappings: [
      { value: "Wardyn.Admin", role: "admin", source: "chart", shadowed: false, shadow_cause: "" },
      {
        id: "c1",
        value: "alice@corp.example",
        role: "admin",
        source: "console",
        shadowed: false,
        shadow_cause: "",
        created_at: aheadByHours(-1),
        created_by: "admin",
      },
    ],
    default_role: "user",
    operator_emails_present: true,
    operator_emails: ["ops@corp.example"],
    allow_email_mappings: false,
    email_domains_configured: false,
    provider: "Microsoft Entra ID",
    posture: { map_empty: false, before: "an admin", after: "sign in as a member", changes: true },
    user_types: [{ id: "standard", name: "Standard user", description: "", priority: 0, built_in: true }],
    ...over,
  };
}

function renderPanel(access: AccessResponse | null, state: "loading" | "ready" | "sso_unavailable" | "fetch_failed" = "ready", onReload = vi.fn()) {
  render(<AccessPanel access={access} state={state} onReload={onReload} />);
  return onReload;
}

// The withMono() display helper (access-panel.tsx) splits a frozen string
// carrying an env-var name across sibling text nodes / <Mono> spans — no
// single text node holds the whole string, so plain screen.findByText(full
// string) can't match it. document.body.textContent concatenates every
// descendant text node in order with nothing inserted between them (String
// .split with a capturing group never drops or adds characters), so this
// reconstructs the original string reliably.
async function expectEventualBodyText(expected: string): Promise<void> {
  await waitFor(() => expect(document.body.textContent).toContain(expected));
}

beforeEach(() => {
  getAccessMock.mockReset();
  upsertMappingMock.mockReset();
  deleteMappingMock.mockReset();
  previewRoleMock.mockReset();
});

describe("AccessPanel — migrated-from-member rows (#913)", () => {
  function migratedAccess() {
    return baseAccess({
      mappings: [
        {
          id: "m1",
          value: "eng-team",
          role: "user",
          user_type: "standard",
          source: "console",
          shadowed: false,
          shadow_cause: "",
          migrated_from_member: true,
          created_at: aheadByHours(-1),
          created_by: "admin",
        },
      ],
      user_types: orgTypes,
    });
  }

  it("carries the badge, the hint, and a Choose a type action — never a Delete-only row", () => {
    renderPanel(migratedAccess());
    expect(screen.getByText(PEOPLE.MIGRATED_FROM_MEMBER_BADGE)).toBeInTheDocument();
    expect(screen.getByText(PEOPLE.MIGRATED_FROM_MEMBER_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: `${PEOPLE.CHOOSE_TYPE} eng-team` })).toBeInTheDocument();
  });

  it("a freshly saved Standard-user row (no marker) gets neither the badge nor the action", () => {
    renderPanel(
      baseAccess({
        mappings: [
          {
            id: "s1",
            value: "new-hire",
            role: "user",
            user_type: "standard",
            source: "console",
            shadowed: false,
            shadow_cause: "",
            created_at: aheadByHours(-1),
            created_by: "admin",
          },
        ],
        user_types: orgTypes,
      }),
    );
    expect(screen.queryByText(PEOPLE.MIGRATED_FROM_MEMBER_BADGE)).toBeNull();
    expect(screen.queryByRole("button", { name: `${PEOPLE.CHOOSE_TYPE} new-hire` })).toBeNull();
  });

  it("Choose a type prefills the Add form on the User role with the row's value; submitting upserts the picked type", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "m1", value: "eng-team", role: "user" }, created: false });
    renderPanel(migratedAccess());

    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.CHOOSE_TYPE} eng-team` }));
    expect(screen.getByLabelText(PEOPLE.FIELD_VALUE)).toHaveValue("eng-team");
    expect(screen.getByRole("button", { name: PEOPLE.ROLE_USER })).toHaveAttribute("aria-pressed", "true");

    await userEvent.click(screen.getByRole("combobox", { name: PEOPLE.FIELD_USER_TYPE }));
    await userEvent.click(await screen.findByRole("option", { name: "Portfolio manager" }));
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(upsertMappingMock).toHaveBeenCalledWith({
      value: "eng-team",
      role: "user",
      user_type: "portfolio-manager",
      acknowledge_access_change: undefined,
    });
  });
});

describe("AccessPanel — add mapping error classification", () => {
  const chartAndConsole = baseAccess({
    mappings: [
      { value: "Wardyn.Admin", role: "admin", source: "chart", shadowed: false, shadow_cause: "" },
    ],
  });

  // Collision 400s are STRUCTURED as of commit 544467ed
  // ({error, cause, value}) — COLLISION_ERROR_CHART/_OPERATOR key directly
  // off `cause`, no client-side value/chart-row cross-referencing.
  it("cause='chart' renders COLLISION_ERROR_CHART", async () => {
    upsertMappingMock.mockRejectedValue(
      new AccessCollisionError(400, {
        error: 'value "wardyn.admin" is already set by your chart config (WARDYN_OIDC_ROLE_MAP) and cannot be overridden here',
        cause: "chart",
        value: "Wardyn.Admin",
      }),
    );
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "Wardyn.Admin");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    await expectEventualBodyText(ACCESS_ERROR.COLLISION_ERROR_CHART("Wardyn.Admin"));
  });

  it("cause='operator_allowlist' renders COLLISION_ERROR_OPERATOR — same server error shape, different cause", async () => {
    upsertMappingMock.mockRejectedValue(
      new AccessCollisionError(400, {
        error: 'value "ops@corp.example" is already set by your chart config (WARDYN_OIDC_OPERATOR_EMAILS) and cannot be overridden here',
        cause: "operator_allowlist",
        value: "ops@corp.example",
      }),
    );
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "ops@corp.example");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    await expectEventualBodyText(ACCESS_ERROR.COLLISION_ERROR_OPERATOR("ops@corp.example"));
  });

  it("EMAIL_KEY_REFUSED renders verbatim", async () => {
    upsertMappingMock.mockRejectedValue(new HttpError(400, ACCESS_ERROR.EMAIL_KEY_REFUSED));
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "bob@corp.example");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    await expectEventualBodyText(ACCESS_ERROR.EMAIL_KEY_REFUSED);
  });

  it("a lockout 400 renders the frozen LOCKOUT_ERROR, not the server's own terse text", async () => {
    upsertMappingMock.mockRejectedValue(
      new HttpError(400, "this change would remove your own admin access (checked against your last sign-in)"),
    );
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "*");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    expect(await screen.findByText(ACCESS_ERROR.LOCKOUT_ERROR)).toBeInTheDocument();
  });

  // Post-adjudication canon addition: DISTINCT from LOCKOUT_ERROR — a
  // truncated/pre-snapshot session cookie can't even re-derive the acting
  // admin's CURRENT role, so it gets this refusal instead. Matched by EXACT
  // server string (no `.includes`), never conflated with the lockout message.
  it("a stale-snapshot 400 renders STALE_SNAPSHOT_ERROR, distinct from LOCKOUT_ERROR", async () => {
    upsertMappingMock.mockRejectedValue(
      new HttpError(400, "Your sign-in is too old to verify this change — sign in again before changing role mappings"),
    );
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "*");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    expect(await screen.findByText(ACCESS_ERROR.STALE_SNAPSHOT_ERROR)).toBeInTheDocument();
    expect(screen.queryByText(ACCESS_ERROR.LOCKOUT_ERROR)).not.toBeInTheDocument();
  });

  it("a raw/unrecognized 400 falls back to the server's own message rather than fabricating a frozen string", async () => {
    upsertMappingMock.mockRejectedValue(new HttpError(400, "value: invalid"));
    renderPanel(chartAndConsole);
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "!!!");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    expect(await screen.findByText("value: invalid")).toBeInTheDocument();
  });

  it("a reactive posture-flip 400 (race) re-opens the guard dialog using the error body's before/after", async () => {
    upsertMappingMock.mockRejectedValue(
      new AccessPostureFlipRequiredError(400, {
        error: "…",
        required_acknowledgement: true,
        before: "an admin",
        after: "sign in as a member",
      }),
    );
    // posture.map_empty is FALSE here — the pre-check wouldn't have opened the
    // dialog on its own, proving this came from the reactive path.
    renderPanel(baseAccess({ posture: { map_empty: false, before: "x", after: "y", changes: false } }));
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));
    expect(await screen.findByText(GUARD.FIRST_ROW_BODY("an admin", "sign in as a member"))).toBeInTheDocument();
  });
});

function chartPlusTwoConsole(): AccessResponse {
  return baseAccess({
    mappings: [
      { value: "Wardyn.Admin", role: "admin", source: "chart", shadowed: false, shadow_cause: "" },
      {
        id: "c1",
        value: "alice@corp.example",
        role: "admin",
        source: "console",
        shadowed: false,
        shadow_cause: "",
        created_at: aheadByHours(-1),
      },
      {
        id: "c2",
        value: "eng-team",
        role: "user",
        source: "console",
        shadowed: false,
        shadow_cause: "",
        created_at: aheadByHours(-1),
      },
    ],
  });
}

describe("AccessPanel — preview panel", () => {
  const runPreview = async () => {
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "pm-group");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
  };

  it("a custom user type reads as its name, and says the built-in type lost", async () => {
    previewRoleMock.mockResolvedValue({
      role: "user",
      user_type: "portfolio-manager",
      ok: true,
      matched: [
        { value: "pm-group", role: "user", user_type: "portfolio-manager", source: "map_row" },
        { value: "Wardyn.Member", role: "user", user_type: "standard", source: "map_row" },
      ],
    });
    renderPanel(baseAccess({ user_types: orgTypes }));
    await runPreview();
    expect(
      await screen.findByText(
        `${PREVIEW.RESULT_MATCHED("Portfolio manager", "pm-group, Wardyn.Member")} ${PREVIEW.STANDARD_LOST("Wardyn.Member")}`,
      ),
    ).toBeInTheDocument();
  });

  it("a tie names both values, both types and the priority", async () => {
    previewRoleMock.mockResolvedValue({
      role: "",
      ok: false,
      denial: "user_type_ambiguous",
      tied: ["analyst", "portfolio-manager"],
      matched: [
        { value: "pm-group", role: "user", user_type: "portfolio-manager", source: "map_row" },
        { value: "quant-group", role: "user", user_type: "analyst", source: "map_row" },
      ],
    });
    renderPanel(baseAccess({ user_types: orgTypes }));
    await runPreview();
    expect(
      await screen.findByText(
        "Two types tie. quant-group (Analyst) and pm-group (Portfolio manager) both match at priority 10, so this sign-in would be refused. Give one a higher priority.",
      ),
    ).toBeInTheDocument();
  });

  it("a missing type says so instead of 'nothing matched'", async () => {
    previewRoleMock.mockResolvedValue({ role: "", ok: false, denial: "user_type_unknown", unknown: ["contractor"], matched: [] });
    renderPanel(baseAccess({ user_types: orgTypes }));
    await runPreview();
    expect(await screen.findByText(PREVIEW.RESULT_TYPE_MISSING('"contractor"'))).toBeInTheDocument();
    expect(screen.queryByText(PREVIEW.RESULT_DENIED)).toBeNull();
  });

  it("RESULT_MATCHED for an ok+matched response", async () => {
    previewRoleMock.mockResolvedValue({ role: "admin", ok: true, matched: [{ value: "Wardyn.Admin", role: "admin", source: "chart" }] });
    renderPanel(baseAccess());
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "Wardyn.Admin");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
    expect(await screen.findByText(PREVIEW.RESULT_MATCHED("admin", "Wardyn.Admin"))).toBeInTheDocument();
  });

  it("RESULT_DEFAULT when ok, nothing matched, and the combined map is non-empty", async () => {
    previewRoleMock.mockResolvedValue({ role: "user", ok: true, matched: [] });
    renderPanel(baseAccess({ posture: { map_empty: false, before: "x", after: "y", changes: false } }));
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
    expect(await screen.findByText(PREVIEW.RESULT_DEFAULT("user"))).toBeInTheDocument();
  });

  it("RESULT_LEGACY (distinct from RESULT_DEFAULT) when ok, nothing matched, and the combined map is EMPTY", async () => {
    previewRoleMock.mockResolvedValue({ role: "admin", ok: true, matched: [] });
    renderPanel(baseAccess({ mappings: [], posture: { map_empty: true, before: "x", after: "y", changes: false } }));
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
    expect(await screen.findByText(PREVIEW.RESULT_LEGACY("admin"))).toBeInTheDocument();
  });

  it("RESULT_DENIED when ok=false", async () => {
    previewRoleMock.mockResolvedValue({ role: "", ok: false, matched: [] });
    renderPanel(baseAccess());
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
    expect(await screen.findByText(PREVIEW.RESULT_DENIED)).toBeInTheDocument();
  });

  it("RESULT_UNKNOWN when the response carries an error field", async () => {
    previewRoleMock.mockResolvedValue({ role: "", ok: false, matched: [], error: "role_check_unavailable" });
    renderPanel(baseAccess());
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));
    expect(await screen.findByText(PREVIEW.RESULT_UNKNOWN)).toBeInTheDocument();
  });

  it("'test with my own session' runs a use_session preview without requiring the textarea", async () => {
    previewRoleMock.mockResolvedValue({ role: "admin", ok: true, matched: [{ value: "own-session", role: "admin", source: "console" }] });
    renderPanel(baseAccess());
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.OWN_SESSION_CTA }));
    expect(previewRoleMock).toHaveBeenCalledWith({ use_session: true });
    expect(await screen.findByText(PREVIEW.RESULT_MATCHED("admin", "own-session"))).toBeInTheDocument();
  });
});

// 0.8.6 four-eyes: a role-mapping write the server holds for a second person (202) is "submitted", never saved.
describe("AccessPanel — a 202 is submitted, never saved", () => {
  const held = () =>
    new PendingChangeError({
      id: "c1",
      target_kind: "role_mapping",
      op: "upsert",
      target_key: "x",
      state: "pending",
      proposed_by: "ana",
      proposed_at: aheadByHours(-1),
      expires_at: aheadByHours(20),
      diff: { changed: [] },
    });

  it("an add held for approval shows the note, clears the form, reloads, and renders no error", async () => {
    upsertMappingMock.mockRejectedValue(held());
    const onReload = renderPanel(baseAccess());

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(await screen.findByText(CHANGES.SUBMITTED_TITLE)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: CHANGE_NOTE.ADD })).toBeInTheDocument();
    expect(screen.getByLabelText(PEOPLE.FIELD_VALUE)).toHaveValue("");
    expect(onReload).toHaveBeenCalled();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("a delete held for approval closes the dialog, reloads and shows the note", async () => {
    deleteMappingMock.mockRejectedValue(held());
    const onReload = renderPanel(chartPlusTwoConsole());

    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));

    expect(await screen.findByText(CHANGES.SUBMITTED_TITLE)).toBeInTheDocument();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(onReload).toHaveBeenCalled();
  });
});
