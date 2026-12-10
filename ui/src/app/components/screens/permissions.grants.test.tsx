/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Sentinel pins for the admin Permissions screen. Every assertion below reads
// its expected string from lib/permissions-copy.ts rather than retyping it, so
// these tests fail the moment a rendered string stops coming from the canon —
// which is the property the owner's mock approval actually bought.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";

const toastError = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: (...a: unknown[]) => toastError(...a), success: vi.fn(), warning: vi.fn() },
}));

const getPermissionsMock = vi.fn();
const upsertGrantMock = vi.fn();
const deleteGrantMock = vi.fn();
const putEnforcementMock = vi.fn();
vi.mock("../../lib/api/permissions", () => ({
  permissions: {
    getPermissions: () => getPermissionsMock(),
    upsertGrant: (...a: unknown[]) => upsertGrantMock(...a),
    deleteGrant: (...a: unknown[]) => deleteGrantMock(...a),
    putEnforcement: (...a: unknown[]) => putEnforcementMock(...a),
  },
}));

// The enforcement confirm counts members from the People directory (#2515).
const listPeopleMock = vi.fn();
vi.mock("../../lib/api/people", () => ({
  people: { list: (o?: unknown) => listPeopleMock(o) },
}));

// The add form's "User type" branch — a closed picker of the org's
// types (UserTypeSubjectSelect), never free text.
const listUserTypesMock = vi.fn();
vi.mock("../../lib/api/user-types", () => ({
  userTypes: { listUserTypes: () => listUserTypesMock() },
}));

import { KIND, PERM, PERM_EXTRA } from "../../lib/permissions-copy";
import type { CapabilityGrant } from "../../lib/types";
import { PermissionsScreen } from "./permissions";
import { aheadByHours } from "../../lib/test-clock";
import { setField } from "../../../test/set-field";

function grant(over: Partial<CapabilityGrant> = {}): CapabilityGrant {
  return {
    id: "11111111-1111-1111-1111-111111111111",
    subject_type: "user",
    subject: "alice@corp.example",
    capability: "egress_host",
    value: "*.github.com",
    effect: "allow",
    created_at: aheadByHours(-1),
    created_by: "admin",
    ...over,
  };
}

function renderScreen() {
  return render(
    <MemoryRouter>
      <PermissionsScreen />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  toastError.mockClear();
  getPermissionsMock.mockReset().mockResolvedValue({ grants: [], enforcement: {} });
  upsertGrantMock.mockReset();
  deleteGrantMock.mockReset();
  putEnforcementMock.mockReset();
  listPeopleMock.mockReset().mockResolvedValue({ people: [] });
  listUserTypesMock.mockReset().mockResolvedValue([]);
});

