/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// "Available to → Only these → User": the admin picks a person from People and Add saves that person's sign-in id
// (principal); nothing typed is resolved on its own. A server warning names an entry no one can match and opens
// the search for it; an add never lifts a deny; every write of one add is made as the person who clicked; and an
// add held for a second person, or kept in a creation form, never reads as saved.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { aheadByHours } from "../../lib/test-clock";
import { HttpError, PendingChangeError, setExpectedPrincipal } from "../../lib/api/core";
import { CHANGES } from "../../lib/governance-copy";

const getAvailabilityMock = vi.fn();
const putAvailabilityMock = vi.fn();
const upsertGrantMock = vi.fn();
const deleteGrantMock = vi.fn();
vi.mock("../../lib/api/permissions", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/permissions")>("../../lib/api/permissions");
  return {
    ...actual,
    permissions: {
      ...actual.permissions,
      getAvailability: (...a: unknown[]) => getAvailabilityMock(...a),
      putAvailability: (...a: unknown[]) => putAvailabilityMock(...a),
      upsertGrant: (...a: unknown[]) => upsertGrantMock(...a),
      deleteGrant: (...a: unknown[]) => deleteGrantMock(...a),
      listUserTypes: async () => [],
    },
  };
});
const listPeopleMock = vi.fn();
vi.mock("../../lib/api/people", () => ({ people: { list: (...a: unknown[]) => listPeopleMock(...a) } }));

import { AVAILABILITY } from "../../lib/availability-copy";
import { AVAILABILITY_PEOPLE as P } from "../../lib/availability-people-copy";
import { PERM } from "../../lib/permissions-copy";
import { AvailabilityControl, AvailabilityDraft, type AvailabilityDraftValue } from "./availability-control";

const KIND = "model_provider";
const ID = "corp";
const person = (principal: string, email: string) => ({
  principal,
  email,
  issuer_kind: "sso",
  pre_created: false,
  active_sessions: 0,
  api_tokens: 0,
  ssh_keys: 0,
  credentials: 0,
  active_runs: 0,
});
const DANA = person("00u1a2b3c4", "dana@example.com");
const DANA_TWIN = person("00u-other", "dana@example.com");
const grant = (id: string, subject: string, subject_type: "user" | "user_type" = "user") => ({
  id,
  subject_type,
  subject,
  capability: KIND,
  value: ID,
  effect: "allow" as const,
  created_at: aheadByHours(-24),
});
const listed = (allowed_by = [grant("g1", "developer", "user_type")], warnings?: unknown[]) => ({
  kind: KIND,
  value: ID,
  restricted: true,
  allowed_by,
  ...(warnings && { warnings }),
});

beforeEach(() => {
  setExpectedPrincipal("alice");
  getAvailabilityMock.mockReset().mockResolvedValue(listed());
  putAvailabilityMock.mockReset();
  upsertGrantMock.mockReset().mockResolvedValue(undefined);
  deleteGrantMock.mockReset().mockResolvedValue(undefined);
  listPeopleMock.mockReset().mockResolvedValue({ people: [DANA] });
});
afterEach(() => setExpectedPrincipal(""));

const audience = () => screen.findByTestId("availability-audience");
async function typePerson(text: string) {
  const sub = await audience();
  await userEvent.click(within(sub).getByRole("button", { name: PERM.SUBJECT_USER }));
  await userEvent.type(within(sub).getByPlaceholderText(AVAILABILITY.ADD_PLACEHOLDER), text);
  return sub;
}
const add = async () => userEvent.click(within(await audience()).getByRole("button", { name: AVAILABILITY.ADD_CTA }));

describe("the person picker", () => {
  it("lists matches by email and sign-in id, says what Add grants, and saves the picked principal", async () => {
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("Dana@Example");
    const list = await screen.findByRole("list", { name: P.PEOPLE_LABEL });
    expect(listPeopleMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "Dana@Example" }));
    await userEvent.click(within(list).getByRole("button", { name: P.PERSON_OPTION(DANA.email, DANA.principal) }));
    expect(screen.getByTestId("availability-picked")).toHaveTextContent(P.PICKED(DANA.email, DANA.principal));
    expect(upsertGrantMock).not.toHaveBeenCalled();
    await add();
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock).toHaveBeenCalledWith(
      { subject_type: "user", subject: DANA.principal, capability: KIND, value: ID, effect: "allow", keep_deny: true },
      "alice",
    );
  });

  it("a typed email that is not picked is saved exactly as typed", async () => {
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("Dana@Example.com");
    await screen.findByRole("list", { name: P.PEOPLE_LABEL });
    expect(screen.getByText(P.TYPED)).toBeInTheDocument();
    await add();
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock.mock.calls[0][0].subject).toBe("Dana@Example.com");
  });

  it("two people with one email are both listed, and only the one picked is saved", async () => {
    listPeopleMock.mockResolvedValue({ people: [DANA, DANA_TWIN] });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("dana@");
    const list = await screen.findByRole("list", { name: P.PEOPLE_LABEL });
    expect(within(list).getAllByRole("button")).toHaveLength(2);
    await userEvent.click(within(list).getByRole("button", { name: P.PERSON_OPTION(DANA_TWIN.email, DANA_TWIN.principal) }));
    await add();
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock.mock.calls[0][0].subject).toBe(DANA_TWIN.principal);
  });

  it("People that can't be read list nothing, and Add still saves what was typed", async () => {
    listPeopleMock.mockRejectedValue(new Error("forbidden"));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("dana@example.com");
    await waitFor(() => expect(listPeopleMock).toHaveBeenCalled());
    expect(screen.queryByRole("list", { name: P.PEOPLE_LABEL })).toBeNull();
    await add();
    await waitFor(() => expect(upsertGrantMock.mock.calls[0]?.[0].subject).toBe("dana@example.com"));
  });

  it("a creation form keeps the picked principal in its draft, says nothing is saved yet, and writes nothing", async () => {
    const onChange = vi.fn();
    const draft: AvailabilityDraftValue = { restricted: true, audiences: [{ subject_type: "user_type", subject: "developer" }] };
    render(<AvailabilityDraft draft={draft} onChange={onChange} />);
    await typePerson("dana");
    await userEvent.click(await screen.findByRole("button", { name: P.PERSON_OPTION(DANA.email, DANA.principal) }));
    await add();
    await waitFor(() => expect(onChange).toHaveBeenCalled());
    expect(onChange.mock.calls[0][0].audiences).toContainEqual({ subject_type: "user", subject: DANA.principal });
    expect(screen.getByRole("status")).toHaveTextContent(P.DRAFT_ADDED);
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });
});

