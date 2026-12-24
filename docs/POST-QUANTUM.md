# Post-quantum cryptography in Wardyn: hybrid key exchange, ML-KEM and ML-DSA

- This page states what Wardyn 0.12.0 protects with post-quantum cryptography, and what stays classical.
- It is for a security team, an operator who wants to require hybrid post-quantum TLS, and anyone searching for sandbox ML-KEM, ML-DSA or PQC support.
- Every row separates **configured policy** from **observed evidence**. Wardyn offers hybrid post-quantum key exchange (X25519MLKEM768 and two NIST-curve hybrids) and, where the build allows, hybrid Ed25519 plus ML-DSA-87 audit checkpoints. Certificates and several signatures stay classical.

> [!NOTE]
> The table below has one row per link in the code's posture list (`internal/pqposture`), and `TestPostQuantumPage_MatchesPosture` fails when the page and the code disagree on which links exist. The live values for a running deployment come from `GET /api/v1/post-quantum/posture` and `wardyn doctor`. `wardyn-peers` is wardynd's internal listener, the decision-sink session and a replica's dial. It excludes `wardyn-runnerd`'s session to the organisation, and the MCP relay hop ([Not encrypted by Wardyn](#not-encrypted-by-wardyn)).

## Capability table

Defaults shown: a standard build that can sign ML-DSA, `egress.tls.post_quantum: report`, `WARDYN_SSH_POST_QUANTUM=report`, the SSH gateway on. With `require` on egress the egress rows change as the sections below say. With the SSH gateway off the row reads disabled. The audit row states what this process can do, not which checkpoint type it is writing now.


| ID | Link | Configured policy | Observed evidence | Classical parts that remain |
|---|---|---|---|---|
| `wardyn-peers` | Wardyn-to-Wardyn peers | Require hybrid: `X25519MLKEM768`, `SecP256r1MLKEM768`, `SecP384r1MLKEM1024`. Not covered: the MCP relay hop, which is plain HTTP. Under Go's FIPS mode (`fips140=on` or `only`) only the two `SecP` groups. | Enforced at the handshake: a peer without a hybrid group is refused. No per-connection record. | ECDSA P-256 (internal CA, the decision sink's pinned key). |
| `egress-agent-leg` | MITM agent leg | The sandbox client's choice among the proxy's Go defaults, hybrids offered first. Not enforced, even under `require`. | `agent_tls_group`, per connection, on a row the proxy writes for a terminated tunnel (`plaintext` for plain HTTP). A runner's spooled rows carry it only from spool record version 3. | ECDSA P-256 leaf from the run's CA. The client's TLS stack is the agent's own. |
| `egress-origin-leg` | MITM origin leg | `report`: Go's defaults, hybrids offered first. `require` hybrid: a classical or plain-HTTP origin is refused before any request byte. | `origin_tls_group`, per connection, on a row the proxy writes for a terminated tunnel. A runner's spooled rows carry it only from spool record version 3. | The origin's WebPKI certificate. |
| `egress-opaque-connect` | Opaque CONNECT | `report`: allowed: the sandbox and the origin negotiate end to end. `require`: refused before the dial: only terminated hosts are reachable over CONNECT. | `unknown`. The proxy does not see the handshake. | Not visible to Wardyn; no algorithm can be inferred. The origin's own, unseen. |
| `public-api` | Public API (client to ingress or wardynd) | Ends at an ingress or at wardynd's own listener, and wardynd cannot tell which: not Wardyn's to configure. | `unknown`. Wardyn cannot see the client's connection to an ingress. | Not visible to Wardyn; no algorithm can be inferred. The operator's certificate, unseen. |
| `wardynd-connection` | Connection that reached wardynd | wardynd's own listener: Go's defaults, hybrids offered first, when it serves TLS; plain HTTP otherwise. | The group of the connection that asks, in observed_groups: the immediate connection to wardynd, which may be an ingress's hop and not the client's own. `unknown` when TLS does not end at wardynd, or the connection reported no group. | The operator's certificate, unseen: its algorithm is not visible to Wardyn. |
| `ssh-gateway` | SSH gateway | `mlkem768x25519-sha256`, `curve25519-sha256`, `curve25519-sha256@libssh.org`, `ecdh-sha2-nistp256`, `ecdh-sha2-nistp384`, `ecdh-sha2-nistp521`, `diffie-hellman-group14-sha256`. Under GODEBUG=fips140=on: `mlkem768x25519-sha256` and the three ecdh-sha2 exchanges. Under GODEBUG=fips140=only: the three ecdh-sha2 exchanges only. With the gateway off: disabled: WARDYN_SSH_LISTEN or the host key is not set. | Not recorded: the gateway offers the list and logs no negotiated key exchange. Not applicable when the gateway is off. | The `ssh-ed25519` host key; with the gateway off, none: the gateway is off. |
| `audit-checkpoints` | Audit checkpoints | Hybrid-capable: Ed25519 and ML-DSA-87 over the same bytes, once its hybrid key loads and every live replica can. Otherwise Ed25519 only: this process cannot sign ML-DSA (FIPS mode, or no ML-DSA in the build). | The algorithm set each checkpoint names in its signed bytes. | Ed25519, plus ML-DSA-87 when hybrid; an older checkpoint stays Ed25519 only. |
| `azure-kek-wrap` | Azure KEK wrap | Opt-in: an oct-HSM AES-256 key (kty `oct-HSM`; a generic `oct` key is refused) wraps data keys with A256KW (`WARDYN_AZURE_KEK_KEY`); an RSA key keeps the older RSA wrap. Not live-qualified by the project; operator qualifies. | The weakest group of the TLS connections that carried a wrap or unwrap since boot, recorded by the Azure client; `/setup/status` names it only when it is classical. | The row binding is signed with ES256 (EC P-256), and the key service's TLS certificate is WebPKI. |

## What stays classical

- **Certificate authentication.** Every certificate Wardyn issues or checks is classical: ECDSA P-256 on the internal CA, the run's CA and the decision sink's pinned key, and WebPKI certificates on the origin leg.
- **Row binding.** The Azure key wrap signs each row's binding with ES256. That is an integrity check on the row, not what keeps the data key secret.
- **The agent leg.** The client inside the sandbox is the agent's own TLS stack. Wardyn offers hybrid groups first and records what the client chose.
- **The SSH host key.** It is `ssh-ed25519`. Only the key exchange is hybrid.
- **Earlier checkpoints.** A checkpoint written before hybrid signing, or by a FIPS replica, carries an Ed25519 signature only.
- **Backups.** A database backup taken before the Azure move stays RSA-wrapped.
- **An older age key.** A deployment that keeps the X25519 age key an earlier release minted keeps a classical key until it rotates (see [The secret store's age key](#the-secret-stores-age-key)).
- **Backups and keys carried across a rotation.** A backup taken under an X25519 age key stays wrapped under that key. Rotation rewraps each data key and per-person key and does not replace them, or the boot keys, so what such a backup holds, those keys included, is only as strong as that X25519 key.

## The secret store's age key

- `WARDYN_AGE_KEY` and `WARDYN_PLATFORM_KEY_FILE` each hold an age key. `wardynd -gen-age-key`, `wardynd -rotate-age-key` and a local-mode boot with no key mint a hybrid key: ML-KEM-768 with X25519, written `AGE-SECRET-KEY-PQ-1…`, its public form `age1pq1…`.
- An X25519 key (`AGE-SECRET-KEY-1…`), the only kind releases before 0.12 minted, is still read. Every row sealed under it opens as before.
- The age key encrypts no value. Each row's data key is wrapped with AES-256-GCM under a key derived from the age key's secret text with HKDF-SHA256. The row names that key by a hash of the public form.
- The recovery manifest records the full public form (`age_recipient`): a classical X25519 public key for an older key, an ML-KEM-768 and X25519 public key for a hybrid one.
- To move to a hybrid key, rotate on this release: `wardynd -rotate-age-key <key-file>` ([Rotating the age key](operations/secrets-and-keys.md#rotating-the-age-key)). It mints a hybrid key and rewraps every row in one transaction. It does not change `WARDYN_PLATFORM_KEY_FILE`'s key: the boot keys stay under it, and this release has no rotation for that key, so an X25519 platform key stays classical.
- Any key minted on 0.12 is hybrid, on a new install or for a new `WARDYN_PLATFORM_KEY_FILE`. No earlier release starts on one, `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` or not.
- Rolling back: a release before 0.12 cannot parse a hybrid key, so it refuses to start and reads nothing. Going back means the Postgres dump and the `.bak` key file from before the rotation, as for any rotation.
- Several replicas read the one key their Secret holds. No replica given a key mints one. A replica started with no `WARDYN_AGE_KEY` mints a throwaway key of its own, which the chart refuses on a persistent database.
- Under `GODEBUG=fips140=on`, the `-fips` image's default, a hybrid key works. Under `fips140=only` neither kind can be used, since both contain X25519: use a key service.

## Not visible to Wardyn

- **The client's connection to the API.** Wardyn cannot tell whether TLS ends at an ingress or at its own listener, so the client's key exchange is reported `unknown`. The one group wardynd sees is that of the connection that reached it, possibly an ingress's hop. It has its own row and is never attributed to the client.
- **Opaque CONNECT.** The proxy forwards the bytes of a tunnel it does not terminate, so it cannot see or change the key exchange or the certificate. Wardyn reports `unknown`. `require` refuses these tunnels.
- Neither is listed as classical or hybrid, because Wardyn has no evidence either way.

## Not encrypted by Wardyn

- **The MCP relay hop.** An MCP server that starts from a command runs in a sandbox of its own, with its own proxy. The run's proxy calls that proxy over plain HTTP, whatever `egress.tls.post_quantum` says.
- The request and response bodies and the relay token cross that link unencrypted. On Kubernetes it is pod-to-pod traffic: use a network plugin that encrypts it where the cluster network is not trusted.

## FIPS builds

- Only `ghcr.io/cjohnstoniv/wardynd-fips` is a FIPS build. The egress proxy and `wardyn-runnerd` have no FIPS build, so their links use the standard groups.
- It is built with `GOFIPS140=v1.0.0-c2097c7c`. That Go cryptographic module snapshot holds ML-KEM and no ML-DSA: the snapshot's source archive has no `mldsa` file and six `mlkem` files (checked in Go 1.27.4's `lib/fips140`).
- So a FIPS replica writes Ed25519-only `checkpoint/2` rows. It reads a hybrid checkpoint's Ed25519 half only.
- TLS between Wardyn peers drops the `X25519MLKEM768` group whenever Go's FIPS mode is on (`GODEBUG=fips140=on`, the `-fips` image's default, or `only`): only the two `SecP` groups are used.
- The gateway offers its configured list, filtered by x/crypto. `GODEBUG=fips140=on`: `mlkem768x25519-sha256` and the three `ecdh-sha2-nistp*` exchanges: x/crypto registers no plain `curve25519-sha256` or `diffie-hellman-group14-sha256` in FIPS mode. `GODEBUG=fips140=only`: the three `ecdh-sha2-nistp*` exchanges.
- `WARDYN_AUDIT_REQUIRE_HYBRID` and `WARDYN_SSH_POST_QUANTUM=require` are refused at boot on a FIPS build.
- Wardyn itself holds no FIPS certification. See [Secrets and keys](operations/secrets-and-keys.md) for what the module snapshot is and what was exercised.

## Policy knobs

| Knob | Values | Default | What it does |
|---|---|---|---|
| `egress.tls.post_quantum` (`PUT /governance/egress-baseline`, field `tls_post_quantum`) | `report`, `require` | `report` | `report` records `agent_tls_group` and `origin_tls_group` on the rows of a terminated tunnel. `require` refuses non-hybrid and unobservable origins. |
| Internal links | none | require hybrid | Wardyn peers refuse a peer that negotiates no hybrid group. There is no setting to relax it. `wardyn-runnerd`'s own session to the organisation does not require one. |
| `WARDYN_SSH_POST_QUANTUM` (`-ssh-post-quantum`) | `report`, `require` | `report` | `require` offers `mlkem768x25519-sha256` alone. A client without it cannot connect. |
| `WARDYN_AUDIT_REQUIRE_HYBRID` | bool | `false` | The signer writes no Ed25519-only checkpoint. While a hybrid one cannot be written, it signs nothing. |
| `wardyn audit verify --require-hybrid-from <seq>` | a sequence number | off | Fails an Ed25519-only checkpoint that covers that seq or later. Reads only the file and the pinned keys. |
| `WARDYN_AZURE_KEK_KEY` | an oct-HSM key id | RSA key | Wraps data keys with A256KW. See [Azure key wrap without RSA](operations/azure-oct-hsm-kek.md). |

## Require hybrid post-quantum TLS on egress

1. Read where the deployment stands: `wardyn doctor`, or `GET /api/v1/post-quantum/posture` as an administrator or `security_admin`.
2. Look at the egress rows of a representative run. `origin_tls_group` names the group each origin negotiated. `unknown` marks an opaque tunnel. A runner-hosted run's spooled rows carry the groups only from spool record version 3.
3. Set `tls_post_quantum` to `require` in the egress baseline (`PUT /governance/egress-baseline`). A governance write, so it follows the same approval as the baseline hosts.
4. Expect the reachable set to shrink. Opaque CONNECT tunnels are refused before the dial. Only hosts the proxy terminates stay reachable over CONNECT. A terminated origin that negotiates a classical group, and a plain-HTTP origin, is refused with a 403 and a `policy:post-quantum` row.
5. A runner or proxy older than this release refuses such a run, and an MCP server's own sandbox proxy refuses the config, so that sandbox does not start.

## Check a hybrid audit checkpoint

- Update the `wardyn` CLI first. An older `wardyn audit verify` fails a `wardyn-audit-checkpoint/3` with `bad_statement`.
- `wardyn audit keys --pinned <saved file> -o <new file>` writes the new key file only if it extends the saved one.
- `wardyn audit verify --require-hybrid-from <seq>` names an Ed25519-only checkpoint written after a hybrid one as a failure. Use it only for checkpoints written once `WARDYN_AUDIT_REQUIRE_HYBRID` is set on every replica.
- The runbook is in [Operations](OPERATIONS.md#signed-checkpoints-and-receipts).

## Frequently asked questions

### Is Wardyn post-quantum ready?

- Partly, and the table says which parts.
- Wardyn's internal listener, the decision-sink session and a replica's dial to another replica require hybrid post-quantum key exchange. `wardyn-runnerd`'s session to the organisation does not. Egress and the SSH gateway offer it. Egress records the group of each leg it terminates. The SSH gateway records nothing about the exchange.
- Audit checkpoints can carry a hybrid Ed25519 and ML-DSA-87 signature where the build can sign ML-DSA (not under FIPS mode).
- Certificates and the agent's own TLS stack stay classical. The opaque CONNECT path and the client's connection to the API are not visible to Wardyn. Wardyn claims nothing beyond the table.

### Which algorithms does Wardyn use?

- Key exchange: `X25519MLKEM768`, `SecP256r1MLKEM768` and `SecP384r1MLKEM1024` in TLS, and `mlkem768x25519-sha256` in SSH. ML-KEM is specified in FIPS 203.
- Signatures: Ed25519 plus ML-DSA-87 on audit checkpoints. ML-DSA is specified in FIPS 204, and ML-DSA-87 is its largest parameter set.
- Implementations: Go's `crypto/tls`, `crypto/mlkem` and `crypto/mldsa`, and `golang.org/x/crypto/ssh`. Wardyn adds no cryptographic primitive of its own.

### What stays classical?

- See [What stays classical](#what-stays-classical): certificates, the row binding, the agent leg, the SSH host key and earlier checkpoints.
- The client's connection to the API and opaque CONNECT are listed apart in [Not visible to Wardyn](#not-visible-to-wardyn), because Wardyn cannot see their algorithms.

### How do I require post-quantum TLS?

- See [Require hybrid post-quantum TLS on egress](#require-hybrid-post-quantum-tls-on-egress). The three `wardyn-peers` links already require it.
- The cost of `require` on egress is reachability: only hosts the proxy terminates stay open over CONNECT.

### Does a hybrid group mean the traffic is protected against a quantum computer?

- No such statement is made. A hybrid group means a handshake that completed with both a classical and an ML-KEM exchange. The key exchange is only one part of a link.
- The certificate on the same link is classical, so the table lists it.

### Does it work with a FIPS build?

- Yes, with the limits in [FIPS builds](#fips-builds): two NIST-curve TLS hybrids, an SSH list cut to the three NIST-curve exchanges only under `fips140=only`, Ed25519-only checkpoints, and no FIPS proxy or runnerd image.

### Can I use the Azure key wrap without RSA?

- It is opt-in and not live-qualified by the project. The operator qualifies it with the checklist in [Azure key wrap without RSA](operations/azure-oct-hsm-kek.md).

## What this page does not claim

- No test result for a real Key Vault Premium or Managed HSM.
- No share of internet traffic that uses hybrid key exchange.
- No certification of any Wardyn component. [Secrets and keys](operations/secrets-and-keys.md) states what the Go module snapshot is.
- No statement about what a future quantum computer can do. The [threat model](../threatmodel/THREAT-MODEL.md) records the residuals.
