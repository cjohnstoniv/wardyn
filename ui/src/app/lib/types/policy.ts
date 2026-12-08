/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Run policies (admin-gated config) + the egress first-use mode helpers.
import type { ConfinementClass, UIApp } from "./runs";

// git_pat = a stored Personal Access Token brokered to git for a non-GitHub host
// (Azure DevOps / GitLab / ...). Unlike api_key (proxy-injected, value never
// returned) the PAT value reaches git via the credential helper as a password.
// ssh_key = a private key the proxy holds, signing git's SSH sign-in as its agent
// (internal/types/types.go's GrantKind carries all seven — this union must not
// omit the one lane approvals.tsx already has a dedicated banner for).
// env_secret = a stored secret injected as a sandbox env var (admin-gated).
// file_secret = a stored secret written as a file in the sandbox (admin-gated
// for a policy author; a person's own secret reaches a run this way through a
// custom component).
export type GrantKind = "github_token" | "cloud_sts" | "api_key" | "git_pat" | "ssh_key" | "env_secret" | "file_secret";

export interface GrantSpec {
  kind: GrantKind | (string & {});
  // Kind-specific scope object; free-form JSON on the wire.
  scope?: Record<string, unknown>;
  ttl_seconds?: number;
  requires_approval: boolean;
  // Resolve the named stored secret from the run owner's own row only, never
  // the operator's (api_key / git_pat / ssh_key / env_secret).
  owner_only?: boolean;
  // owner_only for the named stored secrets alone (an ssh_key grant whose key
  // and known_hosts resolve from different rows).
  owner_only_refs?: string[];
}

// A single operator/policy-controlled host bind mount. Mirrors the wire shape
// types.WorkspaceMount exactly: source = host path, target = in-container path,
// read_only optional with the SAFE DEFAULT being read-only (omitted => RO).
export interface WorkspaceMount {
  source: string;
  target: string;
  read_only?: boolean;
}

// One onboarded-repo attachment on a run (mirrors types.WorkspaceRepo). Repos
// are re-cloned fresh per run — this is just "which onboarded repo, and where"
// (target omitted => the server's convention default, ~/work/<repo-name>).
export interface WorkspaceRepo {
  repo: string;
  target?: string;
  // Branch/tag/SHA to check out; omitted => the repo's default branch.
  ref?: string;
}

// SUBSCRIPTION_OAUTH_SECRET is the sentinel secret name (mirrors
// types.SubscriptionOAuthSecret in Go) that marks subscription LLM auth on a
// recorded profile — it is NOT a real stored secret.
export const SUBSCRIPTION_OAUTH_SECRET = "anthropic-subscription-oauth";

// FirstUseMode controls how an unknown (unlisted) egress domain is handled:
//  - always_deny: hard-deny, never surfaced for approval
//  - deny_with_review: raise an approval + deny now; a retry passes once approved
//  - wait_for_review: raise an approval and HOLD the connection until decided
// The wire accepts the legacy boolean too (true=deny_with_review, false=always_deny);
// asFirstUseMode() normalizes either form.
export type FirstUseMode = "always_deny" | "deny_with_review" | "wait_for_review";

export function asFirstUseMode(v: unknown): FirstUseMode {
  if (v === true) return "deny_with_review";
  if (v === false || v == null || v === "") return "always_deny";
  if (v === "deny_with_review" || v === "wait_for_review" || v === "always_deny") return v;
  return "always_deny"; // unknown => fail closed
}

// firstUseRaisesApproval reports whether the mode escalates to a human (either review mode).
export function firstUseRaisesApproval(v: unknown): boolean {
  const m = asFirstUseMode(v);
  return m === "deny_with_review" || m === "wait_for_review";
}

// firstUseLabel is a short human label for review/summary surfaces. always_deny
// is a real, restrictive choice ("Always deny") wherever the operator could
// have picked a review mode instead — labelling it "Off" there would read as
// less restrictive than it is. Only under allow-all egress is the setting
// genuinely inert (buildSpec forces always_deny and the Network card hides the
// control entirely) — callers that know the run is allow-all pass `allowAll`
// and get the honest "Off (allow-all)" instead.
export function firstUseLabel(v: unknown, allowAll = false): string {
  switch (asFirstUseMode(v)) {
    case "wait_for_review":
      return "Ask & wait";
    case "deny_with_review":
      return "Ask";
    default:
      return allowAll ? "Off (allow-all)" : "Always deny";
  }
}

