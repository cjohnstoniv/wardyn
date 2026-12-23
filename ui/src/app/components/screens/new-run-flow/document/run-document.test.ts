/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { RUN_DOCUMENT_CANON } from "../../../../lib/run-document-canon";
import { parsePolicySource } from "../../../../lib/policy-document";
import { TEMPLATE_REQUEST_FIELDS } from "../../../../lib/template-fields";
import type { RunIntent } from "../draft/run-intent";
import { documentIntent, exampleDocumentText, locatePath, MAX_DOCUMENT_BYTES, placeDiagnostics, runDocumentText, templateIntent, tooLarge } from "./run-document";

const YAML = "api_version: wardyn/v1\nkind: Run\nintent:\n  tools:\n    - id: claude-code\n      kind: harness\n  ends_after_sec: 60\n  no_end: true\n";
const JSON_TEXT = '{\n  "api_version": "wardyn/v1",\n  "intent": {\n    "tools": [\n      { "id": "a" }\n    ]\n  }\n}';

describe("run document text", () => {
  it("writes the intent as a kind Run document that reads back in both formats", () => {
    const intent = { shape: "environment" as const, experience: "interactive" as const, ends_after_sec: 60 };
    for (const format of ["yaml", "json"] as const) {
      const parsed = parsePolicySource(runDocumentText(intent, format), format);
      expect(parsed).toEqual({ ok: true, value: { api_version: "wardyn/v1", kind: "Run", intent } });
    }
  });

  it("an example names the harness as a tool", () => {
    expect(parsePolicySource(exampleDocumentText("codex-cli", "yaml"), "yaml")).toMatchObject({
      ok: true, value: { kind: "Run", intent: { tools: [{ id: "codex-cli", kind: "harness" }] } },
    });
  });

  it("the size cap counts bytes, not characters", () => {
    expect(tooLarge("a".repeat(MAX_DOCUMENT_BYTES))).toBe(false);
    expect(tooLarge("é".repeat(MAX_DOCUMENT_BYTES / 2 + 1))).toBe(true);
  });
});

describe("what a document holds of a draft", () => {
  it("leaves out every field the server refuses in one, and keeps them with the draft", () => {
    const launch = {
      machine_kind: "linux_vm" as const, macos_base: "b", desktop_window: "at_start" as const, run_in: "u1", model: "m", wall_preset: "open",
      keep_work_folder: true, local_folder: { path: "/p" }, machine: { fresh: true },
    } as Partial<RunIntent>;
    const rest = { shape: "environment" as const, experience: "interactive" as const };
    expect(documentIntent({ ...rest, ...launch })).toEqual({ intent: rest, launchOnly: launch });
    expect(runDocumentText({ ...rest, ...launch }, "json")).toBe(runDocumentText(rest, "json"));
    for (const name of Object.keys(launch)) expect(TEMPLATE_REQUEST_FIELDS.find((r) => r.name === name)?.excluded).toBeTruthy();
  });

  it("writes a service as a launch sends it", () => {
    const service = { restart: "on_failure" as const, health: { interval_sec: 10, failure_threshold: 3 } };
    const command: RunIntent = { experience: "background", workload: { kind: "command", command: "serve" }, service };
    expect(documentIntent(command).intent.service).toEqual({ restart: "on_failure" });
    expect(templateIntent(command).intent.service).toEqual({ restart: "on_failure" });
    expect(documentIntent({ ...command, machine_kind: "linux_vm" }).intent).not.toHaveProperty("service");
  });

  it("keeps each agent's task in a run document and none in a template", () => {
    const tools = [{ id: "claude-code", kind: "harness" as const }, { id: "codex-cli", kind: "harness" as const, task: "test" }];
    const many: RunIntent = { experience: "background", workload: { kind: "agent_task", agent: "claude-code", task: "review" }, tools };
    expect(documentIntent(many).intent.tools).toEqual(tools);
    expect(templateIntent(many)).toEqual({ intent: { ...many, tools: [tools[0]] }, left: "agents" });
    expect(templateIntent({ tools })).toEqual({ intent: { tools: [tools[0], { id: "codex-cli", kind: "harness" }] }, left: "tasks" });
    expect(templateIntent({ tools: [tools[0]] })).toEqual({ intent: { tools: [tools[0]] } });
  });
});

describe("locatePath", () => {
  it("finds a key, a nested key and a list item in YAML", () => {
    expect(locatePath(YAML, "kind")).toEqual({ line: 2, column: 1 });
    expect(locatePath(YAML, "intent.ends_after_sec")).toEqual({ line: 7, column: 3 });
    expect(locatePath(YAML, "intent.tools[0].kind")).toEqual({ line: 6, column: 7 });
    expect(locatePath(YAML, "intent.tools[0]").line).toBe(5);
  });

  it("reads JSON by the same rule", () => {
    expect(locatePath(JSON_TEXT, "api_version").line).toBe(2);
    expect(locatePath(JSON_TEXT, "intent.tools[0].id").line).toBe(5);
  });

  it("falls back to the deepest key that exists, then to the start", () => {
    expect(locatePath(YAML, "intent.nothing.here").line).toBe(3);
    expect(locatePath(YAML, "").line).toBe(1);
    expect(locatePath("not: [closed", "not").line).toBe(1);
  });

  it("takes the first of a repeated key", () => {
    expect(locatePath("a: 1\nb: 2\na: 3\n", "a").line).toBe(1);
  });
});

describe("placeDiagnostics", () => {
  it("uses the canon sentence where there is one and marks both end keys", () => {
    const placed = placeDiagnostics(YAML, "yaml", [
      { path: "intent", reason: "run_end_conflicting_fields", message: "server" },
      { path: "intent.tools[0].kind", reason: "template_field_invalid", message: "kind must be harness or component" },
    ]);
    expect(placed.map((d) => [d.line, d.text])).toEqual([
      [7, RUN_DOCUMENT_CANON.END_CONFLICT],
      [8, RUN_DOCUMENT_CANON.END_CONFLICT],
      [6, "kind must be harness or component"],
    ]);
  });

  it("keeps the path and reason for the draft", () => {
    expect(placeDiagnostics(YAML, "yaml", [{ path: "kind", reason: "template_version_unsupported", message: "m" }])[0])
      .toMatchObject({ path: "kind", reason: "template_version_unsupported", text: "m" });
  });
});
