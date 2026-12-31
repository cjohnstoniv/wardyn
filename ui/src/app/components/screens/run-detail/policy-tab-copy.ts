/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's Policy tab copy. Canon is the owner-approved mock
// (run-policy-view-packet.html, strings S-1..S-48), character for character:
// policy-tab-copy.test.ts pins every string, so a rewording fails a test
// instead of drifting. S-36, S-39, S-42 (labels), S-43, S-44 (idle value) and
// S-46 are REUSED from the console's existing sources and are not repeated here.
import type { RunPolicyCause } from "../../../lib/types";
import { POLICY_DOCUMENT as D } from "../../wardyn/copy/policy-document";
import { PUSH } from "../../wardyn/copy/push";
import { RUN_COMPUTER_FOLDER } from "../../wardyn/copy/runners";
import { POLICY_UI_APPS } from "../../wardyn/copy/ui-apps";

export const POLICY_TAB = {
  // S-1
  tab: "Policy",
  // S-2
  lead: "What this run was allowed to do, including anything Wardyn changed when it started.",
  // S-3 .. S-9: the source line.
  sourceStored: (name: string) => `Started from the saved policy "${name}".`,
  sourceStoredDeleted: (name: string) => `Started from the saved policy "${name}", which has since been deleted.`,
  sourceStoredDeletedNoName: "Started from a saved policy that has since been deleted.",
  sourceInline: "Started from a policy written for this run.",
  sourceDefault: "Started from your organization's default policy.",
  sourceProfile: (name: string) => `Started from the ${name} governance profile.`,
  sourceUnknown: "Wardyn set this policy for this run.",
  // S-10
  preset: (name: string, version: number) => `Launched from the preset "${name}", version ${version}.`,
  // S-11a / S-11b
  changedSince: (name: string) =>
    `The saved policy "${name}" has changed since this run started. This page shows what the run got.`,
  updatedSince: (name: string) =>
    `The saved policy "${name}" was updated after this run started, so it may read differently now. This page shows what the run got.`,
  // S-12 / S-13
  changesHeading: "Changed when the run started",
  nothingChanged: "Nothing was changed. The run got the policy exactly as written.",
  // S-24
  chipAdded: "Added at start",
  chipRemoved: "Removed at start",
  // S-25 / S-26
  viewSummary: "Summary",
  viewYaml: "YAML",
  copyYaml: "Copy YAML",
  // S-27 / S-28 / S-29 / S-30
  notYet: "Wardyn records this run's policy when its sandbox is set up. This run hasn't reached that step.",
  never: "This run stopped before its sandbox was set up, so no policy was applied to it.",
  loadError: "Couldn't load this run's policy.",
  incomplete: "This run started before Wardyn recorded each change, so some changes may not be listed.",
  // S-31
  hidden: "Hidden",
  hiddenTip: "Only admins can see this.",
  // A mount's host path: hidden from every reader but a super admin.
  mountHiddenTip: "Only a super admin can see this.",
  // S-32
  scope:
    "Not shown here: hosts approved while the run was running (see Approvals), credentials it was handed (see Credentials on Overview), folders added from a workspace or drive, and Azure DevOps access that came from the connection's defaults.",
  // S-33
  redacted: "Values shown as <redacted> are hidden from you. Fill them in before using this as a policy.",
} as const;

// Secrets that went in as their value although a placeholder switch was on (#3741). The board's strings, character
// for character; asValueTruncated sits under the list when the server cut it at 50.
export const AS_VALUE = {
  heading: "Went in as their value",
  lede: "Placeholders were on for this run, but these secrets were handed over as their real value. Each row says why.",
  toRunner: "Sent to the runner",
  asValueTruncated: "Showing the first 50.",
} as const;

