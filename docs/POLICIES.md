# Policy reference (`RunPolicySpec`)

- Every governed run resolves to one `RunPolicySpec` — the whole configuration surface.
- This is the field list; [`examples/policies/`](../examples/policies/) is the worked set, and `wardyn policy render -f <file>` converts YAML→JSON and rejects a misspelled field before you launch.
- The spec is the same object everywhere: `--policy-file`, `policy set -f`, an inline policy on a create-run request, and `WARDYN_DEFAULT_POLICY`.
- Unknown fields are refused (`DisallowUnknownFields`), so JSON carries no comments — use YAML if you want them. The CLI keeps a YAML date as written, and refuses a number with a leading zero or base prefix (`0600`, `0x1F`).
- Source of truth: `types.RunPolicySpec` ([`internal/types/policy.go`](../internal/types/policy.go)); the legal values below are what `validatePolicySpec` ([`internal/api/policy.go`](../internal/api/policy.go)) enforces at write time. A guard test fails if a field here drifts from the struct.

## See the policy a run got

- The policy a run *started from* and the one it *got* differ.
- Launch adds workspace and source-control hosts, routes GitHub through the git-broker, applies the governance profile's walls and the org's disk size, and clamps a member's policy to their limits.
- A governance profile is the same object as a governance unit: the API calls it a unit (`/governance/units`), and a policy record's `source`, `cause` and `layer` say `unit`.
- `GET /api/v1/runs/{id}/policy` and `wardyn run policy <run-id>` return the resolved policy, under `spec` as a `RunPolicySpec` document, where it started from, what changed and why, and whether a saved policy has since been edited (see [OPERATIONS.md](OPERATIONS.md#the-policy-a-run-got) and [sdk.md](sdk.md)).
- The CLI prints YAML behind `#` comment lines, so `wardyn run policy <id> > p.yaml` is a policy file.
- The run page's Policy tab lists each host-scoped secret that went in as its value, and why, under "Went in as their value"; a member sees the name as Hidden. The run page itself lists a repository whose clone was skipped, failed or went unreported, as the sandbox reported it.
- Reuse is scoped: the document always strict-decodes as a policy, and it passes `validatePolicySpec` for a super admin.
- For them `wardyn run --policy-file p.yaml` runs it again as is, as long as the run's allowlist, with what launch added, still fits the per-policy domain cap.
- For anyone else, mount sources read `<redacted>` (and, below the security admin tier, grant secret names are dropped): it is a starting point, with those values to fill in.
- A run that used an organisation component's shared secret is the exception for every reader, an admin included.
  - Its grant carries `shared: true`, which no authored policy may set, so validation refuses the document.
  - It is a record of the run, not a policy to reuse: select the component on the new run instead ([Custom components](#custom-components)).

## Which policy an action ran under

- A run's audit rows carry `policy_digest`, the SHA-256 of the run's effective policy as `run.policy.resolve` recorded it, and `policy_generation`. A revive records the run's new policy as `run.policy.generation`.
- The digest is evidence only and enforces nothing.
- A policy with no canonical form (a grant scope with a repeated key, or nesting over 64 levels) is digested over its plain JSON bytes, so its stored digest can differ.
- A receipt links a row to a policy row with matching policy content (equal digest). That is a match, not proof the proxy enforced that policy: see [OPERATIONS.md](OPERATIONS.md#signed-checkpoints-and-receipts).

## Authoring surfaces

- The console has three places a policy gets written, and all three resolve to this same JSON through this same validator — there is no separate UI schema.
- **The [`/admin/policies`](../ui) editor.** Operator-gated. Writes a stored, named, reusable policy (`POST`/`PUT /policies`).
  - A `PUT` must send the `updated_at` it read as `expected_updated_at`. When the policy has been saved since, it answers `409` `policy_stale` and writes nothing. Without the field it answers `400` `policy_revision_required`.
  - `wardyn policy set <id> -f` sends the `updated_at` of the file `wardyn policy get` printed; `--overwrite` replaces the policy as it is now.
- **The run screen's Custom policy.** An `inline_policy` on the create-run request, member-authored — this editor carries no operator gate.
  - `composer.Clamp` is the enforcement net, and a member's clamp warnings are visible before launch.
  - Preflight (`POST /runs/preflight`) runs on its own as the run is edited, and the **Check again** button runs it on demand.
  - Launch is blocked by a refusal for the current body graded under 60s ago.
- **"Make a policy from this run"**, on a run's detail page. Synthesizes a policy from that run's observed behavior via `handleSynthesizeProfile` (`POST /runs/{id}/profile/synthesize`).
- All three share one component, `policy-panel.tsx` — a mono JSON textarea plus template chips (Minimal, Model provider only, Package registries, CI baseline, Allow-all — observe first).
- Three of which (Model provider only, Package registries, CI baseline) are compiled-in, derived from three [`examples/policies/`](../examples/policies/) files — **not** read from disk at runtime.
- So editing a file there does not change what the console offers.
- Minimal and Allow-all — observe first are authored directly in the panel with no example-file source (see [`examples/policies/README.md`](../examples/policies/README.md)).
- They share one write path: `POST /runs`, `POST /runs/preflight`, and `POST`/`PUT /policies` all decode with `DisallowUnknownFields` (an unrecognised field is a `400` everywhere, not just on `/policies`) and validate through the same `validatePolicySpec`.

## Top level

| Field | Type | Default | What it does |
|---|---|---|---|
| `allowed_domains` | `[]string` | `[]` (deny all) | L2 egress allowlist of exact hosts or `*.` wildcards, empty adding no hosts of its own under default-deny, shape-checked and capped at 256 entries at write time; details in [`allowed_domains`](#allowed_domains). |
| `denied_domains` | `[]string` | `[]` | Always wins over `allowed_domains`, in both egress modes. Same entry-shape validation. **Dispatch appends its own** (four GitHub HTTPS hosts plus the forge's SSH endpoint) for any run carrying a `github_token` grant with repos — see the note below the table. |
| `allow_all_egress` | `bool` | `false` | Switches egress from allowlist-only to deny-list-only, so any non-denied **public** host is allowed; the private-IP guard, the credential-injection rule and the GitHub-host denies still hold. See [`allow_all_egress`](#allow_all_egress). |
| `refuse_ip_literals` | `bool` | `false` | Under `allow_all_egress`, refuses every IP-address host (`policy:ip-literal`). It only narrows. See [IP literals](#brokered-github-the-denies-you-did-not-write). |
| `first_use_approval` | `string` | `always_deny` | How an unknown domain is handled. See the three modes below. A legacy boolean still decodes (`true`→`deny_with_review`, `false`→`always_deny`). |
| `first_use_hold_seconds` | `int` | `0` (→ `30`) | Only `wait_for_review`: how long a connection is held awaiting a decision before it fails closed. `0`/absent keeps the built-in **30s**. |
| `max_holds` | `int` | `0` (→ `16`) | Only `wait_for_review`: cap on concurrent held connections; the next held connection over the cap fails fast. `0`/absent keeps the built-in **16**. |
| `allowed_methods` | `[]string` | `[]` (all) | Optional HTTP method restriction, enforced on the forward, `CONNECT`, TLS-intercepted and brokered model lanes; a refused request is `403` with `rule_source` `policy:method`. See [`allowed_methods`](#allowed_methods). |
| `host_rules` | `[]HostRuleSet` | `[]` (none) | Per-host method and path rules, one set per layer; each set naming a host must allow a request to it. A `CONNECT` to a rule host is TLS-intercepted; a refusal is `403` `policy:host-rule`. See [`host_rules`](#host_rules--hostruleset). |
| `min_confinement_class` | `string` | — (**required**) | `CC1` (hardened runc), `CC2` (gVisor), or `CC3` (Kata microVM). The run refuses to launch below it; an unrecognised value is rejected at write time and would otherwise rank below CC1. [Which barrier for which agent](CONFINEMENT.md). |
| `eligible_grants` | `[]GrantSpec` | `[]` | The ceiling of credential scopes this run may request. Eligibility is not issuance — the broker still mints. |
| `auto_stop_after_sec` | `int` | `0` | Idle auto-stop in seconds: `> 0` stops an idle run after that time plus 30s slack, `0` or negative never reaps it, and a pending request keeps a run alive; details in [`auto_stop_after_sec`](#auto_stop_after_sec). |
| `workspace_mounts` | `[]WorkspaceMount` | `[]` | Operator-authored host bind mounts. Never agent-chosen. |
| `workspace_repos` | `[]WorkspaceRepo` | `[]` | Additional git repos cloned into the run — the clone counterpart of `workspace_mounts`. |
| `ui_apps` | `[]UIApp` | `[]` | In-sandbox loopback HTTP apps the UI gateway may relay to a browser. Operator-authored, never agent-chosen, and never a command string. |
| `tool_rules` | `[]ToolRule` | `[]` | Per-tool effects for an autonomous run's tool calls: `allow`, `hold` or `deny`. A `hold` or `deny` rule routes a background Claude Code run through the tool gate. Operator-authored, evaluated proxy-side. |
| `tool_arg_rules` | `[]ToolArgRule` | `[]` | Refuses an MCP tool call by its arguments: each rule names one tool and the conditions its arguments must meet. Only ever refuses more; evaluated proxy-side. See [`tool_arg_rules`](#tool_arg_rules--toolargrule). |
| `desktop` | `DesktopControls` | omitted = paste in and upload allowed, copy out and download blocked | The desktop's clipboard and file-transfer rules by direction. See [below](#desktop--desktopcontrols). |
| `outage` | `OutageControls` | omitted = the site's allowance (one hour unless an admin raised it), not strict, unattended runs kept | How long a run's network keeps serving while Wardyn cannot be reached, and what happens then. A policy can only shorten the site's allowance. See [below](#outage--outagecontrols). |
| `harness_inner_walls` | `HarnessInnerWalls` | omitted = what the harness and lane give | The harness's own walls inside Wardyn's: its `sandbox_mode` and where its `approvals` happen. Only adds walls; a looser choice refuses the run. See [below](#harness_inner_walls--harnessinnerwalls). |
| `recording` | `string` | omitted = the organisation's level (`terminal` unless it sets one) | How much of the run is recorded: `off`, `terminal` or `screen_actions` (a desktop's screen and an action log). A ceiling's level is a minimum. `WARDYN_RECORDING_STORE=off` still records nothing. Keystrokes are never recorded at any level. See [below](#recording). |
| `recording_output` | `string` | omitted = `stream` | Where a recorded run's terminal output is kept: `stream` or `recording-only`. A ceiling's `recording-only` is a minimum. See [below](#recording_output). |
| `data_out` | `string` | omitted = allowed | Content leaving the run: `allowed`, `review` or `blocked`. See [below](#data_out). |
| `local_folders` | `LocalFolderRules` | omitted = no walls | Walls for folders from a person's computer: `deny_remote`, `deny_pull`, `max_push_mib`, `max_pull_mib`, `deny`. See [below](#local_folders). |
| `kernel` | `KernelControls` | omitted = none asked for | `{"enforce": "on"}` asks for [kernel enforcement](operations/kubernetes-kernel-enforce.md). See [below](#kernel). |
| `git_push_any_branch` | `bool` | `false` | Turns OFF branch-namespace confinement (default **ON**) for this run's brokered pushes on every brokered lane; operator-authored, never agent-settable. See [`git_push_any_branch`](#git_push_any_branch). |
| `push_rules` | `PushRulesSpec` | omitted = **no content rules** | Content rules for brokered git pushes on every broker lane and the Azure DevOps REST door ([details](#push_rules--pushrulesspec)). With `deny_all`, a run holding an `ssh_key`, or a `git_pat` while the git token broker is off, is refused at start. |
| `azure_devops_capabilities` | `[]string` | omitted = the provider row's `default_profile` | This run's Azure DevOps capabilities on the per-person (Entra) lane, chosen only within the row's `capability_ceiling`; unknown or unpermitted choices are refused. See [`azure_devops_capabilities`](#azure_devops_capabilities). |
| `github_capabilities` | `[]string` | omitted = the provider row's `default_profile` | The GitHub twin of `azure_devops_capabilities`, chosen only within the row's `capability_ceiling`. Without `code_write`, git pushes to github.com are refused (`403` `brokered:git:push-capability`) and GitHub tokens are read-only. See [`github_capabilities`](#github_capabilities). |
| `llm_inspection` | `LLMInspectionSpec` | omitted = **off** | Outbound content inspection on brokered LLM routes. |
| `resources` | `ResourceLimits` | omitted = platform defaults | Sandbox CPU/memory/PID/disk caps. |

- `first_use_hold_seconds`: negative or over **600** is rejected (`400`) at every ingest point. A policy stored before that bound existed is clamped to 600 by the proxy when the run starts.
- `max_holds`:
  - Negative or over **256** is rejected (`400`) at every ingest point. A policy stored before that bound existed is clamped to 256 by the proxy when the run starts.
  - Each held connection is a goroutine polling the control plane once a second, which is what the cap exists to bound.

### `allowed_domains`

- L2 egress allowlist: exact hosts or `*.` wildcards.
- An exact host covers only itself, so a deny names every host a vendor answers on.
- To wall off GitHub, deny `github.com`, `api.github.com`, `codeload.github.com`, `*.githubusercontent.com` and `ssh.github.com`; the GitHub CLI component also reaches `api.github.com`.
- A profile that denies any host in GitHub's family (`github.com`, `api.github.com`, `codeload.github.com`, `*.githubusercontent.com`) also withholds the git broker, while plain egress to `api.github.com` stays exact-host. Such a profile refuses a run that attaches a GitHub CLI row or the built-in GitHub component.
- Denying any Azure DevOps host, such as `dev.azure.com`, withdraws the person's Azure DevOps credential lane: its credentials and the hosts it added; hosts your policy allows itself stay reachable without the credential.
- After a revive, a host your policy lists with exactly the same host:port spelling as one of these hosts also loses plain egress for that person's runs. This happens only if the Wardyn boundary's allowlist applied to the run at its start or at the revive. A bare host or a wildcard is not affected.
- To wall off plain Azure DevOps egress, deny `dev.azure.com`, `*.dev.azure.com` and `*.visualstudio.com`.
- Empty under default-deny: no hosts of its own.
- Each entry must be a shape the proxy's matcher can match.
- Writes reject a mid-label wildcard, a URL, a bad `:port`, a non-ASCII spelling or an IP address in a non-standard spelling (`134744072`, `010.0.0.1`).
- Type internationalised hosts as punycode (`xn--…`).
- A policy stored before that check can still carry a dead entry.
- Each sidecar's boot `WARN` names every dead entry in both lists.
- Never a refusal: failing a run over a long-inert entry is worse.
- An entry in a spelling the proxy refuses in every request is the exception, since it binds nothing: an IP address in a non-standard spelling, or a host with a character outside ASCII. A run whose stored policy holds one does not start, and the proxy's log names each with its standard or ASCII form.
- It matters most on `denied_domains`: it denies nothing.
- Capped at **256 entries**, a hostile-input ceiling; more is a write-time `400`.

**A written reason for broad entries.** On a unit's own allowlist (`ceiling.allowed_domains`, or `overlay.allowed_domains` when composed) and on the Wardyn boundary's (`spec.allowed_domains`), some entries need a reason in `domain_reasons`, a map keyed by the entry as written.
- A wildcard needs one, with or without a port: it allows every host under a name.
- So does a shared host, where one tenant's allow lets runs reach any tenant's content on it. The built-in list is `s3.amazonaws.com`, `storage.googleapis.com`, `raw.githubusercontent.com` and `gist.githubusercontent.com`; [`WARDYN_EGRESS_REASON_PATTERNS`](ENV.md#wardyn_egress_reason_patterns) adds more.
- A save that adds such an entry without a reason is refused with `400` `domain_reason_required`, naming every entry. A reason is 1 to 300 characters on one line; anything else is `400` `domain_reason_invalid`.
- Existing entries keep working until their reason is added: an entry saved before it needed a reason is shown as "No reason recorded". A kept entry's reason may change but not be removed.
- A save that leaves `domain_reasons` out keeps the stored reasons; `{}` clears those that may go. A held change is checked again when it is approved.
- Reasons are shown to security admins only, never to the run's owner. A run keeps the reasons it started with: later edits do not change what its record and its walls show.

### `allow_all_egress`

- Switches egress from allowlist-only to deny-list-only: any non-denied **public** host is allowed.
- The SSRF/private-IP guard is unaffected (metadata, loopback, link-local and private ranges stay denied unconditionally) **except an operator-declared internal host** (`SiteConfig.InternalHosts`, OPERATIONS.md's "Internal hosts").
- That lift is per-hostname and admin-authored, independent of this flag, so `allow_all_egress` on its own still cannot reach private space.
- Credential injection still requires an exact `allowed_domains` entry — allow-all never widens where a secret may go.
- `first_use_approval` is inert under it.
- It does **not** re-open the GitHub hosts a brokered run loses — the four HTTPS names plus that forge's SSH endpoint — a deny beats allow-all too.

### Candidate allowlist (dry run)

- Try an allowlist under the unit's current egress mode before enforcing it.
- A security admin, or a unit admin for a unit in their scope, sets it on the unit: `PUT /governance/units/{id}/egress-candidate` with `{"allowed_domains": [...]}`, and `DELETE` on the same route clears it. A write whose stored list changes while it is prepared is tried again, three attempts in all, and is then refused `409` `governance_change_stale` with nothing written; send it again.
- It changes nothing: no run's egress, no refusal, no hold and no approval is changed by it.
- It applies to the runs whose unit is that unit, whatever the unit's egress mode. Units below it do not inherit it.
- The entries are the shapes `allowed_domains` takes, and they match as they would once enforced: exact host, `*.suffix`, and a `:port` qualifier. An entry is at most 263 characters.
- An empty list is valid: it allows nothing, so every host-checked request reads `would_deny`.
- Every allowed request of such a run records `candidate_rev` and one `candidate_verdict`; the proxy's start-up row for its upstream hop is configuration, not a request, and records neither.

| Verdict | Meaning |
|---|---|
| `listed` | the host check allowed the request and the candidate matches it |
| `would_deny` | the host check allowed it and the candidate does not match it: once the list is enforced it is refused, or held for first-use review where that is on |
| `brokered` | a Wardyn broker allowed it on a route the host allowlist does not decide (model, git, MCP and credential brokers), so enforcing the list would not refuse it |

- Walls shows, per unit, the count of each verdict for the unit's **current** candidate. Rows checked against an older revision are not counted.
- An older row stays explainable: `candidate_rev` names the list it was checked against, and the `governance.egress_candidate.set` and `…clear` rows record each revision's list.
- It needs the proxy image and, on a runner, the wardyn-runnerd from this release. A pinned previous proxy or an older runner refuses the runs of a unit that has a candidate, and clearing the candidate undoes that. Runs of every other unit are unchanged.

### `allowed_methods`

- Optional HTTP method restriction.
- Enforced on:
  - the plain forward request,
  - the `CONNECT` that opens a tunnel (method `CONNECT`),
  - each brokered model request (`/wardyn/llm/*`),
  - and each request **inside** a TLS-intercepted tunnel (`intercept_tls` / subscription injection).
- A refused request is `403` with `rule_source` `policy:method` and is never forwarded.
- `/wardyn/gh/` and `/wardyn/git/` ignore it and accept only git smart-HTTP (`GET info/refs`, `POST` upload/receive-pack).
- An opaque (un-intercepted) tunnel shows only its `CONNECT`, so the methods inside it are neither visible nor restricted.

### `auto_stop_after_sec`

- Idle auto-stop.
- `> 0` = stop after that many seconds of wall-clock idleness plus a fixed 30s activity-debounce slack.
  - Egress-driven clock resets are coalesced to one per 30s, so the slack guarantees an active run is never read as idle.
  - The `run.autostop` audit event's `threshold_sec` records the effective value, configured + 30.
- `0` = never reaped;
- `< 0` = never reaped, stated explicitly (what an interactive run should set, so the reaper does not stop it the moment it looks idle).
- Idleness is `updated_at` age — an attach or an allowed egress request resets it (on a VM run, only a request made through the run's proxy settings; the guest's own background requests do not).
  - So does CPU use above 10% of one core read from the substrate (a metrics-server read on Kubernetes, the daemon's container stats on Docker; never an exec into the sandbox),
  - while file writes do not (`internal/lifecycle`, [`internal/api/run_activity.go`](../internal/api/run_activity.go)).
- Without metrics-server the CPU signal is off, `/setup/status` says so (the Idle detection row), and idleness is the attach and egress clock alone;
  - a refused or held request does not reset it, on any kind of run;
  - nor do the approvals poll and `credential:reauth-timeout`, which reports that nobody answered a re-auth hold.
- The reaper never stops a run that has a PENDING request still inside its own wait, min(`requested_at` + `wait_budget_sec`, `ends_at`) (`store.openHoldSQL`);
  - with no wait and no end set, that means until the approval-expiry ceiling (`WARDYN_APPROVAL_EXPIRY_AFTER`, 24h by default) is swept by `approval.ExpireStale`,
  - so a run parked on a request can outlive this threshold and keep its quota slot that long.
  - If the sweeper is disabled (`WARDYN_APPROVAL_EXPIRY_INTERVAL=0`), nothing else bounds that case, so the request (and the run) stays open until someone decides it.
- **Under a governance ceiling that sets no positive maximum of its own, the composer clamp leaves this field exactly as authored**.
  - So a run there is never idle-reaped whether the field is absent, `0`, or negative: the reaper skips every policy value `<= 0`, which makes those three the same run.
- A ceiling that wants member runs reaped states a positive maximum, which the clamp then binds them to.
- An outage does not count as idleness: no run is idle-stopped while the database recovers, or while its registered runner cannot reach the server, and its idle time starts again after each ([Run lifetime](operations/run-lifetime.md#the-clocks-that-end-or-freeze-a-run)).

### `git_push_any_branch`

- Turns OFF branch-namespace confinement (default **ON**) for this run's brokered pushes.
  - Since 0.7.2, one field governs BOTH brokers: the GitHub-App lane and the `git_pat` lane.
  - Since 0.8.0 the per-person Azure DevOps (Entra) lane too — see ["`git_push_any_branch`: the per-run opt-out"](#git_push_any_branch-the-per-run-opt-out) below.
- Operator-authored; never agent-settable.

### `azure_devops_capabilities`

- This run's Azure DevOps capabilities on the per-person (Entra) lane, in place of the provider row's `default_profile`, so a saved policy works as a saved access profile.
- Each entry must be a grantable capability (`code_read`, `work_read`, `code_write`, `pr`, `pr_create`, `pr_vote`, `pr_complete`, `policy_admin`, …, one read per Azure DevOps area);
  - anything else, including the pre-0.8.2 `read`, is a `400` with reason `ado_capability_unknown`.
- It chooses only **within** the row's `capability_ceiling`: a run naming a capability outside it is refused at launch, never silently granted, and the live ceiling is re-checked on every request.
- For a member (including an admin in the user view) the list stands only where it is in the row's `default_profile` or in their governance profile's own `azure_devops_capabilities` (the default policy's when none is assigned),
  - whatever the policy source: inline, a saved policy assigned or not, or a preset.
- The rest is not standing: `deny_with_review` asks for it mid-run and `always_deny` refuses it.
- A narrower choice is always honoured, and a member's list that the bound cuts down says what was dropped in the `201`'s `warnings` (and the run's `run.create` `clamp_warnings`);
  - a choice that leaves nothing permitted refuses the launch with reason `ado_capabilities_none_permitted` rather than falling back to the default, and `POST /runs/preflight` refuses it with the same reason.
- An unset choice stays unset (the row's `default_profile` applies), including for a member who launches with no policy at all; the governance list is never inherited unasked.
- A governance profile's `azure_devops_capabilities` adds standing access above the row's `default_profile`; it is not a wall below it, so it cannot make a unit read-only. Use `eligible_grants` or a second provider row for that.
- An admin's own run keeps its list, bounded by the ceiling alone.
- Inert for a run not on that lane.
- See [AZURE-DEVOPS.md](AZURE-DEVOPS.md).

### `github_capabilities`

- The GitHub twin of `azure_devops_capabilities`: this run's GitHub capabilities in place of a GitHub provider row's `default_profile`, chosen only within the row's `capability_ceiling`.
- Entries come from the GitHub catalogue: `code_read`, `code_write`, `workflows_write`, `pr`, `pr_write`, `pr_review`, `issues_read`, `issues_write`, `actions_read`, `actions_execute`, `actions_admin`, `packages_read`, `packages_write`, `repo_admin`, `org_read`, `org_admin`, `identity`. `pr` means `pr_write` and `pr_review` together. GitHub has no hold, so `pr_review` is granted or not.
- A composed profile narrows it as it narrows `azure_devops_capabilities` (intersection; an empty overlay list is refused).
- A profile's list bounds its members' runs, the GitHub CLI included: a member who names none gets the profile's list, and a list sharing none with it is refused.
- Without `code_write`, git pushes to github.com are refused (`403` `brokered:git:push-capability`) and GitHub tokens are read-only. Entries are not yet checked against the catalogue on write. A person's `github_capabilities` wall also narrows the GitHub CLI's capabilities ([Your walls](#your-walls)).

### Brokered GitHub: the denies you did not write

- A run whose `github_token` grant covers at least one repo (from the grant's `scope.repos`, or from the run's `--repo` / `workspace_repos` clone set) is **brokered**.
- Git traffic goes through the proxy's `/wardyn/gh/<org>/<repo>` route, where the installation token is minted server-side and never enters the sandbox.
- To make that the only route to those host **names**, dispatch subtracts **and denies** `github.com`, `api.github.com`, `codeload.github.com`, `*.githubusercontent.com`.
- The forge's `ssh.<forge>` SSH-over-443 endpoint (`ssh.github.com` in v1; the broker is github.com-only) is subtracted and denied too, for that run (`confineGitBrokerEgress`, [`internal/api/runs_dispatch_gitbroker.go`](../internal/api/runs_dispatch_gitbroker.go)).
- All of these are added on **every** brokered run, whether or not it holds an `ssh_key` grant at all — see ["The `ssh_key` and `git_pat` lanes are closed too"](#the-ssh_key-and-git_pat-lanes-are-closed-too) below for what that buys.

> [!WARNING]
> **Brokered is not the same as mintable — a `--repo`-only grant currently 502s the clone.**
>
> - Being brokered (the denies above) is decided from `scope.repos` UNION the run's `--repo`/`workspace_repos` clone set.
> - But only `scope.repos` — the grant row exactly as declared in the policy — is what the broker actually mints against.
> - `mintGitHub` decodes `spec.Scope` fresh from the stored grant; nothing folds the run's clone set into it first.
> - A `github_token` grant declared with the common template shape `"repos": []` (every shipped example policy ships it this way, meaning "the run fills it in") DOES get denied direct GitHub egress by the rule above.
> - But the broker then refuses to mint anything for it ("github token requires at least one repo").
> - So a run relying on `--repo` alone against a template grant is worse off than an unbrokered one: it loses the direct route AND gets no working brokered route either.
> - **List the repo(s) explicitly in the grant's own `scope.repos`** for a brokered clone to actually succeed today; do not rely on `--repo` / `workspace_repos` to fill an empty template.

**Nothing in the policy re-opens those names.**

- The confinement runs last, after every widening phase, and a deny beats `allowed_domains`, beats `allow_all_egress`, beats a promoted `ApprovedEgress` entry, and beats a runtime `first_use_approval`.
- The proxy returns on the deny verdict before it ever considers an approval, on every port, not just 443.
- The SSH deny in particular is spelled as the bare host: that covers port 22 under `allow_all_egress`, where a `:443`-only spelling would not.
- It beats a surviving `*.github.com` wildcard allow the same way any deny beats any allow.
- A policy that never subtracted that wildcard, because it isn't one of the exact broker-managed names, still can't use it to reach `ssh.github.com`.
- So a brokered run that dials any of those names cannot `curl` the GitHub API, `gh pr create`, fetch a release tarball or a raw `githubusercontent.com` file, or clone/push over SSH to the same forge.
- The narrowed envelope is disclosed in the `run.policy.resolve` audit event.

**It denies host names only.**

- The proxy keys the verdict on the host string the sandbox asked for (`evalHost`), so a `CONNECT` to a raw GitHub IP is a different key and none of these denies see it.
- A deny entry that IS a literal IP is the one case where the key is not the raw string: host strings and policy entries alike are canonicalized through `net.IP` first.
- Denying `93.184.216.34` also denies `::ffff:93.184.216.34` and every other spelling of that same address — a different ADDRESS is still a different key.
- Under the default posture that changes nothing — an unlisted host is `always_deny`.
- But under `allow_all_egress` a literal public IP in its standard spelling is allowed (private, loopback, link-local and metadata ranges are denied regardless of policy).
- To refuse those too, set `refuse_ip_literals: true`. An IP address listed exactly in `allowed_domains` is still allowed; `refuse_ip_literals` refuses every other IP literal, in any spelling.
- An address written any other way than dotted decimal or the IPv6 text form (`134744072`, `0x8080808`, `010.0.0.1`, a zoned IPv6 address) is refused on every run whatever the policy allows. Programs differ on which address it names; its `rule_source` is `builtin:ip-spelling`.
- A host with a character outside ASCII (`８.８.８.８`, a full-width `example.com`) is refused on every run too, `rule_source: builtin:non-ascii-host`, because programs map it to different names or addresses. A client sends an internationalised name in its `xn--` form, which the lists match.
- There is one operator-authored exception: a private-range literal named EXACTLY in `allowed_domains`, which is what an `egress_redirects` `to` on a private endpoint adds for the runs it covers, is reachable and audited as `rule_source: site-config:egress-redirect`.
- A wildcard never qualifies and a deny still wins.
- A member's own entry does not create that exception under an `allow_all_egress` ceiling: run create drops it, with a `clamp_warnings` line, unless the ceiling lists the same address for every port the entry names.
- The ceiling's `allow_all_egress`, a wildcard, a name that resolves there and an `egress_host` grant do not count as listing it; a member's public literal is kept.
- A member's own workspace whose repository URL names a private-range address adds that clone host only where the ceiling or the workspace's `approved_egress` lists it with no port. That holds for a run, a record session and a scan run.
- An IPv6 address can be listed only in the ceiling, since `approved_egress` takes dotted hosts, and a scan of a library source is bounded by the ceiling alone.
- Under `deny_with_review` / `wait_for_review` it becomes an approvable unknown.
- If you run a brokered policy with `allow_all_egress`, the broker route is the only *convenient* route, not the only one.
- It is what git itself uses, since a clone/push URL carries a name, never a bare IP.

### `git_pat` is not resident while the broker is on

- Where each git lane's credential is held:

| Lane | Credential |
|---|---|
| `github_token` | minted proxy-side and injected on the outbound leg, not in the sandbox, when the run is brokered for a repo; per-repo, ref-confined, ≤1h |
| Azure DevOps | the person's own credential (a token Wardyn creates for the run, their Entra token, or one they pasted in), injected proxy-side — **never in the sandbox**. There is no shared `git_pat` lane; see [AZURE-DEVOPS.md](AZURE-DEVOPS.md) |

- Git-over-HTTPS is an opaque `CONNECT` tunnel, and a proxy cannot inject Basic-auth into one.

**The broker removes the tunnel rather than injecting into it.**

- `agent-run` rewrites a granted host to a plain-HTTP broker path (`url.<proxy>/wardyn/git/<host>/.insteadOf https://<host>/`), so the proxy terminates the request itself, mints the PAT server-side, and sets Basic auth on the outbound leg.
- The sandbox speaks cleartext to its **own sidecar** over a loopback-equivalent hop and never holds the credential.
- The grant ids are **withheld from the sandbox environment** when the broker is on.
- That is the half that matters: leaving them would let the in-sandbox helper mint the PAT exactly as before, and the credential would be resident despite the broker.
- The sandbox sees only `WARDYN_GIT_PAT_BROKER_HOSTS`, a host list that carries no grant id and cannot mint anything.
- Withholding the ids is not enough on its own: a grant id can still reach the sandbox by another road, and the proxy's mint relay (`POST /wardyn/v1/credentials/mint`) answers any id the run's token may mint.
- So with the broker on, the proxy also **refuses a raw mint of every `git_pat` grant id of the run** (`403`, decision-log `rule_source` `brokered:mint`, no control-plane call).
- The set is every `git_pat` row of the run, not the per-host allowlist.
- A grant shadowed by another on the same host, a vetoed lane, a withheld brokered-forge grant and an Azure DevOps owner-only grant are all in it, though none of them is brokered.
- The control-plane mint endpoint is untouched; the broker's own mint reaches it directly.
- Wardynd writes the set into the proxy's config as `brokered_pat_grant_ids`, and a revive recomputes it from the run's grants, so a run started before this was added is covered too.
- The proxy image has to be upgraded together with wardynd: an older proxy refuses the key at start rather than ignore it.

> [!WARNING]
> **What this does NOT do.** A PAT carries whatever scope the operator issued it with, and Wardyn cannot narrow it — there is no GitLab equivalent of a scoped installation token (Azure DevOps rows take no operator PAT; see [AZURE-DEVOPS.md](AZURE-DEVOPS.md)).
>
> So this makes the credential **non-resident**; it does not make it least-privilege. The PAT is not narrowed; the **run** can be (next section).

### Narrowing a `git_pat` run: `repos` and `access`

- A `git_pat` grant that sets `repos`, `access: read`, or both narrows what the run can do with the PAT, and the broker is the only thing that enforces it.
- Every git request passes the route, so a refusal there is a real boundary.
- It is refused with a `403` **before** the push rules and before the mint, so a refused request spends neither the credential nor an approval-gated single-use mint.
- **`repos`.** The repository a request names must be covered by an entry.
  - The request's repository path is read with the grant's `forge` path table and compared through the same function that checks an entry, so the string compared is the string the proxy forwards upstream.
  - Nothing is case-folded and no `.git` is stripped, on any forge: `Team/App.git`, `team/app.git`, `team/app` and `team/app-x` are four different repositories, and `team/app` does not cover `team/app/sub`.
  - One trailing `/*` covers exactly one further segment, so `group/*` covers `group/app` and not `group/sub/app` (a subgroup needs its own entry).
  - A request form the table does not list is refused, never guessed at: Bitbucket Server serves repositories under `[<context path>/]scm/<project>/<repo>`, keyed `<project>/<repo>`.
  - Decision-log `rule_source` `brokered:git-pat:repo`.
- **`access: read`.**
  - Both doors of a push are shut: `POST git-receive-pack`, and the ref advertisement a push starts with (`GET info/refs?service=git-receive-pack`); refusing only the POST would still advertise refs.
  - `git-upload-pack` (clone and fetch) is unaffected.
  - Decision-log `rule_source` `brokered:git-pat:read-only`.

- **Git LFS is not supported on the brokered git routes.** The proxy answers `403` `unsupported git request` to any path other than `info/refs`, `git-upload-pack` and `git-receive-pack`, so `git lfs fetch` and `git lfs push` fail. Fetch LFS objects outside the run.

**Narrowing needs the broker.** A narrowed grant is enforced only on the broker route, so the run is refused rather than started with a narrowing that cannot bind:

| Refusal (`reason`) | When |
|---|---|
| `git_pat_narrowing_needs_broker` | the grant sets `repos`, `access` or `api` and `WARDYN_GIT_PAT_BROKER` is `off`: the PAT is resident in the sandbox |
| `git_pat_narrowing_ssh_conflict` | the same policy holds an `ssh_key` for the same forge (`github.com` and `ssh.github.com` are one forge): SSH is a second push path the broker cannot see. Also refused when the policy is written |
| `git_pat_narrowing_unsupported_host` | the host is served by a lane that does not read the axes. That is an Azure DevOps host, one the run's Azure DevOps gate covers, or the host of a forge the run is GitHub-brokered for |
| `git_pat_api_forge_disabled` | the grant sets `api` for `bitbucket_server` and `WARDYN_GIT_PAT_API_BITBUCKET_SERVER` is off. Also refused (`400`) when the policy or a governance profile is written |
| `git_pat_broker_off_resident` | 0.10.0: `WARDYN_GIT_PAT_BROKER` is `off`, so the PAT would be minted into the sandbox, and the run is not an operator's (or `WARDYN_GIT_PAT_BROKER_OFF_REFUSED` is on). Narrowed or not; a `runner_resident` grant and a host another lane serves are not refused |
| `push_deny_all_resident_pat` | the run's `push_rules` set `deny_all` and `WARDYN_GIT_PAT_BROKER` is `off`, so a `git_pat` (`runner_resident` included) would sit in the sandbox, unseen by any broker. Refused at Review, dispatch and revive, operator's runs too; not when withheld because its forge is GitHub-brokered |
| `push_deny_all_ssh_key` | the run's `push_rules` set `deny_all` and it holds an `ssh_key`, a push path the broker cannot see. An `ssh_key` withheld because its forge is GitHub-brokered is not refused |


- Dispatch is authoritative, because the broker posture is deployment-wide and can change after a policy was written, and `POST /runs/preflight` answers the same reasons.
- Three things narrowing does not do:
  - a run whose policy also allows the forge host by name can reach it without the PAT, with whatever credential the sandbox holds of its own (the standing "by name" caveat of the broker lanes);
  - `repos` narrows which repositories, not which branches (branch confinement is `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS`'s `pat` scope, and content is `push_rules`);
  - a forge's path table can lag the forge, which fails as a refusal, not a pass.
- The proxy image is upgraded together with wardynd: an older proxy refuses the new `pat_grants` keys at start.

**The forge API door (`api: true`).**

- A grant with `api: true` and a `forge` of `gitlab` or `gitea` (and `bitbucket_server` once `WARDYN_GIT_PAT_API_BITBUCKET_SERVER` is on) lets the run reach that forge's REST API, through a closed operation table and nowhere else.
- The proxy terminates the grant's own host on 443 (so the run needs the host in its egress domains) and judges every request.
- It only then mints the PAT and injects it in the forge's header (GitLab `PRIVATE-TOKEN`, Gitea `Authorization: token`, Bitbucket Server `Authorization: Bearer`).
- A refusal is a `403` with `wardyn: git_pat_api_refused` and `rule_source` `brokered:git-pat:api:denied`, before the mint and before anything is sent upstream; an admitted request is `brokered:git-pat:api`.
- Under `inspect_forward_egress` the body and query are scanned before the mint, and a block-mode finding is a `403` with `wardyn: llm_content_blocked` (`scan:blocked`) instead.
- `generic` has no table, so `api: true` on it is refused at write.

What the table admits, under a repository the grant's `repos` names (an absent `repos` admits any repository path, never a project named by number):

- **Create** a merge or pull request.
- **Comment** on a merge or pull request or on an issue.
- **Read**, enumerated and `GET` only:
  - merge or pull request list, get, changes and notes; issue list, get and notes;
  - branches; tags; commits; compare; pipeline and job status (GitLab, Gitea Actions);
  - repository tree, file, raw and archive reads.
- Any other `GET` under the repository is refused, which keeps out project metadata (GitLab returns a runner token to a maintainer), variables, hooks, deploy keys and tokens, access tokens, members and export.

- `access: read` admits the read rows only.
- Every field a request names is read from the query string and from a JSON, form-urlencoded or multipart body.
- It is judged with the effective method: a method override, one of the fixed list under [`host_rules`](#host_rules--hostruleset) in any case and with `-` or `_`, is refused unless it names the request line's own method.

- What cannot be narrowed, and so is refused rather than passed:
  - merge and auto-merge (at creation or by update); writes to repository files and commits, which bypass the receive-pack content and branch checks (push through the git broker instead);
  - GraphQL and search; any endpoint not under a granted repository; a numeric project id in a path;
  - a present `target_project_id` (or `source_project_id`, `from_project_id`, `project_id`); a `Sudo` header or `sudo` field, which acts as another user; a cross-repository head;
  - an encoded body, a content type the gate does not parse, a repeated JSON key, and a body over 256 KiB.
- GitLab runs a slash command that starts a comment or description line (`/merge` among them), so a line starting with `/` is refused.
- A `repos` entry is compared exactly as the request path spells it, on every forge (Bitbucket Server writes a project key upper-case in its REST paths and lower-case in clone URLs).
- So list the spelling each door uses.
- The PAT stays exactly as broad as its issuer made it everywhere outside Wardyn, and a request to the plain forward lane for the host is refused whatever its path.
- The broker admits the same smart-HTTP surface the GitHub lane does — refs discovery and the two pack endpoints, outside the forge's API mounts.
- On `generic` only the mounts Wardyn knows are refused, so set `forge` or `repos`.
- A GitLab repository under nested subgroups named `api` then `v` and digits or `graphql` (`group/api/v4/project.git`, `group/api/graphql/project.git`) is refused: from the path alone it cannot be told from the API of a GitLab installed under a sub-path.
- A broker that forwarded arbitrary paths would be a credentialed proxy to the whole forge, REST API included.
- `WARDYN_GIT_PAT_BROKER=off` restores the pre-0.7 resident lane.
- It exists because the broker changes the git transport for those hosts, and a forge that behaves unexpectedly under the rewrite must not leave a fleet unable to clone.
- There is deliberately **no automatic fallback**: falling back would silently return the PAT to the sandbox, which is the posture this removes.

### The `ssh_key` and `git_pat` lanes are closed too

- An earlier pass over this doc described a real gap here.
- The GitHub denies were exact HTTPS hosts, so a run that also carried an `ssh_key` grant for the same forge kept `ssh.<forge>:443` allowlisted — a second, unparseable push path beside the brokered one.
- That gap is now closed, at write time and at dispatch:
  - **Write time.** `validateGrantLaneExclusivity` ([`internal/api/policy.go`](../internal/api/policy.go)) is run from `validatePolicySpec` on every policy write.
  - That covers stored `POST`/`PUT /policies`, an inline run policy, `WARDYN_DEFAULT_POLICY`, and the composer/profile clamps.
  - It refuses a policy that declares both a `github_token` grant and an `ssh_key` **or** `git_pat` grant for the same forge, with a `400` naming the choice.
  - Brokered and branch-confined, or operator-supplied and unbound — not both for one forge.
  - It fires on the DECLARATION, not on whether a run ends up brokered — a `github_token` grant with `"repos": []` still counts, since policy-write cannot know what a later run will `--repo` into.
  - **Dispatch.** For a policy stored before this rule existed, `confineGitBrokerEgress` denies the forge's `ssh.<forge>` endpoint alongside the HTTPS hosts above.
  - `dropBrokeredGrants` withholds that forge's `ssh_key` **and** `git_pat` grants from the sandbox env entirely.
  - The credential is never minted, not merely unable to reach its forge, logging an `slog` warning and a `run.ssh.drop` / `run.git_pat.drop` audit event so neither withholding is ever silent.
  - **Mint.** `POST /api/v1/internal/credentials/mint` refuses either kind for a brokered forge before it opens the broker transaction (`brokeredForgeMintKind`, [`internal/api/internal_mint.go`](../internal/api/internal_mint.go)).
  - This is the seam that matters most for `git_pat`.
  - The proxy's own mint refusal (`isBrokeredGitGrant`) matches `github_token` grant ids only, and its `git_pat` refusal (`isBrokeredPATGrant`) applies only while the PAT broker is on.
  - So a caller that POSTs the mint route directly — rather than going through `wardyn-git-helper`, which every GitHub host on a brokered run already refuses — used to be answered with the PAT.
  - Because that residual has no other belt, the check fails CLOSED when it cannot read the run's grants: an unreadable grant list answers `503` and mints nothing.
  - A daemon configured with no grant store at all still mints — there is then no persisted pre-exclusivity policy for the check to find.

| Lane | Route to the forge | What binds a push |
|---|---|---|
| `github_token` with repos (brokered) | `/wardyn/gh/<org>/<repo>` only — every name above is denied | Per-repo allowlist **plus** the receive-pack pkt-line parser ([`internal/egress/proxy/git_broker.go`](../internal/egress/proxy/git_broker.go)), which reads the refs being pushed and refuses any outside `refs/heads/wardyn/<run-id>/`. |
| An `ssh_key` grant for the **same** forge | None | Refused at write (`400`) going forward; for anything already stored, the grant is withheld from the sandbox at dispatch and refused at mint — there is no credential left to push with |
| A `git_pat` grant for the **same** forge (`github.com` or a `*.github.com` host) | None | Same three seams. A GitHub `git_pat` is typically a *user* PAT — broader than the repo-scoped installation token beside it, and bound by no branch namespace |

- `github_token` with repos: Default-on; `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS=false` opts out, and a push forwarded unparsed carries the distinct decision-log `rule_source` `brokered:git:branch-ns-off` so the posture is provable per push


- An `ssh_key` or `git_pat` grant for a **different** host (`gitlab.com` or a GHES host, say, alongside a `github.com` `github_token`) is untouched by any of it.
- Every mechanism keys on the same forge, and that non-GitHub lane is what `git_pat` is for.
- (An `ssh_key` grant for an Azure DevOps host is dropped at dispatch with a warning, and a stored git token for one is read from the run owner's own row only.)
- There `ssh_key` signs in through the run proxy's SSH agent: the proxy holds the key, and the sandbox's `ssh` reaches the agent through a socket `wardyn-git-helper ssh-exec` opens for each Git command ([CREDENTIALS.md](CREDENTIALS.md#a-git-credential)).
- `agent-run` writes an ssh config naming that socket and a known-hosts command, clones, closes the agent, then removes the config and unsets `GIT_SSH_COMMAND` before exec'ing the agent.
- The grant id rides the sandbox env (`WARDYN_SSH_GRANTS`), but the proxy's mint route never answers an `ssh_key` grant with the key, and the broker issues it once per run unless the grant is approval-gated.
- The proxy's mint route refuses only *brokered GitHub* grant ids (`isBrokeredGitGrant`).
- That forge's key is bounded by the operator who supplied it, not by Wardyn ([`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) §5.1a) — the scope for a non-brokered credential, unchanged by any of the above.

- **If the run needs direct GitHub fetches, drop the `github_token` grant** (and allowlist the hosts you need).
- A run with no git grants keeps whatever GitHub egress its policy grants — the confinement is no-op without one.
- For a custom (`inline_policy`) run with an authorized `github.com` HTTPS or `owner/repo` clone source and no surviving `github_token` grant, the server derives `github.com` and `*.githubusercontent.com`.
- Only these derived candidates pass through the caller's ceiling and personal egress capabilities before joining the resolved policy.
- Authored domains and deny priority keep their existing semantics.
- Preview, preflight and create share this rule; saved/default policies, SSH, GitHub Enterprise and other forges gain no automatic GitHub allowance from it.

### Limit which branches and tags a run can read

- A `github_token` grant can name the branches and tags a run may read from the repositories it covers, with `read_refs`:
  `"scope": {"repos": ["acme/app"], "permissions": {"contents": "write"}, "read_refs": ["refs/heads/main", "refs/heads/release/*", "refs/tags/*"]}`
- Each entry is a full ref name under `refs/heads/` or `refs/tags/`, exact or ending in `/*` (every ref below that prefix). At most 64. An empty list reads nothing. Run branches (`refs/heads/wardyn/…`) are never readable and cannot be listed.
- Leaving `read_refs` out keeps today's behaviour: every ref is readable.
- A policy's list is met with the operator ceiling's, so a run never reads a ref either one leaves out. A policy without the key under a ceiling that has it gets the ceiling's.
- The run's proxy enforces it on the GitHub App git route:
  - git must use protocol version 2. Recent git uses it by default; otherwise set `protocol.version` to 2. An older protocol is refused with a message that says so.
  - The run sees only the allowed branches and tags, plus its own branches when it pushes.
  - A fetch may start only from a commit or tag that is, or was earlier in the run, the tip of an allowed branch or tag. Fetching any other commit by id is refused, so starting a run at a commit id that is not such a tip fails.
  - Also refused: `--shallow-exclude`, `--deepen`, `--unshallow` (use `--depth`), a partial clone (`--filter`), fetching by ref name with `want-ref`, and server options (`-o`).
  - A tag outside `read_refs` is not listed and cannot be fetched by name.
  - Pushes still go only to the run's own branches. With `git_push_any_branch`, or branch confinement turned off by the operator, every push to the repository is refused.
  - The GitHub CLI cannot read the repository's files, commits, branches, releases or pull requests, or its Actions runs, logs and artifacts, and cannot dispatch or re-run its workflows.
  - While any repository of the run is ref-scoped, the GitHub CLI also refuses packages, and any code or Actions read that names no repository.
- What it does not do:
  - It limits where a fetch starts, not what arrives. The proxy does not read the pack; GitHub sends what is reachable from the allowed tips. Everything reachable from an allowed ref is readable: history merged in from other branches, and a tag that points into another branch's history.
  - A fetch's `have` and `shallow` lines go to GitHub. Its answer tells the run whether a commit id it already knows exists in the repository, and a `shallow <id>` line tells it whether an object exists and whether it is a commit.
  - Anyone who can move an allowed ref changes what the run can read: people, other tools, other runs without `read_refs`, and the repository's workflows. A workflow that runs on pushes to any branch runs the run's pushed code with GitHub's own token, outside the proxy.
  - A public repository stays readable wherever the run's egress reaches it.
  - The GitHub App installation token can still read every ref. Wardyn narrows the run, not the token; the token never enters the sandbox. To bound the token, use a ruleset (next section).
  - The GitHub CLI still shows the repository's description, languages, topics, tags with commit ids, contributors, collaborators, rules and rulesets (names, ids and counts, not contents).
  - It also shows the repository's license file: the default branch's LICENSE content, read through the `license` metadata area.
  - Another repository in the same GitHub fork network is a side door. With an unscoped grant on a fork-network sibling, a fetch by commit id there, or a compare through the GitHub CLI, may serve the scoped repository's other branches.
  - Do not grant unscoped access to a fork-network sibling of a ref-scoped repository. The project has not verified this GitHub behaviour.
  - Only the GitHub App lane. A `git_pat` grant refuses `read_refs` (400 at write), and the Azure DevOps lanes have no such setting.
  - A runner older than this release is refused a run with a ref-scoped repository.

### Bound the token itself: a GitHub ruleset

- Everything above bounds the **route**. None of it bounds the **token**.
- A GitHub App installation token cannot self-restrict to a ref prefix.
- The installation-token request carries repository names, repository ids and a permission map, and no ref or branch field, because the API accepts none.
- So `refs/heads/wardyn/<run-id>/` is enforced by Wardyn's receive-pack parser on the proxy, and a token that escaped the proxy would be unbounded on GitHub's side.
- A **repository ruleset** changes that.
- Target every branch, exclude the run namespace, restrict creation, update and deletion.
- The App can then write only inside `refs/heads/wardyn/**/*`, and that holds for a leaked token, a misconfigured proxy, or any path Wardyn is not on.

> [!WARNING]
> **Mind the `/*`.** The exclude pattern is `refs/heads/wardyn/**/*`, not `refs/heads/wardyn/**`.
>
> - GitHub matches these with fnmatch semantics where `*` does not cross `/`, and a *trailing* `**` behaves the same as `*` — only `**/` is recursive.
> - A run pushes `wardyn/<run-id>/work`, two segments below `wardyn/`, so `refs/heads/wardyn/**` excludes nothing a run actually pushes and the ruleset refuses every governed push.
> - Measured against GitHub's live evaluator, read-only, on public repos that already carry such rulesets:
>   - with `refs/heads/**` as the *include* (`nodejs/node` #714753), `zzz` gets the rule and `zzz/foo` does not;
>   - with `refs/heads/dependabot/**/*` as the include (`angular/angular` #9964176), `dependabot/foo` and `dependabot/a/b/c/d/e` both get it and bare `dependabot` does not;
>   - with `refs/heads/copilot/**/*` as the *exclude* (`open-telemetry/opentelemetry-collector` #10457348), `copilot/foo` and `copilot/a/b/c` are excluded and bare `copilot` is not.
> - GitHub's docs agree: "the `*` wildcard does not match directory separators (`/`)" and "you can include any number of slashes after `qa` with `qa/**/*`".

- Rulesets are what Wardyn can *read back* and therefore the only form it verifies.
- Classic branch protection ("restrict who can push") also bounds a token, but it is a different API and does **not** appear in the rules endpoint below.
- Measured: repos with heavily protected default branches return `[]` there.
- A repo protected that way is genuinely protected and will still be graded "unconfined" by the check.

> [!WARNING]
> `target: "branch"` bounds **branches only**.
>
> - The target enum is `branch|tag|push`, so this ruleset leaves `refs/tags/*` open: a leaked `contents:write` token can still create, move or delete any tag.
> - Wardyn's own receive-pack parser refuses tags, but the ruleset exists precisely for the case where that parser is bypassed.
> - Add a second `target: "tag"` ruleset if tags matter to you; Wardyn does not verify one.

Create it (needs **admin on the repo** — Wardyn never has that, which is why this is an operator step and not something the control plane can do for you):

```sh
OWNER=acme REPO=widgets

# bypass actor: a User id (gh api /users/<login> --jq .id) or a Team id
# (gh api /orgs/$OWNER/teams/<slug> --jq .id). See the note below on roles.
HUMAN_ID=$(gh api /users/your-login --jq .id)

jq -n --argjson human "$HUMAN_ID" '{
  name: "wardyn-agent-ref-confinement",
  target: "branch",
  enforcement: "active",
  conditions: { ref_name: { include: ["~ALL"], exclude: ["refs/heads/wardyn/**/*"] } },
  rules: [
    { type: "creation" },
    { type: "update", parameters: { update_allows_fetch_and_merge: false } },
    { type: "deletion" },
    { type: "non_fast_forward" }
  ],
  bypass_actors: [
    { actor_id: $human, actor_type: "User", bypass_mode: "always" }
  ]
}' | gh api --method POST "/repos/$OWNER/$REPO/rulesets" --input -
```

- Field names, enum values and which fields are required are as published in GitHub's OpenAPI description (`github/rest-api-description`, `descriptions/api.github.com/api.github.com.json`):
  - `name` and `enforcement` are the only required properties;
  - `target` ∈ `branch|tag|push`; `enforcement` ∈ `disabled|active|evaluate`;
  - `ref_name.include` accepts `~ALL` (all branches) and `~DEFAULT_BRANCH`;
  - `bypass_actors[].actor_type` ∈ `Integration|OrganizationAdmin|RepositoryRole|Team|DeployKey|User` with `bypass_mode` ∈ `always|pull_request|exempt`, and `actor_id` is required for `Integration`, `RepositoryRole`, `Team` and `User`.
- **On `RepositoryRole`.** Bypassing by role ("everyone with write") is a supported `actor_type`, but it needs a numeric `actor_id` and **GitHub's published schema does not document what the numbers are**.
- So this recipe uses a `User`/`Team` id you can resolve with a command.
- If you want the role form, create one ruleset in the web UI with the bypass you want and read the number back: `gh api /repos/$OWNER/$REPO/rulesets/<id> --jq .bypass_actors`.

> [!WARNING]
> **What it costs.** Only listed bypass actors can create, update, delete or force-push any branch outside `refs/heads/wardyn/**/*` — including the default branch, including you, including CI.
>
> - Grant bypass to the humans and automation that need it *before* you set `enforcement: "active"`, or use `"evaluate"` first (GitHub Enterprise only) to see what would break.
> - The Wardyn App is deliberately **not** a bypass actor; that is the entire point.

**Verify it took on your own repo** — the same reads Wardyn makes, and the same reason for each.

- Three names outside the namespace are sampled, at one, two and three components.
- At each, `creation`, `update` and `deletion` must all appear (each is a write: without `deletion` a leaked token still runs `git push --delete origin main`); inside it, `creation` and `update` must not (or the ruleset would refuse the run's own pushes).
- Then each ruleset behind those rules, at any sample, must report that you cannot bypass it.
- The branch does not have to exist — GitHub answers for the name — so these create nothing:

```sh
gh api "/repos/$OWNER/$REPO/rules/branches/probe-wardyn-ref-confinement" --jq '[.[].type]'
gh api "/repos/$OWNER/$REPO/rules/branches/probe-wardyn-ref-confinement/nested" --jq '[.[].type]'
gh api "/repos/$OWNER/$REPO/rules/branches/probe-wardyn-ref-confinement/nested/probe" --jq '[.[].type]'
# → each a list containing at least "creation", "update" and "deletion"

gh api "/repos/$OWNER/$REPO/rules/branches/wardyn/00000000-0000-0000-0000-000000000000/probe" --jq '[.[].type]'
# → []   ← this is the line that catches a wrong exclude pattern

# for each distinct ruleset_id in the three outside responses:
for b in probe-wardyn-ref-confinement probe-wardyn-ref-confinement/nested probe-wardyn-ref-confinement/nested/probe; do
  gh api "/repos/$OWNER/$REPO/rules/branches/$b" --jq '.[].ruleset_id'
done | sort -u |
  while read -r id; do gh api "/repos/$OWNER/$REPO/rulesets/$id" --jq '.name + " " + (.current_user_can_bypass // "ABSENT")'; done
# → "never" for each. Anything else means that ruleset does not bind you, and
#   ABSENT means it could not be determined — Wardyn treats both as not-confined.
```

- The deeper outside reads catch an include of `refs/heads/*`, which binds no name with a `/` in it, and an exclude of `refs/heads/*/*`, which opens every two-component name.
- The inside read is the one that catches `refs/heads/wardyn/**`: with the wrong pattern it returns the same rule list as the outside reads, because nothing two segments deep was ever excluded.
- GitHub's App-permissions reference lists **both** reads under **Metadata: read** — `GET /repos/{owner}/{repo}/rules/branches/{branch}` and `GET /repos/{owner}/{repo}/rulesets/{ruleset_id}` are both rows in "Repository permissions for Metadata"; the "Administration" rows for that second path are the `PUT`, `DELETE` and `/history` variants, not the plain `GET`.
- Metadata: read is the one permission every GitHub App holds mandatorily, so reading a ruleset back should cost no new permission grant.
- **Unverified against a live installation**: that is the docs' claim, not a measurement, which is why every read failure grades *unknown* instead of *unconfined*.
- The rules endpoint is readable with no authentication at all on a public repo (measured); `current_user_can_bypass`, however, is omitted from an unauthenticated read (also measured).
- Wardyn grades exactly this on the setup checklist (`github_ref_ruleset`), for the first repo the default policy or a stored policy names in a `github_token` grant scope.
- One repo, not all of them; the row says which.
- The row is omitted entirely when no GitHub App is configured or when no policy names a concrete repo.
- Shipped example policies carry `"repos": []` because `eligible_grants` are templates the run fills in.
- So a fresh install makes no outbound call at all.

What the check does and does not settle:

- **Sampled, not proven.** It reads the three outside names above and one inside name. A pattern that leaves some other name open, such as an exclude four components deep, still passes; "confined" means those names are bound, not every name.
- **Bypass is checked**, not assumed away.
  - For every ruleset backing the creation/update/deletion rules, Wardyn reads `current_user_can_bypass` and requires `"never"`; `always`, `pull_requests_only` or `exempt` grade **unconfined**, because a bypassing App writes anywhere despite a perfect rule list.
  - Measured with a plain non-admin user token on 11 rulesets across 7 public repos.
  - The field comes back (`"never"`) even though `bypass_actors` is withheld, which GitHub returns only to a caller with write access to the ruleset (and documents that).
  - **Two things remain unknown** and are not asserted: whether GitHub computes that field meaningfully for a GitHub App *installation* token, and what App permission the ruleset read needs.
  - An *unauthenticated* read omits the field entirely (measured) — so an absent field is treated as unknown, never as a pass.
- **Branches only.** The verified ruleset targets branches, so `refs/tags/*` is not bounded by it, this check does not read tag rulesets, and it does not claim otherwise.
- **Any error grades unknown** — timeout, rate limit, permission refused, a bypass mode that could not be read — never "unconfined".
- **`api.github.com` only**, so this does not cover GitHub Enterprise Server (neither does minting — the broker has no GHES base-URL setting).

- To make it mandatory rather than advisory, set `WARDYN_GITHUB_REQUIRE_REF_RULESET=true` on `wardynd`.
- The broker runs the same verification before every `github_token` mint, for **every** repo in the grant, and refuses the mint if any of them is unconfined *or* cannot be verified.
- It is **off by default** — defaulting it on would break every existing deployment on its next mint, since the ruleset has to be created per repo by hand.
- Turn it on only once the reads above return what they should on every repo you broker: `refs/heads/wardyn/**` instead of `refs/heads/wardyn/**/*` will fail the gate and block every governed push at GitHub as well.

### `git_push_any_branch`: the per-run opt-out

- The branch-namespace confinement two sections up is default-**ON**, and an operator can turn it off for every run on a proxy process at once (`WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS=false`, [`internal/egress/proxy/git_broker.go`](../internal/egress/proxy/git_broker.go)'s `BranchNSEnforced`).
- `git_push_any_branch: true` is the same escape hatch scoped to **one run's policy** instead.
- A sandbox a human drives through an external tool ([SSH-SCRIPTED-ACCESS.md](SSH-SCRIPTED-ACCESS.md)) that checks out and pushes its own branch name.
- That is not the `wardyn/<run-id>/*` one `agent-run` sets up.
- Such a sandbox gets every push refused with no way to tell that tool why.
- Setting the field lets this run's brokered pushes land on any branch the granted token may write.
- **One field, both brokers** since 0.7.2: `git_push_any_branch` opts out the GitHub-App lane ([`internal/egress/proxy/git_broker.go`](../internal/egress/proxy/git_broker.go)) AND the never-resident `git_pat` lane ([`internal/egress/proxy/pat_broker.go`](../internal/egress/proxy/pat_broker.go)), which the never-resident-`git_pat` row's own brokered-cleartext parsing (see `WARDYN_GIT_PAT_BROKER`, [ENV.md](ENV.md)) makes reachable the same way.
- Since 0.8.0 it also opts out the per-person Azure DevOps (Entra) lane, where a ref outside the run's namespace then needs `code_write` instead of being refused outright ([`internal/egress/proxy/ado_gate.go`](../internal/egress/proxy/ado_gate.go)'s `adoRunBranchRule`) and Azure DevOps' own branch policies decide.
- See [AZURE-DEVOPS.md](AZURE-DEVOPS.md#how-pushes-work).
- Setting it on a run's policy also grades **high** in the policy's risk grade (`composer.Grade`): the Policies screen's safety meter shows it, and preflight returns it as `risk_assessment`.
- That is the same weight a read-write host mount or a write-capable GitHub token carries.
- Either switch produces the identical audit posture: a push forwarded with confinement off carries `rule_source: "brokered:git:branch-ns-off"` (`ruleSourceGitNSOff`) instead of the ordinary `"brokered:git"`.
- A reader of the audit stream never has to know which of the two opt-outs was set to see that this run's pushes were not ref-checked.
- On the Azure DevOps REST door a ref move outside the run's branch keeps its `brokered:ado` row and, once forwarded, adds the `brokered:git:branch-ns-off` row beside it.

> [!WARNING]
> **This turns off Wardyn's own check, not the grant's.** The installation token itself is not narrowed by this field — see ["Bound the token itself"](#bound-the-token-itself-a-github-ruleset) above. A repository ruleset is the only thing that binds the token, and it keeps binding it exactly the same with `git_push_any_branch` on or off.
>
> Turning this on without a ruleset means the token can write anywhere the App installation can, same as it always could once a push left the proxy's own parser.

### `first_use_approval` modes

| Value | Behavior |
|---|---|
| `always_deny` | Hard-deny the unknown domain and log it. No approval is ever raised. |
| `deny_with_review` | Raise a pending approval **and** deny the in-flight request. Once approved, a retry passes. The connection is never held; a stalled control plane delays the request by at most 5 s. |
| | While an approval is pending, a retry waits for a rate-limited status check. A request that joins a check already in progress can still see the earlier pending state; retry again after that response. |
| | With the control plane responding, starting a new check waits at most about a quarter second. Waiting and the check share the existing timeout. |
| `wait_for_review` | Raise a pending approval and **hold the connection** until it is decided or the hold deadline passes (`first_use_hold_seconds`, default 30s; at most `max_holds` concurrent holds, default 16). |
| | Approved in time, the same in-flight request completes; on deadline it fails closed (403) with the approval still pending. |


- Empty or unrecognised normalises to `always_deny` at runtime (fail closed), but an unrecognised literal is rejected at write time.
- A run's own `first_use_approval` can be stricter than its unit's, never looser.
  - A run that asks for `wait_for_review` under a unit set to `deny_with_review` is not refused. It runs at `deny_with_review`.
  - The warning reads `first_use_approval raised from "wait_for_review" to operator minimum "deny_with_review"` (`Clamp`, [`internal/composer/clamp.go`](../internal/composer/clamp.go)).
  - Its first request to an unlisted site is denied while the approval is raised, and passes only on a retry after approval.
- `wait_for_review`'s one built-in user today is a workspace's confined record replay ([`docs/TRY-IT.md`](TRY-IT.md) "record a session, rerun it as a governed unit"): `launchRecordRun` sets it for exactly that session, never for a learning (open-egress) one.
- Approving a hold there does more than release the parked connection.
- The decision funnels through the same chokepoint every approval does (`decide`, [`internal/api/approvals.go`](../internal/api/approvals.go)),
  - which — only for an `egress_domain` approval raised during a `workspace record` run — writes a required `egress:<host>` row into that workspace's own requirements contract (`learnVerifyEgress`). Only a security admin, an admin or the workspace's owner sets that row; anyone else's approval holds for that run alone.

> [!WARNING]
> That row is permanent and workspace-wide, and its reach is not the next replay alone.
> EVERY later run attaching the workspace — an ordinary `POST /runs` included — unions required `egress:` rows into its `AllowedDomains` (`applyWorkspaceRequirements`, [`internal/api/runs_create.go`](../internal/api/runs_create.go)).
> A confined replay additionally folds them into its setup allowlist (`confinedEgressDomains`), so neither holds on that host again.
>
> A hold approved during any other kind of run widens only its own run and writes nothing durable.

- Both write-backs land on the workspace's own overlay row, never a shared source: a source can be attached to many workspaces (see [OPERATIONS.md](OPERATIONS.md) → "Workspaces: three tiers").
- Approving a host for one aggregate must not leak the approval into every other workspace attaching the same repo.
- The SAME destination is where **Promote to approved egress** now writes too (`handlePromoteRecordEgress`, [`internal/api/record.go`](../internal/api/record.go)).
- It is an operator reviewing an OPEN recording's observed-and-allowed hosts and promoting some or all of them, outside any approval flow.
- The legacy `approved_egress` list is not read-only.
- The hold-approval write-back and Promote no longer write here.
- Both now land on the requirements contract instead, one destination for what used to be two.
- But the record pane's own per-host **Approve** button, on a blocked or pending-approval host under "Off-policy attempts caught," still calls `PUT /workspaces/{id}/approved-egress` (`handleSetApprovedEgress`, [`internal/api/workspaces_egress.go`](../internal/api/workspaces_egress.go)) directly and appends the new host.
- That is a live write path this migration left untouched.
- Whatever `approved_egress` already holds, from that button or from before this migration, is still unioned into a confined replay's allowlist.
- An `egress:<host>` requirement row is kept safe by who may write it (the write-side authorization) and by its provenance (only `operator_set` rows are auto-added at launch), not by a clamp at fold time. With [`WARDYN_REQUIRE_OPERATOR_SET_EGRESS`](ENV.md#wardyn_require_operator_set_egress) set to `false`, the operator has chosen to drop the provenance gate, and no fold-time clamp replaces it.

## Your walls

- Your walls are limits you set on every run you start, which only narrow what your organisation allows. They are one private document per signed-in person; no one else reads or edits it, and no admin route reaches it.
- Set them in **Settings** in the console, with `wardyn walls`, or through `/api/v1/me/walls` ([sdk.md](sdk.md#your-walls)). A save applies to runs you start from then on. A deny, a blocked direction or a withheld credential you add also binds a running run at its next revive and credential mint ([How your walls apply](#how-your-walls-apply)).
- The admin token, local mode and a service identity are no person, so they have no walls (`400` `walls_need_person`) and none are applied to their runs.

| Knob | Console | Effect on each run you start |
|---|---|---|
| `allowed_domains` | **Only these sites** | The run reaches only these sites and what its own setup needs: repositories, model and tools. `[]` leaves only the setup. Naming it turns `allow_all_egress` off |
| `denied_domains` | **Never these sites** | Added to the run's deny list, which wins |
| `allow_all_egress` | | `false` only. Turns open egress off |
| `first_use_approval` | **When a site is not listed** | **Block it** (`always_deny`), **Block and ask for review** (`deny_with_review`) or **Hold for review** (`wait_for_review`). The stricter of the run's and yours stands |
| `min_confinement_class` | **Barrier at least** | The run's floor is raised to at least `CC1` (Fence), `CC2` (Wall) or `CC3` (Vault) |
| `desktop` | **Clipboard and files** | `paste_in`, `copy_out`, `upload` and `download` each take `blocked`. A direction you leave out stays as the run has it |
| `withheld_grants` | **Credentials kept out** | The run is not given a grant of that `kind`, or of that `kind` and `scope` |
| `azure_devops_capabilities` | | The run keeps only capabilities in both your list and its policy's list, or the provider's default profile where the policy names none. Nothing in common refuses the run (`403` `governance_overlay_unsatisfiable`) |
| `github_capabilities` | | The same for GitHub: the GitHub CLI keeps only your listed capabilities. Without `code_write` (yours or the policy's), git pushes to github.com are refused (`403` `brokered:git:push-capability`) and GitHub tokens are read-only; `azure_devops_capabilities` does the same for Azure DevOps `git_pat` pushes. |
| `tool_rules` | | Rules added to the run's: `hold`, `approve_each` or `deny` a tool, or `*` (`hold` or `deny` only) for every tool your walls don't name, the policy's included. A rule never loosens one the run already has, and `allow` is refused |
| `push_rules.deny_paths` | | Paths added to the run's push deny list. Only more is refused; a path the run already denies stays denied |
| `push_rules.deny_all` | | `true` only. Refuses every push the run makes |
| `recording` | | A floor: the run is recorded at least at `terminal` or `screen_actions`. It never lowers the run's level or your organisation's default; `off` is no floor and is refused |
| `auto_stop_after_sec` | | A cap on the idle seconds before the sandbox is stopped. The shorter of the run's and yours stands; above zero, because zero or less means never stop |

- With the git PAT broker off (WARDYN_GIT_PAT_BROKER=off), Azure DevOps git_pat pushes aren't stopped by the capability lists.
- A knob you leave out is no limit. Every value only narrows: `allow_all_egress: true` and a direction set to anything but `blocked` are refused as `400` `walls_invalid`, naming the path.
- A site is a DNS name or a `*.` wildcard, never an IP address, a port or a URL. A list holds at most 64 entries and `withheld_grants` at most 16.
- A capability list names at least one grantable capability (an empty `[]` is refused), and never adds one.
- Where the run's policy names no list, your list narrows the provider's default: Azure DevOps at dispatch, the GitHub CLI's capabilities at create. Walls that cannot be read then refuse the run `credential_withheld_unread`.
- An approved request for an Azure DevOps capability is not checked against your list.
- `tool_rules` holds at most 32 rules, one per tool, and `push_rules.deny_paths` at most 64 paths in the policy's own pattern language.
- `azure_devops_capabilities`, `github_capabilities`, `tool_rules`, `push_rules` and `auto_stop_after_sec` apply when the run is created and are recorded in the run's policy like any other knob; they are not applied again at dispatch. Two are met at dispatch: an Azure DevOps list over the default profile, and the `recording` floor when the policy names no level.
- In the console, choosing **Only these sites** also selects **Block it** for unlisted sites.

### How your walls apply

1. At create, on every base policy, the walls meet the run's policy just inside the Wardyn boundary's step. A super admin's own run is bound too.
2. A host or credential they cut is dropped with the warning `your walls narrowed <knob>`. The run's policy record names the layer `personal` for each knob they decided, and the run's **Policy** tab heads those changes **Your walls**.
3. At dispatch, at revive and at the credential mint door, your denies, your blocked directions and your withheld credentials are applied again. Your site list is not, so a host the run's own setup adds stays reachable.
   - Loosening your walls after a run starts frees nothing for it. A deny, a blocked direction or a withheld credential added later binds it.
4. An egress approval for a host your `denied_domains` cover is refused for every approver, `403` `personal_walls_host`: "Your walls block {host}. Change them in Settings." to you, and "{owner}'s walls block {host} for this run." to anyone else. A host outside your list follows your **When a site is not listed** choice.
5. A mint of a credential you keep out is refused `403` `credential_withheld`.
6. If your walls cannot be read, a create is refused `500`, the run is sealed to no egress and no credential, a mint is `503` `credential_withheld_unread` and an approval is `500`. Where your list meets a provider default, the create is `503` `credential_withheld_unread` too. A run is never started without them.

- Unit and boundary locks do not apply to your walls, and your walls do not change unit limits or door switches. They have no GPU knob.
- To narrow one run only, set `overrides.egress.allow_all_egress: false` beside `overrides.hosts.add_allowed` ([NEW-RUN.md](NEW-RUN.md#step-5-tools-and-access), [sdk.md](sdk.md#narrowing-one-run)).

### Walls for a runner

- A registered runner can have walls of its own, which bind every run placed on it. They only narrow, like your walls, and take five of the same knobs:
  - `denied_domains`: sites no run on the runner may reach;
  - `desktop`: desktop directions blocked;
  - `withheld_grants`: credentials no run on the runner is given;
  - `push_rules.deny_all`: every push refused;
  - `recording`: a floor for the recording level.
- A write that names any other walls knob is refused `422` `runner_walls_unenforced`, naming it. A wider value is refused `400` `walls_invalid`.
- Who writes them, and where:
  - a person's runner: its owner, in the User view's Settings under **My runner**, or through `/api/v1/me/runners/{id}/walls`. Anyone else gets `404`;
  - an organisation's runner: an admin or a security admin, in the Admin view's **Runners**, or through `/api/v1/runners/{id}/walls`. That route refuses a person's runner with the same `404`.
- A write names the version it replaces, and a stale one is refused `409` `runner_walls_conflict`. Writes and deletes are audited as `runner.walls.set` and `runner.walls.delete`, with the knob names only, never the lists.
- At dispatch, at revive and at the credential mint door they are applied after the run owner's walls and before the run's wall preset. Dispatch also raises the recording level to their floor.
- An egress approval for a host they deny is refused for every approver, `403` `runner_walls_host`.
- If they cannot be read, the run is sealed to no egress and no credential, dispatch is refused, a mint is `503` and an approval is `500`.
- Walls for a runner bind runs on a registered runner; a run on a remote-hosted pool runner has none.
- A queued run takes the walls of the runner it starts on, which may not be the one it was queued for.

## Wall presets

- A wall preset is a named set of walls, in the same knobs as [Your walls](#your-walls), that you pick for one run. It only narrows, like your walls.
- Four are built in: `open` (narrows nothing), `read-only` (keeps the read capabilities and refuses every push), `sealed` (read-only, plus only the sites the run's setup needs and no desktop transfers) and `no-network` (no network). You can keep your own, a group's template managers can keep one for the group, and an organisation administrator can keep one for everyone.
- `network: none` is `wall_preset: no-network`, which is `sealed` with no network at all:
  - A run that would need a host is refused `422` `no_network_needs_egress`, at create, Review and the preview alike, naming each source. A harness whose model is reached over the network is refused.
  - The one exception is the model provider's choice. At create and Review, these refusals come first, in this order (the preview makes the same ones, but leaves an unnamed choice open):
    - `model_provider` is not a provider id (`400`), or is set on a run that calls no model (`400`).
    - The deployment's model providers cannot be read (`503`).
    - `model_provider` names one and the deployment has none (`422`).
    - Two attached workspaces pin different providers (`422` `workspace_pin_conflict`).
    - The provider named or pinned is missing, turned off or not available to the harness, or a default is turned off (`422`). A pin you are not granted is `403`.
    - More than one provider serves the harness, and none is named or the default (`422`).
    - None is granted to you (`403`).
    - The policy grants an `env_secret` that sets a model credential variable (`422`).
    - Each other harness is judged the same way. Then an AWS sign-in on a harness that does not start the run is refused (`422` `request_field_unavailable`), and so are two harnesses whose providers share a host (`422` `harness_providers_conflict`).
  - The preview leaves that choice open and answers `no_network_needs_egress`. Your model sign-in is never read before `no_network_needs_egress`.
  - A repository to clone is a source, a brokered GitHub one too. The policy's git grants are one only with a repository, and a component only when it needs a host.
  - The proxy refuses every request (`policy:no-network`) but still reaches the control plane, the seal empties the allowlist, and every approval is refused.
  - The run uses no upstream proxy. None is resolved from your site settings, and a proxy of this release drops a runner's own `--upstream-proxy`, so the audit has no `builtin:upstream-proxy` allow. Its `run.upstream_proxy.resolve` row says `in_effect` `false`, reason `no-network`.
- Start a run with one using `wardyn run --wall-preset <name|id>`, which also goes with `--file`. A name is looked up across the audiences open to you. A name in more than one is refused with the audiences listed: use its id.
- Manage them with `wardyn walls presets`:

| Command | Does |
|---|---|
| `wardyn walls presets` | Lists the presets open to you: name, audience, version and the knobs each narrows |
| `wardyn walls presets show <name\|id>` | Prints the walls as the YAML `set` reads |
| `wardyn walls presets set <name> -f FILE [--group G \| --org] [--description D]` | Creates the preset, or replaces the one of that name in that audience. A replace sends the version it read, so a save made since is refused and you run it again |
| `wardyn walls presets delete <name\|id> [--mine \| --group G \| --org]` | Deletes a preset you may change. Runs already launched with it keep it |

- The file is the one `wardyn walls set` reads, and `push_rules.deny_all: true` is read like any other knob. A preset that names no limit is refused (`422` `wall_preset_invalid`).

## Agent rules

- Agent rules are an organisation's limits for one agent harness (`claude-code`, `codex-cli` or any catalogue harness). They are the same narrow-only walls a person sets for themselves ([Your walls](#your-walls)), plus an optional requirement on the harness's own sandbox and approvals.
- Every run that includes the harness is narrowed by them, the same way a person's walls narrow it: they only ever remove what the run could do. A super admin's own run is bound too.
- They bind the whole sandbox, wherever it is placed: the server's Docker, an organisation cluster runner or a person's own laptop. A sandbox's network cannot tell which process sent a request, so anyone sharing the desktop with the agent is bound too.
- A run launched without the harness ("Your own tools") is not bound. That is the one-click sandbox without the agent.
- The run's effective policy names the layer: each value the rules decided has the provenance layer `agent_rules`, named by the harness id, and the `run.create` row's `policy_source.agent_rules` lists what each harness's rules narrowed.

| Knob | Effect on each run that includes the harness |
|---|---|
| `allowed_domains`, `denied_domains` | The run reaches only the listed sites, and never the denied ones. The agent's model host and the run's own setup stay reachable under an allowlist, as for your walls |
| `allow_all_egress` | `false` only. Turns open egress off |
| `first_use_approval`, `min_confinement_class` | The stricter of the run's and the rule's stands |
| `desktop` | Each named direction is blocked |
| `withheld_grants` | The run is not given a grant of that `kind`, or of that `kind` and `scope` |
| `tool_rules`, `push_rules` | Added to the run's: a hold or deny for a tool, paths added to the push deny list, or every push refused |
| `recording` | A floor: the run is recorded at least at that level, read at dispatch |
| `auto_stop_after_sec` | A cap on the idle seconds before the sandbox stops. The shorter stands |
| `inner_walls` | The harness's own walls: see below |

- `github_capabilities` and `azure_devops_capabilities` are refused (`422` `agent_rules_invalid`) for now, because Wardyn would not enforce them on every run. Use `push_rules`, `withheld_grants` or a restriction.
- Every value only narrows. `allow_all_egress: true`, an `inner_walls` sandbox of `off` or approvals of `none`, and rules that name nothing are refused as `agent_rules_invalid`. A harness the catalogue does not have is `agent_rules_harness_unknown`.
- `inner_walls` sets `sandbox_mode` (`workspace-write` or `read-only`) and `approvals` (`harness` or `wardyn`) for the agent's own walls.
  - The stricter sandbox mode wins over the policy's. Approvals must match the policy's when both set them, or the run is refused `agent_rules_conflict`.
  - An inner-walls rule binds every catalogue agent in the run.
  - A rule looser than the agent's lane refuses the run: `approvals: harness` on a hold-lane run, or `sandbox_mode: workspace-write` on a read-only launch. It never launches the agent looser.
- Rules that cannot be read refuse the run, and a stored rule the walls rules now refuse refuses it too (`agent_rules_invalid`). At a credential mint, rules that cannot be read answer a retryable `503`.

**When a change reaches a run.**

- Denies, blocked desktop directions, withheld credentials and a refusal of every push reach a running run at its next dispatch or revive.
- The recording floor is read when a run is dispatched, so it also reaches a run that is still queued or starting. Once a run is recorded its level does not change.
- Tool rules, `push_rules.deny_paths`, `auto_stop_after_sec`, `first_use_approval`, `min_confinement_class`, `inner_walls` and the allowlist reach only runs created after the change.
- A queued run is resolved again when it starts, from its stored request, with the rules in force then. A change made while it waited binds it, and a rule it can no longer meet ends the start with the refusal.

**Runs the rules bind.**

- A workspace record or verify session runs the agent, so the rules for `claude-code` narrow its policy as they narrow a run's. A rule it cannot meet refuses the launch before it is claimed:
  - `422` `agent_rules_conflict` for a confinement floor the runner cannot give, or inner walls the session cannot launch with.
  - `422` `agent_rules_invalid` for a stored rule that no longer passes.
  - `403` `governance_overlay_unsatisfiable` when a rule's allowlist has nothing in common with the confined session's.
- A harness login is a run of the vendor CLI. The rules for that agent bind it through the seal, the recording floor and the mint only: no create step narrows its allowlist or tool rules.
- A source scan and a workspace step that is not an interactive session start no agent. They carry the step's default agent name but are not bound, so a withheld credential cannot fail their clone.

**Routes**, on the security tier (`admin` or `security_admin`). Writes and deletes are audited and covered by strict audit; `GET /agent-rules` is not audited:

- `GET /agent-rules` lists the rules, sorted by harness.
- `PUT /agent-rules/{harness}` writes them. The body is `spec`, `inner_walls` and `version`: `0` creates, any other value must be the stored version, or the write is `409` `agent_rules_version_conflict`.
- `DELETE /agent-rules/{harness}?version=<n>` removes them at that version.

With `WARDYN_GOVERNANCE_SECOND_HUMAN` on, every PUT and DELETE is held for a second security admin (`202` `pending_change`). The break-glass admin token writes directly and leaves an `admin_token_break_glass` audit row, as for every other held governance write.

## `deny_kept_machines`

`deny_kept_machines` is a limit on a governance profile, not a field of a run's policy. When it is `true`, the profile's people cannot keep a macOS VM between runs ([macOS VMs](operations/macos-vms.md#keeping-the-machine)).

| Part | Behaviour |
|---|---|
| Default | `false` or absent. The site switch `macos_vm.allow_kept_machines`, which is off by default, decides. A profile that sets nothing changes nothing |
| Where | A governance profile's limits (Governance, the profile editor), or a restriction or overlay that carries limits. It only turns on |
| Composition | Any layer that sets it `true` wins; no layer turns it off |
| Effect | A run create with `machine.keep` or `machine.resume` is refused `403` `governance_unit`, target `runs.kept_machine`, with an `authz.denied` row naming the knob `deny_kept_machines` |
| The list | `GET /me/machines` answers `allowed: false` with `reason` `governance_unit` |
| Not affected | A machine already kept stays listed, and its owner can still delete it |

## `deny_scheduled_runs`

`deny_scheduled_runs` is a limit on a governance profile, not a field of a run's policy. When it is `true`, the profile's people cannot give a run a start time ([scheduled runs](operations/runner-pools.md)).

| Part | Behaviour |
|---|---|
| Default | `false` or absent. [`WARDYN_SCHEDULED_RUNS`](ENV.md#wardyn_scheduled_runs) stays the master switch: unset, nobody can schedule. A profile that sets nothing changes nothing |
| Where | A profile's limits, or a restriction or overlay that carries limits. It only turns on |
| Composition | Any layer that sets it `true` wins. To let only team X schedule, deny it on each other top-level unit |
| Effect | A create or Review with `start_at` is refused `403` `scheduled_runs_denied`, target `runs.schedule`, with an `authz.denied` row naming the knob. A run booked earlier ends `FAILED` `scheduled_runs_denied` at its start time |
| Not affected | A run with no start time, and operators |

## `confinement_floors`

`confinement_floors` is a limit on a governance profile, not a field of a run's policy. It raises a run's minimum confinement class by what the run does:

- `own_image`: the run uses an image its launcher chose: `image`, an attached workspace's base image, a policy-carried workspace's image, `devcontainer_repo`, or a workspace built from its repository's own devcontainer. It counts a workspace that builds its repository's devcontainer even when no image builder is configured and the run uses the convention image.
- `self_defined_component`: the run carries a component its launcher defined.
- `data_out_open`: the run's `data_out` is `allowed` or unset.
- `strongest_offered`: `true` makes every run under the profile take the strongest class its placement offers at or above its minimum that its pool allows (CC3 for a virtual machine run, where the pool allows CC3).
  - An organisation default barrier and a requested class below it are raised to it, never refused, and `run.create` names `strongest_offered` in `confinement_raised_by`.
  - An interactive run is never raised onto a class whose runtime has no shell.
  - The raise reads the runners the run could be placed on now. Where some have room, only those count. Where none has room, the full ones count and the run waits in the pool's queue. In a pool that caps its concurrent runs, every online runner counts, full or not. An offline or draining runner never counts.
  - A composed profile keeps `true` when either side sets it.

Each is `CC1`, `CC2` or `CC3`, or absent; an absent trait raises nothing. A run that has several traits takes the strongest class. A requested `confinement_class` below the raised floor is refused (422 `confinement_class_conflict`).

A virtual machine run's own kernel boundary meets a `CC2` or `CC3` floor or request that the runner's container runtimes cannot, and the run is recorded `CC3`.

- The runner is still asked to accept the run at the strongest class it offers. That class routes the run and does not set the VM's isolation.
- On a Docker runner, a Linux or Windows VM's QEMU runs in a container on the daemon's default runtime, hardened. On Kubernetes, a VM is a pod on the CC3 RuntimeClass. A macOS VM's monitor is a helper process on the Mac, with no container.
- `ignore_vm_boundary: true` turns this off: a VM run is held to its runner's container classes, and a floor they cannot meet refuses it (422 `confinement_class_unsupported`, or `placement_capability` in a pool). Give the runner a CC3 runtime, or remove the setting.
- `WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY=true` does the same for every run of the deployment, runs no profile governs included ([boundary.md](operations/boundary.md)).

A server older than 0.11.2 ignores `strongest_offered` and `ignore_vm_boundary` in a stored profile, so after a downgrade its runs take the classes they took before. A profile saved on such a server loses both; set them again after upgrading back.

A composed profile takes the higher class per trait, and keeps `ignore_vm_boundary` when either side sets it. An overlay floor below its base's is refused. A restriction does not carry it. Set it with `POST /governance/units` or `PUT /governance/units/{id}` (`limits.confinement_floors`, or `overlay_limits.confinement_floors` on a composed profile), or with `wardyn governance set`; the console shows it in no editor.

The floors bind the runs of whoever the profile governs. An admin's runs are bound only when they are governed ([`WARDYN_GOVERN_ADMIN_RUNS`](ENV.md)); the admin token and local mode resolve no profile, so no floor binds them.

A floor set or raised later does not reach a run that has started: a revived run keeps the class it was created with. A run still waiting in a queue, or booked for later, is checked again when it starts, against the floors as they then stand, and does not start below them.

A run Wardyn starts itself (a harness sign-in capture, a source scan, a workspace step) is not bound either: it takes the strongest class its runner offers.

## `deny_components` and `deny_model_providers`

`deny_components` and `deny_model_providers` are limits on a governance profile, not fields of a run's policy. Each is a list of ids a run under the profile may not use: stored component ids, and model provider uids.

| Part | Behaviour |
|---|---|
| Default | Empty, so nothing is denied. Upgrading changes no run, and a profile that sets neither refuses nothing |
| Entries | A canonical lower-case id, listed once, at most 200 per list. A name or a mistyped id is a `400` at write, so a typo cannot leave a wall that denies nothing |
| Composition | The union: a unit's list is its parents' and its own, so deny wins and a child cannot lift a parent's entry |
| Changes | Adding an id is a narrowing and applies at once. Removing one is a widening and is held like any other |
| Effect | A create, Review or preview that attaches a listed component is refused `403` `component_denied` (target `runs.component`). One that would use a listed provider is refused `403` `model_provider_denied` (`runs.model_provider`) |
| Audit | Each refusal writes an `authz.denied` row naming the knob |
| Queued run | Checked again when it starts: it ends `FAILED` with the same reason |
| Revive | A revive of a run that holds a listed component or provider, whether listed on the profile or a restriction, is refused with the same reasons |
| Operators | Not exempt: a hard wall. An admin whose runs are governed (`WARDYN_GOVERN_ADMIN_RUNS`) meets their profile's lists; the admin token and local mode resolve no profile, so they have none |
| Not covered | Inline and built-in components carry no id and are never named; `local_self_defined_components` governs inline ones. A run already running is not stopped by a new entry |

## `autonomy_rubric.self_defined_component`

`self_defined_component` is the tenth field of a profile's `limits.autonomy_rubric`: an autonomy level that caps a run carrying a component its launcher defined ([custom components](operations/custom-components.md)).

| Part | Behaviour |
|---|---|
| Default | Absent. It caps nothing |
| Composition | Like the other nine fields: the lower level wins |
| With the site cap | `components.autonomy_cap` still applies and the lower of the two decides, so a profile can tighten below it and never loosen it |
| Effect | The same rungs and refusals as the other fields. `bound_by` names `self_defined_component`, the site cap stays `custom_component`, and a tie names both. `posture.custom_component` is `true` on such a run |

## `required_image_signers`

`required_image_signers` is a limit on a governance profile, not a field of a run's policy. It names image signers that every image a profile's people name must also pass ([image signature checks](operations/image-signature-checks.md)).

| Part | Behaviour |
|---|---|
| Default | Absent or empty. The site setting `images.admission` alone decides |
| Names | Site signers from `images.admission.signers`, or `wardyn-release`. Any other name is refused `400` when the profile is saved |
| Site mode | Held even while the site mode is `off` or `audit`: the named signers are enforced for this profile's people. A profile can only tighten |
| Composition | The union of the layers' names. A layer cannot remove a name another layer sets |
| Effect | An image a named signer does not cover is refused `403` `image_admission_no_policy`, naming the profile requirement |
| Signer removed later | The profile's people fail closed with `image_admission_no_policy`, naming the missing signer |
| Not affected | Ungoverned operators (break-glass). A governed admin ([`WARDYN_GOVERN_ADMIN_RUNS`](ENV.md)) follows the requirements that apply to them. A profile never names keys, identities or roots |

## Approval decision scopes

- An approve/deny decision on an `egress_domain` approval carries a **scope** — how far that one decision reaches.
- It travels as `decision_scope` (plus `decision_expires_at` for `until`) in the body of `POST /approvals/{id}/approve` and `/deny`, and it is **orthogonal to `first_use_approval` above**.
- `first_use_approval` decides *whether* an unknown host gets escalated to a human at all; scope decides *how far the human's answer reaches* once given.
- Omit the field and you get `run` — today's original behavior, unchanged.
- Only an `egress_domain` approval may carry any scope. A `credential` approval may carry `run`, the per-run credential lease ([member runs](operations/member-runs.md#decision-scopes-the-clamp-and-the-first-run)); without it, it mints exactly once by construction. A `tool_call` is bounded by the composer clamp.
- Any other scope is refused at write time (`decide()`, [`internal/api/approvals.go`](../internal/api/approvals.go)). Some requests set their own: an MCP call, a kubectl change, an exact request (`approve_each`) and a download take only `once`, and an Azure DevOps access request `once` or `run`. A host request takes `run`, and also `once` when its row carries `accepts_once` ([host rule hold](#a-host-rule-hold-effect-hold)).
- [Delegation](operations/delegation.md) puts each scope in a tier of consent: `always` is standing, `run` and `until` last a session, and `once` is one-time. It also says who may give each and when a running run loses it.
- A person accepted as a helper in a run decides none of its holds raised from their request on, whatever the kind and even once help has ended (`support_helper_decision`). They are never the second human on a hold raised earlier.

| Scope | Reaches | Where it lives |
|---|---|---|
| `once` | One connection. The next attempt re-raises; an HTTPS connection that got nothing back gives it back once (below). | The proxy's per-host cache, consumed on first use. |
| `run` | The rest of this run — **the default**, and the only scope that existed before this table did. | Same cache, held for the run's lifetime. |
| | **Caveat:** during a `workspace record` session an `egress_domain` approve at this scope ALSO writes a permanent, workspace-wide required `egress:<host>` row that widens every future run of the workspace (see `wait_for_review` above). | |
| `until` | This run, up to `decision_expires_at` — whichever comes first. | Same cache, plus the timestamp. |
| `always` | Every future run of the target workspace, not just this one. | `workspaces.approved_egress` (allow) / `denied_egress` (deny). |


> [!IMPORTANT]
> **Every scope in that table is HOST-wide — on every port.**
>
> - The approval a human is shown carries a bare host and nothing else:
>   - `egressScope` in [`internal/egress/proxy/approvals.go`](../internal/egress/proxy/approvals.go) has a `host`, a `mode` and `hold_seconds` (the wait the proxy resolved), no port;
>   - the proxy's first-use cache is keyed on that same bare host;
>   - and the durable `always` write goes through `hostrules.ValidApprovedHost`, which refuses a port by construction.
> - So an approval raised by a CONNECT to `example.org:443` also releases `example.org:22`, `:5432` and every other port for whatever reach the scope names.
> - This happens with **no further approval raised**, and, on `always`, permanently for every future run of the workspace.
> - This is the same "every port, not just 443" reading the deny paragraph above states, applied to allows: read the scope column as *how long*, never as *how narrow*.

> [!IMPORTANT]
> **There is no way to approve one port and refuse another on the same host.**
>
> - `denied_domains` is not that remedy: a bare deny entry is port-blind too, so denying `files.example.org` takes `:443` away with `:22`.
> - What CAN be port-scoped is the ALLOWLIST, which does accept a `host:port` qualifier (`allowed_domains: ["files.example.org:443"]`, `Classify` in [`internal/egress/domainmatch/domainmatch.go`](../internal/egress/domainmatch/domainmatch.go)).
> - But only for a host the policy already names, since an approval-raised host is exactly the case where no allowlist entry exists yet.
> - So the options for a host whose other ports must stay closed are:
>   - allow-list it port-qualified instead of leaving it to first-use approval,
>   - or deny it outright and accept that the deny is host-wide (the proxy returns on a deny before it ever considers an approval).

> [!IMPORTANT]
> **The port rule closes the other ports** (`WARDYN_EGRESS_PORT_RULE`, [docs/ENV.md](ENV.md#wardyn_egress_port_rule); [`internal/egress/proxy/port_rule.go`](../internal/egress/proxy/port_rule.go)).
>
> - With it on, a bare host, a wildcard, `allow_all_egress` and every approval scope above reach ports 80 and 443 only.
> - Another port needs an allowlist entry that names it (`db.example.org:5432`); that entry opens that port and no other.
> - A refused request is `403` with `rule_source` `policy:port`, decided after `policy:denied` and before the method check and any first-use approval, so no human is asked about a port an approval could never open.
> - It is **off by default for container runs** (today's every-port behaviour) and `dry_run` marks, without refusing, each allow it would refuse.
> - The proxy turns it **on for every run dispatched as a desktop VM** (`vm` in its config). For such a run, every connection the desktop makes goes through Wardyn's network relay, which hands allowed ones to the proxy and drops the rest.
> - The relay checks the TLS server name only when a connection opens with TLS. On a granted port it carries without that check plain HTTP (except on port 80), a protocol whose server speaks first, and a STARTTLS-style protocol (cleartext first, TLS later).
> - A connection to the run's proxy itself, which the desktop's `HTTPS_PROXY` names, is carried through unchanged and checked as a container's: a `CONNECT` is decided on its host name, and the TLS server name is not checked.

- An unrecognised `decision_scope` is rejected at write time, same as `first_use_approval` above — `Valid()` only accepts empty or one of the four values in the table.
- The one place an unrecognised value can still appear is a proxy reading a decision made by a *newer* control plane.
- There it floors to `once` rather than widening to `run`, which is fail-closed for an **allow**.
- But not uniformly: on a **deny**, `once` is actually the *wider* of the two (`run` stays denied; `once` re-raises).
- So a version-skewed peer costs a re-raise on a cached deny, never a silent widening.

**"One connection" means a different thing on HTTPS and on plain HTTP.**

- On HTTPS, `once` releases one CONNECT tunnel — and a single tunnel can carry many requests before the agent closes it, so one grant can cover far more traffic than "once" suggests.
- To control each request inside a tunnel, name the host in a [`host_rules`](#host_rules--hostruleset) rule. The proxy then opens the TLS and judges every request, and [`effect: approve_each`](#an-exact-request-hold-effect-approve_each) asks a person about one request at a time.
- On plain HTTP the proxy re-evaluates on every request, so a keep-alive connection burns one `once` grant per request there.
- The copy is literally accurate for HTTPS, except that the retry it names comes only in the cases listed below; for HTTP it undersells rather than oversells.
- Either way the grant is spent on the approved verdict itself — after the method check, but ahead of IP vetting and the dial.
- On HTTPS, a CONNECT that got nothing back from the far side gives the grant back once. That covers a failed dial, a configured upstream proxy's refusal of the CONNECT included (`builtin:dial-failed`).
- Or a tunnel whose upstream, after the sandbox's TLS hello, closed or reset with no byte back, or answered in plaintext that the proxy refused and did not relay (`builtin:tunnel-failed`).
- That row then carries the `approval_id`, and its `cause` ends with a note that the once approval was not spent. The next request to the host within 60 seconds uses the same approval. A retry that reaches the proxy before that row is written asks again.
- One approval comes back at most once, and not when another request to the host raised an approval first; one whose raise had already failed without a refusal does not block it. A replaced proxy starts with no approvals cached, so a replace drops it.
- A request still held on the same approval under `wait_for_review` can take it after the 60 seconds. A proxy image from an earlier release always spends it.
- Everything else spends it: a DNS-rebind refusal (`builtin:private-ip`), a name that did not resolve (`builtin:resolve-failed`), a TLS alert, which reaches the sandbox, and a tunnel that relayed any answer.
- So do an upstream that wrote or closed before the sandbox sent anything, and a sandbox that closed first or did not open with TLS.
- So does a CONNECT the proxy refused at the run's tunnel limit (`builtin:tunnel-limit`), whose `503` asks for a retry.
- So does a host the proxy terminates TLS for (one a request rule names, a token-injection host, or an LLM host it injects into or inspects), and every plain HTTP request. A retry then needs a new approval.

**`until` is bounded by the run, and honored against two clocks.**

- The write boundary refuses a `decision_expires_at` more than 30 days out — a decision that outlives every plausible run is an `always` in disguise, so use `always` for one that is genuinely permanent.
- Once accepted, the expiry is enforced twice: the control plane checks it against its own clock at decide time.
- The run's own proxy sidecar independently checks `time.Now().After(expiresAt)` against the sidecar's clock on every use — negligible drift on a same-host deployment, real on a split one.
- When `T` passes, the cached grant resets to *unknown*, not to denied: "until T" means the operator gets asked again, not that the host becomes forbidden from then on.
- Nothing sweeps this server-side; the proxy enforces `T`, and the console derives the "expired" badge client-side from the same timestamp.

**Which hosts a member may decide at all is a separate gate, sitting above scope.**

- Once an admin enforces the `egress_host` capability ([OPERATIONS.md](OPERATIONS.md) → "Capabilities: what one member, or one group, may do"), a member deciding an `egress_domain` approval must hold a grant covering the approval's **own** requested host.
- Never a host the client sent.
- Otherwise the decision is refused with a `403` (`authorizeUserDecision`, [`internal/api/approvals_decision_scope.go`](../internal/api/approvals_decision_scope.go)).
- It is checked after the approval's kind and the run's ownership are both proven, so it discloses nothing the member didn't already know, and before any of the scope rules here run.
- Admins, the admin token, and local mode are exempt, and with the kind unenforced nothing changes at all.
- The same grants bound which hosts survive on that member's own `inline_policy` allowlist, so the decide side and the launch side cannot disagree about a host.

**`always` persists to the workspace and is operator-only — checked before the run is even confirmed to reference a workspace at all.**

- A member who owns the run may still pick `once`, `run`, or `until`, but is refused `always` outright (a `403`) regardless of ownership, and regardless of whether the run resolves to a workspace.
- Of the `always`-specific checks, authorization runs before validation, on purpose, so a member's reply depends only on who is asking, never on what the run happens to reference.
- For an operator, past that gate, `always` writes the approved host onto `workspaces.approved_egress`, or the denied host onto `workspaces.denied_egress`.
- These are the same two lists `PUT /workspaces/{id}/approved-egress` and `PUT /workspaces/{id}/denied-egress` maintain — so every future run against that workspace inherits the decision without re-raising it.
- The target is the run's **primary** resolved workspace (its first referenced workspace, mounts resolved before repos) — there is no picker.
- Only then, for an operator, does a run that resolves to no workspace at all get refused: a 400, `always needs a workspace: this run references no onboarded workspace`.
- See [OPERATIONS.md](OPERATIONS.md) for the operator-only gate and how to undo an `always` decision.

**Deny beats allow when a host ends up on both lists — same rule as everywhere else in this doc.**

- A fresh `always` decision removes the host from the *opposite* list as part of the same write, so re-deciding a host (`approve · always` then later `deny · always`, or vice versa) never leaves it on both.
- But `approved-egress` and `denied-egress` are also two independent full-replace PUTs with no cross-list guard between them, so an operator can still hand-place the same host on both by editing each list directly.
- If that happens, the proxy's own evaluation order — not the egress API — decides it: denied domains are checked, and win, before allowed ones are ever consulted.

### An approval is bound to the policy it was raised under

A policy-bound approval records the assigned run generation or sealed MCP policy; Wardyn checks that stamp at decision. The stamp shows which configuration Wardyn assigned. It is not proof that the proxy enforced it, and not a record of the rules a person saw.

- **What names the policy.** A run's proxy is named by the run's policy generation: a number that rises on every revive and every in-place egress edit, and is never reused. An MCP server's proxy is named by its own sandbox's sealed policy.
- Wardyn reads which proxy is asking from the token it presented, never from the request body.
- **A changed policy refuses the decision.** Approve and deny both answer `409` with reason `approval_policy_changed`: "Wardyn closed this request because it could not verify a current policy match. A later attempt needs a new approval." A person, the admin token and an approval rule are refused alike.
- Wardyn then closes the approval as `CANCELLED` with reason `policy_changed` and writes an `approval.cancel` row when the audit store takes it. The agent's next attempt asks again.
- The database rejects the same decision from any writer, a wardynd from before this release included, with SQLSTATE `WA001`. An older writer's rejected update closes nothing and writes no `approval.cancel` row: the approval stays pending.
- **A stale approval still shows as pending.** `GET /approvals` sets `policy_changed` on it, and the console turns Approve and Deny off.
- The console offers Close on it instead, to a person who could have decided it. Close posts `POST /approvals/{id}/close-stale`, which runs a deny's checks, the four-eyes rule included, and closes the approval as above only while it is still stale. It never denies it. The reason the person types is kept as `comment` on the `approval.cancel` audit row.
- An approval that is current again by then, because a revive or edit was undone, stays pending and the close answers `409` with reason `approval_policy_current`. The console reads the list again and the approval shows its Approve and Deny buttons.
- A server from before this release has no such route and answers `404`. The console then leaves the approval as it is and never sends a deny instead.
- This release's server closes it when an authorised person decides it.
- It also closes it when a current proxy for the same run or MCP server, acting for the same subject, polls, rejoins or retries a credential for it and passes the policy check below.
- **A run's new policy closes its stale approvals.** When the run's proxy confirms the generation a revive or an in-place egress edit started, the server closes every pending approval of that run that the run's proxy raised under an earlier policy.
- Each closes as above. Its one `approval.cancel` row is written just after, in the background. A proxy still holding the request reads the close at its next poll.
- The close waits for that confirmation: a revive or edit undone before it makes those approvals current again.
- It leaves an MCP server's approvals and the three exempt kinds alone. An approval raised before the stamp is closed if a decision would close it and the run's proxy is its subject.
- Nothing sweeps at boot.
- If none of that happens, as for a run whose proxy cannot confirm its policy, the approval may expire, be closed from the console, or be cancelled when the run ends.
- **A proxy Wardyn cannot place raises nothing.** When a proxy has not shown it enforces the run's current policy, its policy-bound raise, rejoin or poll, or a mint that waits on an approval, answers `503` with reason `approval_policy_unknown`. The message reads: "Wardyn could not verify this proxy's policy for the request. No approval was raised. Retry in a moment."
- The tool-call approval deadline goes through the same check. At the deadline the tool gate asks the control plane to expire the approval, which runs the poll's checks first.
- A proxy that fails the policy check gets `503` `approval_policy_unknown`. An authenticated request whose verified subject differs from the approval's gets the approval-not-found answer, `404`. Neither is told the approval's state, and the tool gate treats either as not approved.
- A refusal at the first check leaves the row as it was. The check runs again before the state is answered, and a refusal there withholds the state even if the approval was already expired.
- So an approval decided under an earlier policy is not honoured at its deadline by such a proxy.
- That covers the seconds after a revive, an in-place edit or the first start, until the new proxy confirms its policy, and a proxy a revive has replaced.
- An MCP server's proxy is tested on its own: its sandbox must be ready, on its current token, with one sealed policy.
- A grant that needs no approval mints without this check.
- A host rule hold whose raise gets this `503` is refused, with `policy:host-rule:approval-refused`. A proxy reads a `503` on a poll as still pending, so a request already waiting is not dropped.
- **Three kinds bypass this fence:** `credential_reauth`, `human_takeover` and `file_download`. They carry no stamp and are never refused for a changed policy, though their own rules may still refuse them.
- **A run whose start Wardyn cannot confirm.** A runner or proxy image older than `0.10.0-rc.18` cannot confirm its start, and a run dispatched before starts were recorded has none. For such a run that has only ever had one policy, an approval is stamped with the one policy Wardyn assigned; Wardyn did not confirm the proxy loaded it.
- The console card then reads "Assigned policy generation N". The stamp proves which configuration Wardyn assigned, not what the proxy loaded.
- After a revive the run has a second policy. A raise is stamped only when that current policy's start is confirmed and the proxy's token belongs to it. A current start that is confirmed, with a valid token lineage, passes.
- If the gate cannot confirm the current policy, every bound raise is refused with `503` while the current generation remains unconfirmed. This happens after a revive on a runner or image that cannot confirm starts.
- A start from such a runner or image can stay unconfirmed throughout. The gate is checked on each request, so a later confirmation with a valid token lineage passes. A new run on an upgraded runner or image does not have this limit.

**Three kinds of approval end when the policy changes.** A `git_pat` run lease, a standing Azure DevOps capability approved for the run, and an unspent Azure DevOps `once` stop allowing anything once their stamp is no longer current. Wardyn closes each when it next meets it, since nothing sweeps, and the next use asks again. Other approvals keep the limits under "What the stamp does not cover".

- **A git_pat lease.** A `run`-scope approval of a `git_pat` grant is a lease: the grant mints again under it for the rest of the run, while its stamp is current. A lease whose stamp is no longer current has ended, minted or not. That includes a lease approved before the upgrade, which has no stamp.
- Wardyn closes it as `CANCELLED`, decided by the system, with reason `policy_changed`. Its `approval.cancel` row commits in the same transaction. A copy goes to the SIEM after the commit when one is configured; that delivery is best effort, and only the audit row is assured.
- A mint that meets an ended lease asks once more. A pending replacement, found or newly raised, answers `409` with its id. A current approved row can mint at once. A deny or a cancel keeps its own refusal.
- The proxy's git route and the sandbox's git helper follow a `409` id and keep waiting within the deadline they started with. A plain `503` from the batch cleanup below ends that helper invocation, and the helper is run again.
- If the lease ends a second time under the same retry, the answer is `503` `approval_policy_unknown`.
- Closing a lease stops further mints on it. It does not revoke a `git_pat` value already issued. That value stays valid at the forge until the forge's own expiry, revocation or rotation, and Wardyn's emission window does not limit it. This says nothing of other credential kinds, such as GitHub installation tokens.
- **Stale history.** A grant can hold many stale requests and ended leases. A raise ends them newest first, ahead of the first current, refused or live approval, 64 at a time. Each gets its own `approval.cancel` row.
- When more remain, the raise ends 64, commits, and answers `503` `approval_policy_unknown`: ask again. Each further ask continues. When the last batch ends, normal processing resumes and the raise answers as in the lease bullets above.
- **Azure DevOps capabilities.** A `run` capability, and a `once` capability not yet spent, count only while their stamp is current for the caller's own subject. A request that finds one stale ends it with an `approval.cancel` row that carries the run's policy stamp, committed with the end. It then asks again.
- If the end cannot be recorded, the answer is `503` `approval_policy_unknown` and nothing is honoured. With no policy gate at all, only the capabilities the run was dispatched with stand.
- A `once` capability is spent only past the same check. If another request spent it first, or it is stale, this request is a new attempt.
- **The proxy.** Each live egress edit the proxy takes ends its standing Azure DevOps capabilities. An answer that would otherwise be usable, or an admission rejected for a stale epoch, is refused if an edit came after the ask that produced it.
- That refusal reads "Wardyn refused this Azure DevOps request: the run's policy changed while it was being approved. Retry to ask again under the new policy."
- A control-plane `403`, or a hold that ends in a denial or a timeout, keeps its own refusal, edit or not.
- A request is decided only on its own ask's answer. A sign-in or consent request only waits, and the request then asks again for its own capability. A replacement escalation, raised because the one waited on was spent, is redeemed as itself.
- **A run whose start Wardyn cannot confirm.** The fallback above applies only to a run that has had a single policy generation. There, a lease or capability carries the generation Wardyn assigned, and Wardyn did not confirm that the proxy loaded it. After a later generation with an unconfirmed start, the bound operation is refused.

What the stamp does not cover:

- It names the proxy's policy generation or the MCP server's sandbox policy. It does not name everything in force. Walls and withholding apply at once, with no generation, and are checked again at use.
- An ordinary egress `once` yes (not an Azure DevOps one) decided under one policy and not yet spent can be spent by the same proxy after an in-place edit. That is safe because an edit only adds denies, and the proxy reads the destination's deny again when the approval releases the request ([A host rule hold](#a-host-rule-hold-effect-hold)).
- An `egress_domain` `run` or `until` yes that the same proxy already holds keeps applying after an in-place edit, for the same reason. The proxy's cache revalidates it when it is next used and due, and the control plane returns a decided approval unchanged once the gate and subject checks pass, whatever its stamp.
- An `until` deadline and the current deny rules still apply to it. The edit clears only the proxy's local standing Azure DevOps capability cache.
- An approved credential that is not a `git_pat` run lease, and has not yet minted, can mint once after a revive or an in-place edit. The mint is spent once, and it checks again only the run's live withholding. Nothing else of the new policy is checked then.
- With replicas of two versions running together, or after a break-glass downgrade, a proxy can act on an approval decided under a newer policy than the one it enforces. [High availability](operations/high-availability.md) (B7) gives the cases.
- A proxy reads a `503` during a start as "not yet". A brokered git credential waits the seconds out. A proxy from before this release fails that git operation with `502`, as it fails any refused credential.

### A host rule hold: `effect: hold`

A `host_rules` rule with `effect: hold` makes the proxy hold a matching request until a person decides it.

- The proxy raises a `tool_call` approval for the request's host, method and path. The path is in the normal form host rules match, without its query, and the body is not part of it. The approval's `requested_scope` is `{"host", "method", "path", "call_sha256", "hold_seconds"}`, and `"accepts_once": true` when the proxy can keep a `once` decision.
- The open request waits up to 90 seconds. If nobody decides in time, it is answered with the approval-pending `403` (`X-Wardyn-Egress: approval-pending`), and the approval stays pending. Send the request again once it is approved.
- An approval for the run lets every request with that host, method and path through for the rest of the run, whatever query or body it carries. A decline for the run refuses them all. The answer lives in the run's proxy, so a new proxy asks again.
- An approval decided `once` is spent by one waiting request, or by the next one sent if none waits; any other waiting request asks again. A decline decided `once` refuses every request already waiting on that approval. The next request with that host, method and path asks again.
- On a host a `via_org` route serves, the answer lives in the organisation's engine for the run instead. The call is asked about again once that engine is let go, which happens:
  - when it has had nothing open for 10 minutes;
  - when the run is kept, its runner goes offline, or two reads of the run fail in a row;
  - when the run moves to another runner;
  - when the control plane stops.
- A request a brokered route or an API door sends is held the same way, on the method and path its host receives. A request a lane already held and let through is not asked about again when it is sent.
- The approval names no port or scheme. It covers that host, method and path on any port, over HTTP or HTTPS.
- A hold never outranks a deny. Each request is judged afresh: if any rule set denies it, or names the host and matches nothing, it is refused, approved or not. An approval answers only the hold.
- Every other set must still allow the request. A plain-HTTP request to a host the policy does not allow is refused without asking anyone.
- A request that waited is judged against the run's denies again at these points:
  - a domain's first-use approval, when the approval releases it;
  - a host rule hold, when its approval releases it;
  - a forward a lane already held and let through, at the outbound gate before it is sent;
  - an `approve_each` forward, at the outbound gate again on its second look.
- Some holds are first waited on at that outbound gate itself. They are checked when their approval releases them there.
- A live egress edit that denies the host while the request waits stops it at the next of those points, with `403` and `rule_source` `policy:denied`. A `once` yes the request had claimed stays spent.
- A deny that lands after a request's last check does not stop it. The window runs from that check to the connection.
- This covers host rule holds, `approve_each` holds and a domain's first-use approval, on proxies and engines built with this release. It does not cover the kubectl write, MCP `approve_each`, push, Azure DevOps and credential holds.
- On a run started before this upgrade, a request already waiting for a person when a live egress edit denies its host can still be sent once approved. Sidecar proxies started after the upgrade re-check the deny. Revive or restart older runs if you need that at once.
- With more than one wardynd replica, a request already waiting at the organisation's engine on another replica can still be sent once approved, until that replica sees the edit (normally within seconds).
- On the lanes the run-wide [`allowed_methods`](#allowed_methods) covers, a method it refuses is refused without asking anyone. The git routes `/wardyn/gh/` and `/wardyn/git/` ignore `allowed_methods`, so a held request there is asked about whatever its method.
- It fails closed. If the control plane refuses or cannot take the request for an approval, or the proxy cannot read the answer, the request is not sent.
- At most 16 held requests wait at once, and a retry of a waiting call counts.
- The proxy remembers at most 1024 different calls at once: those waiting or pending, and those approved or declined. A call whose approval expired or was cancelled frees its place once the proxy sees it closed: while a request for it waits, or when the call is sent again. A request past either limit is refused at once (`policy:host-rule:approval-busy`).
- The row records the decision's scope. A unit's deciders rule whose `max_scope` is below `run` refuses `run` (`decision_scope_above_rule`). Any scope the table does not list is `400 decision_scope_invalid_for_kind`.

  | `decision_scope` | Row with `accepts_once` | Row without it |
  |---|---|---|
  | none | `run`; `once` under such a rule | `run` |
  | `"run"` | `run` | `run` |
  | `"once"` | `once` | `400 decision_scope_invalid_for_kind` |

- A proxy from an earlier release sends no `accepts_once`: it reads every approval as one for the run.
- The run's owner or a security operator decides it, as for a kubectl write. A unit's `egress_domain` deciders rule governs it, and an approval rule never decides one.
- `WARDYN_EGRESS_SECOND_HUMAN` or `WARDYN_CAPABILITY_SECOND_HUMAN` makes it four-eyes. Either one is enough, and then someone other than the run's own people decides it.
- The decision rows are `policy:host-rule:approval-wait`, `-approval-denied`, `-approval-closed`, `-approval-refused` and `-approval-busy`. A request an approval lets through also gets an allow row, `policy:host-rule:approval-approved`, naming the approval.

### An exact request hold: `effect: approve_each`

A `host_rules` rule with `effect: approve_each` makes the proxy hold a matching request until a person approves that exact request. A `hold` answers for a host, method and path. `approve_each` answers for one request, once.

- The proxy holds the request at its last step before the send, after every route has rebuilt it. What a person approves is what the host receives.
- Across rule sets, any deny wins, then any `approve_each`, then any `hold`, else allow. An effect the proxy does not know denies. An MCP server's own sandbox policy turns an `approve_each` rule into a deny, as it does a `hold`.
- A proxy or control plane from before this release refuses a policy that holds an `approve_each` rule. Upgrade both before you write one.

What a person approves:

| Bound | How |
|---|---|
| Origin | The scheme (`http` or `https`), the host and the effective port: the one written, else 443 for `https` and 80 for `http`. |
| Request line | The method and the path in normal form. |
| Query | Its size and the SHA-256 of the raw query. An empty query is size 0. |
| Body | Its size and the SHA-256 of the exact bytes sent. No body is the empty body. |
| Content-Type | The SHA-256 of the raw value, at most 1 MiB, and its `type/subtype`, lowercase, as text. A valid media type may carry parameters such as a charset or boundary. Their raw bytes are hashed with the value and never shown. |
| Content-Encoding | The value, when it is a short list of lowercase coding names such as `gzip` or `gzip, br`. |
| Proxy instance | A random id each proxy, and each organisation relay engine, makes when it starts. |

- No other header is bound. The agent can change them between the approval and the send. A request with a path override header is still refused, as under any host rule, and so is one with a method override that names another method than the request line. An override naming the same method is allowed.
- The console card shows the origin, method and path, the query and body sizes with the start of each SHA-256 and a copy button, the media type, the encoding and the proxy instance. It never shows the query or body text.
- The card says: "Wardyn hides the query and body. Approval lets this proxy send at most one matching request. Other headers are outside this approval and may differ."
- **A person approves a request they cannot read: Wardyn guarantees it is this one request, once, not what it says.** A person who needs to know what it says has to get that from the agent's owner and compare the hashes.
- A different query, body, Content-Type value, encoding, scheme, port or proxy instance is another request and asks again, as does the same bytes after a `once` was spent.

How it is decided:

- Approve is `once` only. Send no `decision_scope`, or `"once"`. Any other scope is `400` `decision_scope_invalid_for_kind`: "A request approved by its exact bytes is approved once: send no decision_scope, or "once"".
- The proxy spends an approved request on the one request that claims it, and never keeps it for the run.
- A deny holds for the run on those bytes in that proxy instance. A replaced proxy or another engine can ask again. An approval rule never decides one.
- Who may decide, and the four-eyes switches, are as for [`hold`](#a-host-rule-hold-effect-hold).
- The request waits up to 90 seconds and is then answered with the approval-pending `403`, as a hold is. Send the same request again.
- A request whose bytes change on each try, such as one with a fresh nonce, never matches an earlier approval. A person's yes reaches it only if it comes while that request waits.

At most one delivery:

- An approved request reaches the host at most once. The proxy sends the buffer a person approved, on a connection used for that request alone, with no replay and no HTTP/2 fallback.
- This is not a promise that nothing below the proxy tries again. Go's HTTP/2 library may retry a request whose connection proved unusable before the request began. Nothing reached the host in that case.
- After an error before or after a byte was written, the proxy does not send it again. The approval is spent, and the agent's next attempt asks again.
- An exact request is never sent over HTTP/2 unless the host negotiated it. A TLS host the proxy already knows speaks HTTP/2 without negotiating it is refused before anyone is asked. One the proxy learns of after approval is refused then, nothing is sent and the approval is spent.

Refused before anyone is asked, with `rule_source` `policy:host-rule:exact-refused`:

- a raw query over 1 MiB, or a body over 1 MiB. Each is limited on its own, not the request as a whole. A declared `Content-Length` over the limit is refused before the body is read;
- a raw Content-Type over 1 MiB, one that is repeated or empty, or one that is not a valid `type/subtype` media type;
- a Content-Encoding that is repeated, empty, over 64 bytes or not a short list of lowercase coding names;
- a trailer;
- a body that cannot be read;
- a TLS host the proxy already knows speaks HTTP/2 without negotiating it.

Refused after approval, with the same `rule_source`, nothing sent and the approval spent:

- an approved body that was already read or released when the request reaches its last check;
- a TLS host the proxy has learned since approval speaks HTTP/2 without negotiating it.

A size refusal reads: "Wardyn did not send this request: a request that needs a person's yes for its exact bytes must have a query and a body of at most 1 MiB each."

Slots and memory:

- Each held exact request takes a slot before its body is read, and keeps it through the wait of at most 90 seconds and the send.
- A run's proxy has 8 slots. An organisation relay engine has 4. A wardynd process has 16 across all its engines, so one run's engine holds at most 4 of them.
- A request past any of the three is refused at once with `policy:host-rule:approval-busy`.
- At most 1 MiB times 16 of admitted bodies is held in one process, plus Go's allocation overhead.

What `approve_each` does not cover or costs:

- It does not cover the three requests the proxy sends for itself: handing a GitHub token back, the AWS portal's role credentials and the push check's reads of the forge.
- A route's work before the send runs before a person decides: minting a credential, scans and queuing the body. On a request matching `approve_each`, three things follow.
- One request on a grant that needs approval can need two approvals: one for the credential and one for the exact request.
- A declined or unsent request can leave a minted single-use credential unused, with a `credential.mint` row and no send.
- A query or body over 1 MiB on a request matching `approve_each` is refused without asking. That includes a push pack and a large model request.
- An approved request is judged against the run's denies again at the outbound gate on its second look, as the hold section lists.

## `eligible_grants[]` — `GrantSpec`

- How each grant kind reaches a run, and what the sandbox can read afterwards, is in [CREDENTIALS.md](CREDENTIALS.md).

**Which ceiling entry bounds a grant.**

- When a member's run policy is clamped to their ceiling, each proposed grant is bounded by the ceiling entry that names the **same pairing**:
  - the same `(host, secret_name, header, format, require_tls)` for `api_key` (header case-insensitively; an absent `header`/`format` compares as the `Authorization`/`Bearer %s` they resolve to, an absent `require_tls` as `false`),
  - the same `(host, secret_name)` for `git_pat`,
  - the same `(host, key_secret_ref, known_hosts_secret_ref)` for `ssh_key`,
  - the same `(name, secret_name)` for `env_secret`,
  - the same `(file, secret_name)` for `file_secret`.
- `header` and `format` are part of `api_key`'s identity because moving the operator's secret under a header they never authorized is a different grant, not a narrower one.
- `require_tls` for the mirror of that reason — asking for the same secret on a transport the operator refused is a wider grant, not a narrower one.
- So a ceiling listing two `ssh_key` grants for two forges holds a run to *its own* forge's `ttl_seconds` and `requires_approval`, and the order the entries appear in never changes the answer.
- A proposed grant whose pairing no entry names — and every `github_token` or `cloud_sts` grant, which name no stored secret — is bounded by the strictest of the same-kind entries.
- This is the same rule that decides whether a governance profile's eligible grants are within the deployment ceiling.

| Field | Type | Default | What it does |
|---|---|---|---|
| `kind` | `string` | — (required) | `github_token`, `cloud_sts`, `api_key`, `git_pat`, `ssh_key`, `env_secret`, or `file_secret`. Anything else is rejected. |
| `scope` | object | — | Kind-specific; see the table below. |
| `ttl_seconds` | `int` | `3600` | An upper bound Wardyn *requests* for the minted credential's freshness window, honored by no grant kind today; 1h is the default and the maximum, and negative is rejected. See [`ttl_seconds`](#ttl_seconds). |
| `requires_approval` | `bool` | `false` | Force a human approval before the broker mints. `api_key`: refused when a save adds or changes it, never at launch. `env_secret`, `file_secret`: refused wherever a policy is validated, a launch included. |
| `owner_only` | `bool` | `false` | For a grant that names a stored secret, resolves it from the run owner's own row only, never the operator's; refused on `github_token` and `cloud_sts`. See [`owner_only`](#owner_only). |
| `owner_only_refs` | `[string]` | `[]` | `owner_only` for the named secrets alone. See [`owner_only_refs`](#owner_only_refs). |

| `kind` | `scope` shape | Write-time rules |
|---|---|---|
| `github_token` | `{"repos":[…],"permissions":{…}}` | Validated with the broker's own mint-time predicate; once any repo is covered the run is brokered and loses direct GitHub access. See [`github_token`](#github_token). |
| `cloud_sts` | `{}` | Must decode as a JSON object if present. Hard-requires the SPIRE identity provider, which does not ship — it mints nothing today, and a policy carrying one is refused at run-create (422), before any sandbox exists. |
| `api_key` | `{"host":"…","header":"…","secret_name":"…","format":"…","require_tls":false}` | `host` and `secret_name` are required; `header` and `format` default to `Authorization` and `Bearer %s`, `require_tls` refuses plain-HTTP requests to `host`, and injection is proxy-side only. See [`api_key`](#api_key). |
| `git_pat` | `{"host":"…","secret_name":"…","username":"…","repos":[…],"access":"read","api":false,"forge":"generic"}` | `host` and `secret_name` are required; four optional axes (`repos`, `access`, `api`, `forge`) narrow the **run**, not the PAT. See [`git_pat`](#git_pat). |
| `ssh_key` | `{"host":"…","key_secret_ref":"…","username":"…","known_hosts_secret_ref":"…"}` | `host` and `key_secret_ref` are required; `host` must be an SSH-over-443 provider Wardyn supports. The proxy holds the key and signs for it; no copy is placed in the sandbox. See [`ssh_key`](#ssh_key). |
| `env_secret` | `{"name":"MY_TOKEN","secret_name":"…","host":"…"}` | Puts the stored secret's **value** into the sandbox environment under `name`; the weakest-bounded kind, admin-only by default. The optional `host` is read only under `WARDYN_ENV_SECRET_PLACEHOLDERS`. See [`env_secret`](#env_secret). |
| `file_secret` | `{"file":"token","secret_name":"…","host":"…"}` | Puts the stored secret's **value** in a file named `file` under `/run/wardyn/secrets`; as weakly bounded as `env_secret`, and admin-only under the same switch. See [`file_secret`](#file_secret). |

### `ttl_seconds`

- An upper bound Wardyn *requests* for the minted credential's freshness window — honored only where the issuer honors a caller-supplied lifetime, which is no grant kind today:
- GitHub pins installation tokens at ~1h and ignores this value entirely (`MintInstallationToken`'s `ttl` param is documented informational);
- `git_pat`/`ssh_key`/`api_key` values are long-lived, operator-managed secrets Wardyn returns as-is,
- so this field only bounds how long Wardyn treats its OWN mint as fresh before re-minting/re-reading the same secret, never how long the underlying credential itself remains valid or usable.
- 1h is both the default and the maximum.
- Negative is rejected.

### `owner_only`

- For a grant that names a stored secret (`api_key`, `git_pat`, `ssh_key`, `env_secret`, `file_secret`): resolve it from the run owner's own row only, never the operator's row of that name.
- Without it a member who has stored no row of their own is served the operator's.
- Mark every per-person credential (a personal access token, a personal API key) `owner_only`.
- A launch whose owner has no row is refused at run-create; a row removed after launch is refused at mint (or skipped at dispatch, for `env_secret` and `file_secret`).
- A person stores their own row with `PUT /secrets/<name>` signed in as themselves; an admin's own writes land in the operator namespace, so an admin stores theirs from the user view.
- A run with no person behind it (the admin token, local mode) can store no row but the operator's, so for it that row is its own and the grant reads it.
- Refused on `github_token` and `cloud_sts`.
- An `owner_only` on a pairing in the deployment ceiling or an assigned governance profile is forced onto a member's inline grant for it, and a profile may not drop it.
- Residual: a member with no governance profile who selects a stored policy gets that policy's grants as written.
  - So a stored grant without the flag keeps the fallback for them even when the deployment default marks the same pairing `owner_only`.
  - Mark it on the stored policy too.
- Upgrade the proxy image together with wardynd before setting it: an older proxy refuses a policy carrying the key, so such a run fails at proxy start.

### `owner_only_refs`

- `owner_only` per stored secret, for an `ssh_key` grant whose key and `known_hosts` resolve from different rows; Wardyn sets it at launch, and a policy, profile or preset naming it is refused (use `owner_only`).
- A member's own ref, admitted because they hold it, reads their row alone; a ref their `secret` capability grants reads their row, then the operator's.
- On a person's own runner such a grant is refused unless every ref is their own.

### `github_token`

- Validated with the broker's own mint-time predicate, so a malformed permission is a 400 at policy write, not a mint failure mid-run.
- `read_refs` (optional) limits which branches and tags the run may read from the grant's repositories; see [Limit which branches and tags a run can read](#limit-which-branches-and-tags-a-run-can-read).
- **Once any repo is covered the run is brokered and unconditionally loses `github.com`, `api.github.com`, `codeload.github.com`, `*.githubusercontent.com`, and the forge's `ssh.<forge>` endpoint** — see "Brokered GitHub" above.
- Also refuses a co-declared `ssh_key` or `git_pat` grant for the same forge at write time (see "The `ssh_key` and `git_pat` lanes are closed too").
- Drop the grant if the run needs direct GitHub fetches.

### `api_key`

- `host` and `secret_name` are required — a scope missing either is rejected at write time (422, `validateInlineSecretRefs`) for a stored policy, an inline run policy, or `WARDYN_DEFAULT_POLICY`.
- `header` defaults to `Authorization`; `format` defaults to `Bearer %s` (a `%s` template the secret value is substituted into — set it for a scheme other than `Bearer <value>`, e.g. a raw value or a different prefix).
- A non-empty `format` must hold exactly one `%s`, no other verb and no line break,
  - and both fields are part of the pairing a member's grant must match, so a member cannot re-home the operator's secret under a header of their own.
- `require_tls` (`bool`, default `false`) declares that this credential may ride only a transport the proxy runs TLS on:
  - with it set, a plain-HTTP request to `host` on the forward lane is **refused** — 403, decision row `policy:require-tls`, no credential attached and nothing forwarded — instead of being injected.
- Leave it unset and the transport rules stay the proxy's own reading of the transport:
  - it never injects into cleartext to a TLS-conventional port — `:443`, `:8443`, `:9443`, whatever the allowlist authored — nor to a host it only ever speaks TLS to;
  - and cleartext on **port 80** is credentialed only for a host with a **bare** `allowed_domains` entry, one that is silent about the port,
  - so a host the operator wrote down only as `vendor.example:8443` is credentialed on that authored port and nowhere else;
- Set it for an https-only vendor the proxy has no table for, which is the one case those rules cannot tell apart from a legitimately plaintext internal connector.
- It is part of the pairing too, so a member cannot keep the operator's blessed `(host, secret, header, format)` and drop the TLS requirement.
- Proxy-side injection only: Wardyn places no copy in the sandbox, though a host that echoes request headers can return the value ([CREDENTIALS.md](CREDENTIALS.md#residuals)).
- `requires_approval` is refused when a policy, ceiling, boundary, preset, template or governance overlay save adds or changes it:
  - every door that injects a key drops an approval-gated grant, so no run could use it;
  - a launch that carries one, inline or by overlay, runs with the key left out;
  - anything saved earlier, the default policy file included, still loads, runs and can be edited while that grant is unchanged, and its key is never injected;
  - a ceiling saved before this release that requires approval on an `api_key` leaves that key out of runs, so edit the ceiling;
  - a recording proposal is clamped to your ceiling, so a ceiling grant that requires approval makes saving the recording refuse its `api_key` until the ceiling or the grant is fixed.
- `shared` in the scope is set by Wardyn for an organisation component's secret and never authored: every policy door refuses it.
- `alias_hosts` in the scope is set by Wardyn for a model provider's grant (Settings → Model providers) and never authored: every policy door refuses it.
- Referencing a reserved platform secret (`wardyn-signing-key`, `wardyn-session-key`) is refused.

### `git_pat`

- `host` + `secret_name` required; reserved secret names refused.
- Four optional axes narrow the **run**, not the PAT (the credential keeps whatever scope its forge issued):
  - `repos` (absent = every repository the PAT reaches; an empty list = none; an entry is a repository path, optionally ending in one `/*` that covers exactly one further segment),
  - `access` (`read` or `write`; absent = `write`),
  - `api` (absent = `false`; `true` opens the governed forge API door described under "Narrowing a `git_pat` run", needs a `forge` of `gitlab`, `gitea` or `bitbucket_server`, and is refused on `generic`; Bitbucket Server also needs `WARDYN_GIT_PAT_API_BITBUCKET_SERVER`)
  - and `forge` (`gitlab`, `bitbucket_server`, `gitea` or `generic`; absent = `generic`).
- On `generic` a repository path is compared exactly, so `Team/App.git`, `team/app.git` and `team/app` are three different entries.
- **Write-time rules (`400`):**
  - an unknown scope key (a typo such as `repo` would otherwise read as an omission, and an omission means unnarrowed),
  - an `access` or `forge` outside its enum,
  - a `repos` entry that is empty or carries `..`, `?`, `#`, a backslash, a control character or more than one trailing `/*`,
  - `api: true` on `generic` (or on `bitbucket_server` while `WARDYN_GIT_PAT_API_BITBUCKET_SERVER` is off),
  - and any narrowed scope (`repos`, `access`, `api` or a non-`generic` `forge`) on an Azure DevOps host such as `dev.azure.com`, whose own lane does not read them.
- Reads stay lenient, so a stored row with a stray key still loads and launches; the boot `--policy` file is strict like a write.
- Two `git_pat` grants for one host where either is narrowed are refused (`400` at write, `422` at launch); unnarrowed duplicates behave as before.
- **Bounds:** a governance profile, a member's inline policy and a stored policy resolved under a profile may narrow a ceiling grant on every axis and widen none:
  - `repos` must be a subset (omitted means every repository, so it is dominated only by an omitted ceiling),
  - `access` may drop from `write` to `read`,
  - `api` may not turn on,
  - and `forge` must match when the ceiling sets `repos` or `api: true` (under a ceiling that sets neither, the forge is the proposal's own).
- One ceiling grant must dominate every axis; two same-host ceiling grants never combine.
- A profile write refuses a widening, the launch clamp narrows it (dropping the grant when no repository is left), and resolve removes it.
- `repos` and `access` are enforced by the PAT broker before any mint; a narrowed grant with the broker off, beside a same-forge `ssh_key`, or on a host another lane serves is refused (see "Narrowing a `git_pat` run").
- The stored PAT **value** is handed to the git credential helper (GitLab has no injectable seam), so it is resident for the git operation (only with `WARDYN_GIT_PAT_BROKER=off` — the default broker keeps it never-resident).
- `username` defaults by convention (GitLab `oauth2`).
- Azure DevOps is not served by this kind: its rows take no shared token, and a stored git token for an Azure DevOps host is read from the run owner's own row only.
- With `requires_approval: true`, approving with `decision_scope=run` (`wardyn approval approve <id> --scope run`) takes a **per-run lease** — one decision, re-mintable for the rest of the run while its stamp is current, instead of one approval per git operation;
  - every other scope and every pre-v0.6 decision stays single-use, and the lease dies with the run (see [`docs/OPERATIONS.md`](OPERATIONS.md)). A policy change ends it too (see "An approval is bound to the policy it was raised under").
- A GitHub `host` (`github.com` or a `*.github.com` host) may not be combined with a `github_token` grant — refused at write, withheld at dispatch, refused at mint (see "The `ssh_key` and `git_pat` lanes are closed too"); every other host is unaffected.

### `ssh_key`

- `host` + `key_secret_ref` required; reserved secret names refused for either ref.
- `host` must be an SSH-over-443 provider Wardyn supports (`github.com`, `dev.azure.com`); a `dev.azure.com` grant is accepted but dropped at dispatch with a warning (Azure DevOps has no SSH lane from 0.8.2).
- The proxy holds the key and acts as the SSH agent, signing only a sign-in for that key. No copy is placed in the sandbox; any process there can have it signed with until the agent closes. The broker issues the grant once per run unless it is approval-gated ([CREDENTIALS.md](CREDENTIALS.md) bounds the other cases) —
  - except for the same forge as a co-declared `github_token` grant, which this kind may not be combined with (see "The `ssh_key` and `git_pat` lanes are closed too").

### `env_secret`

- `name` and `secret_name` are required.
- The optional `host` names the one bare host the value is sent to. It is read only while `WARDYN_ENV_SECRET_PLACEHOLDERS` is on (on by default since 0.11.0):
  - the variable then holds a placeholder (`wardyn-placeholder:<id>`), and the run's proxy intercepts `host` and replaces the placeholder with the value in the request's `Authorization` header;
  - the value goes into the sandbox as before when `host` is not an exact `allowed_domains` entry, already carries another credential, or the value spans lines (`run.secret_placeholder.resolve` says which);
  - only `Authorization` is filled: a placeholder in another header, inside Basic auth's base64, a URL or a body reaches `host` unchanged, and a plain-HTTP request to `host` is refused.
  - With `WARDYN_PROXY_RESPONSE_SCRUB` off, a host that echoes the request header back returns the value to the sandbox.
- On a runner, `WARDYN_RUNNER_SECRET_PLACEHOLDERS` (on by default since 0.11.0) does the same for a `runner_resident` grant with a `host`:
  - the runner gets the placeholder and a `via_org` route instead of the value, and the organisation's egress fills it, so requests to `host` leave from the organisation's network;
  - the same limits apply, and a grant that misses them is delivered `runner_resident` as before.
- Puts the stored secret's **value** into the sandbox environment under `name`, resolved at dispatch —
  - there is no mint, so `requires_approval` is **refused** rather than silently ignored, `ttl_seconds` means nothing, and the broker rejects the grant id outright if anything POSTs it at the mint route.
- `name` must match `[A-Z_][A-Z0-9_]*` and may not start with `WARDYN_` (those configure the sandbox harness itself);
  - reserved secret names are refused, and so is every per-person model-provider credential (`wardyn-provider-*`);
  - and a grant may not overwrite a variable dispatch already set.
- **The weakest-bounded kind: resident for the whole run, no TTL, and nothing to revoke** — the value is mask-registered but a secret already in a process env cannot be taken back.
- **Admin-only by default**: a member's `env_secret` grant is dropped even for a ceiling-listed pairing unless the operator sets `WARDYN_ALLOW_USER_ENV_SECRET` (the same switch governs `file_secret`) —
  - on every route a run policy arrives by (inline body, selected stored row, deployment default) and whatever governance profile the member is assigned,
  - since the rule is a role check rather than a ceiling check.
- Prefer `api_key` whenever the tool can be pointed at a host + header instead.
- See [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) §5.1a.

### `file_secret`

- Both `file` and `secret_name` are required; the only other key accepted is `host`, which `WARDYN_FILE_SECRET_PLACEHOLDERS` reads exactly as `env_secret`'s `host` under its switch: the file then holds the placeholder.
- `file` is a file name, never a path: `[a-z0-9][a-z0-9_.-]{0,62}`.
  - Wardyn writes it under `/run/wardyn/secrets`, so no grant can address anywhere else.
- It follows `env_secret`'s rules: resolved at dispatch, no mint, `requires_approval` refused, reserved secret names refused.
- A grant the store cannot resolve, or a second grant for a file already delivered, is skipped and the file is absent.
- A runner that cannot deliver files fails the run instead.
- **Resident for the whole run, no TTL, nothing to revoke.** The file modes per runner are in [CREDENTIALS.md](CREDENTIALS.md#a-value-the-program-reads-itself).
- **Admin-only by default**, under the same switch as `env_secret`: `WARDYN_ALLOW_USER_ENV_SECRET`.
- A person's own secret reaches a run this way, without that switch, through a component's `file` delivery ([Custom components](#custom-components)).

## Custom components

- A component is a named set of destinations and secrets that a run carries beside its policy. It is not a `RunPolicySpec` field.
- At launch Wardyn expands each component into policy primitives: its hosts join `allowed_domains`, and each secret becomes an `eligible_grants` entry ([`internal/api/components_run.go#componentGrant`](../internal/api/components_run.go)).
- The run's resolved policy therefore shows the expansion, not the component.
- Admins set who may use components in [custom-components.md](operations/custom-components.md); the clients are in [sdk.md](sdk.md#custom-components).

| Kind | Who writes it | Where it lives |
|---|---|---|
| Organisation | an admin, `PUT /components/{id}` | usable only by people granted it |
| Saved | the person, `POST /me/components` | theirs alone |
| Inline | the run request, `components[].inline` | that run only, never stored |

- A run names stored components by `components[].id`. It carries at most 8.
- A definition holds `hosts` (up to 32), `secrets` (up to 8) and plain `config` variables (up to 32 keys). It may carry a `description`: one plain line of up to 500 characters that New Run shows on the component's card.
- A definition may carry an `image`: the image a run must use to attach the component. A reference with a tag or a digest asks for that image, and one without asks for any tag or digest of its repository. A run whose image does not meet it is refused `component_image_unmet`. The requirement never changes the run's image.
- That requirement is held against the organisation's default image for the run. On a runner of another architecture, that image's `@arm64` or `@amd64` entry in `WARDYN_AGENT_IMAGES` starts instead and is not checked again. An image named in the run is never swapped this way.
- Each secret names one stored secret and one delivery:

| `delivery.mode` | What the secret does | The grant it becomes |
|---|---|---|
| `header` | The egress proxy adds it to requests for `delivery.host`; the sandbox holds no copy | `api_key` |
| `env` | The value is set in the sandbox environment as `delivery.var` for the whole run | `env_secret`, `owner_only` |
| `file` | The value is a file named `delivery.file` under `/run/wardyn/secrets` | `file_secret`, `owner_only` |

- What each delivery leaves readable inside the sandbox is in [CREDENTIALS.md](CREDENTIALS.md).
- `header` takes a bare host: no port, no wildcard.
  - It must be one of the component's `hosts`, listed bare or as `:443`.
  - The proxy keys a credential by bare host, so the header goes to that host's standard TLS port only.
- A host carries one credential on a run. A second one is refused as `component_host_collision`, or `credential_host_collision` when two policy credentials meet.
- A person's component may name DNS hosts only. An IP address in any spelling is refused, and so is a name that ends in a number.
- An organisation's component keeps an admin's allowlist semantics for such an entry.
- Only an organisation's component may set `shared` (the operator's secret, header only) or `plain_http`.
- A person's own secret must sit in their own namespace; Wardyn never falls back to an operator secret of the same name.
- A component may not name a host that serves a model on this deployment, or a host a deny list blocks.
- A variable or config key may not be `WARDYN_*`, a name that decides how programs start or reach the network (`PATH`, `HTTPS_PROXY`, …), or start with `LD_`, `GIT_CONFIG_` or `CLAUDE_CODE_` ([`internal/types/component.go#reservedComponentEnvNames`](../internal/types/component.go)).
- Wardyn does not revoke a delivered secret. Rotate it at its issuer after a suspected leak.

**Request rules.** A definition may carry `request_rules`: rules for what a run may send to the component's own hosts, in the [`host_rules`](#host_rules--hostruleset) grammar.

```json
{ "hosts": ["api.example.com"], "request_rules": [
  {"host": "api.example.com", "methods": ["GET"], "paths": ["/v1"], "effect": "allow"},
  {"host": "api.example.com", "methods": ["POST"], "paths": ["/v1/charges"], "effect": "hold"}
] }
```

- They are off until an admin turns on `features.component_request_rules.enabled` ([custom-components.md](operations/custom-components.md)).
- At most 64 rules. Each rule's `host` is one of the component's `hosts` named exactly, bare or as `:443`. A host named only by a `*.` entry or on another port is refused at save.
- The proxy opens and judges every request to a rule host. HTTPS to it goes through port 443 only.
- A run that attaches the component carries its rules as one host rule set of their own, beside the policy's sets. Across sets any deny wins, so the rules only narrow: they can refuse or hold what the policy allows, never allow what it refuses.
- A `hold` waits for a person as any [host rule hold](#a-host-rule-hold-effect-hold) does; while nobody decides, the request is not sent.
- A remote MCP server's host may carry rules. The MCP broker's requests to it are judged by them too.
- A template keeps a component's `request_rules` as written. A run from it meets the same checks at create.
- A run carries at most 16 host rule sets: its policy's, those other layers add, and one per component with rules. A run past that is refused `component_request_rules_limit` at create; nothing is trimmed.

**MCP tool pins.** Wardyn pins each MCP tool a run lists. The first time a run's proxy sees a tool, it records a digest of the tool's whole entry (its description, input and output schemas, title and annotations; not `_meta`).

- If a later list shows the tool with a different entry, the tool is left out of the list and calls to it are refused with `brokered:mcp:descriptor-changed`, until the entry matches again.
- If a list names one tool twice, the first entry counts and the second is left out.
- A tool whose schema nests deeper than 64 levels or repeats a key has no digest, so it is hidden in every pinned run and `wardyn mcp pin` refuses it.

An admin can pin tools when attaching the server: `mcp.tool_pins` maps each tool name to its digest, and a pinned tool is checked against that pin on every run. `wardyn mcp pin tools.json` prints `{"tool_pins": {...}}` for the component's `mcp` block; it computes the map from a saved `tools/list` answer.

```json
{ "mcp": { "transport": "http", "url": "https://mcp.example.com/mcp", "tool_pins": {
  "list_issues": "sha256:1f2e3d4c5b6a79880123456789abcdef0123456789abcdef0123456789abcdef"
} } }
```

- At most 512 pins, and at most 512 tools per server are pinned per run. A tool past the per-server limit is left out of the list, and a call to it is refused.
- Past 4096 pinned tools in a run, a new tool's first description is kept only in that run's proxy, so after a revive or move a changed description of that tool is not caught.
- Pinning detects a changed description; it does not detect a server that behaves differently under the same description.
- A tool's `_meta` is not pinned: a client that shows `_meta` to the model shows text that is not pinned.
- It covers servers Wardyn brokers (remote servers and servers in a sandbox of their own), not an MCP server running inside the agent's sandbox.
- Every answer from a brokered MCP server is now read: a JSON answer over 10 MiB is refused; use an event stream for larger results.

## `workspace_mounts[]` — `WorkspaceMount`

| Field | Type | Default | What it does |
|---|---|---|---|
| `source` | `string` | — (required) | Host path. Must be absolute and cleaned, and not under a denied host location — the same deny-list the docker driver enforces, checked here so a bad mount is a 400 at write time too. |
| `target` | `string` | — (required) | In-container path under an allowed prefix, unique across all `workspace_mounts` **and** `workspace_repos` targets; **`/home/agent/drive` is reserved** and refused with a `400`. See [Mount `target`](#mount-target). |
| `read_only` | `bool` | `true` when omitted | Omitting it means read-only — the safe direction. Read-write requires an explicit `"read_only": false`. |

### Mount `target`

- In-container path, under an allowed prefix (`/home/agent`, `/work`, `/workspace`).
- Must be unique across all `workspace_mounts` **and** `workspace_repos` targets, so a clone can never land on a bind target.
- **`/home/agent/drive` is reserved** and refused with a `400`, here and on `workspace_repos[].target`: it is where a member's **user drive** mounts,
  - The drive is resolved from the caller's identity rather than authored in a spec, so a policy that could name it would let an authored mount land on somebody's storage — or shadow it.
- The check is `runner.ValidateAuthoredTarget` ([`internal/runner/mount.go`](../internal/runner/mount.go)), the authored-target arm of the same validator every mount target runs,
  - The message is the field's own prefix over the server's words: `workspace_mounts[0]: target /home/agent/drive is reserved for the user drive`.
- Nothing else about a drive appears in a policy — a run asks for one with a request flag, never a mount (see [USERS.md § Your drive](USERS.md#your-drive)).

## `workspace_repos[]` — `WorkspaceRepo`

| Field | Type | Default | What it does |
|---|---|---|---|
| `repo` | `string` | — (required) | Repo slug or URL, validated like a run's `--repo`. An http(s) URL carrying a user name or token is refused (`400` `repo_url_credentials`); use a [`git_pat`](#git_pat) grant. |
| `target` | `string` | (unset) | Optional clone destination; validated and collision-checked against every other target when set — including the reserved `/home/agent/drive` subtree, refused with the same message as `workspace_mounts[].target` above. Unset defers to the `~/work/<name>` convention. |
| `ref` | `string` | (unset) | Branch, tag, or commit SHA to clone. Unset clones the remote's default branch (shallow, `git clone --depth 1`). A branch/tag clones shallow directly (`--branch`); an arbitrary SHA falls back to a shallow fetch of that exact ref plus checkout. |


**Provider admission is decided WITHOUT reading this policy.**

- Since 0.7.2 the org's `site_config.workspace_providers.git` rows decide which clone URLs this deployment admits at all.
- The check runs at run create over the RESOLVED spec (`seedAuthorizedWorkspace`, [`internal/api/run_workspace_authorization.go`](../internal/api/run_workspace_authorization.go)) — so it sees the repositories a hand-authored `inline_policy` asked for exactly as it sees a stored policy's.
- Neither can argue with it, because nothing in the spec is an input to the verdict: the only things it reads are the clone URL and the org's provider rows.
- A repository whose host no enabled row admits is refused with a `422` for an OPERATOR, listing the allowed addresses (or naming the row that claims the host and refused anyway).
- It is refused with a `403` for a MEMBER that names nothing but the fact — `GET /workspace-providers` is a security-tier door precisely because base URLs name corporate topology.
- **No policy field can widen it**: this is not an egress rule, an `allowed_domains` entry or a grant, so there is no field to add and nothing a ceiling narrows.
- A `workspace_provider` capability grant does not widen it either — that kind bounds which provider row a MEMBER's work may come from, a second and narrower question; admission binds operators too.
- Read the refusal as "the org does not clone from there", never as "your policy is wrong".
- A deployment with no provider rows admits what it admitted in 0.7.1; see [provider-policy.md](operations/provider-policy.md) for who writes the rows and [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) residual #40 for what the match rule actually bounds.

## `ui_apps[]` — `UIApp`

- The in-sandbox loopback HTTP apps Wardyn's UI gateway may relay to a browser (a code editor, a dev server).
- **Operator-authored, and never a command string** — an app is a name, a port and a path; what actually starts is the launcher convention `/usr/local/bin/wardyn-ui-<name>` inside the image.
- The relay serves **only** a declared port; anything else is refused naming this field, and `ssh -L` stays the escape hatch for an undeclared port.
- At most 8 apps per policy.
- The launcher is started with the app's port in `WARDYN_UI_PORT`. The shipped `novnc` launcher binds it.
- Declaring an app grants nothing on its own: the gateway is off unless the deployment sets `WARDYN_UI_SANDBOX_LISTEN`, and every relay session still needs an owner-or-admin single-use ticket.
- See [UI-SANDBOXES.md](UI-SANDBOXES.md) for the gateway itself — how a session is opened, what the image has to ship, and what is (and is not) recorded.

| Field | Type | Default | What it does |
|---|---|---|---|
| `name` | `string` | — (required) | Lower-case slug (`[a-z0-9-]`, 1–32 chars, alphanumeric at both ends), unique within the policy. It reaches a filesystem path (`/usr/local/bin/wardyn-ui-<name>`) and a URL query, so the shape is enforced at write time rather than sanitised later. |
| `port` | `int` | — (required) | The port the app listens on **inside** the sandbox, on `127.0.0.1`. Unique within the policy. The sandbox has no other reachable address, and the relay dials nothing else. |
| `path` | `string` | `/` | Landing path after the gateway's ticket handoff. Must be an absolute same-origin path — a scheme, a host, a `//` prefix or a `..` is rejected, since that redirect would otherwise leave the UI origin. |
| `inbound` | `bool` | `false` | Makes the port a service port: the run's owner and its `callers` reach it through the gateway on any run, a background run included. Declaring it needs the restricted `feature` value `inbound`. See [Inbound](UI-SANDBOXES.md#inbound-let-named-callers-reach-a-port). |
| `callers` | `[]string` | `[]` | Who besides the owner may call an `inbound` app: `user:<sub or email>`, `group:<name>` or `service:<name>`, lower-case, each once, at most 32. Refused without `inbound`; `all` is not a caller. Fixed at create. |
| `kind` | `string` | none | `desktop` marks a desktop app: whatever its name, the relay filters its clipboard, records it and closes it under `deny_interactive`. A helper needs the web apps and desktop doors. `novnc` is one without it. Other values are refused. |

## `desktop` — `DesktopControls`

- What may cross a desktop's edge, one rule per direction. Each is `allowed` or `blocked`; an omitted field keeps its default.
- The clipboard rules are enforced at the UI gateway's relay, outside the sandbox: it drops a blocked RFB cut-text message and audits every one as `ui.clipboard.transfer` by direction and size alone, never by content.
- The file rules are enforced at the run's Files panel endpoints, which move files to and from `~/Transfers` in the desktop.
- A member's policy that leaves `desktop` out gets its ceiling's controls; one that sets them can only block more, the defaults included.
- What it does not stop: what the desktop shows on screen, and what a UI app serves over HTTP.
- `download: review` (download only, opt in) holds each download for a person's yes on that file. The security tier
  or a unit's `file_download` deciders see its name, size and SHA-256, never its content. Nobody who created the run or
  asked decides it.
- An approval releases those bytes once; a file changed since is refused. `allowed` < `review` < `blocked`, so a layer
  below can only make it stricter.
- The clipboard rules bind the relay of every desktop app: the app named `novnc`, and any app declared with
  `kind: desktop`. A desktop declared under another name without the kind relays unfiltered, so declare the kind on
  it, or on the ceiling's entry for it: a policy under that ceiling keeps the kind.
- An SSH port forward to the desktop's VNC port is outside the relay. A ceiling that blocks copy out should list its
  `ui_apps`: a policy under a ceiling with no list may declare any app.
- With `copy_out` blocked, the relay takes 32-bit pixels only, which the console's viewer and noVNC ask for. A client
  that asks for another size is disconnected.
- The desktop page comes from the sandbox, so these rules stop ordinary copy and paste; they are not a boundary against
  a run built to get data out.

| Field | Type | Default | What it does |
|---|---|---|---|
| `paste_in` | `string` | `allowed` | The browser's clipboard sent into the desktop (RFB `ClientCutText`). |
| `copy_out` | `string` | `blocked` | The desktop's clipboard sent to the browser (RFB `ServerCutText`). |
| `upload` | `string` | `allowed` | Files sent from the Files panel into `~/Transfers`. |
| `download` | `string` | `blocked` | Files fetched from `~/Transfers` through the Files panel. `review` holds each file for a person's yes (below). |

## `outage` — `OutageControls`

- How long a run's network keeps serving while Wardyn cannot be reached (#4082), and what happens when that time runs out.
- The site sets the allowance with `outage_allowance_minutes` in the site config: 0 is the default of 60 minutes, else 60
  to 1440. A policy can only shorten it.
- A run's terms are fixed when it is dispatched. A later change to the site or the policy does not change a running run.
- A member's policy under a ceiling that sets `outage` never gets a longer allowance than the ceiling's, and keeps the
  ceiling's `strict` and `end`.
- A run's network pauses at its allowance, unless the terms are strict, and comes back by itself within about two and
  a half minutes of Wardyn checking the run again.
- When Wardyn refuses a renewal for good, such as for a run that has ended, a Kubernetes runner's proxy stops the
  network at once.
- Any other proxy that already serves stops asking then, and serves until its allowance runs out. After that it stays
  paused, or stops under strict terms. Ending the run's sandbox stops it sooner.
- A strict run's network stops at its allowance. If its allowance has run out when its token lapses, about 65 minutes
  after its last renew, the run is ended then. That holds whether or not Wardyn recorded an outage, and with every
  identity provider, SPIRE included.
- A strict run with a longer allowance is held while a recorded outage covers it, and ended when its allowance runs
  out. With no recorded outage, or under SPIRE, it is marked lost when its token lapses, or torn down where it cannot
  be kept, as any run is.
- On a runner, a strict run that is ended is marked lost, its proxy is stopped and its sandbox is ended there. A strict
  run lost to an outage cannot be revived once its allowance has run out.
- An unattended server run under `unattended: end` is ended after an outage, with every identity provider.
- A token is recovered only if it expired less than 24 hours ago. A run already lost to an outage comes back only when
  its owner revives it.
- Until a run's proxy has reported that it can pause, which it does once it starts, the run is treated as before: its
  network stops when its token lapses. On a runner this lasts until the run's first renew lease, about 9 to 15 minutes
  after its start.
- A runner agent older than this release ignores the lease's pause flag and stops a pausing proxy at the usual 65
  minutes, so upgrade runner agents with the server.
- Raising the site's outage allowance, or a policy that shortens the outage allowance or sets `strict`, makes runs fail
  at start on a run proxy older than this release. An operator who pins the proxy image upgrades it first.

| Field | Type | Default | What it does |
|---|---|---|---|
| `allowance_minutes` | `int` | `0` = the site's | 30 to 1440. Never longer than the site's allowance: a longer value has no effect. |
| `strict` | `bool` | `false` | `true` stops the run's network at the allowance and ends the run. `false` pauses its network instead, and it comes back by itself when Wardyn checks the run again. |
| `unattended` | `string` | `keep` | `keep` or `end`. `end` ends an unattended run after a long outage, so its pipeline can start a fresh one. |


## `data_out`

- One rule for content leaving a run: `allowed`, `review` or `blocked`. Omitted is `allowed`, so nothing changes until a policy, a unit's walls, a restriction or the boundary sets it.
- It is the stricter of every layer's value (`allowed` < `review` < `blocked`), frozen into the run at create and met again at each revive. A layer below can only make it stricter.
- A member's policy, a unit's walls, a restriction and the boundary each set it as `data_out`.
- In the console, a policy, a profile's ceiling and the Wardyn boundary set it. A restriction's `data_out` is set through the API (`/governance/restrictions`) or `wardyn governance set`, as every restriction knob is; the console has no restriction editor.

| Path content leaves by | `review` | `blocked` |
|---|---|---|
| Desktop copy out (Linux, VM and macOS desktops) | off | off |
| Files panel download | each file waits for a person's yes | off |
| SSH `sftp` and `scp` | off | off |
| SSH commands (`ssh <run> <command>`, `wardyn run exec`) | off | off |
| SSH `-L` port forwards | off | off |
| `wardyn sync` down | off: sync only sends files to the run | off |
| Run output | security admins only | security admins only |
| Recording replay | super admins only | super admins only |
| Web apps other than the desktop | off | off |
| A computer folder that syncs back | off | off |
| A run's own OpenTelemetry spans (`sandbox_traces`) | off | off |
| Git push | keeps its own `push_rules` | every push refused |
| Drives, member drives and kept machines | as their own switches say | denied, when walls, a restriction or the boundary set `blocked` |

- Paste in and upload are not covered: they bring content in.
- On a run with no desktop, `review` opens the Files panel's folder `~/Transfers` for reviewed downloads only. Where the machine cannot move files through Wardyn, the panel answers `data_out_review_unavailable` and nothing leaves.
- `review` can open a door the defaults keep shut. Desktop download is blocked by default, so on a run whose desktop rules leave download unset, `data_out: review` turns download into a held download: each file waits for a person's yes. An explicit `desktop.download: blocked` in the run's policy, a unit's walls, a restriction or the boundary still wins.
- `review` does not hold every push. A push keeps its own push rules; `blocked` refuses them all.
- `blocked` denies drives, member drives and kept machines through the same doors as `deny_user_drive`, `deny_member_drives` and `deny_kept_machines`, so it applies where those apply: to runs under a unit, and to a kept machine's governed callers. A member's own `data_out: blocked` denies pushes but not drives or kept machines, which are governance limits.
- A rule that cannot be read keeps content in. SSH treats it as `blocked`, the automatic bring-back is refused, and run output, the recording replay, web apps and a computer folder's bring-back answer 503 `data_out_unreadable`.
- A run keeps its rule on the run itself once it starts, so audit retention removing its policy records does not change it. A run that has not started has nothing to keep in, and every path reads it as `allowed`.
- A run with no rule on itself and no policy record left reads as `allowed` only on its first policy generation. A run restarted or edited since (generation 2 or later) has lost the record of what it enforces, so its rule cannot be read: its computer folder is kept.
- The upgrade leaves such a run without a rule too, never `blocked`. Restarting it or editing its egress sets its rule to `blocked`. Stores without the rule on the run are unchanged.
- The upgrade sets `blocked` on each other existing run with no policy record left that is older than the newest record retention removed, plus a day. A run still queued, pending or starting with no sandbox is left alone. The desktop's socket and its Files panel refuse a run whose policy records were removed with 503 `desktop_rules_unreadable`.
- Network egress is outside this rule. An agent can still send content to any host in `allowed_domains`, through MCP tool calls and the model lane. Narrow those with `allowed_domains`, `denied_domains` and tool rules.
- Paths left open: the SSH shell, `GET /runs/{id}/attach` and watching the desktop show a person what is on screen, and the run's file list and event stream carry names, sizes and events, not file contents. Turn off interactive access (`deny_interactive`) and background desktop watching (`deny_background_desktop_watch`) to close them.
- The desktop app (`novnc`) is exempt because it is a display. Its server runs in the sandbox, so anything that server answers over plain HTTP also leaves. `deny_interactive` closes the desktop app. An app declared with `kind: desktop` under another name is not exempt: under `review` or `blocked` it is refused like any other web app.
- With `review` or `blocked`, `wardyn sync` still carries file names, sizes and symlink targets out of the run, and an agent chooses them; file contents do not leave. A sftp-server the run's image replaces can hide more in those replies. Turn off interactive access and use a stock image if that matters.
- Audit: each refusal on a path above writes `run.data_out.deny` with the `path` and the `rule`. A web app's refusals write it; a refused call to an `inbound` app with an API token writes it only within the audit rate limit shared with failed authentication.
- A refused Files panel download keeps its `desktop.file.transfer` row. A 503 `data_out_unreadable` writes no row; it is logged.

## `local_folders`

Walls for folders from a person's computer (#2990): `wardyn sync` folders and computer folders a runner syncs.

- The walls only narrow. A run's policy, a unit's walls and the boundary can each add one; none can take one away. `local_folders` is lockable, so a unit below a lock cannot set it.
- Each wall names the layer that set it, so two walls of one run can name two layers: the boundary, a unit by name, or the run's own policy.
- The walls are kept on the run when it starts, so audit retention removing its policy records does not change them. A wall change reaches runs started after it.

| Wall | Type | Default | What it closes |
|---|---|---|---|
| `deny_remote` | bool | `false` | When `true`: A computer folder, and a `wardyn sync` folder unless the run is placed on the person's own computer (`--placement local`) and every runner it can land on is theirs. The sync channel checks the runner again |
| `deny_pull` | bool | `false` | When `true`: A computer folder that syncs back, the pass back and the bring-back (403 `local_folder_walled`), and `wardyn sync --pull`, refused before it connects. Every sync session and computer-folder pass starts read-closed |
| `max_push_mib` | int | `0`, no cap | 1 to 1048576 MiB sent in, in one session or pass. The server ends a sync session at the limit with exit status 3 |
| `max_pull_mib` | int | `0`, no cap | 1 to 1048576 MiB brought back, in one session or pass. The server ends a sync session at the limit with exit status 3 |
| `deny` | []string | none | Patterns `wardyn sync` and the runner skip, added to the deployment's `WARDYN_SYNC_DENY` |

- `deny_remote` closes Wardyn's folder doors: `wardyn sync` and folders from your computer. It does not stop `sftp`, `scp` or a command that copies files into a remote run; use `data_out` and the run's SSH access for those.
- `deny_pull` closes the sync doors back to your computer. Plain `sftp`, commands and port forwards are [`data_out`](#data_out)'s.
- The size limits count each sync session on its own: a new `wardyn sync` session, or a new pass of a folder from your computer, starts again at zero.
- `deny` is applied by `wardyn sync` and the runner, as `WARDYN_SYNC_DENY` is: `wardyn sync` and the runner skip a matching path. The server only relays sftp bytes and cannot stop a modified client.
- A malformed `deny` pattern, such as one with an unclosed `[`, and a named class such as `[[:alpha:]]` are refused.
- At most 64 patterns count together with the deployment's. A policy write is not refused for passing 64 with `WARDYN_SYNC_DENY`; a run whose patterns pass 64 with it has its sync refused instead.
- Walls that cannot be read refuse the bring-back (503 `local_folder_walls_unreadable`) and the sync channel (a sentence and exit status 1), and keep the run's sandbox for a later pass back. A run with no walls kept has none.
- Audit: `run.local_folder.deny`, with the `wall`, its `layer`, the unit `name` and `locked`, is written by the sync channel (its `deny_pull` guard, `deny_remote` and its size limits), a computer-folder pass's size limits, and the bring-back under `deny_pull`.
- A refusal at create, preflight or preview answers 422 `local_folder_walled` and writes no audit row.

## `kernel`

In-kernel controls for the run. A layer below can only turn enforcement on, never off.

| Field | Type | Default | What it asks for |
|---|---|---|---|
| `enforce` | `KernelEnforce` | omitted = none | `on` asks for Tetragon's in-kernel enforcement on the run's agent pod: Kubernetes, CC1 only, with `WARDYN_K8S_KERNEL_ENFORCE` on and the Kubernetes ground-truth sensor configured. A run that cannot have it is refused. `off` asks for none. See [kernel enforcement](operations/kubernetes-kernel-enforce.md). |

## `tool_rules` — `[]ToolRule`

- `tool_approvals` has two settings: `auto` runs every tool with no gate at all, and `hold` routes **every** gated call to a human. `tool_rules` sets an effect per tool.
- `tool_approvals` itself is **not** a policy field — it rides the `POST /runs` body (`"tool_approvals": "hold"`), which is why it is absent from the spec below: `wardyn policy render -f` rejects the whole file with `invalid RunPolicySpec: json: unknown field "tool_approvals"` if you paste it in.
- A caller's own `"tool_approvals": "auto"` can still be overridden:
  - a non-interactive run resolved to autonomy level `L1` under a governance profile's rubric has it derived down to `hold` regardless of what was requested,
  - and the 201 carries a warning saying so (an agent with no tool-approval lane is refused instead)
  - See [three-roles.md § Three roles, and who sets the walls](operations/three-roles.md#three-roles-and-who-sets-the-walls) for the rubric that decides it.
- A held call is shown to the approver whole. One over 32 KiB can't be approved: it is refused, and the agent is told to split it. A rule can still allow it.
- Held calls are asked about one at a time: the agent's next call waits until the first is decided.
- The level never rewrites `tool_rules`, but it decides whether they take effect.
- A background Claude Code run whose resolved policy holds, denies or sets `approve_each` on any tool is routed through the tool gate automatically. So is one where the person set a tool rule or default.
  - Tools the rules do not name keep running without a prompt: when the policy has no `*` rule of its own, the routed run's default is `*: allow`, with provenance `posture`. A policy `*` rule stays in force.
  - A run already on the gated lane (an explicit `tool_approvals: hold`, a governance profile, autonomy `L1`) keeps its own default: an unmatched tool is held.
  - Codex CLI and other harnesses without Wardyn's gate are not routed.

```json
{
  "tool_rules": [
    { "tool": "Read",     "effect": "allow" },
    { "tool": "Glob",     "effect": "allow" },
    { "tool": "Bash",     "effect": "hold"  },
    { "tool": "WebFetch", "effect": "deny"  }
  ]
}
```


- "Read freely, ask before shell, never fetch the web" — and the human is asked only about the calls that warrant asking.

**Where it is evaluated: outside the sandbox.**

- Rules are compiled into the run's policy and applied by `wardyn-proxy` on the brokered approval route, so a compromised agent cannot rewrite the rules that govern it.
- An `allow` or a `deny` is answered immediately and **creates no approval card**; both still appear in the decision log (`policy:tool-allow` / `policy:tool-deny`), whose `cause` names the tool, though not the command.

**It narrows; it never widens.**

- Routing a run to the gated lane never loosens it: a routed run keeps the policy's own `*` rule and is never looser than the ungated run it replaces.
- An explicit `allow` runs that tool without asking, so a rule that allows too much removes the human decision for that tool.
- Tools no rule names on a supervised run keep their hold default unless the policy sets a different default.
- A member's `inline_policy` may narrow the operator's rules, never widen them: a member's rules cannot weaken the operator's ceiling.
- The composer clamp raises any weaker effect to the operator's (`allow` < `hold` < `deny`) and carries the operator's own rules into the run.
- So a tool the operator denies stays denied in a run whose policy never mentioned it.

**Matching.**

- Exact and case-sensitive on the tool name the harness reports.
- There is no pattern matching — a glob over tool names invites a rule that reads narrower than it matches, and a harness exposes a small enumerable set.
- The one wildcard is the literal `"*"`, which sets the default for unmatched tools; put `{"tool": "*", "effect": "deny"}` last for an allowlist-shaped policy.
- An MCP tool is `mcp__<server>__<tool>`. An organisation server's key is its name in lower-case letters, digits and hyphens; a person's own server's is the same behind `own-`. A save never gives an organisation server a key starting `own-`; rename one saved before 0.12 whose key does, so an organisation's rules never name a person's server.

**Empty is today's behaviour**, exactly: every gated call under `hold` goes to a human. A policy written before this field behaves identically.

**Bounded at write time**, hostile-input ceilings rather than a real policy's sizing: at most **32 rules** (a harness exposes on the order of a dozen tools), each tool name at most **64 chars**.
A name with leading or trailing whitespace is refused outright.
The match is exact, so it would never fire and would silently read as enforcement that is not.

| Field | Type | Default | What it does |
|---|---|---|---|
| `tool` | `string` | — (required) | The tool name, matched exactly and case-sensitively (`Read`, `Bash`, `WebFetch`, …), or the literal `*` for the unmatched default. Duplicates are refused at write time: two rules for one tool means one of them does nothing. |
| `effect` | `string` | — (required) | `allow` (run it, no human, still recorded), `hold` (raise an approval and block — the default behaviour), `approve_each` (a person approves each call), or `deny` (refuse it, no human). A closed enum: an unrecognised effect is a 400. |

Strictness runs `allow`, `hold`, `approve_each`, `deny`, and every layer keeps the stricter. `approve_each` makes every call of one remote MCP tool wait for a person to approve that call with its exact arguments. It is off until a policy, your walls or a run's rules name it, and it only narrows.
- It is written only on one tool's exact name, `mcp__<server>__<tool>`: not on `*`, a built-in tool or a harness's default.
- A run is refused when it names a tool of an MCP server that runs in the sandbox: Wardyn can ask only for a server it reaches through the proxy.
- Codex CLI and a command's harness are not refused, because the proxy pauses the call, not the harness. A `hold` on the same tool still is.
- An interactive Claude Code run has no gate. Its managed settings carry the rule as `allow` for a remote server turned on for Claude Code, where the proxy asks, and as `deny` otherwise.

An `approve_each` call can carry an operation key, the `_meta` member `wardyn.dev/operation-key`: 1 to 128 ASCII letters, digits or `. _ : / -`, such as the run's correlation ID joined to a step name. The key may not start with `call:`, which is reserved for the keys Wardyn makes. A call with a key is sent at most once in 24 hours.
- An approved call, with a key or without, goes to its server at most once. If the connection fails after the call went out, Wardyn does not send it again, and a keyed call's send then reads as unanswered. Even the usually safe retries (a reused connection, a refused HTTP/2 stream, a GOAWAY) are refused on purpose.
- Wardyn records the send before it sends the call and keeps the record on the server, so a revive or a new proxy keeps it.
- The run proxy checks the server's host against the run's policy, resolves its address and reads its credential before the record, so a call refused there leaves no record. One refused after the record (its body scan or its gateway identity) leaves the record standing for 24 hours.
- A key's namespace is the run's owner, within the run's correlation ID, else within the run.
- A call is the same call by its server name, tool, arguments and any other parameters it sends outside `_meta`, not by the host it is sent to.
- Runs of one owner and one correlation ID share send records. A call sent in one of them is not sent again in another for those 24 hours, even where their policies send that server name to different hosts.
- For 24 hours after the send, a later call with that key is not asked about or sent. The same call is told the request it was sent under, when, and whether the server's answer was recorded. Another call with that key is refused.
- After those 24 hours, a call with that key is a new call: it needs an approval again, and its send replaces the record.
- A call whose send cannot be recorded is not sent.
- An approved call goes to its server at most once, even where a retry is usually safe. For a keyed call, Wardyn tries to record an answer once response headers arrive. If the connection fails before then, or that record cannot be updated, the send stays unanswered. A response cut short after its headers can still be marked answered.
- The key is never sent to the MCP server and is not part of what a person approves. A key on a call no `approve_each` rule covers is not read: that call is sent as it is, key included.
- An approved call that has not been sent has no deadline of its own: its approval holds until the run ends or its proxy is replaced, whichever comes first.
- An operation key needs this release's run proxy. In a run with no `correlation_id`, an older proxy or runner drops it; a run with one does not start on either. A remote runner older than this release is refused such a run at create (`runner_proxy_setting_unsupported`); upgrade its wardyn-runnerd.
- Erasing a person's run tasks overwrites their send records at once, so a later call one of them would have answered is asked about again. Erasing their audit fields removes the key from the approvals of their runs.

A run with a `correlation_id` gives a call without a key one made from the call: its server, tool and arguments, and which occurrence of that call it is in the run. A retry in a new run with the same `correlation_id` within 24 hours of the earlier send is then answered with it, call by call in order.

After 24 hours it is asked about as a new call. Within one run, a call repeated after its send is asked about as before, until the run's proxy is revived or restarted: the new proxy counts from the first occurrence again, as a retry does.

A second identical call that waits at the same time as the first, under the same operation key (the one made from the call, or the caller's own), asks no one. Once a person approves, one of them is sent and the other is told the identical call took the approval.


### Try approve_each without an MCP server

[`test/gatewayfake`](../test/gatewayfake) is a test binary, never built into an image or published. Its `/mcp` route is a stateless MCP server over streamable HTTP with one tool, `echo`, and no sign-in.

1. Run it with `go run ./test/gatewayfake -addr :8080`.
2. Put a TLS front before it. A remote MCP server's address must be `https://`, and wardynd must trust the front's certificate authority (`trustedCA`, or `WARDYN_TRUSTED_CA_FILE`).
3. Add `https://<front>/mcp` as a remote MCP server and allow its host in the run's policy, with an `internal_hosts` entry when it names a private address ([setup](operations/ai-gateway.md#set-it-up)).
4. Add the rule `{"tool": "mcp__<server>__echo", "effect": "approve_each"}`, where `<server>` is the server's key.
5. Start a background Claude Code run, or a Codex CLI run, and ask it to call `echo`. The call waits for a person to approve it with its exact arguments.
6. `GET /_seen` on the fake lists every request it received. `tool_calls` stays `0` until you approve and becomes `1` after.


## `tool_arg_rules` — `[]ToolArgRule`

A rule names one MCP tool by its exact name, `mcp__<server>__<tool>`, and lists conditions on its arguments. Each condition picks one argument with a JSON pointer (`/repo`, `/labels/0`) and tests it with `eq`, `in`, `prefix`, `min` or `max`.

```json
{
  "tool_arg_rules": [
    {
      "tool": "mcp__github__create_issue",
      "when": [
        {"arg": "/repo", "op": "in", "value": ["org/a", "org/b"]},
        {"arg": "/labels/0", "op": "prefix", "value": "triage-"}
      ]
    }
  ]
}
```

| Field | Type | Default | What it does |
|---|---|---|---|
| `tool` | `string` | — (required) | One MCP tool's exact name, `mcp__<server>__<tool>`. No `*` and no pattern. |
| `when` | `[]ArgPredicate` | — (required) | 1 to 8 conditions; every one must hold. |
| `arg` | `string` | — (required) | An RFC 6901 JSON pointer into the call's `arguments`. It starts with `/`; `~0` and `~1` stand for `~` and `/`. An array element is its index without a leading zero. At most 256 bytes and 16 tokens. |
| `op` | `string` | — (required) | `eq`, `in`, `prefix`, `min` or `max`. Any other op is a 400. |
| `value` | JSON | — (required) | The operand, at most 1 KiB. `eq`: a string, number, `true`, `false` or `null`. `in`: a list of 1 to 64 of those. `prefix`: a string. `min` and `max`: a number. Another type is a 400. |

How a call is decided:

- A call to a named tool runs only when every condition of every rule for that tool holds.
- `eq` and `in` need the argument to have the same type as the value: `1` never equals `"1"`.
- `prefix` needs a string argument that starts with the value.
- `min` and `max` need a number at least, or at most, the value. Numbers compare exactly, so `9007199254740993` is not `9007199254740992`.
- A missing argument, an argument of another type, or arguments that are not an object is refused.
- A request with a repeated key is refused.
- So is one with two keys that differ only in letter case on a condition's path (`repo` and `Repo` for `/repo`): a server that ignores case might act on the other key.
- A call that passes is then decided by `tool_rules` as before, so these rules never allow anything.
- A refusal names the tool, the pointer and the test, never the value.

Rules from every layer (the policy, a profile and a ceiling) all apply: they are appended, never merged, so a layer can add a rule and never remove one. A policy holds at most 64 rules, the other layers' included.

**Where it is enforced.**

- The proxy checks a call to a remote MCP server that Wardyn brokers on every run.
- It checks a call to an MCP server inside the sandbox only when the run's tool calls go through Wardyn's tool gate: a background run of Claude Code or another harness with a hold lane. Setting a rule puts such a run on that lane.
- An unattended run in a macOS VM cannot use that lane, so it is refused when its policy has `tool_arg_rules`.
- On an interactive run, an exec run, or a run of a harness with no hold lane, a tool of an MCP server inside the sandbox is not argument-checked: the same limit `approve_each` has.

**Limits.** The rules test the arguments as sent. A server that reads an argument under a differently named key is outside what they can see.

## `host_rules` — `[]HostRuleSet`

Rules for what a run may send to one host: which methods, on which paths. `host_rules` is a list of rule sets. You write one set; each layer that adds rules (a ceiling, a profile, a restriction) keeps its own set beside yours, and the sets are not merged.

```json
{ "host_rules": [{"rules": [
  {"host": "api.example.com", "methods": ["DELETE"], "effect": "deny"},
  {"host": "api.example.com", "methods": ["GET"], "paths": ["/repos"], "effect": "allow"}
]}] }
```

| Field | Type | Default | What it does |
|---|---|---|---|
| `rules` | `[]HostRule` | — (required) | The set's rules, read in order. At most 64 rules per set and 16 sets per policy, the sets other layers add included. |
| `host` | `string` | — (required) | One exact host, lowercase, with no wildcard, port or path. An IPv4 address is written as four decimal numbers with no leading zeros; a stored rule in another spelling stops the run from starting. |
| `methods` | `[]string` | `[]` (all) | Uppercase HTTP methods the rule matches. |
| `paths` | `[]string` | `[]` (all) | Paths the rule matches, each with the paths below it: `/repos` matches `/repos` and `/repos/a`, not `/reposx`. Written in normal form (below), with no query or fragment. |

`effect` is `allow`, `deny`, `hold` or `approve_each`. A hold waits for a person to decide the request: see [A host rule hold](#a-host-rule-hold-effect-hold). `approve_each` waits for a person to approve that exact request, once: see [An exact request hold](#an-exact-request-hold-effect-approve_each).

How a request to a host is decided:

- Each set that names the host decides by its first matching rule. A set that names the host and matches no rule denies.
- Across sets, any deny wins. Otherwise any `approve_each` holds the request for a person to approve its exact bytes ([An exact request hold](#an-exact-request-hold-effect-approve_each)). Otherwise any hold asks a person ([A host rule hold](#a-host-rule-hold-effect-hold)). Otherwise the request is allowed. A set that does not name the host has no say.
- [`allowed_methods`](#allowed_methods) still applies on top, on the lanes it covers. `/wardyn/gh/` and `/wardyn/git/` ignore it.
- A refusal is `403` with `rule_source` `policy:host-rule`, and the decision row names the set and rule that refused.
- A request with a method override naming another method, or with a path, prefix or host override header, is refused. So is a request that declares one of these as a trailer, whatever its value.
- A method override is one of these, in any case and with `-` or `_`: `X-HTTP-Method-Override`, `X-HTTP-Method`, `X-Method-Override`, `X-Method`, `X-MS-HTTP-Method`, `X-Original-Method`, `X-Forwarded-Method`.
- A path, prefix or host override is `Forwarded`, `X-Host`, or a header whose name contains one of these, ignoring case and any `-` or `_`. So `X_Script_Name` and `X-Envoy-Original-Path` count.
  - `original-url`, `original-uri`, `original-path`, `original-host`, `rewrite-url`, `rewrite-uri`, `rewrite-path`, `override-url`, `override-uri`, `override-path`, `host-override`
  - `forwarded-prefix`, `forwarded-url`, `forwarded-uri`, `forwarded-path`, `forwarded-host`, `script-name`, `matched-path`, `invoke-path`, `replaced-path`, `forwarded-server`
- These lists are fixed. A header outside them that a host honours to run another method, or to serve another path or host, is not caught.
- A model provider's `extra_headers` may not name one. The git routes `/wardyn/gh/` and `/wardyn/git/` drop these headers instead and send the request on, judged by its request line.

Paths are matched case-sensitively in one normal form: the query and fragment dropped and escaped unreserved characters (`%41`) decoded once. On a host with rules, a path not already in that form is refused. That is an empty segment (`//`), a `.` or `..` segment (`%2e` too), a `;` (`%3B` too), an encoded `/` or `\` (`%2F`, `%5C`), a backslash, `%00` or a control character. Some servers drop a `;` parameter, so `/admin;x=1` would reach `/admin`.

A path matching a deny, hold or approve_each rule's path only when case is ignored (`/Admin` against `/admin`) is refused too, since some servers ignore case. A deny, hold or approve_each rule also matches its path with other characters escaped (`/%24batch` against `/$batch`). An allow rule matches only the spelling it is written in.

A path with an encoded slash is refused on a rule host. GitLab API project, file and branch paths use `%2F` (`/projects/team%2Fapp`, `/repository/files/src%2Fmain.go`), so they are refused there. A numeric project id removes only the project name's `%2F`: a file or branch name holding a slash is still refused on a rule host.

What the proxy does for a rule host:

- It intercepts TLS to a rule host on port 443, so it can read each request. A run with host rules gets a per-run interception certificate for this.
- A `CONNECT` to a rule host is refused with `policy:host-rule-needs-inspection` without that certificate and on the desktop sign-in lane. When the run's own rules name the host, a `CONNECT` on another port is refused too. A host named only by a set an outer layer adds when the policy is sealed is opened on any port.
- Plain HTTP to a rule host is checked per request.
- Each request a brokered route sends (model, git, git credential, MCP, Kubernetes or forge API) is checked on the method and path its host receives. A request through an organisation relay route (`via_org`) is checked the same way, at the organisation, per request.
- A VM run (`linux_vm`, `macos_vm`) judges host rules on its guest's flows as a container run does. HTTPS to an inspected port is opened and each request allowed, held or refused, and plain HTTP on port 80 is judged by path.
- A rule host the proxy cannot open, on any other port or with no interception certificate, is refused. On a macOS VM, an app that uses only the system trust store fails TLS to a rule host unless `macos_vm_inspection_ca` is on and the run's base trusts that CA, within [its limits](operations/macos-vm-use.md#apps-that-use-only-the-system-trust-store).
- Requests the proxy sends for itself are not checked: handing a GitHub token back, the push check's reads of the forge, and AWS role credentials.

Residual: a rule constrains requests addressed to its host name, not every route to the same server. Under `allow_all_egress`, a `CONNECT` to the server's IP address, or to another name for it, reads no rule, even when the request inside names the rule host. `refuse_ip_literals` blocks only the IP-address form.

## `recording`

- `off` records no terminal or screen; the audit log still shows what happened. `terminal` records terminal sessions only, what every run got before the level existed. `screen_actions` also records a desktop's screen while someone watches it through Wardyn, on every machine kind, and an action log of what was opened, copied and transferred.
  - The screen is not masked: anything it shows, a secret included, is kept.
  - A window on a Mac is not recorded, so a macOS VM run at `screen_actions` refuses one.
- Omitted, the organisation's level applies: `site_config.recording.level`, `terminal` when unset. With `site_config.recording.locked`, that level is a minimum no policy, profile or run goes under, an operator's included.
- A ceiling's level is a minimum: a member's policy under it may record more, never less. A member's own inline policy under a ceiling that sets no level may not go under the organisation's level.
- A required setting (the organisation's or a runner pool's `recording: required`) records at least `terminal`. With `WARDYN_RECORDING_STORE=off` nothing is recorded at any level.
- Keystrokes are never recorded. No value names them, and the desktop relay never reads the browser's side of the stream.
- The level is resolved once at dispatch and kept on the run as `recording_level`; a run resolved to `off` is `not_recorded: policy_off`.
- A take over keeps no screen frames until the hand back, on every replica and after a restart. After a `wardynd` restart during a take over, the earlier `desktop.recording.pause` row has no matching resume; the new process writes and closes its own.

## `recording_output`

- `stream` (omitted): as in 0.11.0-rc.12. On Kubernetes `wardyn-rec` copies the terminal output to the agent's container log, and `GET /runs/{id}/output` streams it as `source` `stdout`.
- `recording-only`: no copy reaches the container log, so the node's log, `pods/log` and cluster log collectors see none of the terminal output.
  - For a task run, `GET /runs/{id}/output` serves it from the run's recording: `source` `recording`, under the recording's grant, erasure and mask rules. An interactive run's terminal is its session, and its recording gives no output here.
  - It reads `incomplete`, since a recording never vouches the output whole. A missing recording is a `capture_gap`; an erased one answers 410 `recording_erased`.
  - It covers terminal output the launcher routes through `wardyn-rec`, in supported runs; not what the agent writes to a file or the network.
- Supported: a recorded container run on Kubernetes, on the server's cluster or a Kubernetes runner that advertises it.
  - Any other run fails at dispatch, `recording_only_refused`, before anything is created: Docker, a VM, an older runner, one with `--recording-store off`, a run not recorded.
  - Placement passes over a runner that does not advertise it. A move or a revive goes only to a runner that still does, judged again on the runner's own session.
  - A run that streams is not revived once its owner's profile, or a capped service's sponsor's, requires `recording-only` (`recording_only_refused`).
  - `wardyn-rec` runs with `-recording-only`; one older than the flag refuses it and runs nothing.
  - `recording: off` cannot set it.
- A ceiling's `recording-only` is a minimum, applied at create and again at dispatch. The run keeps it as `recording_output` for every later read.

## `harness_inner_walls` — `HarnessInnerWalls`

**What it is.**

- Wardyn's walls surround the run. Its harness (Claude Code or Codex) has its own: a sandbox, and a prompt before a tool runs.
- `harness_inner_walls` chooses those. Omitted, a run keeps what its harness and lane give today.
- It only adds walls: a looser choice refuses the run (`harness_inner_walls_looser`), as does an unmet one (`harness_inner_walls_unmet`).

```json
{ "harness_inner_walls": { "sandbox_mode": "off", "approvals": "wardyn" } }
```

| Field | Type | Values | What it does |
|---|---|---|---|
| `sandbox_mode` | `string` | `off` / `workspace-write` / `read-only` | `off`: as today. A mode: Codex runs in its own sandbox (below). |
| `approvals` | `string` | `harness` / `wardyn` / `none` | `harness`: the harness asks at its prompt (interactive runs; turns `seed_auto_tools` off). `wardyn`: a background Claude Code run takes the hold lane (`tool_approvals: hold`). `none`: only where the run asks nothing. |

**What each run launches with.**

| Run | `sandbox_mode` | `approvals` |
|---|---|---|
| Claude Code, background | `off` | `none`, or `wardyn` on the hold lane |
| Claude Code, interactive | `off` | `harness`, or `none` with `seed_auto_tools` |
| Codex, background | `off`, or the mode | `none` |
| Codex, interactive | Codex's default, or the mode | `harness`, or `off` and `none` with `seed_auto_tools` |

**Codex's own sandbox.**

- `read-only` writes nothing; `workspace-write` only the workspace, on the run's network.
- `/etc/codex/requirements.toml`, which the agent cannot rewrite, binds every `codex`, refusing the bypass flag.
- It needs user namespaces: CC3 (Kata) starts both modes, CC2 background `workspace-write`, CC1 neither (`harness_sandbox_unavailable`). krun fails at launch.
- Claude Code's image has no sandbox; Codex's MCP servers run outside it.
- An exec run, or a custom image's agent, has no walls Wardyn sets, so the policy refuses it.
- The operator ceiling's axes bind a member's inline policy.
- Review and the run (`inner_walls`) show the walls it launched with.
- Setting it needs the proxy image shipped with 0.10.0 (older ones refuse the key); a Codex sandbox mode needs the 0.10.0 runner.

## `push_rules` — `PushRulesSpec`

- Content rules for this run's brokered git pushes — the counterpart to `git_push_any_branch`'s WHERE: this says WHAT a push may touch (issue #57).
- `null`/omitted (every policy authored before this field existed) means **no content rules at all** — byte-identical to today's wire shape and behaviour.
- To keep pushes from starting pipelines, see [ci-trigger-guard.md](operations/ci-trigger-guard.md).

**What a run with content rules gets.** The broker buffers the receive-pack request up to the run's inspection ceiling, reads which paths the push would introduce. It answers one of three refusals, holds it for an admin's review, or forwards the buffered bytes unchanged:

| Refusal | Status | `rule_source` | Remedy |
|---|---|---|---|
| The run's `push_rules.deny_all` refuses every push | `403` | `brokered:git:push-deny-all` | Launch without the preset or wall that refuses pushing. |
| Under `push_rules.deny_all`, a connection on any port and either lane to a code host Wardyn knows that none of the run's doors serves | `403` | `brokered:git:push-deny-all-forge` | Reach the host through Wardyn's git broker or door, or launch without the preset or wall that refuses pushing. |
| A path the push introduces matched `deny_paths` | `403` | `brokered:git:push-rules` | Take those paths out of the push, or have an operator widen `deny_paths`. The refusal names up to ten of them and, for a path the broker compared with the forge, why it could not clear it. |
| A file the push introduces is over `max_file_size_mib`, or its size is not carried by the pack and the forge cannot show it unchanged | `403` | `brokered:git:push-rules` | Remove or shrink those files, or have an operator raise `max_file_size_mib` (`0` turns it off; off github.com that is the only remedy besides pushing through a GitHub lane). Names up to ten files; a deny, so it wins over `require_review_paths`. |
| The request is bigger than the inspection ceiling | `413` | `brokered:git:push-too-large` | Push fewer commits, or have an operator raise `max_inspect_pack_mib`. It is **refused, not held**: holding would ask a person to approve a push nobody inspected. |
| The buffered pack is under the inspection ceiling but still costs more objects, inflated bytes, tree entries or changed paths than `internal/gitpack`'s own compiled-in ceilings allow | `413` | `brokered:git:push-too-large` | Push fewer commits. Raising `max_inspect_pack_mib` does not help — these ceilings are unrelated to that setting. |
| A commit in the push names more than 1024 parents, another compiled-in ceiling | `413` | `brokered:git:push-too-large` | Merge fewer branches in one commit. |
| The push cannot be read from its own bytes | `415` | `brokered:git:push-uninspectable` | Push from a complete clone (`git fetch --unshallow`) so the pack carries every object it deltifies against. |
| A ref is set to a commit the request does not carry (for example a branch created at a commit the forge already has) | `415` | `brokered:git:push-uninspectable` | Leave the named refs out of the push, or point them at commits it carries. A complete clone (`git fetch --unshallow`) does not help, and one new commit need not fix every ref. |
| The sidecar was busy inspecting other requests for longer than it waits | `503` | `brokered:git:push-uninspectable` | Retry the push. Inspection takes the sidecar's one inspection budget, shared with LLM request scanning, because a small compressed push can inflate to over a hundred MiB inside a sidecar capped at 256 MiB. |
| A path matched `require_review_paths`, and an admin denied the push, nobody decided within `hold_seconds`, the request closed undecided, or it could not be asked | `403`. A push whose paths could not be worked out is a rejected ref whose reason git prints. A client that did not ask for git's push report gets `403` | `brokered:git:push-held` | Wait for the decision and push the same commits again, or take those paths out of the push. |
| An admin approved a held push over 1 MiB | A rejected ref whose reason git prints; `403` for a client that did not ask for git's push report | `brokered:git:push-held-resend` | Push the same commits again. |
| A path matched `require_review_paths` on an **unattended** run | A rejected ref whose reason git prints; `403` for a client that did not ask for git's push report | `brokered:git:push-held-unattended` | Take those paths out of the push, run the task interactively, or set `push_rules.hold_unattended: hold` so the push waits for an approver. Without it no approval is raised. |

- `415` `brokered:git:push-uninspectable`: A body in a non-identity `Content-Encoding`, a malformed pack, a `deny_paths` list too long to evaluate, and a `deny_paths` entry the broker cannot read (one that bypassed write-time validation) land here too.


- A refused push is **never forwarded**, and the refused request mints nothing itself — but it does not prevent a credential being issued.
- git sends `GET info/refs?service=git-receive-pack` before every push, the forge will not advertise refs to that request without the credential, and the broker mints (or reuses) it there.
- So an approval-gated, single-use grant is spent at that discovery request even when the push that follows is refused; the cached credential then serves the corrected retry until it expires.
- The offending paths go to the sidecar's structured log and to the response git shows the person; they never ride the decision log, whose free-text fields are reserved for dial-shaped refusals.

**Every brokered lane, and not behind a branch switch.**

- `github_token`, `git_pat` and the per-person Azure DevOps (Entra) lane enforce these rules on exactly the same trigger — the run's policy carries a rule — and the trigger is read **independently of branch-namespace confinement on each**.
- `git_push_any_branch` and the two `WARDYN_GIT_*_ENFORCE_BRANCH_NS` switches say WHERE a push may land; a WHERE opt-out must never switch off a WHAT control, so a run with `git_push_any_branch: true` and a `deny_paths` entry is still refused.
- Every lane also advertises `no-thin` on the receive-pack reference advertisement when rules are set, because a lane that enforces rules must ask for a pack it can read.
- The agent images clone shallow, and without it the rules would refuse nearly every legitimate push.

**Every door, not only git's.** A lane's credential can reach a repository by more than `git push`, so the rules govern each door that credential opens:

| Lane | Git door | REST doors that write repository content |
|---|---|---|
| GitHub App (`github_token`) | `/wardyn/gh/` | **None reachable.** The broker route admits only the three smart-HTTP endpoints and the installation token never leaves the proxy. `api.github.com` is denied to the run's egress, a GitHub CLI door aside; the broker's own GitHub API calls are reads (`GET`). |
| `git_pat` | `/wardyn/git/<host>/` | **None Wardyn knows of.** The route admits only the three smart-HTTP endpoints and the PAT never leaves the proxy. |
| Azure DevOps Entra | `/wardyn/git/<host>/` | The REST gate on `dev.azure.com` / `<org>.visualstudio.com`: pushes are read path by path and routes that name no paths are refused. See [Azure DevOps Entra](#azure-devops-entra). |

- `git_pat`: with the broker `off` the token is in the sandbox; on the `ssh_key` lane the key stays in the proxy, but no rule reads an SSH push. Both are the risk-grade item below.


- The REST door is judged before the capability check, as the git door is.
- A REST push names no commit until Azure DevOps makes one, so a held REST push's approval carries in `commits` the SHA-256 of the request body instead.
- An approval covers exactly the bytes that were asked about.

**What the rules see, and what they do not.** Read this before authoring a pattern.

- A pack carries only the objects the forge does not already have, **wherever the new tree puts them**.
- Under branch-namespace confinement every governed push lands on the run's own branch, so the pushed commit's parent stays on the forge and the pack holds nothing to diff against: the new tree is enumerated instead.
- Every file at the repository root is named, changed or not, and every directory the push did not change arrives as a tree the forge already stores.
- Which is exactly what a directory moved there, staged under another name by an earlier push and renamed, or restored whole from an older revision looks like.
- A **symlink or submodule** is opaque the same way: a checkout resolves paths beneath it to content no tree entry in the push names — `infra -> stage` turns `stage/prod/main.tf` into `infra/prod/main.tf`.
- An opaque entry is matched when a pattern could match anything beneath it.

So an entry a pattern matches is judged one of two ways:

- **An entry the pack carries is refused from the pack alone.** It is content the push adds or changes.
- **An entry the pack does not carry is compared with the commit the push builds on.**
  - The broker reads that commit's trees from the forge's REST API — trees only, never file contents — with the run's own credential for the lane, in the repository the push names.
  - That is GitHub's API, or the Azure DevOps Git API at version 7.1.
  - It compares the mode and object id at the same path.
  - Object ids are content addresses, so a match means the push left that path, and everything beneath it, exactly as that commit held it, and the entry passes.
  - With `deny_paths: [".github/workflows/**"]`, a repository that already has workflows can push an edit to `src/`; a push that adds, changes, moves or restores anything under `.github/workflows/` is refused.
  - `Makefile` and `**/*.pem` work the same way.

**Which commit counts.**

- A commit may name any object as its parent, and GitHub serves every fork's objects through the repository itself, so "GitHub holds it" proves nothing.
- A parent counts only when GitHub's compare API places it in the **current** history of
  - the repository's default branch, or
  - a branch the push updates (for the run's own branch, that is the run's earlier pushes).
- A merge passes an entry matching any counted parent, so a branch the push creates may merge a default branch that changed a workflow.
- On a branch the push updates, an entry at a `deny_paths` or `require_review_paths` path must be the one its tip holds, with or without commits in the push. A merge that takes another version is refused or held, and so is deleting a branch.
- `max_file_size_mib` and `deny_new_executables` still take any counted parent, so a merge can restore older files or executable bits.

**History the push re-sends.**

- git leaves out of a pack only what is reachable from the tips the forge advertises that the client also has.
- A clone taken before the default branch moved on has none of them.
- So it re-sends its history — its shallow boundary commit, or everything — and the first commit of that history would read as though the push added every file the repository has.
- Those commits are put to the same question: the ones GitHub places in the current history of the default branch or an updated branch are taken out, and the push is judged against them.

- **When the comparison cannot be made, the entry refuses the push, and the refusal says why:** the broker has no reader for the forge.
- That is a `git_pat` grant for a host that is neither GitHub nor Azure DevOps Services, or an Azure DevOps remote whose repository it cannot name.
- No parent counts; or a read fails, answers other than `200`, comes back truncated or paged, needs more than 64 reads, or takes longer than 20 seconds.
- On Azure DevOps, a push that moves a branch other than forward from the tip it states is not compared either: the commit it builds on does not show what the branch loses.
- On Azure DevOps, a push that names more history than the broker follows (1,000,000 parent links, counted across every ref it sets) is not compared either.
- The reads happen only for a push the pack alone would refuse, while it holds the sidecar's inspection budget, and the credential is normally the one the push's own discovery request already minted.
- In the refusal, a path ending in `/` names a directory the push does not carry, and `/` alone names the whole tree.

**A push that adds no commits.**

- Creating a branch at a commit the forge already has, or rolling a branch back, sends no objects, so the rules have nothing to read.
- The broker asks the forge, with the run's own credential, whether each commit the push points a ref at is in the current history of the default branch or of a branch the push updates.
- When every one is, the push goes through as carrying no new content; the branch-namespace rules still apply.
  - That includes a commit whose tree still holds a path `deny_paths` now names: the forge already has it in that history.
  - Under `git_push_any_branch`, a lightweight tag at such a commit passes too; an annotated tag is still refused.
- Azure DevOps also requires each branch to move forward from the tip the push states, so rolling a branch back there is refused.
- Otherwise it is refused: "This push adds no new commits; the remote already has them.", with the reason (no reader for the forge, a commit only on another branch, or a failed read).
- A push that carries objects but points a ref at a commit it does not carry is still refused, naming that ref.

> [!WARNING]
> **On a `git_pat` forge other than github.com, deny only paths the repository does not hold yet.**
>
> - No comparison can be made there, so an entry that reaches anything the repository already has — `infra/**` against an existing `infra/`, or `Makefile` — refuses every push, including one that never touches it.
> - The run's risk grade says so (`push_rules`, `deny_paths on <host>`) before the first push does.

**GitHub push rulesets as evidence (verify only).**

- With `WARDYN_PUSH_FORGE_RULESETS=on`, a brokered GitHub push under `deny_paths` reads the repository's push rulesets with the run's own credential. Wardyn writes none.
- A `deny_paths` entry counts only when the repository is private or internal and an active push ruleset spells it in `file_path_restriction`, in plain syntax and with a trailing `/` read as `/**`. That ruleset must list an empty `bypass_actors` and report `current_user_can_bypass` `never`.
- A hit puts the repository, the ruleset id and the time it was observed in the `cause` of a `brokered:git:forge-ruleset` row on the push. That row is evidence, not a request: it says whether this push made the read or reused an earlier one (a read is reused for one minute).
- The GETs a push actually makes are the `brokered:git:forge-read` row's, written whether the read found a ruleset, found none or failed part way. A push served from the reused read makes none and writes none. The read is at most two GETs plus one per push ruleset, and no more than 10 rulesets are fetched in full.
- The read covers the first page of 100 rulesets and the first 10 active push rulesets. Past either, the read is incomplete: the row says no match was observed among the inspected rulesets and that the other entries are unknown, never that Wardyn's rules alone cover them.
- The pack parser still decides every push. A public repository, a missing `bypass_actors` field, a failed or slow read (3 seconds at most) and `require_review_paths` leave Wardyn's rules alone.
- This compares spellings and has not been shown on a live repository.

**What these rules do not stop.**

- **Building on an older commit of the default branch keeps what that commit held at a denied path.**
  - A run that checks out an older commit, or never pulls after a workflow changed on the default branch, can push a branch whose workflows are the older ones.
  - That includes one the default branch has since fixed.
  - The rule is that a push does not *change* a denied path relative to the commit it builds on — not that every branch carries the newest version of it.
- **Removals are invisible.** These rules judge what a push *introduces*. Unless `WARDYN_PUSH_HOLD_REMOVALS` is set to `false`, a review path also holds a removal (below).

**What the person pushing sees.**

- A refusal at a review path on an unattended run, and a push whose paths could not be worked out, are answered in git's own terms.
  - git prints `! [remote rejected] <ref> (<reason>)`, and the reason names the paths and what to do.
  - The answer says the pack was not unpacked; it never claims `unpack ok` for a pack the broker did not forward.
  - A client that did not ask for git's push report gets a `403` instead.
- git renders every other receive-pack `403` as `error: RPC failed; HTTP 403` without the response body, so those paths are read from the run's decision stream and the sidecar's structured log rather than from the terminal.

**Pattern language.**

- `**` matches zero or more whole path segments, `*` and `?` match within one segment and never cross `/`, and everything else is literal.
- Patterns are anchored at the repository root (a leading `/` is trimmed), so `*.pem` matches `server.pem` and not `certs/server.pem`, while `**/*.pem` matches both.
- A trailing `/` means everything beneath the directory, as in `.gitignore` and `CODEOWNERS`: `infra/` reads as `infra/**`.
- An entry with an empty, `.` or `..` segment — `./infra/**`, `infra//**`, `a/../b` — is **refused at write time**, because no git path contains one and the rule would silently match nothing.
- So is an entry with leading or trailing whitespace (almost certainly a typo) or one that is not valid UTF-8.
- A policy that reaches the broker carrying any of these anyway has every push refused rather than the entry ignored.
- `..` inside a segment (`infra..x/`) is an ordinary name and reads as written.
- A pattern that is not a valid Go pattern — an unterminated `[`, say — is compared literally rather than silently matching nothing.

**Held for review: `require_review_paths`.**

- A path a review pattern matches — same pattern language, same forge comparison, a directory the push does not carry matched when a pattern could match beneath it — does not refuse the push.
- The broker holds the request open and raises a `push_content` approval for an admin, then forwards the buffered bytes unchanged if it is approved.
  - A held push over 1 MiB is not kept. After approval, retry the same push. If Git asks you to resend a large push, send it once more.
- A deny match always wins: a path both lists match is refused and nothing is asked.

- **Admins decide, members do not** — not even on their own run.
  - A member approving their own run's workflow-file edit is the exfiltration the rule exists to stop, so the member gate answers them the same `404` any other non-egress kind gets.
  - A decision carries no `decision_scope` (`400` if one is sent): an approval covers exactly the commits it names.
- **An unattended run does not hold by default.**
  - A run with a task and nobody driving it (not `interactive`) has nobody at the keyboard, so a review match is refused at once (`brokered:git:push-held-unattended`) and no approval is raised.
  - Git prints the refusal as a remote rejection that names the paths and how to land them.
  - The control plane refuses such a raise as well.
  - **It can wait, if the policy says so.** `push_rules.hold_unattended` takes three values:
    - not set: the push is refused, as above, unless the policy inherits `hold` from its ceiling. It inherits the ceiling's value only when the policy sets no `push_rules` and the ceiling sets a push rule other than `hold_unattended` and `hold_seconds`; a policy with push rules of its own keeps its own value;
    - `hold`: a review match raises a `push_content` approval and the push waits for an approver's decision, up to `hold_seconds` (at most 600 s), as on an interactive run;
    - `refuse`: the push is refused, as above.
  - An organisation or a unit can refuse it in its ceiling, and then no policy below can hold. A policy whose ceiling says nothing may hold.
  - A hold that runs out stays pending until the request expires or the run ends. The push is refused; after approval, retry it as above.
  - The control plane admits the raise only when the run's effective policy says `hold`; otherwise it is refused `403` `push_content_unattended`.
  - The macOS VM refusal of holding tool rules is unchanged.
  - Without the knob, land such a push by removing those paths from it or by running the task interactively so an approver can decide it.
- **A push that removes a file at a review path is held, on GitHub and Azure DevOps.** That means deleting it, renaming it out, or replacing a directory or parent at or above the pattern with a file. `WARDYN_PUSH_HOLD_REMOVALS` is on by default since 0.11.0; set it to `false` and a removal passes on every forge.
  - An attended run waits for an approver. An unattended run is refused, unless its `push_rules.hold_unattended` is `hold`, and then it waits as an attended one does (above).
  - With the switch off, these rules judge only what a push introduces, so the forge's own branch policy is what protects the file. A `**` pattern still holds a push that replaces the directory itself with a file.
  - On any other forge a removal passes, whatever the switch says.
  - A GitHub force-push that rewinds the branch and removes a review-path file is held. A branch the push creates has no tip to compare with, so nothing is removed from it.
  - A `git_pat` remote the broker cannot read is held, or refused on an unattended run, as a push whose paths could not be worked out. That is an Azure DevOps remote not spelled `<project>/_git/<repository>`, such as a `_git/_full/` form, or any Azure DevOps Server remote.
  - On such a remote every push that moves an existing branch (a ref under `refs/heads/`) is held, whatever it changes, or refused when the run is unattended and its `hold_unattended` is not `hold`.
  - The server sends the setting only to a run with review paths, in its policy or a push rule set. A revive of a run stored without it sends it too, including a run dispatched before 0.11.0. The organisation refuses such a run on a runner older than 0.10.4 (`runner_proxy_setting_unsupported`), and no other run is affected.
- **On Azure DevOps a review pattern holds only a push that touches a matching path.**
  - What the pack does not carry is compared through the Git REST API, so a new branch that touches no matching path goes through, on an unattended run too.
  - When the comparison cannot be made, the push is still held or refused. Git prints the refusal as a remote rejection. It says the paths could not be worked out on this lane, and why, rather than that the push touches them. The listed paths are what could not be cleared. The audit row is the same `brokered:git:push-held-unattended` or `brokered:git:push-held`.
  - An approved push over 1 MiB, whatever its paths, is refused as `brokered:git:push-held-resend`.
- **The hold lasts `hold_seconds`** (default 120, at most 600).
  - git waits on the open request — it only gives up early if `http.lowSpeedLimit` and `http.lowSpeedTime` are set.
  - Past the hold the push is refused and the request stays in the console; pushing the same commits again waits on that same request rather than raising another.
- **What an approval covers.**
  - The approval's `requested_scope` is `{"repo","branch","acts_as","acts_as_kind","acts_as_label","paths","paths_total","commits","updates","paths_digest"}`: the repository as the run's grant names it (`github.com/<owner>/<repo>`, or `<host>/<path>` on the `git_pat` lane — `dev.azure.com/<org>/<project>/_git/<repo>` for Azure DevOps); the ref the push updates (several are joined by `, `);
  - the credential it authenticates with, as `<grant kind>:<grant id>`, and — set by the control plane from the run's own grants, never taken from the sidecar — which lane that credential is (`acts_as_kind`: `github_app`, `git_pat` or `ado_entra`)
  - and whose it is (`acts_as_label`: the run's owner for the GitHub App and for a `git_pat` whose secret is in the owner's own namespace, `operator` for the operator's shared secret);
  - the first ten matched paths, sorted, and how many matched in all; the object ids the push sets its refs to, sorted;
  - each ref paired with the object id it is set to (`updates`, sorted by ref, all zeros for a delete); and a SHA-256 over **every** matched path, sorted and NUL-terminated.
  - The scope is the dedup key — two identical pushes are one request.
  - With `WARDYN_PUSH_HOLD_CANONICAL_REPOS` on (off by default), a `git_pat` push to github.com names its repository lowercased and without `.git`, so `Owner/Repo.git` and `owner/repo` are one request; other forges keep the path git sent.
  - Commits are content addresses, so a retry git repacks carries the same commits in different bytes and is let through on the approval already given.
  - The key is the whole scope: the same commits pushed
    - to another repository or branch, or
    - to the same branches in a different assignment (commits swapped between refs, a ref deleted instead of set),
    - are a new request and are held again.
  - A request raised before `updates` existed matches no push the broker makes, so such a push asks afresh.
  - A denial sticks for the rest of the run: the same push is refused without asking again.
  - A request that expires or is cancelled undecided is forgotten, and the next push of those commits asks afresh.
- **Bounded.** At most 16 pushes are held at once and 256 different pushes are remembered per run; past either the push is refused.
- **Where it applies.**
  - Wherever a deny path would refuse:
    - the GitHub App lane,
    - the `git_pat` lane (GitHub, GitLab, Azure DevOps over a PAT), whatever either lane's branch switch says,
    - and the Azure DevOps **Entra** lane (`/wardyn/git/` for a host the run's per-person Azure DevOps grant covers), where the rules run before the capability check —
    - nobody is asked for `code_write` on a push the rules refuse.
  - There the card's `acts_as_kind` is `ado_entra` and its label is the person whose sign-in the push uses.
  - The lane's REST door holds the same way — see **Every door, not only git's**.

- `deny_new_executables` refuses a file executable in the pushed tree that the carried parent tree held not executable, or not at all (`gitpack.Change.BaseMode`).
  - Any regular-file mode with the user-execute bit counts, since git checks it out executable.
- Without that tree, the forge must show the path executable, or a directory unchanged, in any commit the push builds on. That is any parent of a pushed commit already in the history of the default branch or of a branch the push updates.
  - So a path executable in any such commit, a merge parent included, may stay executable or become executable again, and its content is not judged, as with an edit to an existing executable. The exception is a parent tree the push carries that held it not executable, which the first bullet refuses.
  - A lane whose forge cannot be read refuses nearly every push.
- A symlink or a submodule pointer is not an executable file; what a submodule brings in is not judged.
- The Azure DevOps REST door refuses every content push while it is on: a REST push names no file modes.
- `max_file_size_mib` decides with `gitpack.Change.Size()`, which returns `(bytes, known)`, so a bare comparison against a limit does not compile.
- A size the pack does not carry (a submodule pointer, an unchanged file on a second push) is cleared against the forge or refused.
- The forge can be read only on github.com and Azure DevOps:
  - on any other `git_pat` host the rule refuses every push that builds on history, because every file the push did not itself change has no size the broker can learn,
  - and a size-only rule also refuses the Azure DevOps REST content routes that name no paths.

> [!NOTE]
> **Unenforceable is a warning, not a refusal.** `push_rules` is enforced only on the brokered lanes (`github_token`, `git_pat`) — git's own SSH transport has no broker seam.
>
> - A policy that sets `push_rules` while `ssh_key` is the run's **only** git-capable grant is legal (never a `422` at write time) but the rules cannot be enforced.
> - `deny_all` is the exception: a run that sets it and holds an `ssh_key` is refused at start (`push_deny_all_ssh_key`), since it would promise a refusal SSH can go around.
> - The policy's risk grade (`composer.Grade`, shown by the Policies screen's safety meter and returned by preflight as `risk_assessment`) surfaces that as a **medium**-risk item so the operator is told rather than blocked.
> - An all-zero `push_rules: {}` — nothing in `deny_paths` or `require_review_paths`, `max_inspect_pack_mib` and `max_file_size_mib` `0`/absent, `deny_new_executables` and `deny_all` `false` — reads as **absent** (a `hold_seconds` with no review path to hold for does not count), the same as `null`.
> - It never survives an operator ceiling into a member's clamped spec, and never grades the warning above.

**Clamped as a floor, not a bare merge.**

- An operator ceiling's `push_rules` is inherited wholesale by a proposal that sets none, and unioned into one that does.
- That is `deny_paths` and `require_review_paths` by **exact string**, never case- or whitespace-folded (a git path is case- and space-sensitive on Linux, unlike a DNS name).
- So a member re-typing the ceiling's own entry in different case adds a second entry rather than silently dropping the operator's.
- A ceiling that sets none leaves a proposal's own `push_rules` untouched — this field only narrows, so there is nothing here for a silent ceiling to protect against.
- When both set `max_inspect_pack_mib`, `max_file_size_mib` or `hold_seconds`, the smaller one applies.
- For `max_file_size_mib` that is the smaller **non-zero** value, so a proposal can neither raise a ceiling's limit nor turn it off with `0`, and a ceiling's `deny_new_executables: true` or `deny_all: true` cannot be switched off.

| Field | Type | Default | What it does |
|---|---|---|---|
| `deny_paths` | `[]string` | `[]` | Path patterns (e.g. `.github/workflows/**`) refused in a push — see **Pattern language** above; each entry is at most **256 bytes** and the list has no count cap. See [`deny_paths`](#deny_paths). |
| `max_inspect_pack_mib` | `int` | `0` | Caps how much of an incoming push the broker buffers before refusing it as too large. |
| `max_file_size_mib` | `int` | `0` | Refuses a push that introduces a file larger than this many MiB; `0`/absent is **off**, bounded to **0..32** at write time. A deny, like a `deny_paths` match. See [`max_file_size_mib`](#max_file_size_mib). |
| `deny_new_executables` | `bool` | `false` | Refuses a push that adds an executable file or makes a file executable. An edit to an executable passes unless a parent tree the push carries held it not executable; see [`push_rules`](#push_rules--pushrulesspec). `false`/absent is **off**. |
| `deny_all` | `bool` | `false` | Refuses every push to every remote before it is read: content, ref updates and deletes, and Azure DevOps REST repository writes. Reads pass. A meet ORs it and a ceiling's `true` is kept. Read-only and Sealed set it. |
| `require_review_paths` | `[]string` | `[]` | Path patterns whose match **holds** a push for an admin's `push_content` decision instead of refusing it — see **Held for review** above. |
| `hold_seconds` | `int` | `0` | How long a held push waits for its decision before it is refused. `0`/absent means **120**. Bounded at write time to **0..600**, the proxy's own hold ceiling, which also clamps a stored value past it. |
| `hold_unattended` | `string` | `""` | What a `require_review_paths` match does on an **unattended** run: `hold` waits for an approver, up to `hold_seconds`; `refuse`, or absent from the effective rules after inheritance (above), refuses at once. In a ceiling, `refuse` forbids `hold` below it. |

- `max_inspect_pack_mib`: `0`/absent means **32 MiB**, deliberately below the maximum an operator may author so that raising the ceiling — the stated remedy for a `413` — is available. Bounded at write time to **0..64**.
- `deny_all`:
  - `deny_all` is enforced where Wardyn brokers the traffic. Wardyn refuses unbrokered connections to the code hosts it knows, on any port.
  - A code host allowed as a plain domain on a self-hosted forge Wardyn doesn't know is a tunnel, and a token kept as an environment or file secret can push through it.
  - Known code hosts: `github.com` with its `api.`, `uploads.`, `gist.` and `ssh.` hosts, hosted Azure DevOps (not `marketplace.visualstudio.com`, the extension gallery), the site's SCM hosts and Git provider rows, and each `git_pat` and `ssh_key` grant's host.
  - A wildcard, `allow_all_egress` or a first-use approval does not reopen one.
  - Signing in to a known code host in the desktop browser is refused too, since a code host's web pages can commit.
  - With an environment or file secret on the run, Review adds: "A push token you add as a secret could still push to a code host Wardyn doesn't recognize, if this run can reach it."
- `require_review_paths`: Same pattern language and the same per-entry write-time checks as `deny_paths` (256 bytes, valid UTF-8, no control character, no leading or trailing whitespace, no empty/`.`/`..` segment), and likewise no count cap. A `deny_paths` match wins.

### Azure DevOps Entra

- The REST gate on `dev.azure.com` / `<org>.visualstudio.com`.
- **Git Pushes - Create** (`POST …/_apis/git/repositories/{repo}/pushes`) is read path by path — every `commits[].changes[].item.path`, and `sourceServerItem` for a rename — and denied, held or passed exactly like a git push.
- Every other route that puts content on a branch without naming its paths is **refused** (`brokered:git:push-uninspectable`) while the run has push rules:
  - an import request; a server-side commit, merge, cherry-pick, revert or suggestion; a fork sync; an annotated tag;
  - Update Refs pointing a ref at a commit; a pull request completed or set to auto-complete, whether created that way or updated to it;
  - a wiki page (a wiki is a git repository); a TFVC check-in.
- The route is judged on its **effective** method (`X-HTTP-Method-Override` applied): a push or any of those routes reached with another write verb is refused as well.
- A REST push body the gate cannot read whole — a repeated key, a change with no path,
  - a path with an empty, `.` or `..` segment or a backslash, one over the 256 KiB the gate peeks —
  - is refused the same way.
- Push the change with git instead.

### `deny_paths`

- Path patterns (e.g. `.github/workflows/**`) refused in a push — see **Pattern language** above.
- Each entry at most **256 bytes**, valid UTF-8, no NUL or other control character, and no leading or trailing whitespace; rejected (`400`) at write time.
- **No count cap** — deny-only lists narrow rather than widen, the same stance `denied_domains` takes,
  - A clamp-merged list can legitimately exceed what either the operator's ceiling or the member's own proposal authored on its own.
- The matcher therefore bounds its own work instead of assuming the list is short:
  - A list long enough that matching it against a push would not finish in bounded time refuses that push (`brokered:git:push-uninspectable`) rather than being ground through.

### `max_file_size_mib`

- Refuses a push that introduces a file larger than this many MiB.
- `0`/absent is **off**.
- Bounded at write time to **0..32**, the most a pack can carry.
- A file whose size the pack does not carry is cleared against the forge like a matched entry (see the refusals above)
  - and refused, as "size not carried by the pack", when it cannot be shown unchanged;
  - on a connection whose code host cannot be read (every host but github.com and Azure DevOps), a file the push does not carry is refused when Wardyn cannot establish its size;
  - so the push is refused whatever the sizes;
  - use a supported connection or change the size rule: set it to `0` on that lane, or push through a GitHub or Azure DevOps lane.
- A complete clone does not help: git never sends objects the remote already holds.
- A file past `max_inspect_pack_mib`, or past `internal/gitpack`'s own compiled-in ceilings, is refused as too large before this rule sees it.
- A deny, like a `deny_paths` match (`403`, `brokered:git:push-rules`).


## `llm_inspection` — `LLMInspectionSpec`

- A guardrail and visibility layer, **not** exfiltration prevention (see [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) §5.1).
- Omitting the block, or `mode: "off"`, is off.
- **Author names, never values.** `workspace_secret_names` is the field you set — `workspace_secret_values` is not an authoring surface at all.
- `validatePolicySpec` refuses a non-empty value here on every policy write (stored, inline, or `WARDYN_DEFAULT_POLICY`), so a raw secret value can never enter a policy row.
- Dispatch alone resolves names→values, in memory, on the ephemeral copy of the spec handed to the proxy sidecar.
- Every other copy (the stored row, a `GET /policies` response, a compose/profile proposal, the `run.policy.resolve` audit event) carries names only, with `workspace_secret_values` redacted to a count if it ever appears at all.

| Field | Type | Default | What it does |
|---|---|---|---|
| `mode` | `string` | `off` | `off`, `alert` (scan + audit, forward unchanged), or `block` (a qualifying finding refuses the request). When not off, at least one detector — a `detect_*`, a sidecar URL, or `classified_markers` — must be enabled. |
| `workspace_secret_names` | `[]string` | `[]` | Operator-declared secret **names**, resolved against the at-rest secret store; a reserved platform-internal name is refused at write time. See [`workspace_secret_names`](#workspace_secret_names). |
| `workspace_secret_values` | `[]string` | `[]` | **Not settable on a policy write** — populated internally by dispatch from `workspace_secret_names` and, with `detect_secrets` on, the placed `env_secret` and `file_secret` values, only in memory, only for the proxy sidecar. |
| `detect_secrets` | `bool` | `false` | Exact match against the resolved `workspace_secret_names` corpus and every `env_secret` and `file_secret` value placed in the run. See [Placed secrets](#placed-secrets). |
| `detect_secret_patterns` | `bool` | `false` | Regex catalog of well-known secret *formats*, Wardyn's and gitleaks v8's; the generic ones are report-only (`info`). Higher precision than entropy; false-positives on example keys. |
| `detect_entropy` | `bool` | `false` | Shannon-entropy detector. High false-positive rate in code; emits medium severity so a strict `block_min_severity` can exclude it. |
| `detect_pii` | `bool` | `false` | Best-effort regex/Luhn PII detector, with misses and false hits. Its findings block in `block` mode: e-mail and phone are `low`, SSN, card and IBAN `medium`. A `block_min_severity` of `high` only records them. |
| `detector_sidecar_url` | `string` | (unset) | Out-of-process detector URL the proxy POSTs each span to; its host must also be in this same policy's `allowed_domains` (or `allow_all_egress`). See [`detector_sidecar_url`](#detector_sidecar_url). |
| `detector_sidecar_format` | `string` | (unset) | `presidio` makes `detector_sidecar_url` an unmodified Presidio analyzer's `/analyze`. Unset is Wardyn's own format. It needs `detector_sidecar_url`, and in `block` mode a `block_min_severity` of `medium` or higher. See [`detector_sidecar_url`](#detector_sidecar_url). |
| `classified_markers` | `[]string` | `[]` | Literal markers (`INTERNAL ONLY`, `CONFIDENTIAL//NOFORN`) whose presence flags a classified-content leak. Case-insensitive substring match. |
| `scan_attachments` | `bool` | `false` | Decode and scan base64 image/document attachment bytes. Off by default: binary, large, high-FP. |
| `inspect_forward_egress` | `bool` | `false` | Extend inspection from the LLM routes to the generic plaintext-HTTP forward path. HTTPS connectors tunnel via opaque CONNECT and stay uninspected unless MITM'd. |
| `max_scan_bytes` | `int` | `1048576` (1 MiB) | Cap on a single scanned span. A larger span is skipped fail-open and recorded. Negative is rejected. |
| `on_scanner_error` | `string` | `pass` | `pass` (fail-open, the request still flows) or `block` (fail-closed in block mode). |
| `require_inspectable_llm` | `bool` | `false` | Refuse to schedule a run whose LLM transport is opaque: Bedrock (SigV4 or bearer), or a harness on the OpenAI Responses route (`codex-cli`). A Claude subscription is inspectable. Requires `intercept_tls`, for a runtime guarantee. Default only warns. |
| `intercept_tls` | `bool` | `false` | Opt the run into TLS-MITM of opaque CONNECT tunnels to known LLM hosts, making the subscription-OAuth path inspectable. |
| `block_min_severity` | `string` | `low` | Minimum finding severity that blocks in `block` mode: `info`, `low`, `medium`, `high`, `critical`. `info` also blocks report-only findings. |

- `workspace_secret_values`: Never stored, never read back, never logged (a stray value is redacted to a count wherever the spec is otherwise echoed). Values shorter than the masking floor are ignored.
- Rerouting keys: a model call whose body carries `fallbacks`, `models`, `context_window_fallbacks`, `content_policy_fallbacks`, `router_settings_override` or `preset` is refused in `block` and logged in `alert` (`scan:reroute-keys`), before the scan and on the Responses routes. A body that cannot be read for them is refused in `block` and logged as `unparsable` in `alert`. A route set to `inspection: gateway` is not checked.
- `intercept_tls`: The control plane provisions a per-run CA: the private key goes only to the proxy sidecar, the sandbox trusts only the public cert. Adds a CA trust dependency inside the sandbox (threatmodel §5.1a).

### `workspace_secret_names`

- Operator-declared secret **names**, resolved against the at-rest secret store.
- This is what you author — the storable form of the detection corpus.
- A name is not sensitive the way a value is, so it round-trips through a stored policy, a proposal and an operator's read.
- A member's read of a policy strips these names (`redactSpecForUser`, [`internal/api/policies.go`](../internal/api/policies.go)).
- A **reserved platform-internal name** (`wardyn-signing-key`, `wardyn-session-key`, the harness OAuth blobs, the resident AWS SigV4 secrets, every per-person model-provider credential `wardyn-provider-*`) is refused at write time and skipped at dispatch —
  - resolution puts the value in the proxy sidecar, so this field is a credential sink and takes the same reserved-name guard every other sink does.

### Placed secrets

- With `detect_secrets` on, the corpus also holds every `env_secret` and `file_secret` value placed in the run, a component's included.
- It matches the whole value only: single-line values, and multi-line values only when pasted verbatim. A value under 8 bytes is not checked.
- A non-secret value, such as a region or a public URL, does not belong in an `env_secret`: a `block`-mode policy would refuse a prompt that quotes it.
- A finding carries no value and no name. The redacted count in `run.policy.resolve` leaves out `file_secret` values.

### `detector_sidecar_url`

- Out-of-process detector the proxy POSTs each span to, such as a Presidio analyzer you run ([setup](operations/model-gateways.md#presidio-as-the-detector)).
- Must be an `http(s)://` URL **whose host is also in this SAME policy's `allowed_domains`** (or `allow_all_egress`).
  - This is an operator allowlist, not a bare scheme check, since the sidecar is dialed proxy-side with span text on a surface the sandbox's own confinement class never bounds.
- A sidecar error respects `on_scanner_error` like any other scanner error: with `pass` the request flows, so set `block` when an outage must block it.
- `detector_sidecar_format: presidio` sends `{text, language: "en", score_threshold: 0.5}` to the URL as given (use the full `/analyze` address) and names no entities, so the analyzer's own recognizers decide.
  - Names, locations, organisations, nationality, religious and political groups, dates, URLs, UUIDs, MAC and IP addresses and US driver licences are `low`. Other entities are `high` from a score of `0.85` and `medium` below it. A hit is category `pii`, detector `sidecar:<entity type>`.
  - A reply that is not an array is a sidecar error.
  - A layer cannot change the format its ceiling sets: `Clamp` keeps the ceiling's, and `Leq` refuses a different one.


## `resources` — `ResourceLimits`

- A zero or omitted field means "platform default".
- Dispatch fills conservative defaults so **every** run is capped even under a policy that sets nothing.

| Field | Type | Default | What it does |
|---|---|---|---|
| `cpu_millis` | `int` | `2000` (2 vCPU) | Milli-CPU cap. |
| `memory_mib` | `int` | `4096` | Hard memory cap, MiB. |
| `pids_limit` | `int` | `512` | Max processes/threads — the fork-bomb guard. A Linux VM run refuses a policy that sets it. |
| `disk_mib` | `int` | the pool's or server's default, else none | Main-drive size, MiB. A size the policy writes is a requirement: `overlay2` needs `xfs` with `pquota`, `btrfs`/`zfs` enforce it, other drivers run UNCAPPED with a warning, and Kubernetes enforces it by eviction. See [`disk_mib`](#disk_mib). |

### `disk_mib`

- Writable-storage cap, MiB.
- Best-effort, and what that means splits three ways by driver.
- **`overlay2` needs an `xfs` backing filesystem mounted with `pquota`** — the driver's own contract, not a Wardyn rule:
  - Docker's CLI reference states the `size` option "is only available if the backing filesystem is xfs and mounted with the pquota mount option", and `ext4` is **not** supported by it
  - (overlay2-over-ext4 is nonetheless the default on Docker Desktop/WSL2 and stock Ubuntu/Debian).
- On such a host Wardyn hands the daemon the `size` option anyway and wardynd logs the xfs requirement first,
  - so a run whose policy sets `disk_mib` is **refused by the daemon at create** instead of starting without the cap its policy promised.
  - That is deliberate: a promised cap must not silently evaporate.
- `btrfs`/`zfs` enforce it natively.
- A Linux VM run refuses a policy `disk_mib`, since its disk is not capped; a requested size runs with a warning.
- On a driver that cannot take a `size` option at all (`vfs`, `fuse-overlayfs`, …) **Docker warns and a soft size proceeds UNCAPPED** — `applyDiskQuota` returns without setting `StorageOpt`. A size the policy writes is refused before then (below).
- **On Kubernetes the cap is enforced by EVICTION**: `disk_mib` becomes the agent container's `resources.limits[ephemeral-storage]`
  - (with a small fixed 256Mi request rather than the cap — a node short on allocatable ephemeral storage can newly reject the pod),
  - and the kubelet — which measures periodically rather than refusing the write — kills the pod over the limit,
  - so the run fails with `Evicted: Pod ephemeral local storage usage exceeds …`, naming it.
- That is `eviction`, not a filesystem quota: in-flight work is lost and the agent never sees `ENOSPC`.
- **A size the policy writes differs from a requested or default one on that non-xfs overlay2 host**:
  - a request's `resources.disk_mib`, or the pool's or server's default, is a soft size: the run proceeds UNCAPPED with a warning.
  - A `disk_mib` the run's policy writes keeps the refusal described above, and the request may only lower it.
  - Where the runner reports it cannot cap disk, such a run is refused at Review and create: `main_drive_unenforceable`.
- **Preview parity:** `POST /runs/preflight` and New Run's Review show the number the run will actually get (`main_drive`),
  - computed by the one expression create and dispatch use: the request, else the policy's size, else the default, cut to the strictest of the pool, both organisation and profile maximums.
  - A run with a cap and no default gets the cap, as a soft size.
- The effective number is always on the run's `run.policy.resolve` audit event.
