/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// AccessPanel — the People step's role-mappings acting surface (0.7 SSO Phase
// 3). Every assertion reads its expected string from lib/people-access-copy.ts
// rather than retyping it, mirroring permissions.test.tsx's own convention —
// these tests fail the moment a rendered string stops coming from the canon.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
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

// The Value field is a DirectoryCombobox (§I). These tests are the deployment
// with NO directory configured — the common one — so the search reports
// unconfigured (null) and the field is the plain text input it has always been.
// The combobox's own behaviour is pinned in wardyn/directory-combobox.test.tsx.
vi.mock("../../../lib/api/directory", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/directory")>("../../../lib/api/directory");
  return { ...actual, directory: { search: async () => null } };
});

import { HttpError } from "../../../lib/api/core";
import { AccessPostureFlipRequiredError } from "../../../lib/api/access";
import { ACCESS_ERROR, ACCESS_STATE, GUARD, PEOPLE, PREVIEW } from "../../../lib/people-access-copy";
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

describe("AccessPanel — states", () => {
  it("sso_unavailable renders the distinct SSO-not-configured copy", () => {
    renderPanel(null, "sso_unavailable");
    expect(screen.getByText(ACCESS_STATE.SSO_UNAVAILABLE_TITLE)).toBeInTheDocument();
    expect(screen.getByText(ACCESS_STATE.SSO_UNAVAILABLE_BODY)).toBeInTheDocument();
    // #2903: People mounts this panel too, where reloading shows no explainer.
    expect(ACCESS_STATE.SSO_UNAVAILABLE_BODY).not.toMatch(/stale view|reload/i);
  });

  it("fetch_failed is distinct from sso_unavailable and offers Retry", async () => {
    const onReload = vi.fn();
    renderPanel(null, "fetch_failed", onReload);
    expect(screen.getByText(ACCESS_STATE.FETCH_FAILED_TITLE)).toBeInTheDocument();
    expect(screen.queryByText(ACCESS_STATE.SSO_UNAVAILABLE_TITLE)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: ACCESS_STATE.FETCH_FAILED_RETRY }));
    expect(onReload).toHaveBeenCalledTimes(1);
  });

  it("empty console list — chart rows still nowhere (mappings.length===0) shows the empty-table copy", () => {
    renderPanel(baseAccess({ mappings: [] }));
    expect(screen.getByText(PEOPLE.EMPTY_TITLE)).toBeInTheDocument();
    expect(screen.getByText(PEOPLE.EMPTY_BODY)).toBeInTheDocument();
  });
});

// #1486: Field wired aria-describedby onto its child, but the child is a
// DirectoryCombobox that dropped the prop, so the real input announced no hint.
describe("AccessPanel — the Value field's hint", () => {
  it("the Value input's accessible description is the hint", () => {
    renderPanel(baseAccess());
    expect(screen.getByLabelText(PEOPLE.FIELD_VALUE)).toHaveAccessibleDescription(PEOPLE.VALUE_HINT);
  });
});

