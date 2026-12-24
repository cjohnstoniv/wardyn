> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Secrets from files, age-key rotation and external key stores

How to deliver `wardynd`'s boot secrets from files, rotate or split the local age key, and move stored credentials onto Vault Transit, Vault KV, Azure Key Vault or AWS KMS.

```mermaid
flowchart LR
    write["credential write"] --> store{{"WARDYN_SECRET_STORE<br/>default pg"}}
    store --> kek{{"store pg: WARDYN_KEK<br/>default local"}}
    store -->|vaultkv| vault["value in Vault KV<br/>pointer row only"]
    store -->|azurekv| azure["value in Azure Key Vault<br/>pointer row only"]
    kek -->|local| local["Postgres row<br/>sealed under the age key"]
    kek -->|"transit, azurekv or awskms"| transit["Postgres row<br/>wrapped by a key service"]
```

## Secrets from files (Vault Agent / CSI)

- Every secret-carrying `wardynd` boot setting has a `<VAR>_FILE` twin that holds a **path** instead of the value: `WARDYN_PG_DSN_FILE`, `WARDYN_PG_MIGRATE_DSN_FILE`, `WARDYN_ADMIN_TOKEN_FILE`, `WARDYN_AGE_KEY_FILE`, `WARDYN_OIDC_CLIENT_SECRET_FILE`, `WARDYN_DIRECTORY_CLIENT_SECRET_FILE`, `WARDYN_AUDIT_SINKS_FILE`, `WARDYN_APPROVAL_NOTIFY_FILE`, `WARDYN_ORG_ENROLMENT_TOKEN_FILE`, `WARDYN_SCIM_TOKEN_FILE` and `WARDYN_SCIM_TOKEN_NEXT_FILE` ([ENV.md](../ENV.md)).
- Use them when a control requires secrets delivered at runtime (Vault Agent injector, Secrets Store CSI driver, projected volumes), or when a posture scanner flags secret env vars.

How `wardynd` reads them (`resolveSecretFiles`, [`cmd/wardynd/secret_file.go`](../../cmd/wardynd/secret_file.go)):

- **Once, at boot.** A rotated file takes effect on next restart, same as a changed env var.
- **Both forms set refuses boot**, naming both variables. There is no precedence.
- **An unreadable, empty, group- or world-writable file refuses boot**, naming the variable and the path. The content is never logged or echoed. The mode is checked on the opened file, so the file checked is the file read.
- **One trailing newline is trimmed** (`\n` or `\r\n`). Anything else in the file is part of the value.
- **Other-readable is refused only on a file wardynd's own non-root uid owns.** That's the hand-made host file, and `chmod 640` fixes it (under Vault Agent, set `agent-inject-perms-<name>`).
  - Other-readable files that a supported mechanism produces are allowed:

    | Mechanism | File |
    | --- | --- |
    | Kubelet Secret volume | Root-owned `0440` under `fsGroup` |
    | Secrets Store CSI file | Root-owned `0644`, readable by a non-root process only through the other-read bit |
    | Vault Agent's default | `0644`, owned by the agent's uid |

  - This is why the rule differs from `WARDYN_DAEMON_PROXY_SECRET`'s 0600 rule. Scope the mount to the wardynd container.

On Kubernetes, `secretFiles.enabled=true` delivers the chart's own Secrets this way with no other change ([chart README](../../deploy/helm/wardyn/README.md), "Boot secrets as files"). Both examples below replace the Kubernetes Secret entirely, and use generic names:

- Vault at `https://vault.example:8200`, a Vault role `wardyn` bound to the chart's ServiceAccount.
- A KV v2 secret at `secret/data/wardyn/boot` with keys `pg_dsn`, `admin_token` and `age_key`.
- Both leave `postgres.dsn.secretRef.name` empty (it has a non-empty default), so the DSN comes only from the file.

**Vault Agent injector.** The injector writes each secret to `/vault/secrets/`. `agent-pre-populate-only` runs the agent as an init container only, which is enough because wardynd reads once at boot.

```yaml
podAnnotations:
  vault.hashicorp.com/agent-inject: "true"
  vault.hashicorp.com/agent-pre-populate-only: "true"
  vault.hashicorp.com/service: "https://vault.example:8200"
  vault.hashicorp.com/role: "wardyn"
  vault.hashicorp.com/agent-inject-secret-pg-dsn: "secret/data/wardyn/boot"
  vault.hashicorp.com/agent-inject-template-pg-dsn: |
    {{- with secret "secret/data/wardyn/boot" }}{{ .Data.data.pg_dsn }}{{ end }}
  vault.hashicorp.com/agent-inject-perms-pg-dsn: "0440"
  vault.hashicorp.com/agent-inject-secret-admin-token: "secret/data/wardyn/boot"
  vault.hashicorp.com/agent-inject-template-admin-token: |
    {{- with secret "secret/data/wardyn/boot" }}{{ .Data.data.admin_token }}{{ end }}
  vault.hashicorp.com/agent-inject-perms-admin-token: "0440"
  vault.hashicorp.com/agent-inject-secret-age-key: "secret/data/wardyn/boot"
  vault.hashicorp.com/agent-inject-template-age-key: |
    {{- with secret "secret/data/wardyn/boot" }}{{ .Data.data.age_key }}{{ end }}
  vault.hashicorp.com/agent-inject-perms-age-key: "0440"
postgres:
  dsn:
    secretRef:
      name: ""
env:
  WARDYN_PG_DSN_FILE: /vault/secrets/pg-dsn
  WARDYN_ADMIN_TOKEN_FILE: /vault/secrets/admin-token
  WARDYN_AGE_KEY_FILE: /vault/secrets/age-key
networkPolicy:
  egress:
    extra:
      # The agent runs inside the wardynd pod, so the pod's egress policy
      # applies to it. Narrow this to your Vault address.
      - ports: [{port: 8200, protocol: TCP}]
```

- The injector's Kubernetes auth needs a ServiceAccount token in the pod, and the chart turns automount off.
- Either set `serviceAccount.automount=true`, or mount a projected token through `extraVolumes` and name that volume in `vault.hashicorp.com/agent-service-account-token-volume-name`.

**Secrets Store CSI driver** (Vault provider shown; other providers take the same chart values). The driver mounts the files from the node, so the pod's NetworkPolicy and ServiceAccount automount do not apply.

```yaml
apiVersion: secrets-store.csi.x-k8s.io/v1
kind: SecretProviderClass
metadata:
  name: wardyn-boot
spec:
  provider: vault
  parameters:
    vaultAddress: "https://vault.example:8200"
    roleName: "wardyn"
    objects: |
      - objectName: "pg-dsn"
        secretPath: "secret/data/wardyn/boot"
        secretKey: "pg_dsn"
      - objectName: "admin-token"
        secretPath: "secret/data/wardyn/boot"
        secretKey: "admin_token"
      - objectName: "age-key"
        secretPath: "secret/data/wardyn/boot"
        secretKey: "age_key"
```

```yaml
extraVolumes:
  - name: boot-secrets-csi
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes:
        secretProviderClass: wardyn-boot
extraVolumeMounts:
  - name: boot-secrets-csi
    mountPath: /mnt/secrets-store
    readOnly: true
postgres:
  dsn:
    secretRef:
      name: ""
env:
  WARDYN_PG_DSN_FILE: /mnt/secrets-store/pg-dsn
  WARDYN_ADMIN_TOKEN_FILE: /mnt/secrets-store/admin-token
  WARDYN_AGE_KEY_FILE: /mnt/secrets-store/age-key
```

- The chart counts an `env`/`extraEnv` `_FILE` entry as that secret being wired, and the auth and age-key render checks pass.
- Naming it beside the chart's own source (`auth.adminToken.*`, `postgres.dsn.*`, `secrets.ageKey*`) is refused at render, as it would be at boot, and so is naming both `WARDYN_X` and `WARDYN_X_FILE`.
- The file path itself is not a secret, which is why it can sit in `env`.

**Compose.** [`deploy/compose/docker-compose.yaml`](../../deploy/compose/docker-compose.yaml) still passes the plain variables, and `WARDYN_ADMIN_TOKEN` falls back to the demo token when it is empty.

1. A `_FILE` beside a non-empty plain variable refuses boot.
2. Before you use a `_FILE` twin, set the plain variable to `""` under `environment:` in a compose override file.
3. Blanking it in `.env` does not work, because the `:-` default fills an empty value.

## Rotating the age key

- Each stored secret is an envelope ([`internal/secretstore/pg`](../../internal/secretstore/pg)).
- The value is sealed with AES-256-GCM under its own data key, bound to the row's owner and name.
- That data key is wrapped by a `local` key-encryption key, derived from `WARDYN_AGE_KEY` with HKDF-SHA256, one per purpose.
- It's recorded on each row as `kek_id` (`local/cred:<fingerprint of the public recipient>` for credentials, `local/platform:<fingerprint>` for wardynd's own boot keys; rows written before 0.8 say `local:<fingerprint>`, and `wardynd -rewrap` moves them).

> [!WARNING]
> Simply changing `WARDYN_AGE_KEY` migrates nothing: every row still names the old key, and a read refuses a row whose `kek_id` is not the configured one.

- Startup decrypts the persisted signing key through `loadOrCreateSigningKey` / `loadOrCreateSecret` and fails closed on a mismatch, before serving requests.
- A healthy start checks that boot key, not every application secret — verify a secret-dependent run after recovery too.
- The at-rest cipher is AES-256-GCM from the Go standard library (`cipher.NewGCMWithRandomNonce`, which draws each 96-bit nonce inside Go's cryptographic module) with HKDF-SHA256 key derivation.
- Go's FIPS 140-3 mode (`GODEBUG=fips140=on`) applies to it, and with the Go version in [`go.mod`](../../go.mod) the envelope also runs under `GODEBUG=fips140=only`.

Two statements about FIPS 140-3, kept apart:

- **The `-fips` image uses a FIPS 140-3 validated Go cryptographic module.**
  - Every release also publishes `ghcr.io/cjohnstoniv/wardynd-fips`, signed like the other images.
  - Its wardynd is built with `GOFIPS140=v1.0.0-c2097c7c`, the frozen Go Cryptographic Module v1.0.0 snapshot.
  - Go's FIPS 140-3 documentation (<https://go.dev/doc/security/fips140>) gives that module's CMVP certificate as #5247 and its CAVP certificate as A6650.
  - The release job reads the setting back out of the pushed image (`go version -m` must print exactly `build GOFIPS140=v1.0.0-c2097c7c`, on both platforms) and fails if it does not; `scripts/check-fips-image.sh <image-ref> v1.0.0-c2097c7c` runs the same check by hand ([script](../../scripts/check-fips-image.sh)).
  - That check makes the tag mean something: `GODEBUG=fips140=only` at run time is a diagnostic that selects no module snapshot, and passes for an ordinary build.

> [!IMPORTANT]
> **Wardyn itself is not certified.** No part of Wardyn holds a FIPS 140-3 certification, and nothing here claims one, or that a deployment running this image is compliant. Only the Go module is validated; the rest of wardynd is ordinary code around it.

- The `-fips` build turns Go's FIPS mode on by default (`GODEBUG=fips140=on`); set `GODEBUG=fips140=only` (the chart's `env.GODEBUG`) to make a non-approved algorithm fail instead of run, with the three exceptions listed below.
- Under `only` the age key cannot be used: both kinds of age key, the hybrid one and the older X25519 one, contain X25519, and `only` forbids X25519.
- wardynd then refuses to start with a `WARDYN_AGE_KEY` (or an ephemeral one) and names a key service.
- Run the image with non-age custody instead: Vault Transit (`WARDYN_KEK=transit`), Azure Key Vault or AWS KMS, alone or under store mode (`WARDYN_SECRET_STORE=vaultkv`, below).
- None of them needs an age key; store mode without a key service does, and is refused.
- Age is used once, to convert pre-envelope rows, and is outside the module.

Exercised under `GODEBUG=fips140=only` on a kind cluster, with Transit custody and no age key:

- boot, with all four boot keys wrapped by Transit, and `/healthz`;
- the Kubernetes runner substrate, and an interactive run reaching `RUNNING` with its proxy sidecar;
- the SSH gateway's handshake, with a client that did not offer `mlkem768x25519-sha256`: it negotiates `ecdh-sha2-nistp256`, an `ssh-ed25519` host key, `aes128-ctr` and `hmac-sha2-256-etm@openssh.com`, and an unauthenticated client then gets the normal `Permission denied (publickey)`.
- under `only`, x/crypto's X25519 step errors instead of falling back, so a client that picks an X25519 exchange fails its handshake. From 0.11 the gateway leaves both X25519 exchanges out under `only`.

> [!NOTE]
> That is not a coverage claim. These were not run under `only`, so nothing is claimed for them: SSO and OIDC sign-in, the built-in TLS listener, Azure Key Vault, AWS KMS, store mode and session recording. The one path that exercise found refused is age's X25519, above.

Three names are still derived with SHA-1 under `only`: a kept work folder's drive id, the name of a macOS base job's Docker objects, and the AWS CLI's SSO cache file name. Wardyn switches the `only` check off for each of those calls alone (`crypto/fips140.WithoutEnforcement`), because the names must stay the ones earlier releases and the AWS CLI use. SHA-1 names these things and protects nothing, and it runs outside the validated module.