// Outbound content inspection on the brokered LLM routes (mirrors
// types.LLMInspectionSpec). A guardrail + visibility layer, NOT exfiltration
// prevention. Omitting the whole block — or mode "off" — is off.
export interface LLMInspectionSpec {
  // "off" (default) | "alert" (scan + audit, forward unchanged) | "block" (a
  // qualifying finding refuses the request). Left as `string` because Go's is:
  // validatePolicySpec is what rejects a garbage value, at write time.
  mode: string;
  // Operator-declared secret NAMES — the authoring field. Resolved to values
  // only at dispatch, in memory, on the copy handed to the proxy sidecar.
  workspace_secret_names?: string[];
  // NOT an authoring field: validatePolicySpec REFUSES a non-empty value on
  // every policy write. Mirrored only because the wire shape carries it.
  workspace_secret_values?: string[];
  detect_secrets?: boolean;
  detect_secret_patterns?: boolean;
  detect_entropy?: boolean;
  detect_pii?: boolean;
  detector_sidecar_url?: string;
  // Unset = Wardyn's own format; "presidio" = Presidio's /analyze API.
  detector_sidecar_format?: string;
  classified_markers?: string[];
  scan_attachments?: boolean;
  inspect_forward_egress?: boolean;
  max_scan_bytes?: number;
  // "pass" (default, fail-open) | "block" (fail-closed in block mode).
  on_scanner_error?: string;
  require_inspectable_llm?: boolean;
  intercept_tls?: boolean;
  // "info" | "low" (default) | "medium" | "high" | "critical".
  block_min_severity?: string;
}

// ToolEffect mirrors types.ToolEffect — a CLOSED enum, which is why it is a
// union here and not `string`: an unrecognised effect is a 400 server-side
// (validateToolRules), never a silently-ignored rule that reads as enforcement.
export type ToolEffect = "allow" | "hold" | "approve_each" | "deny";

// Display order for the effect picker: least to most restrictive. approve_each
// (every call of one MCP tool waits for a person) sits between hold and deny.
export const TOOL_EFFECTS: readonly ToolEffect[] = ["allow", "hold", "approve_each", "deny"];
export const TOOL_EFFECTS_ACCEPTED: readonly ToolEffect[] = ["allow", "hold", "approve_each", "deny"];

// Mirrors types.ValidToolRule: approve_each names one MCP tool's exact name.
const APPROVE_EACH_TOOL_RE = /^mcp__.+__.+$/;
const EXACT_TOOL_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;

/** Whether approve_each may name this tool: one exact mcp__<server>__<tool> name, as the server accepts. */
export const canApproveEach = (tool: string): boolean => EXACT_TOOL_NAME_RE.test(tool) && APPROVE_EACH_TOOL_RE.test(tool);

/** Why an editor greys approve_each for any other name or for the default; the server's sentence, word for word. */
export const APPROVE_EACH_REASON = "Approve each call names one MCP tool. Add it as a rule for that tool.";

// The literal default rule. Policy.ToolEffectFor tries the exact tool name
// first, then this — so it is the effect for every tool no rule names.
export const TOOL_RULE_DEFAULT = "*";

// One tool rule (mirrors types.ToolRule). `tool` is matched EXACTLY and
// case-sensitively against the name the harness reports; there is no pattern
// matching, and the one wildcard is the literal "*" default.
export interface ToolRule {
  tool: string;
  effect: ToolEffect;
}

// One argument rule (mirrors types.ToolArgRule / types.ArgPredicate). It names one MCP tool by its exact
// name, mcp__<server>__<tool>, and lists conditions its call's arguments must meet: `arg` is an RFC 6901
// JSON pointer into the arguments object, `op` the test and `value` its operand (a scalar for eq, a list of
// scalars for in, a string for prefix, a number for min and max). It only refuses: a call that passes is
// then decided by tool_rules.
export type ArgOp = "eq" | "in" | "prefix" | "min" | "max";

export interface ArgPredicate {
  arg: string;
  op: ArgOp;
  value: unknown;
}

export interface ToolArgRule {
  tool: string;
  when: ArgPredicate[];
}

// Per-host method and path rules (mirrors types.HostRuleSet / types.HostRule). host_rules is a list of
// sets, one per layer: every set that names a host must allow a request on it, by first match inside
// that set. Empty methods or paths match all. "hold" waits for a person to decide the request's host,
// method and path (a host_call approval).
export type HostRuleEffect = "allow" | "deny" | "hold" | "approve_each";

