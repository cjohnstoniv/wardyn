# Wardyn Pluggable Components

- Wardyn's thesis is that **identity, controls, and audit are the product; the substrate is a pluggable commodity.**
- In practice that means every major subsystem sits behind an interface (a *seam*), Wardyn ships a blessed default it tests with,
  - and a competing component can be swapped in behind the same seam — held to the same conformance contract.
- This document is the standard: how a seam works, how to add an implementation, and the blessed-default-vs-alternate matrix per subsystem.

---

## 1. The standard

- **Shipped versus recommended.**
  - The *shipped out-of-box default* and the *recommended production default* are kept as **two columns** below, and for every seam `/healthz.components` (signed in) covers — exactly `identity`, `secret_store`, `recording`, `policy_engine`, and `sandbox` —
  - it reports the **running** impl in `components.<seam>.selected`, plus `available` and `source` —
  - the recommended-production column lives in the matrix below and [ROADMAP.md](../ROADMAP.md), because a runtime endpoint reports runtime facts (see §2 step 5).
  - A row that recommends SPIRE does **not** mean the running binary is SPIRE.
  - It means SPIRE is the standard Wardyn recommends converging to, and the seam + a conformance suite are ready to hold an implementation to contract when it lands.
  - Until then, `selected` is what you are running, and `/healthz` says so.

- A pluggable seam in Wardyn has five parts.
- Four seams implement all of parts 1–4 today — identity, secret store, recording, and the confinement substrate ([`internal/runner/substrate/registry.go`](../internal/runner/substrate/registry.go); its `docker` impl self-registers under `-tags docker`).
- The rest carry the per-row "Seam status" in §3:

1. **An interface** (`identity.Provider`, `secretstore.Store`, `recording.Store`, `runner.Runner`/`substrate.Substrate`, …) — the contract the control plane talks to.
   - Most carry a `Name()` method so the running impl is self-describing.
   - (Some extension points — audit sinks, content detection — are interfaces too but are wired through config, not a registry; see §3.)
   - One documented quirk, not a bug: `orchestrator.Orchestrator` (which implements `runner.Runner` over one or more `substrate.Substrate`s) reports the literal string `"orchestrator"` from `Name()` — and so from `/healthz`'s `runner` field — only when it wraps MORE than one substrate at once;
     - wrapping exactly one (today's only real path: `WARDYN_RUNNER`/`-runner` selects a single substrate name, so `buildRunnerFromFlags` always constructs the orchestrator with exactly one) reports THAT substrate's own name instead, e.g. `docker` or `k8s`.
   - A `-tags docker,k8s` build registers both substrates as *selectable*, but `WARDYN_RUNNER` still names only one at a time.
   - Multi-substrate wiring is a capability the orchestrator's constructor has (`New(substrates ...substrate.Substrate)`), not a shipped deployment shape, so `"orchestrator"` is unreachable via any flag/env combination today.
2. **A registry** built on the shared `internal/component.Registry[C]`: a name→constructor map with default resolution and duplicate-name detection (one tested implementation, reused by every seam).
3. **A typed `Deps` struct** per seam — the platform primitives a constructor may use (a pool, a signing key, a directory).
   - Impl-specific config is NOT carried on `Deps`: an implementation reads its own `WARDYN_*` env inside its constructor, the way the docker substrate reads `WARDYN_INTERNAL_NETWORK` / `WARDYN_RECORDING_MOUNT` in [`internal/runner/docker/register.go`](../internal/runner/docker/register.go).
   - So an alternate configures itself without changing `Deps` at all.
4. **Self-registration**: each implementation calls `Register(name, ctor)` from an `init()`, so a blank import (`_ "…/secretstore/pg"`) makes it selectable.
   - The registered default name maps to the current built-in, so an unset selector reproduces today's behavior exactly.
5. **A conformance suite** (`<seam>test.RunConformance(t, factory)`) that ANY implementation — the blessed default and every alternate — must pass.

- **The blessed-vs-registered distinction is load-bearing:** registration makes an impl *selectable*; it is only **blessed** once it passes its seam's `RunConformance` suite.
- That is what makes a "recommended production default" a falsifiable engineering promise rather than a marketing claim.
- **Selection convention:** every **registry-backed** seam selects via a `WARDYN_<SEAM>` env var (CLI flag default < env var < explicit flag, via the `flagEnv` helper).
- Defaults reproduce today's behavior; no flag flip changes runtime behavior on its own.

> [!WARNING]
> **Not every seam is registry-backed, and this rule used to claim they all were.**
> - `egress.Evaluator` has a real interface AND a conformance suite and two implementations, `builtin` and the embedded OPA engine, but **no registry**: the selector is `WARDYN_POLICY_EVALUATOR` (`builtin` or `opa`), read by each `wardyn-proxy` at start.
> - `/healthz` reports `policy_engine: {selected: "builtin"}` with no `available` list: that is wardynd's own seam. A proxy running OPA says so on its decision rows (`policy_version`).
> - An interface plus a conformance suite is a real head start on pluggability.
> - It is not the same thing as a swappable seam, and the difference is exactly what this document exists to keep straight.

> [!IMPORTANT]
> **Security invariants stay above every seam.**
> A pluggable policy engine, egress gateway, or confinement substrate may **never** weaken Wardyn's non-negotiables: default-deny + the private-IP guard, first-use approval, proxy-side credential injection, L0 gatewayless egress, and fail-closed confinement gating.
> The guard's one lift is an admin-declared `internal_hosts` entry. These run in the control plane / proxy *around* the seam, not inside it.

---

## 2. How to add a component

1. Implement the seam interface.
2. `Register("<name>", <constructor>)` from your package's `init()`.
3. Make it pass `<seam>test.RunConformance` (a 3-line `_test.go` calling the suite).
4. Add a row to the matrix below.
5. For the registry-backed seams — identity, secret store, recording, confinement substrate, and **only** those four; `policy_engine` is NOT among them — it appears in `/healthz.components.<seam>.available` (signed in) automatically (`<seam>` ∈ `identity`, `secret_store`, `recording`, `sandbox`)
   - and is selectable via that seam's selector env var — `WARDYN_IDENTITY`, `WARDYN_SECRET_STORE`, and `WARDYN_RECORDING_STORE` respectively
   - (the substrate selects via the `-runner` flag / `WARDYN_RUNNER`;
   - a build-tag-gated impl like the OCI substrate registers — and thus appears — only in builds that compile it, so a tagless binary honestly advertises `sandbox.available: []` and fails closed on `-runner docker`).
   - Seams **without** a registry are wired through their own config knobs and surface elsewhere at runtime, not in `components`:
     - the LLM gateway and content detection are builtin (proxy-side), audit sinks via `WARDYN_AUDIT_SINKS` (boot log), eBPF ground-truth via `/healthz.ebpf_groundtruth`, and per-class substrate runtimes via `/healthz.confinement_substrates` (signed in).

- For the **policy-evaluator**, **egress-gateway**, and **confinement-substrate** seams, also honor the security rules:
  - the evaluator's verdict cannot relax the IP guard / approval FSM;
  - a gateway forwarder is invoked only *after* allow + IP-vetting and its own endpoint must be allowlisted + IP-vetted;
  - a substrate must preserve L0 (the agent's sole egress is the wardyn-proxy endpoint) and fail closed when a demanded class cannot be enforced.

---

## 2b. Which layers can be swapped

- An agent-sandboxing platform decomposes into four layers, and the question an architecture review actually asks is which of them you can swap:

| Layer | Wardyn today |
|---|---|
| **Physical sandbox** — the isolation boundary | **Genuinely pluggable.** See [below](#physical-sandbox). |
| **Ingress / egress controls** | **Split, and the halves differ.** See [below](#ingress--egress-controls). |
| **LLM gateway** | **Hard-wired.** A `custom_endpoint` provider can point at LiteLLM, Portkey or OpenRouter: [setup](operations/model-gateways.md). See [below](#llm-gateway). |
| **MCP / tool gateway** | **Hard-wired, Wardyn-built.** The proxy's MCP broker governs the MCP servers a run attaches; there is no swap point. See [below](#mcp--tool-gateway). |

- **One of four is genuinely pluggable.**
- The strongest thing to say here is the first row: *two implementations, one conformance contract, both enforced in CI* —
  - The suite runs with different options on each. The Kubernetes driver declares no structural egress, and only the Docker server suite passes a name-lookup probe, so `L0StructuralEgress` and `DNSAudit` skip on Kubernetes, where NetworkPolicy cases check egress instead. [The runtime contract](RUNTIME-CONTRACT.md#the-swap-proof) lists the differences.
  - which is a materially stronger claim than "we have an interface", and it is the only one of the four that has earned it.

### Physical sandbox

- **Genuinely pluggable.**
- `substrate.Substrate` has **two independently-built implementations** — Docker and Kubernetes — held to **one** conformance contract, and both are run in CI against a live daemon and a real kind+Calico cluster.
- Inside the Docker substrate there is a second, cheaper swap point: `WARDYN_CONFINEMENT_MAP` pins a different OCI runtime per confinement class (runc / gVisor / Kata / sysbox).
- So the isolation *technology* changes with no new substrate at all.

### Ingress / egress controls

- **Split, and the halves differ.**
- The *decision* is a seam — `egress.Evaluator`, with a conformance suite — with two implementations and an env selector, no registry (see [the standard](#1-the-standard) and [the embedded OPA engine](#egress-policy-the-embedded-opa-engine)).
- The *enforcement point*, the `wardyn-proxy` sidecar, is **not** swappable:
  - a replacement would have to reimplement credential minting, the approval channel, recording upload, the git broker, the LLM routes, decision-log streaming, run-token handling and the MITM CA.
- There is no published contract for that, and there should not be one yet.
- Ingress is three hard-wired lanes (browser attach, SSH, UI relay) sharing one primitive, `ExecStream`.

### LLM gateway

- **Hard-wired.**
- The provider hosts are string constants in [`internal/egress/proxy/local_routes.go`](../internal/egress/proxy/local_routes.go); there is no swap point.
- What already ships on that path is real and often mistaken for less:
  - proxy-side credential injection so the key is never resident, TLS-MITM of the CONNECT tunnel, and outbound content inspection whose coverage is reported honestly per endpoint rather than assumed.

### MCP / tool gateway

- **Hard-wired, Wardyn-built.** The proxy's MCP broker ([`internal/egress/proxy/mcp_broker.go`](../internal/egress/proxy/mcp_broker.go)) is the only way a run reaches the remote MCP servers attached to it.
  - A `tools/call` for a blocked tool is refused.
  - A tool set to `approve_each` waits for a person, who sees the exact arguments.
  - Blocked tools are left out of the tool lists the server returns.
  - A tool whose description changes after the run first listed it is left out of the list and its calls are refused ([POLICIES.md](POLICIES.md), MCP tool pins).
  - The server's credential is added by the proxy.
- There is no seam to replace the broker.
- It is per run and does not federate servers.
- `cmd/wardyn-toolgate` is a different thing: a single-tool stdio server that relays one harness's own permission prompt into Wardyn's approval FSM.
- Tool-call traffic that bypasses the proxy is not intercepted.

### An external AI gateway (for example agentgateway)

- An AI gateway such as [agentgateway](https://agentgateway.dev) runs **beside** Wardyn, never instead of it.
- The gateway sees only the traffic sent to it. Wardyn confines the run and sees every connection it makes, so `wardyn-proxy` stays the enforcement point.
- **Model traffic.**
  - Set a provider's `base_url` (Settings → Model providers) to the gateway's `https://` route for that provider, and add the gateway host to the policy's `allowed_domains`. See [Internal model gateway](OPERATIONS.md#internal-model-gateway).
  - For agentgateway and Claude Code, that is a route serving `/v1/messages`, with a passthrough for the other paths the harness calls.
  - Wardyn still injects the person's credential, inspects the request on the endpoints it covers (above) and records the call.
  - A gateway that holds its own provider key replaces that credential on the way out. A subscription sign-in token passes through.
  - The gateway adds what an organisation sets once for every caller: provider routing and failover, rate limits and its own logs.
- **MCP servers.**
  - Wardyn's MCP broker is per run and does not federate servers (above). A gateway can put many remote MCP servers behind one host, and hold or exchange a credential for each of them.
  - Allow that host in the run's egress policy. A gateway on a private address named by hostname also needs an `internal_hosts` entry in site config; an exact literal IP in `allowed_domains` is honoured on its own. Wardyn then governs whether a run reaches the gateway at all. The gateway decides which tools a caller gets.
- **Before you set it up.**
  - A Claude subscription provider's `base_url` sends each person's sign-in token to the gateway on every call. That makes the gateway a trust decision for the people who connect.
  - The gateway sees `wardyn-proxy` as its caller. Unless a provider opts in, Wardyn adds no run or person identity. The harness's own headers pass through, except credential-shaped ones, which Wardyn strips before it injects the credential.
  - A provider can opt in to run identity: a signed token in `X-Wardyn-Identity` naming the person, the run and the runner, and a call id in `X-Wardyn-Call-Id` that joins the gateway's log to the run's audit rows. The [claims and the join](operations/ai-gateway.md#the-claims-a-gateway-receives) and [the TLS chain](operations/ai-gateway.md#the-tls-chain) are on the setup page.
  - A gateway that asks for a client certificate also gets [one naming the run](operations/ai-gateway.md#the-runs-client-certificate).
  - The token format is `1`. The key set's address is stable; a move is announced a minor release ahead.
  - A Bedrock key provider opts in with its gateway in `bedrock.base_url`. A Bedrock SSO provider cannot.
  - Without it, a per-person limit can key only on what the gateway still sees: a person's sign-in token for a subscription provider, and nothing per person once the gateway swaps in its own key. With it, a rule can key on the token's `sub`, `wardyn_run` and `wardyn_runner`.
  - Two policy points can disagree. Decide which one owns model choice and tool access, and keep the other permissive for that concern. Prompt checks can be left to a provider's gateway, except the run's own secret values: see [Who inspects](operations/ai-gateway.md#who-inspects).
- **When it is worth it.**
  - It pays off when an organisation already sends all model and MCP traffic through one gateway.
  - For a single team, a provider's settings in Wardyn are enough.
- LiteLLM, Portkey, OpenRouter and Presidio recipes, with the versions checked, are in [Model gateways and detectors](operations/model-gateways.md).
- Wardyn's CI runs this setup in the nightly `ai-gateway-kind` job, which release candidates also run. Governed runs send a model request and an MCP tool call through the pinned image; the job checks the audit rows and the gateway log. [gateway.yaml](../deploy/kind/gateway/gateway.yaml) is the config, set out in [AI gateway setup](operations/ai-gateway.md). The model route is the one any internal gateway uses.

### A Kubernetes sandbox controller (for example agent-sandbox)

- [agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) (`agents.x-k8s.io/v1beta1`) is a Kubernetes controller for one stateful sandbox pod per agent: a stable name, storage that survives a restart, and pause and resume. Its optional extensions add templates and warm pools.
- It sits at the physical-sandbox layer. It takes its isolation from a RuntimeClass (gVisor, Kata).
  - A sandbox template can carry a NetworkPolicy with coarse egress rules (by default, public Internet only).
  - It has no per-domain egress decisions, and no credential, approval or audit controls.
- Wardyn's `k8s` substrate creates its own pods by default. A switch (`k8s.agentSandbox.enabled`, off by default) makes the agent pod through a bare `Sandbox` instead.
  - Wardyn keeps its own NetworkPolicies, proxy pod and managed files, and holds the pod behind a scheduling gate until it has read it back.
  - Server mode only, no pause in place, and none of the upstream claims or warm pools. Supported with agent-sandbox v1.0.9 only; tested at CC1 and CC2 in CI, and at CC3 under Kata by the hand-run sandbox qualification.
  - Experimental: with `k8s.agentSandbox.keep.enabled`, an ended interactive `claude-code` or `codex-cli` run whose work folder is a kept drive is kept and can be revived ([keep and revive](operations/kubernetes-agent-sandbox.md#keep-and-revive)).
  - Experimental: `k8s.agentSandbox.template` names a platform-owned `SandboxTemplate`. Wardyn takes only its annotations under one prefix and refuses any other field, placement included, until the boot canary covers template placement. The extensions controller stays uninstalled.
  - It trusts the controller with every run's pod. See [Kubernetes: the agent-sandbox backend](operations/kubernetes-agent-sandbox.md).
- Experimental, on both backends: Wardyn's own warm pools keep idle placeholder pods on nodes with a pool's image pulled ([Kubernetes: warm pools](operations/kubernetes-warm-pools.md)).
- A cluster can run both now, each in its own namespace.

### Narrowing an organisation's access per person, machine and run

- The organisation's boundary (identity provider, cloud IAM, network, exemptions) sets the most any run may do.
- Wardyn gives each run less. A narrower setting can only narrow, never widen:
  - a run's drive flag narrows the person's allocation ([who can change what](operations/admin-only-writes.md));
  - an egress decision's scope can hold a domain to one run ([decision scopes](operations/member-runs.md#decision-scopes-the-clamp-and-the-first-run)).
- Going outward is an approval, recorded per domain and per run, never a setting a person changes for good on their own:
  - the run's owner may decide it for that run, or for a time;
  - `always` is an administrator's;
  - `WARDYN_EGRESS_SECOND_HUMAN` holds it for a second person.
- Each wall has its own enforcer:
  - compute: the substrate, or a sandbox platform under it (above);
  - network, credentials, approvals and audit: `wardyn-proxy` and `wardynd`;
  - model and tool access: an AI gateway (above), inside what Wardyn lets the run reach.
- A model gateway can receive a signed person and run token when the provider opts in ([the claims](operations/ai-gateway.md#the-claims-a-gateway-receives)), so its per-person rules can follow a Wardyn run.
- Stored policies are an administrator's ([who can change what](operations/admin-only-writes.md)). A person saves a synthesized one as their own template with `wardyn record save <run-id> --name <n> --template`; the template is bounded by that person's ceiling when a run uses it.

## 3. Blessed-default-vs-alternate matrix

- `Shipped` = the out-of-box default that runs today.
- `Recommended (prod)` = the standard Wardyn recommends for hostile-multi-tenant production (may differ from shipped — see the shipped-versus-recommended note in §1).
- `Seam status`: **shipped** = the interface + registry + conformance exist today; **planned** = interface lands on the roadmap.
- Planned entries that carry a MILESTONE — and what they are planned *for* — are enumerated in [`../ROADMAP.md`](../ROADMAP.md) (SPIRE, OpenBao).
  - The rest are seam-ready candidates with no scheduled work.
- This table is the per-seam view, not a second roadmap.

| Subsystem | Interface | Shipped out-of-box default | Recommended (prod) | Registered alternates | Conformance | Seam status |
|---|---|---|---|---|---|---|
| Sandbox / confinement | `substrate.Substrate` (under the `orchestrator` `runner.Runner`) | `docker`/OCI substrate; CC1 runc / CC2 runsc / CC3 kata\* | **Kata-CC3** (QEMU by default; experimental today, see README Confinement Classes) | The `k8s` substrate, OCI runtime pins and a non-OCI VMM; see [below](#sandbox--confinement-registered-alternates). | `test/conformance` and orchestrator routing tests, run in CI against both targets; see [below](#sandbox--confinement-conformance). | shipped; the `k8s` substrate is not the out-of-box default and not at parity with it; see [below](#sandbox--confinement-seam-status). |
| Identity | `identity.Provider` | `embedded` (SPIFFE-shaped JWT-SVID) | **SPIRE** (attestation, short-lived SVIDs) | `spire` (experimental, off by default, Kubernetes only, `WARDYN_IDENTITY=spire`); it adds a run-start, renew and boot dependency on the SPIRE server. See [SPIRE identity](operations/spire.md). | `identity/identitytest`, run against `embedded` and `spire`; not yet run against a live SPIRE server | shipped |
| Secret store | `secretstore.Store` (0.7: `For(owner)` is part of the interface — per-principal namespacing, not a `pg`-only feature); store mode adds `secretstore.External`, the backend a pointer row names | `pg` (envelope-encrypted Postgres rows) | **Vault** store mode (the organisation's Vault holds every value; OpenBao is a supported endpoint) | `vaultkv`, `azurekv` and the key that wraps a `pg` row; see [below](#secret-store-registered-alternates). | `secretstore/secretstoretest`, run against `pg`, `vaultkv` on a fake Vault, `azurekv` on a fake Key Vault, and live Vault OSS and OpenBao (`WARDYN_TEST_VAULT`) | shipped |
| Key-encryption key | `kek.KEK`: wraps and unwraps each `pg` row's data key; see [below](#key-encryption-key-interface). | `local` (derived from `WARDYN_AGE_KEY`) | **Vault Transit** (the key never leaves Vault and every unwrap is in its audit log), or store mode above, which needs no KEK at all | `transit`, `azurekv` and `awskms`; see [below](#key-encryption-key-registered-alternates). | `kek` golden vectors; `secretstore/secretstoretest` run through `pg` under a fake Transit; live Vault OSS and OpenBao (`WARDYN_TEST_VAULT`) | shipped (selected by `WARDYN_KEK`, not the component registry: a KEK is a part of the `pg` store, not a store) |
| Recording | `recording.Store` | `pg` (`fs` via `WARDYN_RECORDING_STORE=fs`) | `pg` (readable from any process, unlike `fs`; object storage optional at scale). More than one replica is opt-in via `ha.enabled` ([docs/OPERATIONS.md](OPERATIONS.md)) | `fs`; S3/GCS object store (planned) | `recording/recordingtest` | shipped |
| Egress policy | `egress.Evaluator` | `builtin` (RunPolicySpec) | **OPA/Rego** | `opa` (embedded, `WARDYN_POLICY_EVALUATOR=opa`; [below](#egress-policy-the-embedded-opa-engine)); `cedar` (planned) | `egress/evaluatortest` | shipped (seam and `opa`); `cedar` planned |
| LLM gateway | none — the route is hard-wired in [`internal/egress/proxy/local_routes.go`](../internal/egress/proxy/local_routes.go) (no swap point) | `direct` (pinned-IP RoundTrip) | LiteLLM / Portkey / Envoy AI GW behind wardyn-proxy | an in-path gateway is held in a [design record](design/0.12/integrate-not-invent.md#3-an-llm-gateway-in-the-model-path), not scheduled | — (nothing to conform to) | no seam; held, not scheduled |
| Interactive access lane | none — the browser terminal (`Runner.Attach`), the SSH gateway ([`internal/api/sshgateway.go`](../internal/api/sshgateway.go)) and the UI-sandbox relay ([`internal/api/uigateway.go`](../internal/api/uigateway.go) over `runner.ExecSession`) are three hard-wired lanes, not implementations of one interface | browser terminal; `ssh`/sftp/`-L` and the `ui_apps` relay both off unless their listener env var is set | same (each lane is opt-in per deployment) | Apps ride the **image**, not a seam; see [below](#interactive-access-lane-registered-alternates). | `test/conformance`'s `ExecStreamLoopbackRelay`, the one layer these lanes share; see [below](#interactive-access-lane-conformance). | no seam yet; native lane exploratory |
| Git provider kinds | none, and deliberately not one — `GitProviderKind` ([`internal/types/workspace_provider.go`](../internal/types/workspace_provider.go)) is a **CLOSED set**: `github` and `azure_devops`, enumerated in `ClosedGitProviderKinds`, with `ClosedGitLanes` (`app`/`pat`/`ssh`) closed beside it | both kinds ship; a row's `base_urls` cover the self-hosted variants (GHES, ADO Server) of the SAME two kinds over HTTPS | same — a new forge FAMILY is a code change, not a configuration one | none, by construction | — (nothing to conform to) | no seam, on purpose; see [below](#git-provider-kinds-seam-status). |
| Run-level custom components | none, and deliberately not one — `ComponentKind` ([`internal/types/component.go`](../internal/types/component.go)) is a closed vocabulary; the one open kind, `custom`, is data (a `ComponentDefinition`), not code | no component exists until an admin or a person defines one | same — a component names hosts and secrets, and a new delivery mode is a code change | none, by construction | — (nothing to conform to) | no seam, on purpose; see [below](#run-level-custom-components-seam-status). |
| Content detection | `contentscan.Detector` | builtin (known-secret / regex / entropy / PII) + sidecar | builtin + **Presidio** sidecar (`detector_sidecar_format: presidio`) | `DetectorSidecarURL` (shipped) | — | shipped (detector seam) |
| Audit sinks | `audit.Sink` | none (Postgres recorder always) | OpenTelemetry → SIEM | `file` / `webhook` / `syslog` (shipped) via `WARDYN_AUDIT_SINKS` | — | shipped (non-registry: struct-field JSON parse, [`internal/audit/sinks/config.go`](../internal/audit/sinks/config.go) — not a `/healthz` component) |
| eBPF ground-truth | host sensor ingest | none (honest-degraded `/healthz`) | **Tetragon** (enforcement) | Falco / Tracee (ingest-compatible) | — | shipped (ingest seam) |

- All recommended-prod candidates are Apache-2.0 / permissive, self-hostable, and CNCF-graduated/incubating where available (SPIRE, OPA, Tetragon, Cilium), OpenInfra-Foundation-governed (Kata Containers), or LF-governed (OpenBao).
- None are built in this effort — each is a documented row with a seam (or a planned one) and a conformance contract ready to hold it.

### Egress policy: the embedded OPA engine

- `WARDYN_POLICY_EVALUATOR=opa` runs the embedded OPA engine in each `wardyn-proxy` that starts with it; unset or `builtin` is unchanged, and any other value stops the proxy starting.
- OPA decides the host verdict and whether the method passes, nothing else.
  - The port rule, host rules, private-IP guard, first-use approval, IP vetting and credential injection stay in the proxy.
- The Rego bundle ([`egress.rego`](../internal/egress/opa/egress.rego)) is compiled in, versioned and fixed at proxy start. A running proxy takes only deny-only narrowing, so it has no reload.
  - Each decision row carries `policy_version`: the bundle version and a digest of its bytes. A builtin proxy's rows have none.
  - It is spool record version 3 (git transfers: 4). A runner writes none until its organisation stores it: upgrade that first.
  - To roll wardynd back below 0.11.0-rc.13, follow [runner-offline.md](runner-offline.md): a builtin proxy also writes version-3 records, so the selector alone is not enough.
- The live deny list is read first, by the builtin's code. An evaluation that fails, is cancelled or gives no verdict is a deny (`policy:evaluator-error`).
- The engine runs in the proxy process, with no server and no network. OPA is Apache-2.0 ([licence](https://github.com/open-policy-agent/opa/blob/v1.22.4/LICENSE)); the name implies no endorsement.

### Sandbox / confinement: registered alternates

- `k8s` substrate ([`internal/runner/k8s`](../internal/runner/k8s), `-tags k8s`, `WARDYN_RUNNER=k8s`) — pods instead of containers, L1/NetworkPolicy-backed (not L0/structural: the boot-time egress canary refuses to construct unless the cluster's CNI actually enforces `NetworkPolicy`),
  - CC1-only until `WARDYN_CONFINEMENT_MAP`/the Helm chart's `k8s.runtimeClasses` pins CC2/CC3 to a registered RuntimeClass;
- OCI runtime pins via `WARDYN_CONFINEMENT_MAP` (kata-qemu, kata-clh, gVisor, sysbox);
- an agent-sandbox switch inside the `k8s` substrate (off by default; [setup and limits](operations/kubernetes-agent-sandbox.md));
- non-OCI VMM (SmolVM/Firecracker) via a new `Substrate` impl.

### Sandbox / confinement: conformance

- `test/conformance` (Runner) + orchestrator routing tests, run in CI against **both** targets —
- `conformance` (docker, live daemon) and `conformance-k8s` (a real kind cluster, `disableDefaultCNI` + pinned Calico, since kind's default CNI does not enforce `NetworkPolicy`);
- a shared case with no k8s equivalent (the L0-specific one) self-skips there by design rather than faking a result,
- and a dedicated L1 case proves the k8s substrate's actual claim instead.

### Sandbox / confinement: seam status

- shipped (registry + `init()` self-registration — the `docker` impl registers under `-tags docker`, the `k8s` impl under `-tags k8s`; runtime-pluggable + substrate sub-interface).
- The `k8s` substrate is registered and conformance-green on kind+Calico, but is NOT the shipped out-of-box default (that stays `docker`) and is not at parity with it —
- no BYOI/devcontainer builds, no `local_dir` mounts, a ground-truth sensor only when you turn it on and run your own Tetragon ([Kubernetes ground truth](operations/kubernetes-ground-truth.md); [`docs/operations/kubernetes-known-gaps.md`](operations/kubernetes-known-gaps.md)'s "Kubernetes: known gaps").
- The agent-sandbox switch is covered by its own CI job; it is not part of the shipped default.
- Non-OCI VMM impl planned.

### Secret store: registered alternates

- `vaultkv` (Vault KV v2 / OpenBao; pointer rows in Postgres, Kubernetes or token-file auth — [`docs/operations/secrets-and-keys.md`](operations/secrets-and-keys.md) "Store mode: credentials in Vault");
- `azurekv` (Azure Key Vault Secrets; workload identity or managed identity, no SDK);
- the key that wraps a `pg` row's data key is its own seam (next row).

### Key-encryption key: interface

- `kek.KEK` (`internal/secretstore/kek`): wraps and unwraps each `pg` row's data key, bound to the row;
- the row records the provider's id as `kek_id` and a read picks the KEK by it, so rows under two keys coexist while one moves to the other.

### Key-encryption key: registered alternates

- `transit` (Vault Transit, OpenBao a supported endpoint; `WARDYN_KEK=transit`, over the `vaultkv` client;
- binds each wrap with `associated_data`, proved at boot; moved between keys and versions by the client-side `wardynd -rewrap` — [`docs/operations/secrets-and-keys.md`](operations/secrets-and-keys.md) "Key service: Vault Transit");
- `azurekv` (Azure Key Vault; `WARDYN_KEK=azurekv`; signs each wrap; [`docs/operations/secrets-and-keys.md`](operations/secrets-and-keys.md) "Key service: Azure Key Vault");
- `awskms` (AWS KMS; `WARDYN_KEK=awskms`; binds each wrap with the encryption context; [`docs/operations/secrets-and-keys.md`](operations/secrets-and-keys.md) "Key service: AWS KMS").

### Interactive access lane: registered alternates

- Apps ride the **image**, not a seam:
  - `vscode` and `novnc` today (0.7 added the second and changed no server code, which is the claim this row was making), and any other loopback-HTTP app the same way.
- Native clients beyond VS Code Remote-SSH — JetBrains Gateway, RDP, Xpra — are **exploratory**: nothing built, no seam, criteria in [UI-SANDBOXES.md](UI-SANDBOXES.md#native-clients-exploratory).

### Interactive access lane: conformance

- `test/conformance`'s `ExecStreamLoopbackRelay` — the ONE layer these lanes share: `ExecStream` reaching a port the sandbox already listens on inside its own netns, full-duplex with stdin still open.
- Run on **both** substrates (docker + kind/Calico), so the relay's transport is parity-gated even though the lanes themselves are hard-wired.
- The browser-level e2e above it (`make test-e2e-ui-sandbox`) is compose-only and says so.

### Git provider kinds: seam status

- no seam, on purpose.
- A kind is not an implementation of an interface:
  - it names the forge-specific behaviour Wardyn already has —
  - which credential lanes exist for it (`github` carries the App broker lane; `azure_devops` carries its own egress bundle),
  - and which hosts it claims kind-wide (`github.com`; `dev.azure.com`/`*.visualstudio.com`).
- A registry here would let an operator declare a kind Wardyn has no lane, no egress bundle and no claim table for,
  - and a security policy whose vocabulary an operator can extend is a policy whose refusals nobody can enumerate.
- GitLab/Bitbucket stay reachable for one release through the legacy `scm_hosts` list, and adding either as a kind is a 0.8+ code change.

### Run-level custom components: seam status

- no seam, on purpose.
- A component is data, not an implementation of an interface: a list of hosts, the secrets to deliver, and plain variables.
- At launch Wardyn expands it into allowed domains and eligible grants, so it enforces nothing itself ([POLICIES.md](POLICIES.md#custom-components)).
- The delivery modes are a closed set of three: `header` at the proxy, and `env` or `file` inside the sandbox.
  - A fourth would need its own enforcement and its own residual, so it is a code change.

---

## 4. Recommended versus shipped

- We recommend SPIRE / OpenBao / OPA / Kata-CC3 / Tetragon for hostile-multi-tenant production while the binary ships embedded / pg / builtin / docker(runc..kata) / heartbeat-only.
- "Recommended: SPIRE" must never read as "you are running SPIRE", so three things keep the gap visible:

1. The two columns above never merge.
2. **`/healthz` reports the running implementation.** For every seam `components` covers, `components.<seam>.selected` is the *running* impl, `components.<seam>.available` is this build's registry, and `source` distinguishes `default` from `configured`. Signed out, `/healthz` omits it and `confinement_substrates`.
   - `ebpf_groundtruth` and runner `Capabilities` work the same way.
3. **One shared conformance contract.** A future SPIRE / OpenBao / OPA impl must pass the *same* `RunConformance` suite the shipped default passes — until an alternate is green, the shipped default is what you run.

---

## 5. Where the seams live

- [EXTENDING.md](EXTENDING.md#extension-points) lists each seam's interface, registry and test package, including the closed sets (model provider kinds, credential classes) that have no seam.
- `Store.For(owner)` is part of the secret-store contract: `RunConformance`'s `owner_*` cases hold an alternate to the fallback and isolation rules `pg` implements.
- `WARDYN_CONFINEMENT_MAP` in `cmd/wardynd` maps a confinement class to a substrate and runtime.
- Planned impls (seams ready, alternates not built): the non-OCI VMM `Substrate` (SmolVM/Firecracker), a Cedar evaluator. An in-path LLM gateway is held in the design record below, not scheduled.
- Held in a design record, not built: an Envoy data plane, an audit transparency log, an in-path LLM gateway, KasmVNC, passt, default SPIRE and production Dex. See [Integrate, do not invent](design/0.12/integrate-not-invent.md).