// The cause token the server records, in the person's words. A row written before causes carries none, and one this
// console does not know falls back to the row's own sentence.
export const AS_VALUE_CAUSE: Record<string, string> = {
  host_not_allowlisted: "This host is not an exact entry in the run's allowed hosts.",
  host_taken: "This host already has another credential.",
  value_multiline: "The value runs over more than one line, so it can't go in a request header.",
  grant_unrecorded: "Wardyn could not record the grant that lets it swap the placeholder for the value.",
  rule_invalid: "The rule that swaps the placeholder for the value could not be read.",
};

// S-14a / S-14b .. S-23: the change-group headings, one per cause. The three
// that need a name or a date (S-14b, S-20, S-21) take it from the change.
export const CHANGE_HEADING = {
  limitsOwn: "Narrowed to fit your limits", // S-14a
  limitsOther: (person: string) => `Narrowed to fit the limits set for ${person}`, // S-14b
  wallsOwn: "Your walls",
  wallsOther: (person: string) => `${person}'s walls`,
  agent_rules: (agent: string) => `Your organisation's rules for ${agent}`,
  workspace: "Added for the workspace", // S-15
  source_control: "Added so the run can reach its code", // S-16
  component: "Added for an attached component",
  git_broker: "Routed through Wardyn's GitHub connection", // S-17
  model_access: "Added so the agent can reach its model", // S-18
  mirror: "Switched to your organization's package mirror", // S-19
  unit: (name: string) => `Limited by the ${name} governance profile`, // S-20
  restart: (date: string) => `Blocked when the run was restarted on ${date}`, // S-21
  org_disk: "Disk size set from your organization's default", // S-22
  pool_disk: "Disk size set from this pool's default",
  launch: "Set by Wardyn when the run started", // S-23
  // The policy_overlay cause, the policy keys the run's setup laid onto the default.
  overlay: "Set by the policy you chose for this run",
} as const;

// The refuse_ip_literals switch (approved copy). It describes the setting, not the policy now in force: it applies only
// under allow-all egress, and an address listed exactly in Allowed hosts is exempt. Off adds no restriction; it does
// not allow anything.
export const IP_LITERALS = {
  label: "IP addresses",
  on: "When allow-all egress is on, refuse connections to IP addresses unless they are listed exactly in Allowed hosts.",
  off: "This setting adds no IP-address restriction.",
} as const;

// The Host rules row and the lines Review's Network row shares with it (approved board RN: H-01, H-10 to H-33). Each rule
// reads as one clause, the clauses of one set are joined by `otherwise`, and a host that several sets name says how they combine.
export const HOST_RULES = {
  label: "Host rules",
  allow: (methods: string, where: string) => `allows ${methods} ${where}`,
  deny: (methods: string, where: string) => `refuses ${methods} ${where}`,
  hold: (methods: string, where: string) => `holds ${methods} ${where} for a person to decide`,
  approve_each: (methods: string, where: string) => `holds ${methods} ${where} for a person to approve each request by its exact bytes`,
  anyMethod: "any method",
  within: (paths: string) => `within ${paths}`,
  anywhere: "anywhere",
  otherwise: "; otherwise ",
  listJoin: ", ",
  one: (host: string, clauses: string) => `${host}: ${clauses}. Any other request is refused.`,
  several: (host: string, clauses: string) => `${host}: ${clauses}. The first matching rule decides, and any other request is refused.`,
  setsNaming: (host: string, n: number, sets: string) =>
    `${host}: ${n} rule sets name this host. ${sets} Each set refuses what it does not list. A request is refused if any set refuses it. If none refuses it, it is held for a person if any set holds it, and allowed otherwise.`,
  setItem: (i: number, clauses: string) => `Set ${i}: ${clauses}.`,
  moreHosts: (n: number) => `and ${n} more hosts with rules`,
  moreOne: "and 1 more host with rules",
  narrows: "Host rules only narrow a host: a request must also pass the rest of the network settings.",
} as const;

