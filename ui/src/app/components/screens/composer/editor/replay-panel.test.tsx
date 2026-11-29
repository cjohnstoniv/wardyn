/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The replay: nothing is asked until Simulate, the sentence and the drill-down come from the server's counts and say
// no more than they do, and an answer never outlives the draft it was asked for.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantReplay } from "../../../../lib/api/assistant";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { ReplayPanel } from "./replay-panel";
import { aheadByHours } from "../../../../lib/test-clock";

const NPM = { Host: "registry.npmjs.org", Runs: 9, Today: "allow", Under: "deny", RunsChanged: 9 };
const REPLAY: AssistantReplay = {
  RunsInScope: 412,
  RunsCounted: 412,
  Truncated: false,
  WouldRefuse: 9,
  WouldAllow: 1,
  NotComparable: 0,
  Hosts: [NPM, { Host: "cdn.example", Runs: 2, Today: "deny", Under: "allow", RunsChanged: 2 }],
  Runs: [
    { RunID: "11111111-aaaa-4000-8000-000000000001", Owner: "alice", CreatedAt: aheadByHours(-24), Hosts: ["registry.npmjs.org"] },
    { RunID: "22222222-aaaa-4000-8000-000000000002", Owner: "alice", CreatedAt: aheadByHours(-48), Hosts: ["cdn.example"] },
  ],
  computed: true,
  basis: "proposed_rules_only",
};
const replay = vi.spyOn(assistant, "postReplay");
const DRAFT = { allowed_domains: ["github.com"] };
const panel = (draft: Record<string, unknown> = DRAFT) => (
  <MemoryRouter>
    <ReplayPanel draft={draft} target={{ kind: "unit", id: "u1" }} />
  </MemoryRouter>
);
const simulate = () => fireEvent.click(screen.getByRole("button", { name: T.SIMULATE }));

beforeEach(() => {
  replay.mockReset().mockResolvedValue(REPLAY);
});
afterEach(cleanup);

