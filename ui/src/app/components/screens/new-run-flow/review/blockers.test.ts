/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { KEEP_NEW_RUN } from "../../../wardyn/copy/keep-machine";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { NR_TEMPLATES } from "../../../wardyn/copy/new-run/templates";
import type { SetupItem } from "../../../../lib/types/preflight";
import { buildBlockers, groupsBlockedBy, missingSetup, specifies, type BlockerInput } from "./blockers";
import type { RunIntent } from "../draft/run-intent";

const ITEM: SetupItem = { id: "secret:deploy-key", kind: "secret", label: "deploy-key", required_by: "Application", status: "missing", detail: "Add the deploy key." };
const NOTHING: BlockerInput = { issues: [], unsupported: [], templateNeeds: [], refusal: null, setupItems: [], stale: false };
const EVERYTHING: BlockerInput = {
  issues: [{ home: "files", code: "main_drive_size_required", focus: "nr-main-drive-size" }],
  unsupported: ["legacy_field"],
  templateNeeds: [{ field: "inline_policy.model_provider" }],
  refusal: { text: "None of your runners is online.", reason: "runner_offline" },
  setupItems: [ITEM],
  stale: true,
};

describe("Review blockers: a failed read of the kept machines", () => {
  it("holds Launch with the plain sentence, pointing at the Run step, and marks the Where group", () => {
    const [b] = buildBlockers({ ...NOTHING, keptReadFailed: true });
    expect(b).toMatchObject({ id: "kept:read", text: KEEP_NEW_RUN.READ_FAILED, to: { screen: "step", step: "run" }, field: "machine" });
    expect([...groupsBlockedBy([b])]).toEqual(["where"]);
  });
  it("says nothing when the read did not fail", () => {
    expect(buildBlockers(NOTHING)).toEqual([]);
  });
});

