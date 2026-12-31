# Wardyn roadmap

- Wardyn is **pre-alpha**. Interfaces are not stable and there is no semantic-versioning promise.
- Nothing here is a date commitment; planned rows are ordered by intent.
- [CHANGELOG.md](CHANGELOG.md) holds the detail of every release.
- [docs/PLUGGABILITY.md](docs/PLUGGABILITY.md) says which implementations exist for each seam and which are only an interface.

## Shipped

| Milestone | Highlights | Status |
|---|---|---|
| **v0.1** | Per-run identity, approval FSM, credential broker, L2 egress proxy, append-only Postgres audit and PTY replay, CC1/CC2 confinement gating | **Shipped (pre-alpha)** |
| **v0.2** | Docker-only: secret-output masking, eBPF/Tetragon ground-truth audit stream, pinned seccomp and AppArmor, interactive attach sessions, control-plane TLS, a conformance gate and supply-chain CI | **Shipped (pre-alpha)** |
| **v0.3** | CI mode: headless launches with no pre-running control plane (`wardyn run --wait`, `--image`, `task_mode: exec`, [`scripts/ci-run.sh`](scripts/ci-run.sh)); from v0.3.1, repo-scoped git egress through the proxy-side git broker ([docs/CI.md](docs/CI.md)) | **Shipped (pre-alpha)** |
| **v0.4** | Containerized setup as the default, credential CLI, YAML policies, container workspaces with their own model credentials, Bedrock SSO, and corporate-network build and egress lanes | **Shipped (pre-alpha)** — `v0.4.0` to `v0.4.5` (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.5** | Kubernetes runner substrate and Helm deploy, native SSH into a run, admin and member RBAC with owner scoping, signed release images | **Shipped (pre-alpha)** — `v0.5.0`, 2026-08-18 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.6** | Cloud deployment and real permissioning: capability grants, Kubernetes as the base deployment, `wardyn ssh`, governed UI sandboxes | **Shipped (pre-alpha)** — `v0.6.0` (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.7** | Governance an organisation can delegate: Workspace Providers, an agent roster, per-person Azure DevOps access on Entra ID, sealed stored credentials. 0.7.13 refuses to start on a database a newer wardynd migrated, so upgrade to it before 0.8 | **Shipped (pre-alpha)** — `v0.7.0` to `v0.7.13`, 2026-09-09 to 2026-09-28 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.8** | Least-privilege and per-person Azure DevOps tokens, Azure Key Vault and Transit key custody, audit retention, multi-replica HA, SCIM leaver deprovisioning, run-level custom components, a four-panel New Run, one noun-verb CLI | **Shipped (pre-alpha)** — `v0.8.0` to `v0.8.9`, 2026-09-29 to 2026-10-09 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.9** | Hybrid local and remote runs: client-mode runners on laptops and in Kubernetes, runner pools and a run queue, runner-resident credentials, a redesigned New Run with run documents and templates ([design](docs/design/0.9/PLAN.md)) | **Shipped (pre-alpha)** — `v0.9.0` to `v0.9.9`, 2026-10-13 to 2026-10-28 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.1 to rc.13** | Developer sandboxes: Linux VM and macOS VM sandboxes (macOS is a preview, off by default), organisation walls, local model servers, folders from your computer, desktop controls, services. The macOS parts have not run end to end on a real Mac | **Shipped (pre-alpha)** — `v0.10.0-rc.1` to `v0.10.0-rc.13`, 2026-10-24 to 2026-11-04 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.14** | rc.14: image signature admission, signed audit receipts, per-run model token usage, MCP step-up approval, Idempotency-Key on run creation, macOS GUI sessions; Docker runs need Engine 28 or later. The macOS parts are not retested on a real Mac. | **Shipped (pre-alpha)** — `v0.10.0-rc.14`, 2026-11-07 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.15** | rc.15: a refused request no longer keeps a run awake, gateway rerouting keys refused under the allowed-models list, cleaner macOS VM bases, the guest agent signed in-process. The macOS parts are not retested on a real Mac. | **Shipped (pre-alpha)** — `v0.10.0-rc.15`, 2026-11-08 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.16** | rc.16: unit deciders for held approvals, platform envelopes, file download approvals, kubectl restart and per-write approval, model gateway and detector pages. | **Shipped (pre-alpha)** — `v0.10.0-rc.16`, 2026-11-08 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.17** | rc.17: macOS VM idle and Setup Assistant fixes, working edit-base buttons, `update-tools`, and credentials withheld unless a policy names their host exactly. The macOS parts are not retested on a real Mac. | **Shipped (pre-alpha)** — `v0.10.0-rc.17`, 2026-11-09 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.18** | rc.18: the rc.17 macOS VM login fix, per-host method and path rules, the IP-address switch, a No network preset, proxy policy confirmation and DNS audit rows. The macOS parts are not retested on a real Mac. | **Shipped (pre-alpha)** — `v0.10.0-rc.18`, 2026-11-10 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.19** | rc.19: computer folders kept until their copy back finishes, Docker network edits and revives gated on the new proxy's first renewal, Kubernetes refusing live network edits, clearer exec and No network answers, and Go 1.26.11. | **Shipped (pre-alpha)** — `v0.10.0-rc.19`, 2026-11-11 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.20** | rc.20: ended runs cut off the network, Kubernetes live network edits that narrow the running proxy, No network below the proxy on Kubernetes where NetworkPolicy is enforced, and an opt-in macOS Setup Assistant carry-over. | **Shipped (pre-alpha)** — `v0.10.0-rc.20`, 2026-11-12 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.21** | rc.21: time limits on steps under run locks, folder copy backs kept or recorded as given up, secret saves that no longer overwrite another's, gateway client certificates, experimental Kubernetes warm pools, and Go 1.27. | **Shipped (pre-alpha)** — `v0.10.0-rc.21`, 2026-11-15 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.22** | rc.22: `wardyn policy check --within`, send-once operation keys for approve_each calls, confinement floors, workload policy pins and identities, a runtime contract page, and component grant withdrawals that reach running runs. | **Shipped (pre-alpha)** — `v0.10.0-rc.22`, 2026-11-16 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.23** | rc.23: a macOS VM inspection CA with an MDM profile template, `host_rules` for VM runs, a `once` approval a failed HTTPS connection no longer spends, and no repeat prompt for an identical concurrent MCP call. | **Shipped (pre-alpha)** — `v0.10.0-rc.23`, 2026-11-17 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.24** | rc.24: Claude Code 2.1.312, a Kubernetes run that keeps its `data_out` rule after a live egress edit, a Bedrock sign-in link for the AWS page, and run identity MCP servers refused on every runner. | **Shipped (pre-alpha)** — `v0.10.0-rc.24`, 2026-11-18 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.25** | rc.25: an Azure DevOps token on a cluster run that stops working within 10 minutes of the connection being disabled or capped. | **Shipped (pre-alpha)** — `v0.10.0-rc.25`, 2026-11-18 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0-rc.26** | rc.26, the last candidate: via_org follows current rules on every server, service identity runs end when it stops, resume re-checks the owner, and Azure WireServer is refused. | **Shipped (pre-alpha)** — `v0.10.0-rc.26`, 2026-11-19 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.0** | Developer sandboxes: Linux VM and macOS VM sandboxes (macOS is a preview, off by default), folders from your computer, local model servers, services, desktop controls, governance units with walls, image signatures and audit receipts. | **Shipped (pre-alpha)** — `v0.10.0`, 2026-11-19 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.1** | Support sessions inside another person's run on the owner's terms. Runners can use Azure DevOps through the organisation's proxy. A quicker retry after a first-use egress approval, custom model endpoints without `openid`, and SCIM ownership checks. | **Shipped (pre-alpha)** — `v0.10.1`, 2026-11-21 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.2** | Issuer portals with their own sign-in issuer, and a client-credentials service grant on a custom model endpoint. | **Shipped (pre-alpha)** — `v0.10.2`, 2026-11-22 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.3** | Issuer portals: a portal's people run in its pinned unit without a membership and read their own command output recovered from the run's recording; refused reads are audited. | **Shipped (pre-alpha)** — `v0.10.3`, 2026-11-23 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.4** | Outages: a lost Kubernetes run's owner can copy its work out, and the orphan sweep holds. Security fixes for sponsor changes, runner revives, relay sources, push removals and the Kubernetes API door. | **Shipped (pre-alpha)** — `v0.10.4`, 2026-11-24 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.5** | Faster proxies and Kubernetes waits: a still-valid credential's refresh stalls no request, DNS answers and connections are reused, pods are watched. Security fixes for SCIM group deletes, support reads, the Git offline limit, VM folders and sign-in unbinds. | **Shipped (pre-alpha)** — `v0.10.5`, 2026-11-24 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.10.6** | Approvals, audit and terminal fixes; Helm chart refusals for unsafe values; Kubernetes runner, warm pool and agent sandbox fixes; kept macOS machine cleanup; and security fixes for lost-run copy-out, issuer portals and governance checks. | **Shipped (pre-alpha)** — `v0.10.6`, 2026-11-29 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.1** | rc.1, the first 0.11.0 candidate: the 0.10.4 fixes, `wardyn run forward` with the SSH gateway off, assistant settings and sessions. Multi-approver governance, single-use SSH tickets, startup while the identity provider is down, Walls server routes, and off-by-default 0.11 `features`. | **Shipped (pre-alpha)** — `v0.11.0-rc.1`, 2026-11-24 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.2** | rc.2: agent rules per harness, approval counts per kind of governance change, machine kinds by runner trust class, an optional MDM device certificate for macOS sandboxes, desktop watermarks, outage records, and batched proxy decisions. | **Shipped (pre-alpha)** — `v0.11.0-rc.2`, 2026-11-25 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.3** | rc.3: every 0.10.5 fix carried into the 0.11.0 candidates, and git trusts the run's certificate bundle in container and Kubernetes runs. | **Shipped (pre-alpha)** — `v0.11.0-rc.3`, 2026-11-25 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.4** | rc.4: extra containers beside a run's agent, organisation sites, team drives, machine snapshots, inbound workload federation, run previews, run-history retention, a salted audit hash, and sweeps shared across replicas. | **Shipped (pre-alpha)** — `v0.11.0-rc.4`, 2026-11-26 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.5** | rc.5: scheduled runs, MCP servers in their own sandbox, outage terms, Windows VM sandboxes, browser lockdown, local folder walls, component request rules, Preview URLs, a Linux VM window, and identity narrowing. | **Shipped (pre-alpha)** — `v0.11.0-rc.5`, 2026-11-27 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.6** | rc.6: pause any run, GPU container runs, runner walls, the AI composer's draft editor, MCP servers in their own sandbox, a held review push on unattended runs, and outage, issuer portal and SCIM fixes. | **Shipped (pre-alpha)** — `v0.11.0-rc.6`, 2026-11-29 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.7** | rc.7: the v0.10.6 fixes, a dry run of a unit's candidate egress allowlist, written reasons for broad allowlist entries, assistant drafts with their own token kind, and the browser lockdown on Kubernetes. | **Shipped (pre-alpha)** — `v0.11.0-rc.7`, 2026-11-29 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.8** | rc.8: allow and deny lists kept from a file, identity narrowing enforced by default, a stable AI gateway token format, the runner chart on OCI, and MCP proxies under internal mTLS. | **Shipped (pre-alpha)** — `v0.11.0-rc.8`, 2026-11-30 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.9** | rc.9: extra containers held until the proxy confirms the run's policy, runner labels, runner drains and drives kept on organisation Kubernetes runners. | **Shipped (pre-alpha)** — `v0.11.0-rc.9`, 2026-11-30 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.10** | rc.10: security defaults turned on for 0.11.0, and a hosted qualification job for the agent-sandbox runtime. | **Shipped (pre-alpha)** — `v0.11.0-rc.10`, 2026-12-01 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.11** | rc.11: deployment ids and extra host names for model gateways, a Java trust store with the run's CA, OTLP service names and resource attributes, run traces and usage, and Kata qualified at CC3. | **Shipped (pre-alpha)** — `v0.11.0-rc.11`, 2026-12-02 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.12** | rc.12: agent config from attached drives, a signed-in Azure CLI for Azure DevOps runs, tracing tied to a proven proxy image, proxied forked JVMs, and kept command output on Kubernetes. | **Shipped (pre-alpha)** — `v0.11.0-rc.12`, 2026-12-03 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.13** | rc.13: hybrid post-quantum key exchange on internal Wardyn links, observed TLS groups on egress, Ed25519 and ML-DSA-87 audit checkpoints, gitleaks rules, an embedded OPA evaluator, and opt-in gVisor monitoring, Tetragon enforcement and pod hardening | **Shipped (pre-alpha)** — `v0.11.0-rc.13`, 2026-12-04 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0-rc.14** | rc.14: macOS VM Command Line Tools retries and CA trust, NUL-safe audit rows, a no-reading usage mark, ACR workload-identity image proof, a run's own git author, and Apple service refusal tags. | **Shipped (pre-alpha)** — `v0.11.0-rc.14`, 2026-12-06 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.0** | Extra containers, pausing, GPU runs, scheduled runs, Windows VM sandboxes (not yet tried with real Windows) and MCP servers in their own sandbox. Sites, team drives, runner labels, drains and walls, an AI assistant, run tracing and security defaults on. | **Shipped (pre-alpha)** — `v0.11.0`, 2026-12-06 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.1-rc.1** | rc.1: agent images on Node.js 24.23.0, a Teams approval channel that signs in with an Entra app, a test message for approval notifications, and fixes across runs, runners, audit and the console. | **Shipped (pre-alpha)** — `v0.11.1-rc.1`, 2026-12-07 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.1** | Agent images on Node.js 24.23.0, a Teams approval channel that signs in with an Entra app, a test message for approval notifications, and fixes across runs, runners, audit and the console. | **Shipped (pre-alpha)** — `v0.11.1`, 2026-12-07 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.2-rc.1** | rc.1: VM runs meet confinement floors with their own boundary, profiles can raise runs to the strongest class offered, paused runs read PAUSED, and ACR image checks can use workload identity | **Shipped (pre-alpha)** — `v0.11.2-rc.1`, 2026-12-07 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.2-rc.2** | rc.2: a NetworkPolicy canary per confinement class, warm-start, exec and revocation timings on /metrics, service token expiry notices, and secret end dates | **Tagged, not published** — `v0.11.2-rc.2`: Apple's notarization of the macOS runner package outlasted the release job; rc.3 ships the same changes |
| **v0.11.2-rc.3** | rc.3: rc.2's changes, with a longer notarization wait for the macOS runner package | **Shipped (pre-alpha)** — `v0.11.2-rc.3`, 2026-12-08 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.2** | Service token expiry notices, secret end dates, a NetworkPolicy canary per confinement class, new timings on /metrics, VM runs that meet confinement floors, paused runs that read PAUSED, and fixes across runs and the console | **Shipped (pre-alpha)** — `v0.11.2`, 2026-12-09 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.11.3** | Identity controllers, which suspend, resume and retire other service identities, a Kubernetes NetworkPolicy canary that VM-backed runtimes can start, and a service identity's launch that no longer outlives its suspension | **Shipped (pre-alpha)** — `v0.11.3`, 2026-12-11 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0-rc.1** | rc.1, the first 0.12.0 candidate: AWS sign-in in the control plane, run-only API tokens for CI, governed pods on Kubernetes, child runs, run clients and model budgets, pinned MCP tools, and hybrid post-quantum age keys. | **Shipped (pre-alpha)** — `v0.12.0-rc.1`, 2026-12-14 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0-rc.2** | rc.2: the noVNC desktop on its declared port, adopted runs from the Go SDK, console radio groups, Docker sandbox start timings, and fixes to recordings erasure, service identity teardown and child-run grants | **Shipped (pre-alpha)** — `v0.12.0-rc.2`, 2026-12-16 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0-rc.3** | rc.3: Key Vault credentials are read from the exact version each save recorded | **Shipped (pre-alpha)** — `v0.12.0-rc.3`, 2026-12-18 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0-rc.4** | rc.4: six security fixes; run creation matches prewrapped images by repository and digest; a revoked token gets its own refusal; more runner starts can be retried after a failed lease; recording, kill-timing and Postgres-start fixes | **Shipped (pre-alpha)** — `v0.12.0-rc.4`, 2026-12-20 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0-rc.5** | rc.5: revoke every API token of one person, model budgets that count a tree's first run, the GitHub App key refused in every run grant, and security and reliability fixes | **Shipped (pre-alpha)** — `v0.12.0-rc.5`, 2026-12-22 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.0** | Child runs, pods of your own controllers under a run's rules, token and call caps, MCP argument rules, CI token exchange, and AWS sign-in without a sandbox. | **Shipped (pre-alpha)** — `v0.12.0`, 2026-12-23 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.1** | The first patch of the 0.12 line: fixes for reported issues and review findings across sign-in, runs, drives, the console, the command line, runners, desktops and the installers. No database migration. | **Shipped (pre-alpha)** — `v0.12.1`, 2026-12-24 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.2** | Fixes for reported issues and review findings across run starts and slots, folder sync, runners, the audit log, the console, the command line and setup. No database migration. | **Shipped (pre-alpha)** — `v0.12.2`, 2026-12-26 (see [CHANGELOG.md](CHANGELOG.md)) |
| **v0.12.3** | Fixes for review findings and reported issues across the audit log, run logs, folder sync, runners and the installer. The compose file and npm packages are checked by checksum. A folder-only runner no longer sends hidden or whole home folders. No database migration. | **Shipped (pre-alpha)** — `v0.12.3`, 2026-12-31 (see [CHANGELOG.md](CHANGELOG.md)) |

## Planned

Everything below is planned and undated unless a row says it shipped.

### v0.10

- The flagship is developer sandboxes (epic #2944): a real machine for a developer or their agent, with a desktop and a browser, inside nested walls.
- Each layer can only narrow: the organisation's outer limits, then teams, the person, the sandbox and the agent.

Built, from 0.10.0-rc.1 to rc.13:

| Item | Status |
|---|---|
| The Wardyn boundary with a dry-run report, bound super admins and an audited break-glass, every limit naming its layer, a final seal | Built |
| Linux VM sandboxes, with the proxy as the VM's only network | Built |
| macOS VM sandboxes on company-managed Macs, and `wardyn window` for the Mac's own window | Built as a preview, off by default |
| A governed local-model endpoint for the person's own GPU | Built |
| Folders on your computer in remote sandboxes | Built |
| Desktop in the console, Needs you with take-over, clipboard and file-transfer controls, desktop recording, sign-ins inside a desktop | Built |
| Scheduled runs (`WARDYN_SCHEDULED_RUNS`), several agents in one run (`WARDYN_MULTI_AGENT_TASKS`), MCP servers in a sandbox of their own (`WARDYN_MCP_OWN_SANDBOX`), kubectl (`WARDYN_KUBECTL_CLI`) | Built, off by default |
| Team-shared drives, keeping a run's work folder as a drive, services and inbound apps | Built |
| Session continuity across sign-ins (#1995) and session lifetime (#1996, `WARDYN_OIDC_SESSION_RENEW_CAP`, `WARDYN_OIDC_SESSION_IDLE_TIMEOUT`) | Built |

Built later, in the 0.11.0 candidates (the Shipped table above names the release of each):

| Item | Status |
|---|---|
| Proof of a Mac's identity by an MDM device certificate (#2975) | Built in rc.2, optional, off until the MDM CA is set |
| Windows sandboxes from organisation-supplied images under a licence pool (#2955) | Built in rc.5, not yet tried with a real Windows image on a real host |
| A local native window for sandboxes other than macOS VMs (#2961) | Built for Linux VMs in rc.5 |
| GPU in container sandboxes (#2958) | Built in rc.6, not yet tried on a GPU host |
| Snapshots, fork and warm pools (#2960) | Built: Linux VM snapshots and forking from them in rc.4, experimental Kubernetes warm pools in 0.10.0-rc.21 |
| Agent rules and machine kinds by runner trust class (#2949, #2950) | Built in rc.2 |
| Organisation controls for local folders (#2990) | Built in rc.5 |
| Pause on any run, and organisation sites (#2991) | Built: organisation sites in rc.4, pause in rc.6 |
| Preview URLs, watermark and browser lock-down (#2965, #2969, #2970) | Built: watermark in rc.2, Preview URLs and lock-down in rc.5 |
| The AI composer (#1993) | Built: the draft editor in rc.6 |

Not built:

| Item | Issue |
|---|---|
| An opt-in GPU desktop for Linux VMs, and sleep on disconnect | #2959, #2960 |
| Per-setting delegation | #2947 |
| Live two-way folder sync with a conflict view | #2987 |
| A reference edge box for organisation sites | #2991 |
| Moving a paused run to another machine (#2991): implemented in part and unavailable in this release, because site config refuses `features.run_move` and the move gate stays closed | #2991 |
| In-browser approvals, action gates, Record Mode for desktops | #2964, #2971, #2966 |
| Google Cloud CLI access | #1990 |

### v0.11

Built, experimental, off by default:

| Item | Status |
|---|---|
| SPIRE identity provider (`WARDYN_IDENTITY=spire`, Kubernetes only): run tokens are SPIRE JWT-SVIDs, and each run's proxy pod is attested for its own X.509-SVID. See [SPIRE identity](docs/operations/spire.md) | Built, experimental, off by default |

### Held in a design record

- These stay in [Integrate, do not invent](docs/design/0.12/integrate-not-invent.md) until their semantics and migration have been demonstrated.

| Item | Status |
|---|---|
| Envoy as the egress data plane | Not built |
| A transparency log for audit checkpoints | Not built |
| An LLM gateway in the model path (a gateway beside Wardyn already works) | Not built |
| KasmVNC desktops; passt for VM networking | Not built |
| SPIRE as the default identity; Dex as a production sign-in broker | Not built |
| Wardyn writing GitHub rulesets (`manage` mode); Landlock; Kata agent policy; OpenTelemetry eBPF Instrumentation (OBI) as a telemetry source (Tetragon-based eBPF telemetry already ships) | Not built |

### v1.0

| Item | Status |
|---|---|
| OpenBao secret store | Not built; the `secretstore.Store` seam ships |
| L3 MCP and tool gateway | Partly built: the per-tool-call decision plane ships. Interception of tool-call egress that bypasses the proxy does not ([THREAT-MODEL.md](threatmodel/THREAT-MODEL.md)) |
| Arbitrary-domain L2 TLS interception | Not built; targeted model and registry interception ships, opt-in |
| Cloud STS federation | Not built |
| OCSF SIEM sink | Not built; file, webhook, syslog and OTLP sinks ship |
| Docker and Compose L1 default-deny by nftables | Not built; Docker relies on L0 structural confinement. Kubernetes L1 ships as a NetworkPolicy with a boot canary |
| Cilium `toFQDNs` | Not built |
| High-availability completion | Open blockers a second replica still hits, chiefly that a registered runner holds its session with one replica; see [High availability](docs/operations/high-availability.md) |
| Kubernetes parity with Docker | Open gaps listed in [deploy/helm/wardyn/README.md](deploy/helm/wardyn/README.md) "Known gaps" |
| CC3/Vault (Kata) packaged and GA | Experimental |
| Signed action receipts | Shipped in `v0.10.0-rc.14`: checkpoints and receipts signed with the Ed25519 boot key `wardyn-audit-receipt-key`, checked offline with `wardyn audit verify` against keys pinned off the control plane ([OPERATIONS.md](docs/OPERATIONS.md#signed-checkpoints-and-receipts)). The key is held by the control plane. |
| Separation of duty on the control plane (super-admin tier) | Not built; `security_admin` separates governance authority ([THREAT-MODEL.md](threatmodel/THREAT-MODEL.md)) |

### Git-token ref confinement

- The proxy-side push-ref check is on by default and binds the brokered GitHub App path (`WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS`, `agent-run` pushes `wardyn/<run-id>/work`).
- A GitHub installation token cannot restrict itself to a ref prefix. Wardyn reads a repository ruleset back ([`internal/broker/ruleset.go`](internal/broker/ruleset.go)), grades it on the setup checklist, and refuses every `github_token` mint until one verifies when `WARDYN_GITHUB_REQUIRE_REF_RULESET` is on (default off).
- Not built: Wardyn never creates the ruleset, since that needs repo-admin access it does not request; creating one stays an operator step ([docs/POLICIES.md](docs/POLICIES.md)).
- `git_pat` pushes have receive-pack parsing (the pat scope of the same setting, default off) and `push_rules`. Only `ssh_key` sits outside any receive-pack parser, because git's SSH transport has no broker seam.

### Named gaps without a milestone

These are known ceilings. None is scheduled. Accepted residuals of the security model are in [THREAT-MODEL.md](threatmodel/THREAT-MODEL.md), not here.

- **`--agent` is required for a run that names no image.** A `task_mode=exec` run with an `--image` or an attached workspace needs no agent. A bare `wardyn run --task-mode exec --task 'echo hi'` is refused `400` because there is nothing to run it in. Defaulting the agent to `claude-code` would make an agentless run eligible for the operator's subscription credential.
- **GitLab PATs are kept out of the sandbox but not scoped.** A `git_pat` for a non-GitHub forge is injected at the proxy. GitLab has no token-minting integration, so the operator PAT's own scope is the boundary, and `WARDYN_GIT_PAT_BROKER` controls residency, not least privilege. Azure DevOps mints a run-scoped PAT in the person's name ([docs/AZURE-DEVOPS.md](docs/AZURE-DEVOPS.md)).
- **An `ssh_key` grant covers the start-up clone only.** The proxy's SSH agent closes when the clone finishes, so a `local_dir` workspace, which has no clone, has no SSH credential for pull or push. Rewrite the remote to HTTPS.
- **Team mode as a sealed multi-user product.**
  - Shipped: the `admin`, `security_admin` and `user` roles, owner scoping, capability grants and per-user `wdn_` tokens ([docs/OPERATIONS.md](docs/OPERATIONS.md) "Multi-user: who can change what").
  - Not built: SAML, SCIM provisioning of joiners and movers (SCIM removes leavers, and revokes access when a group removal moves a person; see "Leavers and SCIM"), a tenant structure, and custom roles beyond those three. Units and unit admins are described in [unit-admins.md](docs/operations/unit-admins.md) and [platform-tenancy.md](docs/operations/platform-tenancy.md).
  - The admin token and local mode stay one shared always-admin credential.
- **Age-key rotation is offline.** `wardynd -rotate-age-key` re-encrypts every stored secret in one transaction ([docs/operations/secrets-and-keys.md](docs/operations/secrets-and-keys.md#rotating-the-age-key)). The daemon must be stopped and nothing enforces that. There is no scheduled rotation.
- **A member's inline model-access grant needs an operator integration.**
  - `filterUserGrants` ([`internal/api/inline_policy.go`](internal/api/inline_policy.go)) drops a `{host, secret}` pairing the operator did not list as eligible, and audits the drop as `authz.denied` with reason `grant_pairing_not_eligible`.
  - A member whose model access rests only on a raw operator secret, with no model provider and no workspace requirement, launches without model access.
  - The supported flow, a model provider or a workspace requirement, is unaffected.
- **Drives.** Not built: cloud-drive providers (rclone, OneDrive), csi `subDir` templating, and wardynd performing NFS or SMB mounts itself. Self-service reset and a same-drive collision warning are non-goals ([docs/USERS.md](docs/USERS.md), [docs/design/user-drives-prompt.md](docs/design/user-drives-prompt.md)).

## What is not on the roadmap

- **Bring-your-own arbitrary Kubernetes manifests.** One blessed Helm chart, or nothing.
- **A feature that passes on only one target.** A feature is not done until it passes the conformance suite on Docker and kind ([ARCHITECTURE.md](ARCHITECTURE.md) "Parity rule"). The Kubernetes substrate is not at feature parity yet; see its "Known gaps" above.
- **A paid or open-core edition.** Apache-2.0 everything.
- **Interactive tool-approval routing through the toolgate FSM.** `wardyn-toolgate` routes only a non-interactive run's tool calls to the approval FSM. Upstream pins `claude`'s `--permission-prompt-tool` to non-interactive use, and the only alternative, a hook, fails open on a timeout. A person can already attach to the run and answer the prompt. An interactive run's `tool_approvals=hold` is refused `400` naming the field.