// The field a change row is about, in the console's words: the middle column of a change group (T4-c, board R16).
// The Summary's own section and row names are reused; a field this map lacks leaves its cell empty, never a wire
// name. "Clipboard and files" is the board's word for the desktop directions.
export const FIELD_LABEL: Record<string, string> = {
  allowed_domains: "Allowed hosts",
  denied_domains: "Blocked hosts",
  allow_all_egress: "Network",
  refuse_ip_literals: IP_LITERALS.label,
  first_use_approval: "Any other host",
  first_use_hold_seconds: "Any other host",
  allowed_methods: "Request types",
  min_confinement_class: "Barrier",
  eligible_grants: "Credentials",
  desktop: "Clipboard and files",
  workspace_mounts: "Folders from the host",
  workspace_repos: "Repositories",
  ui_apps: "Apps",
  tool_rules: "Tool rules",
  git_push_any_branch: "Pushes",
  azure_devops_capabilities: "Azure DevOps access",
  github_capabilities: "GitHub access",
  auto_stop_after_sec: "Limits",
  "resources.cpu_millis": "Limits",
  "resources.memory_mib": "Limits",
  "resources.pids_limit": "Limits",
  "resources.disk_mib": "Limits",
};

export type PlainCause = Exclude<RunPolicyCause, "limits" | "unit" | "restart" | "walls" | "wall_preset" | "agent_rules">;

// S-34 .. S-47: the Summary view.
export const SUMMARY = {
  network: "Network",
  barrier: "Barrier",
  credentials: "Credentials",
  files: "Files and code",
  tools: "Tools and pushes",
  apps: "Apps",
  limits: "Limits",
  traffic: "Traffic checks",
  ado: "Azure DevOps access",
  // S-35
  allowedHosts: "Allowed hosts",
  blockedHosts: "Blocked hosts",
  otherHost: "Any other host",
  requestTypes: "Request types",
  // The host marks (#2956, mock R13). cmd/wardyn/run_policy.go holds the same strings.
  inspected: "Inspected",
  partlyInspected: "Partly inspected",
  tunnelOnly: "Tunnel only",
  inspectedMeaning:
    "Wardyn opens this traffic to add a credential or check it, so the sandbox must trust Wardyn's certificate.",
  partlyInspectedMeaning:
    "Wardyn opens only the destinations listed with it, so the sandbox must trust Wardyn's certificate for them. The rest of what this entry allows passes through unread.",
  // An entry the record marks partly opened with no destinations listed (cmd/wardyn/run_policy.go).
  partlyInspectedUnlistedMeaning:
    "Wardyn opens some of the destinations this entry allows, and this record does not list which. The sandbox must trust Wardyn's certificate for those. The rest passes through unread.",
  opens: (hosts: string) => `Opens ${hosts}`,
  tunnelOnlyMeaning:
    "Wardyn passes this traffic through without reading it. It sees only the host name. Wardyn leaves the TLS connection intact, but a corporate upstream proxy that inspects traffic can still break an app that pins its certificate.",
  tunnelOnlyAllowAll: "Hosts not listed as Inspected pass through unread.",
  // S-37
  refused: "Refused",
  refusedThenApproval: "Refused, then sent for approval",
  held: (n: number) => `Held for up to ${n} seconds while someone decides`,
  // S-38
  allMethods: "All",
  // S-39
  minimum: "Minimum",
  used: "This run used",
  // S-40
  grantKinds: {
    github_token: "GitHub access",
    api_key: "API key",
    git_pat: "Git access token",
    ssh_key: "SSH key",
    cloud_sts: "Cloud credentials",
    env_secret: "Environment secret",
  } as Record<string, string>,
  needsApproval: "Needs approval",
  // S-41
  folders: "Folders from the host",
  repos: "Repositories",
  readOnly: "Read-only",
  // S-42
  toolRules: "Tool rules",
  pushes: "Pushes",
  // Reused from the policy editor's push-rule sections (policy-push-rules.tsx).
  pushDeny: "Deny",
  pushHold: "Hold for review",
  pushMaxFile: "Largest file",
  pushHoldFor: "Hold waits",
  pushInspectPack: "Largest push inspected",
  anyBranch: "Any branch",
  // Captions under a group: what changed a setting, said once per setting (the source is recorded per setting, not per value).
  changedBy: (label: string, source: string) => `${label}: changed by ${source}.`,
  allowAllEgress: "Allow-all egress",
  holdTime: "Hold time for any other host",
  resources: "Resources",
  ownBranch: "Only this run's own branch",
  // S-44
  cpu: "CPU",
  memory: "Memory",
  processes: "Processes",
  disk: "Disk",
  idle: "When idle",
  standardLimit: "Standard limit",
  cpuValue: (n: string) => `${n} CPU`,
  mibValue: (n: number) => `${n} MiB`,
  secondsValue: (n: number) => `${n} seconds`,
  // S-45
  off: "Off",
  on: "On",
  // Traffic checks in alert mode: a finding is audited and the request goes on.
  alertOnly: "Alerts only: nothing is refused",
  // The detectors the policy turns on, keyed as llm_inspection names them.
  detectors: {
    detect_secrets: "the run's secret values",
    detect_secret_patterns: "known secret formats",
    detect_entropy: "random-looking strings",
    detect_pii: "personal data",
  },
  looksFor: (what: string) => `Looks for: ${what}`,
  // Traffic checks on a run whose model gateway checks prompts itself (gateway_identity.inspection).
  onExcept: (providers: string) => `On, except prompts to ${providers}`,
  leftTo: (providers: string, secrets: boolean) =>
    `Your organisation has assigned these checks to ${providers}. ${secrets ? "Wardyn still checks them for the secret values the run holds." : "Wardyn does not check them."}`,
  // S-47
  none: "None",
} as const;

