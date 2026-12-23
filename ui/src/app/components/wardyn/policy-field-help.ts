/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { RunPolicySpec } from "../../lib/types";
import { GIT_PAT_SCOPE } from "./copy/git-pat";

export interface FieldHelp {
  /** One line: what the key does. */
  what: string;
  /** Legal values / shape, in authoring terms. */
  values: string;
  /** docs/POLICIES.md heading anchor for depth. */
  doc: string;
  /** The value an "Insert" click writes under this key. */
  snippet: unknown;
}

// `satisfies Record<keyof RunPolicySpec, FieldHelp>` is the parity guard: add a
// field to RunPolicySpec (which mirrors types.RunPolicySpec) without documenting
// it here and this file stops compiling. No markdown-parsing test needed.
//
// Note what is not snippetable: llm_inspection.workspace_secret_values. It is
// refused on every policy write (validatePolicySpec) — dispatch resolves
// workspace_secret_names to values in memory, for the proxy sidecar only — so
// the llm_inspection snippet authors names and the help text says so.
export const FIELD_HELP = {
  allowed_domains: {
    what: "The egress allowlist — the hosts the sandbox may reach.",
    values:
      "Exact hosts or \"*.\"-prefixed wildcards. Empty under default-deny means the sandbox reaches nothing.",
    doc: "top-level",
    snippet: ["api.anthropic.com"],
  },
  denied_domains: {
    what: "Always wins over allowed_domains, in both egress modes.",
    values: "Same entry shapes as allowed_domains. A deny beats allow-all too.",
    doc: "top-level",
    snippet: ["example.com"],
  },
  first_use_approval: {
    what: "What happens when the sandbox reaches a host that is not listed.",
    // The three mode bodies are docs/design/ui-batch2-mock.md's canon strings
    // (D33 for deny_with_review, D8 for wait_for_review), verbatim — this panel
    // is their one source now, replacing the run wizard's old Confined card and
    // NetworkDialog's UNLISTED_RULES. A hold is bounded (first_use_hold_seconds,
    // 30s default), not "until you approve or deny it".
    values:
      "always_deny — refused outright, no prompt, no wait. " +
      "deny_with_review — Default-deny. A new host is refused and raised for your review — approve it once and a retry gets through. " +
      "wait_for_review — The connection waits, live, for the standard 30-second window. Decide in time and it goes through; miss it and it's refused — the approval itself stays open for you to decide. " +
      "Inert under allow_all_egress.",
    doc: "first_use_approval-modes",
    snippet: "deny_with_review",
  },
  first_use_hold_seconds: {
    what: "How long a wait_for_review connection is held open awaiting a decision before the proxy refuses it.",
    values: "Seconds. 0 or omitted keeps the built-in 30s default. Only wait_for_review holds — the other first_use_approval modes never wait.",
    doc: "top-level",
    snippet: 30,
  },
  max_holds: {
    what: "Caps concurrent wait_for_review holds (one held goroutine per held connection).",
    values: "0 or omitted keeps the built-in 16 default. The (N+1)th concurrent hold fails fast rather than consuming an unbounded goroutine.",
    doc: "top-level",
    snippet: 16,
  },
  allowed_methods: {
    what: "Optional HTTP method restriction.",
    values: "e.g. [\"GET\", \"POST\"]. Empty or omitted = every method.",
    doc: "top-level",
    snippet: ["GET", "POST"],
  },
  host_rules: {
    what: "Per-host method and path rules, one rule set per layer. Every set that names a host must allow a request on it.",
    values:
      "rules: host (exact, lowercase) + methods + paths + effect: allow | deny | hold | approve_each (Hold lets a person decide once or for the run. Approve each permits at most one matching request per approval. A denial blocks matches for the rest of the run in this proxy instance). Inside a set the first matching rule decides, and no match is a deny. Empty imposes nothing.",
    doc: "host_rules--hostruleset",
    snippet: [{ rules: [{ host: "api.example.com", methods: ["GET"], paths: ["/public"], effect: "allow" }] }],
  },
  min_confinement_class: {
    what: "The barrier floor — the run refuses to launch below it.",
    values: "CC1 (Fence) | CC2 (Wall) | CC3 (Vault). Required.",
    doc: "top-level",
    snippet: "CC2",
  },
  eligible_grants: {
    what: "The ceiling of credential scopes this run may request — eligibility, not issuance.",
    values:
      "kind: github_token | cloud_sts | api_key | git_pat | ssh_key | env_secret | file_secret, each with its own scope, plus ttl_seconds (1h max) and requires_approval. " +
      "env_secret and file_secret place a stored secret in the sandbox for the whole run (environment variable or file): resident, never revoked, and admin-only for a policy author. " +
      "A git_pat scope also takes repos, access, api and forge. " +
      `${GIT_PAT_SCOPE.HONESTY_TOKEN} ${GIT_PAT_SCOPE.HONESTY_API} ${GIT_PAT_SCOPE.HONESTY_BROKER}`,
    doc: "eligible_grants--grantspec",
    snippet: [
      {
        kind: "api_key",
        scope: {
          host: "registry.npmjs.org",
          header: "Authorization",
          format: "Bearer %s",
          secret_name: "npm-token",
        },
        ttl_seconds: 3600,
        requires_approval: false,
      },
    ],
  },
  auto_stop_after_sec: {
    what: "Idle auto-stop, in seconds of wall-clock idleness (an attach or an egress call resets it).",
    values:
      "> 0 stops after that many idle seconds, plus a 30s debounce. 0 or ABSENT = never reaped. -1 = never reaped, stated explicitly — identical behavior to leaving it out, written down as intent (what an interactive run means).",
    doc: "top-level",
    snippet: 3600,
  },
  workspace_mounts: {
    what: "Operator-authored host bind mounts. Never agent-chosen.",
    values:
      "source (absolute host path) + target (under /home/agent, /work or /workspace). read_only defaults to TRUE when omitted — read-write needs an explicit false.",
    doc: "workspace_mounts--workspacemount",
    snippet: [{ source: "/srv/data", target: "/work/data" }],
  },
  workspace_repos: {
    what: "Extra git repos cloned into the run — the clone counterpart of workspace_mounts.",
    values:
      "repo (slug or URL), optional target, optional ref (branch/tag/SHA; unset clones the remote's default branch).",
    doc: "workspace_repos--workspacerepo",
    snippet: [{ repo: "owner/repo" }],
  },
  allow_all_egress: {
    what: "Switches egress to deny-list only: any non-denied PUBLIC host is allowed.",
    values:
      "true | false (default). The private-IP/SSRF guard is unaffected, and credential injection still needs an exact allowed_domains entry — allow-all never widens where a secret may go.",
    doc: "top-level",
    snippet: true,
  },
  refuse_ip_literals: {
    what: "Under allow_all_egress, refuses every IP-address host, in any spelling.",
    values:
      "true | false (default). An IP address listed exactly in allowed_domains is still allowed. It only narrows: a default or ceiling that sets it holds every run under it.",
    doc: "top-level",
    snippet: true,
  },
  llm_inspection: {
    what: "Outbound content inspection on the brokered LLM routes — a guardrail and visibility layer, not exfiltration prevention.",
    values:
      "mode: off (default) | alert | block, with at least one detector when not off. Author workspace_secret_names — workspace_secret_values is REFUSED on every policy write.",
    doc: "llm_inspection--llminspectionspec",
    snippet: { mode: "alert", detect_secrets: true, workspace_secret_names: [] },
  },
  resources: {
    what: "Sandbox CPU / memory / PID / disk caps.",
    values:
      "cpu_millis (2000 = 2 vCPU), memory_mib, pids_limit, disk_mib. A zero or omitted field takes the platform default — every run is capped either way.",
    doc: "resources--resourcelimits",
    snippet: { cpu_millis: 2000, memory_mib: 4096, pids_limit: 512 },
  },
  ui_apps: {
    what: "In-sandbox loopback HTTP apps the UI gateway may relay to a browser.",
    values:
      "name (lower-case slug, also the /usr/local/bin/wardyn-ui-<name> launcher), port (inside the sandbox, on 127.0.0.1), optional path. Max 8. Declaring one grants nothing: the gateway is off unless WARDYN_UI_SANDBOX_LISTEN is set, and every session still needs a single-use ticket.",
    doc: "ui_apps--uiapp",
    snippet: [{ name: "editor", port: 8080 }],
  },
  desktop: {
    what: "What may cross the desktop's edge, one rule per direction: the clipboard at the desktop relay, files at the run's Files panel.",
    values:
      "paste_in, copy_out, upload, download: each allowed | blocked. On a ceiling, an omitted field keeps the default: paste in and upload allowed, copy out and download blocked. A policy under a ceiling that leaves desktop out gets the ceiling's rules. One that sets them can only block more than its ceiling.",
    doc: "desktop--desktopcontrols",
    snippet: { copy_out: "allowed" },
  },
  outage: {
    what: "How long a run's network keeps serving while Wardyn cannot be reached, and what happens when that time runs out. Fixed when the run is dispatched.",
    values:
      "allowance_minutes: 0 (the site's) or 30-1440, never longer than the site's allowance (outage_allowance_minutes, 60 unless an admin raised it). strict: true ends the run at the allowance; false pauses its network instead. unattended: keep | end; end ends an unattended run after a long outage. This release records the terms; pausing and ending come in a later release.",
    doc: "outage--outagecontrols",
    snippet: { allowance_minutes: 30 },
  },
  tool_rules: {
    what: "Per-tool effects for a run whose tool approvals are held — the middle between approving everything and approving nothing.",
    values:
      "tool (matched exactly and case-sensitively, or the literal * default) + effect: allow | hold | deny. Duplicates are refused. Empty is today's behaviour: every gated call goes to a human.",
    doc: "tool_rules--toolrule",
    snippet: [
      { tool: "Read", effect: "allow" },
      { tool: "Bash", effect: "hold" },
    ],
  },
  tool_arg_rules: {
    what: "Refuses an MCP tool call by its arguments. Each rule names one tool and the conditions its arguments must meet. Only ever refuses more.",
    values:
      "tool (one MCP tool's exact name, mcp__<server>__<tool>) + when (1 to 8 conditions, all must hold): arg (a JSON pointer such as /repo or /labels/0) + op: eq | in | prefix | min | max + value (a scalar for eq, 1 to 64 scalars for in, a string for prefix, a number for min and max). A missing argument, one of another type, or a repeated key is refused. At most 64 rules. Empty imposes nothing.",
    doc: "tool_arg_rules--toolargrule",
    snippet: [{ tool: "mcp__github__create_issue", when: [{ arg: "/repo", op: "in", value: ["org/a", "org/b"] }] }],
  },
  git_push_any_branch: {
    what: "Turns OFF branch-namespace confinement (default ON) for this run's brokered GitHub and Azure DevOps pushes.",
    values:
      "true | false (default). For a sandbox a human drives through an external tool that names its own branches — every such push is marked brokered:git:branch-ns-off in audit, on or off.",
    doc: "git_push_any_branch-the-per-run-opt-out",
    snippet: true,
  },
  push_rules: {
    what: "Content rules for this run's brokered git pushes — WHAT a push may touch, alongside git_push_any_branch's WHERE.",
    // Corrected copy (#57 packet, §2(a)): the old text — "Stored and validated
    // only — no matcher reads deny_paths yet" — went stale the moment #179
    // shipped enforcement, and never mentioned require_review_paths/hold_seconds
    // at all. This is the mock's canon sentence, verbatim.
    values:
      "deny_paths (refused) + require_review_paths (held for an admin's decision) — path patterns anchored at the repository root, ** crosses segments — plus max_inspect_pack_mib (0-64, default 32), max_file_size_mib (0-32, 0 = off; refuses a push that adds a larger file) and hold_seconds (0-600, default 120). Enforced on every brokered git lane. Unenforceable (a warning, not a refusal) when this run's only git grant is ssh_key.",
    doc: "push_rules--pushrulesspec",
    snippet: { deny_paths: [".github/workflows/**"] },
  },
  azure_devops_capabilities: {
    what: "This run's Azure DevOps capabilities on the per-person lane, in place of the provider's default profile — a saved policy becomes a saved access profile.",
    values:
      "A list of grantable capabilities: code_read, code_write, pr, policy_admin, policy_bypass, repo_admin, … — anything else is refused on write. Only within the provider's capability_ceiling: a run naming anything outside it is refused at launch. Opening a pull request needs pr_create, not code_write; pr still covers pr_create, pr_vote and pr_complete. A member stands only what the provider's default profile or their governance profile grants. Omitted keeps the provider's default.",
    doc: "top-level",
    snippet: ["code_read", "code_write", "pr_create", "project_read"],
  },
  github_capabilities: {
    what: "This run's GitHub capabilities on the per-person lane, in place of the provider's default profile — a saved policy becomes a saved access profile.",
    values:
      "A list of grantable capabilities: code_read, code_write, workflows_write, pr, pr_write, pr_review, issues_read, issues_write, repo_admin, … Only within the provider's capability_ceiling. Opening a pull request needs pr_write; pr still covers pr_write and pr_review. Changing files, branches or tags through the API is never granted — push with git. Omitted keeps the provider's default. A run whose list leaves out code_write can't push with git.",
    doc: "top-level",
    snippet: ["code_read", "code_write", "pr_write"],
  },
  harness_inner_walls: {
    what: "The harness's own walls inside Wardyn's: its sandbox, and where its approvals happen. Only adds walls: a choice looser than what the run launches with refuses the run.",
    values:
      "sandbox_mode: off (workspace-write and read-only are refused: the harness's sandbox cannot start inside Wardyn's). approvals: harness | wardyn | none. Omitted keeps what the harness and lane give.",
    doc: "harness_inner_walls--harnessinnerwalls",
    snippet: { approvals: "wardyn" },
  },
  recording: {
    what: "How much of a run is recorded. A ceiling's level is a minimum: a policy under it may record more, never less. Keystrokes are never recorded.",
    values:
      "off | terminal | screen_actions (a desktop's screen and an action log). Omitted: the organisation's level, Terminal unless it sets one. The run owner's walls can raise it.",
    doc: "recording",
    snippet: "terminal",
  },
  recording_output: {
    what: "Where a recorded run's terminal output is kept. A ceiling's recording-only is a minimum: a policy under it never streams.",
    values:
      "stream | recording-only. Omitted: stream, the output copied to the agent's container log and streamed. recording-only keeps it out of every container log and serves it from the recording; only a recorded container run on Kubernetes can have it, and any other run is refused.",
    doc: "recording_output",
    snippet: "recording-only",
  },
  data_out: {
    what: "The run's rule for content leaving it. A layer above can only make it stricter.",
    values:
      "allowed | review | blocked. Omitted: allowed. review lets files out one at a time through the Files panel, each with a person's yes; blocked also refuses every download and every git push.",
    doc: "data_out",
    snippet: "review",
  },
  local_folders: {
    what: "Walls for folders from a person's computer. A layer above can only add walls.",
    values:
      "deny_remote: true, not allowed for a run on another machine. deny_pull: true, changes in the sandbox don't sync back to your computer. max_push_mib, max_pull_mib: 1 to 1048576 MiB per session. deny: patterns skipped by wardyn sync and the runner. Omitted: no walls beyond the organisation's.",
    doc: "local_folders",
    snippet: { deny_pull: true },
  },
  kernel: {
    what: "In-kernel enforcement on the run's agent pod. A layer below can only turn it on.",
    values:
      "enforce: on | off. on asks for enforcement by Tetragon: Kubernetes, class CC1 only, amd64 nodes, with the deployment's WARDYN_K8S_KERNEL_ENFORCE on. Tested on Kubernetes 1.37.0 with Tetragon v1.8.0; it assumes nodes keep ptrace from the agent, so leave it off where that cannot be verified. A run that cannot have it is refused, never started without it. Omitted or off: none asked for.",
    doc: "kernel",
    snippet: { enforce: "on" },
  },
} satisfies Record<keyof RunPolicySpec, FieldHelp>;
