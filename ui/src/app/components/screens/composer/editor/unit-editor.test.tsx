/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The unit editor: A's part cards and checks, and a propose button that is offered only for a draft the server has
// judged valid, that carries the accepted parts and nothing else, and that names the session. Timers are fully fake.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantChecks } from "../../../../lib/api/assistant";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { governance } from "../../../../lib/api/governance";
import { CHANGES } from "../../../../lib/governance-copy";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { RAIL_CHECK } from "../../../wardyn/copy/new-run-rail";
import { releaseEdits } from "./edit-queue";
import type { EditorProposal } from "./run-editor";
import { UnitEditor } from "./unit-editor";
import { aheadByHours } from "../../../../lib/test-clock";

const NAME = { section: "name", value: "Payments" };
const CEILING = { section: "ceiling", value: { allowed_domains: ["github.com"] } };
const PROPOSAL: EditorProposal = { parts: [NAME, CEILING], dropped: [] };
const VALID: AssistantChecks = { valid: true, errors: [], review: { verdict: "narrows_held" }, risk: null, approvals_needed: 2, dropped: [] };
const edits = vi.spyOn(assistant, "postEdits");
const checks = vi.spyOn(assistant, "postChecks");
const fetchMock = vi.fn();
const read = vi.spyOn(governance, "getGovernance");
// The unit as it is stored: the save replaces its ceiling and limits, so what the person leaves alone must come from here.
const STORED = { id: "u1", name: "Payments", ceiling: { allowed_domains: ["stored.example"] }, limits: { max_concurrent_runs: 3 } };
let next = 0;

beforeEach(() => {
  next++;
  vi.useFakeTimers();
  edits.mockReset().mockResolvedValue({ seq: 1 });
  checks.mockReset().mockResolvedValue(VALID);
  read.mockReset().mockResolvedValue({ profiles: [STORED], assignments: [] } as never);
  fetchMock.mockReset().mockResolvedValue(new Response(JSON.stringify({ unit: { id: "u1" }, warnings: [] }), { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  setExpectedPrincipal("alice@example.com");
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  setExpectedPrincipal("");
});

const SESSION = () => `s-unit-${next}`;
const tree = (proposal: EditorProposal) => (
  <MemoryRouter>
    <UnitEditor proposal={proposal} sessionId={SESSION()} target={{ kind: "unit", id: "u1" }} />
  </MemoryRouter>
);
const card = (section: string) => document.querySelector(`[data-testid=composer-part][data-section=${section}]`) as HTMLElement;
const press = (section: string, name: string) => fireEvent.click(Array.from(card(section).querySelectorAll("button")).find((b) => b.textContent === name) as HTMLButtonElement);
const open = async (proposal: EditorProposal = PROPOSAL) => {
  const view = render(tree(proposal));
  await settle();
  return view;
};
const settle = async (ms = 0) => {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
};
const proposeButton = () => screen.getByRole("button", { name: T.PROPOSE_CHANGE });
const sentBody = () => JSON.parse((fetchMock.mock.calls[0][1] as RequestInit).body as string) as Record<string, unknown>;

describe("the unit editor's save", () => {
  it("proposes only the parts the person accepted, never a proposed one", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(sentBody()).toEqual({ name: "Payments", ceiling: STORED.ceiling, limits: STORED.limits });
    expect(card("ceiling")).toHaveAttribute("data-status", "proposed");
  });

  it("asks the server's checks about this unit, and shows the hold line with the server's count", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(checks).toHaveBeenCalledWith({ target_kind: "unit", target: "u1", draft: { name: "Payments", ceiling: STORED.ceiling, limits: STORED.limits } }, expect.anything());
    expect(screen.getByText(T.HELD_FOR(2))).toBeInTheDocument();
  });

  it("names the session on the save", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(new Headers((fetchMock.mock.calls[0][1] as RequestInit).headers).get("X-Wardyn-Assistant-Session")).toBe(SESSION());
  });

  it("offers nothing to press before the checks answer, and again after a change until they answer for it", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    expect(proposeButton()).toBeDisabled();
    await settle(200);
    expect(proposeButton()).toBeDisabled();
    await settle(200);
    expect(proposeButton()).toBeEnabled();
    let answer: (c: AssistantChecks) => void = () => undefined;
    checks.mockImplementationOnce(() => new Promise<AssistantChecks>((ok) => (answer = ok)));
    press("ceiling", T.PART_ACCEPT);
    expect(proposeButton()).toBeDisabled();
    await settle(400);
    expect(proposeButton()).toBeDisabled();
    await act(async () => answer(VALID));
    expect(proposeButton()).toBeEnabled();
  });

  it("offers nothing when the server found the draft invalid, or could not check it", async () => {
    checks.mockResolvedValueOnce({ ...VALID, valid: false, errors: [{ field: "name", message: "A unit needs a name." }] });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(screen.getByTestId("composer-check-errors")).toHaveTextContent("A unit needs a name.");
    expect(proposeButton()).toBeDisabled();
    checks.mockRejectedValueOnce(new Error("Could not run the checks."));
    press("ceiling", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeDisabled();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("offers nothing while the checks say a host was left out", async () => {
    checks.mockResolvedValue({ ...VALID, dropped: [{ host: "x.example", code: "outside_ceiling", unit: "Payments", admin_change_approvals: 2 }] });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeDisabled();
  });

  it("offers nothing while the checks say a field the draft sets was narrowed, and allows a default the server filled in", async () => {
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "name", code: "clamped", unit: "Payments", admin_change_approvals: 0 }] });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeDisabled();
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "contact", code: "clamped", unit: "Payments", admin_change_approvals: 0 }] });
    press("ceiling", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeEnabled();
  });

  it("goes out with nothing after an edit post failed, and says why in the server's words", async () => {
    edits.mockRejectedValue(new Error("The session could not take that edit."));
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeEnabled();
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain("The session could not take that edit.");
    expect(proposeButton()).toBeEnabled();
  });

  it("sends a failed edit again once before it saves, and goes out when that one is taken", async () => {
    edits.mockRejectedValueOnce(new Error("The session could not take that edit.")).mockResolvedValue({ seq: 2 });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(edits).toHaveBeenCalledTimes(2);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(screen.queryByText("The session could not take that edit.")).toBeNull();
  });

  it("waits for an edit still in flight, then goes out with the draft it posted", async () => {
    let taken: (v: { seq: number }) => void = () => undefined;
    edits.mockImplementation(() => new Promise((ok) => (taken = ok)));
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
    await act(async () => taken({ seq: 1 }));
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("offers Check again after a failed check, and the save once that check answers", async () => {
    checks.mockRejectedValueOnce(new Error("Could not run the checks."));
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: RAIL_CHECK.BUTTON }));
    await settle(400);
    expect(proposeButton()).toBeEnabled();
  });

  it("shows today's submitted note when the change is held", async () => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify({ pending_change: { id: "c1", target_kind: "governance_unit", op: "update", target_key: "u1", state: "pending" } }), { status: 202 }));
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(screen.getByText(CHANGES.SUBMITTED_TITLE)).toBeInTheDocument();
  });

  it("keeps what the person accepted when a newer proposal arrives", async () => {
    const view = await open();
    press("name", T.PART_ACCEPT);
    view.rerender(tree({ parts: [NAME, { section: "limits", value: {} }], dropped: [] }));
    expect(card("name")).toHaveAttribute("data-status", "accepted");
    expect(card("limits")).toHaveAttribute("data-status", "proposed");
    expect(card("ceiling")).toBeNull();
  });
});

