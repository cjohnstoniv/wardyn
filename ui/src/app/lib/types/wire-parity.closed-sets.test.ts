/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The second half of the Go-to-TS source-parity probe in wire-parity.test.ts: the
// closed value sets, run and component contracts, and state unions. It reads
// the Go and TS sources as text with the same helpers, copied here so each
// parity file stays runnable on its own.
// Run: cd ui && pnpm vitest run src/app/lib/types/wire-parity.closed-sets.test.ts

import { describe, it, expect } from "vitest";
import { existsSync, readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";

function repoRoot(): string {
  let dir = resolve(process.cwd());
  for (let i = 0; i < 8; i++) {
    if (existsSync(join(dir, "go.mod"))) return dir;
    dir = dirname(dir);
  }
  throw new Error("go.mod not found walking up from " + process.cwd());
}

// The json tag names of one Go struct body (runs.wire.fields.test.ts's copy).
function goJSONTags(src: string, structName: string): string[] {
  const m = new RegExp(`type\\s+${structName}\\s+struct\\s*\\{([\\s\\S]*?)\\n\\}`).exec(src);
  if (!m) throw new Error(`struct ${structName} not found`);
  const tags: string[] = [];
  for (const t of m[1].matchAll(/json:"([^",]+)(?:,[^"]*)?"/g)) {
    if (t[1] !== "-") tags.push(t[1]);
  }
  return tags;
}

function stripComments(src: string): string {
  return src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/\/\/.*$/gm, "");
}

