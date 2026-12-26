/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { draftReducer, isDirty, sameValue } from "./draft-reducer";
import { initialDraft, type NewRunDraft, type NewRunOrigin, type RunIntent } from "./run-intent";

const TEMPLATE: NewRunOrigin = { kind: "template", id: "d1111111-1111-4111-8111-111111111111", revision: 2, name: "Nightly", templateKind: "template" };
const LOADED: RunIntent = { shape: "environment", experience: "interactive", image: "registry.example/app:1" };

const seeded = (): NewRunDraft => draftReducer(initialDraft("alice"), { type: "seed", origin: TEMPLATE, intent: LOADED });

describe("draftReducer (U3)", () => {
  it("seed sets the intent and its base, records the origin, clears the editor buffer and bumps the revision", () => {
    const withDoc = draftReducer(initialDraft("alice"), { type: "doc", doc: { format: "yaml", text: "x", diagnostics: [], validated: false } });
    const d = draftReducer(withDoc, { type: "seed", origin: TEMPLATE, intent: LOADED });
    expect(d.intent).toBe(LOADED);
    expect(d.base).toBe(LOADED);
    expect(d.origin).toEqual(TEMPLATE);
    expect(d.guided.startFrom).toBe("template");
    expect(d.doc).toBeUndefined();
    expect(d.revision).toBe(1);
    expect(isDirty(d)).toBe(false);
  });

  // A VM starts no harness and the server refuses a start there: a template that names one opens without it, its first
  // message held, and the draft is the template as it can run, so nothing reads as changed.
  it("a seed on a VM leaves a harness start out and holds its first message", () => {
    const codex = { id: "codex-cli", kind: "harness" as const };
    const start = { kind: "harness" as const, tool: "codex-cli", prompt: "fix it" };
    for (const machine_kind of ["linux_vm", "macos_vm"] as const) {
      const vm = draftReducer(initialDraft("alice"), { type: "seed", origin: TEMPLATE, intent: { shape: "agent_task", machine_kind, tools: [codex], startup: start } });
      expect(vm.intent).toEqual({ shape: "agent_task", machine_kind, tools: [codex] });
      expect(vm.guided.heldText).toEqual({ "codex-cli": "fix it" });
      expect(vm.guided.startLeftOut).toBe(true);
      expect(isDirty(vm)).toBe(false);
    }
    // An Autonomous draft has a place for the message: it is the task, and nothing is held.
    const auto = draftReducer(initialDraft("alice"), { type: "seed", origin: TEMPLATE, intent: { shape: "agent_task", experience: "background", machine_kind: "linux_vm", tools: [codex], startup: start } });
    expect(auto.intent).toEqual({ shape: "agent_task", experience: "background", machine_kind: "linux_vm", tools: [codex], workload: { kind: "agent_task", agent: "codex-cli", task: "fix it" } });
    expect(auto.guided.heldText).toBeUndefined();
    expect(isDirty(auto)).toBe(false);
    const container: RunIntent = { shape: "agent_task", tools: [codex], startup: start };
    const command: RunIntent = { shape: "environment", machine_kind: "linux_vm", startup: { kind: "command", command: "make dev" } };
    // A workload beside the start is Autonomous's to read: the start's first message is its task.
    const workload: RunIntent = { shape: "agent_task", machine_kind: "linux_vm", tools: [codex], workload: { kind: "agent_task", agent: "codex-cli", task: "" }, startup: start };
    for (const intent of [container, command, workload]) {
      const d = draftReducer(initialDraft("alice"), { type: "seed", origin: TEMPLATE, intent });
      expect(d.intent).toBe(intent);
      expect(d.guided.heldText).toBeUndefined();
      expect(d.guided.startLeftOut).toBeUndefined();
    }
  });

  it("edit applies a lens change and bumps the revision each time", () => {
    const d1 = draftReducer(seeded(), { type: "edit", apply: (i) => ({ ...i, runner_pool_id: "p" }) });
    const d2 = draftReducer(d1, { type: "edit", apply: (i) => i });
    expect(d1.intent.runner_pool_id).toBe("p");
    expect(d1.base).toBe(LOADED);
    expect([d1.revision, d2.revision]).toEqual([2, 3]);
  });

  it("drops text held for an agent task on a shape change and on a committed document, and keeps it otherwise", () => {
    const held = draftReducer(seeded(), { type: "guided", patch: { heldText: { "": "fix it" } } });
    expect(draftReducer(held, { type: "edit", apply: (i) => ({ ...i, runner_pool_id: "p" }) }).guided.heldText).toEqual({ "": "fix it" });
    expect(draftReducer(held, { type: "edit", apply: (i) => ({ ...i, shape: "agent_task" }) }).guided.heldText).toBeUndefined();
    expect(draftReducer(held, { type: "commitDoc", intent: LOADED }).guided.heldText).toBeUndefined();
  });

  it("dirty: an intent that differs from its base, an editor buffer, or typed launch fields", () => {
    expect(isDirty(initialDraft("alice"))).toBe(false);
    expect(isDirty(draftReducer(seeded(), { type: "edit", apply: (i) => ({ ...i, no_end: false }) }))).toBe(true);
    expect(isDirty(draftReducer(seeded(), { type: "edit", apply: (i) => ({ image: i.image, experience: i.experience, shape: i.shape }) }))).toBe(false);
    expect(isDirty(draftReducer(seeded(), { type: "doc", doc: { format: "json", text: "{}", diagnostics: [], validated: true } }))).toBe(true);
    expect(isDirty(draftReducer(seeded(), { type: "launchFields", patch: { title: "Nightly" } }))).toBe(true);
    expect(isDirty(draftReducer(seeded(), { type: "launchFields", patch: { description: "why" } }))).toBe(true);
    expect(isDirty(draftReducer(seeded(), { type: "guided", patch: { mainDriveText: "20" } }))).toBe(false);
  });

  it("commitDoc takes the validated document as the intent and makes a scratch draft an import", () => {
    const d = draftReducer(initialDraft("alice"), { type: "commitDoc", intent: LOADED });
    expect(d.intent).toBe(LOADED);
    expect(d.origin).toEqual({ kind: "import", loaded: LOADED });
    expect(draftReducer(seeded(), { type: "commitDoc", intent: {} }).origin).toEqual(TEMPLATE);
  });

  it("commitDoc keeps the imported document as what the import loaded, and leaves base empty", () => {
    const doc: RunIntent = { ...LOADED, drives: [{ drive_id: "d1", agent_config: true }] };
    const first = draftReducer(initialDraft("alice"), { type: "commitDoc", intent: LOADED });
    expect(first.base).toEqual({});
    // A second commit replaces the first document, so what it carries is the import's.
    const second = draftReducer(first, { type: "commitDoc", intent: doc });
    expect(second.origin).toEqual({ kind: "import", loaded: doc });
    expect(second.base).toEqual({});
    expect(isDirty(second)).toBe(true);
  });

  it("commitDoc drops the Files drive size, typed or filled, so the document's stands", () => {
    const typed = draftReducer(initialDraft("alice"), {
      type: "guided",
      patch: { mainDriveText: "7", mainDriveUnit: "GiB", mainDriveEdit: true, mainDriveFill: "7", mainDriveClampNote: "cut" },
    });
    const { guided } = draftReducer(typed, { type: "commitDoc", intent: { resources: { disk_mib: 4096 } } });
    expect(guided).toMatchObject({ mainDriveText: "" });
    expect([guided.mainDriveUnit, guided.mainDriveEdit, guided.mainDriveFill, guided.mainDriveClampNote]).toEqual([undefined, undefined, undefined, undefined]);
  });

  it("commitDoc makes the committed CPU and memory the person's, so leaving macOS takes neither back", () => {
    const filled = draftReducer(seeded(), { type: "guided", patch: { macosFill: { cpu_millis: 4000, memory_mib: 8192 } } });
    expect(draftReducer(filled, { type: "commitDoc", intent: LOADED }).guided.macosFill).toBeUndefined();
  });

  it("reset empties everything for the new owner, the Name dialog's fields included", () => {
    let d = draftReducer(seeded(), { type: "launchFields", patch: { title: "Nightly", description: "why" } });
    d = draftReducer(d, { type: "guided", patch: { mainDriveText: "20", refText: { "w/r": "main" } } });
    d = draftReducer(d, { type: "doc", doc: { format: "yaml", text: "x", diagnostics: [], validated: false } });
    const reset = draftReducer(d, { type: "reset", owner: "bob" });
    expect(reset).toEqual(initialDraft("bob"));
    expect(reset.launch).toEqual({ title: "", description: "" });
    expect(isDirty(reset)).toBe(false);
  });

  it("compares values structurally, ignoring key order and undefined keys", () => {
    expect(sameValue({ a: [1, { b: 2 }], c: undefined }, { a: [1, { b: 2 }] })).toBe(true);
    expect(sameValue({ a: [1] }, { a: [1, 2] })).toBe(false);
    expect(sameValue({ a: [] }, { a: {} })).toBe(false);
    expect(sameValue({ a: false }, {})).toBe(false);
  });
});

describe("a start later", () => {
  const schedule = { date: "2026-10-21", time: "02:00", zone: "UTC" };

  it("is the draft's own, outside the intent: it sets and clears, and a seed clears it", () => {
    const d = draftReducer(seeded(), { type: "schedule", schedule });
    expect(d.schedule).toEqual(schedule);
    expect(d.intent).toBe(LOADED);
    expect(draftReducer(d, { type: "schedule", schedule: undefined }).schedule).toBeUndefined();
    expect(draftReducer(d, { type: "seed", origin: TEMPLATE, intent: LOADED }).schedule).toBeUndefined();
    expect(draftReducer(d, { type: "reset", owner: "bob" })).toEqual(initialDraft("bob"));
  });

  it("makes the draft dirty, so leaving asks first", () => {
    expect(isDirty(draftReducer(seeded(), { type: "schedule", schedule }))).toBe(true);
    expect(isDirty(draftReducer(draftReducer(seeded(), { type: "schedule", schedule }), { type: "schedule", schedule: undefined }))).toBe(false);
  });
});
