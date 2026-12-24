# Data flow & sub-processors

A one-page answer to the question a vendor-security questionnaire always asks
first: **where does data leave, and who receives it?** Every claim below cites
the code that makes it true; there is no separate "trust us" layer.

## No vendor telemetry from `wardynd`

- Wardyn is self-hosted: the control plane (`wardynd`) makes **zero** outbound calls to any Wardyn-owned or Wardyn-operated service.
- There is no phone-home, no crash-reporting beacon, no usage-analytics endpoint, and no update-check ping.
- This was not always true — 0.4.x shipped, then removed, a funnel-tracking beacon (`POST /api/v1/runs/compose/telemetry`; see [`CHANGELOG.md`](../CHANGELOG.md)'s "Removed" entry for 0.4.4/0.4.5).
- The route now 404s and nothing calls it, and [`internal/api/routes.go`](../internal/api/routes.go) has no telemetry endpoint.
- Every destination `wardynd` itself dials is one of the operator-configured integrations below —
  - there is no hardcoded destination that isn't either a customer-supplied integration or bundled open-source infrastructure the operator runs themselves (compose's local registry/Dex/Postgres, all on the operator's own Docker network).
- The daemon's own code names a few literal hostnames, each dialled only when an operator turns the matching feature on:
  - Microsoft Graph and the Entra token endpoint, for the identity-directory connector (`internal/directory`) and the Entra sign-in paths;
  - Azure DevOps (`dev.azure.com`, `vssps.dev.azure.com`), for the Azure DevOps PAT API;
  - Azure Key Vault (`vault.azure.net`), when the key service or secret store is Azure Key Vault;
  - AWS IAM Identity Center (`oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com`), for the AWS sign-in that runs in `wardynd` and for refreshing a captured AWS sign-in;
  - GitHub's API (`api.github.com/user`), when a person binds their own GitHub token;
  - the container registries named by the image references that image admission checks.
- Each has its row below, and [Directory autocomplete](OPERATIONS.md#directory-autocomplete-outbound-calls-to-entra-and-graph) covers the directory connector.

- The one telemetry source in the system that is *not* Wardyn's is the agent harness's own:
  - Claude Code ships its own Datadog usage telemetry (`http-intake.logs.us5.datadoghq.com`), which egress policy sees and can gate like any other host —
    - it is Anthropic's product behavior, not Wardyn's.
- Wardyn suppresses it by default inside the sandbox; set `WARDYN_ALLOW_AGENT_TELEMETRY=1` to let it through.

## Outbound destinations, by component

| Component | Talks to | Configured by | Purpose |
|---|---|---|---|
| **`wardyn-proxy`** (the **L2** egress gateway every sandboxed process's traffic transits) | Whatever host the run's policy allowlists — typically an LLM API (`api.anthropic.com`, `api.openai.com`, a Bedrock regional endpoint), a git host, or an operator-declared integration host | The operator, per-policy ([`docs/POLICIES.md`](POLICIES.md)) | The model-API and any other allowed egress for the run. The threat model names this the one unavoidable data-exit path ([residual 1](../threatmodel/THREAT-MODEL.md#5-out-of-scope--published-residual-risks)); the proxy logs it. |
| **git broker** (`internal/broker`) | `github.com` / a GitHub Enterprise host, or `dev.azure.com` for Azure DevOps | The operator, via the configured SCM integration | Mints short-lived, scope-bound git credentials (installation tokens / PATs) — never a long-lived credential resident in the sandbox. |
| **OIDC auth** (`internal/auth/oidc`) | The operator's own IdP issuer URL (`WARDYN_OIDC_ISSUER`) — in the bundled Docker Compose dev stack this is a local Dex sidecar the operator runs themselves, not a Wardyn-hosted service | The operator | Human SSO login: OIDC discovery, JWKS, and the token exchange at `/auth/callback`. Group/directory *reads* are a separate opt-in component — the row below. |
| **Audit sinks** (`internal/audit/sinks`: `webhook.go`, `syslog.go`, `otlp.go`) | An operator-configured SIEM webhook URL, syslog endpoint or OpenTelemetry collector (file sink is local-disk-only, no network) | The operator, opt-in per sink (off by default) | Streams the append-only audit log to the operator's own SIEM, with hashes only for events whose Postgres write succeeded; see [below](#audit-sinks-purpose). |
| **OTLP metrics push** ([`internal/audit/sinks/otlp_metrics.go`](../internal/audit/sinks/otlp_metrics.go)) | An operator-configured OpenTelemetry collector | The operator, opt-in with the `otlp_metrics` block (off by default) | Pushes the `/metrics` series and the replica's host name, prefixed by `WARDYN_AUDIT_SOURCE` when set. Sends no audit row. |
| **Agent image pulls** (Docker daemon `docker pull`) | `ghcr.io/cjohnstoniv/agent-*` by default (Wardyn's own published OCI images — public, unauthenticated pulls, no data sent besides the standard registry protocol), or an operator-supplied registry via `WARDYN_AGENT_IMAGES` ([`docs/ENV.md`](ENV.md)) | Ships with a default; fully overridable by the operator | Pulls the agent runtime container image. No source code, secrets, or run data is part of this pull — it is a one-way image download. |
| **Upstream corporate proxy** (optional, [`docs/OPERATIONS.md`](OPERATIONS.md)'s "upstream-proxy" section) | A URL the operator pastes in as a secret | The operator | Lets `wardyn-proxy` itself egress through a corporate forward proxy — this is the operator routing Wardyn's own egress through infrastructure *they* control, the reverse direction of a sub-processor relationship. |
| **Identity-directory connector** (`internal/directory`, off unless `WARDYN_DIRECTORY_PROVIDER=entra`) | `graph.microsoft.com`, `login.microsoftonline.com` ([`internal/directory/entra.go`](../internal/directory/entra.go)) | The operator, by setting `WARDYN_DIRECTORY_PROVIDER` (unset = the whole feature off, `503 directory_unconfigured`, no connector and no read) | Backs the console's "who" autocomplete by reading the operator's own Entra tenant over daemon-side outbound HTTPS, not sandbox egress; see [below](#identity-directory-connector-purpose). |
| **Approval notifications** (`internal/notify`, off until an operator adds a channel) | The operator's webhook URL, or the SMTP relay the operator names, and, for a `teams` channel with `entra`, the Entra authority (`login.microsoftonline.com` by default) | The operator, per channel | Tells approvers a request is waiting. The payload carries the requester's principal and email unless the channel sets `redact_requester`. |
| **Key service and secret store** (`internal/secretstore`: Vault Transit, Azure Key Vault, AWS KMS) | The operator's Vault or Transit endpoint, Azure Key Vault (`vault.azure.net`), or AWS KMS in the operator's region | The operator, by choosing a `WARDYN_KEK` mode or a secret store | Wraps and unwraps data keys, so every row unwrap reaches the key service. Store mode also reads and writes secret values in Azure Key Vault. |
| **Azure DevOps PAT and Entra sign-in** (`internal/api`) | `vssps.dev.azure.com` and `dev.azure.com` for the PAT API, and `login.microsoftonline.com` for Entra tokens | The operator, by enabling an Azure DevOps connection | Mints and validates the per-person Azure DevOps credential; see [`docs/AZURE-DEVOPS.md`](AZURE-DEVOPS.md). |
| **AWS sign-in and refresh** (`internal/api`) | `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com`, in the region the operator or person names | The operator, by adding a `bedrock_sso` model provider or an AWS CLI component | Asks AWS IAM Identity Center for the sign-in link and code, and refreshes a captured sign-in with the person's refresh token. |
| **Own GitHub token binding** (`internal/api`) | `api.github.com` | The person, by adding their own GitHub token | Reads the account the token belongs to, to bind the token to that person. |
| **Image admission** (`internal/imageadmit`) | The registry of each image reference whose signature is checked | The operator, by the `images.admission` site setting or a profile's required image signers | Reads manifests, referrers, cosign tags and blobs to check an image's signature before a run starts. |
| **Console demo player** (the operator's browser, not `wardynd`) | `github.com` and `release-assets.githubusercontent.com`, Wardyn's own release assets | Ships with a default; `WARDYN_DEMO_VIDEO_BASE_URL` points it at an air-gapped mirror | The browser fetches demo video from Wardyn's GitHub release; the page's content security policy allows exactly those hosts. |

- Every row above is either
  - (a) a destination the operator explicitly configures (an integration, an IdP, a SIEM endpoint, a registry override, the directory connector),
  - or (b) a default that ships with the product and does nothing beyond that default's stated, narrow purpose (pulling the agent image).
- None of it is Wardyn collecting data *from* the deployment and sending it *to* Wardyn.

### Audit sinks: purpose

- Streams the append-only audit log to the operator's own SIEM.
- Every event **whose Postgres write succeeded** carries its hash-chain `prev_hash`/`row_hash` (migration `0047`), on every sink but `otlp`,
  - from 0.11.0 the hash also covers a per-row salt that stays in the database and in an unprojected raw export, never in a sink stream,
  - so what the SIEM holds off-box is a head hash Wardyn cannot later disown —
  - that comparison, not anything in the database, is what detects a rewritten or truncated trail ([`docs/OPERATIONS.md`](OPERATIONS.md)).
- The qualifier is load-bearing:
  - the hashes are computed by the write itself, so an event spooled during a store outage streams *without* them and is not re-streamed when the spool drains —
  - the off-box head series has a gap across an outage window, which is reconciled with `GET /audit/chain/verify`, not with the sink stream.
- Delivery loss on that endpoint being unreachable is a separate tracked gap, not a claim of guaranteed delivery.

### Identity-directory connector: purpose

- Backs the console's "who" autocomplete: reads users and groups (and App Roles where consented) from the operator's OWN Entra tenant so an admin picks a name and Wardyn stores the claim value.
- **Daemon-side outbound HTTPS**, not sandbox egress and not proxied by the egress sidecar — the same class as the IdP row above.
- Suggestions are cached in memory for 60s and never persisted; unsetting the var fully retracts the capability.

## Sub-processors are the operator's own choices, not Wardyn's

- Wardyn is not a SaaS with a fixed sub-processor list — it is software the operator runs on infrastructure they control.
- Every third party a deployment actually talks to (Anthropic, OpenAI/Azure OpenAI, AWS Bedrock, GitHub / GitHub Enterprise, Azure DevOps, the organization's own IdP, the organization's own SIEM) is a **customer-supplied integration**:
  - the operator holds the account, the credentials, and the data-processing relationship with that vendor directly.
- Wardyn's own outbound reach, as the table above shows, is limited to routing traffic *to* those operator-chosen destinations and pulling its own OCI image —
  - Wardyn itself is never a party the operator's data passes through to reach a fourth party.

## The assistant: model egress and the build-file read

The [assistant](ASSISTANT.md) is off until a super admin turns it on. These are the two ways it moves data.

- **Model egress.** An assistant session runs as a run whose egress allows only the marked model provider ([`internal/api/assistant_run.go#assistantRunPolicy`](../internal/api/assistant_run.go)).
  - Prompt inspection is on and blocking, and a scanner error blocks (same function).
  - The first message carries the records the person was shown in the preview, and the model call goes through that run's proxy ([`internal/api/assistant_context.go#Server.assistantInputs`](../internal/api/assistant_context.go)).
- **The server's build-file read.** For a repository draft, wardynd reads root files from a fixed list. The repository is one in the person's workspace, and the read goes through that workspace's existing repository access ([`internal/api/assistant_build_files.go#Server.repoBuildFiles`](../internal/api/assistant_build_files.go)).
  - The files are held on the session until the person confirms them.
  - Before then, each file is scanned for well-known secret formats; a blocking match (not `info`) holds a file back ([`internal/assistant/buildfiles.go#HeldBack`](../internal/assistant/buildfiles.go)).
  - The scan matches known secret formats only. A secret in any other format is not caught, and it is sent once the person confirms.
  - The confirmation lists each file's name and size, not its contents, so it is not a check for secrets ([`internal/api/assistant_build_files.go#assistantBuildFilesEvent`](../internal/api/assistant_build_files.go)).

## What is logged where

- **Application audit trail** — Postgres, append-only ([`internal/db/migrations/0001_init.sql`](../internal/db/migrations/0001_init.sql),
  `0004`; see [`docs/OPERATIONS.md`](OPERATIONS.md)'s audit-retention section for the
  retention/erasure posture). Never leaves the deployment unless the operator
  wires an audit sink (above).
- **Session recordings** (asciinema PTY capture) — Postgres, subject to the
  age-based retention knob (`WARDYN_RECORDING_RETENTION_DAYS`, [`docs/ENV.md`](ENV.md)). Never leaves the deployment.
  A cast holds terminal output only, never typed input. Casts made before 0.9.6 may hold keystrokes typed into an
  attached terminal, including at prompts that hide what you type, such as passwords: restrict who can read them, or
  delete them.
- **Kernel ground-truth stream** (optional eBPF/Tetragon) — lands in the same
  Postgres audit table (`internal/groundtruth`), same retention, same
  non-export-by-default posture.
- **Model prompts/completions** — traverse `wardyn-proxy` (row 1, above) to
  whichever model API the policy allows;
  - this is the one path the threat
    model explicitly does not claim to close ([LLM egress content inspection](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract); `llm_inspection` narrows
    it for the honest-agent case but is not exfil-proof).

## Related documents

- [Published residual risks](../threatmodel/THREAT-MODEL.md#5-out-of-scope--published-residual-risks) in the threat model: the full list,
  including the model-API exit path this page summarizes.
- [`docs/OPERATIONS.md`](OPERATIONS.md) — audit retention/erasure, upstream-proxy setup,
  audit-sink configuration.
- [`docs/POLICIES.md`](POLICIES.md) — how egress destinations are allowlisted per run.
- [`docs/AUDIT-ACTIONS.md`](AUDIT-ACTIONS.md) — the full audit action vocabulary (what gets
  recorded, not where it's sent).