describe("PermissionsScreen — the grant table", () => {
  it("renders who/capability/value/effect, allow amber and deny red — never a success tone", async () => {
    getPermissionsMock.mockResolvedValue({
      grants: [
        grant(),
        grant({ id: "22222222-2222-2222-2222-222222222222", subject_type: "all", subject: "", capability: "secret", value: "GITHUB_TOKEN" }),
        grant({ id: "33333333-3333-3333-3333-333333333333", subject_type: "group", subject: "wardyn.contractors", effect: "deny", value: "registry.npmjs.org" }),
      ],
      enforcement: {},
    });
    renderScreen();

    await screen.findByText("*.github.com");
    expect(screen.getByText(PERM.PRECEDENCE)).toBeInTheDocument();
    expect(screen.getByText(PERM.GRANT_IS_NOT_SUCCESS)).toBeInTheDocument();
    for (const col of [PERM.COL_WHO, PERM.COL_CAPABILITY, PERM.COL_VALUE, PERM.COL_EFFECT, PERM.COL_ADDED]) {
      expect(screen.getByRole("columnheader", { name: col })).toBeInTheDocument();
    }
    // Scoped to the table: the add form's Who/Effect segments carry the same
    // words, and it is the ROW's tone that the honesty rule is about.
    const table = screen.getByRole("table");
    expect(within(table).getByText(PERM.SUBJECT_ALL)).toBeInTheDocument();
    expect(within(table).getByText(PERM.SUBJECT_GROUP)).toBeInTheDocument();
    const allow = within(table).getAllByText(PERM.EFFECT_ALLOW)[0];
    expect(allow.className).toContain("warning");
    expect(allow.className).not.toContain("success");
    expect(within(table).getByText(PERM.EFFECT_DENY).className).toContain("danger");
  });

  // 0.8: a row naming a user type reads "User type" beside the type's name —
  // the name the picker offers — not its id or the raw wire token.
  it("a user type row renders the User type chip and the type's name", async () => {
    listUserTypesMock.mockResolvedValue([{ id: "portfolio-manager", name: "Portfolio manager" }]);
    getPermissionsMock.mockResolvedValue({
      grants: [grant({ subject_type: "user_type", subject: "portfolio-manager", effect: "deny" })],
      enforcement: {},
    });
    renderScreen();

    const table = await screen.findByRole("table");
    expect(within(table).getByText(PERM.SUBJECT_USER_TYPE)).toBeInTheDocument();
    expect(await within(table).findByText("Portfolio manager")).toBeInTheDocument();
    expect(within(table).queryByText("portfolio-manager")).toBeNull();
    expect(within(table).queryByText("user_type")).toBeNull();

    // The remove confirmation names it the same way.
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(table).getByRole("button", { name: new RegExp(PERM.REMOVE) }));
    expect(await screen.findByText(PERM.REMOVE_CONFIRM("Portfolio manager"))).toBeInTheDocument();
  });

  it("a user type the list no longer holds still reads by its id", async () => {
    getPermissionsMock.mockResolvedValue({
      grants: [grant({ subject_type: "user_type", subject: "contractor", effect: "deny" })],
      enforcement: {},
    });
    renderScreen();
    const table = await screen.findByRole("table");
    expect(await within(table).findByText("contractor")).toBeInTheDocument();
  });

  // A grant markInertGrants flagged Inert on the
  // wire (a pre-canonicalization value that can never match) must not render
  // as an ordinary red Deny/amber Allow chip — a rule that has never fired,
  // and never will until re-saved, would read as an active one.
  it("an inert grant renders a neutral Inert chip, never its effect's amber/red tone", async () => {
    getPermissionsMock.mockResolvedValue({
      grants: [grant({ value: "STRIPE_LIVE_KEY", inert: true })],
      enforcement: {},
    });
    renderScreen();

    const table = await screen.findByRole("table");
    expect(within(table).getByText(PERM_EXTRA.INERT_CHIP)).toBeInTheDocument();
    expect(within(table).queryByText(PERM.EFFECT_ALLOW)).not.toBeInTheDocument();
    expect(within(table).queryByText(PERM.EFFECT_DENY)).not.toBeInTheDocument();
  });

  // Negative control: an ordinary (non-inert) grant is untouched by the inert-grant flag
  // fix — same test as above, absent `inert`.
  it("a grant without the inert marker renders as today", async () => {
    getPermissionsMock.mockResolvedValue({ grants: [grant()], enforcement: {} });
    renderScreen();

    const table = await screen.findByRole("table");
    expect(within(table).getByText(PERM.EFFECT_ALLOW)).toBeInTheDocument();
    expect(within(table).queryByText(PERM_EXTRA.INERT_CHIP)).not.toBeInTheDocument();
  });

  it("removing a grant confirms with the subject named, then deletes it", async () => {
    getPermissionsMock.mockResolvedValue({ grants: [grant()], enforcement: {} });
    deleteGrantMock.mockResolvedValue(undefined);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText("*.github.com");
    await user.click(screen.getByRole("button", { name: `${PERM.REMOVE} ${KIND.egress_host.label} *.github.com` }));

    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(PERM.REMOVE_CONFIRM("alice@corp.example"))).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: PERM.REMOVE }));

    await waitFor(() => expect(deleteGrantMock).toHaveBeenCalledWith(grant().id));
  });
});