describe("AccessPanel — merged table (Variant A)", () => {
  it("renders a chart row read-only with its hint, and a console row with a Delete affordance", () => {
    renderPanel(baseAccess());
    expect(screen.getByText("Wardyn.Admin")).toBeInTheDocument();
    expect(screen.getByText(PEOPLE.CHART_HINT)).toBeInTheDocument();
    expect(screen.getByText("alice@corp.example")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` })).toBeInTheDocument();
    // Chart row has no delete control.
    expect(screen.queryByRole("button", { name: `${PEOPLE.DELETE} Wardyn.Admin` })).not.toBeInTheDocument();
  });

  it("a shadowed-by-chart console row carries the badge and its body", () => {
    renderPanel(
      baseAccess({
        mappings: [
          { value: "Wardyn.Contractors", role: "user", source: "chart", shadowed: false, shadow_cause: "" },
          {
            id: "c2",
            value: "Wardyn.Contractors",
            role: "user",
            source: "console",
            shadowed: true,
            shadow_cause: "chart",
            created_at: aheadByHours(-1),
          },
        ],
      }),
    );
    expect(screen.getByText(PEOPLE.SHADOWED_BADGE)).toBeInTheDocument();
    expect(screen.getByText(PEOPLE.SHADOWED_BODY)).toBeInTheDocument();
  });

  it("a shadowed-by-operator-allowlist console row carries its own badge and body", () => {
    renderPanel(
      baseAccess({
        mappings: [
          {
            id: "c3",
            value: "carol@corp.example",
            role: "user",
            source: "console",
            shadowed: true,
            shadow_cause: "operator_allowlist",
            created_at: aheadByHours(-1),
          },
        ],
      }),
    );
    expect(screen.getByText(PEOPLE.SHADOWED_OPERATOR_BADGE)).toBeInTheDocument();
  });

  const emailRow = {
    id: "c4",
    value: "bob@corp.example",
    role: "user" as const,
    source: "console" as const,
    shadowed: false,
    shadow_cause: "" as const,
    created_at: aheadByHours(-1),
  };

  it("an email-shaped console row gets NO unverified-claim badge when allow_email_mappings is false", () => {
    renderPanel(baseAccess({ mappings: [emailRow], allow_email_mappings: false }));
    expect(screen.queryByText(PEOPLE.EMAIL_KEY_BADGE)).not.toBeInTheDocument();
  });

  it("an email-shaped console row gets the unverified-claim badge when allow_email_mappings is true", () => {
    renderPanel(baseAccess({ mappings: [emailRow], allow_email_mappings: true }));
    expect(screen.getByText(PEOPLE.EMAIL_KEY_BADGE)).toBeInTheDocument();
  });

  // Post-adjudication canon addition: the email_verified clause only applies
  // when WARDYN_OIDC_EMAIL_DOMAINS is unset.
  it("EMAIL_KEY_BODY carries the email_verified clause when email_domains_configured is false", async () => {
    renderPanel(baseAccess({ mappings: [emailRow], allow_email_mappings: true, email_domains_configured: false }));
    await expectEventualBodyText(PEOPLE.EMAIL_KEY_BODY(false));
  });

  it("EMAIL_KEY_BODY drops the email_verified clause when email_domains_configured is true", async () => {
    renderPanel(baseAccess({ mappings: [emailRow], allow_email_mappings: true, email_domains_configured: true }));
    await expectEventualBodyText(PEOPLE.EMAIL_KEY_BODY(true));
    expect(document.body.textContent).not.toContain("WARDYN_OIDC_EMAIL_DOMAINS");
  });

  it("Defaults block: a set default role renders as a chip", () => {
    renderPanel(baseAccess({ default_role: "user" }));
    expect(within(screen.getByTestId("access-defaults")).getByText("Standard user")).toBeInTheDocument();
  });

  it("Defaults block: a default naming a user type shows the type's name", () => {
    renderPanel(baseAccess({ default_role: "portfolio-manager", user_types: orgTypes }));
    expect(within(screen.getByTestId("access-defaults")).getByText("Portfolio manager")).toBeInTheDocument();
  });

  // UT-2b, packet A's People rows: a user row shows its TYPE's name; an admin
  // row keeps the tier; a type the list lacks shows its id rather than a name
  // it doesn't have.
  it("a user row's chip names its user type", () => {
    renderPanel(
      baseAccess({
        user_types: orgTypes,
        mappings: [
          { value: "Wardyn.Admin", role: "admin", source: "chart", shadowed: false, shadow_cause: "" },
          { value: "Wardyn.Member", role: "user", user_type: "standard", source: "chart", shadowed: false, shadow_cause: "" },
          { id: "c1", value: "pm-group", role: "user", user_type: "portfolio-manager", source: "console", shadowed: false, shadow_cause: "" },
          { value: "ghost-group", role: "user", user_type: "contractor", source: "chart", shadowed: false, shadow_cause: "" },
        ],
      }),
    );
    for (const label of [PEOPLE.ROLE_ADMIN, "Standard user", "Portfolio manager", "contractor"]) {
      expect(screen.getAllByText(label).length).toBeGreaterThan(0);
    }
  });

  it("Defaults block: an unset default role renders DEFAULT_ROLE_UNSET", () => {
    renderPanel(baseAccess({ default_role: "" }));
    expect(screen.getByText(PEOPLE.DEFAULT_ROLE_UNSET)).toBeInTheDocument();
  });

  it("Defaults block: no operator emails renders OPERATOR_EMAILS_EMPTY", () => {
    renderPanel(baseAccess({ operator_emails_present: false, operator_emails: [] }));
    expect(screen.getByText(PEOPLE.OPERATOR_EMAILS_EMPTY)).toBeInTheDocument();
  });

  // A-3 (backend review round): the Defaults block renders the REAL
  // addresses now, not a presence-only chip.
  it("Defaults block: operator emails render as the real addresses", () => {
    renderPanel(baseAccess({ operator_emails: ["ops@corp.example", "sre@corp.example"] }));
    const defaults = screen.getByTestId("access-defaults");
    expect(within(defaults).getByText("ops@corp.example")).toBeInTheDocument();
    expect(within(defaults).getByText("sre@corp.example")).toBeInTheDocument();
    expect(within(defaults).queryByText(PEOPLE.OPERATOR_EMAILS_EMPTY)).not.toBeInTheDocument();
  });
});

// The 0.7 third tier. The two-role ternary these replace labelled ANY
// non-"admin" role "Member", so a security_admin mapping was rendered as the
// least-privileged role on the very screen that assigns roles.
describe("AccessPanel — the security_admin tier (§B, §7.9)", () => {
  it("a security_admin mapping's chip reads ROLE_SECURITY_ADMIN, never ROLE_USER", () => {
    renderPanel(
      baseAccess({
        mappings: [
          {
            id: "c9",
            value: "wardyn.securityadmin",
            role: "security_admin",
            source: "console",
            shadowed: false,
            shadow_cause: "",
            created_at: aheadByHours(-1),
          },
        ],
        // Unset so the Defaults block renders DEFAULT_ROLE_UNSET rather than
        // its own "Member" chip — this test is about the MAPPING's chip, and
        // the fixture's default_role would otherwise supply a second one.
        default_role: "",
      }),
    );
    // Both labels also appear as picker BUTTONS further down the panel, so
    // filter those out — this asserts on the row's chip specifically.
    const chip = (label: string) => screen.queryAllByText(label).filter((el) => el.tagName !== "BUTTON");
    expect(chip(PEOPLE.ROLE_SECURITY_ADMIN)).toHaveLength(1);
    expect(chip(PEOPLE.ROLE_USER)).toHaveLength(0);
  });

  // R4/F033: the SIBLING call site the roleLabel() move missed —
  // renderPreviewResult kept `role === "admin" ? "admin" : "user"`, so the
  // one surface an operator uses to CHECK a mapping before trusting it called
  // a security_admin a member. Casing is §7.2's: lowercase mid-sentence.
  it("a security_admin preview verdict says so — never 'member'", async () => {
    previewRoleMock.mockResolvedValue({
      role: "security_admin",
      ok: true,
      matched: [{ value: "sec-team", role: "security_admin", source: "console" }],
    });
    renderPanel(baseAccess());
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "sec-team");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));

    expect(await screen.findByText(PREVIEW.RESULT_MATCHED("security admin", "sec-team"))).toBeInTheDocument();
    expect(screen.queryByText(PREVIEW.RESULT_MATCHED("user", "sec-team"))).toBeNull();
  });

  it("a security_admin default-role verdict says so too", async () => {
    previewRoleMock.mockResolvedValue({ role: "security_admin", ok: true, matched: [] });
    renderPanel(baseAccess({ posture: { map_empty: false, before: "x", after: "y", changes: false } }));
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "nobody");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));

    expect(await screen.findByText(PREVIEW.RESULT_DEFAULT("security admin"))).toBeInTheDocument();
    expect(screen.queryByText(PREVIEW.RESULT_DEFAULT("user"))).toBeNull();
  });

  // An unrecognized wire role renders ITSELF rather than falling through to a
  // role it is not — the same honesty rule roleLabel() carries.
  it("an unrecognized role renders itself, not 'member'", async () => {
    previewRoleMock.mockResolvedValue({
      role: "auditor",
      ok: true,
      matched: [{ value: "aud-team", role: "auditor", source: "chart" }],
    });
    renderPanel(baseAccess());
    await userEvent.type(screen.getByLabelText(PREVIEW.FIELD_CLAIMS), "aud-team");
    await userEvent.click(screen.getByRole("button", { name: PREVIEW.RUN_CTA }));

    expect(await screen.findByText(PREVIEW.RESULT_MATCHED("auditor", "aud-team"))).toBeInTheDocument();
  });

  it("the role picker offers all three roles and posts the third one on the wire", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "new", value: "sec-team", role: "security_admin" }, created: true });
    renderPanel(baseAccess({ posture: { map_empty: false, before: "an admin", after: "sign in as a member", changes: true } }));

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "sec-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ROLE_SECURITY_ADMIN }));
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    // The WIRE value, not the label — the picker's job is to send the string
    // oidc.ValidRole and the role_mappings CHECK both accept.
    expect(upsertMappingMock).toHaveBeenCalledWith({
      value: "sec-team",
      role: "security_admin",
      acknowledge_access_change: undefined,
    });
  });

  // R1-F112: a demotion revokes outstanding tokens silently on the wire —
  // handleUpsertRoleMapping now embeds the count, and the console renders it.
  it("shows the tokens-revoked receipt after a demotion that revoked some", async () => {
    upsertMappingMock.mockResolvedValue({
      mapping: { id: "m1", value: "eng-team", role: "user" },
      created: false,
      tokensRevoked: 3,
    });
    renderPanel(baseAccess());

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(await screen.findByText(PEOPLE.TOKENS_REVOKED_RECEIPT(3))).toBeInTheDocument();
  });

  it("shows no receipt when the write revoked nothing", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "m1", value: "eng-team", role: "user" }, created: true });
    renderPanel(baseAccess());

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    await waitFor(() => expect(upsertMappingMock).toHaveBeenCalled());
    expect(screen.queryByText(/API tokens? revoked/)).not.toBeInTheDocument();
  });

  // A saved demotion whose token revocation did not reach every token: the
  // mapping stays saved and the server's remedy stays on screen.
  const REVOKE_DETAIL =
    "The change is saved, but Wardyn could not revoke every API token that may still hold the old role. Revoke them with POST /sessions/revoke.";

  it("says the revocation is incomplete when it revoked none", async () => {
    upsertMappingMock.mockResolvedValue({
      mapping: { id: "m1", value: "eng-team", role: "user" },
      created: false,
      tokensRevocationFailed: true,
      detail: REVOKE_DETAIL,
    });
    renderPanel(baseAccess());

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(await screen.findByText(REVOKE_DETAIL)).toBeInTheDocument();
    expect(screen.queryByText(/API tokens? revoked/)).not.toBeInTheDocument();
  });

  it("shows the count and the incomplete note when it revoked some", async () => {
    upsertMappingMock.mockResolvedValue({
      mapping: { id: "m1", value: "eng-team", role: "user" },
      created: false,
      tokensRevoked: 2,
      tokensRevocationFailed: true,
      detail: REVOKE_DETAIL,
    });
    renderPanel(baseAccess());

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(await screen.findByText(PEOPLE.TOKENS_REVOKED_RECEIPT(2))).toBeInTheDocument();
    expect(screen.getByText(REVOKE_DETAIL)).toBeInTheDocument();
  });
});

describe("AccessPanel — add mapping, posture guard (§2.1/§7.3)", () => {
  it("submits directly when the write would NOT flip posture (map already non-empty)", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "new", value: "eng-team", role: "user" }, created: true });
    const onReload = vi.fn();
    renderPanel(baseAccess({ posture: { map_empty: false, before: "an admin", after: "sign in as a member", changes: true } }), "ready", onReload);

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(upsertMappingMock).toHaveBeenCalledWith({ value: "eng-team", role: "admin", acknowledge_access_change: undefined });
    expect(onReload).toHaveBeenCalled();
  });

  it("shows the FIRST_ROW ack dialog pre-emptively when the map is empty and the flip changes the outcome — blocks submit until acked", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "new", value: "eng-team", role: "user" }, created: true });
    renderPanel(baseAccess({ mappings: [], posture: { map_empty: true, before: "an admin", after: "be denied", changes: true } }));

    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "eng-team");
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(GUARD.FIRST_ROW_TITLE)).toBeInTheDocument();
    expect(within(dialog).getByText(GUARD.FIRST_ROW_BODY("an admin", "be denied"))).toBeInTheDocument();
    expect(within(dialog).getByText(GUARD.ALLOWLIST_NOTE)).toBeInTheDocument(); // operator_emails_present defaults true in baseAccess
    expect(upsertMappingMock).not.toHaveBeenCalled();

    // GUARD.FIRST_ROW_CONFIRM and PEOPLE.ADD_CTA are BOTH literally "Add
    // mapping" (§7.2/§7.3) — the form's own submit button is still in the DOM
    // behind the dialog, so the confirm button must be found scoped to it.
    const confirm = within(dialog).getByRole("button", { name: GUARD.FIRST_ROW_CONFIRM });
    expect(confirm).toBeDisabled();
    await userEvent.click(within(dialog).getByLabelText(GUARD.GUARD_ACK_LABEL));
    expect(confirm).not.toBeDisabled();
    await userEvent.click(confirm);
    expect(upsertMappingMock).toHaveBeenCalledWith({ value: "eng-team", role: "admin", acknowledge_access_change: true });
  });
});

// UT-7a: the type picker is offered only at role "user", and only once the
// org has a real choice beyond Standard user (a plain toggle otherwise).
describe("AccessPanel — add mapping, user type picker (UT-7a)", () => {
  it("is absent at role admin, present once role flips to user", async () => {
    renderPanel(baseAccess({ user_types: orgTypes }));
    expect(screen.queryByLabelText(PEOPLE.FIELD_USER_TYPE)).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ROLE_USER }));
    expect(await screen.findByLabelText(PEOPLE.FIELD_USER_TYPE)).toBeInTheDocument();
  });

  it("stays absent at role user with only Standard user to offer — the plain-toggle case", async () => {
    renderPanel(baseAccess({ user_types: [orgTypes[0]] }));
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ROLE_USER }));
    expect(screen.queryByLabelText(PEOPLE.FIELD_USER_TYPE)).toBeNull();
  });

  it("sends the picked type's id, and nothing when left on the default", async () => {
    upsertMappingMock.mockResolvedValue({ mapping: { id: "new", value: "pm-group", role: "user" }, created: true });
    renderPanel(baseAccess({ user_types: orgTypes, posture: { map_empty: false, before: "", after: "", changes: false } }));

    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ROLE_USER }));
    await userEvent.type(screen.getByLabelText(PEOPLE.FIELD_VALUE), "pm-group");
    await userEvent.click(screen.getByRole("combobox", { name: PEOPLE.FIELD_USER_TYPE }));
    await userEvent.click(await screen.findByRole("option", { name: "Portfolio manager" }));
    await userEvent.click(screen.getByRole("button", { name: PEOPLE.ADD_CTA }));

    expect(upsertMappingMock).toHaveBeenCalledWith({
      value: "pm-group",
      role: "user",
      user_type: "portfolio-manager",
      acknowledge_access_change: undefined,
    });
  });
});

describe("AccessPanel — delete mapping", () => {
  it("a plain delete (not the last row) shows the plain confirm, no ack required", async () => {
    deleteMappingMock.mockResolvedValue({});
    const onReload = vi.fn();
    renderPanel(chartPlusTwoConsole(), "ready", onReload);

    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    expect(await screen.findByText(`Delete the mapping for "alice@corp.example"?`)).toBeInTheDocument();
    expect(screen.queryByText(GUARD.GUARD_ACK_LABEL)).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));
    expect(deleteMappingMock).toHaveBeenCalledWith("c1", false);
    expect(onReload).toHaveBeenCalled();
  });

  // map_empty is REAL merged-map emptiness (commit 544467ed) — it can diverge
  // from a raw row count whenever a row is shadowed, so this panel no longer
  // pre-guesses "is this the last row" client-side at all: EVERY delete goes
  // straight to the API (ack=false first), and only a 400 carrying the
  // structured posture-flip body switches the OPEN dialog into guard mode.
  it("the FIRST delete attempt always sends ack=false — no client-side 'is this the last row' guess", async () => {
    deleteMappingMock.mockResolvedValue({});
    renderPanel(
      baseAccess({
        mappings: [
          {
            id: "only",
            value: "alice@corp.example",
            role: "admin",
            source: "console",
            shadowed: false,
            shadow_cause: "",
            created_at: aheadByHours(-1),
          },
        ],
      }),
    );
    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    // Plain confirm shown up front — no ack checkbox — even though this IS
    // literally the only console row (chart empty): the panel does not know
    // whether deleting it actually flips the merged map until the server says so.
    expect(screen.queryByText(GUARD.GUARD_ACK_LABEL)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));
    expect(deleteMappingMock).toHaveBeenCalledWith("only", false);
  });

  it("a posture-flip 400 on delete switches the OPEN dialog into guard mode, using the error body's before/after", async () => {
    deleteMappingMock.mockRejectedValueOnce(
      new AccessPostureFlipRequiredError(400, {
        error: "…",
        required_acknowledgement: true,
        before: "an admin",
        after: "sign in as a member",
      }),
    );
    deleteMappingMock.mockResolvedValueOnce({});
    const onReload = vi.fn();
    // consoleRows.length === 2 here — NOT what a row-count heuristic would
    // call "the last row" — proving the guard fires purely off the server's
    // structured 400, never a client-side row count.
    renderPanel(chartPlusTwoConsole(), "ready", onReload);

    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));

    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(GUARD.LAST_ROW_TITLE)).toBeInTheDocument();
    // Swapped relative to the add direction — LAST_ROW_BODY(error.after, error.before).
    expect(within(dialog).getByText(GUARD.LAST_ROW_BODY("sign in as a member", "an admin"))).toBeInTheDocument();

    const confirm = within(dialog).getByRole("button", { name: GUARD.LAST_ROW_CONFIRM });
    expect(confirm).toBeDisabled();
    await userEvent.click(within(dialog).getByLabelText(GUARD.GUARD_ACK_LABEL));
    await userEvent.click(confirm);
    expect(deleteMappingMock).toHaveBeenLastCalledWith("c1", true);
    expect(onReload).toHaveBeenCalled();
  });

  it("a lockout 400 on delete renders LOCKOUT_ERROR INSIDE the still-open dialog, Delete stays enabled (§2.2 — post-attempt, not a client pre-check)", async () => {
    deleteMappingMock.mockRejectedValue(
      new HttpError(400, "this change would remove your own admin access (checked against your last sign-in)"),
    );
    renderPanel(chartPlusTwoConsole());
    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    const deleteBtn = screen.getByRole("button", { name: /^Delete$/ });
    await userEvent.click(deleteBtn);
    expect(await screen.findByText(ACCESS_ERROR.LOCKOUT_ERROR)).toBeInTheDocument();
    expect(deleteBtn).not.toBeDisabled();
  });

  it("a delete whose token revocation did not finish keeps the server's remedy until the next delete", async () => {
    const detail = "The change is saved, but Wardyn could not revoke every API token that may still hold the old role.";
    deleteMappingMock.mockResolvedValueOnce({ tokensRevocationFailed: true, detail });
    deleteMappingMock.mockResolvedValueOnce({});
    const onReload = vi.fn();
    renderPanel(chartPlusTwoConsole(), "ready", onReload);

    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));
    expect(await screen.findByText(detail)).toBeInTheDocument();
    expect(onReload).toHaveBeenCalled();

    // Opening the next delete is what clears it, before that delete is confirmed.
    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} eng-team` }));
    expect(screen.queryByText(detail)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));
    expect(deleteMappingMock).toHaveBeenLastCalledWith("c2", false);
    expect(screen.queryByText(detail)).not.toBeInTheDocument();
  });

  it("the remedy outlasts a reload that fails", async () => {
    const detail = "The change is saved, but Wardyn could not revoke every API token that may still hold the old role.";
    deleteMappingMock.mockResolvedValueOnce({ tokensRevocationFailed: true, detail });
    const onReload = vi.fn();
    const view = render(<AccessPanel access={chartPlusTwoConsole()} state="ready" onReload={onReload} />);
    await userEvent.click(screen.getByRole("button", { name: `${PEOPLE.DELETE} alice@corp.example` }));
    await userEvent.click(screen.getByRole("button", { name: /^Delete$/ }));
    expect(await screen.findByText(detail)).toBeInTheDocument();

    // The reload after the delete fails, as it does when the store that could not list the tokens is still down.
    view.rerender(<AccessPanel access={null} state="fetch_failed" onReload={onReload} />);
    expect(screen.getByText(detail)).toBeInTheDocument();
    view.rerender(<AccessPanel access={chartPlusTwoConsole()} state="ready" onReload={onReload} />);
    expect(screen.getByText(detail)).toBeInTheDocument();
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
