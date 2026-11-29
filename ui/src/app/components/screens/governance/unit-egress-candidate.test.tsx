/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => ({ put: vi.fn(), del: vi.fn() }));
vi.mock("../../../lib/api/egress-candidate", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/egress-candidate")>("../../../lib/api/egress-candidate");
  return { ...actual, putUnitEgressCandidate: api.put, deleteUnitEgressCandidate: api.del };
});

import { HttpError } from "../../../lib/api/core";
import type { GovernanceUnit } from "../../../lib/api/governance";
import { aheadByHours } from "../../../lib/test-clock";
import { EGRESS_CANDIDATE as C } from "../../wardyn/copy/egress-candidate";
import { OperatorProvider } from "../../wardyn/operator-context";
import { UnitEgressCandidate, candidateLines } from "./unit-egress-candidate";

const REV = "sha256:9f3a1c07d2be5a6b7c8d9e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d";
const unit = (over: Partial<GovernanceUnit> = {}): GovernanceUnit => ({
  id: "p1",
  name: "Payments",
  ceiling: { allowed_domains: [], first_use_approval: "deny_with_review", min_confinement_class: "CC2" },
  limits: {},
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
  ...over,
});
const withList = (domains: string[]) =>
  unit({ egress_candidate: { revision: REV, allowed_domains: domains, set_by: "sec@corp.example", set_at: aheadByHours(-1) } });

afterEach(() => {
  cleanup();
  api.put.mockReset();
  api.del.mockReset();
});

describe("the candidate egress list editor", () => {
  it("shows the approved copy, the list and its revision as 12 characters", () => {
    render(<UnitEgressCandidate profile={withList(["a.example", "*.b.example"])} disabled={false} />);
    expect(screen.getByText(C.TITLE)).toBeTruthy();
    expect(screen.getByText(C.LEAD)).toBeTruthy();
    expect((screen.getByLabelText(C.HOSTS_LABEL) as HTMLTextAreaElement).value).toBe("a.example\n*.b.example");
    expect(screen.getByTestId("egress-candidate-revision").textContent).toBe("9f3a1c07d2be");
    expect(screen.getByText(C.REVISION_HINT)).toBeTruthy();
  });

  it("sends [] for an emptied list", async () => {
    const onChanged = vi.fn();
    api.put.mockResolvedValue({});
    render(<UnitEgressCandidate profile={withList(["a.example"])} disabled={false} onChanged={onChanged} />);
    await userEvent.clear(screen.getByLabelText(C.HOSTS_LABEL));
    await userEvent.click(screen.getByRole("button", { name: C.SAVE }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(api.put).toHaveBeenCalledWith("p1", []);
  });

  it("sends one entry per non-empty line, trimmed", () => {
    expect(candidateLines(" a.example \n\n*.b.example:8443\n")).toEqual(["a.example", "*.b.example:8443"]);
    expect(candidateLines("")).toEqual([]);
  });

  it("clears with DELETE, and Clear is off with no list", async () => {
    api.del.mockResolvedValue(undefined);
    const { unmount } = render(<UnitEgressCandidate profile={withList(["a.example"])} disabled={false} />);
    await userEvent.click(screen.getByRole("button", { name: C.CLEAR }));
    await waitFor(() => expect(api.del).toHaveBeenCalledWith("p1"));
    expect(api.put).not.toHaveBeenCalled();
    unmount();
    render(<UnitEgressCandidate profile={unit()} disabled={false} />);
    expect((screen.getByRole("button", { name: C.CLEAR }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("shows the server's refusal", async () => {
    api.put.mockRejectedValue(new HttpError(400, 'allowed_domains: "a.example" is listed twice', "egress_candidate_invalid"));
    render(<UnitEgressCandidate profile={unit()} disabled={false} />);
    await userEvent.type(screen.getByLabelText(C.HOSTS_LABEL), "a.example");
    await userEvent.click(screen.getByRole("button", { name: C.SAVE }));
    expect((await screen.findByRole("alert")).textContent).toContain("listed twice");
  });

  it("lets a unit admin of the unit edit a profile that is read only to them, and no one else", () => {
    const { unmount } = render(
      <OperatorProvider operator={false} unitAdminOf={[{ unit_id: "p1", unit_name: "Payments" }]}>
        <UnitEgressCandidate profile={withList(["a.example"])} profiles={[withList(["a.example"])]} disabled />
      </OperatorProvider>,
    );
    expect(screen.getByRole("button", { name: C.SAVE })).toBeTruthy();
    unmount();
    render(<UnitEgressCandidate profile={withList(["a.example"])} disabled />);
    expect(screen.queryByRole("button", { name: C.SAVE })).toBeNull();
  });
});
