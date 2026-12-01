/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A model pick is the starting harness's on its provider. Any edit that changes either, or leaves the run with no
// starting harness (where no picker shows), drops it, so the draft never sends a pick the person cannot see.
import { describe, expect, it } from "vitest";
import { draftReducer } from "./draft-reducer";
import { initialDraft, type RunIntent } from "./run-intent";
import { clearStarter, removeHarness, setStarter, swapHarness } from "../lenses/harness-lens";
import { setModel, setModelProvider } from "../lenses/tools-lens";

const PICKED: RunIntent = {
  tools: [
    { id: "claude-code", kind: "harness", model_provider: "gw" },
    { id: "codex-cli", kind: "harness", model_provider: "gw" },
  ],
  startup: { kind: "harness", tool: "claude-code" },
  model: "big-1",
};

function edit(apply: (i: RunIntent) => RunIntent, from: RunIntent = PICKED): RunIntent {
  return draftReducer({ ...initialDraft("me"), intent: from }, { type: "edit", apply }).intent;
}

describe("the model pick follows its starting harness and provider", () => {
  it.each<[string, (i: RunIntent) => RunIntent]>([
    ["the starting harness swapped for another", (i) => swapHarness(i, "claude-code", "goose")],
    ["the starting harness removed", (i) => removeHarness(i, "claude-code")],
    ["another harness made the starter", (i) => setStarter(i, "codex-cli")],
    ["the starter cleared", (i) => clearStarter(i)],
    ["a command started instead", (i) => ({ ...i, startup: { kind: "command", command: "npm start" } })],
    ["an agent task with no agent", (i) => ({ ...i, startup: undefined, workload: { kind: "agent_task", task: "t" } })],
    ["the starter's provider changed", (i) => setModelProvider(i, "claude-code", "other-key")],
  ])("drops it when %s", (_name, apply) => {
    expect(edit(apply).model).toBeUndefined();
  });

  it("keeps it through an edit that leaves the starter and its provider alone", () => {
    expect(edit((i) => setModelProvider(i, "codex-cli", "other-key")).model).toBe("big-1");
    expect(edit((i) => ({ ...i, title: "x" })).model).toBe("big-1");
  });

  it("keeps a pick an agent task's own agent makes", () => {
    const task: RunIntent = { ...PICKED, startup: undefined, workload: { kind: "agent_task", agent: "claude-code", task: "t" } };
    expect(edit((i) => setModel(i, "small-1"), { ...task, model: undefined }).model).toBe("small-1");
  });

  it("keeps a committed document's pick only beside a harness it starts with", () => {
    const commit = (intent: RunIntent) => draftReducer(initialDraft("me"), { type: "commitDoc", intent }).intent;
    expect(commit(PICKED).model).toBe("big-1");
    expect(commit({ ...PICKED, startup: undefined }).model).toBeUndefined();
  });
});