describe("the unit editor lays the draft over the stored unit", () => {
  it("keeps the stored limits and ceiling when only the name is accepted, in the checks and in the save", async () => {
    await open({ parts: [{ section: "name", value: "Payments 2" }], dropped: [] });
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(sentBody()).toEqual({ name: "Payments 2", ceiling: STORED.ceiling, limits: STORED.limits });
    expect(checks.mock.calls[0][0]).toMatchObject({ draft: { name: "Payments 2", limits: STORED.limits } });
  });

  it("lets an accepted ceiling replace the stored one and still carries the stored limits", async () => {
    await open();
    press("ceiling", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(sentBody()).toEqual({ name: "Payments", ceiling: CEILING.value, limits: STORED.limits });
  });

  it("says why when the unit is not in the list, and offers nothing", async () => {
    read.mockResolvedValue({ profiles: [], assignments: [] } as never);
    await open();
    expect(screen.getByRole("alert")).toHaveTextContent(T.UNIT_MISSING);
    expect(screen.queryByTestId("composer-run-editor")).toBeNull();
  });
});

describe("a unit that moved after the draft read it", () => {
  const TIGHTER = { ...STORED, limits: { max_concurrent_runs: 1 } };

  it("sends nothing for a name-only save, says the unit changed, and saves once the checks have run on the new limits", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    // Another administrator tightened the quota after the draft read the unit.
    read.mockResolvedValue({ profiles: [TIGHTER], assignments: [] } as never);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain(T.UNIT_CHANGED);
    // The draft is judged again on the unit as it is now, and only then is a save offered.
    expect(proposeButton()).toBeDisabled();
    await settle(400);
    expect(checks).toHaveBeenLastCalledWith({ target_kind: "unit", target: "u1", draft: { name: "Payments", ceiling: STORED.ceiling, limits: TIGHTER.limits } }, expect.anything());
    expect(proposeButton()).toBeEnabled();
    fireEvent.click(proposeButton());
    await settle();
    expect(sentBody()).toEqual({ name: "Payments", ceiling: STORED.ceiling, limits: TIGHTER.limits });
  });

  it("checks the draft again when the unit was moved under another parent, whose walls its overlay is judged against", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    read.mockResolvedValue({ profiles: [{ ...STORED, parent_id: "u0" }], assignments: [] } as never);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain(T.UNIT_CHANGED);
    expect(proposeButton()).toBeDisabled();
  });

  it("names the version of the read that found the unit as checked, so a change landing after it is refused", async () => {
    const older = aheadByHours(-48);
    const newer = aheadByHours(-24);
    read.mockResolvedValue({ profiles: [{ ...STORED, updated_at: older }], assignments: [] } as never);
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    // Someone saved the unit since, changing nothing the draft carries: the save names the newer version.
    read.mockResolvedValue({ profiles: [{ ...STORED, updated_at: newer }], assignments: [] } as never);
    fireEvent.click(proposeButton());
    await settle();
    expect(sentBody()).toEqual({ name: "Payments", ceiling: STORED.ceiling, limits: STORED.limits, expected_updated_at: newer });
  });

  it("sends nothing for a unit deleted after the draft read it, and says so as it does for one that changed", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    read.mockResolvedValue({ profiles: [], assignments: [] } as never);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain(T.UNIT_DELETED);
    expect(proposeButton()).toBeDisabled();
  });

  it.each([
    ["saved", "Someone saved this unit since you read it. Read it again, then make your change on what is there now."],
    ["deleted", "Someone deleted this unit since you read it, so nothing was saved. Create it again if it is still needed."],
  ])("shows the server's refusal for a unit %s after the last read, in its words, and marks nothing saved", async (_what, sentence) => {
    fetchMock.mockResolvedValue(new Response(JSON.stringify({ error: sentence, reason: "governance_unit_stale" }), { status: 409, headers: { "Content-Type": "application/json" } }));
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain(sentence);
    expect(screen.queryByText(T.SAVED)).toBeNull();
  });

  it("does not mind a change to a field the person accepted, which the save replaces anyway", async () => {
    await open();
    press("ceiling", T.PART_ACCEPT);
    await settle(400);
    read.mockResolvedValue({ profiles: [{ ...STORED, ceiling: { allowed_domains: ["elsewhere.example"] } }], assignments: [] } as never);
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(T.UNIT_CHANGED)).toBeNull();
  });
});