export interface HostRule {
  host: string;
  methods?: string[];
  paths?: string[];
  effect: HostRuleEffect;
}

export interface HostRuleSet {
  rules: HostRule[];
}

// Server-side ceilings, mirrored from internal/api/policy.go so the editor can
// refuse what the API would refuse instead of round-tripping a 400.
export const MAX_TOOL_RULES = 32;
// BYTES, matching Go's len(name) — see toolRulesProblem. There is no HTML
// attribute that counts bytes, which is why the tool input carries no
// maxLength: the refusal below is the whole surface for this cap.
export const MAX_TOOL_RULE_NAME_LEN = 64;

const UTF8 = new TextEncoder();

// toolRulesProblem mirrors validateToolRules (internal/api/policy.go): the same
// refusals, in the same order, so the editor's message and the server's are
// about the same thing. Returns null when the list would be accepted.
//
// The SERVER stays the authority — this only spares the operator a round trip.
// An empty list is legal, and is today's behaviour: every gated call under
// `hold` goes to a human.
//
// The argument is UNKNOWN, not ToolRule[]: the panel's parseSpec is a bare cast
// over a free-form textarea, so every shape a JSON document can hold reaches
// here. A malformed one is a refusal to READ — a throw would hit the route's
// ErrorBoundary and take the operator's whole draft with it.
export function toolRulesProblem(rules: readonly ToolRule[] | unknown): string | null {
  if (!Array.isArray(rules)) return "tool_rules must be a list.";
  if (rules.length > MAX_TOOL_RULES) {
    return `${rules.length} rules exceeds the maximum of ${MAX_TOOL_RULES}.`;
  }
  const seen = new Set<string>();
  for (const r of rules as readonly Partial<ToolRule>[]) {
    // A missing or non-string name is the same refusal as an empty one — the
    // rule still needs a name. Go never reaches validateToolRules for these:
    // the decode into []types.ToolRule refuses them first, with no message
    // worth mirroring.
    const tool = r?.tool;
    if (typeof tool !== "string" || tool.trim() === "") {
      return "Every rule needs a tool name (use * for the default).";
    }
    const name = tool.trim();
    // Go measures len(name) — BYTES, not UTF-16 units. Counting .length here
    // let a 40-CJK-character name (120 bytes) pass the editor and come back a
    // 400 at Save; the message says bytes because at that point the count and
    // the character count are different numbers.
    if (UTF8.encode(name).length > MAX_TOOL_RULE_NAME_LEN) {
      return `“${name}” exceeds ${MAX_TOOL_RULE_NAME_LEN} bytes.`;
    }
    if (name !== tool) {
      return `“${tool}” has leading or trailing whitespace; the match is exact, so it would never fire.`;
    }
    if (seen.has(name)) {
      return `Two rules name “${name}” — one of them does nothing.`;
    }
    seen.add(name);
    // Widened deliberately: a missing/number/object effect is not a ToolEffect,
    // and this closed-enum check is already the refusal for every one of them.
    if (!(TOOL_EFFECTS_ACCEPTED as readonly unknown[]).includes(r.effect)) {
      return `“${String(r.effect)}” is not an effect (want allow, hold, approve_each or deny).`;
    }
    if (r.effect === "approve_each" && !canApproveEach(name)) {
      return `“${name}” cannot be approve_each: it applies to one MCP tool's exact name, mcp__<server>__<tool>.`;
    }
  }
  return null;
}

// Sandbox resource caps (mirrors types.ResourceLimits). A zero or omitted field
// means "platform default" — dispatch fills conservative defaults so every run
// is capped even under a policy that sets nothing.
export interface ResourceLimits {
  cpu_millis?: number;
  memory_mib?: number;
  pids_limit?: number;
  disk_mib?: number;
}

// Content rules for a run's brokered git pushes (mirrors types.PushRulesSpec)
// — the counterpart to git_push_any_branch's WHERE: this says WHAT a push may
// touch. deny_paths refuse a push; require_review_paths hold it for an admin's
// push_content decision for up to hold_seconds (0/absent = 120, max 600), and
// an unattended run refuses instead. Omitted/undefined on RunPolicySpec means
// no content rules at all, identical to every policy authored before this
// field existed.
export interface PushRulesSpec {
  deny_paths?: string[];
  max_inspect_pack_mib?: number;
  require_review_paths?: string[];
  hold_seconds?: number;
  // Not supported yet: the server refuses true at write time.
  deny_new_executables?: boolean;
  // Refuses a push introducing a file over this many MiB; 0/absent = off, max 32 (the most a pack can carry is 32 MiB).
  max_file_size_mib?: number;
  // Refuses every push to every remote: content, ref updates and deletes. false/absent = off.
  deny_all?: boolean;
  // "hold": an unattended run's review push waits for an approver; "refuse" (or absent) refuses it. A ceiling's "refuse" forbids "hold".
  hold_unattended?: "" | "hold" | "refuse";
}

