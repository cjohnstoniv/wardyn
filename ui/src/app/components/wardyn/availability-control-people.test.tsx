/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// "Available to → Only these → User": the adder saves the sign-in id (principal) a run matches, resolving a
// person's email through People; the server's warnings name an entry no one can match, and the fix replaces it
// with the principal the server named, new row first.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { aheadByHours } from "../../lib/test-clock";

const getAvailabilityMock = vi.fn();
const upsertGrantMock = vi.fn();
const deleteGrantMock = vi.fn();
vi.mock("../../lib/api/permissions", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/permissions")>("../../lib/api/permissions");
  return {
    ...actual,
    permissions: {
      ...actual.permissions,
      getAvailability: (...a: unknown[]) => getAvailabilityMock(...a),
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
const DANA = { principal: "00u1a2b3c4", email: "dana@example.com", issuer_kind: "sso", pre_created: false, active_sessions: 0, api_tokens: 0, ssh_keys: 0, credentials: 0, active_runs: 0 };
const grant = (id: string, subject: string) => ({
  id,
  subject_type: "user" as const,
  subject,
  capability: KIND,
  value: ID,
  effect: "allow" as const,
  created_at: aheadByHours(-24),
});

beforeEach(() => {
  getAvailabilityMock.mockReset();
  upsertGrantMock.mockReset().mockResolvedValue(undefined);
  deleteGrantMock.mockReset().mockResolvedValue(undefined);
  listPeopleMock.mockReset().mockResolvedValue({ people: [DANA] });
});

async function addPerson(typed: string) {
  const sub = await screen.findByTestId("availability-audience");
  await userEvent.click(within(sub).getByRole("button", { name: PERM.SUBJECT_USER }));
  await userEvent.type(within(sub).getByPlaceholderText(AVAILABILITY.ADD_PLACEHOLDER), typed);
  await userEvent.click(within(sub).getByRole("button", { name: AVAILABILITY.ADD_CTA }));
}

describe("the person adder", () => {
  it("saves the principal of the person whose email was typed, and says so", async () => {
    getAvailabilityMock.mockResolvedValue({ kind: KIND, value: ID, restricted: true, allowed_by: [grant("g1", "lee@example.com")] });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await addPerson("Dana@Example.com");
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalled());
    expect(listPeopleMock).toHaveBeenCalledWith(expect.objectContaining({ q: "Dana@Example.com" }));
    expect(upsertGrantMock.mock.calls[0][0]).toMatchObject({ subject_type: "user", subject: DANA.principal, capability: KIND, value: ID });
    expect(await screen.findByRole("status")).toHaveTextContent(P.SAVED_AS(DANA.principal, "Dana@Example.com"));
  });

  it("keeps a principal, a name that matches no one, and anything typed when People can't be read", async () => {
    getAvailabilityMock.mockResolvedValue({ kind: KIND, value: ID, restricted: true, allowed_by: [grant("g1", "lee@example.com")] });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await addPerson(DANA.principal);
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock.mock.calls[0][0].subject).toBe(DANA.principal);
    await addPerson("dana");
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(2));
    expect(upsertGrantMock.mock.calls[1][0].subject).toBe("dana");
    listPeopleMock.mockRejectedValue(new Error("forbidden"));
    await addPerson("dana@example.com");
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(3));
    expect(upsertGrantMock.mock.calls[2][0].subject).toBe("dana@example.com");
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("an email two people share is saved as typed", async () => {
    listPeopleMock.mockResolvedValue({ people: [DANA, { ...DANA, principal: "00u-other" }] });
    getAvailabilityMock.mockResolvedValue({ kind: KIND, value: ID, restricted: true, allowed_by: [grant("g1", "lee@example.com")] });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    await addPerson("dana@example.com");
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalled());
    expect(upsertGrantMock.mock.calls[0][0].subject).toBe("dana@example.com");
  });

  it("a creation form's draft holds the principal too", async () => {
    const onChange = vi.fn();
    const draft: AvailabilityDraftValue = { restricted: true, audiences: [{ subject_type: "user_type", subject: "developer" }] };
    render(<AvailabilityDraft draft={draft} onChange={onChange} />);
    await addPerson("dana@example.com");
    await waitFor(() => expect(onChange).toHaveBeenCalled());
    expect(onChange.mock.calls[0][0].audiences).toContainEqual({ subject_type: "user", subject: DANA.principal });
  });
});

describe("the server's warnings", () => {
  it("name an entry no one can match, with no fix to offer", async () => {
    getAvailabilityMock.mockResolvedValue({
      kind: KIND,
      value: ID,
      restricted: true,
      allowed_by: [grant("g1", "dana")],
      warnings: [{ grant_id: "g1", subject: "dana", kind: "unknown_person" }],
    });
    render(<AvailabilityControl kind={KIND} value={ID} />);
    const w = await screen.findByTestId("availability-warning");
    expect(w).toHaveTextContent(P.WARN_UNKNOWN("dana"));
    expect(within(w).queryByRole("button")).toBeNull();
  });

  it("an email sign-in doesn't vouch for offers its owner's principal, and the fix adds it before removing the old row", async () => {
    const before = {
      kind: KIND,
      value: ID,
      restricted: true,
      allowed_by: [grant("g1", "dana@example.com")],
      warnings: [{ grant_id: "g1", subject: "dana@example.com", kind: "unverified_email", principal: DANA.principal }],
    };
    getAvailabilityMock.mockResolvedValueOnce(before).mockResolvedValue({ kind: KIND, value: ID, restricted: true, allowed_by: [grant("g2", DANA.principal)] });
    const order: string[] = [];
    upsertGrantMock.mockImplementation(async (g: { subject: string }) => order.push(`add ${g.subject}`));
    deleteGrantMock.mockImplementation(async (id: string) => order.push(`delete ${id}`));
    render(<AvailabilityControl kind={KIND} value={ID} />);
    const w = await screen.findByTestId("availability-warning");
    expect(w).toHaveTextContent(P.WARN_UNVERIFIED_EMAIL("dana@example.com"));
    await userEvent.click(within(w).getByRole("button", { name: P.FIX(DANA.principal) }));
    await waitFor(() => expect(screen.queryByTestId("availability-warning")).toBeNull());
    expect(order).toEqual([`add ${DANA.principal}`, "delete g1"]);
  });
});