describe("the server's warnings", () => {
  it("name the entry and why, and Find the person searches People for it without writing anything", async () => {
    getAvailabilityMock.mockResolvedValue(listed([grant("g1", "dana")], [{ grant_id: "g1", subject: "dana", kind: "unknown_person" }]));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    const w = await screen.findByTestId("availability-warning");
    expect(w).toHaveTextContent(P.WARN.unknown_person("dana"));
    await userEvent.click(within(w).getByRole("button", { name: P.FIND }));
    expect(screen.getByPlaceholderText(AVAILABILITY.ADD_PLACEHOLDER)).toHaveValue("dana");
    expect(screen.getByRole("button", { name: PERM.SUBJECT_USER })).toHaveAttribute("aria-pressed", "true");
    expect(await screen.findByRole("list", { name: P.PEOPLE_LABEL })).toBeInTheDocument();
    expect(listPeopleMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "dana" }));
    expect(upsertGrantMock).not.toHaveBeenCalled();
    expect(deleteGrantMock).not.toHaveBeenCalled();
  });

  it.each([
    ["unverified_email", "dana@example.com"],
    ["several_people", "team@example.com"],
    ["email_unconfirmed", "kim@example.com"],
  ] as const)("a %s entry reads as its sentence", async (kind, subject) => {
    getAvailabilityMock.mockResolvedValue(listed([grant("g1", subject)], [{ grant_id: "g1", subject, kind }]));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    expect(await screen.findByTestId("availability-warning")).toHaveTextContent(P.WARN[kind](subject));
  });
});

describe("writes", () => {
  it("an add over a deny is refused, and the server's sentence shows under the adder", async () => {
    const sentence = "A deny for this subject on this resource already exists, so the allow was not added.";
    upsertGrantMock.mockRejectedValue(new HttpError(409, sentence, "capability_grant_deny_held"));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("walled@example.com");
    await add();
    expect(await screen.findByRole("alert")).toHaveTextContent(sentence);
    expect(screen.getByPlaceholderText(AVAILABILITY.ADD_PLACEHOLDER)).toHaveValue("walled@example.com");
  });

  it("an add held for a second person shows as submitted, never as added or saved", async () => {
    upsertGrantMock.mockRejectedValue(
      new PendingChangeError({
        id: "c1",
        target_kind: "capability_grant",
        op: "upsert",
        target_key: "k",
        state: "pending",
        proposed_by: "alice",
        proposed_at: aheadByHours(-1),
        expires_at: aheadByHours(20),
        diff: { changed: ["effect"] },
      }),
    );
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await typePerson("dana@example.com");
    await add();
    expect(await screen.findByText(CHANGES.SUBMITTED_TITLE)).toBeInTheDocument();
    expect(screen.queryByText(P.DRAFT_ADDED)).toBeNull();
    expect(screen.queryByRole("button", { name: AVAILABILITY.REMOVE_ARIA("dana@example.com") })).toBeNull();
  });

  it("a person change while the add is in flight leaves every write of it made as the person who clicked", async () => {
    getAvailabilityMock.mockResolvedValue({ kind: KIND, value: ID, restricted: false, allowed_by: [] });
    let release!: () => void;
    upsertGrantMock.mockImplementation(() => new Promise<void>((r) => (release = r)));
    putAvailabilityMock.mockResolvedValue({ kind: KIND, value: ID, restricted: true, allowed_by: [grant("g2", "dana@example.com")] });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await screen.findByText(AVAILABILITY.LABEL);
    await userEvent.click(screen.getByRole("radio", { name: AVAILABILITY.ONLY }));
    await typePerson("dana@example.com");
    await add();
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalled());
    setExpectedPrincipal("bob");
    release();
    await waitFor(() => expect(putAvailabilityMock).toHaveBeenCalled());
    expect(upsertGrantMock.mock.calls[0][1]).toBe("alice");
    expect(putAvailabilityMock).toHaveBeenCalledWith(KIND, ID, true, "alice");
  });

  it("a remove is made as the person who clicked", async () => {
    getAvailabilityMock.mockResolvedValue(listed([grant("g1", "developer", "user_type"), grant("g2", "00u1a2b3c4")]));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await userEvent.click(await screen.findByRole("button", { name: AVAILABILITY.REMOVE_ARIA("00u1a2b3c4") }));
    await waitFor(() => expect(deleteGrantMock).toHaveBeenCalledWith("g2", "alice"));
  });
});