// pushRulesIsSet is gone with the New Run rail that was its only caller (it
// mirrored Go's PushRulesSpec.IsSet()). This module is eager, so a runtime
// reader that a lazy screen alone needs belongs in that screen's chunk —
// push-content-card.tsx's isPushContentRequest and audit-decision.tsx's
// ruleSourceLabel document the same pattern.

export interface RunPolicySpec {
  // The key is always present (no `,omitempty` on
  // internal/types/policy.go's AllowedDomains), but the VALUE can be `null` on
  // the wire — a nil slice (e.g. recordmode.go's no-observed-egress arm)
  // marshals to `null`, not `[]`. `?? []` at every read site.
  allowed_domains: string[] | null;
  denied_domains?: string[];
  first_use_approval: FirstUseMode;
  // How long a wait_for_review connection is HELD open awaiting a decision
  // before the proxy refuses it. 0/absent keeps the built-in 30s default;
  // only wait_for_review holds. Mirrors RunPolicySpec.FirstUseHoldSeconds.
  first_use_hold_seconds?: number;
  // Caps concurrent wait_for_review holds. 0/absent keeps the built-in 16
  // default; the (N+1)th concurrent hold fails fast rather than consuming an
  // unbounded goroutine. Mirrors RunPolicySpec.MaxHolds.
  max_holds?: number;
  allowed_methods?: string[];
  host_rules?: HostRuleSet[];
  min_confinement_class: ConfinementClass;
  eligible_grants?: GrantSpec[];
  auto_stop_after_sec?: number;
  // Operator/policy-controlled host bind mounts injected into the sandbox.
  workspace_mounts?: WorkspaceMount[];
  // Onboarded repos cloned fresh into the sandbox for this run. Parallel list to
  // workspace_mounts (local dirs stay mounts; repos get their own list — see
  // types.Workspace / internal/workspacescan).
  workspace_repos?: WorkspaceRepo[];
  // When true the proxy allows ANY non-denied public host: denied_domains still
  // wins, allowed_domains may be empty. The SSRF/private-IP guard and the
  // exact-host allowlist required for credential injection are UNCHANGED.
  allow_all_egress?: boolean;
  // When true the proxy refuses every IP-literal host, in any spelling, except an
  // address listed exactly in allowed_domains. It only narrows.
  refuse_ip_literals?: boolean;
  // Outbound LLM content inspection. Omitted => OFF (the safe default).
  llm_inspection?: LLMInspectionSpec;
  // Sandbox CPU/memory/PID/disk caps. Omitted => platform defaults.
  resources?: ResourceLimits;
  // Per-tool effects for a run whose tool approvals are HELD (mirrors Go's
  // RunPolicySpec.ToolRules). It narrows, never widens: a rule is consulted
  // only for a run already in `hold`, so the worst a mistaken one can do is ask
  // a human more often, or refuse a call the agent wanted. Omitted/empty is
  // today's behaviour exactly — every gated call goes to a human.
  tool_rules?: ToolRule[];
  // Argument rules that refuse an MCP tool call by its arguments (mirrors Go's RunPolicySpec.ToolArgRules).
  // They only refuse, and every layer's rules apply.
  tool_arg_rules?: ToolArgRule[];
  // Declared in-sandbox loopback HTTP apps the UI gateway may relay to the
  // browser (mirrors Go's RunPolicySpec.UIApps). Read-only in the console —
  // ui_apps is operator-authored via the API/YAML, with no editor here.
  ui_apps?: UIApp[];
  // Turns off branch-namespace confinement for this run's brokered pushes
  // (mirrors Go's RunPolicySpec.GitPushAnyBranch). For a sandbox a human
  // drives through an external tool that names its own branches; the audit
  // stream marks each such push brokered:git:branch-ns-off. Read-only in the
  // console — operator-authored via the API/YAML.
  git_push_any_branch?: boolean;
  // Content rules for this run's brokered git pushes (mirrors Go's
  // RunPolicySpec.PushRules). Undefined/omitted means no rules at all — a
  // policy that sets this while the run's only git grant is ssh_key is legal
  // but unenforceable, and the Review rail's risk grade says so as a warning,
  // never a refusal. Authored via PushRulesSection (policy-push-rules.tsx,
  // #57) beside the raw JSON, same as tool_rules.
  push_rules?: PushRulesSpec;
  // This run's Azure DevOps capabilities on the per-person lane, in place of the
  // provider row's default_profile (mirrors Go's
  // RunPolicySpec.AzureDevOpsCapabilities). Chosen only within the row's
  // capability_ceiling — a run naming anything outside it is refused at launch.
  // Omitted keeps the row's default. Authored via ADOCapabilitiesSection
  // (policy-ado-capabilities.tsx) beside the raw JSON.
  azure_devops_capabilities?: string[];
  // azure_devops_capabilities' GitHub twin (mirrors Go's
  // RunPolicySpec.GitHubCapabilities): this run's GitHub capabilities in place
  // of the GitHub provider row's default_profile, within its capability_ceiling.
  // Omitted keeps the row's default. No GitHub lane reads it yet.
  github_capabilities?: string[];
  // The harness's own walls inside Wardyn's (mirrors Go's RunPolicySpec.HarnessInnerWalls, #2822):
  // a choice per axis that only adds walls; the create door refuses a run it would loosen.
  harness_inner_walls?: HarnessInnerWalls;
  // The desktop's clipboard and file-transfer rules by direction (mirrors Go's
  // RunPolicySpec.Desktop, #2967). Omitted, or an omitted direction, is the default:
  // paste in and upload allowed, copy out and download blocked.
  desktop?: DesktopControls;
  outage?: OutageControls;
  // How much of a run is recorded (mirrors Go's RunPolicySpec.Recording). Absent chooses nothing:
  // the organisation's level applies. A ceiling's level is a minimum. Keystrokes are never recorded.
  recording?: RecordingLevel;
  // Where a recorded run's terminal output is kept (mirrors Go's RunPolicySpec.RecordingOutput). Absent is stream.
  // recording-only keeps it out of every container log; a ceiling's recording-only is a minimum.
  recording_output?: "stream" | "recording-only";
  // The run's rule for content leaving it (mirrors Go's RunPolicySpec.DataOut). Absent is allowed.
  data_out?: "allowed" | "review" | "blocked";
  // The walls for folders from a person's computer (mirrors Go's RunPolicySpec.LocalFolders). Absent is none.
  local_folders?: LocalFolderRules;
  // In-kernel enforcement on the run's agent pod (mirrors Go's RunPolicySpec.Kernel). Absent asks for none.
  kernel?: KernelControls;
}