describe("the replay", () => {
  it("asks nothing until Simulate, then asks for the draft's target", async () => {
    render(panel());
    expect(screen.getByText(T.SIMULATE_LEAD)).toBeInTheDocument();
    expect(replay).not.toHaveBeenCalled();
    simulate();
    expect(replay).toHaveBeenCalledWith({ target_kind: "unit", target: "u1", draft: DRAFT }, expect.anything());
    await screen.findByText(T.REPLAY_REFUSED(9, 412, "registry.npmjs.org"));
  });

  it("speaks only of a host the draft refuses and today's list does not, and lists only the runs that reached one", async () => {
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_REFUSED(9, 412, "registry.npmjs.org"));
    expect(screen.queryByText(T.REPLAY_REFUSED(2, 412, "cdn.example"))).toBeNull();
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("11111111");
    expect(rows[0]).toHaveTextContent("registry.npmjs.org");
    expect(screen.getByRole("link", { name: "11111111" })).toHaveAttribute("href", "/runs/11111111-aaaa-4000-8000-000000000001");
    expect(screen.getByText(T.REPLAY_OUTCOME)).toBeInTheDocument();
  });

  it("says nothing would be refused only when the server counted none", async () => {
    replay.mockResolvedValue({ ...REPLAY, WouldRefuse: 0, Hosts: [], Runs: null });
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_NONE(412));
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("shows a host refused on one port only, as the server counts it for two ports", async () => {
    const two = { Host: "reg.example", Runs: 1, Today: "allow", Under: "mixed", RunsChanged: 1 };
    replay.mockResolvedValue({ ...REPLAY, RunsInScope: 2, RunsCounted: 2, WouldRefuse: 1, WouldAllow: 0, Hosts: [two], Runs: [{ RunID: "33333333-aaaa-4000-8000-000000000003", Owner: "o", CreatedAt: aheadByHours(-24), Hosts: ["reg.example"] }] });
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_REFUSED_ANY(1, 2));
    expect(screen.getByText(T.REPLAY_REFUSED(1, 2, "reg.example"))).toBeInTheDocument();
    expect(screen.queryByText(T.REPLAY_NONE(2))).toBeNull();
    expect(screen.getByRole("link", { name: "33333333" })).toBeInTheDocument();
  });

  it("gives the server's overall count when no host line can say which way a host changed", async () => {
    const both = { Host: "both.example", Runs: 3, Today: "mixed", Under: "mixed", RunsChanged: 3 };
    replay.mockResolvedValue({ ...REPLAY, WouldRefuse: 2, Hosts: [both], Runs: [] });
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_REFUSED_ANY(2, 412));
    expect(screen.queryByText(T.REPLAY_NONE(412))).toBeNull();
  });

  it("heads with the server's total when one host is clear and another changes both ways, so no refusal is hidden", async () => {
    const clear = { Host: "reg.example", Runs: 1, Today: "allow", Under: "deny", RunsChanged: 1 };
    const both = { Host: "both.example", Runs: 1, Today: "mixed", Under: "mixed", RunsChanged: 1 };
    replay.mockResolvedValue({ ...REPLAY, WouldRefuse: 2, Hosts: [clear, both], Runs: [] });
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_REFUSED_ANY(2, 412));
    expect(screen.getByText(T.REPLAY_REFUSED(1, 412, "reg.example"))).toBeInTheDocument();
    expect(screen.queryByText(T.REPLAY_REFUSED(1, 412, "both.example"))).toBeNull();
  });

  it("says the draft has no host rules to compare, and how many runs were counted when the read was cut", async () => {
    replay.mockResolvedValue({ ...REPLAY, computed: false });
    const view = render(panel());
    simulate();
    await screen.findByText(T.REPLAY_NO_RULES);
    expect(screen.queryByText(T.REPLAY_NONE(412))).toBeNull();
    view.unmount();
    replay.mockResolvedValue({ ...REPLAY, Truncated: true, RunsCounted: 300, RunsInScope: 412 });
    render(panel());
    simulate();
    await screen.findByText(T.REPLAY_TRUNCATED(300, 412));
  });

  it("marks the wait as possibly slow and takes one question at a time", async () => {
    let answer: (r: AssistantReplay) => void = () => undefined;
    replay.mockImplementation(() => new Promise<AssistantReplay>((ok) => (answer = ok)));
    render(panel());
    simulate();
    expect(screen.getByText(T.SIMULATE_SLOW)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.SIMULATE })).toBeDisabled();
    expect(screen.getByTestId("composer-replay")).toHaveAttribute("aria-busy", "true");
    await act(async () => answer(REPLAY));
    expect(screen.queryByText(T.SIMULATE_SLOW)).toBeNull();
    expect(replay).toHaveBeenCalledTimes(1);
  });

  it("shows the server's sentence when the replay fails", async () => {
    replay.mockRejectedValue(new Error("Could not read the run history."));
    render(panel());
    simulate();
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not read the run history.");
  });

  it("drops the answer when the draft changes", async () => {
    const view = render(panel());
    simulate();
    await screen.findByText(T.REPLAY_REFUSED(9, 412, "registry.npmjs.org"));
    view.rerender(panel({ allowed_domains: ["github.com", "registry.npmjs.org"] }));
    expect(screen.queryByText(T.REPLAY_REFUSED(9, 412, "registry.npmjs.org"))).toBeNull();
  });

  it("ignores an answer that arrives after the draft changed, and abandons the question", async () => {
    let answer: (r: AssistantReplay) => void = () => undefined;
    replay.mockImplementation(() => new Promise<AssistantReplay>((ok) => (answer = ok)));
    const view = render(panel());
    simulate();
    const signal = replay.mock.calls[0][1] as AbortSignal;
    view.rerender(panel({ allowed_domains: ["other.example"] }));
    expect(signal.aborted).toBe(true);
    await act(async () => answer(REPLAY));
    expect(screen.queryByText(T.REPLAY_REFUSED(9, 412, "registry.npmjs.org"))).toBeNull();
    expect(screen.getByRole("button", { name: T.SIMULATE })).toBeEnabled();
  });

  it("abandons the question when it goes away", () => {
    replay.mockImplementation(() => new Promise<AssistantReplay>(() => undefined));
    const view = render(panel());
    simulate();
    const signal = replay.mock.calls[0][1] as AbortSignal;
    view.unmount();
    expect(signal.aborted).toBe(true);
  });
});
