/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// T-69 — Go->TS wire parity for the DTOs the F8 console-e2e audit named that
// had no source-parity probe yet: SetupStatus, ApprovalRequest, and the
// attach-mode control
// frame (attachModeMsg + its nested attachHolderView, `attach_holder.go`
// 215-263 — the shape ui/e2e/attach-stub.ts hand-builds against). SiteConfig,
// AgentRun, RunPolicySpec, AuditEvent, SCMAccess, CapabilityGrant and Me
// already have this probe (runs.wire.fields.test.ts §C/D, health.test.ts
// F010) — this file does not repeat them.
//
// Same technique as those siblings: read the Go struct and the TS interface
// as TEXT and diff their json-tag / property-name sets, rather than
// hand-retyping either side (a hand-typed list drifts silently; this fails
// loudly the moment either source changes). goJSONTags/tsInterfaceKeys are
// copied from runs.wire.fields.test.ts's own copy (health.test.ts and
// approvals.wire.test.ts each carry their own too) — each parity file stays a
// standalone probe runnable on its own, per the header comment convention
// those files already establish.
//
// tsMembers extends that idiom with brace-depth tracking: SetupStatus
// declares several fields as INLINE anonymous object types
// (`auth: { mode: ...; ... }`, `platform: { os: string; wsl: boolean }`)
// rather than named interfaces, so the flat line-by-line regex the other files
// use would misread "mode"/"driver"/etc. as SetupStatus's OWN keys. The same
// walk hands back each inline body, so those nested shapes are pinned against
// their Go structs (SetupAuth, SetupRunner, ...) too. Comments are stripped
// first so example JSON or prose braces in a doc comment can't shift the depth
// count either.
//
// Run: cd ui && pnpm vitest run src/app/lib/types/wire-parity.test.ts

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

// The keys of an inline object type declared as one member of an interface —
// SetupStatus's `auth: { ... }`, `runner: { ... }` and the rest.
function tsInlineKeys(src: string, iface: string, member: string): string[] {
  const body = tsMembers(tsInterfaceBody(src, iface)).get(member);
  if (body == null) throw new Error(`${iface}.${member} is not an inline object type`);
  return [...tsMembers(body).keys()];
}