// Mirrors Go's types.KernelControls. "on" only narrows: a layer below can turn it on, never off.
export interface KernelControls {
  enforce?: "on" | "off";
}

// review (download only): each download waits for a person's yes on that file (Go's types.TransferReview).
export type TransferRule = "allowed" | "review" | "blocked";

// Mirrors Go's types.DesktopControls.
export interface DesktopControls {
  paste_in?: TransferRule;
  copy_out?: TransferRule;
  upload?: TransferRule;
  download?: TransferRule;
}

export interface OutageControls {
  allowance_minutes?: number;
  strict?: boolean;
  unattended?: "" | "keep" | "end";
}

// Mirrors Go's types.LocalFolderRules. They only narrow: a deny stays set, a cap only shrinks, patterns only add.
export interface LocalFolderRules {
  deny_remote?: boolean;
  deny_pull?: boolean;
  // The most MiB one sync session sends in (push) or brings back (pull); absent or 0 is no cap.
  max_push_mib?: number;
  max_pull_mib?: number;
  // Ignore patterns added to the deployment's WARDYN_SYNC_DENY.
  deny?: string[];
}

/** Go: types.RecordingLevel. */
export type RecordingLevel = "off" | "terminal" | "screen_actions";

// Mirrors Go's types.HarnessInnerWalls. On a policy each field is a choice; on a run or a Review
// fact it is what the harness launches with, where an absent sandbox_mode is the harness's own
// default, which Wardyn does not set.
export interface HarnessInnerWalls {
  sandbox_mode?: "off" | "workspace-write" | "read-only" | (string & {});
  approvals?: "harness" | "wardyn" | "none" | (string & {});
}

export interface RunPolicy {
  id: string;
  name: string;
  created_at: string;
  updated_at: string;
  spec: RunPolicySpec;
}
