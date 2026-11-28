/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The replay on a change's page: the numbers it is given, the basis line beside them, the runs it lists, and nothing at
// all when the assistant is off or the change has no host rules to compare.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantReplay } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { BOUNDARY_DRY_RUN } from "../../../lib/boundary-copy";
import { aheadByHours } from "../../../lib/test-clock";
import type { GovernanceChange } from "../../../lib/types";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { ReviewReplayPanel } from "./review-replay-panel";

const replay = vi.spyOn(assistant, "postReplay");

const CHANGE: GovernanceChange = {
  id: "c1",
  target_kind: "governance_unit",
  op: "update",
  target_key: "u-1",
  state: "pending",
  proposed_by: "rory@example.com",
  proposed_at: aheadByHours(-2),
  expires_at: aheadByHours(20),
  diff: { before: { name: "Payments" }, after: { name: "Payments" }, changed: [] },
};

const ANSWER: AssistantReplay = {
  RunsInScope: 412,
  RunsCounted: 412,
  Truncated: false,
  WouldRefuse: 2,
  WouldAllow: 9,
  NotComparable: 0,
  Hosts: [
    { Host: "settle.partner-a.example", Runs: 5, Today: "deny", Under: "allow", RunsChanged: 5 },
    { Host: "settle.partner-b.example", Runs: 4, Today: "deny", Under: "allow", RunsChanged: 4 },
    { Host: "old.partner.example", Runs: 2, Today: "allow", Under: "deny", RunsChanged: 2 },
  ],
  Runs: [
    { RunID: "aaaaaaaa-1111", Owner: "sam@example.com", CreatedAt: aheadByHours(-72), Hosts: ["settle.partner-a.example"] },
    { RunID: "bbbbbbbb-2222", Owner: "svc-settlement", CreatedAt: aheadByHours(-216), Hosts: ["old.partner.example"] },
  ],
  computed: true,
  basis: "proposed_rules_only",
};

const show = () =>
  render(
    <MemoryRouter>
      <ReviewReplayPanel change={CHANGE} />
    </MemoryRouter>,
  );

// Lets the answer, or the refusal, reach the panel before anything is asserted about what it did not show.
const settle = () =>
  act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

beforeEach(() => replay.mockReset().mockResolvedValue(ANSWER));
afterEach(cleanup);

describe("the replay on a change's page", () => {
  it("asks about the change by its id, with no payload of the console's own", async () => {
    show();
    await screen.findByTestId("review-replay");
    expect(replay).toHaveBeenCalledTimes(1);
    expect(replay.mock.calls[0][0]).toEqual({ target_kind: "change", target: "c1" });
    expect(replay.mock.calls[0][0]).not.toHaveProperty("draft");
  });

  it("renders the numbers it is given, in the sentence and the tiles", async () => {
    show();
    const panel = await screen.findByTestId("review-replay");
    expect(within(panel).getByText(T.REPLAY_TITLE("Payments"))).toBeInTheDocument();
    expect(within(panel).getByText(T.REPLAY_SENTENCE(9, 2, 2))).toBeInTheDocument();
    expect(within(panel).getByText("412")).toBeInTheDocument();
    expect(within(panel).getByText(T.REPLAY_TILE_ALLOWED).previousSibling).toHaveTextContent("9");
    expect(within(panel).getByText(T.REPLAY_TILE_REFUSED).previousSibling).toHaveTextContent("2");
  });

  it("shows the basis line whenever counts show", async () => {
    show();
    expect(await screen.findByTestId("review-replay-basis")).toHaveTextContent(T.REPLAY_BASIS);
  });

  it("lists the runs it was given with their owner, age, and what each side decides", async () => {
    show();
    const panel = await screen.findByTestId("review-replay");
    const headers = within(panel).getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers).toEqual([T.REPLAY_RUN, T.REPLAY_OWNER, T.REPLAY_STARTED, BOUNDARY_DRY_RUN.TODAY, BOUNDARY_DRY_RUN.AFTER]);
    const rows = within(panel).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("sam@example.com");
    expect(rows[0]).toHaveTextContent(T.REPLAY_REFUSED_AT("settle.partner-a.example"));
    expect(rows[0]).toHaveTextContent(T.REPLAY_ALLOWED);
    expect(within(rows[0]).getByRole("link")).toHaveAttribute("href", "/runs/aaaaaaaa-1111");
    expect(rows[1]).toHaveTextContent("svc-settlement");
  });

  it("words one run and one host in the singular, and names no hosts when the change allows none", () => {
    expect(T.REPLAY_SENTENCE(1, 1, 1)).toBe("1 run refused today at the 1 new host would be allowed; 1 allowed today would be refused.");
    expect(T.REPLAY_SENTENCE(4, 0, 2)).toBe("4 runs refused today would be allowed; 2 allowed today would be refused.");
  });

  it("renders nothing when the answer has no host rules to compare", async () => {
    replay.mockResolvedValue({ ...ANSWER, computed: false });
    const { container } = show();
    await vi.waitFor(() => expect(replay).toHaveBeenCalled());
    await settle();
    expect(container).toBeEmptyDOMElement();
  });

  it("renders nothing when the assistant is off, and the server's sentence for any other refusal", async () => {
    replay.mockImplementation(() => Promise.reject(new HttpError(403, "The assistant is off.", "assistant_off")));
    const off = show();
    await vi.waitFor(() => expect(replay).toHaveBeenCalled());
    await settle();
    expect(off.container).toBeEmptyDOMElement();
    off.unmount();
    replay.mockImplementation(() => Promise.reject(new Error("Could not read the run history.")));
    show();
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not read the run history.");
  });
});
