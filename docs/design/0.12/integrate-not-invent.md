# 0.12 Integrate, do not invent: held integrations

Status: **Design record. Nothing in it is built, scheduled or supported, and nothing in it is a product claim.**
Each item stays here until its semantics and its migration have been demonstrated against the real component.
Names are used nominatively; no endorsement by or of any project is implied.

## Decision

- Wardyn uses established cryptographic primitives. The table records Wardyn-built mechanisms reviewed so far and candidate upstream replacements.
- Not yet evaluated: the OCI registry client, the vault adapters and the SSH gateway.
- Each item below names what Wardyn does today, the upstream component that might replace a Wardyn-built part, and what has to be shown first.
- Until an item leaves this record, the Wardyn-built part stays the enforcing path, and its fail-closed behaviour is unchanged.
- Every licence below was read from the project's own licence file at the version named, on 2026-12-03.
- A GPL component (KasmVNC, passt) may only ever run as a separate process. Nothing is linked, vendored or copied.
- No public page says any of these integrations exists. Docs change only when an item ships.

## How an item leaves this record

1. A test against the real upstream component shows each semantic in its section, including every refusal path.
2. The migration is shown both ways: existing runs, rows and receipts keep working, and a rollback restores the Wardyn-built path.
3. The licence is re-read at the exact version adopted, and recorded with the change.
4. The change keeps every fail-closed path: an upstream failure, timeout or unknown answer refuses.
5. Only then do the user docs, [Pluggability](../../PLUGGABILITY.md) and the [roadmap](../../../ROADMAP.md) say it ships.

## Summary

| Item | Wardyn-built part today | Upstream candidate | Licence read | Copyleft |
|---|---|---|---|---|
| Egress data plane | `wardyn-proxy`, the per-run enforcement point | Envoy | Apache-2.0 | No |
| Audit transparency | Signed checkpoints under a key the control plane holds | Tessera, Rekor v2 | Apache-2.0 | No |
| LLM gateway in the model path | Vendor routes, credential injection and inspection inside `wardyn-proxy` | agentgateway, LiteLLM, Portkey, the Envoy AI Gateway project | Apache-2.0; MIT; MIT outside `enterprise/` | No |
| MCP broker | The proxy's per-run broker: blocked `tools/call` refused, per-call approval, blocked tools dropped from tool lists, server credential added | An MCP gateway such as agentgateway | Apache-2.0 | No |
| Desktop server | Xvfb, x11vnc, websockify and noVNC behind an RFB filter | KasmVNC | GPL-2.0 | **Yes** |
| VM network | `wardyn-vmnet`, a user-space relay to the proxy | passt | GPL-2.0-or-later | **Yes** |
| Identity and sign-in | `embedded` run identity; Dex only as a test sign-in profile | SPIRE as the default, Dex as a production broker | Apache-2.0 | No |
| Forge push rules, `manage` mode | Verify only: Wardyn reads a ruleset back | A Wardyn reconciler writing GitHub rulesets | none (would be Wardyn code) | No |
| Agent self-confinement | none; Landlock evaluated and rejected | go-landlock in Wardyn's own images | MIT | No |
| Kata agent policy | Two hypervisor annotations stripped; runtime annotations refused | Kata agent policy and `genpolicy` | Apache-2.0 | No |
| In-sandbox telemetry | Tetragon-compatible event ingest; OTLP audit sinks | OpenTelemetry eBPF Instrumentation (OBI) | Apache-2.0 | No |

## 1. Envoy as the egress data plane

### Today