// The label a caption under a Summary group gives each field whose source it names ("<label>: changed by <source>."):
// every top-level field of types.RunPolicySpec, in the Go struct's order (the order captions stack in); provenance keys
// are top-level only. A caption names a whole field, so the labels differ field by field: one a row
// label already names reuses it, a field that has no row of its own of that name has its own word, and a field the
// Summary shows only under "Other settings" keeps its raw key, as that section does. Pinned against the Go struct by
// policy-summary.captions.test.tsx.
export const CAPTION_LABEL: Record<string, string> = {
  allowed_domains: SUMMARY.allowedHosts,
  denied_domains: SUMMARY.blockedHosts,
  allow_all_egress: SUMMARY.allowAllEgress,
  refuse_ip_literals: IP_LITERALS.label,
  first_use_approval: SUMMARY.otherHost,
  first_use_hold_seconds: SUMMARY.holdTime,
  max_holds: D.HOLDS_AT_ONCE,
  allowed_methods: SUMMARY.requestTypes,
  host_rules: HOST_RULES.label,
  min_confinement_class: SUMMARY.minimum,
  eligible_grants: SUMMARY.credentials,
  auto_stop_after_sec: SUMMARY.idle,
  workspace_mounts: SUMMARY.folders,
  workspace_repos: SUMMARY.repos,
  llm_inspection: SUMMARY.traffic,
  ui_apps: POLICY_UI_APPS.label,
  resources: SUMMARY.resources,
  tool_rules: SUMMARY.toolRules,
  tool_arg_rules: "tool_arg_rules",
  git_push_any_branch: SUMMARY.anyBranch,
  push_rules: PUSH.RAIL_TITLE,
  azure_devops_capabilities: SUMMARY.ado,
  github_capabilities: FIELD_LABEL.github_capabilities,
  harness_inner_walls: "harness_inner_walls",
  desktop: "desktop",
  outage: "outage",
  recording: "recording",
  recording_output: "recording_output",
  data_out: "data_out",
  local_folders: RUN_COMPUTER_FOLDER.TITLE,
  kernel: "kernel",
};

// S-48
export const IDENTITY_POLICY_VIEW = "View";