describe("Review blockers", () => {
  it("lists local issues, unsupported fields, template setup, the refusal, then missing setup, in that order", () => {
    expect(buildBlockers(EVERYTHING).map((b) => b.kind)).toEqual(["local", "unsupported", "template_setup", "refusal", "setup_item"]);
  });

  it("says each blocker in its own words and links to where the fix lives", () => {
    const [local, unsupported, template, refusal, setup] = buildBlockers(EVERYTHING);
    expect(local).toMatchObject({ text: NR_FILES.SIZE_ERROR, to: { screen: "step", step: "files" } });
    expect(unsupported).toMatchObject({ text: NR_REVIEW.BLOCKER_UNSUPPORTED("legacy_field"), to: { screen: "document" } });
    expect(template).toMatchObject({ text: NR_TEMPLATES.NEEDS_SETUP("Model provider") });
    expect(refusal).toMatchObject({ text: "None of your runners is online.", to: { screen: "step", step: "run" } });
    expect(setup).toMatchObject({ text: "Add the deploy key.", to: { screen: "step", step: "tools" } });
  });

  it("offers the Add door only on a missing secret whose fix names it (#2108)", () => {
    const named: SetupItem = { ...ITEM, id: "secret:npm_token", label: "Secret: npm_token", detail: undefined, fix: { action: "add_secret", secret_name: "npm_token" } };
    const unnamed: SetupItem = { ...ITEM, id: "secret:x", fix: { action: "add_secret" } };
    const other: SetupItem = { ...ITEM, id: "llm:y", kind: "llm_access", fix: { action: "choose_model_provider", tool: "claude-code" } };
    const [a, b, c, d] = buildBlockers({ ...NOTHING, setupItems: [named, unnamed, other, ITEM] });
    expect(a).toMatchObject({ text: "Secret: npm_token", addSecret: named });
    expect(b.addSecret).toBeUndefined();
    expect(c.addSecret).toBeUndefined();
    expect(d.addSecret).toBeUndefined();
  });

  it("holds a harness combination no image carries, right after the local issues, linked to the Harnesses step", () => {
    const out = buildBlockers({ ...NOTHING, combination: "No sandbox image here includes A and B together.", unsupported: ["legacy_field"] });
    expect(out.map((b) => b.id)).toEqual(["local:combination", "unsupported:legacy_field"]);
    expect(out[0]).toMatchObject({ kind: "local", text: "No sandbox image here includes A and B together.", to: { screen: "step", step: "harnesses" } });
  });

  it("puts the keep-at-the-limit blocker among the local ones, links it to Files, and gives it its second line", () => {
    const keepLimit = { text: NR_FILES.KEEP_LIMIT(3, 3), hint: NR_FILES.KEEP_LIMIT_HINT };
    const [b] = buildBlockers({ ...NOTHING, keepLimit });
    expect(b).toMatchObject({ kind: "local", text: "You have 3 of 3 drives. Delete one to keep this run's work folder.", hint: NR_FILES.KEEP_LIMIT_HINT, to: { screen: "step", step: "files" } });
    expect(buildBlockers({ ...EVERYTHING, keepLimit }).map((x) => x.id)[1]).toBe("keep:limit");
  });

  it("drops the server's own limit refusal when the keep blocker already says it, and keeps any other refusal", () => {
    const keepLimit = { text: NR_FILES.KEEP_LIMIT(3, 3), hint: NR_FILES.KEEP_LIMIT_HINT };
    const limit = { text: "You have 3 of 3 drives. Delete one to create another.", reason: "member_drive_limit_reached" };
    expect(buildBlockers({ ...NOTHING, keepLimit, refusal: limit }).map((x) => x.kind)).toEqual(["local"]);
    expect(buildBlockers({ ...NOTHING, refusal: limit }).map((x) => x.kind)).toEqual(["refusal"]);
    expect(buildBlockers({ ...NOTHING, keepLimit, refusal: { text: "x", reason: "runner_offline" } }).map((x) => x.kind)).toEqual(["local", "refusal"]);
  });

  it("never makes a refusal naming desktop_window a blocker (the choice is cleared instead), and keeps one that only shares its reason", () => {
    const profile = "Your organisation's governance profile doesn't allow an interactive desktop on this run.";
    expect(buildBlockers({ ...NOTHING, refusal: { text: profile, reason: "governance_unit", field: "desktop_window" } })).toEqual([]);
    expect(buildBlockers({ ...NOTHING, refusal: { text: "x", reason: "mac_window_unrecorded", field: "desktop_window" } })).toEqual([]);
    expect(buildBlockers({ ...NOTHING, refusal: { text: profile, reason: "governance_unit" } }).map((x) => x.kind)).toEqual(["refusal"]);
  });

  it("says a missing pool in the canon's words (FR-0099)", () => {
    expect(buildBlockers({ ...NOTHING, issues: [{ home: "run", code: "pool_required", focus: "nr-pool" }] })[0].text).toBe(NR_RUN.POOL_HELP);
  });

  it.each([
    ["run", "command_required", "nr-command", "A command run needs a command to run."],
    ["shape", "shape_required", "nr-workload", "Choose a shape for this run."],
    ["harnesses", "harness_required", "nr-harness", "A run needs at least one harness."],
    ["files", "starts_here_required", "nr-starts-here", "Choose the folder the run starts in."],
    ["document", "doc_invalid", "nr-doc", "Fix the errors in the document."],
    ["document", "doc_unapplied", "nr-doc", "The run document has changes that are not applied."],
  ] as const)("says what a missing %s issue needs in a sentence of its own (FR-0099, %s)", (home, code, focus, text) => {
    expect(buildBlockers({ ...NOTHING, issues: [{ home, code, focus }] })[0].text).toBe(text);
  });

  it("holds Launch over a later start with no usable time, linked to the Run step and filed under Run", () => {
    const blockers = buildBlockers({ ...NOTHING, startProblem: "Choose a time in the future." });
    expect(blockers).toEqual([{ id: "local:start", kind: "local", text: "Choose a time in the future.", to: { screen: "step", step: "run" }, field: "experience" }]);
    expect([...groupsBlockedBy(blockers)]).toEqual(["run"]);
  });

  it("shows the server's refusal of a macOS base as it came, and links it to the Run step (MAC-B08, MAC-B09)", () => {
    for (const text of ["No Mac in this pool has the macOS base xcode-16. Choose another base or another pool.", "Platform doesn't allow the macOS base security-tools. Choose another base."]) {
      const [b] = buildBlockers({ ...NOTHING, refusal: { text, reason: "placement_denied", field: "macos_base" } });
      expect(b).toMatchObject({ kind: "refusal", text, to: { screen: "step", step: "run" } });
    }
  });

  it("shows a component whose image the run does not use in the server's sentence, linked to the Tools step", () => {
    const text = "components[0]: Search tools needs the image ghcr.io/acme/tools:1.2, and this run uses ghcr.io/acme/base:2. Use that image for the run, or remove the component.";
    const [b] = buildBlockers({ ...NOTHING, refusal: { text, reason: "component_image_unmet" } });
    expect(b).toMatchObject({ kind: "refusal", text, to: { screen: "step", step: "tools" } });
  });

  it("a bad image on a run-only component stays plain text: component_definition_invalid has no step", () => {
    const text = 'components[0]: inline.image: "tools:" is not an image reference';
    const [b] = buildBlockers({ ...NOTHING, refusal: { text, reason: "component_definition_invalid" } });
    expect(b).toMatchObject({ kind: "refusal", text });
    expect(b.to).toBeUndefined();
  });

  it("a byoi_user refusal is a blocker in the server's sentence, with and without the Approvals clause", () => {
    const tail = "or launch with the agent's convention image or an onboarded workspace's base image";
    const plain = `image ghcr.io/acme/tool:1 is not granted to you — ask an admin for an image grant that covers it, ${tail}`;
    const offered = `image ghcr.io/acme/tool:1 is not granted to you — request it in Approvals, ask an admin for an image grant that covers it, ${tail}`;
    for (const text of [plain, offered]) {
      const out = buildBlockers({ ...NOTHING, refusal: { text, reason: "byoi_user" } });
      expect(out).toHaveLength(1);
      expect(out[0]).toMatchObject({ kind: "refusal", text });
    }
  });

  it("holds Launch for a wall preset that is gone, never swapping it for Open, and links it to the Tools step", () => {
    const [b] = buildBlockers({ ...NOTHING, wallPreset: { name: "Docs triage", unavailable: true } });
    expect(b).toMatchObject({ id: "wall_preset_unknown", kind: "refusal", text: "Docs triage is no longer available. Choose another wall preset to continue.", to: { screen: "step", step: "tools" }, field: "wall_preset" });
    expect(b.hint).toBeUndefined();
  });

  it("turns the server's wall_preset_unknown refusal into the one blocker, with the server's sentence under it", () => {
    const sentence = 'wall preset "Docs triage" does not exist or is not open to you';
    const out = buildBlockers({ ...NOTHING, refusal: { text: sentence, reason: "wall_preset_unknown" }, wallPreset: { name: "Docs triage", unavailable: true } });
    expect(out.map((b) => b.id)).toEqual(["wall_preset_unknown"]);
    expect(out[0].hint).toBe(sentence);
    // A refusal alone, before the list says so, still blocks, with no name invented.
    expect(buildBlockers({ ...NOTHING, refusal: { text: sentence, reason: "wall_preset_unknown" } })[0].text).toContain("The chosen wall preset is no longer available");
  });

  it("links the no_network_needs_egress create refusal to the Tools step, by its reason or by the wall_preset field it names", () => {
    const sentence = "This run needs a host that No network refuses: the model provider. Choose another wall preset, or remove what needs it.";
    for (const refusal of [{ text: sentence, reason: "no_network_needs_egress" }, { text: sentence, reason: "something_new", field: "wall_preset" }]) {
      const [b] = buildBlockers({ ...NOTHING, refusal });
      expect(b).toMatchObject({ id: "refusal", kind: "refusal", text: sentence, to: { screen: "step", step: "tools" } });
    }
  });

  it("links each request-rule refusal to the Tools step, in the server's sentence", () => {
    const sentences = {
      component_request_rules_limit: "This run would carry more than 16 host rule sets. Attach fewer components with request rules.",
      component_request_rules_off: "components[0]: this component carries request rules, which are off on this deployment. Ask your admin.",
    };
    for (const [reason, text] of Object.entries(sentences)) {
      const [b] = buildBlockers({ ...NOTHING, refusal: { text, reason } });
      expect(b, reason).toMatchObject({ id: "refusal", kind: "refusal", text, to: { screen: "step", step: "tools" } });
    }
  });

  it("does not block for a wall preset that is available", () => {
    expect(buildBlockers({ ...NOTHING, wallPreset: { name: "Sealed", unavailable: false } })).toEqual([]);
  });

  it("links a refusal to nowhere when its reason is not known", () => {
    const out = buildBlockers({ ...NOTHING, issues: [{ home: "shape", code: "shape_required", focus: "nr-workload" }], refusal: { text: "Refused.", reason: "something_new" } });
    expect(out[1].to).toBeUndefined();
  });

  it("marks only the group of the field a refusal names, and none without a blocker", () => {
    const refused = buildBlockers({ ...NOTHING, refusal: { text: "Not available on your runner.", reason: "placement_credential" } });
    expect([...groupsBlockedBy(refused)]).toEqual(["where"]);
    expect(groupsBlockedBy(buildBlockers(NOTHING)).size).toBe(0);
  });

  it("marks every group showing a field the step edits, subpath homes included", () => {
    // workload.task is homed on Harnesses though workload shows in the Run group.
    const local = buildBlockers({ ...NOTHING, issues: [{ home: "harnesses", code: "task_required", focus: "nr-task" }] });
    expect([...groupsBlockedBy(local)].sort()).toEqual(["run", "tools"]);
  });

  it("adds the stale line only when nothing else holds Launch", () => {
    expect(buildBlockers({ ...NOTHING, stale: true })).toEqual([{ id: "stale", kind: "stale", text: NR_REVIEW.BLOCKER_STALE }]);
    expect(buildBlockers({ ...NOTHING, stale: true, expired: true })).toEqual([{ id: "stale", kind: "stale", text: NR_REVIEW.BLOCKER_EXPIRED }]);
    expect(buildBlockers({ ...EVERYTHING }).some((b) => b.kind === "stale")).toBe(false);
    expect(buildBlockers(NOTHING)).toEqual([]);
  });

  it("reads missing setup from the checklist and the access block once each", () => {
    const ok: SetupItem = { ...ITEM, id: "secret:ok", status: "ready" };
    const rows = missingSetup({ setup_items: [ITEM, ok], access: { setup: [ITEM, { ...ITEM, id: "secret:other" }] } });
    expect(rows.map((r) => r.id)).toEqual(["secret:deploy-key", "secret:other"]);
    expect(missingSetup(null)).toEqual([]);
  });

  it("holds Launch for the Azure DevOps sign-in only when the preview shows the same item", () => {
    const ado: SetupItem = { id: "repo_credential:azure_devops:acme", kind: "repo_credential", label: "Sign in to Azure DevOps", required_by: "acme", status: "missing", fix: { action: "sign_in", target: "azure_devops" } };
    const pre = { access: { setup: [ado] } };
    expect(missingSetup(pre, null)).toEqual([]);
    expect(missingSetup(pre, { access: { setup: [] } })).toEqual([]);
    expect(missingSetup(pre, { access: { setup: [ado] } })).toEqual([ado]);
    expect(missingSetup(pre)).toEqual([]);
  });

  it("counts a template field as set once the draft specifies it", () => {
    expect(specifies({}, "inline_policy.model_provider")).toBe(false);
    expect(specifies({ inline_policy: { allowed_domains: [] } }, "inline_policy.allowed_domains")).toBe(true);
    expect(specifies({ no_end: false }, "no_end")).toBe(true);
  });

  // Guided setup writes the run mode in the carriers, and the server refuses the older field beside them.
  it.each<[string, RunIntent, boolean]>([
    ["task", {}, false],
    ["task", { experience: "background", workload: { kind: "agent_task", agent: "claude-code", task: "" } }, false],
    ["task", { experience: "background", workload: { kind: "agent_task", agent: "claude-code", task: "fix it" } }, true],
    ["task", { experience: "background", workload: { kind: "command", command: "make test" } }, true],
    ["task", { experience: "interactive", startup: { kind: "harness", tool: "claude-code" } }, false],
    ["task", { experience: "interactive", startup: { kind: "harness", tool: "claude-code", prompt: "do x" } }, true],
    ["agent", { experience: "interactive" }, false],
    ["agent", { tools: [{ id: "claude-code", kind: "harness" }] }, true],
    ["interactive", { shape: "agent_task" }, false],
    ["interactive", { experience: "background" }, true],
    ["task_mode", { experience: "background" }, false],
    ["task_mode", { experience: "background", workload: { kind: "command", command: "" } }, true],
    ["task_mode", { experience: "interactive" }, true],
  ])("counts the older field %s as set by the run-mode field that replaces it (%#)", (field, intent, want) => {
    expect(specifies(intent, field)).toBe(want);
  });
});

describe("Review blockers: an MCP server's refusal", () => {
  const FIXES = [{ label: "Choose another runner", to: { screen: "step", step: "run" } as const }, { label: "Remove docs-search", remove: (i: RunIntent) => i }];
  const REFUSAL = { text: "build-host-1 can't start an MCP server in its own sandbox. Choose a runner that can, or remove docs-search.", reason: "mcp_own_sandbox_unsupported" };

  it("carries the server's sentence as the blocker's text and the fixes beside it", () => {
    const [b] = buildBlockers({ ...NOTHING, refusal: REFUSAL, refusalFixes: FIXES });
    expect(b).toMatchObject({ id: "refusal", kind: "refusal", text: REFUSAL.text });
    expect(b.fixes).toEqual(FIXES);
  });

  it("carries no fixes for a refusal that has none", () => {
    const [b] = buildBlockers({ ...NOTHING, refusal: REFUSAL });
    expect(b.fixes).toBeUndefined();
    expect(buildBlockers({ ...NOTHING, refusalFixes: FIXES })).toEqual([]);
  });
});