describe("source parity — Go DTOs vs their TS mirrors (T-69)", () => {
  const root = repoRoot();
  const setupGo = readFileSync(join(root, "internal/api/setup.go"), "utf8");
  const setupChecksGo = readFileSync(join(root, "internal/api/setup_checks.go"), "utf8");
  const harnessToolGo = readFileSync(join(root, "internal/api/setup_integrations.go"), "utf8");
  const attachGo = readFileSync(join(root, "internal/api/attach_holder.go"), "utf8");
  const typesGo = readFileSync(join(root, "internal/types/types.go"), "utf8");
  const setupTs = readFileSync(join(root, "ui/src/app/lib/types/setup.ts"), "utf8");
  const runsTs = readFileSync(join(root, "ui/src/app/lib/types/runs.ts"), "utf8");
  const runCapacityTs = readFileSync(join(root, "ui/src/app/lib/types/run-capacity.ts"), "utf8");
  const approvalsTs = readFileSync(join(root, "ui/src/app/lib/types/approvals.ts"), "utf8");

  it("SetupStatus: every Go tag is mirrored, and every TS key besides the UI-only `unreachable` is a Go tag", () => {
    const goTags = goJSONTags(setupGo, "SetupStatus");
    expect(goTags.length).toBeGreaterThanOrEqual(20); // stale-regex guard
    const tsKeys = tsInterfaceTopKeys(setupTs, "SetupStatus");
    expect(tsKeys.length).toBeGreaterThanOrEqual(20);
    const omitted = goTags.filter((t) => !tsKeys.includes(t));
    expect(omitted, "handleSetupStatus sends these but the TS SetupStatus mirror cannot read them").toEqual([]);
    // `unreachable` is the one documented exception (setup.ts's own doc
    // comment: "UI-ONLY, never on the wire" — api.getSetupStatus()'s network
    // -error fallback, never emitted by handleSetupStatus).
    const unknown = tsKeys.filter((k) => k !== "unreachable" && !goTags.includes(k));
    expect(unknown, "TS claims these SetupStatus keys but Go never sends them").toEqual([]);
  });

  // SetupStatus's nested DTOs — most of the /setup/status surface. The test
  // above proves only that `auth`, `checks`, ... exist; these pin what is inside
  // them (SetupCheck.blocking is the 0.7.8 server-side setup gate). Named TS
  // interfaces first, then the members setup.ts declares as inline types.
  it.each([
    ["SetupCheck", setupChecksGo],
    ["SetupProvider", setupGo],
    ["SetupHarnessTool", harnessToolGo],
  ])("%s: full parity with the TS mirror of the same name", (name, goSrc) => {
    const goTags = goJSONTags(goSrc, name);
    expect(goTags.length).toBeGreaterThan(0);
    expect(new Set(tsInterfaceTopKeys(setupTs, name))).toEqual(new Set(goTags));
  });

  it.each([
    ["SetupAuth", "auth"],
    ["SetupRunner", "runner"],
    ["SetupSecrets", "secrets"],
    ["SetupAgeKey", "age_key"],
    ["SetupPlatform", "platform"],
    ["SetupFeatures", "features"],
  ])("%s: full parity with SetupStatus.%s's inline TS type", (goName, member) => {
    const goTags = goJSONTags(setupGo, goName);
    expect(goTags.length).toBeGreaterThan(0);
    expect(new Set(tsInlineKeys(setupTs, "SetupStatus", member))).toEqual(new Set(goTags));
  });

  it("CLISignInHealthz: every Go tag is on /healthz and in health()'s mirror", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/types/cli_sign_in.go"), "utf8"), "CLISignInHealthz");
    const healthzGo = readFileSync(join(root, "internal/api/healthz.go"), "utf8");
    const healthTs = stripComments(readFileSync(join(root, "ui/src/app/lib/api/health.ts"), "utf8"));
    expect(goTags).toEqual(["cli_sign_in", "cli_paste_sign_in", "cli_sign_in_origin"]);
    for (const tag of goTags) {
      expect(healthzGo, tag).toContain(`"${tag}"`);
      expect(healthTs, tag).toMatch(new RegExp(`\\b${tag}\\?:`));
    }
  });

  it("GET /runs ?sponsored=: the TS option is exactly the non-empty values the Go switch accepts (#2513)", () => {
    const filterGo = readFileSync(join(root, "internal/api/runs_list_filter.go"), "utf8");
    const sw = filterGo.match(/switch sponsored \{\s*case ([^:]+):/);
    if (!sw) throw new Error("runs_list_filter.go: no `switch sponsored` found");
    const goValues = [...sw[1].matchAll(/"([^"]*)"/g)].map((m) => m[1]).filter((v) => v !== "");
    const runsApiTs = stripComments(readFileSync(join(root, "ui/src/app/lib/api/runs.ts"), "utf8"));
    const field = runsApiTs.match(/\bsponsored\?:\s*([^;]+);/);
    if (!field) throw new Error("runs.ts: RunsListFilter has no `sponsored?:` option");
    const tsValues = [...field[1].matchAll(/"([^"]*)"/g)].map((m) => m[1]);
    expect(goValues).toEqual(["exclude"]);
    expect(new Set(tsValues)).toEqual(new Set(goValues));
  });

  it("SetupProviderAccess (`provider_access`): full parity with the TS mirror", () => {
    const providerAccessGo = readFileSync(join(root, "internal/api/provider_access.go"), "utf8");
    const goTags = goJSONTags(providerAccessGo, "SetupProviderAccess");
    expect(goTags.length).toBeGreaterThanOrEqual(5);
    expect(new Set(tsInterfaceTopKeys(setupTs, "SetupProviderAccess"))).toEqual(new Set(goTags));
  });

  it("ApprovalRequest (`Approval`): full parity with the TS mirror", () => {
    const goTags = goJSONTags(typesGo, "ApprovalRequest");
    expect(goTags.length).toBeGreaterThanOrEqual(10);
    const tsKeys = tsInterfaceTopKeys(approvalsTs, "ApprovalRequest");
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
  });

  // AttachModeFrame — the ONE server->client control frame on the attach
  // WebSocket (attach_holder.go:215-263), hand-mirrored in ui/e2e/attach-stub.ts
  // against this same Go source rather than a shared type, per that file's own
  // header comment. Two Go structs, two TS interfaces.
  it("attachModeMsg (`AttachModeFrame`): full parity with the TS AttachModeMsg mirror", () => {
    const goTags = goJSONTags(attachGo, "attachModeMsg");
    expect(goTags.length).toBeGreaterThanOrEqual(3);
    const tsKeys = tsInterfaceTopKeys(runsTs, "AttachModeMsg");
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
  });

  it("WallsBlockRunner (nested in ApprovalRequest as `walls_block_runner`): full parity with the TS mirror", () => {
    const goTags = goJSONTags(typesGo, "WallsBlockRunner");
    expect(goTags.length).toBeGreaterThanOrEqual(4);
    expect(new Set(tsInterfaceTopKeys(approvalsTs, "WallsBlockRunner"))).toEqual(new Set(goTags));
  });

  it("attachHolderView (nested in AttachModeFrame as `holder`): full parity with the TS AttachHolder mirror", () => {
    const goTags = goJSONTags(attachGo, "attachHolderView");
    expect(goTags.length).toBeGreaterThanOrEqual(6);
    const tsKeys = tsInterfaceTopKeys(runsTs, "AttachHolder");
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
  });

  // GET /model-providers' body (#970): the stored block (ModelProviders,
  // embedded) plus connected_people, mirrored as ModelProvidersRead extending
  // ModelProviders.
  it("ModelProvidersRead (GET /model-providers): full parity with the TS ModelProvidersRead mirror", () => {
    const siteTs = readFileSync(join(root, "ui/src/app/lib/types/site.ts"), "utf8");
    const blockGo = readFileSync(join(root, "internal/types/model_provider.go"), "utf8");
    expect(blockGo).toMatch(/type ModelProvidersRead struct \{\n\tModelProviders\n/);
    expect(siteTs).toMatch(/export interface ModelProvidersRead extends ModelProviders \{/);
    expect(new Set(tsInterfaceTopKeys(siteTs, "ModelProvidersRead"))).toEqual(new Set(goJSONTags(blockGo, "ModelProvidersRead")));
    expect(new Set(tsInterfaceTopKeys(siteTs, "ModelProviders"))).toEqual(new Set(goJSONTags(blockGo, "ModelProviders")));
  });

  it("RunnerSettings: default-off admission block mirrors the Go wire shape", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/types/site_config.go"), "utf8"), "RunnerSettings");
    expect(goTags).toEqual(["enabled", "require_managed_device", "mdm_device_ca_pem", "mdm_device_crl_url", "mdm_device_crl_urls",
      "mdm_device_cert_required", "mdm_device_cert_match", "machine_kind_denials"]);
    const tsKeys = tsInterfaceTopKeys(readFileSync(join(root, "ui/src/app/lib/types/site.ts"), "utf8"), "RunnerSettings");
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
    const matchGo = goJSONTags(readFileSync(join(root, "internal/types/site_config.go"), "utf8"), "MDMDeviceCertMatch");
    expect(matchGo).toEqual(["client_auth_required", "subject_o", "subject_ou"]);
    expect(new Set(tsInterfaceTopKeys(readFileSync(join(root, "ui/src/app/lib/types/site.ts"), "utf8"), "MDMDeviceCertMatch"))).toEqual(new Set(matchGo));
  });

  // 0.8.6 fleet-fl4: GET /admin/runs/capacity. The store structs (RunCapacityRunner
  // embeds RunCapacitySums, so its own tag set is `basis`, and the TS interface
  // extends the sums), then the handler's envelope: an anonymous struct embedding
  // store.RunCapacity, so the response's keys are RunCapacity's plus its two.
  it.each([
    ["RunCapacitySums", "RunCapacitySums"],
    ["RunCapacityRunner", "RunCapacityRunner"],
    ["RunCapacityOwner", "RunCapacityOwner"],
    ["RunCapacityAge", "RunCapacityAge"],
    ["RunCapacityUnschedulable", "RunCapacityUnschedulable"],
    ["RunCapacity", "RunCapacity"],
  ])("%s (GET /admin/runs/capacity): full parity with the TS mirror", (goName, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/store/store_run_capacity.go"), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(1);
    expect(new Set(tsInterfaceTopKeys(runCapacityTs, tsName))).toEqual(new Set(goTags));
  });

  it("RunCapacityResponse (GET /admin/runs/capacity): the handler adds generated_at and basis to RunCapacity", () => {
    const handlerGo = readFileSync(join(root, "internal/api/runs_capacity.go"), "utf8");
    expect(handlerGo).toMatch(/GeneratedAt time\.Time\s+`json:"generated_at"`/);
    expect(handlerGo).toMatch(/Basis\s+string\s+`json:"basis"`\n\t\tstore\.RunCapacity\n/);
    expect(new Set(tsInterfaceTopKeys(runCapacityTs, "RunCapacityResponse"))).toEqual(new Set(["generated_at", "basis"]));
  });

  // #1215: GET /branding/settings is the public subset (brandingPublic, embedded)
  // plus brandingSettings' own keys, which is everything the TS Branding mirror
  // declares — logo_from_file, the read-only file-delivered mark, included.
  it("brandingSettings (GET /branding/settings): full parity with the TS Branding mirror", () => {
    const brandingGo = readFileSync(join(root, "internal/api/branding.go"), "utf8");
    expect(brandingGo).toMatch(/type brandingSettings struct \{\n\tbrandingPublic\n/);
    const goTags = [...goJSONTags(brandingGo, "brandingPublic"), ...goJSONTags(brandingGo, "brandingSettings")];
    expect(goTags).toContain("logo_from_file");
    const tsKeys = tsInterfaceTopKeys(readFileSync(join(root, "ui/src/app/lib/branding.ts"), "utf8"), "Branding");
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
  });

  // #923's two reads: the Images tab's catalog row and the Available to view.
  it.each([
    ["BaseImageEntry", "internal/types/workspace_contract.go", "BaseImageEntry", "ui/src/app/lib/types/workspaces.ts"],
    ["availabilityView", "internal/api/permissions_availability.go", "AvailabilityView", "ui/src/app/lib/types/permissions.ts"],
    // #1428: the Azure DevOps row's `entra` block, which now carries the token
    // lifetimes (pat_max_hours, pat_max_days) the console writes.
    ["ADOEntraConfig", "internal/types/workspace_provider.go", "ADOEntraConfig", "ui/src/app/lib/types/site.ts"],
    ["GitProvider", "internal/types/workspace_provider.go", "GitProvider", "ui/src/app/lib/types/site.ts"],
    // #1991: the keep_main_drive switch the organisation turns on beside member_create.
    ["MemberDrivePolicy", "internal/types/workspace_provider.go", "MemberDrivePolicy", "ui/src/app/lib/types/site.ts"],
    // #1428: the per-person token console's reads.
    ["adoOrgCheckResult", "internal/api/ado_pat_orgcheck.go", "ADOOrgCheck", "ui/src/app/lib/types/ado-pat.ts"],
    ["adoPATRefusal", "internal/api/ado_pat_refusal.go", "ADOPATRefusal", "ui/src/app/lib/types/ado-pat.ts"],
    ["adoRunToken", "internal/api/ado_pat_console.go", "ADORunToken", "ui/src/app/lib/types/ado-pat.ts"],
    ["ADOPATAccess", "internal/api/ado_pat_console.go", "ADOPATAccess", "ui/src/app/lib/types/ado-pat.ts"],
    // #1991: the drive catalogue's create block, keep_work_folder and enforcement included.
    ["MemberDriveCreate", "pkg/client/me_drives.go", "MemberDriveCreate", "ui/src/app/lib/api/me-drives.ts"],
    // Kept macOS VM machines: the person's list, its envelope, the create request's machine and the run read's.
    ["KeptMachine", "pkg/client/machines.go", "KeptMachine", "ui/src/app/lib/types/kept-machine.ts"],
    ["MyMachines", "pkg/client/machines.go", "MyMachines", "ui/src/app/lib/types/kept-machine.ts"],
    ["RunMachine", "pkg/client/machines.go", "RunMachineRequest", "ui/src/app/lib/types/kept-machine.ts"],
    ["runMachineView", "internal/api/run_kept_machine.go", "RunMachine", "ui/src/app/lib/types/kept-machine.ts"],
    // GET /me's `service` block, present only for a service identity's token.
    ["meServiceReach", "internal/api/me_service_reach.go", "ServiceReach", "ui/src/app/lib/api/health.ts"],
    ["meReachPreset", "internal/api/me_service_reach.go", "ServiceReachPreset", "ui/src/app/lib/api/health.ts"],
    ["meReachWorkspace", "internal/api/me_service_reach.go", "ServiceReachWorkspace", "ui/src/app/lib/api/health.ts"],
  ])("%s: full parity with the TS mirror", (goName, goFile, tsName, tsFile) => {
    const goTags = goJSONTags(readFileSync(join(root, goFile), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(2); // stale-regex guard (ADOPATAccess has two tags)
    const tsKeys = tsInterfaceTopKeys(readFileSync(join(root, tsFile), "utf8"), tsName);
    expect(new Set(tsKeys)).toEqual(new Set(goTags));
  });
  // GET /api/v1/runs/{id}/policy (#1425): the SDK's RunPolicyView and its three
  // nested DTOs, the server struct they are pinned to, and the closed value sets.
  it.each([
    ["RunPolicyView", "runPolicyResponse", "RunPolicyView"],
    ["RunPolicySource", "runPolicySource", "RunPolicySource"],
    ["RunPolicyChange", "runPolicyChange", "RunPolicyChange"],
    ["StoredPolicyNow", "storedPolicyNow", "StoredPolicyNow"],
    ["RunPolicyHostMarks", "hostMarks", "RunPolicyHostMarks"],
    ["RunPolicySecretAsValue", "runPolicySecretAsValue", "RunPolicySecretAsValue"],
  ])("%s: full parity between pkg/client, the server struct and the TS mirror", (sdkName, serverName, tsName) => {
    const sdkGo = readFileSync(join(root, "pkg/client/run_policy.go"), "utf8");
    const serverGo = ["run_policy_view", "run_host_marks", "run_policy_as_value"]
      .map((f) => readFileSync(join(root, `internal/api/${f}.go`), "utf8")).join("");
    const sdkTags = goJSONTags(sdkGo, sdkName);
    expect(sdkTags.length).toBeGreaterThanOrEqual(3);
    expect(new Set(goJSONTags(serverGo, serverName))).toEqual(new Set(sdkTags));
    expect(new Set(tsInterfaceTopKeys(runsTs, tsName))).toEqual(new Set(sdkTags));
  });

  it("RunPolicyView value sets: source kinds, causes and stored_policy_now states match the server", () => {
    const serverGo = readFileSync(join(root, "internal/api/run_policy_view.go"), "utf8");
    const explainGo = readFileSync(join(root, "internal/api/run_policy_explain.go"), "utf8");
    const consts = (src: string, prefix: string) =>
      new Set([...src.matchAll(new RegExp(`\\b${prefix}[A-Za-z]+\\s*=\\s*"([a-z_]+)"`, "g"))].map((m) => m[1]));
    const tsUnion = (name: string) => {
      const m = new RegExp(`export type ${name} =([^;]+);`).exec(stripComments(runsTs));
      if (!m) throw new Error(`type ${name} not found`);
      return new Set([...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]));
    };
    expect(tsUnion("RunPolicySourceKind")).toEqual(consts(serverGo, "policyKind"));
    expect(tsUnion("RunPolicyCause")).toEqual(consts(explainGo, "cause"));
    expect(tsUnion("RunPolicyState")).toEqual(consts(serverGo, "policyView"));
    const states = new Set([...serverGo.matchAll(/storedPolicyNow\{State: "([a-z]+)"/g)].map((m) => m[1]));
    for (const m of serverGo.matchAll(/now\.State = "([a-z]+)"/g)) states.add(m[1]);
    const tsStates = /state: ([^;]+);/.exec(tsInterfaceBody(runsTs, "StoredPolicyNow"))![1];
    expect(new Set([...tsStates.matchAll(/"([a-z]+)"/g)].map((m) => m[1]))).toEqual(states);
  });

  // ADOPATAccess.last_token is an inline object type; adoLastToken is its Go struct.
  it("adoLastToken: full parity with the TS ADOPATAccess.last_token inline type", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/api/ado_pat_console.go"), "utf8"), "adoLastToken");
    expect(goTags.length).toBeGreaterThanOrEqual(2);
    const adoPatTs = readFileSync(join(root, "ui/src/app/lib/types/ado-pat.ts"), "utf8");
    expect(new Set(tsInlineKeys(adoPatTs, "ADOPATAccess", "last_token"))).toEqual(new Set(goTags));
  });

  // GET /runs/{id}/output: RunOutput mirrors runOutputResponse.
  it("runOutputResponse (GET /runs/{id}/output): full parity with the TS RunOutput mirror", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/api/run_output.go"), "utf8"), "runOutputResponse");
    expect(goTags.length).toBeGreaterThanOrEqual(7);
    const outTs = readFileSync(join(root, "ui/src/app/lib/types/run-output.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(outTs, "RunOutput"))).toEqual(new Set(goTags));
  });

  // Several agents in one run (WARDYN_MULTI_AGENT_TASKS): each agent's state on the output read, and the switch on setup status.
  it("runAgentState (GET /runs/{id}/output agents[]): full parity with the TS RunAgentState mirror", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/api/run_multi_agent.go"), "utf8"), "runAgentState");
    expect(goTags.length).toBeGreaterThanOrEqual(3);
    const outTs = readFileSync(join(root, "ui/src/app/lib/types/run-output.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(outTs, "RunAgentState"))).toEqual(new Set(goTags));
  });

  // A desktop recording's stretch of the audit chain (#2968, the replay's tamper-evident log).
  it.each([
    ["AuditChainRange", 7],
    ["AuditChainMark", 2],
  ])("%s (GET /runs/{id}/recording-chain): full parity with the TS mirror", (name, min) => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/store/auditchain_range.go"), "utf8"), name);
    expect(goTags.length).toBeGreaterThanOrEqual(min);
    const recTs = readFileSync(join(root, "ui/src/app/lib/api/recordings.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(recTs, name))).toEqual(new Set(goTags));
  });

  it("SetupFeatures (GET /setup/status features): full parity with the TS SetupStatus.features inline type", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/api/setup.go"), "utf8"), "SetupFeatures");
    expect(goTags).toContain("multi_agent_tasks");
    const setupTs = readFileSync(join(root, "ui/src/app/lib/types/setup.ts"), "utf8");
    expect(new Set(tsInlineKeys(setupTs, "SetupStatus", "features"))).toEqual(new Set(goTags));
  });

  // internal/types/machine.go: AgentRun.vm_machine and machine_kind.
  it("VMMachine: full parity with the TS VMMachine mirror", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/types/machine.go"), "utf8"), "VMMachine");
    expect(goTags).toContain("guest_os");
    const runsTs = readFileSync(join(root, "ui/src/app/lib/types/runs.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(runsTs, "VMMachine"))).toEqual(new Set(goTags));
  });

  it("MachineKind: the TS VMKind is exactly Go's non-container kinds", () => {
    const machineGo = readFileSync(join(root, "internal/types/machine.go"), "utf8");
    const consts = new Map([...machineGo.matchAll(/^\s*(Machine\w+)\s+MachineKind\s*=\s*"([a-z_]+)"/gm)].map((m) => [m[1], m[2]] as const));
    // The kinds the server accepts are the case list in MachineKind.Validate, not the constants alone: a kind
    // declared and left out of it (or listed and not declared) is refused or unknown at run time.
    const cases = /func \(k MachineKind\) Validate\(\) error \{\s*switch k \{\s*case ([^:]+):/.exec(machineGo);
    if (!cases) throw new Error("machine.go: no case list in MachineKind.Validate");
    const goKinds = cases[1].split(",").map((c) => c.trim()).filter((c) => c !== '""').map((c) => {
      const v = consts.get(c);
      if (v === undefined) throw new Error(`machine.go: Validate lists ${c}, which is no MachineKind constant`);
      return v;
    });
    expect(new Set(goKinds)).toEqual(new Set(consts.values()));
    expect(goKinds).toContain("macos_vm");
    const kindTs = readFileSync(join(root, "ui/src/app/lib/types/machine-kind.ts"), "utf8");
    const vm = /export type VMKind = ([^;]+);/.exec(kindTs);
    if (!vm) throw new Error("machine-kind.ts: no VMKind");
    const tsVMKinds = [...vm[1].matchAll(/"([a-z_]+)"/g)].map((m) => m[1]);
    const NOT_IN_CONSOLE_YET = ["windows_vm"]; // the server knows it, the console does not offer it; the console row that does removes it
    expect(new Set(tsVMKinds)).toEqual(new Set(goKinds.filter((k) => k !== "container" && !NOT_IN_CONSOLE_YET.includes(k))));
  });

  // GET /runs/{id}/sign-in: RunSignIn mirrors runSignInResponse.
  it("runSignInResponse (GET /runs/{id}/sign-in): full parity with the TS RunSignIn mirror", () => {
    const goTags = goJSONTags(readFileSync(join(root, "internal/api/run_sign_in.go"), "utf8"), "runSignInResponse");
    expect(goTags.length).toBeGreaterThanOrEqual(3);
    const ts = readFileSync(join(root, "ui/src/app/lib/types/run-sign-in.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, "RunSignIn"))).toEqual(new Set(goTags));
  });

  // Key custody (key-l3.4): GET /key-domains and the key-domain fields of the credential inventory.
  it.each([
    ["internal/api/key_domains.go", "keyDomainRow", "key-domains.ts", "KeyDomainRow"],
    ["internal/api/key_domains.go", "keyDomainsResponse", "key-domains.ts", "KeyDomains"],
    ["internal/secretstore/keydomain/service.go", "Assignment", "key-domains.ts", "KeyDomainAssignment"],
    ["internal/api/credential_inventory.go", "credentialInventoryRow", "credentials.ts", "CredentialRow"],
  ])("%s %s: full parity with the TS %s mirror", (goFile, goName, tsFile, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, goFile), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(3);
    const ts = readFileSync(join(root, "ui/src/app/lib/api", tsFile), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });
  it.each([
    ["policyPreviewResponse", "PolicyPreviewResult"],
    ["policyPreviewSource", "PolicyPreviewSource"],
    ["policyPreviewRepository", "PolicyPreviewRepository"],
  ])("%s mirrors %s", (goName, tsName) => {
    const go = readFileSync(join(root, "internal/api/policy_preview_facts.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/policy-preview.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goJSONTags(go, goName)));
  });

  it("the policy preview's image_admission fact has the same value in Go and TS", () => {
    const go = readFileSync(join(root, "pkg/client/runs_new_run.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/new-run-contract.ts"), "utf8");
    const goValues = [...go.matchAll(/ImageAdmissionFact\s*=\s*"([^"]+)"/g)].map((m) => m[1]);
    const fact = /export type ImageAdmissionFact =([\s\S]*?);/.exec(ts)?.[1] ?? "";
    const tsValues = [...fact.matchAll(/"([^"]+)"/g)].map((m) => m[1]);
    expect(goValues).toEqual(["checked at launch"]);
    expect(tsValues).toEqual(goValues);
  });

  it("policy-preview pending reasons have the same closed enum in Go and TS", () => {
    const go = readFileSync(join(root, "internal/api/policy_preview_facts.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/policy-preview.ts"), "utf8");
    const goValues = [...go.matchAll(/policyPreviewPending\s*=\s*"([a-z_]+)"/g)].map((m) => m[1]);
    const pending = /export type PolicyPreviewPending =([\s\S]*?);/.exec(ts)?.[1] ?? "";
    const tsValues = [...pending.matchAll(/"([a-z_]+)"/g)].map((m) => m[1]);
    expect(goValues).toHaveLength(8);
    expect(new Set(tsValues)).toEqual(new Set(goValues));
  });

  // Provenance rows (A-S1): the same rows ride the preview and Review.
  it.each([
    ["provenanceRow", "ProvenanceEntry"],
    ["provSource", "ProvenanceSource"],
  ])("%s mirrors %s", (goName, tsName) => {
    const go = readFileSync(join(root, "internal/api/run_fold_provenance.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/policy-preview.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goJSONTags(go, goName)));
  });

  // Step 5's access block: the SDK structs and their TS twins.
  it.each([
    ["AccessFacts"], ["AccessRow"], ["AccessMCP"], ["AccessHost"], ["AccessCredential"], ["AccessUnlisted"],
    ["ToolPolicyFact"], ["ToolDefaultFact"], ["EffectOption"], ["LockedToolRule"],
  ])("access: %s mirrors pkg/client", (name) => {
    const go = readFileSync(join(root, "pkg/client/runs_access.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/new-run-access.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, name))).toEqual(new Set(goJSONTags(go, name)));
  });

  it("access source kinds are provenance's plus the access facts' own", () => {
    const go = readFileSync(join(root, "internal/api/run_access_facts.go"), "utf8");
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/new-run-access.ts"), "utf8"));
    const own = new Set([...go.matchAll(/\bprovKind\w+\s+=\s*"([a-z_]+)"/g)].map((m) => m[1]));
    const kind = /kind: ([^;]+);/.exec(tsInterfaceBody(ts, "AccessSource"))![1];
    expect(own).toEqual(new Set(["harness", "posture"]));
    expect(kind).toContain('ProvenanceSource["kind"]');
    const added = kind.replace('ProvenanceSource["kind"]', "");
    expect(new Set([...added.matchAll(/"([a-z_]+)"/g)].map((m) => m[1]))).toEqual(own);
  });

  it("provenance source kinds and effects are the Go closed sets", () => {
    const go = readFileSync(join(root, "internal/api/run_fold_provenance.go"), "utf8");
    const ts = stripComments(readFileSync(join(root, "ui/src/app/lib/types/policy-preview.ts"), "utf8"));
    const consts = (prefix: string) =>
      new Set([...go.matchAll(new RegExp(`\\b${prefix}\\w+\\s+(?:provEffect\\s+)?=\\s*"([a-z_]+)"`, "g"))].map((m) => m[1]));
    const union = (body: string) => new Set([...body.matchAll(/"([a-z_]+)"/g)].map((m) => m[1]));
    const kind = /kind: ([^;]+);/.exec(tsInterfaceBody(ts, "ProvenanceSource"))![1];
    const effect = /effect: ([^;]+);/.exec(tsInterfaceBody(ts, "ProvenanceEntry"))![1];
    expect(consts("provKind").size).toBe(6);
    expect(consts("provEffect").size).toBe(4);
    expect(union(kind)).toEqual(consts("provKind"));
    expect(union(effect)).toEqual(consts("provEffect"));
  });

  // Components (#1914). The stored shapes and their SDK/server twins, then the
  // facts both dry-run doors return. ComponentSaved embeds Component in Go, so
  // it is pinned separately below, as ModelProvidersRead is.
  it.each([
    ["internal/types/component.go", "ComponentDelivery", "ComponentDelivery"],
    ["internal/types/component.go", "ComponentSecret", "ComponentSecret"],
    ["internal/types/component.go", "ComponentDefinition", "ComponentDefinition"],
    ["internal/types/component.go", "Component", "Component"],
    ["internal/types/component.go", "ComponentRef", "ComponentRef"],
    ["internal/types/component.go", "ComponentCLI", "ComponentCLI"],
    ["internal/types/component.go", "ComponentMCP", "ComponentMCP"],
    ["internal/types/component_mcp.go", "ComponentMCPLaunch", "ComponentMCPLaunch"],
    ["internal/types/component.go", "CLIAWS", "CLIAWS"],
    ["internal/types/component.go", "CLIAzure", "CLIAzure"],
    ["internal/types/component.go", "CLIKubectl", "CLIKubectl"],
    ["internal/types/component.go", "CLIServiceAccount", "CLIServiceAccount"],
    ["pkg/client/components.go", "ComponentRequest", "ComponentRequest"],
    ["pkg/client/components.go", "ComponentRequirement", "ComponentRequirement"],
    ["pkg/client/components.go", "ComponentSecretView", "ComponentSecretView"],
    ["pkg/client/components.go", "OrgComponentView", "OrgComponentView"],
    ["pkg/client/components.go", "CLIView", "CLIView"],
    ["pkg/client/components.go", "MCPView", "MCPView"],
    ["pkg/client/components.go", "CatalogueCLI", "CatalogueCLI"],
    ["pkg/client/components.go", "MyComponents", "MyComponents"],
    ["internal/api/components_facts.go", "componentFact", "ComponentFact"],
    ["internal/api/components_facts.go", "componentSecretFact", "ComponentSecretFact"],
    ["internal/types/site_config.go", "ComponentSettings", "ComponentSettings", "site.ts"],
    ["internal/api/preflight.go", "preflightResponse", "PreflightResult", "preflight.ts"],
    ["internal/api/compose_setup.go", "SetupItem", "SetupItem", "preflight.ts"],
    ["internal/api/compose_setup.go", "SetupFix", "SetupFix", "preflight.ts"],
    ["internal/api/run_access_facts.go", "accessBlock", "AccessFacts", "new-run-access.ts"],
    ["internal/api/permissions.go", "meCapabilitiesResponse", "MeCapabilities", "permissions.ts"],
    ["internal/api/run_revive.go", "adminRestartResult", "AdminRestartResult", "runs.ts"],
  ])("%s %s: full parity with the TS %s mirror", (goFile, goName, tsName, tsFile = "components.ts") => {
    const goTags = goJSONTags(readFileSync(join(root, goFile), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(2); // stale-regex guard
    const ts = readFileSync(join(root, "ui/src/app/lib/types", tsFile), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });

  // The 0.9 New Run contract (pkg/client/runs_new_run.go): the request fields and
  // the dry-run facts, each pinned to its TS mirror in types/new-run-contract.ts.
  it.each([
    ["RunResources", "RequestedResources"],
    ["MainDriveApplied", "MainDriveApplied"],
    ["AppliedResources", "AppliedResources"],
    ["AppliedAmount", "AppliedAmount"],
    ["RunOverrides", "RunOverrides"],
    ["AgentOverrides", "AgentOverrides"],
    ["SecretOverride", "SecretOverride"],
    ["ADOOverrides", "ADOOverrides"],
    ["GitPATOverride", "GitPATOverride"],
    ["PushRuleOverride", "PushRuleOverride"],
    ["LocalPlacementFact", "LocalPlacementFact"],
    ["TokenScopeFact", "TokenScopeFact"],
    ["RepoAccessFact", "RepoAccessFact"],
    ["AgentModelProviderFact", "AgentModelProviderFact"],
    ["AgentHostFact", "AgentHostFact"],
    ["AgentSecretFact", "AgentSecretFact"],
    ["ManagedSettingsFact", "ManagedSettingsFact"],
    ["TelemetryFact", "TelemetryFact"],
    ["AgentFact", "AgentFact"],
    ["ImageSource", "ImageSource"],
    ["ImageFact", "ImageFact"],
    ["HarnessSetFact", "HarnessSetFact"],
    ["HarnessFact", "HarnessFact"],
    ["HarnessModelCredential", "HarnessModelCredential"],
    ["AllowedImage", "AllowedImage"],
  ])("pkg/client %s: full parity with the TS %s mirror", (goName, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, "pkg/client/runs_new_run.go"), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(1);
    const ts = readFileSync(join(root, "ui/src/app/lib/types/new-run-contract.ts"), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });

  // The drive carrier and catalogue (pkg/client/runs_create.go, pkg/client/me_drives.go).
  it.each([
    ["runs_create.go", "DriveAttachment", "types/new-run-contract.ts", "DriveAttachment"],
    ["me_drives.go", "MeDrive", "api/me-drives.ts", "MeDrive"],
    ["me_drives.go", "MeDriveCatalogue", "api/me-drives.ts", "MeDriveCatalogue"],
    // #1991: the create door now says whether a run may keep its work folder, and what binds a new drive's size.
    ["me_drives.go", "MemberDriveCreate", "api/me-drives.ts", "MemberDriveCreate"],
    // GET /runs/{id}'s agent_config_load entries.
    ["run_agent_config_load.go", "RunAgentConfigLoad", "types/run-agent-config-load.ts", "RunAgentConfigLoad"],
  ])("pkg/client/%s %s: full parity with the TS %s mirror", (goFile, goName, tsFile, tsName) => {
    const goTags = goJSONTags(readFileSync(join(root, "pkg/client", goFile), "utf8"), goName);
    expect(goTags.length).toBeGreaterThanOrEqual(2);
    const ts = readFileSync(join(root, "ui/src/app/lib", tsFile), "utf8");
    expect(new Set(tsInterfaceTopKeys(ts, tsName))).toEqual(new Set(goTags));
  });

  it("GET /runs/{id} serves agent_config_load, and the TS RunDetail carries it", () => {
    expect(readFileSync(join(root, "internal/api/runs_policy.go"), "utf8")).toMatch(/AgentConfigLoad\s+\[\]client\.RunAgentConfigLoad\s+`json:"agent_config_load,omitempty"`/);
    expect(tsInterfaceTopKeys(readFileSync(join(root, "ui/src/app/lib/types/runs.ts"), "utf8"), "RunDetail")).toContain("agent_config_load");
  });

  // #1991: the request field that keeps the run's work folder as the caller's drive.
  it("pkg/client CreateRunRequest carries keep_work_folder, and the TS request twin does too", () => {
    const goTags = goJSONTags(readFileSync(join(root, "pkg/client/runs_create.go"), "utf8"), "CreateRunRequest");
    expect(goTags).toContain("keep_work_folder");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/run-create.ts"), "utf8");
    expect(tsInterfaceTopKeys(ts, "CreateRunInput")).toContain("keep_work_folder");
  });
});

describe("Wardyn boundary wire (GET/PUT /governance/boundary, POST /governance/dry-run)", () => {
  it("each boundary DTO's TypeScript keys are exactly its Go json tags", () => {
    const root = repoRoot();
    const types = readFileSync(join(root, "internal/types/boundary.go"), "utf8");
    const api = readFileSync(join(root, "internal/api/boundary.go"), "utf8") + readFileSync(join(root, "internal/api/boundary_meet.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/api/boundary.ts"), "utf8");
    const pairs: [string, string, string][] = [
      [types, "Boundary", "Boundary"],
      [types, "BoundaryWrite", "BoundaryWrite"],
      [types, "BoundarySpec", "BoundarySpec"],
      [types, "BoundaryLimits", "BoundaryLimits"],
      [api, "boundaryReport", "BoundaryReport"],
      [api, "boundaryReportRow", "BoundaryReportRow"],
      [api, "boundaryReportAssign", "BoundaryReportAssign"],
      [api, "boundaryChange", "BoundaryChange"],
    ];
    for (const [go, goName, tsName] of pairs) {
      expect(tsInterfaceTopKeys(ts, tsName).sort(), tsName).toEqual(goJSONTags(go, goName).sort());
    }
  });
});

describe("Restriction wire (GET /governance restrictions, POST/PUT /governance/restrictions)", () => {
  it("each restriction DTO's TypeScript keys are exactly its Go json tags", () => {
    const root = repoRoot();
    const types = readFileSync(join(root, "internal/types/restriction.go"), "utf8");
    const policies = readFileSync(join(root, "internal/api/policies.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/api/restrictions.ts"), "utf8");
    const pairs: [string, string, string][] = [
      [types, "Restriction", "Restriction"],
      [types, "RestrictionMember", "RestrictionMember"],
      [types, "RestrictionWrite", "RestrictionWrite"],
      [types, "RestrictionSpec", "RestrictionSpec"],
      [types, "RestrictionLimits", "RestrictionLimits"],
    ];
    for (const [go, goName, tsName] of pairs) {
      expect(tsInterfaceTopKeys(ts, tsName).sort(), tsName).toEqual(goJSONTags(go, goName).sort());
    }
    const pol = readFileSync(join(root, "ui/src/app/lib/api/policies.ts"), "utf8");
    expect(tsInterfaceTopKeys(pol, "DefaultPolicyRestriction").sort()).toEqual(goJSONTags(policies, "defaultPolicyRestriction").sort());
  });
});

describe("Your walls wire (GET/PUT /me/walls)", () => {
  it("the walls DTOs' TypeScript keys are exactly the Go json tags", () => {
    const root = repoRoot();
    const go = readFileSync(join(root, "internal/types/personal_walls.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/api/walls.ts"), "utf8");
    for (const name of ["PersonalWalls", "PersonalWallsSpec"]) {
      expect(tsInterfaceTopKeys(ts, name).sort(), name).toEqual(goJSONTags(go, name).sort());
    }
  });
});

describe("SetupProviderAccess cause fields", () => {
  it("keeps the Go and TypeScript optional wire fields in parity", () => {
    const root = repoRoot();
    const go = readFileSync(join(root, "internal/api/provider_access.go"), "utf8");
    const ts = readFileSync(join(root, "ui/src/app/lib/types/setup.ts"), "utf8");
    expect(tsInterfaceTopKeys(ts, "SetupProviderAccess").sort()).toEqual(goJSONTags(go, "SetupProviderAccess").sort());
    for (const key of ["cause", "changed_at", "new_destination"]) {
      expect(go).toContain(`json:"${key},omitempty"`);
      expect(tsInterfaceBody(ts, "SetupProviderAccess")).toContain(`${key}?:`);
    }
  });
});