describe("what holds a unit's Propose back", () => {
  const HELD: [string, Record<string, unknown>][] = [
    ["a host the ceiling refused", { host: "x.example", code: "outside_ceiling", unit: "Payments", admin_change_approvals: 2 }],
    ["a field their grants leave out", { field: "image", code: "not_granted" }],
    ["a field the server refuses", { field: "ceiling", code: "invalid" }],
    ["a section the server does not know", { field: "bogus", code: "unknown_section" }],
    ["a field the draft sets that the server narrowed", { field: "name", code: "clamped", unit: "Payments", admin_change_approvals: 0 }],
    ["a code this list has not heard of", { field: "image", code: "something_new" }],
  ];
  it.each(HELD)("%s", async (_name, entry) => {
    checks.mockResolvedValue({ ...VALID, dropped: [entry as never] });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeDisabled();
    fireEvent.click(proposeButton());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does not hold for a default the server filled in on a field the draft does not set", async () => {
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "contact", code: "clamped", unit: "Payments", admin_change_approvals: 0 } as never] });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    expect(proposeButton()).toBeEnabled();
  });
});

describe("the save and the edits it follows", () => {
  it("goes out after the queued edit has landed, never before", async () => {
    const order: string[] = [];
    let taken: (v: { seq: number }) => void = () => undefined;
    edits.mockImplementation(() => new Promise((ok) => (taken = ok)));
    fetchMock.mockImplementation(async () => {
      order.push("save");
      return new Response(JSON.stringify({ unit: { id: "u1" }, warnings: [] }), { status: 200 });
    });
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    fireEvent.click(proposeButton());
    await settle();
    expect(order).toEqual([]);
    await act(async () => {
      order.push("edit");
      taken({ seq: 1 });
    });
    expect(order).toEqual(["edit", "save"]);
  });
});

describe("a save when End is taken during the last unit read", () => {
  const puts = () => fetchMock.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === "PUT").length;
  // The last read before the write is held, so End can be taken while it is out; it then answers with the same version.
  const heldRead = () => {
    let answer: () => void = () => undefined;
    read.mockImplementationOnce(() => new Promise((ok) => (answer = () => ok({ profiles: [STORED], assignments: [] } as never))));
    return () => answer();
  };

  it("sends no PUT once End is taken, and says the session ended", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    const answer = heldRead();
    fireEvent.click(proposeButton());
    await settle();
    // End succeeds: the screen retires the session's edits.
    releaseEdits(SESSION());
    await act(async () => answer());
    await settle();
    expect(puts()).toBe(0);
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toContain(T.ENDED);
  });

  it("sends exactly one PUT when End is not taken", async () => {
    await open();
    press("name", T.PART_ACCEPT);
    await settle(400);
    const answer = heldRead();
    fireEvent.click(proposeButton());
    await settle();
    await act(async () => answer());
    await settle();
    expect(puts()).toBe(1);
  });
});