- `wardyn-proxy` is the enforcement point and is not swappable; [Pluggability](../../PLUGGABILITY.md#ingress--egress-controls) lists what a replacement would have to reimplement.
- The decision is a seam: [`internal/egress/evaluator.go#Evaluator`](../../../internal/egress/evaluator.go) decides only the host verdict and the method. An evaluation error is a deny.
- The proxy keeps the private-IP guard, the first-use approval hold, post-verdict IP vetting and credential injection around that seam.
- A live deny arrives on the narrowing socket, is enforced at once and is never removed ([`internal/egress/proxy/narrow_server.go#Server.ServeNarrow`](../../../internal/egress/proxy/narrow_server.go)).
- A request that waited on a person is checked again before it goes ([`internal/egress/proxy/deny_after_wait.go#Proxy.denialAfterWait`](../../../internal/egress/proxy/deny_after_wait.go)).
- The sandbox's own `Authorization` header is stripped before a brokered credential is injected ([`internal/egress/proxy/local_routes.go`](../../../internal/egress/proxy/local_routes.go)).

### What would have to be demonstrated

| Semantic | Why it is open |
|---|---|
| A request held for a person's approval, then refused if a deny landed while it waited | Holding an external authorisation call for minutes has not been shown |
| A failed or timed-out decision refuses | Envoy's `ext_authz` field `failure_mode_allow` defaults to `false` upstream; a deployment would have to pin it and test it |
| Live denies apply at once and only narrow | The narrowing socket has no Envoy counterpart in this design |
| Brokered credentials, git receive-pack parsing, recording upload and the decision log behave as they do today | Each is Wardyn code inside the proxy today |

### Migration

- Every per-run decision row would have to match the current proxy's rows, so audit consumers see no change.
- Rollback is the current sidecar image, so both would ship side by side for at least one release.

## 2. A transparency log for audit checkpoints

### Today

- wardynd signs a checkpoint over new chained audit rows every `1m` by default (`WARDYN_AUDIT_CHECKPOINT_INTERVAL`), with the Ed25519 key `wardyn-audit-receipt-key` ([`cmd/wardynd/main.go#secretAuditReceiptKey`](../../../cmd/wardynd/main.go)), signed by [`internal/auditsign`](../../../internal/auditsign).
- The statement is Wardyn's own JSON format, `wardyn-audit-checkpoint/2`, chained by the previous statement's hash ([`internal/auditreceipt/statement.go#Statement`](../../../internal/auditreceipt/statement.go)). That hash is `StatementHash`, the sha256 of the statement's exact text ([`internal/auditreceipt/statement.go#StatementHash`](../../../internal/auditreceipt/statement.go)).
- As of v0.11.0-rc.12 (2026-12-03), `/2` is signed with Ed25519 only. This record reads that baseline. A change to the signing algorithm after rc.12 would change this section, not its design. That change has happened: where the key and every replica can, the checkpointer now signs a hybrid Ed25519 and ML-DSA-87 statement under `wardyn-audit-checkpoint/3` ([POST-QUANTUM.md](../../POST-QUANTUM.md)), and `/2` stays for Ed25519-only checkpoints. The design below reads the `/2` baseline.

> [!WARNING]
> The control plane holds the signing key, so whoever holds it can still sign rewritten rows. Earlier statements copied off-box are the control ([THREAT-MODEL.md](../../../threatmodel/THREAT-MODEL.md)).

- Wardyn already reads a transparency log as a client: an image key signature must be in the transparency log unless `transparency_log` is `false` ([`internal/types/site_image_admission.go#SiteImageAdmission`](../../../internal/types/site_image_admission.go)).

### What would have to be demonstrated

| Semantic | Why it is open |
|---|---|
| Only statement hashes enter the log, never audit rows | Audit rows are the organisation's data; a public log would also publish volume and timing |
| The signed statement stays byte-for-byte what is signed today | The log leaf is the statement's hash, so a statement that carried its own inclusion proof would change the bytes it is the hash of: the proof cannot sit inside the leaf it proves |
| A witness the control-plane operator does not run cosigns each log checkpoint | A log embedded in wardynd (Tessera is a Go library) has the same holder as the key, so it closes nothing alone |
| `wardyn audit verify` refuses a statement missing from the log, and a split view | The verifier reads Wardyn's statement format only. One valid inclusion path proves membership in one tree and nothing about a second; split-view detection needs the trust policy and consistency evidence below |
| Who runs the log and the witnesses, and what happens when they are down | A log outage must not silently skip or weaken a checkpoint |

### Where the proof lives

- The leaf is the hash of the signed statement, so the statement is immutable: no new field, no new format version for the log.
- The inclusion proof and the witnessed log head are attached to the outer receipt that carries the statement and its signature (`auditreceipt.Bundle`), beside it and outside the signed bytes.
- A receipt without them still verifies exactly as today. A verifier told to require the log refuses a receipt that lacks them.

### Checkpoint trust policy

Before any claim about split views, the verifier would need all of this, each part demonstrated:

- A log public key, or a witness key set and a threshold, that the verifier holds from outside the control plane and outside the log operator. A head the log serves about itself is not evidence.
- A witnessed head: the log head, signed by at least the threshold of those witnesses, that the receipt's proof is checked against.
- Consistency evidence: a consistency proof (RFC 9162 sections 2.1.3 and 2.1.4) from the last head the verifier saw to the head in this receipt, so a log that shows two verifiers different histories is caught. The verifier keeps the last head it accepted.
- A refusal when any part is missing, stale beyond a stated age, or signed by too few witnesses. Membership in one tree is the only claim without them.

### Migration

- Receipts signed before the change keep verifying under the pinned keys, unchanged.
- The log work adds nothing to the statement: `wardyn-audit-checkpoint/2` and the hybrid `/3` stay as they are, and the old receipts stay readable because nothing in the statement changes.

## 3. An LLM gateway in the model path

### Today

- An external gateway runs **beside** Wardyn: a model provider's `base_url` points at it, and `wardyn-proxy` stays the enforcement point. See [Pluggability](../../PLUGGABILITY.md#an-external-ai-gateway-for-example-agentgateway) and [the setup page](../../operations/ai-gateway.md).
- The vendor hosts are constants in [`internal/egress/proxy/llm_routes.go`](../../../internal/egress/proxy/llm_routes.go) (`anthropicHost`, `openaiHost`); there is no gateway seam.
- The proxy injects the credential, so the key is never in the sandbox, and inspects the request on the endpoints it covers.

### What is held

- Moving credential injection, routing or inspection out of `wardyn-proxy` into a gateway, or adding a gateway seam.

| Semantic | Why it is open |
|---|---|
| The provider key is never resident in the sandbox | A gateway holding injection moves the key to a second process Wardyn does not confine |
| Inspection coverage is reported per endpoint, as today | Each gateway's inspection would have to be measured on its own |
| A gateway failure refuses the call | Failover to another provider is a gateway feature that must not bypass a policy |
| The gateway's log joins the run's audit rows | Today the join uses the opt-in `X-Wardyn-Call-Id` on the beside-Wardyn path only |

### Candidates and licences

- agentgateway `v1.7.0`, the version Wardyn's nightly gateway job pins ([gateway.yaml](../../../deploy/kind/gateway/gateway.yaml)): Apache-2.0.
- LiteLLM `v1.83.10-stable`: MIT, except content under `enterprise/`, which its licence file puts under a separate licence. Not uniformly MIT.
- Portkey gateway `v1.15.2`: MIT.
- The Envoy AI Gateway repository now redirects to `theagentrouter/agent-router` (GitHub API, 2026-12-03); `v1.3.0` is Apache-2.0.

## 4. KasmVNC for desktops

### Today

- The desktop image is Xvfb, openbox, x11vnc, websockify and noVNC `1.6.0`, each a separate package ([novnc Dockerfile](../../../deploy/images/novnc/Dockerfile)).
- x11vnc is already GPL-2.0-only and ships as its own process, listed in [THIRD-PARTY-GPL.md](../../../deploy/images/THIRD-PARTY-GPL.md).
- The relay requires RFB: a desktop whose server does not speak RFB is closed and audited ([`internal/api/uigateway_clipboard.go#Server.uiFilterUpgrade`](../../../internal/api/uigateway_clipboard.go)).
- Desktop recording reads the same RFB stream ([`internal/api/uigateway_record.go`](../../../internal/api/uigateway_record.go)).

### What would have to be demonstrated

- KasmVNC's README says it "has broken from the RFB specification" and "does not support legacy VNC viewer applications".
- So the clipboard filter would close the desktop, and recording would fail, on it today.
- A new parser for KasmVNC's protocol would be a Wardyn-built filter, which this record does not allow. The item holds until KasmVNC offers a mode the existing filter passes, or is dropped.

> [!IMPORTANT]
> **Copyleft.** KasmVNC's `LICENSE.TXT` at `v1.5.2` is the GNU GPL version 2 text. A sampled source header (`common/rfb/VNCServerST.cxx`) reads "version 2 of the License, or (at your option) any later version".
> It could only run as a separate process in an image, as x11vnc does today, with its notice in the GPL notice file.

## 5. passt for VM networking

### Today

- A desktop VM's network is `wardyn-vmnet`: QEMU's `-netdev stream` socket on one side and the run's proxy on the other, in an unprivileged container ([`internal/vmnet/relay.go`](../../../internal/vmnet/relay.go)).
- It answers DNS with synthetic addresses and asks the proxy before the guest's TCP handshake completes. A refusal is a reset, and an approval hold is a held SYN.
- It tunnels only after the first flight passes the TLS server-name check, and drops and reports every other frame.

### What would have to be demonstrated

- passt's README describes "a translation layer between a Layer-2 network interface and native Layer-4 sockets", needing no privileges. It speaks QEMU's socket back end since QEMU `7.2`.
- passt opens a host socket to the destination. Wardyn needs each flow put to the proxy under the name its DNS answer gave, and held for approval.
- That binding, the held SYN and the server-name check are not passt features. Rebuilding them around passt would keep the Wardyn-built part and add a second stack.
- The macOS guest path (`wardyn-vmnet -stdio`) uses its own framing and is out of scope until the Linux path is shown.

> [!IMPORTANT]
> **Copyleft.** passt at tag `2026_10_02.cba3570` is GPL-2.0-or-later (`SPDX-License-Identifier` in `passt.c`; `LICENSES/GPL-2.0-or-later.txt`). Its `LICENSES/` also holds a BSD-3-Clause text.
> It could only run as a separate process, never linked into a Wardyn binary.

## 6. SPIRE and Dex

### Today

- SPIRE is already a provider: `spire`, experimental, off by default and Kubernetes only ([SPIRE identity](../../operations/spire.md)). It is built against SPIRE `1.16.0` but has not yet run against a live SPIRE server.
- Docker and remote runners keep the bearer token, and a `docker:` attestor selector refuses boot.
- Dex runs as the opt-in compose `sso` profile and the kind sign-in overlay that CI signs in through; the Helm chart carries none ([ARCHITECTURE.md](../../../ARCHITECTURE.md)).
- The two Dex pins differ: `v2.46.1` in [docker-compose.yaml](../../../deploy/compose/docker-compose.yaml) and `v2.40.0` in [dex.yaml](../../../deploy/kind/sso/dex.yaml).

### What is held

| Item | What has to be shown |
|---|---|
| SPIRE as the default, or beyond Kubernetes | A live SPIRE server run, and a Docker attestation path; a switch back to `embedded` refuses every spire-minted token today |
| Dex as a supported production broker | Which connectors Wardyn would stand behind. Dex's own docs call its SAML connector unmaintained and "likely vulnerable to authentication bypass vulnerabilities", with no refresh tokens |

## Later items

### `manage` mode for GitHub rulesets

- Today Wardyn reads a repository ruleset back and grades it ([`internal/broker/ruleset.go#githubMinter.VerifyRefRuleset`](../../../internal/broker/ruleset.go)). It never creates one ([roadmap](../../../ROADMAP.md#git-token-ref-confinement)).
- `manage` mode would have Wardyn write and repair rulesets. That is a Wardyn-built reconciler: drift detection, conflict with operator-authored rules, and ownership of bypass lists.
- GitHub's REST docs list `"Administration" repository permissions (write)` for "Create a repository ruleset". Wardyn's token ceiling drops `administration` today ([`internal/broker/scope.go#clampGitHubPermissions`](../../../internal/broker/scope.go)).
- Held: verify only stays the design, with rules authored by the operator.

### Landlock

- Evaluated and rejected on 2026-07-06 ([THREAT-MODEL.md](../../../threatmodel/THREAT-MODEL.md)): `landlock_restrict_self()` confines the calling process tree, and wardynd parents no container process.
- The rejection said to revisit if Wardyn ships its own base image. [`deploy/images/base`](../../../deploy/images/base) has existed since 2026-08-26.
- Still open: custom images would not carry it, and a kernel without Landlock (before Linux `5.13`, per go-landlock's README) must refuse rather than run unconfined.
- Also open: whether Landlock holds under CC2's gVisor kernel. Candidate: go-landlock `v0.11.2`, MIT.

### Kata agent policy

- Today CC3 (Kata) is experimental. Wardyn strips two hypervisor annotations ([`internal/runner/docker/hardening.go#stripDangerousKataAnnotations`](../../../internal/runner/docker/hardening.go)).
- Boot also refuses chart `podAnnotations` under `io.katacontainers.` ([ENV.md](../../ENV.md)), so an operator cannot pass a policy through the chart.
- Kata's default policy allows every agent API request. A policy can reject `ExecProcess`, and `genpolicy` generates one from a Kubernetes YAML file.
- To show: Wardyn's attach and exec still work under a generated policy. On Kubernetes, Wardyn's exec adds an ephemeral container to the running pod ([`internal/runner/k8s/exec.go#Driver.Exec`](../../../internal/runner/k8s/exec.go)).
- Candidate: Kata Containers, Apache-2.0 at `3.31.0`, Wardyn's install floor, and at `4.4.0`.

### OpenTelemetry eBPF Instrumentation (OBI)

- Today Wardyn ingests Tetragon-compatible host events and ships OTLP audit sinks ([`internal/audit/sinks/config.go`](../../../internal/audit/sinks/config.go)).
- The host sensor is blind to CC2, CC3 and VM guests ([`internal/api/runs_dispatch_sensor_bypass.go#sensorBypassReason`](../../../internal/api/runs_dispatch_sensor_bypass.go)). Host eBPF instrumentation would be blind in the same places.
- To show: what OBI adds over the proxy's decision log, and that it records no request content. Candidate: `v1.0.0`, Apache-2.0.

## Licences read

| Component | Version read | File read | Licence | Copyleft |
|---|---|---|---|---|
| Envoy | `v1.40.2` | `envoyproxy/envoy` `LICENSE` | Apache-2.0 | No |
| Tessera | `v1.0.4` | `transparency-dev/tessera` `LICENSE` | Apache-2.0 | No |
| Rekor v2 | `v2.4.2` (Wardyn's indirect module pin), `v2.4.8` | `sigstore/rekor-tiles` `LICENSE` | Apache-2.0 | No |
| agentgateway | `v1.7.0`, `v1.8.1` | `agentgateway/agentgateway` `LICENSE` | Apache-2.0 | No |
| LiteLLM | `v1.83.10-stable`, `v1.112.1` | `BerriAI/litellm` `LICENSE` | MIT outside the enterprise directory, which has its own licence | No, but mixed |
| Portkey gateway | `v1.15.2` | `Portkey-AI/gateway` `LICENSE` | MIT | No |
| agent-router (`envoyproxy/ai-gateway` redirects to it) | `v1.3.0` | `theagentrouter/agent-router` `LICENSE` | Apache-2.0 | No |
| KasmVNC | `v1.5.2` | `kasmtech/KasmVNC` `LICENSE.TXT` | GPL-2.0 text; sampled header says version 2 or later | **Yes** |
| passt | `2026_10_02.cba3570` | `passt.top` `LICENSES/GPL-2.0-or-later.txt`, `passt.c` | GPL-2.0-or-later; a BSD-3-Clause text also present | **Yes** |
| SPIRE | `v1.16.0` | `spiffe/spire` `LICENSE` | Apache-2.0 | No |
| Dex | `v2.46.1`, `v2.40.0` | `dexidp/dex` `LICENSE` | Apache-2.0 | No |
| go-landlock | `v0.11.2` | `landlock-lsm/go-landlock` `LICENSE` | MIT | No |
| Kata Containers | `3.31.0`, `4.4.0` | `kata-containers/kata-containers` `LICENSE` | Apache-2.0 | No |
| OBI | `v1.0.0` | `open-telemetry/opentelemetry-ebpf-instrumentation` `LICENSE` | Apache-2.0 | No |

## Sources

All read on 2026-12-03.

- Envoy `ext_authz` API, `failure_mode_allow`: <https://github.com/envoyproxy/envoy/blob/v1.40.2/api/envoy/extensions/filters/http/ext_authz/v3/ext_authz.proto>
- Tessera README: <https://github.com/transparency-dev/tessera/blob/v1.0.4/README.md>
- Rekor v2 README: <https://github.com/sigstore/rekor-tiles/blob/v2.4.8/README.md>
- Certificate Transparency Version 2.0, Merkle audit and consistency proofs (RFC 9162 sections 2.1.3 and 2.1.4): <https://www.rfc-editor.org/rfc/rfc9162#section-2.1.3>
- KasmVNC README: <https://github.com/kasmtech/KasmVNC/blob/v1.5.2/README.md>
- passt README: <https://passt.top/passt/tree/README.md?h=2026_10_02.cba3570>
- Dex SAML connector: <https://github.com/dexidp/website/blob/main/content/docs/connectors/saml.md>
- Kata agent policy: <https://github.com/kata-containers/kata-containers/blob/4.4.0/docs/how-to/how-to-use-the-kata-agent-policy.md>
- go-landlock README: <https://github.com/landlock-lsm/go-landlock/blob/v0.11.2/README.md>
- OBI README: <https://github.com/open-telemetry/opentelemetry-ebpf-instrumentation/blob/v1.0.0/README.md>
- GitHub repository rulesets REST API: <https://docs.github.com/en/rest/repos/rules?apiVersion=2022-11-28>