describe("PermissionsScreen — add a grant", () => {
  it("the value label and hint follow the chosen capability", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    expect(screen.getByLabelText(KIND.egress_host.valueLabel)).toBeInTheDocument();
    expect(screen.getByText(KIND.egress_host.valueHint)).toBeInTheDocument();

    await user.click(screen.getByRole("combobox", { name: PERM.FIELD_CAPABILITY }));
    await user.click(await screen.findByRole("option", { name: KIND.image.label }));

    expect(screen.getByLabelText(KIND.image.valueLabel)).toBeInTheDocument();
    expect(screen.getByText(KIND.image.valueHint)).toBeInTheDocument();
  });

  // 0.7.2: the seventh kind renders off the same CAPABILITY_KINDS/KIND data
  // every other kind does — a provider row id is the grant's value, and the
  // hint says so (KindCopy, wired here with no screen code of its own).
  it("workspace_provider renders with its own KindCopy", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    await user.click(screen.getByRole("combobox", { name: PERM.FIELD_CAPABILITY }));
    await user.click(await screen.findByRole("option", { name: KIND.workspace_provider.label }));

    expect(screen.getByLabelText(KIND.workspace_provider.valueLabel)).toBeInTheDocument();
    expect(screen.getByText(KIND.workspace_provider.valueHint)).toBeInTheDocument();
  });

  it("the Who hint follows the subject type, and 'all' drops the subject field", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    expect(screen.getByText(PERM.HINT_USER)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_GROUP }));
    expect(screen.getByText(PERM.HINT_GROUP)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_ALL }));
    expect(screen.getByText(PERM.HINT_ALL)).toBeInTheDocument();
    expect(screen.queryByLabelText(PERM.FIELD_WHO)).toBeNull();
  });

  // A user type is a bounded, admin-authored set — the Who field
  // switches from free text to a closed picker of the org's types, and the
  // submitted subject is the picked type's id.
  it("User type swaps the Who input for a closed picker of the org's types", async () => {
    listUserTypesMock.mockResolvedValue([
      { id: "portfolio-manager", name: "Portfolio manager", description: "", priority: 10, built_in: false, created_at: "", updated_at: "" },
    ]);
    upsertGrantMock.mockResolvedValue({ grant: grant(), updated: false });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_USER_TYPE }));
    expect(screen.getByText(PERM.HINT_USER_TYPE)).toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: PERM.FIELD_WHO })).toBeNull();

    await user.click(screen.getByRole("combobox", { name: PERM.FIELD_WHO }));
    await user.click(await screen.findByRole("option", { name: "Portfolio manager" }));
    setField(screen.getByLabelText(KIND.egress_host.valueLabel), "*.github.com");
    await user.click(screen.getByRole("button", { name: PERM.ADD_CTA }));

    await waitFor(() =>
      expect(upsertGrantMock).toHaveBeenCalledWith(
        expect.objectContaining({ subject_type: "user_type", subject: "portfolio-manager" }),
      ),
    );
  });

  // A deny at the user_type tier is a wall — the form asks first.
  it("a deny for a user type asks to confirm before it is written", async () => {
    listUserTypesMock.mockResolvedValue([
      { id: "portfolio-manager", name: "Portfolio manager", description: "", priority: 10, built_in: false, created_at: "", updated_at: "" },
    ]);
    upsertGrantMock.mockResolvedValue({ grant: grant(), updated: false });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_USER_TYPE }));
    await user.click(screen.getByRole("combobox", { name: PERM.FIELD_WHO }));
    await user.click(await screen.findByRole("option", { name: "Portfolio manager" }));
    setField(screen.getByLabelText(KIND.egress_host.valueLabel), "*.github.com");
    await user.click(screen.getByRole("button", { name: PERM.EFFECT_DENY }));
    await user.click(screen.getByRole("button", { name: PERM.ADD_CTA }));

    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(PERM.TYPE_DENY_TITLE)).toBeInTheDocument();
    expect(within(dialog).getByText(PERM.TYPE_DENY_BODY)).toBeInTheDocument();
    expect(upsertGrantMock).not.toHaveBeenCalled();

    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(upsertGrantMock).not.toHaveBeenCalled();

    await user.click(screen.getByRole("button", { name: PERM.ADD_CTA }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: PERM.ADD_CTA }));
    await waitFor(() =>
      expect(upsertGrantMock).toHaveBeenCalledWith(
        expect.objectContaining({ subject_type: "user_type", subject: "portfolio-manager", effect: "deny" }),
      ),
    );
  });

  it("a deny for a person is written without the type wall's confirm", async () => {
    upsertGrantMock.mockResolvedValue({ grant: grant(), updated: false });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    setField(screen.getByRole("textbox", { name: PERM.FIELD_WHO }), "alice@corp.example");
    setField(screen.getByLabelText(KIND.egress_host.valueLabel), "*.github.com");
    await user.click(screen.getByRole("button", { name: PERM.EFFECT_DENY }));
    await user.click(screen.getByRole("button", { name: PERM.ADD_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalled());
    expect(screen.queryByText(PERM.TYPE_DENY_TITLE)).toBeNull();
  });

  // Typed text carried into the type picker would post an id nobody can see.
  it("switching Who to User type clears the typed subject", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    setField(screen.getByRole("textbox", { name: PERM.FIELD_WHO }), "alice@corp.example");
    setField(screen.getByLabelText(KIND.egress_host.valueLabel), "*.github.com");
    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_USER_TYPE }));
    expect(screen.getByRole("button", { name: PERM.ADD_CTA })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: PERM.SUBJECT_USER }));
    expect(screen.getByRole("textbox", { name: PERM.FIELD_WHO })).toHaveValue("");
  });

  it("submits the natural key + effect, and says so when the upsert only updated one", async () => {
    upsertGrantMock.mockResolvedValue({ grant: grant(), updated: true });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(PERM.ADD_TITLE);
    setField(screen.getByLabelText(PERM.FIELD_WHO), "alice@corp.example");
    setField(screen.getByLabelText(KIND.egress_host.valueLabel), "*.github.com");
    await user.click(screen.getByRole("button", { name: PERM.EFFECT_DENY }));
    await user.click(screen.getByRole("button", { name: PERM.ADD_CTA }));

    await waitFor(() =>
      expect(upsertGrantMock).toHaveBeenCalledWith({
        subject_type: "user",
        subject: "alice@corp.example",
        capability: "egress_host",
        value: "*.github.com",
        effect: "deny",
      }),
    );
    expect(await screen.findByText(PERM.DUPLICATE)).toBeInTheDocument();
  });
});