// The top-level members of one TS object-type body, each mapped to its inline
// object-type body when the member's type IS an inline `{ ... }` literal (null
// otherwise). Members split at `;` or a newline, but only at brace depth 0, so
// a nested key never reads as this body's own and a one-line
// `platform: { os: string; wsl: boolean }` stays one member.
function tsMembers(body: string): Map<string, string | null> {
  const members = new Map<string, string | null>();
  let depth = 0;
  let start = 0;
  for (let i = 0; i <= body.length; i++) {
    const ch = body[i];
    if (ch === "{") depth++;
    else if (ch === "}") depth--;
    else if (depth === 0 && (i === body.length || ch === ";" || ch === "\n")) {
      const seg = body.slice(start, i);
      const k = /^\s*(?:readonly\s+)?([A-Za-z_][A-Za-z0-9_]*)\??\s*:\s*(\{)?/.exec(seg);
      if (k) members.set(k[1], k[2] ? seg.slice(k[0].length, seg.lastIndexOf("}")) : null);
      start = i + 1;
    }
  }
  return members;
}

function tsInterfaceBody(src: string, name: string): string {
  const m = new RegExp(`export\\s+interface\\s+${name}\\b[^{]*\\{([\\s\\S]*?)\\n\\}`).exec(stripComments(src));
  if (!m) throw new Error(`interface ${name} not found`);
  return m[1];
}

// Like the other files' tsInterfaceKeys, but only TOP-LEVEL properties (see
// the file header for why SetupStatus needs this).
function tsInterfaceTopKeys(src: string, name: string): string[] {
  return [...tsMembers(tsInterfaceBody(src, name)).keys()];
}

describe("source parity — Go DTOs vs their TS mirrors (T-69)", () => {
  const root = repoRoot();
  const runsTs = readFileSync(join(root, "ui/src/app/lib/types/runs.ts"), "utf8");
  // Team drives (#1988): each key the console sends or reads is a json tag of the Go struct it
  // mirrors, and the TS mirror names it.
  it.each([
    ["internal/types/user_drive.go", "UserDrive", "team", "api/drives.ts", "UserDrive"],
    ["internal/types/user_drive.go", "UserDriveGrant", "members_can_write", "api/drives.ts", "UserDriveGrant"],
    ["internal/types/user_drive.go", "UserDriveListItem", "single_host", "api/drives.ts", "UserDriveListItem"],
    ["internal/types/workspace_provider.go", "UserDriveProvider", "team_drives", "types/site.ts", "UserDriveProvider"],
    ["internal/api/user_drives.go", "userDrivesResponse", "team_drives", "api/drives.ts", "UserDrivesSnapshot"],
    ["pkg/client/families.go", "DriveRequest", "team", "api/drives.ts", "UserDriveInput"],
    ["pkg/client/families.go", "DriveGrantRequest", "members_can_write", "api/drives.ts", "UserDriveGrantInput"],
    ["pkg/client/me_drives.go", "MeDrive", "team", "api/me-drives.ts", "MeDrive"],
    ["pkg/client/me_drives.go", "MeDrive", "shared_with", "api/me-drives.ts", "MeDrive"],
  ])("team drives: %s %s.%s is mirrored by %s %s", (goFile, goName, key, tsFile, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, goFile), "utf8"), goName);
    expect(goTags, `${goName} has no ${key} tag`).toContain(key);
    const ts = readFileSync(join(root, "ui/src/app/lib", tsFile), "utf8");
    expect(tsInterfaceTopKeys(ts, tsName)).toContain(key);
  });

  // The run-mode contract (pkg/client/runs_mode.go).
  it.each([
    ["RunWorkload", "RunWorkload"],
    ["IncludedTool", "IncludedTool"],
    ["RunStartup", "RunStartup"],
    ["StartFolder", "StartFolder"],
  ])("pkg/client %s: full parity with the TS %s mirror", (goName, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, "pkg/client/runs_mode.go"), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(3);
    const ts = readFileSync(join(root, "ui/src/app/lib/types/new-run-contract.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });

  it("the run-mode contract's closed value sets match Go", () => {
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/new-run-contract.ts"), "utf8"));
    const union = (name: string) => {
      const m = new RegExp(`export type ${name} =([^;]+);`).exec(ts);
      if (!m) throw new Error(`type ${name} not found`);
      return new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]));
    };
    const modeGo = readFileSync(join(root, "pkg/client/runs_mode.go"), "utf8");
    const runModeGo = readFileSync(join(root, "internal/types/run_mode.go"), "utf8");
    const consts = (src: string, re: RegExp) => new Set([...src.matchAll(re)].map((m) => m[1]));
    expect(union("Experience")).toEqual(consts(runModeGo, /\bExperience\w+\s+RunExperience = "([a-z_]+)"/g));
    expect(union("WorkloadKind")).toEqual(consts(modeGo, /\bWorkload\w+\s+WorkloadKind = "([a-z_]+)"/g));
    expect(union("IncludedToolKind")).toEqual(consts(modeGo, /\bIncludedTool\w+\s+IncludedToolKind = "([a-z_]+)"/g));
    expect(union("StartupKind")).toEqual(consts(modeGo, /\bStartup\w+\s+StartupKind = "([a-z_]+)"/g));
    expect(union("StartFolderKind")).toEqual(consts(modeGo, /\bStartFolder\w+\s+StartFolderKind = "([a-z_]+)"/g));
    expect(modeGo).toContain(`StartFolderDrive = "drive"`);
  });

  it("the New Run contract's closed value sets match Go", () => {
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/new-run-contract.ts"), "utf8"));
    const union = (name: string) => {
      const m = new RegExp(`export type ${name} =([^;]+);`).exec(ts);
      if (!m) throw new Error(`type ${name} not found`);
      return new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]));
    };
    const placementGo = readFileSync(join(root, "internal/types/placement.go"), "utf8");
    const deliveryGo = readFileSync(join(root, "internal/placement/delivery.go"), "utf8");
    const clientGo = readFileSync(join(root, "pkg/client/runs_new_run.go"), "utf8");
    expect(union("PlacementValue")).toEqual(new Set([...placementGo.matchAll(/\bPlacement(?:Remote|Local)\s+Placement = "([a-z_]+)"/g)].map((m) => m[1])));
    expect(union("LocalDeliveryMode")).toEqual(new Set([...deliveryGo.matchAll(/\bMode\w+\s+Mode = "([a-z_]+)"/g)].map((m) => m[1])));
    expect(union("ImageSourceKind")).toEqual(new Set([...clientGo.matchAll(/\bImageSource\w+\s*=\s*"([a-z_]+)"/g)].map((m) => m[1])));
    expect(union("LocalPlacementKind")).toEqual(new Set([...clientGo.matchAll(/\bLocalPlacement(?:Host|Source|Component)\s*=\s*"([a-z_]+)"/g)].map((m) => m[1])));
  });

  // The run-template contract (pkg/client/templates.go, internal/types): the import
  // document, the catalogue shapes and the component configuration schema.
  it.each([
    ["pkg/client/templates.go", "TemplateDocument"],
    ["pkg/client/templates.go", "TemplateSetupNeed"],
    ["pkg/client/templates.go", "TemplateRef"],
    ["pkg/client/templates.go", "Template"],
    ["pkg/client/templates.go", "TemplateSummary"],
    ["pkg/client/templates.go", "TemplateList"],
    ["pkg/client/templates.go", "TemplatePublish"],
    ["pkg/client/templates.go", "TemplateSaveRequest"],
    ["pkg/client/templates.go", "TemplateSaveRefusal"],
    ["pkg/client/templates.go", "TemplateImportRequest"],
    ["pkg/client/templates.go", "TemplateDiagnostic"],
    ["pkg/client/templates.go", "TemplateImportResult"],
    ["pkg/client/templates.go", "TemplateCopyRequest"],
    ["pkg/client/templates.go", "TemplateGroupAdmins"],
    ["internal/types/template.go", "TemplateGroupAdmin"],
    ["internal/types/component_config_schema.go", "ComponentConfigSchema"],
    ["internal/types/component_config_schema.go", "ConfigGroup"],
    ["internal/types/component_config_schema.go", "ConfigField"],
    ["internal/types/component_config_schema.go", "ConfigOption"],
    ["internal/types/component_config_schema.go", "ConfigCondition"],
    ["internal/types/component_config_schema.go", "ConfigBinding"],
    ["internal/types/component_config_schema.go", "ConfigIssue"],
  ])("%s %s: full parity with the TS mirror in templates.ts", (goFile, name) => {
    const goTags = goJSONTags(readFileSync(join(root, goFile), "utf8"), name);
    expect(goTags.length).toBeGreaterThanOrEqual(1);
    const ts = readFileSync(join(root, "ui/src/app/lib/types/templates.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, name))).toEqual(new Set(goTags));
  });

  it("the template contract's closed value sets match Go", () => {
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/templates.ts"), "utf8"));
    const union = (name: string) => {
      const m = new RegExp(`export type ${name} =([^;]+);`).exec(ts);
      if (!m) throw new Error(`type ${name} not found`);
      return new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]));
    };
    const client = readFileSync(join(root, "pkg/client/templates.go"), "utf8");
    const schema = readFileSync(join(root, "internal/types/component_config_schema.go"), "utf8");
    const template = readFileSync(join(root, "internal/types/template.go"), "utf8");
    const consts = (src: string, re: RegExp) => new Set([...src.matchAll(re)].map((m) => m[1]));
    expect(union("TemplateScope")).toEqual(consts(template, /\bTemplateScope\w+\s+TemplateScope = "([a-z_]+)"/g));
    expect(union("TemplateKind")).toEqual(consts(template, /\bTemplateKind\w+\s+TemplateKind = "([a-z_]+)"/g));
    expect(union("TemplateCoverage")).toEqual(consts(client, /\bTemplateCoverage\w+\s+TemplateCoverage = "([a-z_]+)"/g));
    expect(union("TemplateFormat")).toEqual(consts(client, /\bTemplateFormat\w+\s+TemplateFormat = "([a-z_]+)"/g));
    expect(union("TemplatePart")).toEqual(consts(client, /\bTemplatePart\w+\s+TemplatePart = "([a-z_]+)"/g));
    expect(union("ConfigFieldKind")).toEqual(consts(schema, /\bConfigKind\w+\s+ConfigFieldKind = "([a-z_]+)"/g));
    expect(union("ConfigBindTarget")).toEqual(consts(schema, /\bConfigBind\w+\s+ConfigBindTarget = "([a-z_]+)"/g));
    expect(client).toContain(`TemplateDocumentVersion = "wardyn/v1"`);
    expect(client).toContain(`TemplateDocumentKind    = "RunTemplate"`);
  });

  it("the component configuration schema bounds match Go", () => {
    const schema = readFileSync(join(root, "internal/types/component_config_schema.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/templates.ts"), "utf8");
    const go = (name: string) => Number(new RegExp(`\\b${name}\\s*=\\s*(\\d+)`).exec(schema)?.[1]);
    expect(go("MaxConfigSchemaFields")).toBe(64);
    for (const [goName, tsName] of [
      ["MaxConfigSchemaFields", "maxFields"],
      ["MaxConfigSchemaGroups", "maxGroups"],
      ["MaxConfigOptions", "maxOptions"],
      ["MaxConfigLabelRunes", "maxLabelRunes"],
      ["MaxConfigDescriptionRunes", "maxDescriptionRunes"],
      ["MaxConfigOptionValueRunes", "maxOptionValueRunes"],
    ]) {
      expect(Number(new RegExp(`${tsName}:\\s*(\\d+)`).exec(ts)?.[1]), tsName).toBe(go(goName));
    }
    expect(Number(/maxBytes:\s*(\d+) \* 1024/.exec(ts)?.[1]) * 1024).toBe(64 << 10);
    expect(schema).toMatch(/MaxConfigSchemaBytes\s*= 64 << 10/);
  });

  it("run placement and evidence include the legacy empty value and match Go", () => {
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/runs.ts"), "utf8"));
    const go = readFileSync(join(root, "internal/types/placement.go"), "utf8");
    for (const [name, goType] of [["RunPlacement", "Placement"], ["RunEvidenceSource", "RunEvidenceSource"]]) {
      const body = new RegExp(`export type ${name} =([^;]+);`).exec(ts);
      expect(body, name).not.toBeNull();
      const values = new Set([...body![1].matchAll(/"([a-z_]*)"/g)].map((m) => m[1]));
      const goValues = [...go.matchAll(new RegExp(`\\b\\w+\\s+${goType} = "([a-z_]+)"`, "g"))].map((m) => m[1]);
      expect(goValues.length, goType).toBe(2);
      expect(values).toEqual(new Set(["", ...goValues]));
    }
  });

  it("ComponentSaved (POST/PUT /me/components, PUT /components/{id}): Component plus requirements", () => {
    const go = readFileSync(join(root, "pkg/client/components.go"), "utf8");
    expect(go).toMatch(/type ComponentSaved struct \{\n\tComponent\n/);
    const ts = readFileSync(join(root, "ui/src/app/lib/types/components.ts"), "utf8");
    expect(ts).toMatch(/export interface ComponentSaved extends Component \{/);
    expect(new Set(tsInterfaceTopKeys(ts, "ComponentSaved"))).toEqual(new Set(goJSONTags(go, "ComponentSaved")));
  });

  it("PolicySaved (POST /policies, PUT /policies/{id}): RunPolicy plus the component requirement rows", () => {
    const go = readFileSync(join(root, "pkg/client/policies.go"), "utf8");
    expect(go).toMatch(/type PolicySaved struct \{\n\ttypes\.RunPolicy\n\tRequirements \[\]ComponentRequirement `json:"requirements"`\n\}/);
    const ts = readFileSync(join(root, "ui/src/app/lib/api/policies.ts"), "utf8");
    expect(ts).toMatch(/export type SaveRequirement = ComponentRequirement;/);
    expect(ts).toMatch(/export type PolicySaved = RunPolicy & \{ requirements: SaveRequirement\[\] \};/);
  });

  it("component closed value sets (delivery modes, fact status, reason, lane, kind) match Go", () => {
    const ts = readFileSync(join(root, "ui/src/app/lib/types/components.ts"), "utf8");
    const typeGo = readFileSync(join(root, "internal/types/component.go"), "utf8");
    const factsGo = readFileSync(join(root, "internal/api/components_facts.go"), "utf8");
    const runGo = readFileSync(join(root, "internal/api/components_run.go"), "utf8");
    const providerGo = readFileSync(join(root, "internal/types/workspace_provider.go"), "utf8");
    const union = (name: string) => {
      const m = new RegExp(`export type ${name} =([^;]+);`).exec(stripComments(ts));
      if (!m) throw new Error(`type ${name} not found`);
      return new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]));
    };
    // Open-ended on purpose: every const of the Go type, whatever its name, so an
    // ADDED value fails until the TS union names it (a name list would only catch renames).
    const consts = (src: string, pattern: string) => new Set([...src.matchAll(new RegExp(pattern, "g"))].map((m) => m[1]));
    expect(union("ComponentDeliveryMode")).toEqual(consts(typeGo, '\\bComponentDelivery\\w+\\s*=\\s*"([a-z_]+)"'));
    const statusSrc = /What a fact's status says\.\s*\nconst \(([\s\S]*?)\n\)/.exec(factsGo)?.[1];
    expect(statusSrc, "the fact status const block moved").toBeDefined();
    expect(union("ComponentFactStatus")).toEqual(consts(statusSrc!, '\\bcomponent\\w+\\s*=\\s*"([a-z_]+)"'));
    expect(union("ComponentFactStatus").size).toBeGreaterThanOrEqual(4);
    // org, self and inline are the gate's; "workspace" is the Git provider row's literal.
    expect(union("ComponentFactReason")).toEqual(new Set([...consts(runGo, '\\bcomponentSource\\w+\\s*=\\s*"([a-z_]+)"'), "workspace", "agent"]));
    expect(factsGo).toMatch(/Reason: "workspace"/);
    expect(union("ComponentFactLane")).toEqual(
      new Set([...consts(providerGo, '\\bGitLane\\w+\\s+GitLane = "([a-z_]+)"'), ...consts(factsGo, '\\bgitLane\\w+\\s*=\\s*"([a-z_]+)"')]),
    );
    expect(union("ComponentFactKind")).toEqual(
      new Set([...typeGo.matchAll(/Component(?:Custom|GitProvider|Agent|GitPAT)\s+ComponentKind = "([a-z_]+)"/g)].map((m) => m[1])),
    );
  });

  // Every Go GrantKind, so an added kind fails until policy.ts names it. policy-tab-copy.ts's
  // display labels are copy and are not pinned here.
  it("GrantKind: the TS union is exactly the Go GrantKind consts", () => {
    const go = readFileSync(join(root, "internal/types/types.go"), "utf8");
    const policyTs = readFileSync(join(root, "ui/src/app/lib/types/policy.ts"), "utf8");
    const goKinds = new Set([...go.matchAll(/\bGrant\w+\s+GrantKind = "([a-z_]+)"/g)].map((m) => m[1]));
    expect(goKinds.size).toBeGreaterThanOrEqual(7);
    const m = /export type GrantKind =([^;]+);/.exec(stripComments(policyTs));
    if (!m) throw new Error("type GrantKind not found");
    expect(new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]))).toEqual(goKinds);
  });

  it("RunState: the TS union is exactly the Go RunState consts, and QUEUED is not terminal", () => {
    const go = readFileSync(join(root, "internal/types/types.go"), "utf8");
    const goStates = new Set([...go.matchAll(/\bRun\w+\s+RunState = "([A-Z_]+)"/g)].map((m) => m[1]));
    expect(goStates).toContain("QUEUED");
    const m = /export type RunState =([^;]+);/.exec(stripComments(runsTs));
    if (!m) throw new Error("type RunState not found");
    expect(new Set([...m[1].matchAll(/"([A-Z_]+)"/g)].map((x) => x[1]))).toEqual(goStates);
    expect(tsInterfaceBody(runsTs, "AgentRun")).toMatch(/admitted_at\?: string;/);
    expect(go).toMatch(/AdmittedAt \*time\.Time\s+`json:"admitted_at,omitempty"`/);
  });

  // Q-c: the queue's surface. A waiting run's place and a pool's slot counts are the same fields in Go and TS.
  it.each([
    ["internal/types/types.go", "RunQueue", "runs.ts", "RunQueue"],
    ["pkg/client/runner_pools.go", "PoolSlots", "runner-pools.ts", "PoolSlots"],
    ["pkg/client/runner_pools.go", "RunnerPoolCatalogueEntry", "runner-pools.ts", "RunnerPoolCatalogueEntry"],
    ...["PoolMacOSVM", "PoolMacOSBase"].map((n): [string, string, string, string] => ["pkg/client/runner_pools.go", n, "runner-pools.ts", n]),
  ])("%s %s: full parity with the TS %s %s mirror", (goFile, goName, tsFile, tsName) => {
    const go = readFileSync(join(root, goFile), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types", tsFile), "utf8");
    const goTags = goJSONTags(go, goName);
    expect(goTags.length).toBeGreaterThanOrEqual(5);
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });

  it("AgentRun.queue and the slot fields are on the wire in Go and TS", () => {
    const go = readFileSync(join(root, "internal/types/types.go"), "utf8");
    expect(go).toMatch(/Queue\s+\*RunQueue\s+`json:"queue,omitempty"`/);
    expect(tsInterfaceBody(runsTs, "AgentRun")).toMatch(/queue\?: RunQueue;/);
    const pf = readFileSync(join(root, "ui/src/app/lib/types/preflight.ts"), "utf8");
    const pv = readFileSync(join(root, "ui/src/app/lib/types/policy-preview.ts"), "utf8");
    expect(tsInterfaceBody(pf, "PreflightResult")).toMatch(/runner_pool_slots\?: PoolSlots;/);
    expect(tsInterfaceBody(pv, "PolicyPreviewResult")).toMatch(/runner_pool_slots\?: PoolSlots;/);
    expect(readFileSync(join(root, "pkg/client/runs_create.go"), "utf8")).toMatch(/RunnerPoolSlots \*PoolSlots\s+`json:"runner_pool_slots,omitempty"`/);
  });

  // The three read-side runner facts: runner_online is a pointer on the Go side because false is a fact
  // (offline) and absent is unknown, so the console reads `runner_online === false` for its offline arms.
  it("AgentRun carries the runner name, liveness and last seen, with liveness a pointer", () => {
    const go = readFileSync(join(root, "internal/types/types.go"), "utf8");
    expect(go).toMatch(/RunnerOnline\s+\*bool\s+`json:"runner_online,omitempty"`/);
    expect(go).toMatch(/RunnerName\s+string\s+`json:"runner_name,omitempty"`/);
    expect(go).toMatch(/RunnerLastSeenAt\s+\*time\.Time\s+`json:"runner_last_seen_at,omitempty"`/);
    const body = tsInterfaceBody(runsTs, "AgentRun");
    expect(body).toMatch(/runner_online\?: boolean;/);
    expect(body).toMatch(/runner_name\?: string;/);
    expect(body).toMatch(/runner_last_seen_at\?: string;/);
  });

  // AutonomyResolution.bound_by names a rubric row or the org's component cap.
  it("AutonomyBoundKey names the Go component-cap cause beside the rubric rows", () => {
    const go = readFileSync(join(root, "internal/api/runs_autonomy_components.go"), "utf8");
    const cause = /\bcomponentAutonomyCause\s*=\s*"([a-z_]+)"/.exec(go)?.[1];
    expect(cause).toBe("custom_component");
    const govTs = readFileSync(join(root, "ui/src/app/lib/api/governance.ts"), "utf8");
    const m = /export type AutonomyBoundKey =([^;]+);/.exec(stripComments(govTs));
    expect(m?.[1]).toContain(`"${cause}"`);
    expect(tsInterfaceBody(govTs, "AutonomyResolution")).toMatch(/bound_by\?: AutonomyBoundKey\[\];/);
  });

  it("GovernanceLimits.deny_placements is the Go field, typed by the closed placement set", () => {
    const goGov = readFileSync(join(root, "internal/types/governance.go"), "utf8");
    expect(goGov).toMatch(/DenyPlacements\s+\[\]Placement\s+`json:"deny_placements,omitempty"`/);
    const govTs = readFileSync(join(root, "ui/src/app/lib/api/governance.ts"), "utf8");
    expect(tsInterfaceBody(govTs, "GovernanceLimits")).toMatch(/deny_placements\?: PlacementValue\[\];/);
  });

  it("UIApp: the Go tags are the TS keys, and the server's application rule is the interactive form the console sends (#1994)", () => {
    const policyGo = readFileSync(join(root, "internal/types/policy.go"), "utf8");
    expect(tsInterfaceTopKeys(runsTs, "UIApp").sort()).toEqual(goJSONTags(policyGo, "UIApp").sort());
    const shapeGo = readFileSync(join(root, "internal/api/run_shape.go"), "utf8");
    expect(shapeGo).toContain("experience interactive with startup kind command and ui_apps");
  });

  it("SetupItemResidency names every residency the setup checklist emits", () => {
    const goRaw = readFileSync(join(root, "internal/api/compose_setup.go"), "utf8");
    const tsRuns = readFileSync(join(root, "ui/src/app/lib/types/preflight.ts"), "utf8");
    const union = /export type SetupItemResidency =([^;]+);/.exec(stripComments(tsRuns))?.[1] ?? "";
    const tsValues = new Set([...union.matchAll(/"([a-z_]+)"/g)].map((m) => m[1]));
    // Code only: whole-line comments (the field's doc block quotes every value) are dropped,
    // so a value counts only when something assigns it.
    const go = goRaw.replace(/^\s*\/\/.*$/gm, "");
    const assigned = new Set<string>();
    for (const m of go.matchAll(/\bResidency\s*[:=]\s*"([a-z_]+)"(?!\s*,\s*")/g)) assigned.add(m[1]);
    // `it.Status, it.Residency = "satisfied", "none"`
    for (const m of go.matchAll(/\bResidency\s*=\s*"[a-z_]+",\s*"([a-z_]+)"/g)) assigned.add(m[1]);
    // add(secret, label, residency) in setupSecretItems
    for (const m of go.matchAll(/\badd\([^\n]*,\s*"([a-z_]+)"\)/g)) assigned.add(m[1]);
    // Five since 0.9.4: an llm_access row is always proxy_injected, so nothing assigns resident_mount.
    expect(assigned.size).toBeGreaterThanOrEqual(5);
    expect(tsValues).toEqual(assigned);
  });

});