`wardynd -rotate-age-key <key-file>` is the supported rotation: a **maintenance mode, not a server start**.

- It mints a new identity and rewraps every row's data key onto the new key-encryption key, in ONE transaction (the sealed values are never decrypted and not rewritten).
- The new identity is a hybrid post-quantum key (`AGE-SECRET-KEY-PQ-1…`), so rotating an X25519 key (`AGE-SECRET-KEY-1…`) is how a deployment moves to one. A release before 0.12 cannot read a hybrid key ([The secret store's age key](../POST-QUANTUM.md#the-secret-stores-age-key)).
- Then it replaces the key file, writes a `secret.rekey` audit event, and exits.
- It never opens a listener and never dispatches a run.

Three properties:

- **The daemon must be stopped.** A serving wardynd holds the OLD identity in memory for the life of the process; after a rotation it decrypts nothing and would write any newly-stored secret under the retired key.
  - Postgres advisory locks refuse a second concurrent *rotation* (`db.SecretRekeyLockKey`) and a rotation beside a serving non-HA daemon (`db.SingleInstanceLockKey`); stopping `WARDYN_HA` replicas is **your** step.
- **All-or-nothing.** The whole rewrap runs in ONE transaction.
  - A row whose data key the current key cannot unwrap aborts everything, with an error naming that row and how far it got (`rekey ABORTED after 3 of 9 rows …`).
  - Nothing is committed — every secret is still readable with the old key, and there is no half-rotated state to diagnose.
  - A pre-envelope row aborts it too: boot the upgraded daemon once, which converts them (see [Upgrades](../OPERATIONS.md#upgrades)), before rotating.
- **The CLI never sees the key.** `wardyn` has no rotation surface at all; this is a `wardynd` flag, run by whoever has shell access to the key file.

The key file is a **bare `AGE-SECRET-KEY-…` line** (`#` comment lines allowed, so `age-keygen` output works as-is) — *not* an env file.

> [!CAUTION]
> Point the flag at the current key file, as the steps below do. The program refuses an existing file that does not hold the identity `WARDYN_AGE_KEY` names, since this file is replaced and pointing the flag at `deploy/compose/.env` would overwrite it. A path with no file yet is accepted: the rotation creates it.

**Rotating on compose:**

1. Take the Postgres dump (see [Backup](../OPERATIONS.md#backup-what-pg_dump-carries-here-and-what-it-does-not)) FIRST. It is the only rollback for the data half; the `.bak` below is only the rollback for the key half.
2. Stop the daemon. Nothing may be writing secrets during the rotation.
   ```sh
   docker compose -f deploy/compose/docker-compose.yaml stop wardynd
   ```
3. Put the CURRENT key in a key file, if it is not already in one (compose keeps it as a `WARDYN_AGE_KEY=` line in `deploy/compose/.env`):
   ```sh
   mkdir -p ~/.wardyn
   umask 077
   grep -E '^WARDYN_AGE_KEY=' deploy/compose/.env | cut -d= -f2- > ~/.wardyn/age.key
   ```
4. Rotate. The old key still comes in via `WARDYN_AGE_KEY`; the new one is generated here and lands in the key file.
   ```sh
   WARDYN_PG_DSN='postgres://…' WARDYN_AGE_KEY="$(cat ~/.wardyn/age.key)" \
     ./bin/wardynd -rotate-age-key ~/.wardyn/age.key
   ```
   Expected output:
   ```
   INFO wardynd: age key rotated; … secrets=7 key_file=/home/you/.wardyn/age.key
        public_recipient=age1… rollback_copy=/home/you/.wardyn/age.key.bak
   ```
5. Put the NEW key back where the deployment reads it from, then restart (compose: rewrite the `.env` line; Helm: update the Secret's age-key entry).
   ```sh
   docker compose -f deploy/compose/docker-compose.yaml up -d wardynd
   ```

**Rotating with `WARDYN_AGE_KEY_FILE` on Kubernetes:** the key file there is a read-only Secret, CSI or Vault Agent mount, so the rotation cannot replace it in place. Rotate against a writable copy instead.

1. Scale wardynd to 0.
2. In a one-off pod (or on a host with the DSN), copy the mounted key to a scratch file you own:
   ```sh
   umask 077; cp /etc/wardyn/secrets/age-key /tmp/age.key
   ```
3. Run the rotation:
   ```sh
   WARDYN_AGE_KEY_FILE=/tmp/age.key wardynd -rotate-age-key /tmp/age.key
   ```
4. Write the new key into the Secret, or into the Vault/CSI source it comes from, before you scale back up. Until the source holds the new key, every restart reads the retired one and fails closed.

**Verify** the same way the restore runbook does: a row count proves nothing about decryptability, so launch a run against a workspace that depends on a stored secret and confirm it starts. Then check the audit trail for the rotation itself:

- A finished rotation attempts to write a `secret.rekey` row with outcome `success`; a rewrap that returned an error, one with outcome `failure` and a `reason`.
- A write that fails is only logged, so the latest row may be an earlier attempt's: check its time.
- A rotation finished by hand from `<key-file>.new` appends no further row.

```sh
docker exec -i wardyn-postgres psql -U wardyn -d wardyn \
  -c "SELECT time, outcome, data FROM audit_events WHERE action='secret.rekey' ORDER BY time DESC LIMIT 1;"
```

| Situation | What to do |
| --- | --- |
| **Rollback.** When the rotation replaces an existing identity, the previous key file is kept as `<key-file>.bak`, `0600`, until *you* delete it | Restoring it is only half an undo — the database is already re-encrypted, so `.bak` is usable **only** together with the Postgres dump from step 1 |
| ↳ | Once the rotated deployment is confirmed working, delete `.bak`: leaving it leaves a second copy of a retired master key on disk |
| An earlier rotation's `<key-file>.bak` (or `.bak.tmp`) is still there, and the rotation replaces an existing identity | The rotation refuses before the store changes: a second rotation would replace that rollback key. Move it aside together with the dump it belongs to, or delete it once that rotation is confirmed, and run again |
| The key file holds more than one content line | The rotation refuses before the store changes, since it would keep only the first identity as the rollback copy. Leave only the current identity and `#` comments in the file and run again |
| The rewrap returns an error, from a row or from its commit | `<key-file>.new` is kept. A commit error does not say whether the commit took effect, so the error prints the new key's fingerprint: run the check below |
| ↳ | The attempt tries to write a `secret.rekey` row with outcome `failure`; the latest row may be an earlier attempt's |
| ↳ | Reason `unknown` means the commit's result is not known, so the row does not say whether the store moved: run the check below. Finishing by hand appends no further row |
| ↳ | On Kubernetes, copy the file off the one-off pod before the pod ends |
| A step after the commit fails (the key file could not be replaced) | The error says so and names `<key-file>.new`. That file holds the new identity, and at that point is the **only** key that reads the store — save it before doing anything else |
| A re-run finds `<key-file>.new` or `<key-file>.new.tmp` from an earlier run | The rotation refuses and leaves the file alone. Run the check below on that file |
| ↳ | A count above 0 means the earlier rotation landed: move the file into place and set `WARDYN_AGE_KEY` to it. The fingerprint it prints must match the one the error printed, if you have it |
| ↳ | A count of 0, or `could not check, keep every key file`, proves nothing. Keep the file: move it aside under another name, keep it at mode `0600`, and run again. It decrypts nothing unless the store uses it |
| Always | **Back the key up off-host.** Rotation re-encrypts what is there; it cannot recover a key you have already lost |

Save the block below to a file and run it with `sh`, so your interactive shell does not change any of its characters.

`age-keygen` 1.3 or later reads a hybrid key; an older one prints `could not check`. The refusal's own error also prints the fingerprint.

```sh
staged=~/.wardyn/age.key.new   # the path the refusal names
if pub=$(age-keygen -y "$staged") && [ -n "$pub" ] &&
  sum=$(printf %s "$pub" | sha256sum) && fp=$(printf %s "$sum" | cut -c1-16) &&
  [ ${#fp} -eq 16 ] && printf '%s\n' "$fp" | grep -qx '[0-9a-f]\{16\}' && echo "fingerprint: $fp" &&
  n=$(docker exec -i wardyn-postgres psql -U wardyn -d wardyn -tAc \
    "SELECT (SELECT count(*) FROM secrets WHERE kek_id LIKE '%:$fp') + (SELECT count(*) FROM principal_keys WHERE kek_id LIKE '%:$fp');") &&
  case $n in '' | *[!0-9]*) false ;; esac; then
  echo "rows under it: $n"
else
  echo "could not check, keep every key file"
fi
```

- With `WARDYN_PLATFORM_KEY_FILE` set (below), the rotation moves only the rows under the age key — the boot keys under the platform key stay as they are.
- Rows sealed under Vault Transit (below) hold nothing under the age key either, and a rotation leaves them alone.

## Post-quantum key exchange on Wardyn's links

**Links between Wardyn components require a hybrid post-quantum key exchange.**

- These are wardynd's internal listener, each proxy's decision-sink session with `wardyn-runnerd`, and a replica's dial to another replica.
- Both ends offer `X25519MLKEM768`, `SecP256r1MLKEM768` and `SecP384r1MLKEM1024`; in Go's FIPS mode only the two `SecP` groups.
- A peer that offers none is refused in the handshake, and the new side logs `Wardyn-to-Wardyn links require a hybrid post-quantum key exchange`.
- Runners and proxies from v0.10.1 on offer the hybrids by default, so they keep connecting.
- Certificates on these links stay classical (ECDSA P-256).

**Egress records the group of each leg.**

- A terminated tunnel's rows carry `agent_tls_group` (the sandbox client's group, or `plaintext`) and `origin_tls_group` (the answering origin connection's group). Each request records its own connection's groups.
- An opaque CONNECT tunnel's rows carry `unknown` for both, and so does an https leg whose response shows no TLS state.
- A runner-hosted run's spooled rows carry both from spool record version 3, once the runner's organisation stores it.
- A public API behind a TLS-terminating ingress (`WARDYN_TLS_TERMINATED`) is `unknown` too.

**`egress.tls.post_quantum: require` refuses what the proxy cannot see negotiate a hybrid.** The default is `report`, which only records.

- Set it with `PUT /governance/egress-baseline`, field `tls_post_quantum` (`report` or `require`), the same governance write as `baseline_hosts`. A write that omits the field keeps the stored setting; only an explicit `report` lowers it.
- Under `require`, an opaque CONNECT tunnel is refused before its dial, so no byte reaches the origin (`policy:post-quantum`). **Only hosts the proxy terminates stay reachable over CONNECT.**
- A terminated origin that negotiates a classical group is refused in its handshake, before any request byte or credential. A plain-HTTP origin is refused before its dial. Each is answered with a 403 and a `policy:post-quantum` row whose `origin_tls_group` is the origin's group (`plaintext` for plain HTTP), never a retryable 502.
- The cluster API door (a `kubectl` row) is covered: its own transport, with the cluster's CA, is refused or recorded the same way.
- A runner older than this release, or one whose proxy image it cannot prove, is refused such a run.
- The server's own proxy image must be a release tag of this release or later, or a proxy digest its release build was stamped with (`post_quantum_proxy_unproven`). A copy pinned by digest also counts when its image config is one the build was stamped with. A mirror's copy named by tag is never proven ([A proxy image mirror](../runner-registration.md#a-proxy-image-mirror)).
- A revive, a move or an MCP restart raises a run stored under `report` to `require` when the organisation requires it now; it never lowers one. A live egress edit that remakes the run's proxy is a revive, refused the same way.
- An MCP server's own sandbox has its own proxy, and the setting binds it too; a proxy older than this release refuses that config, so the sandbox does not start.

**The SSH gateway** offers `mlkem768x25519-sha256` first; under `GODEBUG=fips140=on` it also leaves out the plain `curve25519-sha256` exchanges and `diffie-hellman-group14-sha256`, and under `GODEBUG=fips140=only` it leaves out both X25519 exchanges. `WARDYN_SSH_POST_QUANTUM=require` offers the hybrid alone; a FIPS build refuses to start with it. The default list drops `diffie-hellman-group14-sha1`. The hybrid exchange is tested against the x/crypto client; the OpenSSH interop test runs where ssh(1) 9.9 or later is installed.

**Where each link stands.** `GET /post-quantum/posture` (administrator or `security_admin`) lists every link above, then the audit checkpoints and the Azure key wrap. Each entry gives its configured policy, how its group is observed, its certificate or signature algorithm and whether that algorithm is classical, and the response adds the group this replica saw on the request itself.

`wardyn doctor` prints the same list as its Post-quantum section, one line per link, and one skip line to anyone without that tier. The group this replica saw belongs to the `wardynd-connection` row, the connection that reached wardynd, which behind an ingress is the ingress's hop. The client's own connection (`public-api`) stays `unknown`. A gateway that is off reads `disabled`.

## The AI gateway identity key

The key that signs the short-lived token an AI gateway verifies to learn which person, run and runner a model call belongs to. The token format is `1`. The key set's address is stable; a move is announced a minor release ahead.

An admin turns identity on per model provider, by setting `gateway_identity` with an `audience`. On an install that has never turned it on, the key row does not exist and everything below stays off. A run started with identity off sends what it always did.

- **Which providers.** A `custom_endpoint` row, or an `anthropic_api_key` or `openai_api_key` row with a `base_url`. Every other kind is refused at save, a subscription row included. So is one audience on two addresses, and a `base_url` change that keeps the audience: use a different one, or save with identity off first.
- **Turning it on.** The first save that turns identity on makes the key. If the key can't be made, nothing is saved. Each replica notices a change within 30 seconds, so the key set can take that long to answer.
- **A run started in that window.** Its gateway calls can be refused for up to about a minute: those 30 seconds, then up to 30 more before its proxy asks for a token again.
- **Turning it off.** The key row stays, and so do the routes of runs already started. Those runs are refused new tokens, so within one token life they stop starting new gateway calls. With no provider on, each replica also stops serving the key set within 30 seconds. Create new runs to use the provider with identity off.
- **Edits during a run.** A run keeps the provider, address and audience it started with. If any of them changes, or the provider is removed and added again, its token requests are refused and a revive is refused too, and it says to create a new run. Editing the provider back to the original values lets the run go on.
- **A suspended person.** No new token is issued once the person is suspended, whether or not the kill of their runs has finished. A token already issued is valid until it expires.
- **An email form shared with another principal.** That form gets no cutoff, so a run owned under it stops only when the kill ends it.
- **Pause and kill.** Pausing a run does not stop its proxy asking for tokens. Killing it does.
- **Where it runs.** A run with a route is refused on a person's own runner. It goes to a remote runner only if that runner's `wardyn-runnerd` reports this setting, so a run on an older one is refused.

| | |
|---|---|
| Holder | `wardynd` only. Never in the proxy, its config or a sandbox. |
| Algorithm | ES256 on P-256, with a `kid` in each token's header. |
| Storage | One secret-store row, `wardyn-gateway-identity-key`, holding the current key and the previous key's public half with its retire time. It is separate from `wardyn-signing-key`, so a gateway token can never authenticate to the internal API. |
| Created | At the first save that turns identity on, not at boot. |
| Token lifetime | 60 to 600 seconds, set per provider with `gateway_identity.token_lifetime_seconds`. Unset means 600. There is no `nbf`. |
| Key set | Anonymous `GET /.well-known/wardyn-experimental/gateway-jwks.json`, under `WARDYN_BASE_PATH` when set, with `Cache-Control: public, max-age=60`. |

**Off answers as nothing.** With identity off the key set's address answers exactly as a path no route holds. A gateway configured with `jwtAuth` against it therefore cannot start until identity is on.

**A key row that fails to decrypt or parse fails closed.** It is never made again, so the mint and the key set answer 503 until a person restores the row. The server still starts, and runs on other providers are untouched.

### What a gateway does with the key set

Read from agentgateway v1.7.0's source, not run:

- It reads the key set when it loads its config, and does not start if that read fails. So start `wardynd` before you restart a gateway.
- It refetches every 15 minutes by default, and a `Cache-Control` `max-age` overrides that with a floor of 60 seconds. A failed refresh retries after 15 seconds.

`wardynd` sends the 60-second `max-age` because both windows below last until the gateway refetches. The cost is one small anonymous request a minute from each gateway.

### Rotating the key

`wardynd -rotate-gateway-identity-key` is a **maintenance mode, not a server start**, with no environment pair.

1. Stop every replica. Without `WARDYN_HA` the mode refuses while a daemon holds the single-instance lock. With it no lock can tell, so this step is yours: a replica left serving keeps signing with the key it loaded.
2. Run the mode. It refuses until its own release's `wardynd` has migrated the database. It writes the new key, then rotates the client certificate CA when one exists, writes a `secret.rekey` audit row for each and exits. With no key row it refuses, and it never makes a first key.
3. Start `wardynd`, then restart each gateway.

The old key stays published until 15 minutes after the rotation: the longest token lifetime, 10 minutes, plus a 5-minute overlap for refetches and clock skew. The key set stops publishing it then, restart or not.

Signing moves to the new key at once, so a gateway that has not refetched answers 401 until it does. Restarting it ends that. A second rotation inside those 15 minutes removes the older key early, and calls carrying its tokens fail until they mint again.

### If the key is stolen

`wardynd -rotate-gateway-identity-key -retire-previous` is the same mode, and publishes the new key alone from that moment. Neither the replaced key nor an older previous key stays in the key set.

- **What a thief can do.** A stolen key forges a token naming any person, with any `exp`, at every gateway that trusts this key set, until the key is retired and the gateway has refetched. The token lifetime, 600 seconds at most, bounds nothing here.
- **The limit.** A gateway accepts a retired key until it refetches, and that interval is the gateway's own. So the procedure restarts each gateway, and everything forged stays valid until then.
- **The outage.** The rotation stops every replica, so a recovery is an outage. Gateway calls stay refused until the replicas are back and the gateways have reloaded.

To find the row, read the audit log for action `secret.rekey` with target `wardyn-gateway-identity-key`. Its `actor` is `wardyn/rotate-gateway-identity-key`. Its data holds `kid`, `replaced_kid`, `retired_previous`, and `previous_retire_at` on a planned rotation.

## The AI gateway client certificate CA

The CA that signs each run's gateway client certificate ([The run's client certificate](ai-gateway.md#the-runs-client-certificate)).

| Part | What it is |
|---|---|
| Storage | One secret-store row, `wardyn-gateway-client-ca`, holding the CA's P-256 key, its certificate, and the previous certificate with its retire time. It is separate from `wardyn-gateway-identity-key`, so a gateway that trusts one trusts nothing the other signs. |
| When it is made | At the save that first turns run identity on, beside the signing key; on an install whose signing key already exists, at the next start. Never on an install that has not turned identity on. |
| Bundle | Anonymous `GET /.well-known/wardyn-experimental/gateway-client-ca.pem`, under `WARDYN_BASE_PATH` when set, gated like the key set. |

- **A row that fails to decrypt or parse fails closed.** It is never made again, so certificate mints and the bundle answer 503 until a person restores the row. Tokens are not affected.
- **Rotation.** `wardynd -rotate-gateway-identity-key` rotates this CA after the signing key, under the same steps. The old CA certificate stays in the bundle for 15 minutes; with `-retire-previous` it leaves at once.
- **New certificates are refused until each gateway reloads the bundle.** From its next start wardynd signs every new certificate with the new CA. A gateway's trust store does not fetch a CA it lacks, so a gateway that requires the certificate refuses each one until it reloads the bundle. Step 3 of [Rotating the key](#rotating-the-key), restarting each gateway, ends that.
- **With `-retire-previous`, a live run keeps its old certificate for up to 5 minutes.** Its proxy presents the old CA's certificate until its first new handshake after half-life, so a gateway that has reloaded refuses that run's new connections until then.
- **An unreadable CA row stops the mode after the signing key is rotated.** The new signing key and its audit row are already written. Restore the CA row before you run the mode again. That run rotates the signing key again, and a second rotation inside 15 minutes removes the older key early ([Rotating the key](#rotating-the-key)).
- **If the CA key is stolen.** A thief can sign a certificate naming any run, accepted by every gateway that trusts this bundle until the gateway refetches it after a `-retire-previous` rotation. A gateway that also checks the token still refuses a call that carries no token the signing key made.

To find the row, read the audit log for action `secret.rekey` with target `wardyn-gateway-client-ca`. Its `actor` is `wardyn/rotate-gateway-identity-key`. Its data holds `serial`, `replaced_serial`, `retired_previous`, and `previous_retire_at` on a planned rotation.

## The audit receipt key

The Ed25519 key that signs audit checkpoints, so a rewrite of the log by someone who holds the database fails a receipt. The checkpoints, receipts and offline check are in [OPERATIONS.md](../OPERATIONS.md#signed-checkpoints-and-receipts).

- **Storage.** One secret-store row, `wardyn-audit-receipt-key`, made on first start unless `WARDYN_AUDIT_CHECKPOINT_INTERVAL` is `0`. A row that cannot be decrypted or parsed is never replaced.
- **Public keys.** `wardyn audit keys` lists the current key and every previous one. Save the file where the control plane cannot change it; `wardyn audit verify` trusts only that file.
- **The hybrid key.** A second row, `wardyn-audit-receipt-hybrid-key`, holds the ML-DSA-87 seed of the hybrid key (Ed25519 + ML-DSA-87) that signs `wardyn-audit-checkpoint/3`.
  - It is a separate row because an earlier release reads the Ed25519 row strictly, and an extra field there would break that replica and a rollback.
  - It is made on the first start of a replica that can sign hybrid, endorsed by the current Ed25519 key, and never by a FIPS replica.
  - A row that cannot be read, or whose pair names a replaced Ed25519 key, is never replaced, and that replica logs one ERROR. In the default mode it signs `/2`. With `WARDYN_AUDIT_REQUIRE_HYBRID` it signs nothing, waits, and counts `hybrid_unavailable`.
  - The two causes recover differently. A row that cannot be read must be made readable again (restore it) before a rotation can run, because the rotation refuses and writes nothing. A readable row whose pair names a replaced Ed25519 key is replaced by the next rotation, which makes a new pair.
  - A row that is absent is made again at boot, as a new pair under a new key id. The signer reads only the newest checkpoint, and a `/2` may follow a `/3`. If the newest is a `/3` under the lost key id, that signer stops with `foreign_row` until it restarts.
  - A pin that holds the lost pair refuses the new file; an Ed25519-only pin may accept a new pair the old key endorsed.
  - Restore both original rows before any signer starts. A signer already stopped on the unchanged head needs the row restored and a restart. If a replacement pair has already written a `/3` head, check the head and your pins first.
  - Back it up with the other boot keys, since a row that cannot be read stops hybrid signing until it is restored.
  - [Hybrid checkpoints](../OPERATIONS.md#signed-checkpoints-and-receipts) covers when `/3` is written.

### Rotating the key

`wardynd -rotate-audit-receipt-key` is a **maintenance mode, not a server start**.

1. Stop every replica. Without `WARDYN_HA` the mode refuses while a daemon holds the single-instance lock. With it no lock can tell, so this step is yours.
2. Run the mode. It makes a new current key, keeps the replaced key's public half forever, writes a `secret.rekey` audit row and exits. With no key row it refuses, and it never makes a first key.
   - Where the build can sign hybrid, it also makes a new hybrid pair for the new key.
   - The pair is endorsed by the outgoing key and by the outgoing pair's ML-DSA-87 half, and the mode keeps the replaced pair's public halves.
   - A hybrid row that cannot be read is a refusal, and nothing is written. Restore the row, then run the mode again.
   - If the hybrid row's write fails after the Ed25519 row's, the mode says so, and the stored pair names the replaced key. Until the next rotation makes a new pair, the default mode signs `/2`, and `WARDYN_AUDIT_REQUIRE_HYBRID` signs nothing and counts `hybrid_unavailable`.
3. Start `wardynd`, then run `wardyn audit keys --pinned <the file you saved before> -o <new file>`. It writes the new file only if it extends the old one. Save the new file after every rotation: a file two rotations ahead of the pinned one is refused.
   - It refuses every rotation that made no hybrid pair, which is every rotation on a FIPS install (`-fips` image, or `GODEBUG=fips140=on`), since no pair endorsed by the outgoing key vouches for the new key.
   - There, run `wardyn audit keys -o <new file>`, and compare the new key's fingerprint with the `fingerprint` the rotation logged, out of band, before you save the file.

Checkpoints signed by the replaced key keep verifying, so earlier receipts stay good against a key file that lists it.

### If the key is stolen

`wardynd -rotate-audit-receipt-key -retire-previous` is the same mode, and marks the replaced key retired, with the hybrid pair that used it. The new pair is endorsed by the new key, not the retired one, so `wardyn audit keys --pinned` refuses the new file: compare the new key's fingerprint out of band before you save it.

Unlike an ordinary rotation, where the old key stays valid, a retired key fails every receipt whose checkpoint it signed with `key_retired`, genuine ones from before the theft included. Fetch the key set again to enforce the retirement; fetching a receipt again does not re-sign it, so those receipts stay unverifiable. Your off-box copies of earlier statements are the evidence for that history.

- **What a thief can do.** Forge checkpoints that verify against a key file listing the stolen key, and so cover a rewrite. Retiring it ends that for every verifier that fetches the new file.
- **A forged checkpoint.** One that reaches the log after wardynd started is logged, counted as `foreign_row` and never chained to; a new genesis starts at the chain head. A forgery already there at the signer's first read after start is chained to. Rows between a late forged checkpoint and the new genesis are not covered by a receipt.

To find the row, read the audit log for action `secret.rekey` with target `wardyn-audit-receipt-key`. Its `actor` is `wardyn/rotate-audit-receipt-key`; its data holds `kid`, `replaced_kid` and `retired_previous`, and `hybrid_kid` when the rotation made a hybrid pair.

## Separating the platform keys

- By default one age key protects everything the `secrets` table holds: people's credentials, and wardynd's own signing, session, UI-session and SSH host keys.
- A leak of `WARDYN_AGE_KEY` together with the database then lets someone forge run identities, console sessions and the SSH host, not only read credentials ([`threatmodel/THREAT-MODEL.md`](../../threatmodel/THREAT-MODEL.md) residual #49).
- `/setup/status` says so as the amber `platform_split` row.

`WARDYN_PLATFORM_KEY_FILE` names a file holding a **second** age identity.

- The boot keys are then wrapped under a key derived from it alone, and no key `WARDYN_AGE_KEY` derives opens one.
- A boot key row wrapped under the age key is refused, naming `wardynd -rewrap -rewrap-adopt-boot-keys`, and boot stops rather than mint over it.
- The file stays optional; nothing requires it.

1. Boot this version once with your `WARDYN_AGE_KEY` and without `WARDYN_PLATFORM_KEY_FILE`. It converts any pre-envelope rows, which an install coming from 0.7.x or earlier still holds. With the platform key set, a boot refuses a pre-envelope boot key.
2. Mint the second key where only wardynd can read it (0600, off-host backup):
   ```sh
   umask 077
   ./bin/wardynd -gen-age-key > ~/.wardyn/platform.key
   ```
3. Move the boot keys onto it, once, with `-rewrap -rewrap-adopt-boot-keys` (see "Moving data keys" below). The flag says that you have never done this move before; without it `-rewrap` refuses a boot key under the age key:
   ```sh
   WARDYN_PG_DSN='postgres://…' WARDYN_AGE_KEY="$(cat ~/.wardyn/age.key)" \
     WARDYN_PLATFORM_KEY_FILE=~/.wardyn/platform.key ./bin/wardynd -rewrap -rewrap-adopt-boot-keys
   ```
   Expected output:
   ```
   INFO wardynd: stored secrets rewrapped … secrets=4 platform_key_separate=true
   ```
4. Restart every replica with `WARDYN_PLATFORM_KEY_FILE` set.

> [!CAUTION]
> This move is the one step at which the age key vouches for the boot keys, which is why it needs `-rewrap-adopt-boot-keys`. A boot start refuses a pre-envelope boot key once the platform key is set; those convert only on the boot before it. Run it from a host you trust, not after a suspected leak of the age key.

- After a leak, replace the signing, session, UI session and SSH host keys (`wardyn-signing-key`, `wardyn-session-key`, `wardyn-ui-session-key`, `wardyn-ssh-host-key`): delete those rows and restart, which mints new ones. Console sessions end and SSH clients see a new host key.
- Do not replace the data keys that way. `wardyn-run-config-key` seals each kept run's stored proxy config, and `wardyn-audit-pending-key` seals audit rows still waiting in the spool. A new key opens neither, so a kept run can no longer be revived and those rows cannot be written. Let the kept runs end and the spool drain first, or accept that loss.
- Keep the platform key as carefully as the age key, and apart from it: both are needed to read everything.

| Scenario | What happens |
| --- | --- |
| Losing the platform key | Loses the boot keys — a restart then refuses. Deleting their rows mints new ones and loses what the data keys sealed (above) |
| Store mode | There is no local key at all and the file is refused; the boot keys live under `platform/` in the organisation's store (two Vault roles, below) |
| `WARDYN_KEK=transit` (next section) | The boot keys are wrapped by Transit like every other row, and the file only reads the rows still under it |

## Key service: Vault Transit

With `WARDYN_KEK=transit`, each stored credential is still sealed in Postgres (AES-256-GCM under its own data key, as above).

- The data key is wrapped by your Vault's Transit engine instead of a key derived from `WARDYN_AGE_KEY`.
- The key-encryption key never leaves Vault, and every unwrap is one Transit `decrypt` in your Vault audit device.
- The database alone decrypts nothing; with the Vault token wardynd uses for Transit `decrypt` it does. Kubernetes authentication logs in again with the pod's service-account token when a token is refused, so access lasts while the pod's identity does. Token files are re-read too.
- Once no row is sealed under the age key and `WARDYN_AGE_KEY` is unset, that token is the only other thing needed.
- Wardyn's boot keys are wrapped by Vault too: under the same Transit key by default, or under their own key and role when `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` is set (see the platform split below).
- (If your organisation wants Vault to hold the values themselves, not a key, that is store mode, below.)

> [!WARNING]
> Either way, **do not restart wardynd during a Vault outage** — it will wait for Vault rather than boot.

Transit uses the same client as the Vault store: `WARDYN_VAULT_ADDR`, `WARDYN_VAULT_NAMESPACE`, Kubernetes or token-file authentication as `WARDYN_VAULT_ROLE`, and the TLS settings described under "Store mode: credentials in Vault". The key:

```sh
vault secrets enable transit
vault write -f transit/keys/wardyn type=aes256-gcm96
```

Keep the key at `exportable=false`, `allow_plaintext_backup=false` and `deletion_allowed=false` (Vault's defaults; `vault read transit/keys/wardyn` shows them).

- The first two cannot be turned back off once set, and either lets the key leave Vault.
- The third keeps one command from destroying every stored credential.
- By default one Transit key and one Vault role wrap Wardyn's boot keys and the credentials alike.
- Set `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` (a second key on the same mount) and `WARDYN_VAULT_ROLE_PLATFORM` (a second Vault role, Kubernetes auth) to wrap the boot keys separately, so a token that reaches the credential key never reaches them.
- `WARDYN_VAULT_TRANSIT_KEY` then wraps only the credentials, and `wardynd -rewrap -rewrap-adopt-boot-keys` moves the boot keys onto the new key, once ([`threatmodel/THREAT-MODEL.md`](../../threatmodel/THREAT-MODEL.md) residual 49(c)).

**Policy.** Two paths, `update` only. Wardyn never calls `rewrap/` (Vault does not document `associated_data` on it, so `wardynd -rewrap` rewraps client-side) and never reads `keys/`:

```hcl
path "transit/encrypt/wardyn" { capabilities = ["update"] }
path "transit/decrypt/wardyn" { capabilities = ["update"] }
path "auth/token/lookup-self" { capabilities = ["read"] }
path "auth/token/renew-self" { capabilities = ["update"] }
```

The two `auth/token/` paths are the client's own token upkeep (`token-file` authentication reads the token's TTL with `lookup-self`; a renewable token is kept alive with `renew-self`). Vault's `default` policy already grants both; state them when the token is issued without it.

**Binding.** Every wrap carries the row's owner and name as Transit `associated_data`, so a wrapped data key moved to another row does not unwrap.

- Only key types that bind it can do that; at boot wardynd wraps a probe data key, unwraps it, and tries to unwrap it under another row's `associated_data`.
- If that works, or the probe does not round-trip, **wardynd refuses to start**.

**Moving an install to Transit, and back.** Reads follow each row's `kek_id`, so a daemon configured with both keys reads every row while `-rewrap` moves them:

1. Boot this version once with your `WARDYN_AGE_KEY` (it converts any pre-envelope rows), and take the Postgres dump (see [Backup](../OPERATIONS.md#backup-what-pg_dump-carries-here-and-what-it-does-not)).
2. Set `WARDYN_KEK=transit` and `WARDYN_VAULT_TRANSIT_KEY=wardyn` with the `WARDYN_VAULT_*` client settings, keep `WARDYN_AGE_KEY`, and restart: new rows are wrapped by Transit, and old ones still read.
3. Rewrap the rest, with the same settings:
   ```sh
   wardynd -rewrap
   ```
   Expected output: `every sealed secret and principal key is wrapped under
   transit:transit/wardyn version 1; …`
4. Unset `WARDYN_AGE_KEY` and restart. wardynd refuses to start until you do (and, the other way, refuses without it, naming `-rewrap`, while any row is still sealed under it).

**Requiring it.** A deployment that mandates key custody sets `WARDYN_KEK_REQUIRED` (chart `kek.required`). wardynd then refuses to start unless a key service (or an external store) is configured, with or without `WARDYN_AGE_KEY`, so new writes always use it. It does not move rows the local key already wraps and does not refuse to start while they remain: `/setup/status` shows `kek_local_rows` with their count until `wardynd -rewrap` has moved them. `wardynd -rewrap` still runs with the flag set.

**Back:** set `WARDYN_KEK=local` and `WARDYN_AGE_KEY`, keep `WARDYN_VAULT_TRANSIT_KEY` so Transit still reads its rows, restart, and run `wardynd -rewrap` again.

**Rotating the Transit key.** Rotate in Vault, restart, rewrap, then retire the old versions:

1. Rotate the key:
   ```sh
   vault write -f transit/keys/wardyn/rotate
   ```
2. Restart every replica, and wait until every old wardynd process has exited. Until then, a write that sealed its row before the rotation can land under the older version, even after a `-rewrap` printed its retirement step.
3. Rewrap:
   ```sh
   wardynd -rewrap
   ```
   Expected output:
   ```
   every sealed secret and principal key is wrapped under transit:transit/wardyn version 2; if every wardynd process that was running when version 2 was made had exited before this run started, raising the Transit key's min_decryption_version to 2 now retires the older versions
   ```
4. Retire the older versions:
   ```sh
   vault write transit/keys/wardyn/config min_decryption_version=2
   ```

- If a rotation lands while `-rewrap` is moving rows, the command says so and prints no retirement step. Run it again until it moves 0 rows, then raise `min_decryption_version`.
- A row still wrapped under a retired version is refused, naming the row, until `min_decryption_version` is lowered again — `-rewrap` first, then raise it.

**When Vault is unavailable.** As for the Vault store: a sealed, throttled or unreachable Vault is *transient* (the sink answers 503, "Wardyn couldn't reach the service that holds this run's credential").

- A 403, a wrap that does not unwrap for its row, or a retired version is *definitive*.
- None of them fences a person's runs through the shared masking registry: that read fails until it is fixed ([High availability](../OPERATIONS.md#high-availability)).

## Key service: Azure Key Vault

With `WARDYN_KEK=azurekv`, each stored credential is still sealed in Postgres (AES-256-GCM under its own data key). Two keys in your Azure Key Vault protect the data key, and neither ever leaves the vault:

| Key | Setting | Type | `key_ops` | Does |
|---|---|---|---|---|
| wrapping key | `WARDYN_AZURE_KEK_KEY` | RSA 3072 or 4096 (RSA-HSM on Premium) | wrapKey, unwrapKey | `wrapkey` / `unwrapkey` the data key with RSA-OAEP-256 |
| signing key | `WARDYN_AZURE_KEK_SIGNING_KEY` | EC P-256 (EC-HSM on Premium) | sign, verify | `sign` each wrap with ES256, over the row's owner and name, both key versions and the ciphertext |

- **Why two keys.** Anyone with the RSA public key (Key Vault Reader is enough) can wrap a data key of their own locally. The signature needs the private EC key, so a database writer cannot plant a row.
- **A moved or forged wrap costs no Key Vault call.** wardynd checks the signature for the row before any `unwrapkey`, so every unwrap in the vault's `AuditEvent` log is one Key Vault itself signed for that row.
- **Only these calls:** `GET` on the two keys, `wrapkey`, `sign` and `unwrapkey`, with the algorithm fixed. No Azure SDK; plain HTTPS.
- The database alone decrypts nothing. The database plus the Entra identity wardynd uses for `unwrapkey` does, while its token or secret is valid.
- Once no row is sealed under the age key and `WARDYN_AGE_KEY` is unset, that identity is the only other thing needed.
- Wardyn's boot keys are wrapped the same way, under the same keys unless you set a platform pair (see "A second key pair and a second identity" below).
- Public-cloud Key Vault or Managed HSM (RSA, or the opt-in oct-HSM key: [azure-oct-hsm-kek.md](azure-oct-hsm-kek.md)); a sovereign-cloud vault is refused at boot, by name.

> [!WARNING]
> Either way, **do not restart wardynd during a Key Vault outage**.

**Keys.** One key pair per Wardyn deployment. Two Wardyn databases on the same vault and key names accept each other's rows for the same owner and name. A shared vault is fine; shared key names are not.

```sh
az keyvault key create --vault-name <vault> --name wardyn-kek     --kty RSA --size 3072  --ops wrapKey unwrapKey
az keyvault key create --vault-name <vault> --name wardyn-kek-sig --kty EC  --curve P-256 --ops sign verify
# Premium vault: --kty RSA-HSM / EC-HSM. Leave --exportable unset.
```

Set the versionless ids, `https://<vault>.vault.azure.net/keys/wardyn-kek` and `…/keys/wardyn-kek-sig`. Each write reads both keys' latest versions and refuses, by name, a version that is:

- the wrong type, size or curve, or with wider `key_ops` (`decrypt` on the RSA key would open data keys too);
- exportable, disabled, not yet valid (`nbf`) or expired (`exp`).

**Role.** A custom role, assigned **at the scope of a vault dedicated to Wardyn**. Each key's own `key_ops` stops the wrapping key from signing and the signing key from wrapping.

```json
{"Name": "Wardyn Key Service User", "Actions": [], "NotDataActions": [],
 "DataActions": ["Microsoft.KeyVault/vaults/keys/read", "Microsoft.KeyVault/vaults/keys/wrap/action",
                 "Microsoft.KeyVault/vaults/keys/unwrap/action", "Microsoft.KeyVault/vaults/keys/sign/action"],
 "AssignableScopes": ["/subscriptions/<subscription-id>"]}
```

- **`keys/sign` is as sensitive as `keys/unwrap`.** With the database, a signature plants a boot key, which forges admin sessions and reaches every credential.
- Every principal with `sign` on this vault is credential-equivalent: this role, Key Vault Crypto User and Crypto Officer alike. That is why the dedicated vault matters.
- Crypto Officer is full trust: it can also import, rotate and disable keys.
- **Fallback:** the built-in Key Vault Crypto User, which also grants encrypt, decrypt, update, backup and verify.
- **Legacy access policy:** get, wrapKey, unwrapKey, sign.
- **Turn on purge protection.** Deleting the wrapping key loses every credential.
- **Egress:** NetworkPolicy must allow the vault host and the Entra authority, as in store mode.

**Identity.** The Entra identity settings are the store's (`WARDYN_AZURE_AUTH`, `_TENANT_ID`, `_CLIENT_ID`, `_FEDERATED_TOKEN_FILE`, `_AUTHORITY_HOST`); see [Store mode: credentials in Azure Key Vault](#store-mode-credentials-in-azure-key-vault).

- There is no client secret. `WARDYN_AZURE_KV_URL` is not needed: the vault is the one the keys name.
- On Helm set `kek.provider=azurekv`, `kek.azurekv.key` and `kek.azurekv.signingKey`, with `secretStore.azure` for the identity.

**Boot.** wardynd wraps a probe data key, unwraps it, and tries it under another row. If the probe does not round-trip, or opens under the other row, or Key Vault is unreachable, **wardynd refuses to start**.

**Moving an install to Key Vault, and back.** As for Transit, above:

1. Boot this version once with your `WARDYN_AGE_KEY`, and take the Postgres dump (see [Backup](../OPERATIONS.md#backup-what-pg_dump-carries-here-and-what-it-does-not)).
2. Set `WARDYN_KEK=azurekv`, both key ids and the identity settings, keep `WARDYN_AGE_KEY`, and restart.
3. Run `wardynd -rewrap` with the same settings. Expected output: `every sealed secret and principal key is wrapped under azurekv-key:<vault-host>/wardyn-kek/wardyn-kek-sig at versions <wv>/<sv> (wrapping/signing); …`
4. Unset `WARDYN_AGE_KEY` and restart.

**Back:** set `WARDYN_KEK=local` and `WARDYN_AGE_KEY`, keep both key ids so Key Vault still reads its rows, restart, and run `wardynd -rewrap`. A move between Transit and Key Vault goes through the local key: wardynd refuses to start with both named.

**Rotating either key.**

1. `az keyvault key rotate --vault-name <vault> --name wardyn-kek` (or `wardyn-kek-sig`). New writes name the new version at once, with no restart.
2. Restart every replica, and wait until every old wardynd process has exited. Until then, a write that sealed its row before step 1 can land under the older version, even after a run reported 0.
3. Run `wardynd -rewrap`. Every row not at the latest versions is unwrapped and wrapped again, bound to its row.
4. Run `wardynd -rewrap` again. **It must report 0 rows.** A write, or an automatic rotation, during step 3 can leave a row on an older version. When a rotation lands mid-run, the command says so and prints no retirement step. Repeat until it reports 0.
5. Disable every older version of both keys: `az keyvault key set-attributes --vault-name <vault> --name <key> --version <v> --enabled false`.
6. Wait a minute; every replica then refuses an older signing version.

A row still wrapped under a disabled wrapping version is refused, naming the row, until that version is enabled again. Rows record the vault host as the key id spells it, so adding or dropping `:443` needs the old spelling set as the previous key and a `-rewrap`.

**A second key pair and a second identity (the platform split).** By default one pair and one Entra identity protect Wardyn's boot keys (signing, session and SSH host keys) and the credentials alike.

- `sign` on the signing key plants a boot key, so the identity that serves credentials is credential-equivalent twice over.
- To separate them, create a second pair with the same types and `key_ops` as above, and a second Entra identity (an app registration or a user-assigned managed identity). Then set:

| Setting | Chart |
|---|---|
| `WARDYN_AZURE_KEK_KEY_PLATFORM` | `kek.azurekv.keyPlatform` |
| `WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM` | `kek.azurekv.signingKeyPlatform` |
| `WARDYN_AZURE_CLIENT_ID_PLATFORM` | `secretStore.azure.clientIdPlatform` |

- wardynd wraps and signs the boot keys under the platform pair, reached as the platform identity, and every credential under `WARDYN_AZURE_KEK_KEY` and `WARDYN_AZURE_KEK_SIGNING_KEY` as `WARDYN_AZURE_CLIENT_ID`.
- A leaked Entra access token for the credential identity then wraps, signs and unwraps no boot key.
- **Scope the role assignments, which Wardyn cannot check.** Give the platform identity the role above at the scope of the two platform keys alone, and give the credential identity none on them.
- A dedicated vault for the platform pair is the stronger choice, though not a boot rule: a role assigned at the vault scope reaches every key in it.
- **Under workload identity the second identity needs its own federated credential**, trusting the same issuer, the same service account subject (`system:serviceaccount:<namespace>:<name>`) and audience `api://AzureADTokenExchange` as the first. The pod's one projected token is exchanged for each identity's Entra token in turn.
- Boot refuses in these cases:
  - the platform keys are set without `WARDYN_AZURE_CLIENT_ID_PLATFORM`;
  - only one key of the pair is set;
  - `WARDYN_KEK` is not `azurekv`;
  - `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` is also named;
  - the wrapping key, the signing key or the client id equals the credential one.
- Keys compare by lowercase vault host and key name, so a spelling that differs only by case is the same key. Client ids compare case-insensitively.
- The chart's render-time check is a first line, and wardynd's is the authority. With the pair set, a boot key under any other key is refused at boot.
- **What the split does not do.** Both client ids exchange the same projected service-account token, so it does not defend against a leaked service-account token or a compromised wardynd process ([`threatmodel/THREAT-MODEL.md`](../../threatmodel/THREAT-MODEL.md) residual 49).
- On an install coming from 0.7.x or earlier, boot this version once with the platform settings unset first, so the pre-envelope rows convert.
- Then run `wardynd -rewrap -rewrap-adopt-boot-keys` with the same settings, once, to move the boot keys onto the platform pair (see "Adopting boot keys"); it touches no credential row.
- Expected output: `every boot key is wrapped under azurekv-key:<vault-host>/<platform-key>/<platform-signing-key> at versions <wv>/<sv> (wrapping/signing); …`.
- A later `-rewrap` needs no flag, and refuses a boot key found under any other key. Rotating either platform key follows the steps above, run against the platform key; disable every older version once `-rewrap` reports 0 rows.
- **Retiring the pair.** Do not just unset it: the boot keys are still under it. Run `wardynd -rewrap -rewrap-retire-platform-key` with the settings you boot with today, the three platform settings included.
  - It reads the boot keys under the platform pair and writes them under the key a write uses today (the credential pair with `WARDYN_KEK=azurekv`, the local key with `WARDYN_KEK=local`).
  - A second run moves nothing. Then unset the three platform settings and restart every replica.

**When Key Vault is unavailable.** Throttling (429), a 5xx or an unreachable vault is *transient* (the sink answers 503). A 401, a 403, a deleted key or version, or a wrap that does not verify for its row is *definitive*.

## Key service: Azure Key Vault without RSA

> [!WARNING]
> **Not live-qualified by the project; the operator qualifies it.** Keep the RSA pair above until you have run the checklist.

An opt-in oct-HSM AES-256 wrapping key leaves no RSA in a new wrap. Setup, role, move and checklist: [Azure Key Vault key wrap without RSA](azure-oct-hsm-kek.md).

## Key service: AWS KMS

With `WARDYN_KEK=awskms`, each stored credential is still sealed in Postgres (AES-256-GCM under its own data key). One AWS KMS key protects the data key, and it never leaves AWS.

- **What KMS does.** `Encrypt` wraps the 32-byte data key. `Decrypt`, with `KeyId` pinned to the configured ARN, unwraps it. Wardyn never calls `GenerateDataKey`.
- The database alone decrypts nothing. The database plus the wardynd role's AWS credentials does: while the pod's identity holds the role (IRSA and EKS Pod Identity mint fresh temporary credentials from it), or until a long-lived access key is revoked.
- Once no row is sealed under the age key and `WARDYN_AGE_KEY` is unset, those credentials are the only other thing needed.
- Wardyn's boot keys are wrapped the same way, under the same key.

> [!WARNING]
> Deleting or disabling the key makes every stored credential unreadable. Do not let the wardynd role schedule its deletion.

**The key.** One key per Wardyn deployment: symmetric (`SYMMETRIC_DEFAULT`), usage `ENCRYPT_DECRYPT`.

```sh
aws kms create-key --key-spec SYMMETRIC_DEFAULT --key-usage ENCRYPT_DECRYPT --description "Wardyn credential key"
# Add --multi-region for a multi-Region key. Copy the Arn from the output.
```

Set `WARDYN_AWS_KMS_KEY` to the key's full ARN, `arn:<partition>:kms:<region>:<account>:key/<id>`.

- The id is a UUID, or `mrk-` and 32 hex digits for a multi-Region key. The region is the ARN's.
- An alias, a bare key id or a non-KMS ARN refuses boot. An alias can be re-pointed, and a row's `kek_id` (`awskms:<ARN>`) must name one key for good.

**Key policy.** Add one statement to the key's policy for the wardynd role, with these two actions and no others:

```json
{"Sid": "WardynWrap", "Effect": "Allow",
 "Principal": {"AWS": "arn:aws:iam::<account>:role/<wardynd-role>"},
 "Action": ["kms:Encrypt", "kms:Decrypt"], "Resource": "*"}
```

- No `kms:*` and no `kms:GenerateDataKey`. Grant nothing that schedules deletion or disables the key.
- **`kms:Decrypt` plus a database read opens every credential.** No other principal gets `kms:Decrypt` on this key.

**Identity.** The AWS SDK's default credential chain. On EKS use IRSA (an IAM role on wardynd's service account) or EKS Pod Identity.

- A long-lived access key (`AKIA…`) boots, and raises the amber `kek_service_static_key` setup row; so does the EC2 node's instance role, which every pod or process on that machine shares.
- Anyone who copies that key unlocks every credential from anywhere until it is revoked.
- On Helm set `kek.provider=awskms` and `kek.awskms.key`, and give wardynd's service account its IAM role (`serviceAccount.annotations`, `eks.amazonaws.com/role-arn`) or an EKS Pod Identity association; no age key is needed.

**Binding.** Each wrap's encryption context is `{"wardyn:aad-sha256": <hex>}`, a SHA-256 over the row's binding.

- KMS refuses a `Decrypt` whose context differs, so a wrap moved to another row does not open.
- CloudTrail logs the context in clear. It shows that hash and never an owner or a credential name.
- **Residual:** the hash is unsalted. Someone with CloudTrail access who can guess an (owner, credential name) pair can confirm it.

**Boot.** wardynd wraps a probe data key, unwraps it, and tries it under another row. It refuses to start if the probe does not round-trip, if it opens under the other row (an endpoint that ignores the context), or if KMS cannot be reached.

**Network.** KMS and the credential endpoints are reached through `WARDYN_DAEMON_PROXY_URL`, in the `-rewrap` modes too.

- The link-local credential endpoints (IMDS `169.254.169.254`, the ECS task role `169.254.170.2`, the EKS Pod Identity agent `169.254.170.23` and `fd00:ec2::23`) bypass the proxy.
- The wardynd NetworkPolicy (`networkPolicy.egress.extra`) must allow the regional KMS endpoint, STS for IRSA, and `169.254.170.23` for EKS Pod Identity.
- **A private CA.** `WARDYN_TRUSTED_CA_FILE` is trusted beside the system roots for the KMS and credential endpoints.
- `AWS_CA_BUNDLE`, or a profile's `ca_bundle`, is honoured too. With `WARDYN_TRUSTED_CA_FILE` unset it replaces the system roots, as in the AWS CLI, so the bundle must hold every CA the endpoints chain to.
- With both set, the bundle is added to the system roots and the CA file.

**Endpoints.**

- `AWS_USE_FIPS_ENDPOINT=true` selects the FIPS endpoint where the region has one.
- `AWS_ENDPOINT_URL` and `AWS_ENDPOINT_URL_KMS` re-point the client. They are operator-controlled; an endpoint that does not bind the encryption context fails the boot probe.

**Moving an install to AWS KMS, and back.** As for Key Vault, above:

1. Boot this version once with your `WARDYN_AGE_KEY`, and take the Postgres dump (see [Backup](../OPERATIONS.md#backup-what-pg_dump-carries-here-and-what-it-does-not)).
2. Set `WARDYN_KEK=awskms` and `WARDYN_AWS_KMS_KEY`, keep `WARDYN_AGE_KEY`, and restart. New rows are wrapped by KMS and old ones still read.
3. Run `wardynd -rewrap` with the same settings.
4. Unset `WARDYN_AGE_KEY` and restart.

- AWS KMS has no key versions Wardyn tracks, so `-rewrap` prints no "wrapped under … version" line and no retirement step.
- It logs `wardynd: stored secrets rewrapped onto this configuration's keys…` with `key_service=awskms:<ARN>` and the `secrets` and `principal_keys` it moved. A second run must log `secrets=0`.
- **Back:** set `WARDYN_KEK=local` and `WARDYN_AGE_KEY`, keep `WARDYN_AWS_KMS_KEY` so its rows stay readable, restart, and run `wardynd -rewrap`. Then unset `WARDYN_AWS_KMS_KEY`.
- While it is set, boot runs the probe, so the role keeps `kms:Encrypt` until you unset it.
- A move between Transit, Key Vault and AWS KMS goes through the local key: wardynd refuses to start with two named.

**Rotation.** AWS automatic key rotation is transparent: a ciphertext names its backing key version, so it needs no `-rewrap`.

- A multi-Region replica in another region has a different ARN, so a different `kek_id`.
- A replica gives Wardyn no regional failover: rows stay bound to the primary's ARN, so they stay unreadable while the primary's region is down.
- Moving to it goes through the local key like any other key change: a wardynd pointed at the replica refuses a row sealed under the primary's ARN.

**When AWS KMS is unavailable.**

- Throttling, a 5xx, a network error or a deadline is *transient* (the store answers 503).
- An access denial, a missing key, a disabled key, a key pending deletion, or a wrap KMS will not open for its row is *definitive*.

**Not supported yet.** Boot refuses each beside `awskms`:

- an AWS KMS platform key: a Transit or Key Vault platform key beside an AWS KMS key is refused, and the boot keys stay under the one key;
- AWS KMS key domains: `WARDYN_KEY_DOMAINS_FILE` domains are refused;
- AWS KMS store mode: there is no AWS store, only the key service.

**Not verified live yet.** The code is tested against a fake KMS; the live case has not run.

- IRSA and EKS Pod Identity with `serviceAccount.automount: false`.
- The real KMS error codes, and FIPS endpoints.
- `TestLive_AWSKMS` runs the key-service contract against a real key when `WARDYN_TEST_AWS_KMS_KEY` is set.

## Moving data keys: `wardynd -rewrap`

`wardynd -rewrap` is the one command that moves stored secrets' data keys from one key-encryption key to another. It is a **maintenance mode**: it rewraps, writes one `secret.rewrap` audit row, and exits.

Each row's data key moves onto the key a write uses under the settings it runs with:

- **The local key of the row's purpose** (`local/cred:` or `local/platform:`): rows a pre-0.8 wardynd wrote (`local:`), and, once `WARDYN_PLATFORM_KEY_FILE` is set, the boot keys still under the age key ("Separating the platform keys" above).
- **The key service**, with `WARDYN_KEK=transit`, `azurekv` or `awskms`, at its latest version: every local row, and every key-service row wrapped under any other version ("Key service" above).
  - It then prints what retires the other versions: Transit's `min_decryption_version`, or disabling Key Vault versions.
  - AWS KMS has no versions to retire, so it prints nothing.
- **Back to the local key**, with `WARDYN_KEK=local` and `WARDYN_VAULT_TRANSIT_KEY`, `WARDYN_AZURE_KEK_KEY` or `WARDYN_AWS_KMS_KEY` still set: every row under that key service.
- **A key domain's key at its latest version**, for the principal keys of that domain alone, when `WARDYN_KEY_DOMAINS_FILE` declares it ("Key domains" below). A principal key never moves between domains.

Run it with the same `WARDYN_AGE_KEY`, `WARDYN_PLATFORM_KEY_FILE`, `WARDYN_KEK`, `WARDYN_VAULT_*`, `WARDYN_AZURE_*` and `WARDYN_AWS_KMS_KEY` settings the daemon uses (`WARDYN_AGE_KEY` may be unset only with `WARDYN_KEK=transit`, `azurekv` or `awskms`, once no row is under it).

Properties:

- **Data keys only.** Each data key is unwrapped under its row's own key and wrapped again under the target, both bound to the row. Only the wrapped data key and `kek_id` change: no sealed value is decrypted or rewritten. Transit's server-side `rewrap` is never called.
- **All-or-nothing.** The whole run is ONE transaction.
  - A row it cannot move (under a key these settings do not reach, a pre-envelope row, a Transit outage) aborts everything.
  - The error names that row and how far it got (`rewrap ABORTED after 3 of 9 rows …`), and nothing is committed.
  - Re-running it is safe: a row already under its target is left alone.
- **Safe beside a serving daemon with the same settings**, which reads a row under both its old and its new key. While it runs, a write to an existing secret waits for its commit. It takes the same Postgres advisory lock as `-rotate-age-key`, so the two never run at once.
- **Pointer rows** (store mode) hold no data key and are never touched.

**Adopting boot keys: `-rewrap-adopt-boot-keys`.** A boot key under a key other than the platform key (the credential key service, or the age key) moves onto the platform key only when you pass `-rewrap-adopt-boot-keys`.

- At this step Wardyn takes the database's word that such a row is its own, so the step is yours to take, once.
- Run it when you first turn on `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` or `WARDYN_PLATFORM_KEY_FILE`, and not again.

> [!WARNING]
> Someone with the credential key's token, or the age key, can plant a boot key under that key if they can also write to the table. They can delete the rows under the platform key first, so the plant looks like a first move. Only you know whether the first move already happened.

- Without the flag, a boot key under any other key aborts the run by name and nothing moves. The refusal tells you either to adopt (if you never have) or to investigate (if you have: such a row was not written by Wardyn).
- With the flag, `-rewrap` still refuses, naming the rows, when some boot keys are under the platform key and others are not.
- With a key service writing beside `WARDYN_PLATFORM_KEY_FILE`, it refuses a boot key under the age key's platform KEK once another is under the key service or the file key.
- No run of wardynd leaves that state. Find out who wrote the rows (`updated_at`, the audit log, the database access log) and restore the boot keys from a backup if they are forged.
- Both refusals are audited as `secret.rewrap` `failure` with `reason` `refused` and `refusal` `adopt_not_requested` or `mixed_boot_keys`.
- The flag is a mode of `-rewrap`, has no environment variable, and is refused with `-rewrap-retire-platform-key`.
- It applies to every move of a boot key off another key: onto the platform key service, onto `WARDYN_PLATFORM_KEY_FILE`'s key, or, with a platform key file set, from the age key's platform KEK onto `WARDYN_KEK=transit`.

Restart every replica with the settings it ran with afterwards. After a move onto a key service, the last step is: **unset `WARDYN_AGE_KEY`; wardynd refuses to start until you do.** Once no stored row is left under the age key, it could only let whoever also holds the database forge a row wardynd still reads under it, its own boot keys among them.

## Credentials under a person's own key: `WARDYN_PRINCIPAL_KEYS`

- By default every person's stored credential has its data key wrapped under the deployment's credential key.
- Erasing a person then deletes their rows and no more. A backup of the table, with the key that wraps it, still opens them (residual 48).
- With `WARDYN_PRINCIPAL_KEYS=on` (chart `kek.principalKeys`) a credential written for a person is sealed under a key of that person's own. Erasing the person destroys that key.

**The format.**

- The row is `enc_version=3` and its `kek_id` is `pk:v<n>`, naming the generation of the person's `cred` key in `principal_keys`.
- The value is sealed under a fresh data key exactly as in v1, bound to `(owned_by, name)`; the data key is wrapped with AES-256-GCM under the person's principal key, bound to `("wardyn/pk/v1", owned_by, name, n)`.
- The principal key itself is wrapped under the credential key service (local key, Vault Transit, Key Vault or AWS KMS) as before, so a key service still guards every person's key.
- Version 2 stays the external-store pointer.

**What it covers.**

- Only a person's credential (`owned_by` not empty). The boot keys (signing, session, SSH host and the rest), the operator namespace and the mask key stay v1 under the platform or credential key.
- The setting does not change that, and no principal key exists for the operator namespace.
- In store mode (`WARDYN_SECRET_STORE=vaultkv` or `azurekv`) a write is still a pointer to the organisation's store; the setting does nothing there.
- With the setting `off`, nothing is written as v3 but every v3 row is still read, so turning it back off loses nothing.

**Moving existing rows: `wardynd -rewrap-principal-keys`.** A maintenance mode, safe beside a serving daemon with the same settings.

- It moves each person's v1 credential row into a v3 envelope under their key and exits. Each row moves in its own transaction, under the row's lock.
- Boot keys, the operator namespace and pointer rows are never touched, and no value is decrypted.
- With key domains ("Key domains" below) it also re-seals a v3 row sealed under an older generation of its owner's key (one a reassignment left behind) into the current generation; no principal key moves.
- It is not a root rotation: `-rewrap` moves data keys and principal keys onto a new root key, and this changes which key a row's data key is under.
- An abort names the row with every earlier row committed, so re-run it.
- A credential written under the credential key while it ran is reported as `remaining`; run it again until it is 0.
- It takes the same advisory lock as `-rewrap` and `-rotate-age-key`, writes one `secret.rewrap` row (`mode` `principal_keys`) and exits.
- Turn the setting on first, so new writes are v3, then run it.

**Erasing a person.** `DELETE /people/{principal}/credentials` deletes the rows, then destroys the person's `cred` key.

- The report and the `credential.erase` audit row count the v3 rows as `crypto_erased`.
- Every other row is counted as `deleted`: a v1 row, a row written with the setting off, or an external pointer.
- A `deleted` row is gone from the database only, and a backup holds it until the backup expires.
- Reconnecting afterwards writes a new key generation.
- A run that was already holding a credential keeps it, and whatever was sealed for that run under the destroyed key (its masking copies) stops opening, so after a restart that run is uncovered. That fails closed, and it is disclosed.

> [!WARNING]
> **Rolling back is one-way.** wardynd 0.8.5 refuses a row whose `enc_version` it does not know, by name, so once any v3 row exists a downgrade below 0.8.6 strands it. There is no v3-to-v1 tool. Turn the setting off and stay on 0.8.6 if you need to stop writing v3.

## Key domains: `WARDYN_KEY_DOMAINS_FILE`

- By default every person's principal key is wrapped under the deployment's credential key.
- A **key domain** is a tenant of the key service. It is a name mapped to its own Transit key and an optional Vault role, or to its own Key Vault key pair and an optional client id.
- A person assigned to a domain has their principal keys wrapped under that domain's key. So **a database dump plus one domain's key exposes only that domain**.

**Domains come from deploy configuration only.** `WARDYN_KEY_DOMAINS_FILE` (chart `kek.domains`, rendered to a ConfigMap) is a JSON object from domain name to `{"transit": {"key", "role"}}` or `{"azurekv": {"key", "signingKey", "clientId"}}`.

- A name is `a-z`, `0-9` and `-`, and is never `default`, which is the credential key's own domain.
- The database never declares a domain: someone who can write tables could otherwise point a new key at a key they hold.

```json
{
  "acme": {"transit": {"key": "acme-keys", "role": "wardyn-acme"}},
  "beta": {"azurekv": {"key": "https://beta.vault.azure.net/keys/wrap",
                       "signingKey": "https://beta.vault.azure.net/keys/sign"}}
}
```

**Boot proves each domain.** Every domain's key is built and self-tested like the credential key (a round trip, and a refusal to unwrap under another row's binding). Boot is refused, naming what it refused, when:

- a domain names the same key as another domain, the platform key or the default credential key;
- a domain names a Vault `role` while `WARDYN_VAULT_AUTH` is not `kubernetes` (a token-file login ignores a role, so the domain's key would be reached with the credential token), or the same role as `WARDYN_VAULT_ROLE` or `WARDYN_VAULT_ROLE_PLATFORM`;
- the file declares a domain named `default`, or a name that is empty or not `a-z`, `0-9` and `-`;
- a live `principal_keys` row names a domain the file does not declare (see "Offboarding a key domain");
- a live row names a `kek_id` its domain's key no longer reaches.

> [!NOTE]
> A domain without its own Vault role is reached by the credential role. The process holds that role's token anyway, so a per-domain role only defends a leaked token: someone who holds only a domain's role token reaches that domain's key and no other. It is not a boundary against a compromised wardynd, which still holds every domain's access and so exposes everything.

**Choosing who is in a domain.** A security admin assigns a user, a group or everyone to a declared domain:

```
PUT    /api/v1/key-domains/assignments/{subject_type}/{subject}   {"domain": "acme"}
DELETE /api/v1/key-domains/assignments/{subject_type}/{subject}
GET    /api/v1/key-domains
```

- `subject_type` is `user`, `group` or `all`, the governance vocabulary.
- A user is named by subject or by an email the deployment knows; a group by the name a sign-in carries; for `all` the subject in the path is `all`.
- `"default"` is a valid domain and means the credential key.
- Each write is audited (`key_domain.assignment.set` and `key_domain.assignment.delete`), and a refused one is an `authz.denied` row (`key_domain_unknown`, `key_domain_ambiguous_membership`).

The console shows the same under Admin, Credentials.

- A Key domains card lists each declared domain, where its key is and whether boot proved it, with Assign a domain and Remove.
- A Key domain column in the Credentials page's table says where each person's next key is made and why.
- A write answered `202` (held for a second person) shows as submitted for approval, and changes nothing until it is approved.

`/setup/status` carries four rows for key custody, and a fifth while a problem needs it:

- `platform_split`: the boot keys have a key and identity of their own in the key service.
- `key_domains`: the declared domains, each proven at boot.
- `key_domain_assignments`: amber, and only present, while an assignment names a domain `WARDYN_KEY_DOMAINS_FILE` no longer declares. Every person it covers fails to get a key, so declare the domain again or assign those people to a declared one.
- `principal_keys`: the `WARDYN_PRINCIPAL_KEYS` mode, and how many stored credentials still use the credential key.
- `key_domain_changes`: amber while any assignment changed in the last 30 days. Moving where a person's next keys are made is what a database writer could do, so check each change in Audit. With `WARDYN_AUDIT_SEAL=full` the row cannot name who made the latest one and says "an admin whose name the audit seal hides"; Audit shows the name.

**Resolution** for a person's next key generation is user, then group, then `all`, then `default`:

- a user assignment wins over everything;
- group facts are those of the person's **last verified login**;
- two group matches in different domains refuse the new generation by name. The assignment API refuses a group write that would leave anyone that way. Assign such a person to one domain as a user, or give the groups the same domain;
- a login that lost groups (a truncated snapshot) cannot place a person while group assignments exist. The new generation is refused by name until they are assigned as a user;
- signing in again does not clear it for Microsoft Entra: a group overage truncates every sign-in. The assignment API therefore refuses a group write while anyone whose last sign-in lost groups has no user assignment, so assign those people as users before the first group assignment;
- `all` applies only when no user or group assignment matches.

A background write by someone who has not signed in since a group changed (a token refresh) lands in the domain their last login placed them in, until they sign in again. Assign the person as a user to move them at once.

**A reassignment applies to the next generation.**

- The generation a person's credentials were sealed under stays in its own domain, readable, and is never re-wrapped into another: that would give the new domain's key holder the person's whole history.
- The next write after a reassignment creates a new generation in the new domain and marks the old one superseded.
- `wardynd -rewrap-principal-keys` then re-seals the person's credential rows into the new generation, which re-encrypts data keys and never moves an old principal key.
- An erase destroys every generation of the person, superseded ones included.

**Rotating one domain's key.** `wardynd -rewrap` and `-rotate-age-key` read `WARDYN_KEY_DOMAINS_FILE` and build every domain's key.

- Rotate domain A's key at its service. Then restart every replica, and wait until every old wardynd process has exited. Until then, a write that sealed a principal key or a row before the rotation can land under the older version, even after a run.
- Then run `wardynd -rewrap`: it moves only A's principal keys onto A's latest version and leaves B's `domain`, `kek_id` and bytes as they were.
- It prints a retirable version per domain, and the `secret.rewrap` row carries them as `domain_key_versions`:

```
every principal key in key domain "acme" is wrapped under transit:transit/acme-keys version 2; if every wardynd process that was running when version 2 was made had exited before this run started, raising the Transit key's min_decryption_version to 2 now retires the older versions
```

A principal key never leaves its domain in a rewrap, and a live key naming an undeclared domain refuses the rewrap with nothing changed.

### Offboarding a key domain

Removing a domain from the file while a live key still names it is refused at boot, with the count of live keys per domain. To start wardynd again, re-declare the domain: that erases nothing, and it is the way back whatever you decide next.

A person can hold two keys in a domain, and a different act destroys each:

| Key | Destroyed by | Effect |
|---|---|---|
| Credential key | `DELETE /api/v1/people/{principal}/credentials` | The person's stored credentials are erased. Their audit-seal key stays live. |
| Audit-seal key | The `audit_personal_fields` scope of `POST /api/v1/people/{principal}/erasure` | Irreversible: every sealed audit field of theirs reads `[erased]` everywhere it was copied. |

Do it in this order:

1. **Re-declare the domain** (or restore the key it names) so wardynd can start.
2. **Destroy the keys the domain still holds, only where your retention decisions allow it.** `GET /api/v1/key-domains` shows how many live keys it holds. Erasing credentials is not enough while an audit-seal key remains. If a person's audit fields must be kept, keep the domain declared and stop here.
3. **Remove the assignments** that name the domain (`DELETE /api/v1/key-domains/assignments/...`).
4. **Remove the domain** from the file and restart. Boot checks that no live key names it.

> [!CAUTION]
> **Never delete the `principal_keys` rows.** A deleted row is a lost key, and what it sealed is lost with it, silently, instead of being erased on the record. A destroyed generation is a tombstone that holds no key and does not count against the domain.

> [!WARNING]
> **Residual: assignments are the one thing a database writer can move.** Someone who can write the `key_domain_assignments` table can move a subject's future writes into a domain whose key they hold. They cannot declare a domain or read anything already written.
>
> The mitigations are four-eyes on the two assignment writes (`WARDYN_GOVERNANCE_SECOND_HUMAN`), the audit row each API change writes, and the 30-day `/setup/status` row that reports assignment changes. A write made straight to the table leaves no audit row of its own. A compromised wardynd process still exposes everything it can reach.

## Store mode: credentials in Vault

With `WARDYN_SECRET_STORE=vaultkv`, every stored credential's value lives in your organisation's Vault KV v2 engine (OpenBao is a supported, API-compatible endpoint).

- Wardyn keeps only a pointer row in Postgres: owner, name, when, and where in Vault (`enc_version` 2, `kek_id` `vaultkv:<mount>/<path>`, no ciphertext).
- Wardyn does no at-rest cryptography for such a row.
- The per-person keys that seal run masking copies still need a key to wrap under: `WARDYN_AGE_KEY`, or a key service (`WARDYN_KEK=transit`, `azurekv` or `awskms`).
- A serving wardynd refuses to start with neither, and the chart refuses the render; the maintenance modes (`-migrate-secrets`, `-rewrap`) still run. With a key service, `WARDYN_AGE_KEY` is unset once every row is in Vault.
- Every read is one Vault read, so it appears in your Vault audit device (with the path and the token's entity; values HMAC'd) and in Wardyn's audit log.
- Wardyn's own boot keys (signing, session, UI-session, SSH host, internal CA) live there too.

**Paths.** Under the mount (`WARDYN_VAULT_KV_MOUNT`, default `wardyn`) and the install's prefix (`WARDYN_VAULT_KV_PREFIX`; the chart sets the release namespace):

```
<prefix>/platform/<name>               Wardyn's boot keys
<prefix>/operator/<name>               operator-namespace credentials
<prefix>/people/<owner>/<name>         a person's credentials; <owner> is the
                                       principal in base32hex, lowercase, unpadded
```

- Each value is `{"value": "<base64>", "wardyn-write": "<id>"}`, the id a random name for the write that made it, with `custom_metadata` `wardyn-owner`, `wardyn-name`, `wardyn-kind` and `wardyn-format`, and `max_versions` `WARDYN_VAULT_KV_MAX_VERSIONS` (default 1, so a replaced value does not linger).
- A read derives the path from the row's owner and name, and refuses a row that points anywhere else.
- It then refuses a value whose metadata names another row: a pointer moved by a database writer reads nothing.
- Removing a credential is `DELETE metadata/<path>`, every version at once.
- Paths carry the owner and name, so they reach your Vault audit log.

**Policy.** Least privilege, templated so another install in another namespace cannot read this one's paths.

- There is no `destroy/` or `undelete/` stanza, and no `delete` on `data/` — Wardyn never calls any of them.
- `read` on `wardyn/config` lets wardynd check at boot that a KV v2 engine is mounted at `WARDYN_VAULT_KV_MOUNT`. A mistyped mount, or an engine not yet enabled, fails boot instead of the first write.

```hcl
# <accessor> is the Kubernetes auth mount's accessor (vault auth list)
path "wardyn/config" {
  capabilities = ["read"]
}
path "wardyn/data/{{identity.entity.aliases.<accessor>.metadata.service_account_namespace}}/*" {
  capabilities = ["create", "update", "read"]
}
path "wardyn/metadata/{{identity.entity.aliases.<accessor>.metadata.service_account_namespace}}/*" {
  capabilities = ["create", "update", "read", "delete", "list"]
}
path "auth/token/lookup-self" {
  capabilities = ["read"]
}
path "auth/token/renew-self" {
  capabilities = ["update"]
}
```

- The two `auth/token/` stanzas are the client's own token upkeep: `token-file` authentication reads the token's TTL with `lookup-self`, and a renewable token is kept alive with `renew-self`. Vault's `default` policy already grants both; state them when the token is issued without it.

- With token-file authentication (compose, VMs) there is no Kubernetes alias to template on: write the install's `WARDYN_VAULT_KV_PREFIX` literally, as `wardyn/data/<prefix>/*` and `wardyn/metadata/<prefix>/*`.
- Give each install its own policy.

**Two Vault roles (recommended).** With one role, the policy above covers `platform/` and `people/` alike: the split is for your audit and filtering, and a leak of wardynd's Vault token reaches its signing and session keys too.

Two Kubernetes-auth roles bound to the same service account separate the privilege instead:

- `wardyn-platform` with a policy over `<ns>/platform/*` only.
- `wardyn-credentials` with a policy over `<ns>/operator/*` and `<ns>/people/*`: the `wardyn/config` stanza, and the two path stanzas above, each with that path in place of `*`, plus `list` on `metadata/<ns>/` for `-reconcile`.
- The boot check of the mount runs as the credentials role, so the platform role needs no `wardyn/config`.

Set `WARDYN_VAULT_ROLE=wardyn-credentials` and `WARDYN_VAULT_ROLE_PLATFORM=wardyn-platform` (chart: `secretStore.vault.role` and `secretStore.vault.rolePlatform`).

- wardynd logs in as both at boot, refuses to start if either login fails, and makes every `platform/` call as the platform role only.
- Revoking or rotating one role leaves the other untouched, and the platform policy can sit with fewer people.
- The second role needs Kubernetes auth.

**Two Transit keys (with `WARDYN_KEK=transit`).** The same split applies to the key service.

- Create a second key of type `aes256-gcm96` on the same Transit mount, give `wardyn-platform` `update` on `transit/encrypt/<platform-key>` and `transit/decrypt/<platform-key>` only, and leave that key out of `wardyn-credentials`' policy (Wardyn cannot check that).
- Set `WARDYN_VAULT_TRANSIT_KEY_PLATFORM=<platform-key>` (chart: `secretStore.vault.transitKeyPlatform`).
- wardynd wraps the boot keys (signing, session and SSH host keys) under it, reached as the platform role, and every credential under `WARDYN_VAULT_TRANSIT_KEY` as the credentials role. A leaked credentials token then unwraps no boot key.
- Boot refuses when it is set with `WARDYN_KEK=local`, without `WARDYN_VAULT_ROLE_PLATFORM`, with token-file auth, or with the two roles or the two keys the same.
- With it set, a boot key still under another key is refused at boot, and the refusal asks whether you have adopted boot keys before.
- On an install coming from 0.7.x or earlier, boot this version once with `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` unset first, so the pre-envelope rows convert; a boot with it set refuses a pre-envelope boot key.
- Run `wardynd -rewrap -rewrap-adopt-boot-keys` with the same settings, once, to move the boot keys onto it (see "Adopting boot keys" above); it touches no credential row.
- A later `-rewrap` needs no flag, changes nothing unless a version rotated, and refuses a boot key found under any other key. The run prints the key version to raise `min_decryption_version` to, as for the credential key.

**Retiring the platform key.** To go back to one key (or, with `WARDYN_KEK=local`, to the local key), do not just unset it: the boot keys are still under it, and boot refuses by naming the key they are under. Run `wardynd -rewrap -rewrap-retire-platform-key` with the settings you boot with today, `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` and `WARDYN_VAULT_ROLE_PLATFORM` included.

- It reads the boot keys under the platform key, and only reads them there. It writes them under the key a write uses today: the credential key with `WARDYN_KEK=transit`, the local key with `WARDYN_KEK=local`.
- With `WARDYN_KEK=local`, keep `WARDYN_VAULT_TRANSIT_KEY` set, as for any move back to local. `-rewrap` moves every row, credentials included.
- It refuses without `-rewrap`, and without `WARDYN_VAULT_TRANSIT_KEY_PLATFORM`. It is the only place the platform key is read with `WARDYN_KEK=local`; a start keeps every refusal above.
- A second run moves nothing. When it finishes, unset `WARDYN_VAULT_TRANSIT_KEY_PLATFORM` and restart every replica: a start that still names the platform key refuses the boot keys it no longer finds there.

**Policies that name paths instead of `platform/*`.** The platform role's policy must cover the whole of `<prefix>/platform/*`, not the boot keys it listed when you wrote it.

- A laptop enrolled into an organisation control plane (`WARDYN_ORG_URL`) keeps its device credential there too, as the row `wardyn-org-device-credential`.
- A policy that lists individual names refuses that write, the boot step that stores the credential fails, and wardynd refuses to start.
- It fails closed and names the path Vault denied; widen the policy to `<prefix>/platform/*`.

**Authentication.** There is no Vault token in an environment variable, by design.

- *Kubernetes* (`WARDYN_VAULT_AUTH=kubernetes`, the default). The chart projects a dedicated service-account token with audience `vault` at `/var/run/secrets/wardyn-vault/token` (`secretStore.vault.*` in `values.yaml`). Configure the role to match:

  ```sh
  vault write auth/kubernetes/role/wardyn \
      bound_service_account_names=<the chart's service account> \
      bound_service_account_namespaces=<the release namespace> \
      audience=vault policies=wardyn-kv token_ttl=1h
  ```
- *Token file* (`WARDYN_VAULT_AUTH=token-file`), for compose and VMs: a Vault Agent sink or a CSI file at `WARDYN_VAULT_TOKEN_FILE`, re-read when Vault answers 403. [`deploy/compose/docker-compose.vault.yaml`](../../deploy/compose/docker-compose.vault.yaml) is the compose overlay.

- wardynd logs in at boot and **refuses to start if it cannot**, renews its token at two thirds of its TTL, and logs in again if a renewal fails.
- TLS uses `WARDYN_VAULT_CACERT_FILE`, else `WARDYN_TRUSTED_CA_FILE`, else the system roots, in a TLS config of its own; `http://` is refused except to a loopback host.

**When Vault is unavailable.** A sealed, throttled or unreachable Vault (a 429, a 5xx, a timeout; each call retried three times first) is *transient*.

- The credential sink answers the proxy 503, "Wardyn couldn't reach the service that holds this run's credential" — distinct from a missing credential's 424.
- A run already using the credential keeps injecting the last value it read, for up to 15 minutes past that value's lease (a stored key's is ten minutes after it was read). Never past the credential's own expiry; `WARDYN_PROXY_STALE_CREDENTIAL_MAX` shortens the 15 minutes. The next eligible request retries, at most once every 30 s; an idle run does not ask.
- A 401 or 403, a value that is gone, or a binding that does not match is *definitive*.
  - The proxy drops its cached value when it receives that answer to a refresh, not before. A value it holds keeps being injected until its next refresh.
  - Revoking Wardyn's permission to fetch the credential acts this way. A provider revoking its own credential is a separate event, which Wardyn learns only through such an answer.
  - A 401 or 403 makes wardynd log in again, or re-read its token file, at most once every 30 s.

> [!WARNING]
> **Do not restart wardynd during a Vault outage**, since its boot keys are in Vault and it will wait for Vault rather than boot.

**Moving an install to Vault, and back.** Online, one row per transaction, safe while a daemon serves; idempotent and resumable.

1. Boot this version once with your `WARDYN_AGE_KEY` (it converts any pre-envelope rows), and take the Postgres dump (see [Backup](../OPERATIONS.md#backup-what-pg_dump-carries-here-and-what-it-does-not)).
2. Configure `WARDYN_VAULT_*` and `WARDYN_SECRET_STORE=vaultkv`, keep `WARDYN_AGE_KEY` set, and restart: new writes go to Vault, old rows still read.
3. Move the rest:
   ```sh
   wardynd -migrate-secrets -to=vaultkv
   ```
   Expected output: `INFO wardynd: stored secrets migrated to=vaultkv
   moved=7 soft_deleted=0`
4. If a key service wraps the per-person keys (`WARDYN_KEK=transit`, `azurekv` or `awskms`), unset `WARDYN_AGE_KEY` and restart. Boot refuses, naming the command above, while any local row remains. Without a key service, keep `WARDYN_AGE_KEY` set: it wraps the per-person keys that seal run masking copies, and wardynd refuses to start without it.

- `-to=local` moves every row back (it needs `WARDYN_AGE_KEY`); each value is removed from Vault once its row holds it locally and has committed.
- The removal runs under the row's lock and skips a value a concurrent save has just put back at the same path.
- If the removal fails, the old copy stays in Vault and the error names it; `wardynd -reconcile` lists it.
- Each run writes one `secret.migrate` audit row and one `secret.read` per value it moved.
- A migration never overwrites a value already at the target path: if one is there (a write landing at the same moment, or a leftover), it stops and names the row.

**Checking both sides.** `wardynd -reconcile` lists the pointer rows and the Vault paths side by side and reports pointers whose value is gone and values no row points to.

- It reads metadata only, deletes nothing, and exits non-zero when it finds either.
- A crash between the two writes of a Put or a Delete is what produces one; neither leaks a value to anyone.
- So can a shutdown or a burst of saves.
- A save's clean-up of a value it replaced, or of its own value whose row was not written, is cut if it is still running when shutdown's wait ends. It is skipped while clean-ups already run on a quarter of the database pool's connections (rounded down, at least one).
- A clean-up cut short may leave a value behind. `wardynd -reconcile` lists remaining values that no row uses.
- Beside a serving wardynd, one run can list a value without a pointer that a save has since put back. Before you remove a listed value, run `wardynd -reconcile` again and act only on a value both runs list.

**Erasure horizon.** A removed credential is gone from Vault at once (all versions); what survives is your Vault storage's own snapshots and backups, under your retention. **Backup** in store mode is the Postgres dump plus your Vault's own backup — the dump alone holds pointers, not values.

## Store mode: credentials in Azure Key Vault

With `WARDYN_SECRET_STORE=azurekv`, every stored credential's value lives in your organisation's Azure Key Vault as a secret. Wardyn keeps only a pointer row in Postgres (`enc_version` 2, `kek_id` `azurekv:<vault-host>/<secret name>#<n>`, and `pinned_version`: the exact version the row saved, no ciphertext).

- Everything the Vault section above says about pointer rows, the boot keys, `-migrate-secrets` (here `-to=azurekv|local`), `-reconcile`, and transient versus definitive failures applies unchanged.
- No Azure SDK is involved: the Entra token exchange and the Key Vault calls are plain HTTPS.
- One external store is configured at a time; to move from Vault to Key Vault, migrate to local first.

**Use a vault dedicated to Wardyn** (Microsoft's "a vault per application" advice), and give wardynd's identity **Key Vault Secrets Officer** on it and nothing else. Every read is a `SecretGet` in the vault's `AuditEvent` log, with wardynd's identity and the secret's URI.

Secrets Officer also grants backup, restore and recover, which Wardyn never calls. The least-privilege alternative is a custom role with exactly these `dataActions`:

```
Microsoft.KeyVault/vaults/secrets/getSecret/action
Microsoft.KeyVault/vaults/secrets/setSecret/action
Microsoft.KeyVault/vaults/secrets/readMetadata/action
Microsoft.KeyVault/vaults/secrets/update/action
Microsoft.KeyVault/vaults/secrets/delete
Microsoft.KeyVault/vaults/secrets/purge/action
```

Leave out `purge/action` to withhold purge (see "Removing a credential" below).

**Names, versions and the owner check.** Key Vault names cannot hold `/`, `@`, `.` or `_`, so a secret's name is derived from its row, one per owner and name:

```
<prefix>-<platform|operator|people>-<32 hex of SHA-256(owner, name)>-g<generation>
```

`<prefix>` is `WARDYN_AZURE_KV_PREFIX` (the chart sets the release namespace). Each value is the base64 of the bytes (content type `application/octet-stream;base64`, at most 18 KiB) with tags `wardyn-owner`, `wardyn-name`, `wardyn-kind` and `wardyn-format`.

- The kind (`platform` for wardynd's boot keys) is in the name and the tag, so your Key Vault logs can tell the two apart. Key Vault has no per-name policy, so unlike two Vault roles it does not separate the privilege.
- A read derives the name from the row's owner and name and refuses a row that points to any other name or vault. It then refuses a value whose tags name another row.
- So the prefix and the vault URL, as spelled (an explicit `:443` included), are fixed once rows exist, and so is the namespace when the chart supplies the prefix. A changed one makes every read refuse; wardynd warns at boot and names the settings. Set it back to the value the rows were written under.
- A save of a credential that has a pinned version writes a new **version** of the same name, until the rollover below. The row records that version, and every read of the row fetches exactly it, never the newest: a write attempt that lands late, or whose save was rolled back, is not served through the row.
- Key Vault cannot delete old versions, so wardynd **disables** the ones a save replaced.
- A write lists the versions before it writes. Once its row is saved, it tries to disable those and any duplicate of its own write, so it never disables a newer one; writes to one credential wait for each other across replicas.
- A version it could not disable stays enabled and the failure is logged; a later save to the same name retries it.
- A write whose answer is lost or names no version is looked up by its `wardyn-write` tag: if found, the save records it; if not, the save fails. When a save reports that whether its row was written is unknown, the new value may be served. `wardynd -reconcile` lists names no row points to.
- A listing page that shows it is not whole (a `206`, no `value` list, or a `404` after the first page) fails the save, or `-reconcile`, as store unavailable. A version the vault leaves out unseen only stays enabled longer and can delay the next generation by a save.
- Once the name holds `WARDYN_AZURE_KV_MAX_VERSIONS` versions, the next write starts a new generation: a fresh name, and the old generation is deleted. The default is 100, well under the 500 at which Key Vault's secret backup fails — the vault's own count decides, not the pointer row.
- A read that loaded the row just before a save or a rollover changed it, and finds its version disabled or gone, reads the row once more and follows it. Any other refusal stands.
- An ordinary write is one transaction in the vault's secret-create limit (300 per 10 seconds, shared with key and certificate imports), plus a version listing before it and one update per version it disables. A retried write can add writes and a listing.
- A first save, or the first save of a credential without a pinned version, lists nothing; a rollover lists once, then removes the old name.
- A credential saved before 0.12.0, or last written by an earlier release, has no `pinned_version` and is read from the newest version. Its first save under 0.12.0 writes a new name, then soft-deletes the old one without purging it, whatever `WARDYN_AZURE_KV_PURGE` says. That removal can be skipped or fail; `wardynd -reconcile` then lists the old name.
- After restoring a database dump from before the upgrade, verify every Key Vault credential. One saved since the upgrade points to its old name: recover that name in Key Vault within the vault's retention, or save the credential again. The value saved since sits under a name the restored rows do not know; `wardynd -reconcile` lists it and repoints nothing.

**Authentication.** There is no client secret, by design.

- *Workload identity* on AKS (`WARDYN_AZURE_AUTH=workload-identity`, the default). With `secretStore.azure.*` set, the chart labels the pod `azure.workload.identity/use: "true"` and annotates the service account with `azure.workload.identity/client-id`; the webhook projects a token and sets `AZURE_FEDERATED_TOKEN_FILE`, which wardynd re-reads at every exchange. Add a federated credential for the chart's service account:

  ```sh
  az identity federated-credential create --name wardyn \
      --identity-name <identity> --resource-group <group> \
      --issuer "$(az aks show -n <cluster> -g <group> --query oidcIssuerProfile.issuerUrl -o tsv)" \
      --subject system:serviceaccount:<namespace>:<the chart's service account> \
      --audience api://AzureADTokenExchange
  az role assignment create --role "Key Vault Secrets Officer" \
      --assignee <the identity's client id> --scope <the vault's resource id>
  ```
- *Managed identity* on a VM (`WARDYN_AZURE_AUTH=managed-identity`): the instance metadata service, never through a proxy. `WARDYN_AZURE_CLIENT_ID` selects a user-assigned identity.

- wardynd gets a token at boot and **refuses to start if it cannot**, then keeps it until five minutes before it expires.
- TLS uses `WARDYN_TRUSTED_CA_FILE`, else the system roots, in a TLS config of its own; `http://` is refused except to a loopback host.
- The default NetworkPolicy denies wardynd's egress: allow the vault and `login.microsoftonline.com` in `networkPolicy.egress.extra`.

**When Key Vault is unavailable.**

| Failure | Treatment |
| --- | --- |
| A 429, a 5xx, a timeout, or any token endpoint failure | Transient — each call retried three times first, honouring `Retry-After` |
| A token endpoint refusal | Transient too: Entra answers `invalid_client` for passing conditions (`AADSTS700024`, a projected token outside its valid time while the kubelet refreshes it), so it rides the 15-minute grace. |
| A 401 | A new token is fetched at most once every 30 s, failed attempts included; a 401 that cannot get one answers with that token failure |
| A 403, a secret that is gone or disabled, or a binding that does not match | Definitive. Revoking wardynd's role at the vault bites at once; removing its federated credential bites when its cached token expires (within the hour) and the vault then refuses the call |

A save has a pre-write budget of six times `WARDYN_SECRET_STORE_TIMEOUT` (30 s by default), the wait for the credential's lock included. After the vault accepts the value, the row write and clean-up run on a separate detached budget of the same size. The row transaction ends before versions are disabled, and removing an old Key Vault name can run afterwards, in the background.

**Removing a credential, and the erasure horizon.** Removal is a soft delete of the secret (every version), then, with `WARDYN_AZURE_KV_PURGE=auto` (the default), a purge. The one exception is the old name a credential saved before 0.12.0 leaves at its first 0.12.0 save: it is only soft-deleted, never purged.

- Withholding purge is your choice: purge protection on the vault, or a custom role without the purge permission.
- Then the purge is refused, the secret stays soft-deleted, and the `secret.delete` audit row says `purged: false` with `recoverable_days`, the vault's retention (7 to 90 days, fixed when the vault was created).
- `WARDYN_AZURE_KV_PURGE=never` never purges.
- Until then your organisation can recover the value; ask the vault's operators to purge it sooner.
- `wardynd -reconcile` lists each soft-deleted value no row points to, with the days until the vault purges it (a listing, not a failure).
- `-migrate-secrets -to=local` counts the old copies it left soft-deleted (`soft_deleted` in its log line and `secret.migrate` row).
- A Key Vault name that a credential's first 0.12.0 save soft-deleted (the name an earlier release wrote) is never purged by that save. A later delete or erase of the credential, even one that reports `purged: true`, purges only its current name.
- Only a name an actual purge removed is gone before the retention ends. The old value stays recoverable until the vault's retention ends; `wardynd -reconcile` lists it as soft-deleted with its owner and name. For an erasure request, purge it in Key Vault.
- Wardyn never recovers a deleted secret: a credential removed and added again takes a new generation, and a save that meets a soft-deleted name takes another generation instead of purging it. After the purge, what survives is your vault's own backups.
- **Backup** in store mode is the Postgres dump plus the vault's.
